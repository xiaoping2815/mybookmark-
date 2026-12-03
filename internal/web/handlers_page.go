package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"gitee.com/e7e7e7/mybookmark/internal/auth"
	"gitee.com/e7e7e7/mybookmark/internal/idgen"
	"gitee.com/e7e7e7/mybookmark/internal/importer"
	"gitee.com/e7e7e7/mybookmark/internal/model"
	"gitee.com/e7e7e7/mybookmark/internal/normalizer"
	"gitee.com/e7e7e7/mybookmark/internal/pan"
	"gitee.com/e7e7e7/mybookmark/internal/store"
	"gitee.com/e7e7e7/mybookmark/internal/syncer"
)

// ── 登录 ─────────────────────────────────────────────────

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.auth.UserFromRequest(r); ok {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	lg := LoginPage{BaseURL: s.cfg.Server.BaseURL}
	if e := r.URL.Query().Get("error"); e != "" {
		lg.Error = e
	}
	s.renderFragment(w, "login", lg)
}

// ── 公开文档页（无需登录）：隐私政策 / 服务条款 ──────────

func (s *Server) handlePrivacyPage(w http.ResponseWriter, r *http.Request) {
	s.renderDoc(w, r, "privacy")
}

func (s *Server) handleTermsPage(w http.ResponseWriter, r *http.Request) {
	s.renderDoc(w, r, "terms")
}

func (s *Server) renderDoc(w http.ResponseWriter, r *http.Request, page string) {
	data := DocPage{Updated: "2026-11-23"}
	if uid, ok := s.auth.UserFromRequest(r); ok {
		v := s.userView(r.Context(), uid)
		data.User = &v
	}
	s.render(w, page, data)
}

func (s *Server) handleLoginStart(w http.ResponseWriter, r *http.Request) {
	// 进入百度授权前必须先同意隐私政策与服务条款
	if s.consentToken(r) == "" {
		s.redirectLoginError(w, r, "请先阅读并同意《隐私政策》和《服务条款》，再开始登录")
		return
	}
	http.Redirect(w, r, s.auth.AuthorizeURL(w, r), http.StatusFound)
}

func (s *Server) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		s.renderFragment(w, "login", LoginPage{BaseURL: s.cfg.Server.BaseURL, Error: "百度授权失败：" + e})
		return
	}
	state := q.Get("state")
	if !s.auth.VerifyState(r, state) {
		s.renderFragment(w, "login", LoginPage{BaseURL: s.cfg.Server.BaseURL, Error: "授权状态校验失败，请重新登录"})
		return
	}
	code := q.Get("code")
	if code == "" {
		s.renderFragment(w, "login", LoginPage{BaseURL: s.cfg.Server.BaseURL, Error: "缺少授权码"})
		return
	}
	uid, err := s.auth.HandleCallback(r.Context(), code)
	if err != nil {
		if errors.Is(err, auth.ErrNotAllowed) {
			s.renderFragment(w, "login", LoginPage{BaseURL: s.cfg.Server.BaseURL, Error: "当前为白名单模式，该百度账号未被允许"})
			return
		}
		s.log.Error("oauth callback failed", "err", err)
		s.renderFragment(w, "login", LoginPage{BaseURL: s.cfg.Server.BaseURL, Error: "登录失败：" + err.Error()})
		return
	}
	if err := s.auth.StartSession(r.Context(), w, uid); err != nil {
		s.log.Error("start session failed", "err", err)
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	// 把本次登录的同意记录关联到用户（审计用）；失败仅记日志，不阻塞登录
	if tok := s.consentToken(r); tok != "" {
		if u, err := s.st.GetUser(r.Context(), uid); err == nil {
			if err := s.st.LinkConsent(r.Context(), tok, uid, u.BaiduUK); err != nil {
				s.log.Warn("link consent failed", "err", err)
			}
		}
		http.SetCookie(w, &http.Cookie{Name: consentCookie, Value: "", Path: "/", MaxAge: -1})
	}
	// 登录后先同步拉取一次远端数据再进首页：
	// 否则用户在拉取完成前保存第一条书签，会用本地空库覆盖网盘里已有的数据。
	pullCtx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	if err := s.sync.Pull(pullCtx, uid); err != nil &&
		!errors.Is(err, pan.ErrNotFound) && !errors.Is(err, syncer.ErrPendingPush) {
		s.log.Warn("initial pull failed", "user", uid, "err", err)
	}
	cancel()
	http.Redirect(w, r, "/", http.StatusFound)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request, _ int64) {
	s.auth.EndSession(r.Context(), w, r)
	http.Redirect(w, r, "/login", http.StatusFound)
}

// ── 书签列表 ─────────────────────────────────────────────

func (s *Server) handleList(w http.ResponseWriter, r *http.Request, uid int64) {
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	pageSize, _ := strconv.Atoi(q.Get("page_size"))
	page, pageSize = store.NormalizePaging(page, pageSize)

	filter := store.BookmarkFilter{
		Query:    strings.TrimSpace(q.Get("q")),
		FolderID: q.Get("folder"),
		Tag:      q.Get("tag"),
		Favorite: q.Get("fav") == "1",
		Page:     page,
		PageSize: pageSize,
	}
	items, total, err := s.st.ListBookmarks(r.Context(), uid, filter)
	if err != nil {
		s.log.Error("list bookmarks", "err", err)
		http.Error(w, "查询失败", http.StatusInternalServerError)
		return
	}

	pages := buildPages(page, total, pageSize)
	view := q.Get("view")
	if view == "" {
		view = "list"
	}
	data := ListPage{
		User:         s.userView(r.Context(), uid),
		Folders:      s.folderViews(r.Context(), uid, filter.FolderID),
		Tags:         s.tagViews(r.Context(), uid, filter.Tag),
		Bookmarks:    s.bookmarkViews(r.Context(), uid, items),
		Query:        filter.Query,
		FolderID:     filter.FolderID,
		Tag:          filter.Tag,
		FavoriteOnly: filter.Favorite,
		Total:        total,
		Page:         page,
		PageSize:     pageSize,
		TotalPages:   (total + pageSize - 1) / pageSize,
		HasPrev:      page > 1,
		HasNext:      page*pageSize < total,
		PrevPage:     page - 1,
		NextPage:     page + 1,
		Pages:        pages,
		View:         view,
		Empty:        len(items) == 0,
		Flash:        q.Get("msg"),
		ActiveNav:    "bookmarks",
	}
	if folderName := findFolderName(r.Context(), s.st, uid, filter.FolderID); folderName != "" {
		data.FolderName = folderName
	}
	s.render(w, "list", data)
}

