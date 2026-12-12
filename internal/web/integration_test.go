package web_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gitee.com/e7e7e7/mybookmark/internal/auth"
	"gitee.com/e7e7e7/mybookmark/internal/config"
	"gitee.com/e7e7e7/mybookmark/internal/model"
	"gitee.com/e7e7e7/mybookmark/internal/pan"
	"gitee.com/e7e7e7/mybookmark/internal/store"
	"gitee.com/e7e7e7/mybookmark/internal/syncer"
	"gitee.com/e7e7e7/mybookmark/internal/web"
)

// ── 假百度网盘 ───────────────────────────────────────────

type fakePan struct {
	mu          sync.Mutex
	dirs        map[string]bool
	files       map[string][]byte
	parts       map[string]map[int][]byte // uploadid → seq → data
	forceStream bool                      // true: download 直出内容（测 302 回退路径）
	srv         *httptest.Server
}

// setForceStream 切换 download 接口的响应形态（200 信封 dlink ↔ 200 直出内容）。
func (f *fakePan) setForceStream(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forceStream = v
}

func newFakePan(t *testing.T) *fakePan {
	f := &fakePan{dirs: map[string]bool{"/": true}, files: map[string][]byte{}, parts: map[string]map[int][]byte{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/2.0/token", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"access_token":"at-1","refresh_token":"rt-1","expires_in":2592000}`)
	})
	mux.HandleFunc("/rest/2.0/xpan/nas", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"baidu_name":"测试","netdisk_name":"测试网盘","uk":88888}`)
	})
	mux.HandleFunc("/rest/2.0/xpan/file", func(w http.ResponseWriter, r *http.Request) {
		method := r.URL.Query().Get("method")
		_ = r.ParseForm()
		q := r.URL.Query()
		switch method {
		case "list":
			dir := withDefault(q.Get("dir"), "/")
			type ent struct {
				FsID     int    `json:"fs_id"`
				Path     string `json:"path"`
				Server   string `json:"server_filename"`
				Size     int64  `json:"size"`
				IsDir    int    `json:"isdir"`
				Modified int64  `json:"server_mtime"`
			}
			var list []ent
			f.mu.Lock()
			for d := range f.dirs {
				if d != dir && path.Dir(d) == dir {
					list = append(list, ent{FsID: 1, Path: d, Server: path.Base(d), IsDir: 1, Modified: 1700000000})
				}
			}
			for p, c := range f.files {
				if path.Dir(p) == dir {
					list = append(list, ent{FsID: 2, Path: p, Server: path.Base(p), Size: int64(len(c)), Modified: 1700000000})
				}
			}
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": list})
		case "precreate":
			id := fmt.Sprintf("up-%d", len(q.Get("path")))
			f.mu.Lock()
			f.parts[id] = map[int][]byte{}
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "uploadid": id, "return_type": 1, "block_list": []string{}})
		case "create":
			if r.Form.Get("isdir") == "1" {
				f.mu.Lock()
				f.dirs[r.Form.Get("path")] = true
				f.mu.Unlock()
			} else {
				id := r.Form.Get("uploadid")
				f.mu.Lock()
				var buf []byte
				for seq := 0; seq < len(f.parts[id]); seq++ {
					buf = append(buf, f.parts[id][seq]...)
				}
				f.files[r.Form.Get("path")] = buf
				delete(f.parts, id)
				f.mu.Unlock()
			}
			fmt.Fprint(w, `{"errno":0}`)
		case "download":
			p := q.Get("path")
			f.mu.Lock()
			data, exists := f.files[p]
			stream := f.forceStream
			f.mu.Unlock()
			if !exists {
				fmt.Fprint(w, `{"errno":-9,"errmsg":"file not found"}`)
				return
			}
			if stream {
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write(data)
				return
			}
			fmt.Fprintf(w, `{"errno":0,"dlink":"%s/dlink?path=%s"}`, f.srv.URL, url.QueryEscape(p))
		case "filemanager":
			opera := q.Get("opera")
			// delete 传的是路径字符串数组，rename/move 传的是对象数组
			var items []map[string]string
			if err := json.Unmarshal([]byte(r.Form.Get("filelist")), &items); err != nil || len(items) == 0 {
				var paths []string
				if err := json.Unmarshal([]byte(r.Form.Get("filelist")), &paths); err == nil {
					for _, p := range paths {
						items = append(items, map[string]string{"path": p})
					}
				}
			}
			f.mu.Lock()
			for _, it := range items {
				old := it["path"]
				switch opera {
				case "rename", "move", "copy":
					nw := path.Join(path.Dir(old), it["newname"])
					if opera == "move" || opera == "copy" {
						nw = path.Join(it["dest"], it["newname"])
					}
					if data, ok := f.files[old]; ok {
						f.files[nw] = append([]byte(nil), data...)
						if opera != "copy" {
							delete(f.files, old)
						}
					} else if f.dirs[old] {
						f.dirs[nw] = true
						if opera != "copy" {
							delete(f.dirs, old)
						}
					}
				default: // delete
					delete(f.files, old)
					delete(f.dirs, old)
				}
			}
			f.mu.Unlock()
			fmt.Fprint(w, `{"errno":0,"info":[]}`)
		default:
			fmt.Fprint(w, `{"errno":0}`)
		}
	})
	mux.HandleFunc("/rest/2.0/pcs/superfile2", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		_ = r.ParseMultipartForm(8 << 20)
		file, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, "no file", http.StatusBadRequest)
			return
		}
		defer file.Close()
		data, _ := io.ReadAll(file)
		var seq int
		fmt.Sscan(q.Get("partseq"), &seq)
		f.mu.Lock()
		if f.parts[q.Get("uploadid")] == nil {
			f.parts[q.Get("uploadid")] = map[int][]byte{}
		}
		f.parts[q.Get("uploadid")][seq] = data
		f.mu.Unlock()
		fmt.Fprint(w, `{"md5":"x"}`)
	})
	mux.HandleFunc("/dlink", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		data, ok := f.files[r.URL.Query().Get("path")]
		f.mu.Unlock()
		if !ok {
			fmt.Fprint(w, `{"errno":-9,"errmsg":"not found"}`)
			return
		}
		_, _ = w.Write(data)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func withDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// ── 测试装配 ─────────────────────────────────────────────

type env struct {
	srv  *httptest.Server
	st   *store.Store
	a    *auth.Service
	cfg  *config.Config
	pan  *fakePan
	http *http.Client
	nc   *http.Client // 不自动跟随重定向
}

func setup(t *testing.T) *env {
	t.Helper()
	fp := newFakePan(t)
	dataDir := t.TempDir()
	t.Setenv("BAIDU_APP_KEY", "test-key")
	t.Setenv("BAIDU_SECRET_KEY", "test-secret")
	t.Setenv("TOKEN_ENC_KEY", strings.Repeat("ab", 32))
	t.Setenv("CLIPBOARD_ENC_KEY", strings.Repeat("cd", 32))
	t.Setenv("APP_BASE_URL", "http://bookmark.test")
	t.Setenv("APP_REDIRECT_URI", "http://bookmark.test/oauth/callback")
	t.Setenv("DATA_DIR", dataDir)

	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	// 测试走 http://，会话 Cookie 不能带 Secure 标记
	cfg.Server.InsecureCookie = true
	st, err := store.Open(path.Join(dataDir, "test.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	key, err := config.DecryptKey(cfg.Data.TokenEncKey)
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	cipher, err := config.NewCipher(key)
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	cbKey, err := config.DecryptKey(cfg.Data.ClipboardEncKey)
	if err != nil {
		t.Fatalf("clipboard key: %v", err)
	}
	cbCipher, err := config.NewCipher(cbKey)
	if err != nil {
		t.Fatalf("clipboard cipher: %v", err)
	}
	st.SetClipboardCipher(cbCipher)
	pc := pan.New(cfg.Baidu.AppKey, cfg.Baidu.SecretKey)
	pc.SetBaseURLs(fp.srv.URL, fp.srv.URL)

	a := auth.New(st, cipher, pc, cfg)
	engine := syncer.New(st, pc, a, time.Duration(cfg.Sync.DebounceSeconds)*time.Second, time.Hour, slog.Default())
	s, err := web.New(cfg, st, a, engine, pc, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))
	if err != nil {
		t.Fatalf("web: %v", err)
	}
	ts := httptest.NewServer(s.Router())
	t.Cleanup(ts.Close)

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	nc := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return &env{srv: ts, st: st, a: a, cfg: cfg, pan: fp, http: client, nc: nc}
}

func (e *env) get(t *testing.T, p string) (*http.Response, string) {
	t.Helper()
	resp, err := e.nc.Get(e.srv.URL + p)
	if err != nil {
		t.Fatalf("GET %s: %v", p, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

func (e *env) postForm(t *testing.T, p string, form url.Values) *http.Response {
	t.Helper()
	resp, err := e.nc.PostForm(e.srv.URL+p, form)
	if err != nil {
		t.Fatalf("POST %s: %v", p, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp
}

func (e *env) login(t *testing.T) {
	t.Helper()
	noRedirect := &http.Client{Jar: e.http.Jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	// 登录前必须先同意隐私政策与服务条款
	consent, err := noRedirect.PostForm(e.srv.URL+"/login/consent", url.Values{"agree": {"1"}})
	if err != nil {
		t.Fatalf("consent: %v", err)
	}
	defer consent.Body.Close()
	if consent.StatusCode != http.StatusFound || consent.Header.Get("Location") != "/login/baidu" {
		body, _ := io.ReadAll(consent.Body)
		t.Fatalf("consent status %d location %q: %s", consent.StatusCode, consent.Header.Get("Location"), body)
	}
	resp, err := noRedirect.Get(e.srv.URL + "/login/baidu")
	if err != nil {
		t.Fatalf("authorize: %v", err)
	}
	defer resp.Body.Close()
	_ = resp.Body.Close()
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("location: %v", err)
	}
	state := loc.Query().Get("state")
	if state == "" {
		t.Fatal("no state in authorize redirect")
	}
	cb := "/oauth/callback?code=code-1&state=" + url.QueryEscape(state)
	resp2, err := noRedirect.Get(e.srv.URL + cb)
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(resp2.Body)
		t.Fatalf("callback status %d: %s", resp2.StatusCode, body)
	}
}

// ── 用例 ────────────────────────────────────────────────

func TestLoginRequiresUserAndOAuthFlow(t *testing.T) {
	e := setup(t)

	resp, _ := e.get(t, "/")
	if resp.StatusCode != http.StatusFound || !strings.Contains(resp.Header.Get("Location"), "/login") {
		t.Fatalf("anonymous root should redirect to login, got %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}

	e.login(t)

	resp, body := e.get(t, "/")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("after login status %d", resp.StatusCode)
	}
	if !strings.Contains(body, "全部书签") {
		t.Fatalf("not the authed list page: %s", body[:min(300, len(body))])
	}
}

func TestBookmarkCRUDAndPages(t *testing.T) {
	e := setup(t)
	e.login(t)

	resp := e.postForm(t, "/bookmarks", url.Values{
		"url":   {"https://go.dev/doc/"},
		"title": {"Go 官方文档"},
		"tags":  {"go, 文档"},
	})
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("create status %d", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); strings.Contains(loc, "msg=") {
		t.Logf("create redirect -> %q", loc)
	}

	// 页面渲染包含书签
	_, body := e.get(t, "/")
	if !strings.Contains(body, "Go 官方文档") {
		t.Fatalf("list page missing bookmark")
	}

	// API 列表
	_, body = e.get(t, "/api/v1/bookmarks")
	var list struct {
		Items []struct {
			ID    string   `json:"ID"`
			Title string   `json:"Title"`
			Tags  []string `json:"Tags"`
		} `json:"items"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("decode list: %v (%s)", err, body)
	}
	if list.Total != 1 || len(list.Items) != 1 {
		t.Fatalf("api list = %s", body)
	}

	// 重复添加被去重
	e.postForm(t, "/bookmarks", url.Values{"url": {"https://go.dev/doc?utm_source=x"}, "title": {"dup"}})
	_, body = e.get(t, "/api/v1/bookmarks")
	var after struct {
		Total int `json:"total"`
	}
	_ = json.Unmarshal([]byte(body), &after)
	if after.Total != 1 {
		t.Fatalf("dedupe failed, total = %d", after.Total)
	}

	// 编辑 + 收藏 + 删除
	e.postForm(t, "/bookmarks", url.Values{
		"id": {list.Items[0].ID}, "url": {"https://go.dev/doc"}, "title": {"Go 文档（改）"}, "folder_id": {""},
	})
	_, body = e.get(t, "/")
	if !strings.Contains(body, "Go 文档（改）") {
		t.Fatalf("update not applied")
	}

	api := e.srv.URL + "/api/v1/bookmarks/" + list.Items[0].ID
	req, _ := http.NewRequest(http.MethodDelete, api, nil)
	respDel, err := e.http.Do(req)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	respDel.Body.Close()
	if respDel.StatusCode != http.StatusOK {
		t.Fatalf("delete status %d", respDel.StatusCode)
	}
	_, body = e.get(t, "/api/v1/bookmarks")
	_ = json.Unmarshal([]byte(body), &after)
	if after.Total != 0 {
		t.Fatalf("delete failed, total = %d", after.Total)
	}
}

