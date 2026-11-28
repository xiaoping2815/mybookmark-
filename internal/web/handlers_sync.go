package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gitee.com/e7e7e7/mybookmark/internal/store"
)

// DeviceView 是设置页展示的一台设备。
type DeviceView struct {
	ID       string
	Name     string
	Platform string
	LastSeen string
	Current  bool
}

const (
	prefHistorySync      = "history_sync"
	prefHistoryRetention = "history_retention_days"
)

// historyWindow 把清理窗口转换为截止时间戳；all 返回 0 表示全部。
func historyWindow(w string) (cutoff int64, all bool) {
	now := time.Now().Unix()
	switch w {
	case "1h":
		return now - 3600, false
	case "3h":
		return now - 3*3600, false
	case "1d":
		return now - 86400, false
	case "7d":
		return now - 7*86400, false
	case "30d":
		return now - 30*86400, false
	default:
		return 0, true
	}
}

// historyEnabled 读取历史同步开关（缓存优先，未缓存时回落到网盘 prefs.json）。
func (s *Server) historyEnabled(ctx context.Context, uid int64) bool {
	v, err := s.st.GetPref(ctx, uid, prefHistorySync)
	if err == nil && v != "" {
		return v == "1"
	}
	p, err := s.sync.PullPrefs(ctx, uid)
	if err != nil {
		return false
	}
	_ = s.st.SetPref(ctx, uid, prefHistorySync, boolStr(p.HistorySync))
	_ = s.st.SetPref(ctx, uid, prefHistoryRetention, strconv.Itoa(p.RetentionDays))
	return p.HistorySync
}

func boolStr(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// historySettingsView 汇总设置页需要的同步信息。
func (s *Server) historySettingsView(ctx context.Context, uid int64) (bool, int, int, string, []DeviceView) {
	enabled := s.historyEnabled(ctx, uid)
	retention := 90
	if v, err := s.st.GetPref(ctx, uid, prefHistoryRetention); err == nil && v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			retention = n
		}
	} else if p, err := s.sync.PullPrefs(ctx, uid); err == nil && p.RetentionDays > 0 {
		retention = p.RetentionDays
	}
	count, _ := s.st.HistoryCount(ctx, uid)
	newest := "暂无记录"
	if ts, _ := s.st.HistoryNewest(ctx, uid); ts > 0 {
		newest = humanAgo(ts)
	}
	devices, _ := s.st.ListDevices(ctx, uid)
	views := make([]DeviceView, 0, len(devices))
	for _, d := range devices {
		name := d.Name
		if name == "" {
			name = d.DeviceID
		}
		views = append(views, DeviceView{
			ID: d.DeviceID, Name: name, Platform: d.Platform,
			LastSeen: humanAgo(d.LastSeen),
		})
	}
	return enabled, retention, count, newest, views
}

// apiSyncState 返回该设备的同步状态，首次调用会注册设备。
func (s *Server) apiSyncState(w http.ResponseWriter, r *http.Request, uid int64) {
	q := r.URL.Query()
	deviceID := strings.TrimSpace(q.Get("deviceId"))
	if deviceID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "deviceId required"})
		return
	}
	dev, err := s.st.UpsertDevice(r.Context(), uid, deviceID, q.Get("name"), q.Get("platform"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	enabled := s.historyEnabled(r.Context(), uid)
	retention := 90
	if v, err := s.st.GetPref(r.Context(), uid, prefHistoryRetention); err == nil && v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			retention = n
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "deviceId": deviceID,
		"historyEnabled": enabled, "retentionDays": retention,
		"histCursor": dev.HistCursor, "bmCursor": dev.BmCursor,
		"serverTime": time.Now().Unix(),
	})
}

// apiSyncDelta 拉取跨端增量：其他设备上报的历史 + 全量书签（书签体量小，全量比对最不易出错）。
func (s *Server) apiSyncDelta(w http.ResponseWriter, r *http.Request, uid int64) {
	var in struct {
		DeviceID  string "json:\"deviceId\""
		HistSince int64  "json:\"histSince\""
		BmSince   int64  "json:\"bmSince\""
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if len(body) > 0 {
		if err := json.Unmarshal(body, &in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
	}
	if in.DeviceID != "" {
		if _, err := s.st.UpsertDevice(r.Context(), uid, in.DeviceID, "", ""); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}
	enabled := s.historyEnabled(r.Context(), uid)
	type histItem struct {
		URL       string "json:\"url\""
		Title     string "json:\"title\""
		VisitTime int64  "json:\"visitTime\""
	}
	var history []histItem
	var nextHist = in.HistSince
	if enabled {
		events, err := s.st.HistorySince(r.Context(), uid, in.HistSince, in.DeviceID, 2000)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		for _, ev := range events {
			history = append(history, histItem{URL: ev.URL, Title: ev.Title, VisitTime: ev.VisitTime})
			if ev.VisitTime > nextHist {
				nextHist = ev.VisitTime
			}
		}
	}
	bookmarks, err := s.syncBookmarksForPull(r.Context(), uid)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "history": history, "bookmarks": bookmarks,
		"nextHist": nextHist, "nextBm": time.Now().Unix(), "historyEnabled": enabled,
	})
}