func (s *Server) handleBookmarkSave(w http.ResponseWriter, r *http.Request, uid int64) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "表单解析失败", http.StatusBadRequest)
		return
	}
	rawURL := strings.TrimSpace(r.PostFormValue("url"))
	title := strings.TrimSpace(r.PostFormValue("title"))
	desc := strings.TrimSpace(r.PostFormValue("description"))
	folderID := strings.TrimSpace(r.PostFormValue("folder_id"))
	tags := splitTags(r.PostFormValue("tags"))
	favorite := r.PostFormValue("favorite") == "1" || r.PostFormValue("favorite") == "on"
	editID := strings.TrimSpace(r.PostFormValue("id"))

	norm, err := normalizer.Normalize(rawURL)
	if err != nil {
		http.Redirect(w, r, "/?msg="+url.QueryEscape("URL 无效："+err.Error()), http.StatusFound)
		return
	}
	titleWasEmpty := strings.TrimSpace(title) == ""
	if title == "" {
		title = rawURL
	}
	// 抓取优先级：扩展客户端本地优先（标签页标题 + DOM meta 描述），
	// 缺失字段由服务端补刀（网页表单粘贴 URL 无本地抓取能力，服务端是唯一来源）。
	// 只补缺失字段，不覆盖已有值；6s 超时，抓不到保持现状（URL 兜底）。
	if titleWasEmpty || desc == "" {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		mt, md := s.enrichMeta(ctx, rawURL, title)
		if titleWasEmpty && mt != "" {
			title = mt
		}
		if md != "" && desc == "" {
			desc = md
		}
	}

	var saveErr error
	var newID string
	if editID == "" {
		newID = idgen.New()
		b := &model.Bookmark{
			ID: newID, URL: rawURL, URLNorm: norm, Title: title, Description: desc,
			FolderID: folderID, Tags: tags, Favorite: favorite,
		}
		saveErr = s.st.CreateBookmark(r.Context(), uid, b)
		if errors.Is(saveErr, store.ErrDuplicate) {
			http.Redirect(w, r, "/?msg="+url.QueryEscape("该链接已收藏（去重后重复）"), http.StatusFound)
			return
		}
	} else {
		b, err := s.st.GetBookmark(r.Context(), uid, editID)
		if err != nil {
			http.Error(w, "书签不存在", http.StatusNotFound)
			return
		}
		b.URL, b.URLNorm, b.Title, b.Description = rawURL, norm, title, desc
		b.FolderID, b.Tags, b.Favorite = folderID, tags, favorite
		saveErr = s.st.UpdateBookmark(r.Context(), uid, b)
		if errors.Is(saveErr, store.ErrDuplicate) {
			http.Redirect(w, r, "/?msg="+url.QueryEscape("与已有书签重复"), http.StatusFound)
			return
		}
	}
	if saveErr != nil {
		s.log.Error("save bookmark", "err", saveErr)
		http.Error(w, "保存失败", http.StatusInternalServerError)
		return
	}
	s.sync.Notify(uid)
	loc := "/?msg=" + url.QueryEscape("已保存，稍后自动同步到网盘")
	if editID == "" && titleWasEmpty {
		// 标题留空 → 让浏览器在保存后本地/服务端抓取标题与描述并回填
		loc += "&autofill=" + url.QueryEscape(newID)
	}
	http.Redirect(w, r, loc, http.StatusFound)
}

func (s *Server) handleBookmarkDelete(w http.ResponseWriter, r *http.Request, uid int64) {
	id := r.PathValue("id")
	if err := s.st.DeleteBookmark(r.Context(), uid, id); err != nil && !errors.Is(err, store.ErrNotFound) {
		http.Error(w, "删除失败", http.StatusInternalServerError)
		return
	}
	s.sync.Notify(uid)
	http.Redirect(w, r, "/?msg="+url.QueryEscape("已删除"), http.StatusFound)
}

func (s *Server) handleBookmarkFavorite(w http.ResponseWriter, r *http.Request, uid int64) {
	id := r.PathValue("id")
	b, err := s.st.GetBookmark(r.Context(), uid, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b.Favorite = !b.Favorite
	if err := s.st.UpdateBookmark(r.Context(), uid, b); err != nil {
		http.Error(w, "操作失败", http.StatusInternalServerError)
		return
	}
	s.sync.Notify(uid)
	ref := r.Referer()
	if ref == "" {
		ref = "/"
	}
	http.Redirect(w, r, ref, http.StatusFound)
}

// ── 文件夹 ───────────────────────────────────────────────

const maxFolderName = 64
const maxFolderDepth = 8

func (s *Server) handleFolderCreate(w http.ResponseWriter, r *http.Request, uid int64) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "表单解析失败", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(r.PostFormValue("name"))
	parentID := strings.TrimSpace(r.PostFormValue("parent_id"))
	if name == "" {
		http.Redirect(w, r, "/?msg="+url.QueryEscape("文件夹名称不能为空"), http.StatusFound)
		return
	}
	if len([]rune(name)) > maxFolderName {
		http.Redirect(w, r, "/?msg="+url.QueryEscape("文件夹名称过长"), http.StatusFound)
		return
	}
	if msg := s.checkFolderParent(r.Context(), uid, parentID); msg != "" {
		http.Redirect(w, r, "/?msg="+url.QueryEscape(msg), http.StatusFound)
		return
	}
	f := &model.Folder{ID: idgen.New(), ParentID: parentID, Name: name}
	if err := s.st.CreateFolder(r.Context(), uid, f); err != nil {
		if errors.Is(err, store.ErrDuplicate) {
			http.Redirect(w, r, "/?msg="+url.QueryEscape("同级已有同名文件夹"), http.StatusFound)
			return
		}
		s.log.Error("create folder", "err", err)
		http.Error(w, "创建失败", http.StatusInternalServerError)
		return
	}
	s.sync.Notify(uid)
	http.Redirect(w, r, "/?folder="+url.QueryEscape(f.ID), http.StatusFound)
}

func (s *Server) handleFolderRename(w http.ResponseWriter, r *http.Request, uid int64) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "表单解析失败", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(r.PostFormValue("name"))
	if name == "" || len([]rune(name)) > maxFolderName {
		http.Redirect(w, r, "/?msg="+url.QueryEscape("文件夹名称无效"), http.StatusFound)
		return
	}
	if err := s.st.RenameFolder(r.Context(), uid, r.PathValue("id"), name); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.Redirect(w, r, "/?msg="+url.QueryEscape("文件夹不存在"), http.StatusFound)
			return
		}
		if errors.Is(err, store.ErrDuplicate) {
			http.Redirect(w, r, "/?msg="+url.QueryEscape("同级已有同名文件夹"), http.StatusFound)
			return
		}
		http.Error(w, "重命名失败", http.StatusInternalServerError)
		return
	}
	s.sync.Notify(uid)
	http.Redirect(w, r, "/?msg="+url.QueryEscape("已重命名"), http.StatusFound)
}

func (s *Server) handleFolderDelete(w http.ResponseWriter, r *http.Request, uid int64) {
	if err := s.st.DeleteFolder(r.Context(), uid, r.PathValue("id")); err != nil && !errors.Is(err, store.ErrNotFound) {
		http.Error(w, "删除失败", http.StatusInternalServerError)
		return
	}
	s.sync.Notify(uid)
	http.Redirect(w, r, "/?msg="+url.QueryEscape("已删除文件夹（其中的书签保留）"), http.StatusFound)
}

