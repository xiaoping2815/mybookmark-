package pan

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 百度 token 端点不接收 chunked 请求体：必须带 Content-Length 且表单可解析。
func TestPostFormSendsContentLength(t *testing.T) {
	var got struct {
		ct      string
		length  int64
		grant   string
		secret  string
		chunked bool
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.ct = r.Header.Get("Content-Type")
		got.length = r.ContentLength
		got.chunked = len(r.TransferEncoding) > 0 && r.TransferEncoding[0] == "chunked"
		_ = r.ParseForm()
		got.grant = r.PostForm.Get("grant_type")
		got.secret = r.PostForm.Get("client_secret")
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Errorf("read body: %v", err)
		}
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"invalid code"}`))
	}))
	defer srv.Close()

	c := New("key-1", "secret-1")
	c.SetBaseURLs(srv.URL, srv.URL)
	if _, err := c.ExchangeCode(context.Background(), "the-code", "https://example.com/cb"); err == nil {
		t.Fatal("expected error from fake token endpoint")
	}

	if got.chunked {
		t.Fatal("请求体用了 chunked，百度会回 unsupported_grant_type")
	}
	if got.length <= 0 {
		t.Fatalf("ContentLength = %d，应为正数", got.length)
	}
	if got.ct != "application/x-www-form-urlencoded" {
		t.Fatalf("Content-Type = %q", got.ct)
	}
	if got.grant != "authorization_code" {
		t.Fatalf("grant_type = %q", got.grant)
	}
	if got.secret != "secret-1" {
		t.Fatalf("client_secret = %q", got.secret)
	}
}
