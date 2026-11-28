package web

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gitee.com/e7e7e7/mybookmark/internal/model"
	"gitee.com/e7e7e7/mybookmark/internal/store"
)

const shareCookiePrefix = "bm_share_" // + slug，值为分享密码，12h 有效

// shareAttempt 简单限流：每个 slug 连续错 5 次锁 10 分钟（进程内即可，个人服务）。
var (
	shareFailsMu sync.Mutex
	shareFails   = map[string]struct {
		count int
		until time.Time
	}{}
)

func shareRateOK(slug string) bool {
	shareFailsMu.Lock()
	defer shareFailsMu.Unlock()
	v, ok := shareFails[slug]
	if !ok || time.Now().After(v.until) {
		return true
	}
	return v.count < 5
}

func shareFail(slug string) {
	shareFailsMu.Lock()
	defer shareFailsMu.Unlock()
	v := shareFails[slug]
	v.count++
	if v.count >= 5 {
		v.until = time.Now().Add(10 * time.Minute)
		v.count = 5
	}
	shareFails[slug] = v
}

func genSlug() string {
	return randToken(10, "abcdefghjkmnpqrstuvwxyz23456789")
}

// genSharePassword 默认 6 位易读密码（数字+大写，去掉易混字符）。
func genSharePassword() string {
	return randToken(6, "23456789ABCDEFGHJKMNPQRSTUVWXYZ")
}

func randToken(n int, chars string) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	out := make([]byte, n)
	for i, c := range b {
		out[i] = chars[int(c)%len(chars)]
	}
	return string(out)
}

// ── 我的分享 / 分享给我 ────────────────────────────────

func (s *Server) handleSharesPage(w http.ResponseWriter, r *http.Request, uid int64) {
	tags, _ := s.st.ListTags(r.Context(), uid)
	shares, _ := s.st.ListShares(r.Context(), uid)
	received, _ := s.st.ListReceived(r.Context(), uid)
	rows := make([]ShareRow, 0, len(shares))
	for _, sh := range shares {
		rows = append(rows, s.shareRow(sh))
	}
	mode := "mine"
	if r.URL.Query().Get("view") == "withme" {
		mode = "withme"
	}
	s.render(w, "shares", SharesPage{
		Mode:     mode,
		User:     s.userView(r.Context(), uid),
		Flash:    r.URL.Query().Get("msg"),
		Tags:     tagNames(tags),
		Shares:   rows,
		Received: receivedRows(received),
		BaseURL:  strings.TrimSuffix(s.cfg.Server.BaseURL, "/"),
	})
}

type ShareRow struct {
	ID, Kind, Ref, Slug, Password string
	Enabled                       bool
	OpenCount, Recipients         int
	CreatedHuman                  string
	URL                           string
	FileLink                      string
}

type ReceivedRow struct {
	Slug, Kind, Ref, OwnerName, OpenedHuman string
	Enabled                                 bool
	URL                                     string
}

func (s *Server) shareRow(sh store.Share) ShareRow {
	base := strings.TrimSuffix(s.cfg.Server.BaseURL, "/")
	row := ShareRow{
		ID: sh.ID, Kind: sh.Kind, Ref: sh.Ref, Slug: sh.Slug, Password: sh.Password,
		Enabled: sh.Enabled, OpenCount: sh.OpenCount, Recipients: sh.Recipients,
		CreatedHuman: humanAgo(sh.CreatedAt), URL: base + "/s/" + sh.Slug,
	}
	if sh.Kind == "file" {
		row.FileLink = base + "/files?dir=" + url.QueryEscape(sh.Ref)
	}
	return row
}

func receivedRows(in []store.ShareOpen) []ReceivedRow {
	out := make([]ReceivedRow, 0, len(in))
	for _, v := range in {
		owner := v.OwnerName
		if owner == "" {
			owner = "书签用户"
		}
		out = append(out, ReceivedRow{
			Slug: "", Kind: v.Kind, Ref: v.Ref, OwnerName: owner,
			OpenedHuman: humanAgo(v.OpenedAt), Enabled: v.Enabled,
		})
	}
	return out
}

func tagNames(tags []model.Tag) []string {
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		out = append(out, t.Name)
	}
	return out
}

// SharesPage 我的分享 / 分享给我 页面数据。
type SharesPage struct {
	Mode     string
	User     UserView
	Flash    string
	Tags     []string
	Shares   []ShareRow
	Received []ReceivedRow
	BaseURL  string
}