// checkFolderParent 校验父目录属于当前用户且层级不超限，返回错误文案（空串表示通过）。
func (s *Server) checkFolderParent(ctx context.Context, uid int64, parentID string) string {
	if parentID == "" {
		return ""
	}
	folders, err := s.st.ListFolders(ctx, uid)
	if err != nil {
		return "读取文件夹失败"
	}
	byID := make(map[string]model.Folder, len(folders))
	for _, f := range folders {
		byID[f.ID] = f
	}
	cur, ok := byID[parentID]
	if !ok {
		return "父文件夹不存在"
	}
	depth := 1
	for cur.ParentID != "" {
		next, ok := byID[cur.ParentID]
		if !ok {
			break
		}
		depth++
		cur = next
		if depth > maxFolderDepth {
			return "文件夹层级过深"
		}
	}
	return ""
}

// ── 剪贴板 ───────────────────────────────────────────────

func (s *Server) handleClipboardPage(w http.ResponseWriter, r *http.Request, uid int64) {
	pw := s.clipboardAuthState(r.Context(), uid)
	lockedUntil := s.clipboardLockedUntil(r.Context(), uid)
	s.render(w, "clipboard", ClipboardPage{
		User:         s.userView(r.Context(), uid),
		Entries:      s.clipboardViews(r.Context(), uid),
		TextLimit:    100,
		MaxFileHuman: humanSize(20 << 20),
		ActiveNav:    "clipboard",
		Flash:        r.URL.Query().Get("msg"),

		PasswordEnabled: pw.enabled,
		// 锁定期内 IsClipboardUnlocked 已返回 false，必须一并判为 Locked，
		// 否则暴力锁定期反而渲染明文列表（门禁绕过）。
		Locked:      pw.enabled && !s.IsClipboardUnlocked(r.Context(), uid),
		LockedUntil: clipboardLockedTime(lockedUntil),
		Questions:   pw.questions,
	})
}

func (s *Server) handleClipboardText(w http.ResponseWriter, r *http.Request, uid int64) {
	if !s.IsClipboardUnlocked(r.Context(), uid) {
		http.Redirect(w, r, "/clipboard", http.StatusFound)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "表单解析失败", http.StatusBadRequest)
		return
	}
	content := strings.TrimSpace(r.PostFormValue("content"))
	if content == "" {
		http.Redirect(w, r, "/clipboard", http.StatusFound)
		return
	}
	if len(content) > 1<<20 {
		http.Redirect(w, r, "/clipboard?msg="+url.QueryEscape("单条文本不能超过 1MB"), http.StatusFound)
		return
	}
	e := &model.ClipboardEntry{Type: "text", Content: content, Device: "web"}
	if err := s.st.AddClipboard(r.Context(), uid, e); err != nil {
		http.Error(w, "保存失败", http.StatusInternalServerError)
		return
	}
	_ = s.st.TrimClipboard(r.Context(), uid, 100)
	s.sync.Notify(uid)
	http.Redirect(w, r, "/clipboard?msg="+url.QueryEscape("已保存到剪贴板"), http.StatusFound)
}

func (s *Server) handleClipboardFile(w http.ResponseWriter, r *http.Request, uid int64) {
	if !s.IsClipboardUnlocked(r.Context(), uid) {
		http.Redirect(w, r, "/clipboard", http.StatusFound)
		return
	}
	// 先限制请求体，避免超大 body 把磁盘/内存打满（超限会在解析阶段就失败）
	r.Body = http.MaxBytesReader(w, r.Body, 20<<20+1<<20)
	if err := r.ParseMultipartForm(24 << 20); err != nil {
		msg := "剪贴板文件不能超过 20MB"
		var mbe *http.MaxBytesError
		if !errors.As(err, &mbe) {
			msg = "表单解析失败：" + err.Error()
		}
		http.Redirect(w, r, "/clipboard?msg="+url.QueryEscape(msg), http.StatusFound)
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	f, hdr, err := r.FormFile("file")
	if err != nil {
		http.Redirect(w, r, "/clipboard?msg="+url.QueryEscape("请选择文件"), http.StatusFound)
		return
	}
	defer f.Close()
	if hdr.Size > 20<<20 {
		http.Redirect(w, r, "/clipboard?msg="+url.QueryEscape("剪贴板文件不能超过 20MB"), http.StatusFound)
		return
	}
	// 与分片上传共用每日配额，避免绕过配额往网盘里灌文件
	if n, err := s.st.CountFilesSince(r.Context(), uid, time.Now().Add(-24*time.Hour).Unix()); err == nil && n >= s.cfg.Upload.DailyQuota {
		http.Redirect(w, r, "/clipboard?msg="+url.QueryEscape("今日上传配额已用完"), http.StatusFound)
		return
	}
	if err := s.saveClipboardFile(r, uid, f, hdr); err != nil {
		s.log.Error("clipboard file upload failed", "err", err)
		http.Redirect(w, r, "/clipboard?msg="+url.QueryEscape("上传失败："+err.Error()), http.StatusFound)
		return
	}
	s.sync.Notify(uid)
	http.Redirect(w, r, "/clipboard?msg="+url.QueryEscape("文件已上传到网盘"), http.StatusFound)
}

func (s *Server) saveClipboardFile(r *http.Request, uid int64, f multipart.File, hdr *multipart.FileHeader) error {
	tok, err := s.token(r.Context(), uid)
	if err != nil {
		return err
	}
	root, _, _, _, _, filesDir, err := s.sync.Paths(r.Context(), uid)
	if err != nil {
		return err
	}
	_ = root
	if err := s.pan.EnsureDir(r.Context(), tok, filesDir); err != nil {
		return err
	}
	id := idgen.New()
	safeName := sanitizeName(hdr.Filename)
	remote := filesDir + "/" + id + "_" + safeName
	// 上传时同时算 SHA-256：之后可从网盘回读比对，确认文件没有被篡改/损坏。
	h := sha256.New()
	if err := s.pan.Upload(r.Context(), tok, remote, io.TeeReader(f, h), hdr.Size); err != nil {
		return err
	}
	e := &model.ClipboardEntry{
		ID: id, Type: "file", Content: remote, FileName: safeName, FileSize: hdr.Size,
		Sha256: hex.EncodeToString(h.Sum(nil)), Device: "web",
	}
	return s.st.AddClipboard(r.Context(), uid, e)
}

func (s *Server) handleClipboardDelete(w http.ResponseWriter, r *http.Request, uid int64) {
	// 与写入一致：二次密码未解锁时禁止删除（门禁页不渲染删除按钮，后端也要拦）。
	if !s.IsClipboardUnlocked(r.Context(), uid) {
		http.Redirect(w, r, "/clipboard", http.StatusFound)
		return
	}
	id := r.PathValue("id")
	entries, err := s.st.ListClipboard(r.Context(), uid, 200)
	if err == nil {
		for _, e := range entries {
			if e.ID == id && e.Type == "file" && e.Content != "" {
				if tok, err := s.token(r.Context(), uid); err == nil {
					_ = s.pan.Delete(r.Context(), tok, e.Content)
				}
			}
		}
	}
	if err := s.st.DeleteClipboard(r.Context(), uid, id); err != nil && !errors.Is(err, store.ErrNotFound) {
		http.Error(w, "删除失败", http.StatusInternalServerError)
		return
	}
	s.sync.Notify(uid)
	http.Redirect(w, r, "/clipboard?msg="+url.QueryEscape("已删除"), http.StatusFound)
}

// ── 工具栏 ───────────────────────────────────────────────

func (s *Server) handleToolsPage(w http.ResponseWriter, r *http.Request, uid int64) {
	tools, err := s.st.ListTools(r.Context(), uid)
	if err != nil {
		http.Error(w, "查询失败", http.StatusInternalServerError)
		return
	}
	out := make([]ToolView, 0, len(tools))
	for _, t := range tools {
		out = append(out, ToolView{ID: t.ID, Name: t.Name, URL: t.URL, Icon: t.Icon})
	}
	s.render(w, "tools", ToolsPage{
		User: s.userView(r.Context(), uid), Tools: out,
		ActiveNav: "tools", Flash: r.URL.Query().Get("msg"),
	})
}

func (s *Server) handleToolCreate(w http.ResponseWriter, r *http.Request, uid int64) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "表单解析失败", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(r.PostFormValue("name"))
	link := strings.TrimSpace(r.PostFormValue("url"))
	icon := strings.TrimSpace(r.PostFormValue("icon"))
	if name == "" || link == "" {
		http.Redirect(w, r, "/tools?msg="+url.QueryEscape("名称和地址不能为空"), http.StatusFound)
		return
	}
	t := &model.Tool{Name: name, URL: link, Icon: icon}
	if err := s.st.AddTool(r.Context(), uid, t); err != nil {
		if errors.Is(err, store.ErrQuota) {
			http.Redirect(w, r, "/tools?msg="+url.QueryEscape("自定义工具最多 20 个"), http.StatusFound)
			return
		}
		http.Error(w, "保存失败", http.StatusInternalServerError)
		return
	}
	s.sync.Notify(uid)
	http.Redirect(w, r, "/tools?msg="+url.QueryEscape("已添加"), http.StatusFound)
}