// 所有页面都必须能渲染（模板字段缺失会在这里暴露）。
func TestAllPagesRender(t *testing.T) {
	e := setup(t)

	// 未登录时登录页可访问
	if resp, body := e.get(t, "/login"); resp.StatusCode != http.StatusOK || !strings.Contains(body, "百度") {
		t.Fatalf("login page = %d", resp.StatusCode)
	}

	// CDN/反代场景：动态页面禁止缓存，静态资源短缓存
	if resp, _ := e.get(t, "/static/app.css"); resp.Header.Get("Cache-Control") != "public, max-age=86400" {
		t.Fatalf("static cache-control = %q", resp.Header.Get("Cache-Control"))
	}

	e.login(t)
	for _, p := range []string{"/", "/clipboard", "/tools", "/files", "/settings"} {
		resp, body := e.get(t, p)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", p, resp.StatusCode, body[:min(200, len(body))])
		}
		if strings.Contains(body, "template:") || strings.Contains(body, "render error") {
			t.Fatalf("GET %s render error: %s", p, body[:min(300, len(body))])
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("GET %s cache-control = %q", p, cc)
		}
	}
}

// 目录 CRUD；编辑书签不得丢失所属目录（历史 bug）。
func TestFolderCRUDAndEditPreservesFolder(t *testing.T) {
	e := setup(t)
	e.login(t)

	resp := e.postForm(t, "/folders", url.Values{"name": {"开发"}, "parent_id": {""}})
	loc := resp.Header.Get("Location")
	parentID := strings.TrimPrefix(loc[strings.Index(loc, "folder=")+len("folder="):], "")
	if parentID == "" || strings.Contains(parentID, "msg=") {
		t.Fatalf("create folder redirect = %q", loc)
	}

	e.postForm(t, "/folders", url.Values{"name": {"Golang"}, "parent_id": {parentID}})

	// 等层级校验：父目录必须属于自己
	_, foldersBody := e.get(t, "/api/v1/folders")
	var fs struct {
		Items []struct {
			ID       string `json:"ID"`
			ParentID string `json:"ParentID"`
			Name     string `json:"Name"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(foldersBody), &fs); err != nil {
		t.Fatalf("folders json: %v (%s)", err, foldersBody)
	}
	var childID string
	for _, f := range fs.Items {
		if f.Name == "Golang" && f.ParentID == parentID {
			childID = f.ID
		}
	}
	if childID == "" {
		t.Fatalf("child folder not created: %s", foldersBody)
	}

	// 新建书签放入子目录
	e.postForm(t, "/bookmarks", url.Values{"url": {"https://go.dev/doc"}, "title": {"Go 文档"}, "folder_id": {childID}})
	_, body := e.get(t, "/api/v1/bookmarks")
	var list struct {
		Items []struct {
			ID         string `json:"ID"`
			Title      string `json:"Title"`
			FolderID   string `json:"FolderID"`
			FolderPath string `json:"FolderPath"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil || len(list.Items) != 1 {
		t.Fatalf("list: %v (%s)", err, body)
	}
	if list.Items[0].FolderID != childID || list.Items[0].FolderPath != "开发/Golang" {
		t.Fatalf("folder info = %+v", list.Items[0])
	}

	// 编辑（表单带 folder_id）后目录保持不变
	e.postForm(t, "/bookmarks", url.Values{
		"id": {list.Items[0].ID}, "url": {"https://go.dev/doc"}, "title": {"Go 文档（改）"}, "folder_id": {childID},
	})
	_, body = e.get(t, "/api/v1/bookmarks")
	_ = json.Unmarshal([]byte(body), &list)
	if list.Items[0].FolderID != childID || list.Items[0].Title != "Go 文档（改）" {
		t.Fatalf("edit lost folder: %+v", list.Items[0])
	}

	// 重命名
	e.postForm(t, "/folders/"+childID+"/rename", url.Values{"name": {"Go 语言"}})
	_, body = e.get(t, "/api/v1/bookmarks")
	_ = json.Unmarshal([]byte(body), &list)
	if list.Items[0].FolderPath != "开发/Go 语言" {
		t.Fatalf("rename not reflected: %q", list.Items[0].FolderPath)
	}

	// 删除父目录：子目录上提，书签保留
	e.postForm(t, "/folders/"+parentID+"/delete", url.Values{})
	_, body = e.get(t, "/api/v1/bookmarks")
	_ = json.Unmarshal([]byte(body), &list)
	if len(list.Items) != 1 || list.Items[0].FolderID != childID {
		t.Fatalf("bookmark lost after folder delete: %s", body)
	}

	// 越权：用另一个用户创建目录时引用他人父目录 → 400
	uid2, err := e.st.UpsertUser(ctx(t), "uk-other2", "用户二", []byte("a"), []byte("r"), 0)
	if err != nil {
		t.Fatalf("user2: %v", err)
	}
	tok2, _ := e.a.IssueAPIToken(ctx(t), uid2, "test")
	payload, _ := json.Marshal(map[string]string{"name": "偷来的", "parent_id": parentID})
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/api/v1/folders", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+tok2)
	req.Header.Set("Content-Type", "application/json")
	respX, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatalf("cross parent: %v", err)
	}
	defer respX.Body.Close()
	if respX.StatusCode != http.StatusBadRequest {
		t.Fatalf("cross-user parent status = %d, want 400", respX.StatusCode)
	}
}

func TestClipboardToolsAndSettings(t *testing.T) {
	e := setup(t)
	e.login(t)

	e.postForm(t, "/clipboard/text", url.Values{"content": {"hello 剪贴板"}})
	_, body := e.get(t, "/api/v1/clipboard")
	if !strings.Contains(body, "hello 剪贴板") {
		t.Fatalf("clipboard api missing entry: %s", body)
	}

	e.postForm(t, "/tools", url.Values{"name": {"Excalidraw"}, "url": {"https://excalidraw.com"}})
	_, body = e.get(t, "/api/v1/tools")
	if !strings.Contains(body, "Excalidraw") {
		t.Fatalf("tools api missing entry: %s", body)
	}

	resp, body := e.get(t, "/settings")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "设置") {
		t.Fatalf("settings page %d", resp.StatusCode)
	}

	// API Token 发放（扩展用）
	respTok, err := e.http.Post(e.srv.URL+"/settings/token", "application/json", nil)
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}
	defer respTok.Body.Close()
	var tok struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(respTok.Body).Decode(&tok)
	if !strings.HasPrefix(tok.Token, "bmt_") {
		t.Fatalf("bad token: %q", tok.Token)
	}

	// 用 Bearer 访问 API（模拟扩展）
	req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/api/v1/bookmarks", nil)
	req.Header.Set("Authorization", "Bearer "+tok.Token)
	anon := &http.Client{}
	respAPI, err := anon.Do(req)
	if err != nil {
		t.Fatalf("bearer request: %v", err)
	}
	defer respAPI.Body.Close()
	if respAPI.StatusCode != http.StatusOK {
		t.Fatalf("bearer status %d", respAPI.StatusCode)
	}
}

