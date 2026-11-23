// Package pan 是百度网盘开放平台（xpan）客户端。
// 仅服务端调用；中文路径统一由 EncodePath 编码（见 DESIGN.md §5.1）。
package pan

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// RootDir 是应用在网盘中的根目录（用户可见为 /我的应用数据/我的书签）。
	RootDir = "/apps/我的书签"

	// ChunkSize 是百度分片上传的固定片大小。
	ChunkSize = 4 << 20

	defaultPanBase   = "https://pan.baidu.com"
	defaultOAuthBase = "https://openapi.baidu.com"
	// 分片上传走独立主机；换成 pan.baidu.com 会 403。
	defaultPCSBase = "https://d.pcs.baidu.com"

	userAgent = "pan.baidu.com"
)

// Client 是网盘客户端（并发安全）。
type Client struct {
	appKey    string
	secretKey string
	http      *http.Client
	// stream 用于下载响应体/上传分片这类长耗时流式请求（不设总超时，由 ctx 控制）
	stream    *http.Client
	panBase   string
	oauthBase string
	pcsBase   string
	log       *slog.Logger
}

// New 创建客户端。
func New(appKey, secretKey string) *Client {
	return &Client{
		appKey:    appKey,
		secretKey: secretKey,
		panBase:   defaultPanBase,
		oauthBase: defaultOAuthBase,
		pcsBase:   defaultPCSBase,
		http: &http.Client{
			Timeout: 120 * time.Second,
			Transport: &http.Transport{
				MaxIdleConnsPerHost: 8,
				IdleConnTimeout:     90 * time.Second,
			},
		},
		// 流式传输（下载响应体、上传分片）没有总时长上限，由 ctx 控制，避免 1GB 文件传到一半被 Timeout 掐断
		stream: &http.Client{
			Transport: &http.Transport{
				MaxIdleConnsPerHost:   8,
				IdleConnTimeout:       90 * time.Second,
				ResponseHeaderTimeout: 60 * time.Second,
			},
		},
		log: slog.Default(),
	}
}

// SetHTTPClient 替换底层 HTTP 客户端（测试注入）。
func (c *Client) SetHTTPClient(h *http.Client) {
	if h != nil {
		c.http = h
	}
}

// SetBaseURLs 替换服务端地址（仅测试使用）。
func (c *Client) SetBaseURLs(panBase, oauthBase string) {
	if panBase != "" {
		c.panBase = panBase
		c.pcsBase = panBase // 测试环境的假网盘同一主机
	}
	if oauthBase != "" {
		c.oauthBase = oauthBase
	}
}

// EncodePath 逐段 URL 编码网盘路径，保留 "/" 分隔符。
func EncodePath(p string) string {
	if p == "" {
		return ""
	}
	leading := p[0] == '/'
	segs := []string{}
	cur := make([]byte, 0, len(p))
	for i := 0; i < len(p); i++ {
		if p[i] == '/' {
			if len(cur) > 0 {
				segs = append(segs, string(cur))
				cur = cur[:0]
			}
			continue
		}
		cur = append(cur, p[i])
	}
	if len(cur) > 0 {
		segs = append(segs, string(cur))
	}
	out := ""
	for i, s := range segs {
		if i > 0 {
			out += "/"
		}
		out += url.PathEscape(s)
	}
	if leading {
		out = "/" + out
	}
	return out
}

// getJSON 发起 GET 并解析 JSON 到 out。
func (c *Client) getJSON(ctx context.Context, rawURL string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	return c.decode(resp.StatusCode, body, out, "get")
}

// postForm 发起表单 POST 并解析 JSON。
func (c *Client) postForm(ctx context.Context, rawURL string, form url.Values, out any) error {
	// 必须带 Content-Length：通用 Reader 会让 Go 用 chunked 编码，
	// 百度 OAuth token 端点不解析 chunked 请求体（表现为 unsupported_grant_type）。
	encoded := form.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, strings.NewReader(encoded))
	if err == nil {
		req.ContentLength = int64(len(encoded))
	}
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	return c.decode(resp.StatusCode, body, out, "post")
}

// decode 统一处理 HTTP 状态、errno 与 token 类错误。
func (c *Client) decode(status int, body []byte, out any, op string) error {
	if status == http.StatusTooManyRequests {
		return ErrRateLimited
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		// token 失效/无权限统一映射成 ErrUnauthorized，调用方可据此提示重新登录
		return fmt.Errorf("%w: %s http %d", ErrUnauthorized, op, status)
	}
	if status == http.StatusNotFound {
		return ErrNotFound
	}
	var envelope struct {
		Errno     int    `json:"errno"`
		Errmsg    string `json:"errmsg"`
		Error     string `json:"error"`
		ErrorDesc string `json:"error_description"`
		// 文件类 HTTP 接口用 error_code/error_msg（不是 errno），例如 31066 = file does not exist
		ErrorCode int    `json:"error_code"`
		ErrorMsg  string `json:"error_msg"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		if status >= 400 {
			return fmt.Errorf("pan: %s http %d: %s", op, status, snippet(body))
		}
		return fmt.Errorf("pan: %s decode: %w", op, err)
	}
	if envelope.Error != "" {
		return &APIError{Errno: -6, Msg: envelope.Error + ": " + envelope.ErrorDesc, Op: op}
	}
	if envelope.ErrorCode != 0 {
		if envelope.ErrorCode == 31066 || envelope.ErrorCode == -9 {
			return ErrNotFound
		}
		return &APIError{Errno: envelope.ErrorCode, Msg: envelope.ErrorMsg, Op: op}
	}
	// 业务成功时 errno 通常为 0 或缺省
	if envelope.Errno != 0 {
		return apiErr(op, envelope.Errno, envelope.Errmsg)
	}
	if status >= 400 {
		// 有些错误响应既没有 errno 也没有 error_code，不能当作成功
		return fmt.Errorf("pan: %s http %d: %s", op, status, snippet(body))
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("pan: %s decode payload: %w", op, err)
		}
	}
	return nil
}

func snippet(b []byte) string {
	if len(b) > 200 {
		b = b[:200]
	}
	return string(b)
}

// newStringReader 避免在 client.go 引入 strings 包的额外别名。
type stringReader struct {
	s string
	i int
}
