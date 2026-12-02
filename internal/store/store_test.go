package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"gitee.com/e7e7e7/mybookmark/internal/config"
	"gitee.com/e7e7e7/mybookmark/internal/idgen"
	"gitee.com/e7e7e7/mybookmark/internal/model"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	// 注入测试用剪贴板加密器（敏感字段加密与惰性迁移路径的测试前提）
	st.SetClipboardCipher(testClipboardCipher(t))
	return st
}

func testClipboardCipher(t *testing.T) ClipboardCipher {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	c, err := config.NewCipher(key)
	if err != nil {
		t.Fatalf("new clipboard cipher: %v", err)
	}
	return c
}

func mustUser(t *testing.T, st *Store) int64 {
	t.Helper()
	id, err := st.UpsertUser(context.Background(), "uk-test-1", "测试用户", []byte("a"), []byte("r"), 0)
	if err != nil {
		t.Fatalf("upsert user: %v", err)
	}
	return id
}

func TestBookmarkCRUDAndDedupe(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	uid := mustUser(t, st)

	b := &model.Bookmark{ID: "b1", URL: "https://example.com/a", URLNorm: "https://example.com/a",
		Title: "示例", Tags: []string{"go", "web"}}
	if err := st.CreateBookmark(ctx, uid, b); err != nil {
		t.Fatalf("create: %v", err)
	}

	// 归一化键冲突应返回 ErrDuplicate
	dup := &model.Bookmark{ID: "b2", URL: "https://example.com/a?utm_source=x", URLNorm: "https://example.com/a", Title: "重复"}
	if err := st.CreateBookmark(ctx, uid, dup); err != ErrDuplicate {
		t.Fatalf("expect ErrDuplicate, got %v", err)
	}

	got, err := st.GetBookmark(ctx, uid, "b1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(got.Tags) != 2 || got.Tags[0] != "go" {
		t.Fatalf("tags = %v", got.Tags)
	}

	// 收藏切换
	got.Favorite = true
	if err := st.UpdateBookmark(ctx, uid, got); err != nil {
		t.Fatalf("update: %v", err)
	}
	items, total, err := st.ListBookmarks(ctx, uid, BookmarkFilter{Favorite: true})
	if err != nil || total != 1 || len(items) != 1 || !items[0].Favorite {
		t.Fatalf("favorite filter: total=%d err=%v", total, err)
	}

	// 删除
	if err := st.DeleteBookmark(ctx, uid, "b1"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := st.GetBookmark(ctx, uid, "b1"); err != ErrNotFound {
		t.Fatalf("expect ErrNotFound, got %v", err)
	}
}

func TestSearchFallbackAndFTS(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	uid := mustUser(t, st)

	items := []*model.Bookmark{
		{ID: "s1", URL: "https://go.dev/doc", URLNorm: "https://go.dev/doc", Title: "Go 官方文档"},
		{ID: "s2", URL: "https://sqlite.org/fts5", URLNorm: "https://sqlite.org/fts5", Title: "SQLite FTS5 全文搜索"},
	}
	for _, b := range items {
		if err := st.CreateBookmark(ctx, uid, b); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	// ≥3 字符走 FTS（trigram）
	got, total, err := st.ListBookmarks(ctx, uid, BookmarkFilter{Query: "SQLite"})
	if err != nil {
		t.Fatalf("fts query: %v", err)
	}
	if total != 1 || len(got) != 1 || got[0].ID != "s2" {
		t.Fatalf("fts result total=%d items=%v", total, got)
	}

	// 中文短查询走 LIKE
	got, total, err = st.ListBookmarks(ctx, uid, BookmarkFilter{Query: "文档"})
	if err != nil {
		t.Fatalf("like query: %v", err)
	}
	if total != 1 || got[0].ID != "s1" {
		t.Fatalf("like result total=%d", total)
	}
}

func TestPaginationDefaults(t *testing.T) {
	page, size := NormalizePaging(0, 0)
	if page != 1 || size != 50 {
		t.Fatalf("defaults = %d/%d, want 1/50", page, size)
	}
	if _, size := NormalizePaging(1, 500); size != 200 {
		t.Fatalf("max size = %d, want 200", size)
	}
}

func TestFolderDeleteKeepsBookmarks(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	uid := mustUser(t, st)

	parent := &model.Folder{ID: "f-parent", Name: "开发"}
	if err := st.CreateFolder(ctx, uid, parent); err != nil {
		t.Fatalf("create parent: %v", err)
	}
	child := &model.Folder{ID: "f-child", ParentID: parent.ID, Name: "Golang"}
	if err := st.CreateFolder(ctx, uid, child); err != nil {
		t.Fatalf("create child: %v", err)
	}
	b := &model.Bookmark{ID: "fb1", URL: "https://go.dev", URLNorm: "https://go.dev", Title: "Go", FolderID: child.ID}
	if err := st.CreateBookmark(ctx, uid, b); err != nil {
		t.Fatalf("create bookmark: %v", err)
	}

	if err := st.DeleteFolder(ctx, uid, child.ID); err != nil {
		t.Fatalf("delete folder: %v", err)
	}
	// 书签保留，folder_id 置空
	got, err := st.GetBookmark(ctx, uid, "fb1")
	if err != nil {
		t.Fatalf("bookmark should survive folder deletion: %v", err)
	}
	if got.FolderID != "" {
		t.Fatalf("folder_id = %q, want empty", got.FolderID)
	}
}

func TestClipboardAndTools(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	uid := mustUser(t, st)

	for i := 0; i < 3; i++ {
		e := &model.ClipboardEntry{Type: "text", Content: "hello"}
		if err := st.AddClipboard(ctx, uid, e); err != nil {
			t.Fatalf("add clipboard: %v", err)
		}
	}
	entries, err := st.ListClipboard(ctx, uid, 10)
	if err != nil || len(entries) != 3 {
		t.Fatalf("list clipboard: n=%d err=%v", len(entries), err)
	}
	if err := st.TrimClipboard(ctx, uid, 1); err != nil {
		t.Fatalf("trim: %v", err)
	}
	entries, _ = st.ListClipboard(ctx, uid, 10)
	if len(entries) != 1 {
		t.Fatalf("after trim n=%d, want 1", len(entries))
	}

	if err := st.AddTool(ctx, uid, &model.Tool{Name: "Excalidraw", URL: "https://excalidraw.com"}); err != nil {
		t.Fatalf("add tool: %v", err)
	}
	tools, err := st.ListTools(ctx, uid)
	if err != nil || len(tools) != 1 {
		t.Fatalf("list tools: %v", err)
	}
}

func TestUploadResumeState(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	uid := mustUser(t, st)

	up, err := st.CreateUpload(ctx, uid, "/apps/我的书签/uk/files/big.zip", 9<<20)
	if err != nil {
		t.Fatalf("create upload: %v", err)
	}
	if err := st.MarkBlockDone(ctx, uid, up.ID, 0); err != nil {
		t.Fatalf("mark: %v", err)
	}
	if err := st.MarkBlockDone(ctx, uid, up.ID, 0); err != nil { // 幂等
		t.Fatalf("mark idempotent: %v", err)
	}
	if err := st.MarkBlockDone(ctx, uid, up.ID, 1); err != nil {
		t.Fatalf("mark 1: %v", err)
	}
	got, err := st.GetUpload(ctx, uid, up.ID)
	if err != nil {
		t.Fatalf("get upload: %v", err)
	}
	if len(got.Done) != 2 {
		t.Fatalf("done = %v, want [0 1]", got.Done)
	}
	if err := st.FinishUpload(ctx, uid, up.ID); err != nil {
		t.Fatalf("finish: %v", err)
	}
	pending, err := st.ListPendingUploads(ctx, uid)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %v, err=%v", pending, err)
	}
}

func TestAPITokenAndSession(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	uid := mustUser(t, st)

	if err := st.CreateAPIToken(ctx, uid, "hash-1", "extension"); err != nil {
		t.Fatalf("create token: %v", err)
	}
	got, err := st.UserByAPIToken(ctx, "hash-1")
	if err != nil || got != uid {
		t.Fatalf("token user = %d, err=%v", got, err)
	}

	if err := st.CreateSession(ctx, uid, "sess-1", 4102444800); err != nil {
		t.Fatalf("create session: %v", err)
	}
	sid, err := st.SessionUser(ctx, "sess-1")
	if err != nil || sid != uid {
		t.Fatalf("session user = %d err=%v", sid, err)
	}
	_ = st.DeleteSession(ctx, "sess-1")
	if _, err := st.SessionUser(ctx, "sess-1"); err != ErrNotFound {
		t.Fatalf("expect ErrNotFound after delete, got %v", err)
	}
}

func TestSyncStateTransitions(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	uid := mustUser(t, st)

	if err := st.MarkDirty(ctx, uid); err != nil {
		t.Fatalf("mark dirty: %v", err)
	}
	users, err := st.DirtyUsers(ctx)
	if err != nil || len(users) != 1 {
		t.Fatalf("dirty users = %v err=%v", users, err)
	}
	if err := st.SetSynced(ctx, uid, 7); err != nil {
		t.Fatalf("set synced: %v", err)
	}
	stt, _ := st.GetSyncState(ctx, uid)
	if stt.Dirty || stt.Revision != 7 {
		t.Fatalf("state = %+v", stt)
	}
	users, _ = st.DirtyUsers(ctx)
	if len(users) != 0 {
		t.Fatalf("dirty should be empty: %v", users)
	}
}

// 标签搜索：≥3 字走 FTS（tags 列已入全文索引）。
func TestSearchMatchesTagsFTS(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	uid := mustUser(t, s)
	b := &model.Bookmark{ID: idgen.New(), URL: "https://go.example.com/", URLNorm: "https://go.example.com/",
		Title: "某Go站点", Description: "", Tags: []string{"golang教程"}}
	if err := s.CreateBookmark(ctx, uid, b); err != nil {
		t.Fatalf("create: %v", err)
	}
	items, _, err := s.ListBookmarks(ctx, uid, BookmarkFilter{Query: "golang"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(items) != 1 || items[0].ID != b.ID {
		t.Fatalf("按标签全文搜索未命中: %+v", items)
	}
}

// 标签搜索：2 字中文标签走 LIKE 兜底，同样要命中。
func TestSearchMatchesTagsShort(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	uid := mustUser(t, s)
	b := &model.Bookmark{ID: idgen.New(), URL: "https://fe.example.com/", URLNorm: "https://fe.example.com/",
		Title: "前端小站", Description: "", Tags: []string{"前端"}}
	if err := s.CreateBookmark(ctx, uid, b); err != nil {
		t.Fatalf("create: %v", err)
	}
	items, _, err := s.ListBookmarks(ctx, uid, BookmarkFilter{Query: "前端"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(items) != 1 || items[0].ID != b.ID {
		t.Fatalf("短词标签搜索未命中: %+v", items)
	}
}

// 剪贴板敏感字段加密：文本 content 与文件 fileName 加密落库（enc: 前缀），
// 文件 content（网盘路径）按设计保持明文；读出为明文（API 契约不变）；
// 旧明文行（无 enc: 前缀）读出后自动重加密（惰性迁移）。
func TestClipboardEncryption(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	uid := mustUser(t, st)

	if err := st.AddClipboard(ctx, uid, &model.ClipboardEntry{Type: "text", Content: "秘密内容 secret"}); err != nil {
		t.Fatalf("add text: %v", err)
	}
	if err := st.AddClipboard(ctx, uid, &model.ClipboardEntry{ID: "f1", Type: "file",
		Content: "/apps/我的书签/uk/files/a.bin", FileName: "秘密文件名.bin"}); err != nil {
		t.Fatalf("add file: %v", err)
	}

	// SQLite 中只存密文
	rows, err := st.db.QueryContext(ctx, `SELECT type, content, file_name FROM clipboard_entries WHERE user_id = ?`, uid)
	if err != nil {
		t.Fatalf("query stored: %v", err)
	}
	var sawText, sawFile bool
	for rows.Next() {
		var typ, content, fileName string
		if err := rows.Scan(&typ, &content, &fileName); err != nil {
			t.Fatalf("scan: %v", err)
		}
		switch typ {
		case "text":
			sawText = true
			if !strings.HasPrefix(content, "enc:") {
				t.Fatalf("文本 content 未加密存储: %q", content)
			}
		case "file":
			sawFile = true
			if content != "/apps/我的书签/uk/files/a.bin" || !strings.HasPrefix(fileName, "enc:") {
				t.Fatalf("文件条目加密存储不正确: content=%q fileName=%q", content, fileName)
			}
		}
	}
	rows.Close()
	if !sawText || !sawFile {
		t.Fatalf("条目缺失: text=%v file=%v", sawText, sawFile)
	}

	// 读出为明文（API 契约不变）
	entries, err := st.ListClipboard(ctx, uid, 10)
	if err != nil || len(entries) != 2 {
		t.Fatalf("list: n=%d err=%v", len(entries), err)
	}
	byID := map[string]model.ClipboardEntry{}
	for _, e := range entries {
		byID[e.ID] = e
	}
	if byID["f1"].FileName != "秘密文件名.bin" || byID["f1"].Content != "/apps/我的书签/uk/files/a.bin" {
		t.Fatalf("文件条目解密不正确: %+v", byID["f1"])
	}
	var textEntry model.ClipboardEntry
	for _, e := range entries {
		if e.Type == "text" {
			textEntry = e
		}
	}
	if textEntry.Content != "秘密内容 secret" {
		t.Fatalf("文本条目解密不正确: %q", textEntry.Content)
	}

	// 惰性迁移：旧明文行读出明文并自动重加密回写
	if _, err := st.db.ExecContext(ctx, `INSERT INTO clipboard_entries
		(id, user_id, type, content, file_name, file_size, sha256, device, created_at)
		VALUES ('legacy1', ?, 'text', '旧明文 legacy', '', 0, '', 'web', 1)`, uid); err != nil {
		t.Fatalf("seed legacy: %v", err)
	}
	entries, err = st.ListClipboard(ctx, uid, 10)
	if err != nil {
		t.Fatalf("list after legacy: %v", err)
	}
	var legacy model.ClipboardEntry
	for _, e := range entries {
		if e.ID == "legacy1" {
			legacy = e
		}
	}
	if legacy.Content != "旧明文 legacy" {
		t.Fatalf("旧明文未按明文读出: %q", legacy.Content)
	}
	var stored string
	if err := st.db.QueryRowContext(ctx, `SELECT content FROM clipboard_entries WHERE id = 'legacy1'`).Scan(&stored); err != nil {
		t.Fatalf("recheck: %v", err)
	}
	if !strings.HasPrefix(stored, "enc:") {
		t.Fatalf("惰性迁移未重加密: %q", stored)
	}
}