func TestExportImportRoundTrip(t *testing.T) {
	e := setup(t)
	e.login(t)

	e.postForm(t, "/bookmarks", url.Values{"url": {"https://example.com/one"}, "title": {"第一条"}})
	e.postForm(t, "/bookmarks", url.Values{"url": {"https://example.com/two"}, "title": {"第二条"}})

	resp, body := e.get(t, "/export?format=html")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "NETSCAPE-Bookmark-file-1") {
		t.Fatalf("export html status %d", resp.StatusCode)
	}

	// 导入刚才导出的文件：全部重复，应跳过
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "bookmarks.html")
	_, _ = fw.Write([]byte(body))
	_ = mw.Close()
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/import", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	respImp, err := e.nc.Do(req)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	respImp.Body.Close()
	if respImp.StatusCode != http.StatusFound {
		t.Fatalf("import status %d", respImp.StatusCode)
	}
	_, listBody := e.get(t, "/api/v1/bookmarks")
	var list struct {
		Total int `json:"total"`
	}
	_ = json.Unmarshal([]byte(listBody), &list)
	if list.Total != 2 {
		t.Fatalf("import should skip duplicates, total = %d", list.Total)
	}
}

func TestChunkedUploadFlow(t *testing.T) {
	e := setup(t)
	e.login(t)

	size := int64(5<<20 + 10) // 2 片
	payload, _ := json.Marshal(map[string]any{"path": "big.bin", "size": size})
	resp, err := e.http.Post(e.srv.URL+"/api/v1/uploads", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("create upload: %v", err)
	}
	defer resp.Body.Close()
	var created struct {
		ID      string `json:"id"`
		Path    string `json:"path"`
		Total   int    `json:"total_blocks"`
		BlockSz int    `json:"block_size"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatalf("decode upload: %v", err)
	}
	if created.ID == "" || created.Total != 2 || created.BlockSz != 4<<20 {
		t.Fatalf("upload meta = %+v", created)
	}

	data := bytes.Repeat([]byte("z"), int(size))
	for seq := 0; seq < created.Total; seq++ {
		start := seq * created.BlockSz
		end := start + created.BlockSz
		if end > len(data) {
			end = len(data)
		}
		req, _ := http.NewRequest(http.MethodPost,
			fmt.Sprintf("%s/api/v1/uploads/%s/block?seq=%d", e.srv.URL, created.ID, seq),
			bytes.NewReader(data[start:end]))
		req.Header.Set("Content-Type", "application/octet-stream")
		br, err := e.http.Do(req)
		if err != nil {
			t.Fatalf("block %d: %v", seq, err)
		}
		if br.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(br.Body)
			br.Body.Close()
			t.Fatalf("block %d status %d: %s", seq, br.StatusCode, b)
		}
		br.Body.Close()
	}

	respC, err := e.http.Post(fmt.Sprintf("%s/api/v1/uploads/%s/complete", e.srv.URL, created.ID), "application/json", nil)
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	defer respC.Body.Close()
	if respC.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(respC.Body)
		t.Fatalf("complete status %d: %s", respC.StatusCode, b)
	}

	e.pan.mu.Lock()
	got := e.pan.files[created.Path]
	e.pan.mu.Unlock()
	if len(got) != int(size) {
		t.Fatalf("uploaded file size = %d, want %d", len(got), size)
	}
}

func TestCrossUserIsolation(t *testing.T) {
	e := setup(t)
	e.login(t)
	e.postForm(t, "/bookmarks", url.Values{"url": {"https://secret.example.com"}, "title": {"私有书签"}})

	// 第二个用户（直接写库 + 发 token），不应看到第一个用户的数据
	uid2, err := e.st.UpsertUser(ctx(t), "uk-other", "另一个用户", []byte("a"), []byte("r"), 0)
	if err != nil {
		t.Fatalf("upsert user2: %v", err)
	}
	tok2, err := e.a.IssueAPIToken(ctx(t), uid2, "test")
	if err != nil {
		t.Fatalf("issue token2: %v", err)
	}
	req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/api/v1/bookmarks", nil)
	req.Header.Set("Authorization", "Bearer "+tok2)
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatalf("user2 list: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(body), "secret.example.com") {
		t.Fatalf("cross-user leak: %s", body)
	}

	// 越权删除也应失败
	_, own := e.get(t, "/api/v1/bookmarks")
	var list struct {
		Items []struct{ ID string } `json:"items"`
	}
	_ = json.Unmarshal([]byte(own), &list)
	if len(list.Items) == 0 {
		t.Fatalf("expected one bookmark for user1, got: %s", own)
	}
	reqDel, _ := http.NewRequest(http.MethodDelete, e.srv.URL+"/api/v1/bookmarks/"+list.Items[0].ID, nil)
	reqDel.Header.Set("Authorization", "Bearer "+tok2)
	rd, err := (&http.Client{}).Do(reqDel)
	if err != nil {
		t.Fatalf("cross delete: %v", err)
	}
	rd.Body.Close()
	if rd.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-user delete status = %d, want 404", rd.StatusCode)
	}
}

func ctx(t *testing.T) context.Context {
	t.Helper()
	return context.Background()
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// ── 网盘文件：增删改查与完整性校验 ──────────────────────

func (e *env) postMultipart(t *testing.T, p, field, filename string, data []byte) *http.Response {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile(field, filename)
	if err != nil {
		t.Fatalf("multipart: %v", err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatalf("multipart write: %v", err)
	}
	_ = mw.Close()
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+p, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := e.nc.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", p, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp
}

// 上传 → 下载必须逐字节一致；校验接口能发现被篡改的文件。
func TestClipboardFileIntegrity(t *testing.T) {
	e := setup(t)
	e.login(t)

	raw := make([]byte, 64<<10)
	for i := range raw {
		raw[i] = byte(i * 7 % 251)
	}
	resp := e.postMultipart(t, "/clipboard/file", "file", "blob.bin", raw)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("upload status %d", resp.StatusCode)
	}

	entries, err := e.st.ListClipboard(context.Background(), 1, 10)
	if err != nil {
		t.Fatalf("list clipboard: %v", err)
	}
	var file *model.ClipboardEntry
	for i := range entries {
		if entries[i].Type == "file" {
			file = &entries[i]
			break
		}
	}
	if file == nil {
		t.Fatal("剪贴板里没有文件记录")
	}
	if file.Sha256 == "" {
		t.Fatal("上传时没有记录 SHA-256")
	}

	// 下载：先 302 到网盘直链（dlink），浏览器直连取回的内容必须与上传字节完全一致
	dl, _ := e.get(t, "/files/download?path="+url.QueryEscape(file.Content))
	if dl.StatusCode != http.StatusFound {
		t.Fatalf("download status %d, want 302", dl.StatusCode)
	}
	dlink := dl.Header.Get("Location")
	if dlink == "" {
		t.Fatal("302 缺少 Location（dlink）")
	}
	followed, err := e.nc.Get(dlink)
	if err != nil {
		t.Fatalf("follow dlink: %v", err)
	}
	defer followed.Body.Close()
	fbody, _ := io.ReadAll(followed.Body)
	if followed.StatusCode != http.StatusOK {
		t.Fatalf("dlink status %d", followed.StatusCode)
	}
	if !bytes.Equal(fbody, raw) {
		t.Fatalf("下载内容与上传不一致: got %d bytes", len(fbody))
	}

	// 校验：应通过
	vr := e.postForm(t, "/clipboard/"+file.ID+"/verify", nil)
	loc, _ := url.Parse(vr.Header.Get("Location"))
	if !strings.Contains(loc.Query().Get("msg"), "校验通过") {
		t.Fatalf("校验未通过: %s", loc)
	}

	// 模拟网盘侧被篡改：校验必须报错
	e.pan.mu.Lock()
	e.pan.files[file.Content] = []byte("tampered")
	e.pan.mu.Unlock()
	vr2 := e.postForm(t, "/clipboard/"+file.ID+"/verify", nil)
	loc2, _ := url.Parse(vr2.Header.Get("Location"))
	if !strings.Contains(loc2.Query().Get("msg"), "校验失败") {
		t.Fatalf("篡改未被发现: %s", loc2)
	}
}

// 网盘文件管理：新建 / 重命名 / 移动 / 删除，以及路径穿越必须被拒。
func TestFileManagement(t *testing.T) {
	e := setup(t)
	e.login(t)
	root := "/apps/我的书签/88888"
	files := root + "/files"

	if resp := e.postForm(t, "/files/mkdir", url.Values{"dir": {files}, "name": {"docs"}}); resp.StatusCode != http.StatusFound {
		t.Fatalf("mkdir status %d", resp.StatusCode)
	}
	_, body := e.get(t, "/files?dir="+url.QueryEscape(files))
	if !strings.Contains(body, "docs") {
		t.Fatal("新建的文件夹没有出现在列表里")
	}

	if resp := e.postForm(t, "/files/rename", url.Values{"path": {files + "/docs"}, "name": {"docs2"}}); resp.StatusCode != http.StatusFound {
		t.Fatalf("rename status %d", resp.StatusCode)
	}
	_, body = e.get(t, "/files?dir="+url.QueryEscape(files))
	if !strings.Contains(body, "docs2") || strings.Contains(body, ">docs<") {
		t.Fatal("重命名没有生效")
	}

	if resp := e.postForm(t, "/files/move", url.Values{"path": {files + "/docs2"}, "dest": {root}}); resp.StatusCode != http.StatusFound {
		t.Fatalf("move status %d", resp.StatusCode)
	}
	_, body = e.get(t, "/files?dir="+url.QueryEscape(root))
	if !strings.Contains(body, "docs2") {
		t.Fatal("移动没有生效")
	}

	if resp := e.postForm(t, "/files/delete", url.Values{"path": {root + "/docs2"}}); resp.StatusCode != http.StatusFound {
		t.Fatalf("delete status %d", resp.StatusCode)
	}
	_, body = e.get(t, "/files?dir="+url.QueryEscape(root))
	if strings.Contains(body, "docs2") {
		t.Fatal("删除没有生效")
	}

	// 路径穿越：必须 403，且不能影响根目录外的东西
	if resp := e.postForm(t, "/files/delete", url.Values{"path": {"/etc/passwd"}}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("越界删除应 403，实际 %d", resp.StatusCode)
	}
	if resp := e.postForm(t, "/files/mkdir", url.Values{"dir": {"/apps/别人的目录"}, "name": {"x"}}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("越界新建应 403，实际 %d", resp.StatusCode)
	}
}

// 批量复制/剪切/删除（网盘文件管理）
func TestFileBatchOperations(t *testing.T) {
	e := setup(t)
	e.login(t)
	root := "/apps/我的书签/88888"
	src, dst := root+"/src", root+"/dst"
	_ = e.postForm(t, "/files/mkdir", url.Values{"dir": {root}, "name": {"src"}})
	_ = e.postForm(t, "/files/mkdir", url.Values{"dir": {root}, "name": {"dst"}})

	e.pan.mu.Lock()
	e.pan.files[src+"/a.txt"] = []byte("a")
	e.pan.files[src+"/b.txt"] = []byte("b")
	e.pan.mu.Unlock()

	// 批量复制到 dst
	resp := e.postForm(t, "/files/paste", url.Values{
		"mode": {"copy"}, "dest": {dst}, "paths": {src + "/a.txt", src + "/b.txt"},
	})
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("paste copy status %d", resp.StatusCode)
	}
	e.pan.mu.Lock()
	_, srcA := e.pan.files[src+"/a.txt"]
	_, dstA := e.pan.files[dst+"/a.txt"]
	_, dstB := e.pan.files[dst+"/b.txt"]
	e.pan.mu.Unlock()
	if !srcA || !dstA || !dstB {
		t.Fatalf("复制结果不对: srcA=%v dstA=%v dstB=%v", srcA, dstA, dstB)
	}

	// 批量剪切（移动）回根目录
	resp = e.postForm(t, "/files/paste", url.Values{
		"mode": {"move"}, "dest": {root}, "paths": {dst + "/a.txt", dst + "/b.txt"},
	})
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("paste move status %d", resp.StatusCode)
	}
	e.pan.mu.Lock()
	_, movedA := e.pan.files[root+"/a.txt"]
	_, movedB := e.pan.files[root+"/b.txt"]
	_, stillA := e.pan.files[dst+"/a.txt"]
	e.pan.mu.Unlock()
	if !movedA || !movedB || stillA {
		t.Fatalf("剪切结果不对: a=%v b=%v stillAtSrc=%v", movedA, movedB, stillA)
	}

	// 批量删除
	resp = e.postForm(t, "/files/delete", url.Values{
		"paths": {root + "/a.txt", root + "/b.txt"}, "back": {root},
	})
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("batch delete status %d", resp.StatusCode)
	}
	e.pan.mu.Lock()
	_, aLeft := e.pan.files[root+"/a.txt"]
	_, bLeft := e.pan.files[root+"/b.txt"]
	e.pan.mu.Unlock()
	if aLeft || bLeft {
		t.Fatal("批量删除没有生效")
	}

	// 不能把目录移动到自己的子目录
	resp = e.postForm(t, "/files/paste", url.Values{
		"mode": {"move"}, "dest": {src + "/sub"}, "paths": {src},
	})
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if !strings.Contains(loc.Query().Get("msg"), "子目录") {
		t.Fatalf("应拒绝移动到自身子目录，实际: %s", loc)
	}
}

// 目录参数必须是本人根目录之内的完整路径：前缀相同也不算。
func TestFilesPageRejectsSiblingPrefix(t *testing.T) {
	e := setup(t)
	e.login(t)
	evil := "/apps/我的书签/888880"
	e.pan.mu.Lock()
	e.pan.dirs[evil] = true
	e.pan.files[evil+"/secret.txt"] = []byte("other-user")
	e.pan.mu.Unlock()

	resp, body := e.get(t, "/files?dir="+url.QueryEscape(evil))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if strings.Contains(body, "secret.txt") {
		t.Fatal("目录边界被绕过：读到了本人根目录之外的文件")
	}
}

// 302 直连拿不到 Content-Disposition；200 直出内容的流式回退路径仍要用 RFC 5987 编码中文文件名。
func TestFileDownloadChineseFilename(t *testing.T) {
	e := setup(t)
	e.login(t)
	e.pan.setForceStream(true) // 强制走“200 直出内容 → 流式转发”回退路径
	raw := []byte("hello-download")
	resp := e.postMultipart(t, "/clipboard/file", "file", "中文 名称.bin", raw)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("upload status %d", resp.StatusCode)
	}
	entries, err := e.st.ListClipboard(context.Background(), 1, 10)
	if err != nil || len(entries) == 0 {
		t.Fatalf("no clipboard entry: %v", err)
	}
	dl, _ := e.get(t, "/files/download?path="+url.QueryEscape(entries[0].Content))
	if dl.StatusCode != http.StatusOK {
		t.Fatalf("download status %d", dl.StatusCode)
	}
	cd := dl.Header.Get("Content-Disposition")
	if !strings.Contains(strings.ToLower(cd), "filename*=") {
		t.Fatalf("中文文件名应使用 filename* 编码，实际: %q", cd)
	}
}

// 超过 20MB 的剪贴板文件要在解析阶段就被拒绝（不能先落盘整包）。
func TestClipboardFileTooLarge(t *testing.T) {
	e := setup(t)
	e.login(t)
	big := make([]byte, 21<<20)
	resp := e.postMultipart(t, "/clipboard/file", "file", "big.bin", big)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status %d", resp.StatusCode)
	}
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if !strings.Contains(loc.Query().Get("msg"), "20MB") {
		t.Fatalf("应提示超过 20MB，实际: %s", loc)
	}
}

// 新用户（没有任何文件夹）也必须能看到“新建文件夹”入口。
func TestNewUserCanCreateFolderEntry(t *testing.T) {
	e := setup(t)
	e.login(t)
	resp, body := e.get(t, "/")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if !strings.Contains(body, "新建文件夹") {
		t.Fatal("没有文件夹时侧栏缺少“新建文件夹”入口")
	}
}

// 上传到子目录时必须落在子目录，而不是被压平到 files 根目录。
func TestUploadKeepsSubdirectory(t *testing.T) {
	e := setup(t)
	e.login(t)
	users, err := e.st.AllUserIDs(context.Background())
	if err != nil || len(users) == 0 {
		t.Fatalf("users: %v", err)
	}
	u, err := e.st.GetUser(context.Background(), users[0])
	if err != nil {
		t.Fatalf("get user: %v", err)
	}
	filesDir := "/apps/我的书签/" + u.BaiduUK + "/files"
	sub := filesDir + "/docs"
	e.pan.mu.Lock()
	e.pan.dirs[filesDir] = true
	e.pan.dirs[sub] = true
	e.pan.mu.Unlock()

	payload, _ := json.Marshal(map[string]any{"path": sub + "/note.txt", "size": 10})
	resp, err := e.nc.Post(e.srv.URL+"/api/v1/uploads", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	var out struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode: %v (%s)", err, body)
	}
	if !strings.HasPrefix(out.Path, sub+"/") {
		t.Fatalf("上传路径应保留子目录，实际: %s", out.Path)
	}
}

// 设置页必须提供冲突处理入口（以本地覆盖网盘 / 以网盘覆盖本地）。
func TestSettingsShowsConflictActions(t *testing.T) {
	e := setup(t)
	e.login(t)
	resp, body := e.get(t, "/settings")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	for _, want := range []string{"冲突处理", "以本地覆盖网盘", "以网盘覆盖本地", "name=\"action\" value=\"push\"", "name=\"action\" value=\"pull\""} {
		if !strings.Contains(body, want) {
			t.Fatalf("设置页缺少 %q", want)
		}
	}
}

// 隐私政策与服务条款是公开页面：匿名可访问，登录后侧栏带账号信息。
func TestPrivacyAndTermsPublic(t *testing.T) {
	e := setup(t)
	for _, p := range []string{"/privacy", "/terms"} {
		resp, body := e.get(t, p)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status %d", p, resp.StatusCode)
		}
		if !strings.Contains(body, "admin@example.com") {
			t.Fatalf("%s 缺少联系邮箱", p)
		}
		if strings.Contains(body, "e7e7e7") {
			t.Fatalf("%s 不应出现仓库地址", p)
		}
	}

	e.login(t)
	_, body2 := e.get(t, "/privacy")
	if !strings.Contains(body2, "已同步") && !strings.Contains(body2, "首次同步中") {
		t.Fatal("登录后访问隐私政策应带侧栏账号信息")
	}
	if !strings.Contains(body2, "隐私政策") {
		t.Fatal("登录后页面内容缺失")
	}
}

// 未同意隐私政策/服务条款时，不能进入百度授权。
func TestLoginRequiresConsent(t *testing.T) {
	e := setup(t)
	noRedirect := &http.Client{Jar: e.http.Jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	// 直接访问 /login/baidu：弹回登录页并带错误提示
	resp, err := noRedirect.Get(e.srv.URL + "/login/baidu")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(resp.Header.Get("Location"), "/login?error=") {
		t.Fatalf("未同意时应弹回 /login，实际 %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}

	// 未勾选提交：同样弹回
	resp2, err := noRedirect.PostForm(e.srv.URL+"/login/consent", url.Values{})
	if err != nil {
		t.Fatalf("consent empty: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusFound || !strings.HasPrefix(resp2.Header.Get("Location"), "/login?error=") {
		t.Fatalf("空提交应弹回，实际 %d %s", resp2.StatusCode, resp2.Header.Get("Location"))
	}

	// 勾选同意：放行到百度授权
	resp3, err := noRedirect.PostForm(e.srv.URL+"/login/consent", url.Values{"agree": {"1"}})
	if err != nil {
		t.Fatalf("consent: %v", err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusFound || resp3.Header.Get("Location") != "/login/baidu" {
		t.Fatalf("同意后应放行，实际 %d %s", resp3.StatusCode, resp3.Header.Get("Location"))
	}
	resp4, err := noRedirect.Get(e.srv.URL + "/login/baidu")
	if err != nil {
		t.Fatalf("start after consent: %v", err)
	}
	resp4.Body.Close()
	if resp4.StatusCode != http.StatusFound || !strings.Contains(resp4.Header.Get("Location"), "/oauth/2.0/authorize") {
		t.Fatalf("同意后应跳转百度授权，实际 %d %s", resp4.StatusCode, resp4.Header.Get("Location"))
	}

	// 登录页要展示勾选框与两份文档链接
	_, body := e.get(t, "/login")
	for _, want := range []string{"name=\"agree\"", "/privacy", "/terms", "我已阅读并同意"} {
		if !strings.Contains(body, want) {
			t.Fatalf("登录页缺少 %q", want)
		}
	}
}

// gzip：text/html / application/json 压缩，静态资源与 302 不压缩，未协商不压。
func TestGzipCompression(t *testing.T) {
	e := setup(t)
	do := func(p string, gz bool) *http.Response {
		req, err := http.NewRequest(http.MethodGet, e.srv.URL+p, nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		if gz {
			req.Header.Set("Accept-Encoding", "gzip")
		}
		resp, err := e.nc.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	// 登录页 HTML：压缩
	resp := do("/login", true)
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("login Content-Encoding = %q", resp.Header.Get("Content-Encoding"))
	}
	if !strings.Contains(resp.Header.Get("Vary"), "Accept-Encoding") {
		t.Fatalf("login Vary = %q", resp.Header.Get("Vary"))
	}
	head, _ := io.ReadAll(io.LimitReader(resp.Body, 2))
	if len(head) != 2 || head[0] != 0x1f || head[1] != 0x8b {
		t.Fatal("响应体不是 gzip 流")
	}
	// 静态 css：不压缩
	if resp := do("/static/app.css", true); resp.Header.Get("Content-Encoding") == "gzip" {
		t.Fatal("static app.css 不应压缩")
	}
	// JSON health：压缩
	if resp := do("/api/v1/health", true); resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("health Content-Encoding = %q", resp.Header.Get("Content-Encoding"))
	}
	// 未登录访问 / → 302：不压缩
	if resp := do("/", true); resp.StatusCode == http.StatusFound && resp.Header.Get("Content-Encoding") == "gzip" {
		t.Fatal("302 不应压缩")
	}
	// 未协商 gzip：无 Content-Encoding
	if resp := do("/login", false); resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("未协商时不应有 Content-Encoding: %q", resp.Header.Get("Content-Encoding"))
	}
}

// 保存书签时标题留空 → 重定向带 autofill=<id>，供前端保存后自动补全。
func TestSaveRedirectAutofill(t *testing.T) {
	e := setup(t)
	e.login(t)
	resp := e.postForm(t, "/bookmarks", url.Values{
		"url": {"https://auto.example.com/page"},
	})
	loc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusFound || !strings.Contains(loc, "autofill=") {
		t.Fatalf("标题留空的重定向应带 autofill，实际 %d %s", resp.StatusCode, loc)
	}
	id := strings.Split(strings.Split(loc, "autofill=")[1], "&")[0]
	dec, _ := url.QueryUnescape(id)
	// API 能查到该书签
	res, err := e.nc.Get(e.srv.URL + "/api/v1/bookmarks/" + url.PathEscape(dec))
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("autofill 的书签应存在，实际 %d", res.StatusCode)
	}
}

// /api/v1/metadata：服务端兜底抓取标题与描述。
func TestMetadataEndpoint(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<html><head>
			<meta property="og:title" content="测试标题">
			<meta property="og:description" content="测试描述">
			</head><body>hello</body></html>`)
	}))
	defer page.Close()

	e := setup(t)
	e.login(t)
	payload, _ := json.Marshal(map[string]string{"url": page.URL + "/doc"})
	resp, err := e.nc.Post(e.srv.URL+"/api/v1/metadata", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	var out struct{ Title, Description string }
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode: %v (%s)", err, body)
	}
	if out.Title != "测试标题" || out.Description != "测试描述" {
		t.Fatalf("抓取结果不符: %+v", out)
	}
}

