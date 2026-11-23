// Package web 提供 HTML 页面与 JSON API。
package web

import (
	"context"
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
	"gitee.com/e7e7e7/mybookmark/internal/syncer"
	"gitee.com/e7e7e7/mybookmark/web"
)

// Server 汇集 HTTP 处理所需依赖。
type Server struct {
	cfg    *config.Config
	st     *store.Store
	auth   *auth.Service
	sync   *syncer.Engine
	pan    *pan.Client
	log    *slog.Logger
	tmpl   map[string]*template.Template
	tmpDir string

	mu       sync.Mutex
	inflight map[int64]int // 每用户进行中的大文件上传数
}

// New 构造 Server 并解析模板。
func New(cfg *config.Config, st *store.Store, a *auth.Service, sy *syncer.Engine, pc *pan.Client, log *slog.Logger) (*Server, error) {
	if log == nil {
		log = slog.Default()
	}
	s := &Server{
		cfg: cfg, st: st, auth: a, sync: sy, pan: pc, log: log,
		tmpl:     map[string]*template.Template{},
		tmpDir:   path.Join(cfg.Data.Dir, "tmp"),
		inflight: map[int64]int{},
	}
	pages := []string{"login", "list", "files", "clipboard", "tools", "settings", "privacy", "terms"}
	for _, p := range pages {
		pattern := []string{"templates/" + p + ".html"}
		if p != "login" {
			pattern = append([]string{"templates/layout.html"}, pattern...)
		}
		t, err := template.ParseFS(webui.FS, pattern...)
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %w", p, err)
		}
		s.tmpl[p] = t
	}
	return s, nil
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
	mux.HandleFunc("DELETE /api/v1/bookmarks/{id}", s.apiUser(s.apiDeleteBookmark))
	mux.HandleFunc("GET /api/v1/folders", s.apiUser(s.apiListFolders))
	mux.HandleFunc("POST /api/v1/folders", s.apiUser(s.apiCreateFolder))
	mux.HandleFunc("PATCH /api/v1/folders/{id}", s.apiUser(s.apiUpdateFolder))
	mux.HandleFunc("DELETE /api/v1/folders/{id}", s.apiUser(s.apiDeleteFolder))
	mux.HandleFunc("GET /api/v1/tags", s.apiUser(s.apiListTags))
	mux.HandleFunc("POST /api/v1/history/batch", s.apiUser(s.apiHistoryBatch))
	mux.HandleFunc("GET /api/v1/clipboard", s.apiUser(s.apiListClipboard))
	mux.HandleFunc("GET /api/v1/tools", s.apiUser(s.apiListTools))
	mux.HandleFunc("GET /api/v1/sync/status", s.apiUser(s.apiSyncStatus))
	mux.HandleFunc("POST /api/v1/sync/push", s.apiUser(s.apiSyncPush))
	mux.HandleFunc("POST /api/v1/sync/pull", s.apiUser(s.apiSyncPull))
	mux.HandleFunc("GET /api/v1/uploads", s.apiUser(s.apiListUploads))
	mux.HandleFunc("POST /api/v1/uploads", s.apiUser(s.apiCreateUpload))
	mux.HandleFunc("POST /api/v1/uploads/{id}/block", s.apiUser(s.apiUploadBlock))
	mux.HandleFunc("POST /api/v1/uploads/{id}/complete", s.apiUser(s.apiCompleteUpload))

	return s.withCommon(mux)
}

// withCommon 添加日志、恢复与安全响应头。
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
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "SAMEORIGIN")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		// 前面通常有 CDN/反代：动态内容禁止缓存，静态资源允许短缓存。
		if strings.HasPrefix(r.URL.Path, "/static/") {
			h.Set("Cache-Control", "public, max-age=3600")
		} else {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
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
		`<title>登录 · 我的书签</title><link rel="stylesheet" href="/static/app.css"></head><body>`+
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
