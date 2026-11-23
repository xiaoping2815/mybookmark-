package web

import (
	"io/fs"
	"net/http"

	"gitee.com/e7e7e7/mybookmark/web"
)

func staticFS() fs.FS {
	sub, err := fs.Sub(webui.FS, "static")
	if err != nil {
		panic(err)
	}
	return sub
}

var _ = http.NoBody