// PATCH /api/v1/bookmarks/{id}：只更新传入且非空的字段。
func TestPatchBookmarkMeta(t *testing.T) {
	e := setup(t)
	e.login(t)
	payload, _ := json.Marshal(map[string]any{"url": "https://patch.example.com/", "title": ""})
	resp, err := e.nc.Post(e.srv.URL+"/api/v1/bookmarks", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var created struct{ ID string }
	_ = json.Unmarshal(body, &created)
	if created.ID == "" {
		t.Fatalf("创建失败: %s", body)
	}

	patch, _ := json.Marshal(map[string]string{"title": "补全的标题", "description": "补全的描述"})
	req2, err := http.NewRequest(http.MethodPatch,
		e.srv.URL+"/api/v1/bookmarks/"+url.PathEscape(created.ID), bytes.NewReader(patch))
	if err != nil {
		t.Fatalf("patch req: %v", err)
	}
	req2.Header.Set("Content-Type", "application/json")
	res2, err := e.nc.Do(req2)
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	defer res2.Body.Close()
	if res2.StatusCode != http.StatusOK {
		b2, _ := io.ReadAll(res2.Body)
		t.Fatalf("patch status %d: %s", res2.StatusCode, b2)
	}

	res3, err := e.nc.Get(e.srv.URL + "/api/v1/bookmarks/" + url.PathEscape(created.ID))
	if err != nil {
		t.Fatalf("get after patch: %v", err)
	}
	defer res3.Body.Close()
	b3, _ := io.ReadAll(res3.Body)
	if !strings.Contains(string(b3), "补全的标题") || !strings.Contains(string(b3), "补全的描述") {
		t.Fatalf("PATCH 未生效: %s", b3)
	}
}

// 扩展下载包：Chrome 版原样打包，Firefox 版 manifest 做 MV3 兼容改写。
func TestExtensionDownload(t *testing.T) {
	e := setup(t)
	readZip := func(browser string) map[string][]byte {
		resp, err := e.nc.Get(e.srv.URL + "/extension/download/" + browser)
		if err != nil {
			t.Fatalf("download %s: %v", browser, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status %d", browser, resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/zip" {
			t.Fatalf("%s content-type %q", browser, ct)
		}
		body, _ := io.ReadAll(resp.Body)
		zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		if err != nil {
			t.Fatalf("%s unzip: %v", browser, err)
		}
		out := map[string][]byte{}
		for _, f := range zr.File {
			rc, _ := f.Open()
			data, _ := io.ReadAll(rc)
			_ = rc.Close()
			out[f.Name] = data
		}
		return out
	}

	chrome := readZip("chrome")
	for _, name := range []string{"manifest.json", "popup.html", "background.js", "sitesync.js", "icons/icon128.png"} {
		if _, ok := chrome[name]; !ok {
			t.Fatalf("chrome 包缺少 %s", name)
		}
	}
	if !strings.Contains(string(chrome["manifest.json"]), "service_worker") {
		t.Fatal("chrome manifest 应保留 service_worker")
	}

	firefox := readZip("firefox")
	var fm map[string]any
	if err := json.Unmarshal(firefox["manifest.json"], &fm); err != nil {
		t.Fatalf("firefox manifest json: %v", err)
	}
	if _, ok := fm["background"].(map[string]any)["scripts"]; !ok {
		t.Fatal("firefox manifest 缺少 background.scripts")
	}
	if _, ok := fm["browser_specific_settings"]; !ok {
		t.Fatal("firefox manifest 缺少 browser_specific_settings")
	}
}

// 一键连接页：登录后签发 Token 并渲染站点桥 payload。
func TestExtensionConnectPage(t *testing.T) {
	e := setup(t)
	resp, _ := e.get(t, "/extension/connect")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("未登录应跳登录页，实际 %d", resp.StatusCode)
	}
	e.login(t)
	resp2, body := e.get(t, "/extension/connect")
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp2.StatusCode)
	}
	for _, want := range []string{"__bmConnect", "bmt_", "连接浏览器插件"} {
		if !strings.Contains(body, want) {
			t.Fatalf("连接页缺少 %q", want)
		}
	}
}

