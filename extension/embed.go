// Package extension 内嵌扩展全部文件，供服务端按浏览器类型动态打包下载。
package extension

import "embed"

//go:embed manifest.json *.html *.js icons/*
var Files embed.FS
