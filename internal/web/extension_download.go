package web

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"strings"

	"gitee.com/e7e7e7/mybookmark/extension"
)

// bundleFiles 是打进 zip 的文件清单（与 go:embed 保持一致）。
var bundleFiles = []string{
	"manifest.json", "popup.html", "popup.js", "options.html", "options.js",
	"background.js", "common.js", "sitesync.js", "icons/icon128.png",
}

// handleExtensionDownload GET /extension/download/{browser}：chrome | firefox。
// 无需登录（扩展文件不含任何机密，方便分享）。Firefox 版对 manifest 做 MV3 兼容改写。
func (s *Server) handleExtensionDownload(w http.ResponseWriter, r *http.Request) {
	browser := r.PathValue("browser")
	if browser != "chrome" && browser != "firefox" {
		http.NotFound(w, r)
		return
	}
	manifestRaw, err := fs.ReadFile(extension.Files, "manifest.json")
	if err != nil {
		http.Error(w, "扩展资源缺失", http.StatusInternalServerError)
		return
	}
	manifest := manifestRaw
	if browser == "firefox" {
		var m map[string]any
		if err := json.Unmarshal(manifestRaw, &m); err != nil {
			http.Error(w, "manifest 解析失败", http.StatusInternalServerError)
			return
		}
		// Firefox MV3 不支持 service_worker，用事件页脚本
		m["background"] = map[string]any{"scripts": []string{"background.js"}}
		// Firefox 自托管分发需要 gecko id 才能稳定安装
		m["browser_specific_settings"] = map[string]any{
			"gecko": map[string]any{"id": "mybookmark@bookmark.example.com", "strict_min_version": "115"},
		}
		manifest, err = json.MarshalIndent(m, "", "  ")
		if err != nil {
			http.Error(w, "manifest 生成失败", http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"bookmark-%s-extension.zip\"", browser))
	zw := zip.NewWriter(w)
	defer zw.Close()
	if err := addToZip(zw, "manifest.json", manifest); err != nil {
		return
	}
	for _, name := range bundleFiles[1:] {
		data, err := fs.ReadFile(extension.Files, name)
		if err != nil {
			s.log.Error("extension bundle missing file", "file", name, "err", err)
			continue
		}
		if err := addToZip(zw, name, data); err != nil {
			return
		}
	}
}

func addToZip(zw *zip.Writer, name string, data []byte) error {
	f, err := zw.Create(name)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return err
}

// connectTokenLabel 一键连接专用 Token 标签；重复连接时旧 Token 自动吊销（单一活跃凭据）。
const connectTokenLabel = "浏览器插件"

// handleExtensionConnect GET /extension/connect：已登录用户的一键连接页。
// 未登录由 requireUser 拦截（302 → /login）；签发前先吊销同标签旧 Token，
// 页面禁缓存，防止 Token 进入浏览器缓存。
func (s *Server) handleExtensionConnect(w http.ResponseWriter, r *http.Request, uid int64) {
	if err := s.st.DeleteAPITokensByLabel(r.Context(), uid, connectTokenLabel); err != nil {
		s.log.Warn("revoke old connect token failed", "uid", uid, "err", err)
	}
	token, err := s.auth.IssueAPIToken(r.Context(), uid, connectTokenLabel)
	if err != nil {
		http.Error(w, "签发连接令牌失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.renderFragment(w, "extension_connect", map[string]string{
		"BaseURL": strings.TrimSuffix(s.cfg.Server.BaseURL, "/"),
		"Token":   token,
	})
}
