// Package web 提供 HTML 页面与 JSON API。
package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"gitee.com/e7e7e7/mybookmark/internal/auth"
	"gitee.com/e7e7e7/mybookmark/internal/config"
	"gitee.com/e7e7e7/mybookmark/internal/pan"
	"gitee.com/e7e7e7/mybookmark/internal/store"
	"gitee.com/e7e7e7/mybookmark/internal/summarizer"
	"gitee.com/e7e7e7/mybookmark/internal/syncer"
	"gitee.com/e7e7e7/mybookmark/web"
)

// Server 汇集 HTTP 处理所需依赖。
type Server struct {
	cfg        *config.Config
	st         *store.Store
	auth       *auth.Service
	sync       *syncer.Engine
	pan        *pan.Client
	log        *slog.Logger
	summarizer *summarizer.Client
	tmpl       map[string]*template.Template
	tmpDir     string
	staticV    string // embed 静态资源内容短哈希，模板引用的版本参数

	mu       sync.Mutex
	inflight map[int64]int // 每用户进行中的大文件上传数

	clipboardMu      sync.Mutex
	clipboardUnlocks map[int64]int64 // 剪贴板二次密码 unlock token 到期时间（unix），内存 + TTL

	qrCreateMu   sync.Mutex
	qrCreateHits map[string][]time.Time // 扫码码生成限流：按 IP 记录最近时间戳
}

// New 构造 Server 并解析模板。
func New(cfg *config.Config, st *store.Store, a *auth.Service, sy *syncer.Engine, pc *pan.Client, log *slog.Logger) (*Server, error) {
	if log == nil {
		log = slog.Default()
	}
	s := &Server{
		cfg: cfg, st: st, auth: a, sync: sy, pan: pc, log: log,
		tmpl:             map[string]*template.Template{},
		tmpDir:           path.Join(cfg.Data.Dir, "tmp"),
		inflight:         map[int64]int{},
		clipboardUnlocks: map[int64]int64{},
		qrCreateHits:     map[string][]time.Time{},
	}
	summ, err := summarizer.New(cfg.LLM)
	if err != nil {
		return nil, err
	}
	s.summarizer = summ
	s.staticV = staticVersion()
	funcs := template.FuncMap{
		"staticV": func() string { return s.staticV },
		// 剪贴板预览：前 30% 字符（最少 12、最多 200），便于辨认是哪条内容；
		// 完整明文仍只在点「显示」后经 API 获取。
		"clipPreview": func(v string) string {
			r := []rune(v)
			if len(r) == 0 {
				return ""
			}
			n := len(r) * 30 / 100
			if n < 12 {
				n = 12
			}
			if n > 200 {
				n = 200
			}
			if n >= len(r) {
				return v
			}
			return string(r[:n]) + "…"
		},
	}
	pages := []string{"login", "qrconfirm", "list", "files", "clipboard", "tools", "settings", "privacy", "terms", "extension_connect", "shares", "share"}
	for _, p := range pages {
		pattern := []string{"templates/" + p + ".html"}
		if p != "login" && p != "qrconfirm" && p != "extension_connect" && p != "share" {
			pattern = append([]string{"templates/layout.html"}, pattern...)
		}
		t, err := template.New(p).Funcs(funcs).ParseFS(webui.FS, pattern...)
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %w", p, err)
		}
		s.tmpl[p] = t
	}
	return s, nil
}

// staticVersion 计算 embed 静态资源（app.css+app.js）的内容短哈希。
// 资源一变哈希就变，URL 随之变化，public,max-age=86400 的长缓存不会拿旧文件。
func staticVersion() string {
	h := sha1.New()
	for _, name := range []string{"static/app.css", "static/app.js"} {
		b, err := webui.FS.ReadFile(name)
		if err != nil {
			return "dev"
		}
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))[:8]
}

