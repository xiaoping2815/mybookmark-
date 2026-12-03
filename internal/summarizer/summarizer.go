// Package summarizer 用 OpenAI 兼容 chat/completions 接口为网页生成标题与内容概述。
// 配置驱动（config.llm.enabled）：关闭时零影响；开启后元数据缺失才触发。
package summarizer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"gitee.com/e7e7e7/mybookmark/internal/config"

	"golang.org/x/net/html"
)

const maxPageRunes = 8000 // 送给 LLM 的正文上限（字符）

type Client struct {
	BaseURL string
	APIKey  string
	Model   string
	Timeout time.Duration
	http    *http.Client
}

// New 按配置构造客户端；enabled=false 时返回 nil（调用方据此跳过 LLM）。
func New(cfg config.LLM) (*Client, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	if cfg.BaseURL == "" || cfg.Model == "" {
		return nil, fmt.Errorf("llm.enabled=true 需要 llm.base_url 与 llm.model")
	}
	t := 30 * time.Second
	if cfg.Timeout > 0 {
		t = time.Duration(cfg.Timeout) * time.Second
	}
	return &Client{
		BaseURL: strings.TrimRight(cfg.BaseURL, "/"),
		APIKey:  cfg.APIKey,
		Model:   cfg.Model,
		Timeout: t,
		http:    &http.Client{Timeout: t},
	}, nil
}

// fetchPageText 抓取页面并抽取正文文本（跳过 script/style 等噪声节点）。
func (c *Client) fetchPageText(ctx context.Context, rawURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/124.0 Safari/537.36")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("http %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return "", err
	}
	doc, err := html.Parse(strings.NewReader(string(body)))
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	var skip int
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch n.Data {
			case "script", "style", "noscript", "nav", "header", "footer", "svg":
				skip++
			}
		}
		if skip == 0 && n.Type == html.TextNode {
			t := strings.TrimSpace(n.Data)
			if t != "" {
				sb.WriteString(t)
				sb.WriteByte(' ')
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
		if n.Type == html.ElementNode {
			switch n.Data {
			case "script", "style", "noscript", "nav", "header", "footer", "svg":
				skip--
			}
		}
	}
	walk(doc)
	text := strings.Join(strings.Fields(sb.String()), " ")
	return text, nil
}

// Summarize 让 LLM 阅读正文并输出 JSON {title, description}。
func (c *Client) Summarize(ctx context.Context, pageText string) (string, string, error) {
	if strings.TrimSpace(pageText) == "" {
		return "", "", fmt.Errorf("正文为空")
	}
	runes := []rune(pageText)
	if len(runes) > maxPageRunes {
		runes = runes[:maxPageRunes]
	}
	sys := `你是网页元数据助手。阅读网页正文，输出 JSON：{"title":"≤30字标题","description":"≤120字内容概述"}。只输出 JSON，不要其他文字。`
	reqBody := map[string]any{
		"model": c.Model,
		"messages": []map[string]string{
			{"role": "system", "content": sys},
			{"role": "user", "content": string(runes)},
		},
		"temperature": 0.2,
		"max_tokens":  300,
	}
	b, _ := json.Marshal(reqBody)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/chat/completions", strings.NewReader(string(b)))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("llm http %d", resp.StatusCode)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", "", err
	}
	if len(out.Choices) == 0 {
		return "", "", fmt.Errorf("llm 返回空 choices")
	}
	content := strings.TrimSpace(out.Choices[0].Message.Content)
	content = strings.TrimPrefix(content, "```json")
	content = strings.TrimPrefix(content, "```")
	content = strings.TrimSuffix(content, "```")
	content = strings.TrimSpace(content)
	var res struct {
		Title       string `json:"title"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal([]byte(content), &res); err != nil {
		return "", "", fmt.Errorf("llm 输出不是 JSON: %v", err)
	}
	return strings.TrimSpace(res.Title), strings.TrimSpace(res.Description), nil
}

// fetchOgMeta 抽取页面 og:title / og:description（缺失返回空串，不报错）。
func fetchOgMeta(ctx context.Context, rawURL string, hc *http.Client) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/124.0 Safari/537.36")
	resp, err := hc.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("http %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", "", err
	}
	doc, err := html.Parse(strings.NewReader(string(body)))
	if err != nil {
		return "", "", err
	}
	ogTitle, ogDesc := "", ""
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "meta" {
			prop := attrOf(n, "property")
			name := attrOf(n, "name")
			content := strings.TrimSpace(attrOf(n, "content"))
			switch {
			case prop == "og:title" && ogTitle == "":
				ogTitle = content
			case prop == "og:description" && ogDesc == "":
				ogDesc = content
			case (name == "description" || prop == "description") && ogDesc == "":
				ogDesc = content
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return strings.TrimSpace(ogTitle), strings.TrimSpace(ogDesc), nil
}

func attrOf(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

// EnrichURL 完整流程：抓页面 meta（og:title/og:description）→ 缺失时 LLM 摘要补全。
// 返回 (title, description)：抓取失败时两者为空（调用方保持现状）。
func (c *Client) EnrichURL(ctx context.Context, rawURL string) (string, string, error) {
	title, desc, err := fetchOgMeta(ctx, rawURL, c.http)
	if err != nil {
		return "", "", err // 抓取失败：LLM 也无米下锅
	}
	if title != "" && desc != "" {
		return title, desc, nil
	}
	// meta 缺失（SPA 等）：LLM 读正文生成
	pageText, err := c.fetchPageText(ctx, rawURL)
	if err != nil {
		return title, desc, nil // 正文也抓不到：返回已有的 meta 部分
	}
	lt, ld, err := c.Summarize(ctx, pageText)
	if err != nil {
		return title, desc, nil
	}
	if title == "" && lt != "" {
		title = lt
	}
	if desc == "" && ld != "" {
		desc = ld
	}
	return title, desc, nil
}