// 直连 Token 生命周期：真实可用、重复连接只保留一个活跃凭据、连接页禁缓存。
func TestExtensionConnectTokenLifecycle(t *testing.T) {
	e := setup(t)
	e.login(t)

	resp, body := e.get(t, "/extension/connect")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("连接页应 no-store，实际 %q", cc)
	}
	// 提取页面里签发的 Token
	idx := strings.Index(body, "bmt_")
	if idx < 0 {
		t.Fatalf("连接页未包含 Token")
	}
	token := body[idx : idx+40]

	// 该 Token 必须真实可用（登录门槛的最终证明）
	req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/api/v1/bookmarks", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := e.nc.Do(req)
	if err != nil {
		t.Fatalf("api: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("直连 Token 调 API 失败 %d: %s", res.StatusCode, b)
	}

	// 再次连接：旧的同标签 Token 应被吊销，只剩一个
	e.get(t, "/extension/connect")
	uids, _ := e.st.AllUserIDs(context.Background())
	labels, err := e.st.ListAPITokens(context.Background(), uids[0])
	if err != nil {
		t.Fatalf("list tokens: %v", err)
	}
	n := 0
	for _, l := range labels {
		if l == "浏览器插件" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("重复连接后应只保留 1 个连接 Token，实际 %d（全部: %v）", n, labels)
	}
}

