package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gitee.com/e7e7e7/mybookmark/internal/idgen"
	"gitee.com/e7e7e7/mybookmark/internal/model"
	"gitee.com/e7e7e7/mybookmark/internal/normalizer"
	"gitee.com/e7e7e7/mybookmark/internal/store"
	"gitee.com/e7e7e7/mybookmark/internal/syncer"
)

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if err := s.st.Ping(r.Context()); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "db error"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "time": time.Now().Unix()})
}

func (s *Server) apiListBookmarks(w http.ResponseWriter, r *http.Request, uid int64) {
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	size, _ := strconv.Atoi(q.Get("page_size"))
	page, size = store.NormalizePaging(page, size)
	items, total, err := s.st.ListBookmarks(r.Context(), uid, store.BookmarkFilter{
		Query: q.Get("q"), FolderID: q.Get("folder"), Tag: q.Get("tag"),
		Favorite: q.Get("fav") == "1", Page: page, PageSize: size,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	views := s.bookmarkViews(r.Context(), uid, items)
	writeJSON(w, http.StatusOK, map[string]any{
		"items": views, "total": total, "page": page, "page_size": size,
	})
}

type bookmarkInput struct {
	URL         string   `json:"url"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	FolderID    string   `json:"folder_id"`
	Tags        []string `json:"tags"`
	Favorite    bool     `json:"favorite"`
}

func (s *Server) apiCreateBookmark(w http.ResponseWriter, r *http.Request, uid int64) {
	var in bookmarkInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	norm, err := normalizer.Normalize(in.URL)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = in.URL
	}
	// 抓取优先级：客户端本地优先（扩展读标签页标题 + DOM meta 描述），
	// 失败/缺失的字段才由服务端补刀——只补缺失字段，绝不覆盖客户端已提供的值。
	// API 直连调用无客户端，服务端抓取是唯一来源。6s 超时，抓不到保持现状（URL 兜底）。
	if title == in.URL || strings.TrimSpace(in.Description) == "" {
		ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
		defer cancel()
		if mt, md, err := fetchPageMeta(ctx, in.URL); err == nil {
			if title == in.URL && mt != "" {
				title = mt
			}
			if md != "" && strings.TrimSpace(in.Description) == "" {
				in.Description = md
			}
		}
	}
	b := &model.Bookmark{
		ID: idgen.New(), URL: in.URL, URLNorm: norm, Title: title,
		Description: in.Description, FolderID: in.FolderID, Tags: in.Tags, Favorite: in.Favorite,
	}
	if err := s.st.CreateBookmark(r.Context(), uid, b); err != nil {
		if errors.Is(err, store.ErrDuplicate) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "duplicate"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.sync.Notify(uid)
	writeJSON(w, http.StatusCreated, map[string]any{"id": b.ID, "url": b.URL, "title": b.Title})
}

func (s *Server) apiGetBookmark(w http.ResponseWriter, r *http.Request, uid int64) {
	b, err := s.st.GetBookmark(r.Context(), uid, r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	writeJSON(w, http.StatusOK, b)
}

func (s *Server) apiDeleteBookmark(w http.ResponseWriter, r *http.Request, uid int64) {
	if err := s.st.DeleteBookmark(r.Context(), uid, r.PathValue("id")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.sync.Notify(uid)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) apiListFolders(w http.ResponseWriter, r *http.Request, uid int64) {
	folders, err := s.st.ListFolders(r.Context(), uid)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if folders == nil {
		folders = []model.Folder{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": folders})
}

func (s *Server) apiListTags(w http.ResponseWriter, r *http.Request, uid int64) {
	tags, err := s.st.ListTags(r.Context(), uid)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if tags == nil {
		tags = []model.Tag{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": tags})
}

type folderInput struct {
	Name     string `json:"name"`
	ParentID string `json:"parent_id"`
}

func (s *Server) apiCreateFolder(w http.ResponseWriter, r *http.Request, uid int64) {
	var in folderInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len([]rune(in.Name)) > maxFolderName {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "名称无效"})
		return
	}
	if msg := s.checkFolderParent(r.Context(), uid, in.ParentID); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}
	f := &model.Folder{ID: idgen.New(), ParentID: in.ParentID, Name: in.Name}
	if err := s.st.CreateFolder(r.Context(), uid, f); err != nil {
		if errors.Is(err, store.ErrDuplicate) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "同级已有同名文件夹"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.sync.Notify(uid)
	writeJSON(w, http.StatusCreated, f)
}

func (s *Server) apiUpdateFolder(w http.ResponseWriter, r *http.Request, uid int64) {
	id := r.PathValue("id")
	var in folderInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len([]rune(in.Name)) > maxFolderName {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "名称无效"})
		return
	}
	if err := s.st.RenameFolder(r.Context(), uid, id, in.Name); err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		case errors.Is(err, store.ErrDuplicate):
			writeJSON(w, http.StatusConflict, map[string]string{"error": "同级已有同名文件夹"})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
		return
	}
	s.sync.Notify(uid)
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "name": in.Name})
}

func (s *Server) apiDeleteFolder(w http.ResponseWriter, r *http.Request, uid int64) {
	if err := s.st.DeleteFolder(r.Context(), uid, r.PathValue("id")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.sync.Notify(uid)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

type historyItem struct {
	URL   string `json:"url"`
	Title string `json:"title"`
	// Chrome 的 lastVisitTime 是浮点毫秒（如 1795248470859.733），必须用 float64 接收，
	// 否则 json 会因精度/类型不匹配整批拒绝（表现为 invalid json）。
	VisitTime float64 `json:"visitTime"`
	Source    string  `json:"source"`
}

func (s *Server) apiHistoryBatch(w http.ResponseWriter, r *http.Request, uid int64) {
	var in struct {
		DeviceID string        `json:"deviceId"`
		Items    []historyItem `json:"items"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if len(in.Items) == 0 {
		writeJSON(w, http.StatusOK, map[string]int{"added": 0})
		return
	}
	events := make([]store.HistoryEvent, 0, len(in.Items))
	for _, it := range in.Items {
		if !strings.HasPrefix(it.URL, "http://") && !strings.HasPrefix(it.URL, "https://") {
			continue
		}
		vt := int64(it.VisitTime)
		if vt > 1e12 { // 毫秒 → 秒
			vt /= 1000
		}
		events = append(events, store.HistoryEvent{
			URL: it.URL, Title: it.Title, VisitTime: vt, Source: defaultStr(it.Source, "extension"),
		})
	}
	added, err := s.st.InsertHistoryFrom(r.Context(), uid, in.DeviceID, events)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if added > 0 {
		s.sync.Notify(uid)
	}
	writeJSON(w, http.StatusOK, map[string]int{"added": added})
}

func (s *Server) apiListClipboard(w http.ResponseWriter, r *http.Request, uid int64) {
	// 二次密码门禁：未解锁时返回 {locked:true,unlockRequired:true} 而非内容
	if !s.IsClipboardUnlocked(r.Context(), uid) {
		writeJSON(w, http.StatusOK, map[string]any{"locked": true, "unlockRequired": true})
		return
	}
	entries, err := s.st.ListClipboard(r.Context(), uid, 100)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if entries == nil {
		entries = []model.ClipboardEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": entries})
}

func (s *Server) apiListTools(w http.ResponseWriter, r *http.Request, uid int64) {
	tools, err := s.st.ListTools(r.Context(), uid)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if tools == nil {
		tools = []model.Tool{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": tools})
}

func (s *Server) apiSyncStatus(w http.ResponseWriter, r *http.Request, uid int64) {
	st, err := s.sync.Status(r.Context(), uid)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) apiSyncPush(w http.ResponseWriter, r *http.Request, uid int64) {
	// force=1 表示用户明确选择“以本地覆盖网盘”
	if r.URL.Query().Get("force") == "1" {
		if err := s.sync.PushForce(r.Context(), uid); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	if err := s.sync.Push(r.Context(), uid); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) apiSyncPull(w http.ResponseWriter, r *http.Request, uid int64) {
	force := r.URL.Query().Get("force") == "1"
	var err error
	if force {
		err = s.sync.ForcePull(r.Context(), uid)
	} else {
		err = s.sync.Pull(r.Context(), uid)
	}
	if err != nil {
		if errors.Is(err, syncer.ErrConflict) || errors.Is(err, syncer.ErrPendingPush) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "conflict", "message": "本地有未同步修改，需 force=1 覆盖，或先推送本地"})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ── 大文件分片上传 ────────────────────────────────────────

const blockSize = 4 << 20 // 4MB，与百度分片一致

func (s *Server) apiCreateUpload(w http.ResponseWriter, r *http.Request, uid int64) {
	var in struct {
		Path string `json:"path"`
		Size int64  `json:"size"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if in.Size <= 0 || in.Size > s.cfg.Upload.MaxBytes {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("文件大小需在 1B ~ %s 之间", humanSize(s.cfg.Upload.MaxBytes))})
		return
	}
	if n, err := s.st.CountFilesSince(r.Context(), uid, time.Now().Add(-24*time.Hour).Unix()); err == nil && n >= s.cfg.Upload.DailyQuota {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "今日上传配额已用完"})
		return
	}
	// 并发上传上限：每人 1 个、全局 8 个（按未完成的上传会话统计，跨进程重启也准确）
	if n, err := s.st.CountPendingUploads(r.Context(), uid); err == nil && n >= 1 {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "已有进行中的上传，请先完成或等待 24 小时过期"})
		return
	}
	if n, err := s.st.CountAllPendingUploads(r.Context()); err == nil && n >= 8 {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "全局上传队列已满，请稍后再试"})
		return
	}

	name := sanitizeName(path.Base(in.Path))
	_, _, _, _, _, filesDir, err := s.sync.Paths(r.Context(), uid)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// 目录沿用前端传入的父目录（必须在本人 files 目录之内），否则落到根目录
	target := filesDir
	if d := path.Dir(in.Path); d != "." && d != "" && underRoot(filesDir, d) {
		target = d
	}
	up, err := s.st.CreateUpload(r.Context(), uid, target+"/"+name, in.Size)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if err := os.MkdirAll(filepath.Join(s.tmpDir, up.ID), 0o700); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": up.ID, "path": up.Path, "size": up.Size,
		"block_size": blockSize, "total_blocks": blocksOf(in.Size), "done": []int{},
	})
}

func (s *Server) apiUploadBlock(w http.ResponseWriter, r *http.Request, uid int64) {
	id := r.PathValue("id")
	seq, err := strconv.Atoi(r.URL.Query().Get("seq"))
	if err != nil || seq < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid seq"})
		return
	}
	up, err := s.st.GetUpload(r.Context(), uid, id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "upload not found"})
		return
	}
	if seq >= blocksOf(up.Size) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "seq out of range"})
		return
	}
	dir := filepath.Join(s.tmpDir, up.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	f, err := os.Create(filepath.Join(dir, fmt.Sprintf("%06d.bin", seq)))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	n, err := io.Copy(f, http.MaxBytesReader(w, r.Body, blockSize+1024))
	cerr := f.Close()
	if err != nil || cerr != nil || n == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "block write failed"})
		return
	}
	if err := s.st.MarkBlockDone(r.Context(), uid, id, seq); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"seq": seq, "bytes": n})
}

func (s *Server) apiCompleteUpload(w http.ResponseWriter, r *http.Request, uid int64) {
	id := r.PathValue("id")
	up, err := s.st.GetUpload(r.Context(), uid, id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "upload not found"})
		return
	}
	dir := filepath.Join(s.tmpDir, up.ID)
	files, err := filepath.Glob(filepath.Join(dir, "*.bin"))
	if err != nil || len(files) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "没有已上传的分片"})
		return
	}
	sort.Strings(files)
	if len(files) != blocksOf(up.Size) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("分片不完整：%d/%d", len(files), blocksOf(up.Size))})
		return
	}

	tok, err := s.token(r.Context(), uid)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	readers := make([]io.Reader, 0, len(files))
	closers := make([]*os.File, 0, len(files))
	for _, p := range files {
		f, err := os.Open(p)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		readers = append(readers, f)
		closers = append(closers, f)
	}
	defer func() {
		for _, c := range closers {
			_ = c.Close()
		}
	}()

	root, _, _, _, _, filesDir, err := s.sync.Paths(r.Context(), uid)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if err := s.pan.EnsureDir(r.Context(), tok, filesDir); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	remote := up.Path
	if !strings.HasPrefix(remote, root) {
		remote = filesDir + "/" + sanitizeName(filepath.Base(up.Path))
	}
	combined := io.MultiReader(readers...)
	if err := s.pan.Upload(r.Context(), tok, remote, combined, up.Size); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	_ = s.st.FinishUpload(r.Context(), uid, id)
	_ = os.RemoveAll(dir)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": remote, "size": up.Size})
}

func (s *Server) apiListUploads(w http.ResponseWriter, r *http.Request, uid int64) {
	ups, err := s.st.ListPendingUploads(r.Context(), uid)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out := make([]map[string]any, 0, len(ups))
	for _, u := range ups {
		out = append(out, map[string]any{
			"id": u.ID, "path": u.Path, "size": u.Size, "done": u.Done,
			"block_size": blockSize, "total_blocks": blocksOf(u.Size),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

func blocksOf(size int64) int {
	n := int(size / blockSize)
	if size%blockSize != 0 {
		n++
	}
	if n == 0 {
		n = 1
	}
	return n
}

func defaultStr(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}