// Router 注册全部路由（Go 1.22+ 方法模式）。
func (s *Server) Router() http.Handler {
	mux := http.NewServeMux()

	// 静态资源
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS()))))

	// 认证
	mux.HandleFunc("GET /login", s.handleLoginPage)

	// 公开文档页（无需登录）
	mux.HandleFunc("GET /privacy", s.handlePrivacyPage)
	mux.HandleFunc("GET /terms", s.handleTermsPage)
	mux.HandleFunc("GET /login/baidu", s.handleLoginStart)
	mux.HandleFunc("POST /login/consent", s.handleLoginConsent)
	mux.HandleFunc("GET /oauth/callback", s.handleOAuthCallback)

	// 扫码登录（会话迁移）：生成/轮询免登录，确认需已登录
	mux.HandleFunc("POST /api/v1/login/qr/create", s.handleLoginQRCreate)
	mux.HandleFunc("GET /api/v1/login/qr/status", s.handleLoginQRStatus)
	mux.HandleFunc("GET /login/qr/confirm", s.requireUser(s.handleLoginQRConfirmPage))
	mux.HandleFunc("POST /login/qr/confirm", s.requireUser(s.handleLoginQRConfirm))

	// 浏览器扩展：下载包（免登录）与一键连接页
	mux.HandleFunc("GET /extension/download/{browser}", s.handleExtensionDownload)
	mux.HandleFunc("GET /extension/connect", s.requireUser(s.handleExtensionConnect))

	// 分享：标签 / 网盘资源（剪贴板不支持分享）
	mux.HandleFunc("GET /shares", s.requireUser(s.handleSharesPage))
	mux.HandleFunc("GET /shares/with-me", s.requireUser(func(w http.ResponseWriter, r *http.Request, _ int64) {
		http.Redirect(w, r, "/shares?view=withme", http.StatusFound)
	}))
	mux.HandleFunc("POST /shares/create", s.requireUser(s.handleShareCreate))
	mux.HandleFunc("POST /shares/{id}/{action}", s.requireUser(s.handleShareAction))
	mux.HandleFunc("GET /s/{slug}", s.requireUser(s.handleShareView))
	mux.HandleFunc("POST /s/{slug}", s.requireUser(s.handleShareView))
	mux.HandleFunc("GET /s/{slug}/download", s.requireUser(s.handleShareDownload))
	mux.HandleFunc("POST /logout", s.requireUser(s.handleLogout))

	// 页面
	mux.HandleFunc("GET /{$}", s.requireUser(s.handleList))
	mux.HandleFunc("GET /clipboard", s.requireUser(s.handleClipboardPage))
	mux.HandleFunc("GET /tools", s.requireUser(s.handleToolsPage))
	mux.HandleFunc("GET /files", s.requireUser(s.handleFilesPage))
	mux.HandleFunc("GET /files/download", s.requireUser(s.handleFileDownload))
	mux.HandleFunc("GET /settings", s.requireUser(s.handleSettingsPage))

	// 表单动作
	mux.HandleFunc("POST /bookmarks", s.requireUser(s.handleBookmarkSave))
	mux.HandleFunc("POST /bookmarks/{id}/delete", s.requireUser(s.handleBookmarkDelete))
	mux.HandleFunc("POST /bookmarks/{id}/favorite", s.requireUser(s.handleBookmarkFavorite))
	mux.HandleFunc("POST /folders", s.requireUser(s.handleFolderCreate))
	mux.HandleFunc("POST /folders/{id}/rename", s.requireUser(s.handleFolderRename))
	mux.HandleFunc("POST /folders/{id}/delete", s.requireUser(s.handleFolderDelete))
	mux.HandleFunc("POST /clipboard/text", s.requireUser(s.handleClipboardText))
	mux.HandleFunc("POST /clipboard/file", s.requireUser(s.handleClipboardFile))
	mux.HandleFunc("POST /clipboard/{id}/delete", s.requireUser(s.handleClipboardDelete))
	mux.HandleFunc("POST /clipboard/{id}/verify", s.requireUser(s.handleClipboardVerify))
	mux.HandleFunc("POST /clipboard/password/verify", s.requireUser(s.handleClipboardPasswordVerify))
	mux.HandleFunc("POST /clipboard/password/reset", s.requireUser(s.handleClipboardPasswordReset))
	mux.HandleFunc("GET /clipboard/password/status", s.requireUser(s.handleClipboardPasswordStatus))
	mux.HandleFunc("POST /files/mkdir", s.requireUser(s.handleFileMkdir))
	mux.HandleFunc("POST /files/rename", s.requireUser(s.handleFileRename))
	mux.HandleFunc("POST /files/move", s.requireUser(s.handleFileMove))
	mux.HandleFunc("POST /files/paste", s.requireUser(s.handleFilePaste))
	mux.HandleFunc("POST /files/delete", s.requireUser(s.handleFileDelete))
	mux.HandleFunc("POST /tools", s.requireUser(s.handleToolCreate))
	mux.HandleFunc("POST /tools/{id}/delete", s.requireUser(s.handleToolDelete))
	mux.HandleFunc("GET /export", s.requireUser(s.handleExport))
	mux.HandleFunc("POST /import", s.requireUser(s.handleImport))
	mux.HandleFunc("POST /settings/sync", s.requireUser(s.handleSyncNow))
	mux.HandleFunc("POST /settings/token", s.requireUser(s.handleIssueToken))

	// JSON API
	mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	mux.HandleFunc("GET /api/v1/bookmarks", s.apiUser(s.apiListBookmarks))
	mux.HandleFunc("POST /api/v1/bookmarks", s.apiUser(s.apiCreateBookmark))
	mux.HandleFunc("GET /api/v1/bookmarks/{id}", s.apiUser(s.apiGetBookmark))
	mux.HandleFunc("PATCH /api/v1/bookmarks/{id}", s.apiUser(s.apiUpdateBookmarkMeta))
	mux.HandleFunc("POST /api/v1/metadata", s.apiUser(s.apiMetadata))
	mux.HandleFunc("DELETE /api/v1/bookmarks/{id}", s.apiUser(s.apiDeleteBookmark))
	mux.HandleFunc("GET /api/v1/folders", s.apiUser(s.apiListFolders))
	mux.HandleFunc("POST /api/v1/folders", s.apiUser(s.apiCreateFolder))
	mux.HandleFunc("PATCH /api/v1/folders/{id}", s.apiUser(s.apiUpdateFolder))
	mux.HandleFunc("DELETE /api/v1/folders/{id}", s.apiUser(s.apiDeleteFolder))
	mux.HandleFunc("GET /api/v1/tags", s.apiUser(s.apiListTags))
	mux.HandleFunc("POST /api/v1/history/batch", s.apiUser(s.apiHistoryBatch))
	mux.HandleFunc("GET /api/v1/clipboard", s.apiUser(s.apiListClipboard))
	mux.HandleFunc("GET /api/v1/clipboard/item", s.apiUser(s.apiClipboardItem))
	mux.HandleFunc("POST /api/v1/clipboard/text", s.apiUser(s.apiCreateClipboardText))
	mux.HandleFunc("POST /api/v1/clipboard/file", s.apiUser(s.apiCreateClipboardFile))
	mux.HandleFunc("GET /api/v1/tools", s.apiUser(s.apiListTools))
	mux.HandleFunc("GET /api/v1/sync/status", s.apiUser(s.apiSyncStatus))
	mux.HandleFunc("POST /api/v1/sync/push", s.apiUser(s.apiSyncPush))
	mux.HandleFunc("POST /api/v1/sync/pull", s.apiUser(s.apiSyncPull))
	mux.HandleFunc("GET /api/v1/sync/state", s.apiUser(s.apiSyncState))
	mux.HandleFunc("POST /api/v1/sync/delta", s.apiUser(s.apiSyncDelta))
	mux.HandleFunc("POST /api/v1/sync/ack", s.apiUser(s.apiSyncAck))
	mux.HandleFunc("GET /api/v1/history", s.apiUser(s.apiHistoryList))
	mux.HandleFunc("DELETE /api/v1/history", s.apiUser(s.apiHistoryClear))
	mux.HandleFunc("POST /settings/clipboard-password", s.requireUser(s.handleClipboardPasswordSettings))
	mux.HandleFunc("POST /settings/history-sync", s.requireUser(s.handleHistorySyncToggle))
	mux.HandleFunc("POST /settings/history-clear", s.requireUser(s.handleHistoryClear))
	mux.HandleFunc("GET /api/v1/uploads", s.apiUser(s.apiListUploads))
	mux.HandleFunc("POST /api/v1/uploads", s.apiUser(s.apiCreateUpload))
	mux.HandleFunc("POST /api/v1/uploads/{id}/block", s.apiUser(s.apiUploadBlock))
	mux.HandleFunc("POST /api/v1/uploads/{id}/complete", s.apiUser(s.apiCompleteUpload))

	return s.withCommon(mux)
}