func (s *Server) handleToolDelete(w http.ResponseWriter, r *http.Request, uid int64) {
	if err := s.st.DeleteTool(r.Context(), uid, r.PathValue("id")); err != nil && !errors.Is(err, store.ErrNotFound) {
		http.Error(w, "删除失败", http.StatusInternalServerError)
		return
	}
	s.sync.Notify(uid)
	http.Redirect(w, r, "/tools", http.StatusFound)
}

// ── 网盘文件 ─────────────────────────────────────────────

func (s *Server) handleFilesPage(w http.ResponseWriter, r *http.Request, uid int64) {
	dir := r.URL.Query().Get("dir")
	root, _, _, _, _, filesDir, err := s.sync.Paths(r.Context(), uid)
	if err != nil {
		http.Error(w, "读取用户失败", http.StatusInternalServerError)
		return
	}
	if dir == "" {
		dir = filesDir
	}
	// 必须严格在本人根目录之内（不能靠前缀匹配到别人的目录，如 123 与 1234）
	if !underRoot(root, dir) {
		dir = filesDir
	}
	data := FilesPage{
		User: s.userView(r.Context(), uid), Dir: dir, Root: root,
		MaxBytesHuman: humanSize(s.cfg.Upload.MaxBytes),
		DailyQuota:    s.cfg.Upload.DailyQuota,
		ActiveNav:     "files", Flash: r.URL.Query().Get("msg"),
	}
	if n, err := s.st.CountFilesSince(r.Context(), uid, time.Now().Add(-24*time.Hour).Unix()); err == nil {
		data.UsedToday = n
	}
	data.Breadcrumb = breadcrumb(root, dir)

	if tok, err := s.token(r.Context(), uid); err != nil {
		if data.Flash == "" {
			data.Flash = "访问令牌不可用，请重新登录：" + err.Error()
		}
	} else {
		if metas, err := s.pan.ListDir(r.Context(), tok, dir); err == nil {
			for _, m := range metas {
				data.Files = append(data.Files, FileView{
					Path: m.Path, Name: m.Name, SizeHuman: humanSize(m.Size),
					Modified: time.Unix(m.Modified, 0).Format("2006-01-02 15:04"), IsDir: m.IsDir,
				})
			}
		} else {
			s.log.Warn("list pan dir failed", "dir", dir, "err", err)
			// 目录读取失败时不要让用户看到“空目录”而误以为文件丢了
			if data.Flash == "" {
				if errors.Is(err, pan.ErrNotFound) {
					data.Flash = "该目录不存在（可能已在网盘里被删除）"
				} else {
					data.Flash = "读取网盘目录失败：" + err.Error()
				}
			}
		}
	}
	if ups, err := s.st.ListPendingUploads(r.Context(), uid); err == nil {
		for _, u := range ups {
			total := blocksOf(u.Size)
			data.Uploads = append(data.Uploads, UploadView{
				ID: u.ID, Path: u.Path, SizeHuman: humanSize(u.Size),
				Percent: percent(len(u.Done), total), DoneCount: len(u.Done), TotalBlocks: total,
			})
		}
	}
	s.render(w, "files", data)
}

func (s *Server) handleFileDownload(w http.ResponseWriter, r *http.Request, uid int64) {
	p := r.URL.Query().Get("path")
	if p == "" {
		http.Error(w, "缺少 path", http.StatusBadRequest)
		return
	}
	// 剪贴板文件受二次密码保护：未解锁时连直链下载也拒绝（防止绕过门禁读取剪贴板文件）。
	// 普通「我的文件」不受影响。
	if strings.Contains(p, "/clipboard/files/") && !s.IsClipboardUnlocked(r.Context(), uid) {
		http.Error(w, "请先解锁剪贴板", http.StatusForbidden)
		return
	}
	root, _, _, _, _, _, err := s.sync.Paths(r.Context(), uid)
	if err != nil {
		http.Error(w, "读取用户失败", http.StatusInternalServerError)
		return
	}
	if !strings.HasPrefix(p, root+"/") {
		http.Error(w, "路径越界", http.StatusForbidden)
		return
	}
	tok, err := s.token(r.Context(), uid)
	if err != nil {
		http.Error(w, "令牌不可用", http.StatusInternalServerError)
		return
	}
	// 先拿 dlink：302 让浏览器直连网盘（实验确认浏览器 UA 可直接 GET dlink，DESIGN.md §18.7），
	// 拿不到（小文件 200 直出 / 接口异常）就回退到下面的流式转发，行为与旧版一致。
	if dlink, err := s.pan.GetDownloadURL(r.Context(), tok, p); err == nil && dlink != "" {
		http.Redirect(w, r, dlink, http.StatusFound)
		return
	}
	rc, size, err := s.pan.Download(r.Context(), tok, p)
	if err != nil {
		http.Error(w, "下载失败", http.StatusBadGateway)
		return
	}
	defer rc.Close()
	// mime.FormatMediaType 会按 RFC 5987 生成 filename*=UTF-8''...，中文名不会乱码
	disp := mime.FormatMediaType("attachment", map[string]string{"filename": sanitizeName(path.Base(p))})
	w.Header().Set("Content-Disposition", disp)
	w.Header().Set("Content-Type", "application/octet-stream")
	if size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	_, _ = ioCopy(w, rc)
}

