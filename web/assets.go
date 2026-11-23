// Package webui 打包前端模板与静态资源，随二进制分发（go:embed）。
package webui

import "embed"

// FS 包含 templates/ 与 static/ 目录。
//
//go:embed templates static
var FS embed.FS
