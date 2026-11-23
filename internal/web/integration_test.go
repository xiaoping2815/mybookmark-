package web_test

import (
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
	mu    sync.Mutex
	dirs  map[string]bool
	files map[string][]byte
	parts map[string]map[int][]byte // uploadid → seq → data
	srv   *httptest.Server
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
			_, exists := f.files[p]
			f.mu.Unlock()
			if !exists {
				fmt.Fprint(w, `{"errno":-9,"errmsg":"file not found"}`)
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
	if resp, _ := e.get(t, "/static/app.css"); resp.Header.Get("Cache-Control") != "public, max-age=3600" {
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

	// 下载：内容必须与上传的字节完全一致
	dl, body := e.get(t, "/files/download?path="+url.QueryEscape(file.Content))
	if dl.StatusCode != http.StatusOK {
		t.Fatalf("download status %d", dl.StatusCode)
	}
	if !bytes.Equal([]byte(body), raw) {
		t.Fatalf("下载内容与上传不一致: got %d bytes", len(body))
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

// 下载响应头对中文文件名要用 RFC 5987 编码，避免乱码/头注入。
func TestFileDownloadChineseFilename(t *testing.T) {
	e := setup(t)
	e.login(t)
	raw := []byte("hello-download")
	resp := e.postMultipart(t, "/clipboard/file", "file", "中文 名称.bin", raw)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("upload status %d", resp.StatusCode)
	}
	entries, err := e.st.ListClipboard(context.Background(), 1, 10)
	if err != nil || len(entries) == 0 {
		t.Fatalf("no clipboard entry: %v", err)
	}
	dl, body := e.get(t, "/files/download?path="+url.QueryEscape(entries[0].Content))
	if dl.StatusCode != http.StatusOK {
		t.Fatalf("download status %d", dl.StatusCode)
	}
	if body != string(raw) {
		t.Fatal("下载内容不一致")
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