// ── 设置 / 导入导出 ──────────────────────────────────────

func (s *Server) handleSettingsPage(w http.ResponseWriter, r *http.Request, uid int64) {
	st, _ := s.sync.Status(r.Context(), uid)
	histEnabled, histRetention, histCount, histNewest, histDevices := s.historySettingsView(r.Context(), uid)
	s.render(w, "settings", SettingsPage{
		User:            s.userView(r.Context(), uid),
		Sync:            syncView(st),
		RetentionMonths: s.cfg.History.RetentionMonths,
		AllowlistOnly:   s.cfg.Auth.AllowlistOnly,
		MaxBytesHuman:   humanSize(s.cfg.Upload.MaxBytes),
		ActiveNav:       "settings",
		Flash:           r.URL.Query().Get("msg"),

		HistorySyncEnabled:   histEnabled,
		HistoryRetentionDays: histRetention,
		HistoryCount:         histCount,
		HistoryNewest:        histNewest,
		Devices:              histDevices,

		ClipboardPasswordEnabled: s.clipboardAuthState(r.Context(), uid).enabled,
	})
}

// handleSyncNow 立即触发一次上传（平时有改动会自动推，这里是手动兜底）。
func (s *Server) handleSyncNow(w http.ResponseWriter, r *http.Request, uid int64) {
	action := r.PostFormValue("action")
	var err error
	msg := "已同步"
	switch action {
	case "push":
		err = s.sync.PushForce(r.Context(), uid)
		msg = "已用本地数据覆盖网盘"
	case "pull":
		err = s.sync.ForcePull(r.Context(), uid)
		msg = "已用网盘数据覆盖本地"
	default:
		err = s.sync.Pull(r.Context(), uid)
		if errors.Is(err, syncer.ErrPendingPush) {
			err = nil
		}
		if err == nil {
			if st, statErr := s.sync.Status(r.Context(), uid); statErr == nil && st.Dirty {
				err = s.sync.Push(r.Context(), uid)
			}
		}
	}
	if err != nil {
		if errors.Is(err, syncer.ErrConflict) {
			msg = "本地与网盘都有更新，已暂停自动覆盖：" + err.Error() +
				"。如需强制同步，请展开“冲突处理”并选择保留哪一份。"
		} else {
			msg = "同步失败：" + err.Error()
		}
	}
	http.Redirect(w, r, "/settings?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (s *Server) handleIssueToken(w http.ResponseWriter, r *http.Request, uid int64) {
	tok, err := s.auth.IssueAPIToken(r.Context(), uid, "extension")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": tok})
}

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request, uid int64) {
	folders, err := s.st.ListFolders(r.Context(), uid)
	if err != nil {
		http.Error(w, "导出失败", http.StatusInternalServerError)
		return
	}
	bookmarks, err := s.st.AllBookmarks(r.Context(), uid)
	if err != nil {
		http.Error(w, "导出失败", http.StatusInternalServerError)
		return
	}
	root := buildFolderTree(folders, bookmarks)
	format := r.URL.Query().Get("format")
	if format == "json" {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Disposition", "attachment; filename=\"bookmarks.json\"")
		_ = importer.WriteJSON(w, root)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=\"bookmarks.html\"")
	_ = importer.WriteNetscape(w, root)
}

func (s *Server) handleImport(w http.ResponseWriter, r *http.Request, uid int64) {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<20)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		http.Redirect(w, r, "/?msg="+url.QueryEscape("上传文件过大或格式错误"), http.StatusFound)
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	f, hdr, err := r.FormFile("file")
	if err != nil {
		http.Redirect(w, r, "/?msg="+url.QueryEscape("请选择书签文件"), http.StatusFound)
		return
	}
	defer f.Close()

	var res *importer.Result
	if strings.HasSuffix(strings.ToLower(hdr.Filename), ".json") {
		res, err = importer.ParseJSON(f)
	} else {
		res, err = importer.ParseHTML(f)
	}
	if err != nil {
		http.Redirect(w, r, "/?msg="+url.QueryEscape("解析失败："+err.Error()), http.StatusFound)
		return
	}

	existing, err := s.st.AllBookmarks(r.Context(), uid)
	if err != nil {
		http.Error(w, "读取现有书签失败", http.StatusInternalServerError)
		return
	}
	seen := make(map[string]struct{}, len(existing))
	for _, b := range existing {
		seen[b.URLNorm] = struct{}{}
	}

	folderIDs := map[string]string{}
	created, skipped := 0, 0
	for _, item := range res.Items {
		norm, err := normalizer.Normalize(item.URL)
		if err != nil {
			skipped++
			continue
		}
		if _, dup := seen[norm]; dup {
			skipped++
			continue
		}
		folderID := s.ensureFolderPath(r.Context(), uid, folderIDs, item.Path)
		title := item.Title
		if title == "" {
			title = item.URL
		}
		b := &model.Bookmark{
			ID: idgen.New(), URL: item.URL, URLNorm: norm, Title: title,
			FolderID: folderID, Tags: item.Tags,
		}
		if item.AddedAt > 0 {
			b.CreatedAt = item.AddedAt
		}
		if err := s.st.CreateBookmark(r.Context(), uid, b); err != nil {
			skipped++
			continue
		}
		seen[norm] = struct{}{}
		created++
	}
	s.sync.Notify(uid)
	msg := fmt.Sprintf("导入完成：新增 %d 条，跳过 %d 条", created, skipped)
	http.Redirect(w, r, "/?msg="+url.QueryEscape(msg), http.StatusFound)
}

func (s *Server) ensureFolderPath(ctx context.Context, uid int64, cache map[string]string, segments []string) string {
	if len(segments) == 0 {
		return ""
	}
	parent := ""
	for i, seg := range segments {
		key := strings.Join(segments[:i+1], "/")
		if id, ok := cache[key]; ok {
			parent = id
			continue
		}
		f := &model.Folder{ID: idgen.New(), ParentID: parent, Name: seg}
		if err := s.st.CreateFolder(ctx, uid, f); err != nil {
			// 同名目录已存在则复用
			if errors.Is(err, store.ErrDuplicate) {
				if folders, err := s.st.ListFolders(ctx, uid); err == nil {
					for _, ex := range folders {
						if ex.ParentID == parent && ex.Name == seg {
							f.ID = ex.ID
							break
						}
					}
				}
			}
		}
		cache[key] = f.ID
		parent = f.ID
	}
	return parent
}