// 分享：创建（标签）→ 访客未登录 302 → 登录后密码错误被拒 → 正确密码进入并计入「分享给我」。
func TestShareTagFlow(t *testing.T) {
	e := setup(t)
	e.login(t)

	// 建一条带标签的书签 + 创建分享
	payload, _ := json.Marshal(map[string]any{"url": "https://share.example.com/a", "title": "", "tags": []string{"好站"}})
	resp, err := e.nc.Post(e.srv.URL+"/api/v1/bookmarks", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("create bookmark: %v", err)
	}
	resp.Body.Close()
	resp2 := e.postForm(t, "/shares/create", url.Values{"kind": {"tag"}, "tag_name": {"好站"}})
	loc := resp2.Header.Get("Location")
	if resp2.StatusCode != http.StatusFound || !strings.Contains(loc, "/shares") {
		t.Fatalf("创建分享应跳回 /shares，实际 %d %s", resp2.StatusCode, loc)
	}

	uids, _ := e.st.AllUserIDs(context.Background())
	_, page := e.get(t, "/shares")
	sharesDb, _ := e.st.ListShares(context.Background(), uids[0])
	t.Logf("数据库分享数=%d 页含空态=%v 页长=%d", len(sharesDb), strings.Contains(page, "还没有分享"), len(page))
	slugIdx := strings.Index(page, "/s/")
	if slugIdx < 0 {
		snippet := page
		if len(snippet) > 500 {
			snippet = snippet[:500]
		}
		t.Fatalf("我的分享页未显示链接，页面片段: %s", snippet)
	}
	slug := page[slugIdx+3 : slugIdx+13]
	pwIdx := strings.Index(page, "value=")
	_ = pwIdx

	// 访问页：密码错误被拒
	res3 := e.postForm(t, "/s/"+slug, url.Values{"pw": {"wrong"}})
	if res3.StatusCode != http.StatusFound || !strings.Contains(res3.Header.Get("Location"), "msg=") {
		t.Fatalf("错误密码应被拒，实际 %d %s", res3.StatusCode, res3.Header.Get("Location"))
	}

	// 从 store 拿真实密码（页面里可复制）
	shares, _ := e.st.ListShares(context.Background(), uids[0])
	if len(shares) == 0 {
		t.Fatal("分享未入库")
	}
	realPW := shares[0].Password

	// 正确密码 → 内容展示 + 记录接收
	resp4 := e.postForm(t, "/s/"+slug, url.Values{"pw": {realPW}})
	if resp4.StatusCode != http.StatusFound {
		t.Fatalf("正确密码应进入内容页，实际 %d", resp4.StatusCode)
	}
	_, body := e.get(t, "/s/"+slug)
	if !strings.Contains(body, "share.example.com") && !strings.Contains(body, "好站") {
		t.Fatalf("分享内容未展示书签: %s", body[:min(len(body), 300)])
	}
	received, _ := e.st.ListReceived(context.Background(), uids[0])
	if len(received) != 1 || received[0].Kind != "tag" {
		t.Fatalf("分享给我列表未记录: %+v", received)
	}

	// 剪贴板类型被拒绝
	resp5 := e.postForm(t, "/shares/create", url.Values{"kind": {"clipboard"}, "ref": {"x"}})
	if resp5.StatusCode == http.StatusFound && strings.Contains(resp5.Header.Get("Location"), "msg=") == false {
		t.Fatal("clipboard 分享应被拒绝")
	}
}

// 网盘分享：路径越界拒绝（下载与浏览都必须圈在分享路径内）。
func TestShareFileBoundary(t *testing.T) {
	e := setup(t)
	e.login(t)

	uids, _ := e.st.AllUserIDs(context.Background())
	uid := uids[0]
	filesDir, err := testFilesDir(t, e)
	if err != nil {
		t.Fatalf("paths: %v", err)
	}
	shareRef := filepath.Join(filesDir, "docs")
	pslug := "tsxxxxxxxx"
	pw := "A7B8C9"
	id, err := e.st.CreateShare(context.Background(), uid, "file", shareRef, pslug, pw)
	if err != nil {
		t.Fatalf("create share: %v", err)
	}
	shares, _ := e.st.ListShares(context.Background(), uid)
	var slug string
	for _, s := range shares {
		if s.ID == id {
			slug = s.Slug
		}
	}

	// 种 cookie 后越界下载必须 403
	url1 := e.srv.URL + "/s/" + slug + "/download?path=" + url.QueryEscape("../../bookmarks.json")
	req, _ := http.NewRequest(http.MethodGet, url1, nil)
	req.AddCookie(&http.Cookie{Name: "bm_share_" + slug, Value: pw})
	req.Header.Set("Cookie", "bm_share_"+slug+"="+pw)
	res, err := e.nc.Do(req)
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("越界下载应 403，实际 %d: %s", res.StatusCode, b)
	}
}

// testFilesDir 返回测试用户的网盘 files 目录。
func testFilesDir(t *testing.T, e *env) (string, error) {
	t.Helper()
	users, err := e.st.AllUserIDs(context.Background())
	if err != nil {
		return "", err
	}
	u, err := e.st.GetUser(context.Background(), users[0])
	if err != nil {
		return "", err
	}
	return "/apps/我的书签/" + u.BaiduUK + "/files", nil
}

// testFilesDir 返回测试用户的网盘 files 目录。

// 书签分享：AJAX 创建 → 密码门 → 正确密码进入 → 接收方记录。
func TestShareBookmarkFlow(t *testing.T) {
	e := setup(t)
	e.login(t)

	payload, _ := json.Marshal(map[string]any{"url": "https://bm-share.example.com/x", "title": "单条分享", "tags": []string{}})
	resp, err := e.nc.Post(e.srv.URL+"/api/v1/bookmarks", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("create bookmark: %v", err)
	}
	var created struct {
		ID string `json:"id"`
	}
	json.NewDecoder(resp.Body).Decode(&created)
	resp.Body.Close()
	if created.ID == "" {
		t.Fatal("书签创建失败，无 ID")
	}

	// AJAX 创建分享：应返回 JSON（url + password）
	fd := url.Values{"kind": {"bookmark"}, "bookmark_id": {created.ID}, "ajax": {"1"}}
	res, err := e.nc.PostForm(e.srv.URL+"/shares/create", fd)
	if err != nil {
		t.Fatalf("share create: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("AJAX 创建分享应 200，实际 %d: %s", res.StatusCode, b)
	}
	var out struct {
		URL      string `json:"url"`
		Password string `json:"password"`
		Slug     string `json:"slug"`
	}
	json.NewDecoder(res.Body).Decode(&out)
	if out.URL == "" || out.Password == "" || out.Slug == "" {
		t.Fatalf("AJAX 响应缺少字段: %+v", out)
	}

	// 未登录访问分享页 → 302 /login
	anon := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }}
	noAuth, err := anon.Get(e.srv.URL + "/s/" + out.Slug)
	if err != nil {
		t.Fatalf("anon get: %v", err)
	}
	noAuth.Body.Close()
	if noAuth.StatusCode != http.StatusFound || !strings.Contains(noAuth.Header.Get("Location"), "/login") {
		t.Fatalf("未登录分享页应 302 /login，实际 %d %s", noAuth.StatusCode, noAuth.Header.Get("Location"))
	}

	// 登录但无密码 cookie → 密码门
	_, gate := e.get(t, "/s/"+out.Slug)
	if !strings.Contains(gate, "分享密码") {
		t.Fatalf("应显示密码门，实际片段: %.200s", gate)
	}

	// 密码错误 → 302 带 msg
	bad := e.postForm(t, "/s/"+out.Slug, url.Values{"pw": {"WRONG1"}})
	if bad.StatusCode != http.StatusFound || !strings.Contains(bad.Header.Get("Location"), "msg=") {
		t.Fatalf("错误密码应被拒，实际 %d %s", bad.StatusCode, bad.Header.Get("Location"))
	}

	// 正确密码 → 302，随后带 cookie 访问能看到书签
	good := e.postForm(t, "/s/"+out.Slug, url.Values{"pw": {out.Password}})
	if good.StatusCode != http.StatusFound {
		t.Fatalf("正确密码应 302，实际 %d", good.StatusCode)
	}
	_, body := e.get(t, "/s/"+out.Slug)
	if !strings.Contains(body, "单条分享") && !strings.Contains(body, "bm-share.example.com") {
		t.Fatalf("分享页未展示书签内容: %.300s", body)
	}

	// 接收方「分享给我」应记录该条
	uids, _ := e.st.AllUserIDs(context.Background())
	received, _ := e.st.ListReceived(context.Background(), uids[0])
	found := false
	for _, r := range received {
		if r.Kind == "bookmark" && r.Ref == created.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("分享给我未记录书签分享: %+v", received)
	}

	// 不存在的 bookmark_id 应被拒
	res2, err := e.nc.PostForm(e.srv.URL+"/shares/create", url.Values{"kind": {"bookmark"}, "bookmark_id": {"nope"}, "ajax": {"1"}})
	if err != nil {
		t.Fatalf("bad id share: %v", err)
	}
	res2.Body.Close()
	if res2.StatusCode != http.StatusBadRequest {
		t.Fatalf("无效书签应 400，实际 %d", res2.StatusCode)
	}
}

// ── 跨端同步与历史清理 ───────────────────────────────────

