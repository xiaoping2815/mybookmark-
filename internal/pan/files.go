package pan

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

// FileMeta 是网盘文件/目录元信息。
type FileMeta struct {
	Path     string
	Name     string
	Size     int64
	IsDir    bool
	Modified int64
}

type rawFile struct {
	FsID     int64  `json:"fs_id"`
	Path     string `json:"path"`
	Server   string `json:"server_filename"`
	Size     int64  `json:"size"`
	IsDir    int    `json:"isdir"`
	Modified int64  `json:"server_mtime"`
}

func (r rawFile) meta() FileMeta {
	name := r.Server
	if name == "" {
		name = path.Base(r.Path)
	}
	return FileMeta{Path: r.Path, Name: name, Size: r.Size, IsDir: r.IsDir == 1, Modified: r.Modified}
}

// ListDir 列出目录（自动翻页，最多 10000 项）。
func (c *Client) ListDir(ctx context.Context, accessToken, dir string) ([]FileMeta, error) {
	if dir == "" {
		dir = "/"
	}
	var out []FileMeta
	for start := 0; start < 10000; start += 1000 {
		q := url.Values{}
		q.Set("method", "list")
		q.Set("access_token", accessToken)
		q.Set("dir", dir)
		q.Set("start", fmt.Sprint(start))
		q.Set("limit", "1000")
		q.Set("order", "name")
		var page struct {
			List []rawFile `json:"list"`
		}
		if err := c.getJSON(ctx, c.panBase+"/rest/2.0/xpan/file?"+q.Encode(), &page); err != nil {
			return nil, err
		}
		for _, f := range page.List {
			out = append(out, f.meta())
		}
		if len(page.List) < 1000 {
			break
		}
	}
	return out, nil
}

// Stat 按路径查询元信息；不存在返回 ErrNotFound。
func (c *Client) Stat(ctx context.Context, accessToken, p string) (*FileMeta, error) {
	if p == "" || p == "/" {
		return &FileMeta{Path: "/", Name: "/", IsDir: true}, nil
	}
	list, err := c.ListDir(ctx, accessToken, path.Dir(p))
	if err != nil {
		return nil, err
	}
	base := path.Base(p)
	for _, f := range list {
		if f.Name == base {
			m := f
			return &m, nil
		}
	}
	return nil, ErrNotFound
}

// EnsureDir 递归创建目录（已存在视为成功）。
func (c *Client) EnsureDir(ctx context.Context, accessToken, dir string) error {
	if dir == "" || dir == "/" {
		return nil
	}
	segments := strings.Split(strings.Trim(dir, "/"), "/")
	cur := ""
	for _, seg := range segments {
		if seg == "" {
			continue
		}
		cur += "/" + seg

		// 先探测：已存在就直接跳过。
		// 不能盲目 create —— 根目录 /apps 是系统目录，对它 create 会返回 errno=102
		// （不是 -8），过去因此在首次同步时报“创建网盘目录失败”。
		if f, err := c.Stat(ctx, accessToken, cur); err == nil {
			if !f.IsDir {
				return fmt.Errorf("pan: %s 已存在但不是目录", cur)
			}
			continue
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}

		if err := c.mkdir(ctx, accessToken, cur); err != nil && !isExists(err) {
			// 并发/竞态下可能刚被别人建好：再确认一次再决定是否失败
			if f, statErr := c.Stat(ctx, accessToken, cur); statErr == nil && f.IsDir {
				continue
			}
			// /apps 是系统根，个别账号对它 create 会返回 102 而不允许探测，直接视为存在。
			if cur == "/apps" {
				continue
			}
			return err
		}
	}
	return nil
}

func (c *Client) mkdir(ctx context.Context, accessToken, dir string) error {
	form := url.Values{}
	form.Set("path", dir)
	form.Set("isdir", "1")
	// rtype=1 表示“冲突时重命名”，会悄悄造出“目录名(1)”；rtype=0 让已存在返回 -8，
	// 由 isExists 走“已存在视为成功”的分支。
	form.Set("rtype", "0")
	return c.postForm(ctx, c.panBase+"/rest/2.0/xpan/file?method=create&access_token="+url.QueryEscape(accessToken), form, nil)
}

func isExists(err error) bool {
	if err == nil {
		return false
	}
	if e, ok := err.(*APIError); ok {
		return e.Errno == -8
	}
	return false
}