// ── 视图构建 ─────────────────────────────────────────────

func (s *Server) userView(ctx context.Context, uid int64) UserView {
	u, err := s.st.GetUser(ctx, uid)
	v := UserView{QuotaUsed: "—", QuotaTotal: "—"}
	if err != nil {
		return v
	}
	v.DisplayName = u.DisplayName
	v.UK = u.BaiduUK
	v.AvatarText = "度"
	st, _ := s.st.GetSyncState(ctx, uid)
	if st.LastSyncAt > 0 {
		v.SyncAgo = humanAgo(st.LastSyncAt)
		// 只有在成功同步过之后才把错误显示给用户：
		// 首次登录的初始化失败（目录/权限等）由服务端日志记录并自动重试，不打扰用户。
		v.SyncError = st.LastError
	} else {
		v.SyncAgo = "首次同步中…"
	}
	return v
}

func (s *Server) folderViews(ctx context.Context, uid int64, activeID string) []FolderView {
	folders, err := s.st.ListFolders(ctx, uid)
	if err != nil {
		return nil
	}
	counts, _ := s.st.FolderCounts(ctx, uid)
	byParent := map[string][]model.Folder{}
	for _, f := range folders {
		byParent[f.ParentID] = append(byParent[f.ParentID], f)
	}
	var build func(parent string) []FolderView
	build = func(parent string) []FolderView {
		var out []FolderView
		for _, f := range byParent[parent] {
			out = append(out, FolderView{
				ID: f.ID, Name: f.Name, Count: counts[f.ID],
				Children: build(f.ID), Active: f.ID == activeID,
			})
		}
		return out
	}
	return build("")
}

// folderPathMap 返回 文件夹ID → "父/子" 路径，用于列表与编辑表单回填。
func (s *Server) folderPathMap(ctx context.Context, uid int64) map[string]string {
	folders, err := s.st.ListFolders(ctx, uid)
	if err != nil {
		return nil
	}
	byID := make(map[string]model.Folder, len(folders))
	for _, f := range folders {
		byID[f.ID] = f
	}
	out := make(map[string]string, len(folders))
	var walk func(id string, depth int) string
	walk = func(id string, depth int) string {
		if id == "" || depth > 16 {
			return ""
		}
		if p, ok := out[id]; ok {
			return p
		}
		f, ok := byID[id]
		if !ok {
			return ""
		}
		parent := walk(f.ParentID, depth+1)
		p := f.Name
		if parent != "" {
			p = parent + "/" + f.Name
		}
		out[id] = p
		return p
	}
	for _, f := range folders {
		walk(f.ID, 0)
	}
	return out
}

func (s *Server) tagViews(ctx context.Context, uid int64, active string) []TagView {
	tags, err := s.st.ListTags(ctx, uid)
	if err != nil {
		return nil
	}
	out := make([]TagView, 0, len(tags))
	for _, t := range tags {
		out = append(out, TagView{Name: t.Name, Count: t.Count, Active: t.Name == active})
	}
	return out
}

func (s *Server) bookmarkViews(ctx context.Context, uid int64, items []model.Bookmark) []BookmarkView {
	paths := s.folderPathMap(ctx, uid)
	out := make([]BookmarkView, 0, len(items))
	for _, b := range items {
		out = append(out, BookmarkView{
			ID: b.ID, Title: b.Title, URL: b.URL, Host: hostOf(b.URL),
			FolderID: b.FolderID, FolderPath: paths[b.FolderID],
			Description: b.Description, Tags: b.Tags, TagsCSV: strings.Join(b.Tags, ", "),
			CreatedAt: time.Unix(b.CreatedAt, 0).Format("2006-01-02"),
			Favorite:  b.Favorite, Letter: letterOf(b.Title, hostOf(b.URL)), ColorClass: colorClass(hostOf(b.URL)),
		})
	}
	return out
}

func (s *Server) clipboardViews(ctx context.Context, uid int64) []ClipboardView {
	entries, err := s.st.ListClipboard(ctx, uid, 100)
	if err != nil {
		return nil
	}
	out := make([]ClipboardView, 0, len(entries))
	for _, e := range entries {
		v := ClipboardView{
			ID: e.ID, Type: e.Type, Content: e.Content, FileName: e.FileName,
			FileSizeHuman: humanSize(e.FileSize), CreatedAt: time.Unix(e.CreatedAt, 0).Format("01-02 15:04"),
			Device: e.Device, IsText: e.Type == "text",
		}
		v.IsImage = e.Type == "file" && isImage(e.FileName)
		out = append(out, v)
	}
	return out
}

func syncView(st model.SyncState) SyncView {
	v := SyncView{Revision: st.Revision, Dirty: st.Dirty}
	if st.LastSyncAt > 0 {
		v.LastSync = time.Unix(st.LastSyncAt, 0).Format("2006-01-02 15:04:05")
		v.LastError = st.LastError // 同侧栏：成功同步过之后才展示错误
	} else {
		v.LastSync = "首次同步中…"
	}
	return v
}

// ── 小工具 ───────────────────────────────────────────────

func buildPages(page, total, size int) []int {
	totalPages := (total + size - 1) / size
	if totalPages <= 1 {
		return nil
	}
	start := page - 2
	if start < 1 {
		start = 1
	}
	end := start + 4
	if end > totalPages {
		end = totalPages
	}
	var out []int
	for i := start; i <= end; i++ {
		out = append(out, i)
	}
	return out
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return u.Host
}

func letterOf(title, host string) string {
	src := title
	if src == "" {
		src = host
	}
	for _, r := range strings.TrimSpace(src) {
		return strings.ToUpper(string(r))
	}
	return "#"
}

func colorClass(host string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(host))
	return fmt.Sprintf("c%d", h.Sum32()%5+1)
}

func splitTags(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '，' || r == ' ' })
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

func humanAgo(ts int64) string {
	d := time.Since(time.Unix(ts, 0))
	switch {
	case d < time.Minute:
		return "刚刚同步"
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟前同步", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d 小时前同步", int(d.Hours()))
	default:
		return fmt.Sprintf("%d 天前同步", int(d.Hours()/24))
	}
}

func sanitizeName(name string) string {
	name = path.Base(name)
	replacer := strings.NewReplacer("/", "_", "\\", "_", ":", "_", "*", "_", "?", "_", "\"", "_", "<", "_", ">", "_", "|", "_")
	name = replacer.Replace(name)
	// 去掉控制字符：避免 header 注入与网盘侧异常文件名
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	if name == "" || name == "." {
		return "file"
	}
	return name
}

func isImage(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
		return true
	}
	return false
}

func percent(done, total int) int {
	if total <= 0 {
		return 0
	}
	return done * 100 / total
}