// postJSON 以 JSON 请求体发送，返回响应与响应体。
func (e *env) postJSON(t *testing.T, p string, v any) (*http.Response, string) {
	t.Helper()
	payload, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %s: %v", p, err)
	}
	resp, err := e.nc.Post(e.srv.URL+p, "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("POST %s: %v", p, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

// deleteReq 发送 DELETE 请求，返回状态码与响应体。
func (e *env) deleteReq(t *testing.T, p string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodDelete, e.srv.URL+p, nil)
	if err != nil {
		t.Fatalf("new DELETE %s: %v", p, err)
	}
	resp, err := e.nc.Do(req)
	if err != nil {
		t.Fatalf("DELETE %s: %v", p, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// 同步状态：首次调用应创建设备，并返回默认关闭的历史同步与 0 游标。
func TestSyncStateRegistersDevice(t *testing.T) {
	e := setup(t)
	e.login(t)

	resp, body := e.get(t, "/api/v1/sync/state?deviceId=dev-1")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("state status %d: %s", resp.StatusCode, body)
	}
	var st struct {
		DeviceID       string `json:"deviceId"`
		HistoryEnabled bool   `json:"historyEnabled"`
		HistCursor     int64  `json:"histCursor"`
	}
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatalf("decode state: %v (%s)", err, body)
	}
	if st.DeviceID != "dev-1" || st.HistoryEnabled || st.HistCursor != 0 {
		t.Fatalf("首次 state 应为默认关闭、游标 0，实际 %+v", st)
	}
	// 设备已落库（后续 delta/ack 依赖这一行）
	uids, _ := e.st.AllUserIDs(context.Background())
	if _, err := e.st.GetDevice(context.Background(), uids[0], "dev-1"); err != nil {
		t.Fatalf("设备未注册: %v", err)
	}
}

// 设置页开关：开启后 state 为 true，关闭后为 false（表单接口均 302 回设置页）。
func TestHistorySyncToggle(t *testing.T) {
	e := setup(t)
	e.login(t)

	syncState := func() bool {
		resp, body := e.get(t, "/api/v1/sync/state?deviceId=dev-toggle")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("state status %d: %s", resp.StatusCode, body)
		}
		var st struct {
			HistoryEnabled bool `json:"historyEnabled"`
		}
		if err := json.Unmarshal([]byte(body), &st); err != nil {
			t.Fatalf("decode state: %v (%s)", err, body)
		}
		return st.HistoryEnabled
	}

	on := e.postForm(t, "/settings/history-sync", url.Values{"enabled": {"1"}})
	if on.StatusCode != http.StatusFound || !strings.Contains(on.Header.Get("Location"), "/settings") {
		t.Fatalf("开启应 302 /settings，实际 %d %s", on.StatusCode, on.Header.Get("Location"))
	}
	if !syncState() {
		t.Fatal("开启后 state.historyEnabled 应为 true")
	}

	off := e.postForm(t, "/settings/history-sync", url.Values{"enabled": {"0"}})
	if off.StatusCode != http.StatusFound || !strings.Contains(off.Header.Get("Location"), "/settings") {
		t.Fatalf("关闭应 302 /settings，实际 %d %s", off.StatusCode, off.Header.Get("Location"))
	}
	if syncState() {
		t.Fatal("关闭后 state.historyEnabled 应为 false")
	}
}