// syncBookmarksForPull 返回书签列表（含文件夹路径），供扩展写入浏览器。
func (s *Server) syncBookmarksForPull(ctx context.Context, uid int64) ([]map[string]any, error) {
	folders, err := s.st.ListFolders(ctx, uid)
	if err != nil {
		return nil, err
	}
	byID := map[string]folderNode{}
	for _, f := range folders {
		byID[f.ID] = folderNode{Name: f.Name, Parent: f.ParentID}
	}
	pathOf := func(id string) string {
		var parts []string
		for i := 0; i < 8 && id != ""; i++ {
			n, ok := byID[id]
			if !ok {
				break
			}
			parts = append([]string{n.Name}, parts...)
			id = n.Parent
		}
		return strings.Join(parts, "/")
	}
	list, _, err := s.st.ListBookmarks(ctx, uid, store.BookmarkFilter{Page: 1, PageSize: 5000})
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(list))
	for _, b := range list {
		out = append(out, map[string]any{
			"id": b.ID, "url": b.URL, "title": b.Title,
			"folderPath": pathOf(b.FolderID), "tags": b.Tags, "updatedAt": b.UpdatedAt,
		})
	}
	return out, nil
}

type folderNode struct{ Name, Parent string }

// apiSyncAck 导入完成后推进游标。
func (s *Server) apiSyncAck(w http.ResponseWriter, r *http.Request, uid int64) {
	var in struct {
		DeviceID   string "json:\"deviceId\""
		HistCursor int64  "json:\"histCursor\""
		BmCursor   int64  "json:\"bmCursor\""
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil || in.DeviceID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "deviceId required"})
		return
	}
	if err := s.st.SetDeviceCursors(r.Context(), uid, in.DeviceID, in.HistCursor, in.BmCursor); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// apiHistoryList 返回云端历史（供管理页/调试）。
func (s *Server) apiHistoryList(w http.ResponseWriter, r *http.Request, uid int64) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	events, err := s.st.ListHistory(r.Context(), uid, 0, time.Now().Unix(), limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	total, _ := s.st.HistoryCount(r.Context(), uid)
	items := make([]map[string]any, 0, len(events))
	for _, ev := range events {
		items = append(items, map[string]any{
			"url": ev.URL, "title": ev.Title, "visitTime": ev.VisitTime, "source": ev.Source,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "items": items, "total": total})
}

// clearHistoryWindow 保留最近窗口内的云端历史，删除更早的记录（索引 + 网盘月文件）。
func (s *Server) clearHistoryWindow(ctx context.Context, uid int64, window string) (int64, error) {
	cutoff, all := historyWindow(window)
	var deleted int64
	var err error
	if all {
		deleted, err = s.st.DeleteHistoryAll(ctx, uid)
	} else {
		deleted, err = s.st.DeleteHistoryOlder(ctx, uid, cutoff)
	}
	if err != nil {
		return 0, err
	}
	// 网盘月文件同步清理（best effort：失败不影响索引已清理的结果）
	if all {
		_, _ = s.sync.PurgeHistoryBefore(ctx, uid, 1<<62)
	} else {
		_, _ = s.sync.PurgeHistoryBefore(ctx, uid, cutoff)
	}
	return deleted, nil
}

// apiHistoryClear 清理云端历史：window=1h|3h|1d|7d|30d|all。
func (s *Server) apiHistoryClear(w http.ResponseWriter, r *http.Request, uid int64) {
	window := r.URL.Query().Get("window")
	if window == "" {
		window = r.PostFormValue("window")
	}
	deleted, err := s.clearHistoryWindow(r.Context(), uid, window)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": deleted})
}

// handleHistorySyncToggle 设置页保存开关：同步写网盘 prefs.json（权威）与本地缓存。
func (s *Server) handleHistorySyncToggle(w http.ResponseWriter, r *http.Request, uid int64) {
	enabled := r.PostFormValue("enabled") == "1"
	_ = s.st.SetPref(r.Context(), uid, prefHistorySync, boolStr(enabled))
	if p, err := s.sync.PullPrefs(r.Context(), uid); err == nil {
		p.HistorySync = enabled
		if err := s.sync.WritePrefs(r.Context(), uid, p); err != nil {
			http.Redirect(w, r, "/settings?msg="+url.QueryEscape("开关已保存，但写入网盘失败："+err.Error()), http.StatusFound)
			return
		}
	}
	msg := "已关闭浏览历史同步"
	if enabled {
		msg = "已开启浏览历史同步（扩展将在 5 分钟内生效）"
	}
	http.Redirect(w, r, "/settings?msg="+url.QueryEscape(msg), http.StatusFound)
}

// handleHistoryClear 设置页清理云端历史。
func (s *Server) handleHistoryClear(w http.ResponseWriter, r *http.Request, uid int64) {
	window := r.PostFormValue("window")
	deleted, err := s.clearHistoryWindow(r.Context(), uid, window)
	if err != nil {
		http.Redirect(w, r, "/settings?msg="+url.QueryEscape("清理失败："+err.Error()), http.StatusFound)
		return
	}
	http.Redirect(w, r, "/settings?msg="+url.QueryEscape("已清理 "+strconv.FormatInt(deleted, 10)+" 条云端历史"), http.StatusFound)
}
