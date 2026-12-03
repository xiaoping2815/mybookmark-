package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"gitee.com/e7e7e7/mybookmark/internal/model"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

// metaClient 供服务端兜底抓取标题/描述：总超时 6s、最多 4 次重定向、UA 伪装成浏览器。
var metaClient = &http.Client{
	Timeout: 6 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 4 {
			return errors.New("too many redirects")
		}
		return nil
	},
}

const metaUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0 Safari/537.36"

// fetchPageMeta 服务端抓取网页标题与描述（浏览器本地抓取失败时的兜底）。
func fetchPageMeta(ctx context.Context, rawURL string) (title, desc string, err error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", "", err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", "", fmt.Errorf("仅支持 http/https")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", metaUA)
	req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	resp, err := metaClient.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("http %d", resp.StatusCode)
	}
	// 最多读 1MB；编码按 meta charset/HTTP 头自动转换
	reader, err := charset.NewReader(io.LimitReader(resp.Body, 1<<20), resp.Header.Get("Content-Type"))
	if err != nil {
		return "", "", err
	}
	doc, err := html.Parse(reader)
	if err != nil {
		return "", "", err
	}
	var metaTitle, ogTitle, metaDesc, ogDesc string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch n.Data {
			case "title":
				if n.FirstChild != nil {
					metaTitle = strings.TrimSpace(n.FirstChild.Data)
				}
			case "meta":
				p := attr(n, "property")
				nm := attr(n, "name")
				c := strings.TrimSpace(attr(n, "content"))
				switch {
				case p == "og:title" && ogTitle == "":
					ogTitle = c
				case p == "og:description" && ogDesc == "":
					ogDesc = c
				case (nm == "description" || p == "description") && metaDesc == "":
					metaDesc = c
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	title = ogTitle
	if title == "" {
		title = metaTitle
	}
	desc = ogDesc
	if desc == "" {
		desc = metaDesc
	}
	return truncateRunes(title, 300), truncateRunes(desc, 2000), nil
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// apiMetadata POST /api/v1/metadata {"url":...} → {"title":...,"description":...}
// 浏览器本地抓取（CORS 受限）失败后的服务端兜底；服务端网络不可达时返回空字段，不报错。
// enrichMeta 统一元数据入口：LLM 摘要配置开启时走「og meta → 缺失则 LLM 读正文生成」，
// 否则保持旧的纯 meta 抓取。两种情况抓取失败都返回调用方现有值（URL 兜底），
// 绝不让元数据失败影响保存。
func (s *Server) enrichMeta(ctx context.Context, rawURL, fallbackTitle string) (string, string) {
	if s.summarizer != nil {
		title, desc, err := s.summarizer.EnrichURL(ctx, rawURL)
		if err == nil && title != "" {
			return title, desc
		}
		return fallbackTitle, ""
	}
	title, desc, err := fetchPageMeta(ctx, rawURL)
	if err != nil {
		return fallbackTitle, ""
	}
	if title == "" {
		title = fallbackTitle
	}
	return title, desc
}

func (s *Server) apiMetadata(w http.ResponseWriter, r *http.Request, uid int64) {
	var in struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	in.URL = strings.TrimSpace(in.URL)
	if in.URL == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "url required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	title, desc := s.enrichMeta(ctx, in.URL, "")
	_ = uid
	writeJSON(w, http.StatusOK, map[string]string{"title": title, "description": desc})
}

// apiUpdateBookmarkMeta PATCH /api/v1/bookmarks/{id}：只更新传入且非空的 title/description。
func (s *Server) apiUpdateBookmarkMeta(w http.ResponseWriter, r *http.Request, uid int64) {
	id := r.PathValue("id")
	b, err := s.st.GetBookmark(r.Context(), uid, id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	var in struct {
		Title       *string `json:"title"`
		Description *string `json:"description"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	changed := false
	if in.Title != nil {
		t := strings.TrimSpace(*in.Title)
		if t != "" && t != b.Title {
			b.Title = truncateRunes(t, 300)
			changed = true
		}
	}
	if in.Description != nil {
		d := strings.TrimSpace(*in.Description)
		if d != "" && d != b.Description {
			b.Description = truncateRunes(d, 2000)
			changed = true
		}
	}
	if !changed {
		writeJSON(w, http.StatusOK, map[string]any{"updated": false})
		return
	}
	if err := s.st.UpdateBookmark(r.Context(), uid, b); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	var _ model.Bookmark
	s.sync.Notify(uid)
	writeJSON(w, http.StatusOK, map[string]any{"updated": true})
}