func breadcrumb(root, dir string) []FileView {
	var out []FileView
	rel := strings.TrimPrefix(dir, root)
	cur := root
	out = append(out, FileView{Path: root, Name: "根目录", IsDir: true})
	for _, seg := range strings.Split(strings.Trim(rel, "/"), "/") {
		if seg == "" {
			continue
		}
		cur += "/" + seg
		out = append(out, FileView{Path: cur, Name: seg, IsDir: true})
	}
	return out
}

func findFolderName(ctx context.Context, st *store.Store, uid int64, id string) string {
	if id == "" {
		return ""
	}
	folders, err := st.ListFolders(ctx, uid)
	if err != nil {
		return ""
	}
	for _, f := range folders {
		if f.ID == id {
			return f.Name
		}
	}
	return ""
}

func buildFolderTree(folders []model.Folder, bookmarks []model.Bookmark) *importer.FolderNode {
	root := &importer.FolderNode{Name: ""}
	nodes := map[string]*importer.FolderNode{"": root}
	// 按层级反复展开，避免依赖输入顺序
	for pass := 0; pass < len(folders)+1; pass++ {
		for _, f := range folders {
			if _, done := nodes[f.ID]; done {
				continue
			}
			parent, ok := nodes[f.ParentID]
			if !ok {
				continue
			}
			n := &importer.FolderNode{Name: f.Name}
			parent.Children = append(parent.Children, n)
			nodes[f.ID] = n
		}
	}
	for _, b := range bookmarks {
		target := nodes[b.FolderID]
		if target == nil {
			target = root
		}
		target.Bookmarks = append(target.Bookmarks, importer.Item{
			URL: b.URL, Title: b.Title, AddedAt: b.CreatedAt, Tags: b.Tags,
		})
	}
	return root
}

func ioCopy(dst http.ResponseWriter, src interface{ Read([]byte) (int, error) }) (int64, error) {
	buf := make([]byte, 32*1024)
	var n int64
	for {
		r, err := src.Read(buf)
		if r > 0 {
			w, werr := dst.Write(buf[:r])
			n += int64(w)
			if werr != nil {
				return n, werr
			}
		}
		if err != nil {
			if err.Error() == "EOF" {
				return n, nil
			}
			return n, err
		}
	}
}

// ── 网盘文件管理（新建/重命名/移动/删除） ────────────────

func (s *Server) userRoot(ctx context.Context, uid int64) (string, error) {
	root, _, _, _, _, _, err := s.sync.Paths(ctx, uid)
	return root, err
}

// underRoot 判断路径是否在本用户网盘根目录之内，且不含 .. 穿越。
func underRoot(root, p string) bool {
	if root == "" || p == "" || strings.Contains(p, "..") {
		return false
	}
	return p == root || strings.HasPrefix(p, root+"/")
}

// validName 校验单个文件/目录名（不能带分隔符、不能是 . / ..）。
func validName(n string) bool {
	n = strings.TrimSpace(n)
	if n == "" || n == "." || n == ".." {
		return false
	}
	if strings.ContainsAny(n, "/\\\x00") {
		return false
	}
	return len([]rune(n)) <= 255
}

func (s *Server) filesRedirect(w http.ResponseWriter, r *http.Request, dir, msg string) {
	if dir == "" {
		dir = r.FormValue("back")
	}
	u := "/files"
	q := url.Values{}
	if dir != "" {
		q.Set("dir", dir)
	}
	if msg != "" {
		q.Set("msg", msg)
	}
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	http.Redirect(w, r, u, http.StatusFound)
}

func (s *Server) handleFileMkdir(w http.ResponseWriter, r *http.Request, uid int64) {
	dir := strings.TrimSpace(r.FormValue("dir"))
	name := strings.TrimSpace(r.FormValue("name"))
	root, err := s.userRoot(r.Context(), uid)
	if err != nil || !underRoot(root, dir) {
		http.Error(w, "路径越界", http.StatusForbidden)
		return
	}
	if !validName(name) {
		s.filesRedirect(w, r, dir, "名称不合法")
		return
	}
	tok, err := s.token(r.Context(), uid)
	if err != nil {
		s.filesRedirect(w, r, dir, "令牌不可用")
		return
	}
	if err := s.pan.Mkdir(r.Context(), tok, dir+"/"+name); err != nil {
		s.log.Warn("mkdir failed", "dir", dir, "name", name, "err", err)
		s.filesRedirect(w, r, dir, "新建失败："+err.Error())
		return
	}
	s.filesRedirect(w, r, dir, "已新建文件夹")
}

func (s *Server) handleFileRename(w http.ResponseWriter, r *http.Request, uid int64) {
	p := strings.TrimSpace(r.FormValue("path"))
	name := strings.TrimSpace(r.FormValue("name"))
	root, err := s.userRoot(r.Context(), uid)
	if err != nil || !underRoot(root, p) || p == root {
		http.Error(w, "路径越界", http.StatusForbidden)
		return
	}
	dir := path.Dir(p)
	if !validName(name) {
		s.filesRedirect(w, r, dir, "名称不合法")
		return
	}
	tok, err := s.token(r.Context(), uid)
	if err != nil {
		s.filesRedirect(w, r, dir, "令牌不可用")
		return
	}
	if err := s.pan.Rename(r.Context(), tok, p, name); err != nil {
		s.log.Warn("rename failed", "path", p, "name", name, "err", err)
		s.filesRedirect(w, r, dir, "重命名失败："+err.Error())
		return
	}
	s.filesRedirect(w, r, dir, "已重命名")
}

// filePaths 收集单个/批量提交的路径（path 与 paths 两个字段都支持）。
func filePaths(r *http.Request) []string {
	// FormValue 会惰性解析，这里直接读 r.Form 前必须先解析
	_ = r.ParseMultipartForm(8 << 20) // 表单和 multipart 都会走 ParseForm
	var out []string
	for _, k := range []string{"path", "paths"} {
		for _, v := range r.Form[k] {
			if v = strings.TrimSpace(v); v != "" {
				out = append(out, v)
			}
		}
	}
	return out
}

// handleFileMove 移动一个或多个文件/目录到目标目录（批量）。
func (s *Server) handleFileMove(w http.ResponseWriter, r *http.Request, uid int64) {
	paths := filePaths(r)
	dest := strings.TrimSpace(r.FormValue("dest"))
	root, err := s.userRoot(r.Context(), uid)
	if err != nil || !underRoot(root, dest) {
		http.Error(w, "路径越界", http.StatusForbidden)
		return
	}
	if len(paths) == 0 {
		s.filesRedirect(w, r, dest, "没有选中文件")
		return
	}
	for _, p := range paths {
		if !underRoot(root, p) || p == root {
			http.Error(w, "路径越界", http.StatusForbidden)
			return
		}
	}
	tok, err := s.token(r.Context(), uid)
	if err != nil {
		s.filesRedirect(w, r, dest, "令牌不可用")
		return
	}
	ok, fail := 0, 0
	for _, p := range paths {
		if path.Dir(p) == dest {
			continue
		}
		if err := s.pan.Move(r.Context(), tok, p, dest); err != nil {
			fail++
			s.log.Warn("move failed", "path", p, "dest", dest, "err", err)
			continue
		}
		ok++
	}
	s.filesRedirect(w, r, dest, moveResult("移动", ok, fail))
}