// handleShareCreate POST /shares/create：kind=tag(ref=标签名) | file(ref=本人 filesDir 内路径)。
// 剪贴板不支持分享：不接受其他 kind。
func (s *Server) handleShareCreate(w http.ResponseWriter, r *http.Request, uid int64) {
	if err := r.ParseForm(); err != nil {
		s.shareCreateFail(w, r, "表单解析失败")
		return
	}
	kind := r.PostFormValue("kind")
	if kind != "tag" && kind != "file" && kind != "bookmark" {
		s.shareCreateFail(w, r, "分享类型无效")
		return
	}
	var ref string
	switch kind {
	case "tag":
		ref = strings.TrimSpace(r.PostFormValue("tag_name"))
	case "file":
		ref = strings.TrimSpace(r.PostFormValue("file_ref"))
	case "bookmark":
		ref = strings.TrimSpace(r.PostFormValue("bookmark_id"))
	}
	if ref == "" {
		s.shareCreateFail(w, r, "分享内容不能为空")
		return
	}
	switch kind {
	case "tag":
		ok, err := s.st.ShareTagOwned(r.Context(), uid, ref)
		if err != nil || !ok {
			s.shareCreateFail(w, r, "标签不存在")
			return
		}
	case "file":
		_, _, _, _, _, filesDir, err := s.sync.Paths(r.Context(), uid)
		if err != nil {
			s.shareCreateFail(w, r, "读取网盘目录失败")
			return
		}
		if !underRoot(filesDir, ref) {
			s.shareCreateFail(w, r, "只能分享网盘「全部文件」里的资源")
			return
		}
	case "bookmark":
		if _, err := s.st.GetBookmark(r.Context(), uid, ref); err != nil {
			s.shareCreateFail(w, r, "书签不存在或已删除")
			return
		}
	}
	pw := genSharePassword()
	slug := genSlug()
	if _, err := s.st.CreateShare(r.Context(), uid, kind, ref, slug, pw); err != nil {
		s.log.Error("create share", "err", err)
		s.shareCreateFail(w, r, "创建失败")
		return
	}
	if r.PostFormValue("ajax") == "1" {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"slug":     slug,
			"password": pw,
			"url":      strings.TrimSuffix(s.cfg.Server.BaseURL, "/") + "/s/" + slug,
		})
		return
	}
	s.redirectShares(w, r, "分享已创建，链接和密码见列表")
}

// shareCreateFail AJAX 请求返回 JSON 错误，普通表单回跳 /shares 并带提示。
func (s *Server) shareCreateFail(w http.ResponseWriter, r *http.Request, msg string) {
	if r.PostFormValue("ajax") == "1" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}
	s.redirectShares(w, r, msg)
}

func (s *Server) redirectShares(w http.ResponseWriter, r *http.Request, msg string) {
	http.Redirect(w, r, "/shares?msg="+url.QueryEscape(msg), http.StatusFound)
}

// handleShareAction POST /shares/{id}/{action}：toggle | delete | resetpw。
func (s *Server) handleShareAction(w http.ResponseWriter, r *http.Request, uid int64) {
	id := r.PathValue("id")
	action := r.PathValue("action")
	var err error
	var msg string
	switch action {
	case "toggle":
		sh, gerr := s.getOwnShare(r.Context(), uid, id)
		if gerr != nil {
			http.NotFound(w, r)
			return
		}
		err = s.st.SetShareEnabled(r.Context(), uid, id, !sh.Enabled)
		msg = "已更新"
	case "delete":
		err = s.st.DeleteShare(r.Context(), uid, id)
		msg = "已删除"
	case "resetpw":
		newPw := genSharePassword()
		err = s.st.ResetSharePassword(r.Context(), uid, id, newPw)
		msg = "密码已重置为 " + newPw
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.log.Error("share action", "action", action, "err", err)
		s.redirectShares(w, r, "操作失败")
		return
	}
	s.redirectShares(w, r, msg)
}

func (s *Server) getOwnShare(ctx context.Context, uid int64, id string) (store.Share, error) {
	shares, err := s.st.ListShares(ctx, uid)
	if err != nil {
		return store.Share{}, err
	}
	for _, sh := range shares {
		if sh.ID == id {
			return sh, nil
		}
	}
	return store.Share{}, store.ErrNotFound
}

// ── 分享访问页（接收方必须已网盘登录）──────────────────