// statusRecorder 记录响应状态码，供 4xx 诊断日志使用。
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

// withCommon 添加日志、恢复、安全响应头与 gzip 协商。
func (s *Server) withCommon(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		defer func() {
			if rec := recover(); rec != nil {
				s.log.Error("panic", "path", r.URL.Path, "recover", rec)
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
			s.log.Debug("request", "method", r.Method, "path", r.URL.Path, "dur", time.Since(start))
		}()
		// 4xx 诊断：把失败的 /api 请求（方法/路径/类型/请求体前缀）记到日志，便于定位客户端契约问题。
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		var bodyPeek []byte
		// 剪贴板写端点（/api/v1/clipboard/text|file）带明文内容，绝不进日志。
		peekable := !(r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/clipboard/"))
		if peekable && (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch) {
			if b, err := io.ReadAll(io.LimitReader(r.Body, 512)); err == nil {
				bodyPeek = b
				r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(b), r.Body))
			}
		}
		defer func() {
			if rec.status >= 400 && strings.HasPrefix(r.URL.Path, "/api/") {
				s.log.Warn("api 4xx", "method", r.Method, "path", r.URL.Path, "status", rec.status,
					"ctype", r.Header.Get("Content-Type"), "body", string(bodyPeek))
			}
		}()
		w = rec

		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "SAMEORIGIN")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		// 前面通常有 CDN/反代：动态内容禁止缓存，静态资源允许短缓存。
		if strings.HasPrefix(r.URL.Path, "/static/") {
			h.Set("Cache-Control", "public, max-age=86400")
		} else {
			h.Set("Cache-Control", "no-store")
		}
		s.gzipHandler(next).ServeHTTP(w, r)
	})
}

