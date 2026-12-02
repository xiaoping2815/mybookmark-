package syncer_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"testing"

	"gitee.com/e7e7e7/mybookmark/internal/config"
	"gitee.com/e7e7e7/mybookmark/internal/model"
	"gitee.com/e7e7e7/mybookmark/internal/pan"
	"gitee.com/e7e7e7/mybookmark/internal/store"
	"gitee.com/e7e7e7/mybookmark/internal/syncer"
)

// ── 假网盘 ───────────────────────────────────────────────

type fakePan struct {
	mu          sync.Mutex
	dirs        map[string]bool
	files       map[string][]byte
	mtimes      map[string]int64
	seq         int64
	dlByPath    map[string]int // method=download 次数按路径（对账跳过下载的断言用）
	parts       map[string]map[int][]byte
	srv         *httptest.Server
	onFileWrite func(path string) // 文件写入后的回调（测试用）
}

func newFakePan(t *testing.T) *fakePan {
	f := &fakePan{dirs: map[string]bool{"/": true}, files: map[string][]byte{}, mtimes: map[string]int64{}, dlByPath: map[string]int{}, parts: map[string]map[int][]byte{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/rest/2.0/xpan/file", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("method") {
		case "download":
			p := r.URL.Query().Get("path")
			f.mu.Lock()
			f.dlByPath[p]++
			_, ok := f.files[p]
			f.mu.Unlock()
			if !ok {
				fmt.Fprint(w, `{"errno":-9,"errmsg":"not found"}`)
				return
			}
			fmt.Fprintf(w, `{"errno":0,"dlink":"%s/dlink?path=%s"}`, f.srv.URL, url.QueryEscape(p))
		case "list":
			f.mu.Lock()
			dir := r.URL.Query().Get("dir")
			type listItem struct {
				FsID   int64  `json:"fs_id"`
				Path   string `json:"path"`
				Server string `json:"server_filename"`
				Size   int64  `json:"size"`
				IsDir  int    `json:"isdir"`
				Mtime  int64  `json:"server_mtime"`
			}
			var list []listItem
			for p := range f.dirs {
				if p != "/" && path.Dir(p) == dir {
					list = append(list, listItem{Path: p, Server: path.Base(p), IsDir: 1})
				}
			}
			for p, data := range f.files {
				if path.Dir(p) == dir {
					list = append(list, listItem{Path: p, Server: path.Base(p), Size: int64(len(data)), Mtime: f.mtimes[p]})
				}
			}
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(struct {
				List []listItem `json:"list"`
			}{list})
		case "create":
			_ = r.ParseForm()
			f.mu.Lock()
			defer f.mu.Unlock()
			if r.Form.Get("isdir") == "1" {
				f.dirs[r.Form.Get("path")] = true
				fmt.Fprint(w, `{"errno":0}`)
				return
			}
			id := r.Form.Get("uploadid")
			var buf []byte
			for seq := 0; seq < len(f.parts[id]); seq++ {
				buf = append(buf, f.parts[id][seq]...)
			}
			f.files[r.Form.Get("path")] = buf
			f.seq++
			f.mtimes[r.Form.Get("path")] = 1700000000 + f.seq
			delete(f.parts, id)
			hook := f.onFileWrite
			written := r.Form.Get("path")
			f.mu.Unlock()
			if hook != nil {
				hook(written)
			}
			f.mu.Lock()
			fmt.Fprint(w, `{"errno":0}`)
		case "precreate":
			_ = r.ParseForm()
			f.mu.Lock()
			id := fmt.Sprintf("u%d", len(f.files)+len(f.parts))
			f.parts[id] = map[int][]byte{}
			f.mu.Unlock()
			fmt.Fprintf(w, `{"errno":0,"uploadid":"%s","return_type":1}`, id)
		default:
			_ = r.ParseForm()
			fmt.Fprint(w, `{"errno":0}`)
		}
	})
	mux.HandleFunc("/rest/2.0/pcs/superfile2", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(8 << 20)
		q := r.URL.Query()
		file, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		defer file.Close()
		data, _ := io.ReadAll(file)
		var seq int
		fmt.Sscan(q.Get("partseq"), &seq)
		f.mu.Lock()
		f.parts[q.Get("uploadid")][seq] = data
		f.mu.Unlock()
		fmt.Fprint(w, `{"md5":"x"}`)
	})
	mux.HandleFunc("/dlink", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		data, ok := f.files[r.URL.Query().Get("path")]
		f.mu.Unlock()
		if !ok {
			fmt.Fprint(w, `{"errno":-9}`)
			return
		}
		_, _ = w.Write(data)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakePan) put(p string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[p] = data
	f.seq++
	f.mtimes[p] = 1700000000 + f.seq
}

