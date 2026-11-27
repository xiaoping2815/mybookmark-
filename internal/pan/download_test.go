package pan

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDownload404IsNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error_code":31066,"error_msg":"file does not exist","request_id":1}`))
	}))
	defer srv.Close()

	c := New("k", "s")
	c.SetBaseURLs(srv.URL, srv.URL)

	if _, _, err := c.Download(context.Background(), "tok", "/apps/x/bookmarks.json"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("404 应映射为 ErrNotFound，实际: %v", err)
	}
	if _, err := c.ReadAll(context.Background(), "tok", "/apps/x/bookmarks.json"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReadAll 应返回 ErrNotFound，实际: %v", err)
	}
}

func TestDownloadErrorNeverNilWithoutError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := New("k", "s")
	c.SetBaseURLs(srv.URL, srv.URL)

	rc, _, err := c.Download(context.Background(), "tok", "/apps/x/a.json")
	if err == nil {
		t.Fatal("500 且响应无错误字段时必须返回 error，不能返回 (nil, nil)")
	}
	if rc != nil {
		t.Fatalf("出错时不应返回可读流，实际: %v", rc)
	}
}

// 200 直接返回文件内容（非 dlink 信封）时不能重复输出 peek 的 64KB。
func TestDownloadDirectContentNoDuplication(t *testing.T) {
	body := make([]byte, 200<<10) // > 64KB 缓冲，放大重复问题
	for i := range body {
		body[i] = byte('a' + i%26)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	c := New("k", "s")
	c.SetBaseURLs(srv.URL, srv.URL)
	got, err := c.ReadAll(context.Background(), "tok", "/apps/x/note.txt")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("内容不一致：got %d bytes, want %d", len(got), len(body))
	}
}

// Delete 必须检查 info[].errno，不能只看顶层 errno。
func TestDeleteChecksPerItemErrno(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errno":0,"info":[{"errno":-10,"path":"/apps/x/a.txt"}]}`))
	}))
	defer srv.Close()

	c := New("k", "s")
	c.SetBaseURLs(srv.URL, srv.URL)
	if err := c.Delete(context.Background(), "tok", "/apps/x/a.txt"); err == nil {
		t.Fatal("逐条失败（-10）时必须返回 error")
	}
	// -9（本来就不存在）视为成功
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errno":0,"info":[{"errno":-9,"path":"/apps/x/a.txt"}]}`))
	}))
	defer srv2.Close()
	c2 := New("k", "s")
	c2.SetBaseURLs(srv2.URL, srv2.URL)
	if err := c2.Delete(context.Background(), "tok", "/apps/x/a.txt"); err != nil {
		t.Fatalf("删除不存在的文件应视为成功，实际: %v", err)
	}
}

// GetDownloadURL：302 应返回 Location。
func TestGetDownloadURLFromRedirect(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/dlink?x=1", http.StatusFound)
	}))
	defer srv.Close()
	c := New("k", "s")
	c.SetBaseURLs(srv.URL, srv.URL)
	loc, err := c.GetDownloadURL(context.Background(), "tok", "/apps/x/bookmarks.json")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if loc != srv.URL+"/dlink?x=1" {
		t.Fatalf("loc = %q", loc)
	}
}

// GetDownloadURL：200 信封带 dlink 也应返回 dlink。
func TestGetDownloadURLEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"errno":0,"dlink":"http://d/abc"}`)
	}))
	defer srv.Close()
	c := New("k", "s")
	c.SetBaseURLs(srv.URL, srv.URL)
	loc, err := c.GetDownloadURL(context.Background(), "tok", "/apps/x/bookmarks.json")
	if err != nil || loc != "http://d/abc" {
		t.Fatalf("loc=%q err=%v", loc, err)
	}
}

// GetDownloadURL：200 直出内容 → ErrDirectNotSupported（调用方回退流式）。
func TestGetDownloadURLDirectContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("plain file content"))
	}))
	defer srv.Close()
	c := New("k", "s")
	c.SetBaseURLs(srv.URL, srv.URL)
	if _, err := c.GetDownloadURL(context.Background(), "tok", "/apps/x/bookmarks.json"); !errors.Is(err, ErrDirectNotSupported) {
		t.Fatalf("err = %v, want ErrDirectNotSupported", err)
	}
}

// GetDownloadURL：404/errno -9 应映射 ErrNotFound。
func TestGetDownloadURLNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error_code":31066,"error_msg":"file does not exist"}`))
	}))
	defer srv.Close()
	c := New("k", "s")
	c.SetBaseURLs(srv.URL, srv.URL)
	if _, err := c.GetDownloadURL(context.Background(), "tok", "/apps/x/none.json"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}