// handleFilePaste 把剪贴板里的若干项复制/剪贴到目标目录（网页端“粘贴”）。
func (s *Server) handleFilePaste(w http.ResponseWriter, r *http.Request, uid int64) {
	paths := filePaths(r)
	mode := r.FormValue("mode") // copy | move
	dest := strings.TrimSpace(r.FormValue("dest"))
	root, err := s.userRoot(r.Context(), uid)
	if err != nil || !underRoot(root, dest) {
		http.Error(w, "路径越界", http.StatusForbidden)
		return
	}
	if len(paths) == 0 {
		s.filesRedirect(w, r, dest, "剪贴板是空的")
		return
	}
	for _, p := range paths {
		if !underRoot(root, p) || p == root || p == dest {
			http.Error(w, "路径越界", http.StatusForbidden)
			return
		}
		if mode == "move" && dest != root && strings.HasPrefix(dest, p+"/") {
			s.filesRedirect(w, r, dest, "不能移动到自己的子目录")
			return
		}
	}
	tok, err := s.token(r.Context(), uid)
	if err != nil {
		s.filesRedirect(w, r, dest, "令牌不可用")
		return
	}
	ok, fail := 0, 0
	for _, p := range paths {
		var err error
		if mode == "move" {
			if path.Dir(p) == dest {
				continue
			}
			err = s.pan.Move(r.Context(), tok, p, dest)
		} else {
			err = s.pan.Copy(r.Context(), tok, p, dest)
		}
		if err != nil {
			fail++
			s.log.Warn("paste failed", "mode", mode, "path", p, "dest", dest, "err", err)
			continue
		}
		ok++
	}
	verb := "复制"
	if mode == "move" {
		verb = "移动"
	}
	s.filesRedirect(w, r, dest, moveResult(verb, ok, fail))
}

func moveResult(verb string, ok, fail int) string {
	if fail == 0 {
		return fmt.Sprintf("已%s %d 项", verb, ok)
	}
	return fmt.Sprintf("已%s %d 项，%d 项失败", verb, ok, fail)
}

// handleFileDelete 删除一个或多个文件/目录（批量）。
func (s *Server) handleFileDelete(w http.ResponseWriter, r *http.Request, uid int64) {
	paths := filePaths(r)
	root, err := s.userRoot(r.Context(), uid)
	if err != nil {
		http.Error(w, "读取用户失败", http.StatusInternalServerError)
		return
	}
	back := strings.TrimSpace(r.FormValue("back"))
	for _, p := range paths {
		if !underRoot(root, p) || p == root {
			http.Error(w, "路径越界", http.StatusForbidden)
			return
		}
	}
	if len(paths) == 0 {
		s.filesRedirect(w, r, back, "没有选中文件")
		return
	}
	if back == "" {
		back = path.Dir(paths[0])
	}
	tok, err := s.token(r.Context(), uid)
	if err != nil {
		s.filesRedirect(w, r, back, "令牌不可用")
		return
	}
	ok, fail := 0, 0
	for _, p := range paths {
		if err := s.pan.Delete(r.Context(), tok, p); err != nil {
			fail++
			s.log.Warn("delete failed", "path", p, "err", err)
			continue
		}
		ok++
	}
	s.filesRedirect(w, r, back, moveResult("删除", ok, fail))
}

// handleClipboardVerify 回读网盘文件并比对上传时记录的 SHA-256，确认未被篡改/损坏。
func (s *Server) handleClipboardVerify(w http.ResponseWriter, r *http.Request, uid int64) {
	id := r.PathValue("id")
	entries, err := s.st.ListClipboard(r.Context(), uid, 200)
	if err != nil {
		http.Error(w, "读取失败", http.StatusInternalServerError)
		return
	}
	var target *model.ClipboardEntry
	for i := range entries {
		if entries[i].ID == id && entries[i].Type == "file" {
			target = &entries[i]
			break
		}
	}
	if target == nil {
		http.Redirect(w, r, "/clipboard?msg="+url.QueryEscape("找不到该文件记录"), http.StatusFound)
		return
	}
	msg := "校验通过"
	tok, err := s.token(r.Context(), uid)
	if err != nil {
		msg = "令牌不可用"
	} else if rc, size, err := s.pan.Download(r.Context(), tok, target.Content); err != nil {
		msg = "校验失败：读取网盘文件出错（" + err.Error() + "）"
	} else {
		h := sha256.New()
		n, _ := io.Copy(h, rc)
		rc.Close()
		got := hex.EncodeToString(h.Sum(nil))
		switch {
		case target.Sha256 == "":
			msg = fmt.Sprintf("无上传摘要，仅核对大小：%d / %d 字节", n, size)
		case n != target.FileSize || got != target.Sha256:
			msg = fmt.Sprintf("校验失败：文件已被修改或损坏（远端 %d 字节）", n)
			s.log.Error("clipboard file integrity mismatch", "id", id, "path", target.Content,
				"want", target.Sha256, "got", got, "want_size", target.FileSize, "got_size", n)
		}
	}
	http.Redirect(w, r, "/clipboard?msg="+url.QueryEscape(msg), http.StatusFound)
}

// ── 登录前同意：隐私政策 / 服务条款 ────────────────────────

const consentCookie = "bm_consent"

// handleLoginConsent 记录同意并放行进入百度授权。勾选框由浏览器原生 required 校验。
func (s *Server) handleLoginConsent(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil || r.Form.Get("agree") != "1" {
		s.redirectLoginError(w, r, "请先阅读并同意《隐私政策》和《服务条款》")
		return
	}
	tok, err := store.NewConsentToken()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	ip := r.RemoteAddr
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		ip = fwd
	}
	if err := s.st.CreateConsent(r.Context(), tok, ip, r.UserAgent()); err != nil {
		s.log.Error("save consent failed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     consentCookie,
		Value:    tok,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   !s.cfg.Server.InsecureCookie,
		MaxAge:   900,
	})
	http.Redirect(w, r, "/login/baidu", http.StatusFound)
}

// consentToken 从 cookie 读取并验证同意凭据；无效时返回空串。
func (s *Server) consentToken(r *http.Request) string {
	c, err := r.Cookie(consentCookie)
	if err != nil || c.Value == "" {
		return ""
	}
	ok, err := s.st.HasConsent(r.Context(), c.Value)
	if err != nil || !ok {
		return ""
	}
	return c.Value
}

func (s *Server) redirectLoginError(w http.ResponseWriter, r *http.Request, msg string) {
	http.Redirect(w, r, "/login?error="+url.QueryEscape(msg), http.StatusFound)
}