// 增量拉取：书签应带 url/title/folderPath，文件夹路径按层级拼出。
func TestSyncDeltaBookmarks(t *testing.T) {
	e := setup(t)
	e.login(t)

	fresp, fbody := e.postJSON(t, "/api/v1/folders", map[string]any{"name": "资料"})
	if fresp.StatusCode != http.StatusCreated {
		t.Fatalf("建文件夹 %d: %s", fresp.StatusCode, fbody)
	}
	var folder struct {
		ID string `json:"ID"`
	}
	if err := json.Unmarshal([]byte(fbody), &folder); err != nil || folder.ID == "" {
		t.Fatalf("解析文件夹: %v (%s)", err, fbody)
	}

	for _, bm := range []struct{ url, title string }{
		{"https://go.dev/doc/", "Go 官方文档"},
		{"https://pkg.go.dev/", "Go 包文档"},
	} {
		resp, body := e.postJSON(t, "/api/v1/bookmarks", map[string]any{
			"url": bm.url, "title": bm.title, "folder_id": folder.ID,
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("建书签 %d: %s", resp.StatusCode, body)
		}
	}

	resp, body := e.postJSON(t, "/api/v1/sync/delta", map[string]any{
		"deviceId": "dev-1", "histSince": 0, "bmSince": 0,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delta status %d: %s", resp.StatusCode, body)
	}
	var out struct {
		Bookmarks []struct {
			URL        string `json:"url"`
			Title      string `json:"title"`
			FolderPath string `json:"folderPath"`
		} `json:"bookmarks"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("decode delta: %v (%s)", err, body)
	}
	if len(out.Bookmarks) != 2 {
		t.Fatalf("bookmarks 应为 2 条，实际 %d: %s", len(out.Bookmarks), body)
	}
	for _, b := range out.Bookmarks {
		if b.URL == "" || b.Title == "" || b.FolderPath != "资料" {
			t.Fatalf("书签字段缺失或 folderPath 错误: %+v", b)
		}
	}
}

// 历史清理窗口：window=1h 只删最近一小时，window=all 清空剩余。
func TestHistoryCleanupWindows(t *testing.T) {
	e := setup(t)
	e.login(t)

	now := time.Now().Unix()
	resp, body := e.postJSON(t, "/api/v1/history/batch", map[string]any{
		"deviceId": "dev-1",
		"items": []map[string]any{
			{"url": "https://recent.example.com/1", "title": "最近一", "visitTime": now - 60},
			{"url": "https://recent.example.com/2", "title": "最近二", "visitTime": now - 1800},
			{"url": "https://old.example.com/1", "title": "旧一", "visitTime": now - 2*3600},
			{"url": "https://old.example.com/2", "title": "旧二", "visitTime": now - 3*86400},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("batch status %d: %s", resp.StatusCode, body)
	}
	var added struct {
		Added int `json:"added"`
	}
	if err := json.Unmarshal([]byte(body), &added); err != nil || added.Added != 4 {
		t.Fatalf("应写入 4 条历史，实际 %+v (%s)", added, body)
	}

	status, body := e.deleteReq(t, "/api/v1/history?window=1h")
	if status != http.StatusOK {
		t.Fatalf("清理 1h status %d: %s", status, body)
	}
	var del struct {
		Deleted int64 `json:"deleted"`
	}
	if err := json.Unmarshal([]byte(body), &del); err != nil || del.Deleted != 2 {
		t.Fatalf("window=1h 应删 2 条，实际 %+v (%s)", del, body)
	}

	var list struct {
		Total int `json:"total"`
		Items []struct {
			URL string `json:"url"`
		} `json:"items"`
	}
	_, body = e.get(t, "/api/v1/history")
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("decode history: %v (%s)", err, body)
	}
	if list.Total != 2 {
		t.Fatalf("保留最近 1 小时应剩 2 条，实际 %d: %s", list.Total, body)
	}
	// 语义是「只保留最近 N」，剩下的必须是 recent 开头的记录，旧记录要被删掉
	for _, it := range list.Items {
		if !strings.Contains(it.URL, "recent.example.com") {
			t.Fatalf("window=1h 应只保留最近记录，却出现 %s", it.URL)
		}
	}

	status, body = e.deleteReq(t, "/api/v1/history?window=all")
	if status != http.StatusOK {
		t.Fatalf("清理 all status %d: %s", status, body)
	}
	if err := json.Unmarshal([]byte(body), &del); err != nil || del.Deleted != 2 {
		t.Fatalf("window=all 应删剩余 2 条，实际 %+v (%s)", del, body)
	}
	_, body = e.get(t, "/api/v1/history")
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("decode history: %v (%s)", err, body)
	}
	if list.Total != 0 {
		t.Fatalf("清理 all 后应为 0 条，实际 %d: %s", list.Total, body)
	}
}

// 增量拉取排除本机上报：同一 deviceId 不应拉回自己的历史，其他设备应能看到。
func TestSyncDeltaExcludesOwnDevice(t *testing.T) {
	e := setup(t)
	e.login(t)

	if r := e.postForm(t, "/settings/history-sync", url.Values{"enabled": {"1"}}); r.StatusCode != http.StatusFound {
		t.Fatalf("开启历史同步应 302，实际 %d", r.StatusCode)
	}
	const pageURL = "https://own.example.com/page"
	resp, body := e.postJSON(t, "/api/v1/history/batch", map[string]any{
		"deviceId": "dev-A",
		"items": []map[string]any{
			{"url": pageURL, "title": "本机历史", "visitTime": time.Now().Unix() - 30},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("batch status %d: %s", resp.StatusCode, body)
	}

	delta := func(deviceID string) []struct {
		URL   string `json:"url"`
		Title string `json:"title"`
	} {
		resp, body := e.postJSON(t, "/api/v1/sync/delta", map[string]any{
			"deviceId": deviceID, "histSince": 0, "bmSince": 0,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("delta(%s) status %d: %s", deviceID, resp.StatusCode, body)
		}
		var out struct {
			HistoryEnabled bool `json:"historyEnabled"`
			History        []struct {
				URL   string `json:"url"`
				Title string `json:"title"`
			} `json:"history"`
		}
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatalf("decode delta(%s): %v (%s)", deviceID, err, body)
		}
		if !out.HistoryEnabled {
			t.Fatalf("从设备 %s 拉取时历史同步应为开启: %s", deviceID, body)
		}
		return out.History
	}

	if got := delta("dev-A"); len(got) != 0 {
		t.Fatalf("同一设备不应拉回自己上报的历史，实际 %+v", got)
	}
	other := delta("dev-B")
	if len(other) != 1 || other[0].URL != pageURL {
		t.Fatalf("其他设备应看到该条历史，实际 %+v", other)
	}
}

// 回归：Chrome 的 lastVisitTime 是浮点毫秒（1795248470859.733），服务端曾因 int64 反序列化失败
// 整批拒绝并返回 invalid json。这里固定住「浮点毫秒也能入库且折算成秒」的契约。
func TestHistoryBatchAcceptsFloatVisitTime(t *testing.T) {
	e := setup(t)
	e.login(t)

	ms := float64(time.Now().UnixMilli()) - 500.0 // 带小数，模拟 Chrome
	resp, body := e.postJSON(t, "/api/v1/history/batch", map[string]any{
		"items": []map[string]any{
			{"url": "https://float.example.com/a", "title": "浮点时间", "visitTime": ms, "source": "extension"},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("浮点 visitTime 应被接受，实际 %d: %s", resp.StatusCode, body)
	}
	var added struct {
		Added int `json:"added"`
	}
	if err := json.Unmarshal([]byte(body), &added); err != nil || added.Added != 1 {
		t.Fatalf("应写入 1 条，实际 %+v (%s)", added, body)
	}
}

// 剪贴板安全全流程：二次密码开关 → 加锁 → 暴力锁定 → 安全问题重设 → 加密存储验证。
func TestClipboardSecurityFlow(t *testing.T) {
	e := setup(t)
	e.login(t)

	// 1) 开启二次密码（设置页表单）
	resp := e.postForm(t, "/settings/clipboard-password", url.Values{
		"enabled":   {"1"},
		"password":  {"secret-pwd-123"},
		"password2": {"secret-pwd-123"},
		"q1a":       {"cat"},
		"q2a":       {"wang"},
		"q3a":       {"beijing"},
	})
	if resp.StatusCode != http.StatusFound && resp.StatusCode != http.StatusOK {
		t.Fatalf("设置密码应成功，实际 %d", resp.StatusCode)
	}

	// 2) 开启后 API 加锁：看不到内容
	resp, body := e.getJSON(t, "/api/v1/clipboard")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("加锁态 API 应 200，实际 %d", resp.StatusCode)
	}
	var locked struct {
		Locked bool `json:"locked"`
	}
	if err := json.Unmarshal([]byte(body), &locked); err != nil || !locked.Locked {
		t.Fatalf("开启密码后 API 应返回 locked:true，实际 %s", body)
	}

	// 3) 错误密码 5 次 → 锁定（第 6 次 403）
	for i := 0; i < 5; i++ {
		resp, body := e.postJSON(t, "/clipboard/password/verify", map[string]any{"password": "wrong-password"})
		if i < 4 && resp.StatusCode != 400 && resp.StatusCode != 403 {
			t.Fatalf("第 %d 次错误密码应 4xx，实际 %d: %s", i+1, resp.StatusCode, body)
		}
	}
	resp, body = e.postJSON(t, "/clipboard/password/verify", map[string]any{"password": "secret-pwd-123"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("锁定后正确密码也应 403，实际 %d: %s", resp.StatusCode, body)
	}

	// 4) 安全问题重设（答案正确 → 设新密码并解锁）
	resp, body = e.postJSON(t, "/clipboard/password/reset", map[string]any{
		"answers":      []string{"cat", "wang", "beijing"},
		"new_password": "new-secret-456",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("安全问题重设应成功，实际 %d: %s", resp.StatusCode, body)
	}

	// 5) 新密码可解锁
	resp, body = e.postJSON(t, "/clipboard/password/verify", map[string]any{"password": "new-secret-456"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("新密码解锁失败 %d: %s", resp.StatusCode, body)
	}

	// 6) 解锁后可写入与读取明文
	resp, body = e.postJSON(t, "/api/v1/clipboard/text", map[string]any{"content": "top-secret-text-42"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("写入文本失败 %d: %s", resp.StatusCode, body)
	}
	resp, body = e.getJSON(t, "/api/v1/clipboard")
	if !strings.Contains(body, "top-secret-text-42") {
		t.Fatalf("解锁后应能读到明文，实际 %s", body)
	}

	// 7) 单条 reveal 端点返回明文
	resp, body = e.getJSON(t, "/api/v1/clipboard/item?id="+firstClipID(t, e))
	if !strings.Contains(body, "top-secret-text-42") {
		t.Fatalf("reveal 应返回明文，实际 %s", body)
	}

	// 8) 关闭开关后无需密码
	resp = e.postForm(t, "/settings/clipboard-password", url.Values{"enabled": {"0"}})
	resp, body = e.getJSON(t, "/api/v1/clipboard")
	if strings.Contains(body, "locked") && !strings.Contains(body, "top-secret-text-42") {
		t.Fatalf("关闭开关后应直接可见内容: %s", body)
	}
}

// 加锁态页面渲染门禁而非内容
func TestClipboardPageLockedRender(t *testing.T) {
	e := setup(t)
	e.login(t)
	e.postForm(t, "/settings/clipboard-password", url.Values{
		"enabled": {"1"}, "password": {"secret-pwd-123"}, "password2": {"secret-pwd-123"},
		"q1a": {"cat"}, "q2a": {"wang"}, "q3a": {"beijing"},
	})
	body := e.getPage(t, "/clipboard")
	if !strings.Contains(body, "剪贴板已加锁") {
		t.Fatalf("加锁态应渲染门禁页面")
	}
}

// getJSON GET 并返回 (resp, body)，调用方自行断言状态码。
func (e *env) getJSON(t *testing.T, p string) (*http.Response, string) {
	return e.get(t, p)
}

// getPage GET 页面并返回渲染后的 HTML 正文。
func (e *env) getPage(t *testing.T, p string) string {
	_, body := e.get(t, p)
	return body
}

// firstClipID 取列表里第一条剪贴板条目的 id（用于单条 reveal 测试）。
func firstClipID(t *testing.T, e *env) string {
	_, body := e.getJSON(t, "/api/v1/clipboard")
	var list struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil || len(list.Items) == 0 {
		t.Fatalf("取剪贴板条目失败: %s", body)
	}
	return list.Items[0].ID
}

// 回归：暴力锁定期内也必须渲染门禁页（此前 lockedUntil>0 时 Locked=false，
// 页面反而渲染明文列表，门禁被绕过）。
func TestClipboardLockedDuringBruteForce(t *testing.T) {
	e := setup(t)
	e.login(t)
	e.postForm(t, "/settings/clipboard-password", url.Values{
		"enabled": {"1"}, "password": {"secret-pwd-123"}, "password2": {"secret-pwd-123"},
		"q1a": {"cat"}, "q2a": {"wang"}, "q3a": {"beijing"},
	})
	// 先解锁，写入一条带可识别标记的内容
	e.postJSON(t, "/clipboard/password/verify", map[string]any{"password": "secret-pwd-123"})
	e.postJSON(t, "/api/v1/clipboard/text", map[string]any{"content": "SHOULD-NOT-LEAK-9182"})
	// 连续 5 次错误密码 → 锁定
	for i := 0; i < 5; i++ {
		e.postJSON(t, "/clipboard/password/verify", map[string]any{"password": "wrong-password"})
	}
	// 锁定期内页面必须是门禁页，且不能泄漏内容
	body := e.getPage(t, "/clipboard")
	if !strings.Contains(body, "剪贴板已加锁") {
		t.Fatalf("锁定期内应渲染门禁页")
	}
	if strings.Contains(body, "SHOULD-NOT-LEAK-9182") {
		t.Fatalf("锁定期内页面泄漏了剪贴板内容")
	}
}

// 回归：二次密码未解锁时不能删除剪贴板条目（后端必须拦，不能只靠前端不渲染按钮）。
func TestClipboardDeleteLocked(t *testing.T) {
	e := setup(t)
	e.login(t)
	e.postForm(t, "/settings/clipboard-password", url.Values{
		"enabled": {"1"}, "password": {"secret-pwd-123"}, "password2": {"secret-pwd-123"},
		"q1a": {"cat"}, "q2a": {"wang"}, "q3a": {"beijing"},
	})
	// 未解锁 → 删除应被重定向到 /clipboard（302），条目保留
	resp := e.postForm(t, "/clipboard/some-fake-id/delete", url.Values{})
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("未解锁删除应 302 重定向，实际 %d", resp.StatusCode)
	}
}

// 扫码登录（会话迁移）全流程：生成 → 未登录轮询 pending → 已登录确认 → 轮询获得会话。
// 扫码登录（会话迁移）全流程：生成 → pending → secret 校验 → 已登录确认 → 轮询 ok → 码一次性。
func TestLoginQRFlow(t *testing.T) {
	e := setup(t)
	// 1) 未登录生成二维码
	resp, body := e.postJSON(t, "/api/v1/login/qr/create", map[string]any{})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("生成失败 %d: %s", resp.StatusCode, body)
	}
	var create struct {
		QRID   string `json:"qrId"`
		Secret string `json:"pollSecret"`
		QRData string `json:"qrData"`
	}
	if err := json.Unmarshal([]byte(body), &create); err != nil || create.QRID == "" || create.Secret == "" || !strings.HasPrefix(create.QRData, "data:image/png;base64,") {
		t.Fatalf("生成返回异常: %s", body)
	}

	// 2) pending + secret 错误应 expired（偷拍二维码者无 secret）
	_, body = e.getJSON(t, "/api/v1/login/qr/status?code="+create.QRID+"&secret="+create.Secret)
	if !strings.Contains(body, "pending") {
		t.Fatalf("应 pending: %s", body)
	}
	_, body = e.getJSON(t, "/api/v1/login/qr/status?code="+create.QRID+"&secret=wrong")
	if !strings.Contains(body, "expired") {
		t.Fatalf("错误 secret 应 expired: %s", body)
	}

	// 3) 未登录不能确认（302）
	resp, _ = e.get(t, "/login/qr/confirm?code="+create.QRID)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("未登录确认应 302，实际 %d", resp.StatusCode)
	}

	// 4) 已登录 + 正确 csrf 确认
	e.login(t)
	q, err := e.st.GetLoginQR(context.Background(), create.QRID)
	if err != nil || q.CSRFToken == "" {
		t.Fatalf("取码失败: %v", err)
	}
	resp = e.postForm(t, "/login/qr/confirm", url.Values{"qrId": {create.QRID}, "csrf": {q.CSRFToken}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("确认失败 %d", resp.StatusCode)
	}

	// 5) 轮询成功（此时同一 jar；验证契约 ok）
	_, body = e.getJSON(t, "/api/v1/login/qr/status?code="+create.QRID+"&secret="+create.Secret)
	if !strings.Contains(body, "ok") {
		t.Fatalf("轮询应 ok: %s", body)
	}

	// 6) 码一次性：再次轮询 expired
	_, body = e.getJSON(t, "/api/v1/login/qr/status?code="+create.QRID+"&secret="+create.Secret)
	if !strings.Contains(body, "expired") {
		t.Fatalf("码应一次性: %s", body)
	}
}
