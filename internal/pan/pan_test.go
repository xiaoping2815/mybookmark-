package pan

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
)

func TestEncodePath(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/apps/我的书签/uk/bookmarks.json", "/apps/%E6%88%91%E7%9A%84%E4%B9%A6%E7%AD%BE/uk/bookmarks.json"},
		{"/", "/"},
		{"", ""},
		{"/a b/c", "/a%20b/c"},
	}
	for _, c := range cases {
		if got := EncodePath(c.in); got != c.want {
			t.Fatalf("EncodePath(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// fakePan 模拟百度端，记录请求。
type fakePan struct {
	mu       sync.Mutex
	preSizes []string
	blocks   []string
	created  map[string]string
	srv      *httptest.Server
}

func newFakePan(t *testing.T) *fakePan {
	f := &fakePan{created: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/2.0/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		grant := r.Form.Get("grant_type")
		fmt.Fprintf(w, `{"access_token":"at-%s","refresh_token":"rt-1","expires_in":2592000}`, grant)
	})
	mux.HandleFunc("/rest/2.0/xpan/nas", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"baidu_name":"张三","netdisk_name":"张三的网盘","uk":12345,"avatar_url":"http://x/a.png"}`)
	})
	mux.HandleFunc("/rest/2.0/xpan/file", func(w http.ResponseWriter, r *http.Request) {
		method := r.URL.Query().Get("method")
		switch method {
		case "list":
			fmt.Fprint(w, `{"errno":0,"list":[{"fs_id":1,"path":"/apps/x/a.json","server_filename":"a.json","size":10,"isdir":0,"server_mtime":1700000000}]}`)
		case "precreate":
			_ = r.ParseForm()
			f.mu.Lock()
			f.preSizes = append(f.preSizes, r.Form.Get("size"))
			f.mu.Unlock()
			fmt.Fprintf(w, `{"errno":0,"uploadid":"uid-1","return_type":1,"block_list":[%s]}`, quoteAll(r.Form.Get("block_list")))
		case "create":
			_ = r.ParseForm()
			f.mu.Lock()
			f.created[r.Form.Get("path")] = r.Form.Get("size")
			f.mu.Unlock()
			fmt.Fprint(w, `{"errno":0}`)
		case "download":
			fmt.Fprintf(w, `{"errno":0,"dlink":"%s/dlink/file"}`, f.srv.URL)
		case "filemanager":
			fmt.Fprint(w, `{"errno":0}`)
		default:
			fmt.Fprint(w, `{"errno":0}`)
		}
	})
	mux.HandleFunc("/rest/2.0/pcs/superfile2", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(8 << 20)
		seq := r.URL.Query().Get("partseq")
		f.mu.Lock()
		f.blocks = append(f.blocks, seq)
		f.mu.Unlock()
		fmt.Fprint(w, `{"md5":"x"}`)
	})
	mux.HandleFunc("/dlink/file", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "pan.baidu.com" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		fmt.Fprint(w, `{"hello":"world"}`)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func quoteAll(jsonList string) string {
	// 把 ["a","b"] 透传（fake 端直接回显）
	return strings.TrimSuffix(strings.TrimPrefix(jsonList, "["), "]")
}

func (f *fakePan) client() *Client {
	c := New("app-key", "secret-key")
	c.SetBaseURLs(f.srv.URL, f.srv.URL)
	return c
}

func TestUploadChunking(t *testing.T) {
	f := newFakePan(t)
	c := f.client()
	ctx := context.Background()

	size := int64(9<<20 + 123) // 3 片
	data := bytes.Repeat([]byte("a"), int(size))
	if err := c.Upload(ctx, "at", "/apps/我的书签/uk/big.bin", bytes.NewReader(data), size); err != nil {
		t.Fatalf("upload: %v", err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.preSizes) != 1 || f.preSizes[0] != fmt.Sprint(size) {
		t.Fatalf("precreate sizes = %v, want [%d]", f.preSizes, size)
	}
	if len(f.blocks) != 3 {
		t.Fatalf("uploaded chunks = %d, want 3", len(f.blocks))
	}
	if got := f.created["/apps/我的书签/uk/big.bin"]; got != fmt.Sprint(size) {
		t.Fatalf("create size = %q", got)
	}
}

func TestUploadTooLarge(t *testing.T) {
	f := newFakePan(t)
	c := f.client()
	err := c.Upload(context.Background(), "at", "/p", bytes.NewReader([]byte("x")), MaxUploadBytes+1)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

func TestExchangeAndUInfo(t *testing.T) {
	f := newFakePan(t)
	c := f.client()
	ctx := context.Background()

	tok, err := c.ExchangeCode(ctx, "code-1", "https://x/cb")
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if tok.AccessToken != "at-authorization_code" || tok.RefreshToken != "rt-1" {
		t.Fatalf("token = %+v", tok)
	}
	if _, err := c.Refresh(ctx, "rt-1"); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	ui, err := c.UInfo(ctx, tok.AccessToken)
	if err != nil {
		t.Fatalf("uinfo: %v", err)
	}
	if ui.UK != "12345" || ui.Name != "张三的网盘" {
		t.Fatalf("uinfo = %+v", ui)
	}
}

func TestListAndDownload(t *testing.T) {
	f := newFakePan(t)
	c := f.client()
	ctx := context.Background()

	list, err := c.ListDir(ctx, "at", "/apps/x")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 1 || list[0].Name != "a.json" || list[0].IsDir {
		t.Fatalf("list = %+v", list)
	}

	data, err := c.ReadAll(ctx, "at", "/apps/x/a.json")
	if err != nil {
		t.Fatalf("read all: %v", err)
	}
	if string(data) != `{"hello":"world"}` {
		t.Fatalf("data = %s", data)
	}
}

func TestAuthorizeURL(t *testing.T) {
	c := New("my-key", "sec")
	u, err := url.Parse(c.AuthorizeURL("state-1", "https://bookmark.example.com/oauth/callback"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	q := u.Query()
	if q.Get("client_id") != "my-key" || q.Get("scope") != "basic,netdisk" || q.Get("state") != "state-1" {
		t.Fatalf("query = %v", q)
	}
	if q.Get("response_type") != "code" {
		t.Fatalf("response_type = %s", q.Get("response_type"))
	}
}

func TestErrnoMapping(t *testing.T) {
	cases := []struct {
		errno int
		want  error
	}{
		{-9, ErrNotFound},
		{-8, ErrAlreadyExists},
		{31064, ErrRateLimited},
		{-6, ErrUnauthorized},
	}
	for _, c := range cases {
		err := apiErr("test", c.errno, "x")
		if !errors.Is(err, c.want) {
			t.Fatalf("errno %d: errors.Is(%v) = false", c.errno, c.want)
		}
	}
}

func TestSpoolHashes(t *testing.T) {
	tmp, err := os.CreateTemp(t.TempDir(), "spool-*")
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Close()
	data := bytes.Repeat([]byte("b"), ChunkSize+10)
	n, hashes, err := spool(tmp, bytes.NewReader(data))
	if err != nil {
		t.Fatalf("spool: %v", err)
	}
	if n != int64(len(data)) || len(hashes) != 2 {
		t.Fatalf("n=%d hashes=%d", n, len(hashes))
	}
	if len(hashes[0]) != 32 || len(hashes[1]) != 32 {
		t.Fatalf("bad hashes: %v", hashes)
	}
}

var _ io.Reader = (*strings.Reader)(nil)