// Download 返回文件内容流与大小。
//
// 百度的 file?method=download 有两种响应形态：
//  1. 302 跳转到临时 dlink（大文件/常规情况）；
//  2. 200 直接返回文件内容（小文件）。
//
// 过去用会跟随重定向的客户端 + 按 dlink 解析，结果拿到的是文件内容，
// 解析不出 dlink，误报“下载书签数据失败: missing dlink”。
func (c *Client) Download(ctx context.Context, accessToken, p string) (io.ReadCloser, int64, error) {
	q := url.Values{}
	q.Set("method", "download")
	q.Set("access_token", accessToken)
	q.Set("path", p)

	// 不跟随重定向，才能区分“302 去 dlink”与“200 直接给内容”。
	nc := *c.stream
	nc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.panBase+"/rest/2.0/xpan/file?"+q.Encode(), nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := nc.Do(req)
	if err != nil {
		return nil, 0, err
	}

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		loc := resp.Header.Get("Location")
		resp.Body.Close()
		if loc == "" {
			return nil, 0, fmt.Errorf("pan: download 3xx 但无 Location")
		}
		return c.openURL(ctx, loc)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		resp.Body.Close()
		if err := c.decode(resp.StatusCode, body, nil, "download"); err != nil {
			return nil, 0, err
		}
		// 防御：decode 意外返回 nil 时绝不能返回 (nil, nil)
		return nil, 0, fmt.Errorf("pan: download http %d: %s", resp.StatusCode, snippet(body))
	}

	// 200 时预读最多 64KB：是 API 信封（含 dlink/errno）就去下载，否则当作文件内容。
	br := bufio.NewReaderSize(resp.Body, 64<<10)
	peek, _ := br.Peek(64 << 10)
	if len(peek) > 0 && peek[0] == '{' {
		var env struct {
			Dlink  string `json:"dlink"`
			Errno  int    `json:"errno"`
			Errmsg string `json:"errmsg"`
		}
		if json.Unmarshal(peek, &env) == nil && (env.Dlink != "" || env.Errno != 0) {
			resp.Body.Close()
			if env.Errno == -9 {
				return nil, 0, ErrNotFound
			}
			if env.Errno != 0 {
				return nil, 0, &APIError{Errno: env.Errno, Msg: env.Errmsg, Op: "download"}
			}
			return c.openURL(ctx, env.Dlink)
		}
	}
	size := resp.ContentLength
	if size < 0 {
		size = 0
	}
	// 注意：bufio.Peek 不消费数据，直接返回 br；再拼 bytes.Reader 会把前 64KB 输出两遍
	return readCloser{Reader: br, Closer: resp.Body}, size, nil
}

// ErrDirectNotSupported 表示 download 接口返回 200 直出内容（小文件形态），
// 没有 dlink 可以 302，调用方应回退到 Download 流式转发。
var ErrDirectNotSupported = errors.New("pan: download 直出内容，无法 302 直连")

// GetDownloadURL 拿网盘文件的临时直链 dlink（不跟随重定向），供 web 层 302 给浏览器，
// 下载流量不再流经服务器。三种响应形态：
//  1. 302 → 返回 Location（常规）
//  2. 200 JSON 信封含 dlink → 返回 dlink
//  3. 200 直出文件内容（小文件）→ 返回 ErrDirectNotSupported
//
// 已实测（2026-11-24 服务器探针，DESIGN.md §18.7）：浏览器 UA 直接 GET dlink 返回 200，302 直连可行。
func (c *Client) GetDownloadURL(ctx context.Context, accessToken, p string) (string, error) {
	q := url.Values{}
	q.Set("method", "download")
	q.Set("access_token", accessToken)
	q.Set("path", p)

	nc := *c.stream
	nc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.panBase+"/rest/2.0/xpan/file?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := nc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		loc := resp.Header.Get("Location")
		if loc == "" {
			return "", fmt.Errorf("pan: download 3xx 但无 Location")
		}
		return loc, nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		if err := c.decode(resp.StatusCode, body, nil, "download"); err != nil {
			return "", err
		}
		return "", fmt.Errorf("pan: download http %d: %s", resp.StatusCode, snippet(body))
	}

	// 200 时预读最多 64KB：API 信封（含 dlink/errno）→ 返回 dlink；否则是直出内容
	br := bufio.NewReaderSize(resp.Body, 64<<10)
	peek, _ := br.Peek(64 << 10)
	if len(peek) > 0 && peek[0] == '{' {
		var env struct {
			Dlink  string `json:"dlink"`
			Errno  int    `json:"errno"`
			Errmsg string `json:"errmsg"`
		}
		if json.Unmarshal(peek, &env) == nil && (env.Dlink != "" || env.Errno != 0) {
			if env.Errno == -9 {
				return "", ErrNotFound
			}
			if env.Errno != 0 {
				return "", &APIError{Errno: env.Errno, Msg: env.Errmsg, Op: "download"}
			}
			if env.Dlink == "" {
				return "", fmt.Errorf("pan: download 信封无 dlink")
			}
			return env.Dlink, nil
		}
	}
	return "", ErrDirectNotSupported
}

type readCloser struct {
	io.Reader
	io.Closer
}

// openURL 下载 dlink（必须带 pan.baidu.com UA，否则 403）。
func (c *Client) openURL(ctx context.Context, rawURL string) (io.ReadCloser, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", userAgent)
	// 下载响应体可能持续很久（1GB），用不带总超时的 client
	resp, err := c.stream.Do(req)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, 0, fmt.Errorf("pan: dlink http %d", resp.StatusCode)
	}
	return resp.Body, resp.ContentLength, nil
}

