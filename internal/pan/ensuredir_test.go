package pan

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 回归：/apps 是系统目录，对它 create 返回 errno=102（不是 -8）。
// EnsureDir 必须先 Stat，已存在就跳过，否则首次同步必然失败。
func TestEnsureDirSkipsExistingSystemDir(t *testing.T) {
	var creates []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := r.URL.Query().Get("method")
		switch method {
		case "list":
			p := r.URL.Query().Get("dir")
			if p == "/" {
				fmt.Fprint(w, `{"errno":0,"list":[{"path":"/apps","isdir":1,"server_filename":"apps"}]}`)
				return
			}
			fmt.Fprint(w, `{"errno":-9,"errmsg":"not found"}`)
		case "create":
			_ = r.ParseForm()
			p := r.PostForm.Get("path")
			creates = append(creates, p)
			if p == "/apps" {
				// 百度对系统目录就是 102
				fmt.Fprint(w, `{"errno":102,"errmsg":""}`)
				return
			}
			fmt.Fprint(w, `{"errno":0,"isdir":1}`)
		default:
			fmt.Fprint(w, `{"errno":0}`)
		}
	}))
	defer srv.Close()

	c := New("k", "s")
	c.SetBaseURLs(srv.URL, srv.URL)
	if err := c.EnsureDir(context.Background(), "tok", "/apps/我的书签/12345"); err != nil {
		t.Fatalf("EnsureDir: %v", err)
	}
	for _, p := range creates {
		if p == "/apps" {
			t.Fatalf("不应尝试创建 /apps，实际 create 调用: %v", creates)
		}
	}
	if len(creates) != 2 {
		t.Fatalf("应只创建两级子目录，实际: %v", creates)
	}
	if !strings.HasSuffix(creates[0], "我的书签") || !strings.HasSuffix(creates[1], "12345") {
		t.Fatalf("创建顺序/路径不对: %v", creates)
	}
}