func (f *fakePan) dlCount(p string) int { f.mu.Lock(); defer f.mu.Unlock(); return f.dlByPath[p] }

func (f *fakePan) get(p string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.files[p]
}

// ── 装配 ────────────────────────────────────────────────

type fakeTokens struct{}

func (fakeTokens) AccessToken(context.Context, int64) (string, error) { return "at-1", nil }

const (
	testUK   = "99999"
	testRoot = "/apps/我的书签/" + testUK
)

type harness struct {
	st     *store.Store
	engine *syncer.Engine
	pan    *fakePan
	uid    int64
}

func setup(t *testing.T) *harness {
	t.Helper()
	st, err := store.Open(path.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	uid, err := st.UpsertUser(context.Background(), testUK, "同步用户", []byte("a"), []byte("r"), 0)
	if err != nil {
		t.Fatalf("user: %v", err)
	}
	// 注入测试用剪贴板加密器（网盘侧只存密文的测试前提）
	cbKey := make([]byte, 32)
	for i := range cbKey {
		cbKey[i] = byte(i + 1)
	}
	cbCipher, err := config.NewCipher(cbKey)
	if err != nil {
		t.Fatalf("clipboard cipher: %v", err)
	}
	st.SetClipboardCipher(cbCipher)
	fp := newFakePan(t)
	pc := pan.New("k", "s")
	pc.SetBaseURLs(fp.srv.URL, fp.srv.URL)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	eng := syncer.New(st, pc, fakeTokens{}, 50, 3600, logger)
	return &harness{st: st, engine: eng, pan: fp, uid: uid}
}

func (h *harness) addBookmark(t *testing.T, id, raw string) {
	t.Helper()
	b := &model.Bookmark{ID: id, URL: raw, URLNorm: raw, Title: "t-" + id}
	if err := h.st.CreateBookmark(context.Background(), h.uid, b); err != nil {
		t.Fatalf("seed bookmark: %v", err)
	}
}

// ── 用例 ────────────────────────────────────────────────

// 远端 bookmarks.json 为空/损坏时，绝不能清空本地数据。
func TestPullEmptyRemoteDoesNotWipeLocal(t *testing.T) {
	h := setup(t)
	h.addBookmark(t, "b1", "https://keep.example.com")
	h.pan.put(testRoot+"/bookmarks.json", []byte(`{"revision":0,"folders":[],"bookmarks":[]}`))

	if err := h.engine.Pull(context.Background(), h.uid); err != nil {
		t.Fatalf("pull: %v", err)
	}
	all, err := h.st.AllBookmarks(context.Background(), h.uid)
	if err != nil || len(all) != 1 {
		t.Fatalf("local data wiped: n=%d err=%v", len(all), err)
	}
}

// 合法的远端数据应覆盖本地。
func TestPullAppliesRemote(t *testing.T) {
	h := setup(t)
	h.addBookmark(t, "local", "https://local.example.com")
	payload := `{"revision":3,"folders":[{"id":"f1","name":"远端目录"}],
		"bookmarks":[{"id":"r1","url":"https://remote.example.com","title":"远端书签","folder_id":"f1","favorite":true}]}`
	h.pan.put(testRoot+"/bookmarks.json", []byte(payload))

	if err := h.engine.Pull(context.Background(), h.uid); err != nil {
		t.Fatalf("pull: %v", err)
	}
	all, _ := h.st.AllBookmarks(context.Background(), h.uid)
	if len(all) != 1 || all[0].ID != "r1" || !all[0].Favorite {
		t.Fatalf("remote not applied: %+v", all)
	}
	state, _ := h.st.GetSyncState(context.Background(), h.uid)
	if state.Revision != 3 || state.Dirty {
		t.Fatalf("state = %+v", state)
	}
}

// 本地有未同步修改且远端更新更晚 → ErrConflict。
func TestPullConflict(t *testing.T) {
	h := setup(t)
	h.addBookmark(t, "b1", "https://a.example.com")
	if err := h.st.MarkDirty(context.Background(), h.uid); err != nil {
		t.Fatalf("mark dirty: %v", err)
	}
	h.pan.put(testRoot+"/bookmarks.json", []byte(`{"revision":9,"bookmarks":[{"id":"x","url":"https://x.example.com","title":"x"}]}`))

	err := h.engine.Pull(context.Background(), h.uid)
	if !errors.Is(err, syncer.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	// 冲突时本地数据保持不变
	all, _ := h.st.AllBookmarks(context.Background(), h.uid)
	if len(all) != 1 || all[0].ID != "b1" {
		t.Fatalf("local changed on conflict: %+v", all)
	}
}

// Push 应把书签写成网盘 JSON 并把状态置为已同步。
func TestPushWritesRemote(t *testing.T) {
	h := setup(t)
	h.addBookmark(t, "b1", "https://push.example.com")
	h.addBookmark(t, "b2", "https://push2.example.com")

	if err := h.engine.Push(context.Background(), h.uid); err != nil {
		t.Fatalf("push: %v", err)
	}
	raw := h.pan.get(testRoot + "/bookmarks.json")
	if len(raw) == 0 {
		t.Fatal("bookmarks.json not written")
	}
	var payload struct {
		Revision  int64 `json:"revision"`
		Bookmarks []struct {
			ID string `json:"id"`
		} `json:"bookmarks"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode pushed json: %v (%s)", err, raw)
	}
	if payload.Revision != 1 || len(payload.Bookmarks) != 2 {
		t.Fatalf("payload = %+v", payload)
	}
	if !strings.Contains(string(raw), "push2.example.com") {
		t.Fatalf("missing bookmark in payload: %s", raw)
	}
	state, _ := h.st.GetSyncState(context.Background(), h.uid)
	if state.Dirty || state.Revision != 1 || state.LastSyncAt == 0 {
		t.Fatalf("state = %+v", state)
	}
}

// 顺序调用 Paths 与真实用户目录一致（防止多用户串目录）。
func TestPathsArePerUser(t *testing.T) {
	h := setup(t)
	root, bm, tools, clip, hist, files, err := h.engine.Paths(context.Background(), h.uid)
	if err != nil {
		t.Fatalf("paths: %v", err)
	}
	if root != testRoot {
		t.Fatalf("root = %q", root)
	}
	for _, p := range []string{bm, tools, clip, hist, files} {
		if !strings.HasPrefix(p, testRoot+"/") {
			t.Fatalf("path escapes user root: %q", p)
		}
	}
}

var _ = config.Cipher{}

// 每小时对账：本地有改动、远端还没文件时，也要立刻推上去。
func TestReconcilePushesDirtyLocal(t *testing.T) {
	h := setup(t)
	h.addBookmark(t, "b1", "https://reconcile.example.com")
	if err := h.st.MarkDirty(context.Background(), h.uid); err != nil {
		t.Fatalf("mark dirty: %v", err)
	}
	if err := h.engine.Reconcile(context.Background(), h.uid); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(h.pan.get(testRoot+"/bookmarks.json")) == 0 {
		t.Fatal("对账没有把本地改动推上去")
	}
	st, err := h.st.GetSyncState(context.Background(), h.uid)
	if err != nil {
		t.Fatalf("state: %v", err)
	}
	if st.Dirty {
		t.Fatal("推送成功后 dirty 应为 false")
	}
}

// Trigger 立即推送，不等去抖。
func TestTriggerPushesImmediately(t *testing.T) {
	h := setup(t)
	h.addBookmark(t, "b2", "https://trigger.example.com")
	if err := h.engine.Trigger(context.Background(), h.uid); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if len(h.pan.get(testRoot+"/bookmarks.json")) == 0 {
		t.Fatal("Trigger 没有立即上传")
	}
}

// 本地有未推送改动时，即使远端 revision 与本地相同（正是上次推上去的那份），也不能覆盖本地。
func TestPullDirtySameRevisionKeepsLocal(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.addBookmark(t, "keep", "https://keep.example.com")
	if err := h.st.SetSynced(ctx, h.uid, 1); err != nil {
		t.Fatalf("set synced: %v", err)
	}
	if err := h.st.MarkDirty(ctx, h.uid); err != nil {
		t.Fatalf("mark dirty: %v", err)
	}
	// 远端与本地同为 revision 1，但内容是旧的（没有本地新书签）
	h.pan.put(testRoot+"/bookmarks.json", []byte(`{"revision":1,"bookmarks":[]}`))

	err := h.engine.Pull(ctx, h.uid)
	if err == nil {
		t.Fatal("本地脏且远端版本不更新时应跳过拉取并返回提示错误")
	}
	all, _ := h.st.AllBookmarks(ctx, h.uid)
	if len(all) != 1 || all[0].ID != "keep" {
		t.Fatalf("本地未推送改动被覆盖: %+v", all)
	}
}

// 本地剪贴板/工具栏为空（换设备）时，应从网盘恢复。
func TestPullRestoresClipboardAndTools(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.pan.put(testRoot+"/bookmarks.json", []byte(`{"revision":2,"bookmarks":[]}`))
	h.pan.put(testRoot+"/clipboard/clipboard.json", []byte(`{"version":1,"entries":[{"id":"c1","type":"text","content":"hello","created_at":1}]}`))
	h.pan.put(testRoot+"/tools.json", []byte(`{"version":1,"tools":[{"id":"t1","name":"GitHub","url":"https://github.com","position":0}]}`))

	if err := h.engine.Pull(ctx, h.uid); err != nil {
		t.Fatalf("pull: %v", err)
	}
	entries, err := h.st.ListClipboard(ctx, h.uid, 10)
	if err != nil || len(entries) != 1 || entries[0].Content != "hello" {
		t.Fatalf("剪贴板未恢复: %+v err=%v", entries, err)
	}
	tools, err := h.st.ListTools(ctx, h.uid)
	if err != nil || len(tools) != 1 || tools[0].Name != "GitHub" {
		t.Fatalf("工具栏未恢复: %+v err=%v", tools, err)
	}
}

// 本地已有剪贴板时，远端条目不应被合并进来（否则本地删除的条目会复活）。
func TestPullDoesNotResurrectDeletedClipboard(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	if err := h.st.AddClipboard(ctx, h.uid, &model.ClipboardEntry{ID: "local1", Type: "text", Content: "local"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	h.pan.put(testRoot+"/bookmarks.json", []byte(`{"revision":2,"bookmarks":[]}`))
	h.pan.put(testRoot+"/clipboard/clipboard.json", []byte(`{"version":1,"entries":[{"id":"gone","type":"text","content":"old","created_at":1}]}`))

	if err := h.engine.Pull(ctx, h.uid); err != nil {
		t.Fatalf("pull: %v", err)
	}
	entries, _ := h.st.ListClipboard(ctx, h.uid, 10)
	for _, e := range entries {
		if e.ID == "gone" {
			t.Fatal("本地已删除的远端条目被复活了")
		}
	}
}

// 推送把本地明文加密后写入网盘：clipboard.json 只存密文，不含明文。
func TestPushClipboardEncryptsRemote(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	if err := h.st.AddClipboard(ctx, h.uid, &model.ClipboardEntry{ID: "c1", Type: "text", Content: "秘密内容 secret"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := h.engine.Push(ctx, h.uid); err != nil {
		t.Fatalf("push: %v", err)
	}
	raw := h.pan.get(testRoot + "/clipboard/clipboard.json")
	if bytes.Contains(raw, []byte("秘密内容")) {
		t.Fatalf("网盘剪贴板出现明文: %s", raw)
	}
	var p struct {
		Entries []struct {
			ID      string `json:"id"`
			Content string `json:"content"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("decode remote clipboard: %v (%s)", err, raw)
	}
	if len(p.Entries) != 1 || p.Entries[0].ID != "c1" || !strings.HasPrefix(p.Entries[0].Content, "enc:") {
		t.Fatalf("远端剪贴板条目不正确: %+v", p.Entries)
	}
}

// 远端比本地新时 Push 必须拒绝，绝不能静默覆盖。
func TestPushRefusesWhenRemoteNewer(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.addBookmark(t, "local", "https://local.example.com")
	if err := h.engine.Push(ctx, h.uid); err != nil {
		t.Fatalf("首次推送: %v", err)
	}
	remoteNew := `{"revision":5,"bookmarks":[{"id":"other","url":"https://other.example.com","title":"other"}]}`
	h.pan.put(testRoot+"/bookmarks.json", []byte(remoteNew))

	h.addBookmark(t, "local2", "https://local2.example.com")
	if err := h.st.MarkDirty(ctx, h.uid); err != nil {
		t.Fatalf("mark dirty: %v", err)
	}
	err := h.engine.Push(ctx, h.uid)
	if !errors.Is(err, syncer.ErrConflict) {
		t.Fatalf("远端更新时应返回 ErrConflict，实际: %v", err)
	}
	if got := string(h.pan.get(testRoot + "/bookmarks.json")); got != remoteNew {
		t.Fatalf("远端数据被覆盖了: %s", got)
	}
}

// 用户明确选择“以本地覆盖网盘”时，PushForce 才允许覆盖。
func TestPushForceOverwritesRemote(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.addBookmark(t, "local", "https://local.example.com")
	if err := h.engine.Push(ctx, h.uid); err != nil {
		t.Fatalf("首次推送: %v", err)
	}
	h.pan.put(testRoot+"/bookmarks.json", []byte(`{"revision":9,"bookmarks":[]}`))
	h.addBookmark(t, "local2", "https://local2.example.com")
	if err := h.st.MarkDirty(ctx, h.uid); err != nil {
		t.Fatalf("mark dirty: %v", err)
	}
	if err := h.engine.PushForce(ctx, h.uid); err != nil {
		t.Fatalf("强制推送失败: %v", err)
	}
	var p struct {
		Revision  int64 `json:"revision"`
		Bookmarks []struct {
			ID string `json:"id"`
		} `json:"bookmarks"`
	}
	if err := json.Unmarshal(h.pan.get(testRoot+"/bookmarks.json"), &p); err != nil {
		t.Fatalf("远端内容不是合法 JSON: %v", err)
	}
	if len(p.Bookmarks) != 2 {
		t.Fatalf("强制推送应写入本地两条，实际 %d 条", len(p.Bookmarks))
	}
}

// 远端 revision 比本地旧时不能回滚本地。
func TestPullIgnoresOlderRemote(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.addBookmark(t, "keep", "https://keep.example.com")
	if err := h.st.SetSynced(ctx, h.uid, 5); err != nil {
		t.Fatalf("set synced: %v", err)
	}
	h.pan.put(testRoot+"/bookmarks.json", []byte(`{"revision":2,"bookmarks":[{"id":"old","url":"https://old.example.com","title":"old"}]}`))
	if err := h.engine.Pull(ctx, h.uid); err != nil {
		t.Fatalf("pull: %v", err)
	}
	all, _ := h.st.AllBookmarks(ctx, h.uid)
	if len(all) != 1 || all[0].ID != "keep" {
		t.Fatalf("本地较新的数据被旧远端回滚: %+v", all)
	}
}

// ForcePull 遇到空/损坏的远端数据时不能清空本地。
func TestForcePullEmptyRemoteKeepsLocal(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.addBookmark(t, "keep", "https://keep.example.com")
	h.pan.put(testRoot+"/bookmarks.json", []byte(`{"version":1}`))
	if err := h.engine.ForcePull(ctx, h.uid); err == nil {
		t.Fatal("空远端执行强制拉取应报错")
	}
	all, _ := h.st.AllBookmarks(ctx, h.uid)
	if len(all) != 1 {
		t.Fatalf("强制拉取空远端清空了本地: %+v", all)
	}
}

// 网盘上的 bookmarks.json 被删掉后，本地要重新标脏并补推，而不是假装无事。
func TestPullMissingRemoteMarksDirty(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.addBookmark(t, "keep", "https://keep.example.com")
	if err := h.st.SetSynced(ctx, h.uid, 3); err != nil {
		t.Fatalf("set synced: %v", err)
	}
	if err := h.engine.Pull(ctx, h.uid); err != nil {
		t.Fatalf("pull: %v", err)
	}
	st, _ := h.st.GetSyncState(ctx, h.uid)
	if !st.Dirty {
		t.Fatal("远端文件丢失后应标记 dirty 以便重推")
	}
	if err := h.engine.Push(ctx, h.uid); err != nil {
		t.Fatalf("重推失败: %v", err)
	}
	if len(h.pan.get(testRoot+"/bookmarks.json")) == 0 {
		t.Fatal("本地数据没有重新上传")
	}
}

// 推送成功后应记录远端 bookmarks.json 的 size+mtime。
func TestPushRecordsRemoteMeta(t *testing.T) {
	h := setup(t)
	h.addBookmark(t, "b1", "https://meta.example.com")
	if err := h.engine.Push(context.Background(), h.uid); err != nil {
		t.Fatalf("push: %v", err)
	}
	st, err := h.st.GetSyncState(context.Background(), h.uid)
	if err != nil {
		t.Fatalf("state: %v", err)
	}
	raw := h.pan.get(testRoot + "/bookmarks.json")
	if st.RemoteSize != int64(len(raw)) || st.RemoteMtime <= 0 {
		t.Fatalf("推送后未记录远端元信息: size=%d mtime=%d want size=%d", st.RemoteSize, st.RemoteMtime, len(raw))
	}
}

// 对账：远端文件未变化（size+mtime 一致）时跳过下载，只做 restoreExtras。
func TestReconcileSkipsDownloadWhenRemoteUnchanged(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.addBookmark(t, "b1", "https://skip.example.com")
	if err := h.engine.Push(ctx, h.uid); err != nil {
		t.Fatalf("push: %v", err)
	}
	bm := testRoot + "/bookmarks.json"
	before := h.pan.dlCount(bm)
	if err := h.engine.Reconcile(ctx, h.uid); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if h.pan.dlCount(bm) != before {
		t.Fatalf("远端未变化时对账不应下载: before=%d after=%d", before, h.pan.dlCount(bm))
	}
	all, _ := h.st.AllBookmarks(ctx, h.uid)
	if len(all) != 1 || all[0].ID != "b1" {
		t.Fatalf("跳过下载改变了本地数据: %+v", all)
	}
	// 远端被更新（size+mtime 变化）后必须重新下载并应用
	h.pan.put(testRoot+"/bookmarks.json", []byte(`{"revision":2,"bookmarks":[{"id":"r2","url":"https://r2.example.com","title":"r2"}]}`))
	if err := h.engine.Reconcile(ctx, h.uid); err != nil {
		t.Fatalf("reconcile2: %v", err)
	}
	if h.pan.dlCount(bm) != before+1 {
		t.Fatalf("远端变化后应恰好下载一次: got=%d want=%d", h.pan.dlCount(bm), before+1)
	}
	all, _ = h.st.AllBookmarks(ctx, h.uid)
	if len(all) != 1 || all[0].ID != "r2" {
		t.Fatalf("远端更新未应用: %+v", all)
	}
}

// 对账：本地有未推送改动且远端未变化时，不下载直接推送。
func TestReconcileDirtySkipsPullAndPushes(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.addBookmark(t, "b1", "https://d1.example.com")
	if err := h.engine.Push(ctx, h.uid); err != nil {
		t.Fatalf("push: %v", err)
	}
	h.addBookmark(t, "b2", "https://d2.example.com")
	if err := h.st.MarkDirty(ctx, h.uid); err != nil {
		t.Fatalf("dirty: %v", err)
	}
	bm := testRoot + "/bookmarks.json"
	before := h.pan.dlCount(bm)
	if err := h.engine.Reconcile(ctx, h.uid); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if h.pan.dlCount(bm) != before {
		t.Fatalf("脏本地且远端未变化时对账不应下载: before=%d after=%d", before, h.pan.dlCount(bm))
	}
	st, _ := h.st.GetSyncState(ctx, h.uid)
	if st.Dirty {
		t.Fatal("对账没有把本地改动推上去")
	}
	var p struct {
		Bookmarks []struct {
			ID string `json:"id"`
		} `json:"bookmarks"`
	}
	if err := json.Unmarshal(h.pan.get(testRoot+"/bookmarks.json"), &p); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(p.Bookmarks) != 2 {
		t.Fatalf("推送内容不完整: %+v", p)
	}
}

// 推送期间又有新改动时，不能被误标为已同步。
func TestPushKeepsDirtyWhenNewChangesArrive(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	h.addBookmark(t, "b1", "https://b1.example.com")
	if err := h.st.MarkDirty(ctx, h.uid); err != nil {
		t.Fatalf("mark dirty: %v", err)
	}
	h.pan.onFileWrite = func(p string) {
		if strings.HasSuffix(p, "bookmarks.json") {
			_ = h.st.MarkDirty(context.Background(), h.uid)
		}
	}
	if err := h.engine.Push(ctx, h.uid); err != nil {
		t.Fatalf("push: %v", err)
	}
	st, _ := h.st.GetSyncState(ctx, h.uid)
	if !st.Dirty {
		t.Fatal("推送期间的新改动被误标为已同步")
	}
}