// ReadAll 读取整个文件（用于 bookmarks.json 等小文件）。
func (c *Client) ReadAll(ctx context.Context, accessToken, p string) ([]byte, error) {
	rc, size, err := c.Download(ctx, accessToken, p)
	if err != nil {
		return nil, err
	}
	if rc == nil {
		return nil, fmt.Errorf("pan: download %s 返回了空响应", p)
	}
	defer rc.Close()
	const maxRead = 64 << 20
	if size > maxRead {
		return nil, fmt.Errorf("pan: file too large to read (%d bytes)", size)
	}
	// 长度未知（chunked）时多读 1 字节判断是否超限，绝不静默截断
	data, err := io.ReadAll(io.LimitReader(rc, maxRead+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxRead {
		return nil, fmt.Errorf("pan: file too large to read (>%d bytes)", maxRead)
	}
	if size > 0 && int64(len(data)) != size {
		return nil, fmt.Errorf("pan: short read: got %d of %d bytes", len(data), size)
	}
	return data, nil
}

// Delete 删除文件或目录（支持多个）。
func (c *Client) Delete(ctx context.Context, accessToken string, paths ...string) error {
	if len(paths) == 0 {
		return nil
	}
	list, err := json.Marshal(paths)
	if err != nil {
		return err
	}
	form := url.Values{}
	form.Set("async", "0")
	form.Set("filelist", string(list))
	var out struct {
		Errno int `json:"errno"`
		Info  []struct {
			Errno int    `json:"errno"`
			Path  string `json:"path"`
		} `json:"info"`
	}
	if err := c.postForm(ctx, c.panBase+"/rest/2.0/xpan/file?method=filemanager&opera=delete&access_token="+url.QueryEscape(accessToken), form, &out); err != nil {
		return err
	}
	// 逐条错误不体现在顶层 errno 上，必须自己检查
	for _, item := range out.Info {
		if item.Errno != 0 && item.Errno != -9 { // -9: 文件本来就不存在，视为删除成功
			return &APIError{Errno: item.Errno, Msg: "delete " + item.Path, Op: "filemanager:delete"}
		}
	}
	return nil
}

// Quota 返回已用/总空间（字节），失败时返回 0。
func (c *Client) Quota(ctx context.Context, accessToken string) (used, total int64) {
	q := url.Values{}
	q.Set("access_token", accessToken)
	var out struct {
		Used  int64 `json:"used"`
		Total int64 `json:"total"`
	}
	if err := c.getJSON(ctx, c.panBase+"/api/quota?"+q.Encode(), &out); err != nil {
		return 0, 0
	}
	return out.Used, out.Total
}

// ModifiedTime 便于测试比较。
func ModifiedTime(m FileMeta) time.Time { return time.Unix(m.Modified, 0) }

// Mkdir 创建单层目录（已存在视为成功）。
func (c *Client) Mkdir(ctx context.Context, accessToken, dir string) error {
	if err := c.mkdir(ctx, accessToken, dir); err != nil && !isExists(err) {
		if f, statErr := c.Stat(ctx, accessToken, dir); statErr == nil && f.IsDir {
			return nil
		}
		return err
	}
	return nil
}

// Rename 重命名（同一目录内改名）。
func (c *Client) Rename(ctx context.Context, accessToken, from, newName string) error {
	items := []map[string]string{{"path": from, "newname": newName}}
	return c.fileManager(ctx, accessToken, "rename", items)
}

// Move 移动文件/目录到目标目录（同名保留）。
func (c *Client) Move(ctx context.Context, accessToken, from, destDir string) error {
	items := []map[string]string{{"path": from, "dest": destDir, "newname": path.Base(from)}}
	return c.fileManager(ctx, accessToken, "move", items)
}

// Copy 复制文件/目录到目标目录。
func (c *Client) Copy(ctx context.Context, accessToken, from, destDir string) error {
	items := []map[string]string{{"path": from, "dest": destDir, "newname": path.Base(from)}}
	return c.fileManager(ctx, accessToken, "copy", items)
}

// fileManager 调用 filemanager 接口并检查逐项 errno。
func (c *Client) fileManager(ctx context.Context, accessToken, opera string, items any) error {
	raw, err := json.Marshal(items)
	if err != nil {
		return err
	}
	form := url.Values{}
	form.Set("async", "0")
	form.Set("filelist", string(raw))
	var out struct {
		Errno  int    `json:"errno"`
		Errmsg string `json:"errmsg"`
		Info   []struct {
			Errno int    `json:"errno"`
			Path  string `json:"path"`
		} `json:"info"`
	}
	u := c.panBase + "/rest/2.0/xpan/file?method=filemanager&opera=" + url.QueryEscape(opera) +
		"&access_token=" + url.QueryEscape(accessToken)
	if err := c.postForm(ctx, u, form, &out); err != nil {
		return err
	}
	if out.Errno != 0 {
		return &APIError{Errno: out.Errno, Msg: out.Errmsg, Op: "filemanager"}
	}
	for _, it := range out.Info {
		if it.Errno != 0 {
			return &APIError{Errno: it.Errno, Msg: "filemanager item " + it.Path, Op: opera}
		}
	}
	return nil
}
