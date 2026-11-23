// Package normalizer 负责 URL 归一化（去重键）。
// 归一化规则必须稳定：同一逻辑页面无论带多少追踪参数都映射到同一个键。
package normalizer

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
)

// trackingParams 是需要剔除的追踪/营销参数（比较时忽略大小写）。
var trackingParams = map[string]struct{}{
	"utm_source": {}, "utm_medium": {}, "utm_campaign": {}, "utm_term": {},
	"utm_content": {}, "utm_id": {}, "utm_name": {}, "utm_reader": {},
	"fbclid": {}, "gclid": {}, "gclsrc": {}, "dclid": {}, "msclkid": {},
	"spm": {}, "scm": {}, "share_source": {}, "share_from": {},
	"from": {}, "isappinstalled": {}, "s_cid": {}, "ref_src": {},
	"mc_cid": {}, "mc_eid": {}, "yclid": {}, "_hsenc": {}, "_hsmi": {},
}

// Normalize 返回归一化后的 URL。仅接受 http/https，其他协议返回错误。
func Normalize(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("empty url")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	// 统一按 https 归一，http 与 https 视为同一目标
	scheme = "https"

	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", fmt.Errorf("missing host")
	}
	port := u.Port()
	if port == "80" || port == "443" {
		port = ""
	}

	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	// 去掉目录型路径的尾斜杠（根路径保留）
	if len(path) > 1 && strings.HasSuffix(path, "/") {
		path = strings.TrimRight(path, "/")
	}

	// 过滤追踪参数并排序，保证顺序无关
	q := u.Query()
	for k := range q {
		if _, drop := trackingParams[strings.ToLower(k)]; drop {
			q.Del(k)
		}
	}
	var keys []string
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var sb strings.Builder
	sb.WriteString(scheme)
	sb.WriteString("://")
	sb.WriteString(host)
	if port != "" {
		sb.WriteString(":")
		sb.WriteString(port)
	}
	sb.WriteString(path)
	if len(keys) > 0 {
		sb.WriteString("?")
		for i, k := range keys {
			if i > 0 {
				sb.WriteString("&")
			}
			sb.WriteString(url.QueryEscape(k))
			sb.WriteString("=")
			sb.WriteString(url.QueryEscape(q.Get(k)))
		}
	}
	return sb.String(), nil
}