// gzipHandler 对客户端声明支持 gzip 的请求做响应压缩。
// 只压 text/html 与 application/json：/files/download 的二进制流、/static/ 的 css/js、
// 302 等重定向一律不压缩（避免下载损坏与缓冲整个响应）。
func (s *Server) gzipHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Add("Vary", "Accept-Encoding")
		g := &gzipResponseWriter{ResponseWriter: w}
		defer func() {
			if g.gz != nil {
				_ = g.gz.Close()
			}
		}()
		next.ServeHTTP(g, r)
	})
}

// gzipResponseWriter 在第一次 WriteHeader 时按状态码与 Content-Type 决定是否真正压缩。
type gzipResponseWriter struct {
	http.ResponseWriter
	gz    *gzip.Writer
	wrote bool
}

func (g *gzipResponseWriter) WriteHeader(status int) {
	if g.wrote {
		return
	}
	g.wrote = true
	if status < 300 {
		ct := g.Header().Get("Content-Type")
		if strings.HasPrefix(ct, "text/html") || strings.HasPrefix(ct, "application/json") {
			g.Header().Del("Content-Length")
			g.Header().Set("Content-Encoding", "gzip")
			g.gz = gzip.NewWriter(g.ResponseWriter)
		}
	}
	g.ResponseWriter.WriteHeader(status)
}

func (g *gzipResponseWriter) Write(p []byte) (int, error) {
	if !g.wrote {
		g.WriteHeader(http.StatusOK)
	}
	if g.gz != nil {
		return g.gz.Write(p)
	}
	return g.ResponseWriter.Write(p)
}

// Flush 透传 Flusher（分块输出及时到达；gzip 时先刷 gzip 缓冲）。
func (g *gzipResponseWriter) Flush() {
	if g.gz != nil {
		_ = g.gz.Flush()
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

type ctxKey string

const userKey ctxKey = "userID"

// requireUser 页面路由的登录守卫。
func (s *Server) requireUser(next func(http.ResponseWriter, *http.Request, int64)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uid, ok := s.auth.UserFromRequest(r)
		if !ok {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		next(w, r, uid)
	}
}

// apiUser JSON 路由的登录守卫。
func (s *Server) apiUser(next func(http.ResponseWriter, *http.Request, int64)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uid, ok := s.auth.UserFromRequest(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{"code": "unauthorized", "message": "请先登录"}})
			return
		}
		next(w, r, uid)
	}
}

// ── 渲染辅助 ─────────────────────────────────────────────

func (s *Server) render(w http.ResponseWriter, page string, data any) {
	t, ok := s.tmpl[page]
	if !ok {
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	name := "layout"
	if t.Lookup(name) == nil {
		name = "content"
	}
	if t.Lookup(name) == nil {
		http.Error(w, "template layout missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	var buf strings.Builder
	if err := t.ExecuteTemplate(&buf, name, data); err != nil {
		s.log.Error("render failed", "page", page, "err", err)
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	_, _ = w.Write([]byte(buf.String()))
}

// renderFragment 用于 login 等独立页面（无 layout）。
func (s *Server) renderFragment(w http.ResponseWriter, page string, data any) {
	t, ok := s.tmpl[page]
	if !ok {
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if t.Lookup("layout") != nil {
		s.render(w, page, data)
		return
	}
	var buf strings.Builder
	if err := t.ExecuteTemplate(&buf, "content", data); err != nil {
		s.log.Error("render fragment failed", "page", page, "err", err)
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	_, _ = io.WriteString(w, `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8">`+
		`<meta name="viewport" content="width=device-width,initial-scale=1">`+
		`<title>登录 · 我的书签</title><link rel="stylesheet" href="/static/app.css?v=`+s.staticV+`"></head><body>`+
		buf.String()+`</body></html>`)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) token(ctx context.Context, userID int64) (string, error) {
	return s.auth.AccessToken(ctx, userID)
}