func (s *Server) handleShareView(w http.ResponseWriter, r *http.Request, uid int64) {
	slug := r.PathValue("slug")
	sh, err := s.st.GetShareBySlug(r.Context(), slug)
	if err != nil || !sh.Enabled {
		http.Error(w, "分享不存在或已停用", http.StatusNotFound)
		return
	}
	pw := r.FormValue("pw")
	if pw == "" {
		pw = s.shareCookie(r, slug)
	}
	if pw != sh.Password {
		if r.Method == http.MethodPost {
			shareFail(slug)
		}
		if r.Method == http.MethodPost {
			http.Redirect(w, r, "/s/"+slug+"?msg="+url.QueryEscape("密码错误"), http.StatusFound)
			return
		}
		s.renderFragment(w, "share", map[string]any{
			"NeedPw": true,
			"Slug":   slug,
			"Flash":  r.URL.Query().Get("msg"),
		})
		return
	}
	// 密码正确：种 cookie、记录接收、渲染内容
	http.SetCookie(w, &http.Cookie{
		Name: shareCookiePrefix + slug, Value: pw, Path: "/s/" + slug,
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: !s.cfg.Server.InsecureCookie, MaxAge: 12 * 3600,
	})
	if r.Method == http.MethodPost {
		if err := s.st.RecordShareOpen(r.Context(), sh.ID, uid); err != nil {
			s.log.Warn("record share open", "err", err)
		}
		http.Redirect(w, r, "/s/"+slug, http.StatusFound)
		return
	}
	owner, err := s.st.GetUser(r.Context(), sh.UserID)
	ownerName := "书签用户"
	if err == nil {
		ownerName = owner.DisplayName
	}
	data := map[string]any{
		"Slug": slug, "Kind": sh.Kind, "Ref": sh.Ref,
		"OwnerName": ownerName, "BaseURL": strings.TrimSuffix(s.cfg.Server.BaseURL, "/"),
	}
	if sh.Kind == "tag" || sh.Kind == "bookmark" {
		rows := make([]BookmarkView, 0, 8)
		if sh.Kind == "tag" {
			items, err := s.st.ListBookmarksByTag(r.Context(), sh.UserID, sh.Ref)
			if err != nil {
				http.Error(w, "读取失败", http.StatusInternalServerError)
				return
			}
			for _, it := range items {
				rows = append(rows, BookmarkView{
					ID: it.ID, Title: it.Title, URL: it.URL, Description: it.Description,
				})
			}
		} else {
			bm, err := s.st.GetBookmark(r.Context(), sh.UserID, sh.Ref)
			if err != nil {
				http.Error(w, "该书签已被分享者删除", http.StatusNotFound)
				return
			}
			rows = append(rows, BookmarkView{
				ID: bm.ID, Title: bm.Title, URL: bm.URL, Description: bm.Description,
			})
		}
		data["Items"] = rows
	} else {
		// 网盘资源：子目录浏览
		sub := r.URL.Query().Get("sub")
		cur := sh.Ref
		if sub != "" {
			cand := filepath.Join(sh.Ref, sub)
			if !underRoot(sh.Ref, cand) {
				http.Error(w, "路径越界", http.StatusForbidden)
				return
			}
			cur = cand
		}
		token, err := s.auth.AccessToken(r.Context(), sh.UserID)
		if err != nil {
			http.Error(w, "读取网盘失败："+err.Error(), http.StatusInternalServerError)
			return
		}
		metas, err := s.pan.ListDir(r.Context(), token, cur)
		if err != nil {
			http.Error(w, "读取网盘目录失败："+err.Error(), http.StatusInternalServerError)
			return
		}
		type FileRow struct {
			Name, SizeHuman, Modified string
			IsDir                     bool
			RelPath                   string
		}
		rows := make([]FileRow, 0, len(metas))
		for _, m := range metas {
			rel := strings.TrimPrefix(strings.TrimPrefix(m.Path, sh.Ref), "/")
			if m.IsDir && strings.HasSuffix(rel, "/") {
				rel = strings.TrimSuffix(rel, "/")
			}
			rows = append(rows, FileRow{
				Name: m.Name, SizeHuman: humanSize(m.Size),
				Modified: time.Unix(m.Modified, 0).Format("2006-01-02 15:04"),
				IsDir:    m.IsDir, RelPath: rel,
			})
		}
		data["Files"] = rows
		data["Sub"] = sub
	}
	s.renderFragment(w, "share", data)
}

func (s *Server) shareCookie(r *http.Request, slug string) string {
	c, err := r.Cookie(shareCookiePrefix + slug)
	if err != nil {
		return ""
	}
	return c.Value
}

// handleShareDownload GET /s/{slug}/download?path=相对路径：校验边界后 302 直连或流式。
func (s *Server) handleShareDownload(w http.ResponseWriter, r *http.Request, uid int64) {
	slug := r.PathValue("slug")
	sh, err := s.st.GetShareBySlug(r.Context(), slug)
	if err != nil || !sh.Enabled || sh.Kind != "file" {
		http.NotFound(w, r)
		return
	}
	if s.shareCookie(r, slug) != sh.Password {
		http.Error(w, "需要先输入分享密码", http.StatusForbidden)
		return
	}
	rel := r.URL.Query().Get("path")
	if rel == "" {
		http.Error(w, "缺少 path", http.StatusBadRequest)
		return
	}
	abs := filepath.Join(sh.Ref, rel)
	if !underRoot(sh.Ref, abs) || strings.Contains(rel, "..") {
		http.Error(w, "路径越界", http.StatusForbidden)
		return
	}
	token, err := s.auth.AccessToken(r.Context(), sh.UserID)
	if err != nil {
		http.Error(w, "读取网盘失败", http.StatusInternalServerError)
		return
	}
	if dl, err := s.pan.GetDownloadURL(r.Context(), token, abs); err == nil {
		http.Redirect(w, r, dl, http.StatusFound)
		return
	}
	rc, size, err := s.pan.Download(r.Context(), token, abs)
	if err != nil {
		http.Error(w, "文件不可下载："+err.Error(), http.StatusBadGateway)
		return
	}
	defer rc.Close()
	name := filepath.Base(abs)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	if size > 0 {
		w.Header().Set("Content-Length", fmt.Sprint(size))
	}
	_, _ = io.Copy(w, rc)
}
