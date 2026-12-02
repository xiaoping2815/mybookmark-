// Package syncer 实现「本地写穿 + 去抖上传 + 定期拉取」的同步引擎。
// 权威数据在用户网盘 /apps/我的书签/{uk}/ 下（DESIGN.md §4/§5）。
package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"gitee.com/e7e7e7/mybookmark/internal/model"
	"gitee.com/e7e7e7/mybookmark/internal/pan"
	"gitee.com/e7e7e7/mybookmark/internal/store"
)

// TokenSource 提供可用的 access token（由 auth.Service 实现）。
type TokenSource interface {
	AccessToken(ctx context.Context, userID int64) (string, error)
}

// ErrConflict 表示本地有未同步变更且远端 revision 更新，需要用户显式选择。
var ErrConflict = errors.New("sync conflict: local dirty and remote newer")

// ErrPendingPush 表示本地有待推送改动、远端不比本地新：本次跳过拉取，交给推送流程。
var ErrPendingPush = errors.New("sync: local changes pending push")

// Engine 是同步引擎。
type Engine struct {
	st        *store.Store
	pan       *pan.Client
	tokens    TokenSource
	log       *slog.Logger
	debounce  time.Duration
	pullEvery time.Duration

	mu      sync.Mutex
	timers  map[int64]*time.Timer
	running map[int64]bool
}

// New 构造同步引擎。
func New(st *store.Store, pc *pan.Client, tokens TokenSource, debounce, pullEvery time.Duration, log *slog.Logger) *Engine {
	if log == nil {
		log = slog.Default()
	}
	return &Engine{
		st: st, pan: pc, tokens: tokens, log: log,
		debounce: debounce, pullEvery: pullEvery,
		timers:  map[int64]*time.Timer{},
		running: map[int64]bool{},
	}
}

// safe 执行 fn 并兜住 panic：同步是后台任务，任何一条数据的异常都不该带崩整个服务。
func (e *Engine) safe(what string, userID int64, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			e.log.Error("sync panic recovered", "what", what, "user", userID, "panic", r, "stack", string(debug.Stack()))
		}
	}()
	fn()
}

// Notify 安排某用户在去抖窗口后推送。
func (e *Engine) Notify(userID int64) {
	if err := e.st.MarkDirty(context.Background(), userID); err != nil {
		e.log.Warn("mark dirty failed", "user", userID, "err", err)
	}
	e.mu.Lock()
	if t, ok := e.timers[userID]; ok {
		t.Stop()
	}
	e.timers[userID] = time.AfterFunc(e.debounce, func() {
		e.safe("debounce-push", userID, func() {
			e.mu.Lock()
			delete(e.timers, userID)
			e.mu.Unlock()
			if err := e.Push(context.Background(), userID); err != nil {
				e.log.Warn("sync push failed", "user", userID, "err", err)
			}
		})
	})
	e.mu.Unlock()
}

// Trigger 立即推送一次（不等去抖）。用于手动“立即同步”和关键写入。
// 同一用户并发调用会被 acquire 合并，不会重复上传。
func (e *Engine) Trigger(ctx context.Context, userID int64) error {
	return e.Push(ctx, userID)
}

// Reconcile 做一次对账：先拉远端，若本地仍有未同步改动则立刻推上去。
// 用于每小时兜底，保证“有改动一定落到网盘”，不会因为一次推送失败而丢。
func (e *Engine) Reconcile(ctx context.Context, userID int64) error {
	err := e.Pull(ctx, userID)
	switch {
	case errors.Is(err, ErrConflict):
		// 网盘上有别的设备写入的更新，且本地也有未推送改动：
		// 绝不自动覆盖，交给用户在设置页选择保留哪一份。
		e.log.Warn("对账发现真实冲突，暂停自动覆盖", "user", userID)
		_ = e.st.SetSyncError(ctx, userID, "本地与网盘都有更新，已暂停自动同步；请在设置页选择以本地覆盖网盘，或以网盘覆盖本地")
		return nil
	case errors.Is(err, ErrPendingPush):
		// 本地待推送：直接走下面的推送
	case err != nil && !errors.Is(err, pan.ErrNotFound):
		e.log.Warn("对账拉取失败，仍尝试推送本地改动", "user", userID, "err", err)
	}
	st, statErr := e.st.GetSyncState(ctx, userID)
	if statErr != nil {
		return statErr
	}
	if st.Dirty {
		return e.Push(ctx, userID)
	}
	return nil
}

// Start 启动后台循环：定期对账 + 重试脏队列。阻塞直到 ctx 结束。
func (e *Engine) Start(ctx context.Context) {
	pullTicker := time.NewTicker(e.pullEvery)
	retryTicker := time.NewTicker(2 * time.Minute)
	defer pullTicker.Stop()
	defer retryTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-pullTicker.C:
			e.safe("periodic-reconcile", 0, func() {
				ids, err := e.st.AllUserIDs(ctx)
				if err != nil {
					return
				}
				for _, id := range ids {
					uid := id
					e.safe("reconcile", uid, func() {
						if err := e.Reconcile(ctx, uid); err != nil {
							e.log.Debug("periodic reconcile failed", "user", uid, "err", err)
						}
					})
				}
			})
		case <-retryTicker.C:
			e.safe("retry-push", 0, func() {
				ids, err := e.st.DirtyUsers(ctx)
				if err != nil {
					return
				}
				for _, id := range ids {
					uid := id
					e.safe("retry-push", uid, func() {
						if err := e.Push(ctx, uid); err != nil {
							e.log.Debug("retry push failed", "user", uid, "err", err)
						}
					})
				}
			})
		}
	}
}

// Paths 返回某用户的网盘路径集合。
func (e *Engine) Paths(ctx context.Context, userID int64) (root, bookmarksPath, toolsPath, clipboardPath, historyDir, filesDir string, err error) {
	u, err := e.st.GetUser(ctx, userID)
	if err != nil {
		return "", "", "", "", "", "", err
	}
	root = pan.RootDir + "/" + u.BaiduUK
	bookmarksPath = root + "/bookmarks.json"
	toolsPath = root + "/tools.json"
	clipboardPath = root + "/clipboard/clipboard.json"
	historyDir = root + "/history"
	filesDir = root + "/files"
	return
}

// verifyWritable 写一个 0 字节探针文件并删除，验证“目录存在且可写”。
// 首次同步时调用；失败说明授权/空间/路径有问题，值得报错。
func (e *Engine) verifyWritable(ctx context.Context, token, root string) error {
	probe := root + "/.init-ok"
	if err := e.pan.WriteAll(ctx, token, probe, nil); err != nil {
		return err
	}
	if err := e.pan.Delete(ctx, token, probe); err != nil {
		e.log.Warn("首次写入验证：探针文件删除失败（不影响使用）", "path", probe, "err", err)
	}
	e.log.Info("首次写入验证通过", "path", root)
	return nil
}

// Push 把本地状态整体写入网盘（增量由去抖合并，整体覆盖保证一致性）。
// 若远端 revision 比本地更新（另一台设备写过），返回 ErrConflict，绝不静默覆盖。
func (e *Engine) Push(ctx context.Context, userID int64) error {
	return e.push(ctx, userID, false)
}

// PushForce 忽略远端 revision 检查，强制以本地覆盖网盘（用户在界面上明确选择时使用）。
func (e *Engine) PushForce(ctx context.Context, userID int64) error {
	return e.push(ctx, userID, true)
}

func (e *Engine) push(ctx context.Context, userID int64, force bool) error {
	if !e.acquire(userID) {
		return nil
	}
	defer e.release(userID)
	return e.pushLocked(ctx, userID, force)
}

func (e *Engine) pushLocked(ctx context.Context, userID int64, force bool) error {
	root, bmPath, toolsPath, cbPath, histDir, _, err := e.Paths(ctx, userID)
	if err != nil {
		return err
	}
	token, err := e.tokens.AccessToken(ctx, userID)
	if err != nil {
		_ = e.st.SetSyncError(ctx, userID, "获取访问令牌失败: "+err.Error())
		return err
	}
	if err := e.pan.EnsureDir(ctx, token, root); err != nil {
		_ = e.st.SetSyncError(ctx, userID, "创建网盘目录失败: "+err.Error())
		return err
	}

	state, err := e.st.GetSyncState(ctx, userID)
	if err != nil {
		return err
	}

	// 首次同步先做一次写入验证（写 0 字节文件再删除），确认目录可写，
	// 避免把“第一次就失败”的模糊错误抛给用户。
	if state.LastSyncAt == 0 {
		if err := e.verifyWritable(ctx, token, root); err != nil {
			_ = e.st.SetSyncError(ctx, userID, "首次写入验证失败: "+err.Error())
			return err
		}
	}
	// 推送前核对远端版本：远端更新说明别的设备写过，必须先让用户选择，不能整份覆盖
	if !force {
		remoteRev, rerr := e.remoteRevisionForPush(ctx, token, userID, root, bmPath, state)
		if rerr != nil {
			_ = e.st.SetSyncError(ctx, userID, "读取远端版本失败: "+rerr.Error())
			return rerr
		}
		if remoteRev > state.Revision {
			msg := fmt.Sprintf("网盘数据比本地新（远端 rev %d > 本地 rev %d），已暂停上传以免覆盖", remoteRev, state.Revision)
			_ = e.st.SetSyncError(ctx, userID, msg)
			return ErrConflict
		}
	}
	rev := state.Revision + 1

	folders, err := e.st.ListFolders(ctx, userID)
	if err != nil {
		return err
	}
	bookmarks, err := e.st.AllBookmarks(ctx, userID)
	if err != nil {
		return err
	}
	payload := bookmarksPayload{
		Version:   1,
		Revision:  rev,
		UpdatedAt: time.Now().Unix(),
		Folders:   make([]folderDTO, 0, len(folders)),
		Bookmarks: make([]bookmarkDTO, 0, len(bookmarks)),
	}
	for _, f := range folders {
		payload.Folders = append(payload.Folders, folderDTO{ID: f.ID, ParentID: f.ParentID, Name: f.Name, Position: f.Position})
	}
	for _, b := range bookmarks {
		payload.Bookmarks = append(payload.Bookmarks, bookmarkDTO{
			ID: b.ID, URL: b.URL, Title: b.Title, Description: b.Description,
			FolderID: b.FolderID, Tags: b.Tags, Favorite: b.Favorite,
			CreatedAt: b.CreatedAt, UpdatedAt: b.UpdatedAt,
		})
	}
	if err := e.writeJSON(ctx, token, bmPath, payload); err != nil {
		_ = e.st.SetSyncError(ctx, userID, "上传书签数据失败: "+err.Error())
		return err
	}
	// 刚重写了远端文件，刷新记录的 size+mtime，供下次对账/推送前核对跳过下载
	e.recordRemoteMetaAfterWrite(ctx, token, userID, root)

	// 工具栏（与远端合并，避免覆盖别的设备新增的工具）
	e.pushTools(ctx, token, userID, toolsPath)

	// 剪贴板（同上；敏感字段在写网盘前加密，网盘侧只存密文）
	if err := e.pushClipboard(ctx, token, userID, cbPath); err != nil {
		return err
	}

	// 当月浏览历史（JSONL）
	if err := e.pushHistory(ctx, token, userID, histDir); err != nil {
		e.log.Warn("upload history failed", "user", userID, "err", err)
	}

	// 推送期间的新的本地改动（dirty_at 变了）不能被误标为已同步
	return e.st.SetSyncedIfUnchanged(ctx, userID, rev, state.DirtyAt)
}

// Pull 拉取远端数据；本地有未同步变更时返回 ErrConflict。
func (e *Engine) Pull(ctx context.Context, userID int64) error {
	if !e.acquire(userID) {
		return nil
	}
	defer e.release(userID)
	return e.pullLocked(ctx, userID, false)
}

// ForcePull 丢弃本地变更，强制以远端为准。
func (e *Engine) ForcePull(ctx context.Context, userID int64) error {
	if !e.acquire(userID) {
		return nil
	}
	defer e.release(userID)
	return e.pullLocked(ctx, userID, true)
}

func (e *Engine) pullLocked(ctx context.Context, userID int64, force bool) error {
	root, bmPath, _, _, _, _, err := e.Paths(ctx, userID)
	if err != nil {
		return err
	}
	token, err := e.tokens.AccessToken(ctx, userID)
	if err != nil {
		return err
	}
	state, err := e.st.GetSyncState(ctx, userID)
	if err != nil {
		return err
	}
	// 一次 ListDir 拿远端书签文件的 size+mtime：与上次成功同步记录的一致，
	// 且本地已同步过，说明远端就是上次那份（revision 与本地相同），跳过完整下载只做 restoreExtras。
	var bmMeta *pan.FileMeta
	if !force {
		if list, lerr := e.pan.ListDir(ctx, token, root); lerr != nil {
			e.log.Debug("对账 ListDir 失败，退回完整下载", "user", userID, "err", lerr)
		} else {
			for i := range list {
				if !list[i].IsDir && list[i].Name == "bookmarks.json" {
					bmMeta = &list[i]
					break
				}
			}
		}
		if bmMeta != nil && state.LastSyncAt > 0 && bmMeta.Modified > 0 &&
			bmMeta.Size == state.RemoteSize && bmMeta.Modified == state.RemoteMtime {
			if state.Dirty {
				// 远端未变化 ⇒ 远端 revision 与本地记录时相同；本地有新改动时与旧逻辑一致：先推本地。
				return ErrPendingPush
			}
			e.log.Debug("远端书签文件未变化，跳过下载", "user", userID)
			e.restoreExtras(ctx, token, userID)
			return nil
		}
	}
	raw, err := e.pan.ReadAll(ctx, token, bmPath)
	if err != nil {
		if errors.Is(err, pan.ErrNotFound) {
			return e.handleMissingRemote(ctx, userID, state, force)
		}
		_ = e.st.SetSyncError(ctx, userID, "下载书签数据失败: "+err.Error())
		return err
	}
	var payload bookmarksPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		_ = e.st.SetSyncError(ctx, userID, "解析远端书签数据失败: "+err.Error())
		return fmt.Errorf("decode bookmarks.json: %w", err)
	}
	// 空 payload（远端文件被截断/损坏/尚未写入）不能当成"用户清空了全部书签"，
	// 否则会静默清空本地数据。合法的空账户有 revision>=1。
	if emptyPayload(&payload) {
		e.log.Warn("忽略可疑的空远端数据", "user", userID, "bytes", len(raw))
		if force {
			return fmt.Errorf("网盘上的书签数据为空，已放弃覆盖本地")
		}
		return nil
	}
	// 本地有尚未推送的改动时一律冲突：哪怕远端 revision 与本地相同（正是上次推送的那份），
	// 直接应用也会把本地新改动覆盖掉，造成静默丢数据。让调用方先推本地。
	if state.Dirty && !force {
		if payload.Revision > state.Revision {
			return ErrConflict
		}
		// 远端不比本地新：本地改动更新，先推本地（推完再拉）
		return ErrPendingPush
	}
	if !force {
		// 远端版本更旧（网盘文件被旧备份覆盖等）：不应用，避免把本地较新的数据回滚
		if payload.Revision < state.Revision {
			e.log.Warn("忽略比本地旧的远端数据", "user", userID,
				"remote_rev", payload.Revision, "local_rev", state.Revision)
			e.recordBookmarkMeta(ctx, token, userID, bmMeta)
			return nil
		}
		// 版本相同且已同步过：无需整库重建，只补齐可能缺失的剪贴板/工具栏
		if payload.Revision == state.Revision && state.LastSyncAt > 0 {
			e.recordBookmarkMeta(ctx, token, userID, bmMeta)
			e.restoreExtras(ctx, token, userID)
			return nil
		}
	}
	if err := e.applyPayload(ctx, userID, &payload, state.DirtyAt); err != nil {
		return err
	}
	e.recordBookmarkMeta(ctx, token, userID, bmMeta)
	e.restoreExtras(ctx, token, userID)
	return nil
}

// recordBookmarkMeta 在成功消费一次远端 bookmarks.json（应用或确认无需应用）之后，
// 记录这次 ListDir 看到的 size+mtime，供下一次对账跳过下载。bmMeta 为 nil（ListDir 没看到该文件）时不记录。
func (e *Engine) recordBookmarkMeta(ctx context.Context, token string, userID int64, m *pan.FileMeta) {
	if m == nil {
		return
	}
	if err := e.st.SetRemoteMeta(ctx, userID, m.Size, m.Modified); err != nil {
		e.log.Debug("记录远端文件元信息失败", "user", userID, "err", err)
	}
}

// recordRemoteMetaAfterWrite 推送成功（bookmarks.json 已重写）后重新 ListDir 并记录新元信息。
// 失败只记日志：记录不到只会让下次对账多下载一次，不影响正确性。
func (e *Engine) recordRemoteMetaAfterWrite(ctx context.Context, token string, userID int64, root string) {
	list, err := e.pan.ListDir(ctx, token, root)
	if err != nil {
		e.log.Debug("推送后 ListDir 失败，未记录远端元信息", "user", userID, "err", err)
		return
	}
	for i := range list {
		if !list[i].IsDir && list[i].Name == "bookmarks.json" {
			e.recordBookmarkMeta(ctx, token, userID, &list[i])
			return
		}
	}
}

// remoteRevisionForPush 推送前的远端版本核对。若远端文件的 size+mtime 与上次成功同步记录的
// 完全一致，说明远端就是上次那份（其 revision 即本地 revision），无需整份下载即可认定无冲突；
// 否则退回旧的完整下载解析 revision。
func (e *Engine) remoteRevisionForPush(ctx context.Context, token string, userID int64, root, bmPath string, state model.SyncState) (int64, error) {
	if state.LastSyncAt > 0 {
		list, err := e.pan.ListDir(ctx, token, root)
		if err == nil {
			for i := range list {
				f := &list[i]
				if f.IsDir || f.Name != "bookmarks.json" {
					continue
				}
				if f.Modified > 0 && f.Size == state.RemoteSize && f.Modified == state.RemoteMtime {
					return state.Revision, nil
				}
				break
			}
		} else {
			e.log.Debug("推送前 ListDir 失败，退回完整读取远端版本", "user", userID, "err", err)
		}
	}
	return e.remoteRevision(ctx, token, bmPath)
}

func emptyPayload(p *bookmarksPayload) bool {
	return p.Revision <= 0 && len(p.Bookmarks) == 0 && len(p.Folders) == 0
}

// handleMissingRemote 处理“网盘上的 bookmarks.json 不存在”：
// 若本地已有数据且同步过，重新标脏并把本地数据推回去，而不是假装无事发生。
func (e *Engine) handleMissingRemote(ctx context.Context, userID int64, state model.SyncState, force bool) error {
	if force {
		return fmt.Errorf("网盘上还没有书签数据，无法以网盘为准")
	}
	if state.LastSyncAt == 0 || state.Dirty {
		return nil
	}
	all, err := e.st.AllBookmarks(ctx, userID)
	if err != nil || len(all) == 0 {
		return nil
	}
	e.log.Warn("网盘上的书签文件不存在，准备重新上传本地数据", "user", userID, "count", len(all))
	if err := e.st.MarkDirty(ctx, userID); err != nil {
		return err
	}
	return nil
}

// restoreExtras 在本地剪贴板/工具栏为空时，从网盘恢复一份（换设备/重建库场景）。
// 只在本地为空时执行，避免把本地已删除的条目“复活”。
func (e *Engine) restoreExtras(ctx context.Context, token string, userID int64) {
	_, _, toolsPath, cbPath, _, _, err := e.Paths(ctx, userID)
	if err != nil {
		return
	}
	if n, err := e.st.CountClipboard(ctx, userID); err == nil && n == 0 {
		if raw, err := e.pan.ReadAll(ctx, token, cbPath); err == nil {
			var p clipboardPayload
			if err := json.Unmarshal(raw, &p); err == nil {
				entries := make([]model.ClipboardEntry, 0, len(p.Entries))
				for _, c := range p.Entries {
					entries = append(entries, model.ClipboardEntry{
						ID: c.ID, Type: c.Type, Content: c.Content, FileName: c.FileName,
						FileSize: c.FileSize, Sha256: c.Sha256, Device: c.Device, CreatedAt: c.CreatedAt,
					})
				}
				if err := e.st.RestoreClipboard(ctx, userID, entries); err != nil {
					e.log.Warn("恢复剪贴板失败", "user", userID, "err", err)
				}
			}
		} else if !errors.Is(err, pan.ErrNotFound) {
			e.log.Debug("读取远端剪贴板失败", "user", userID, "err", err)
		}
	}
	if n, err := e.st.CountTools(ctx, userID); err == nil && n == 0 {
		if raw, err := e.pan.ReadAll(ctx, token, toolsPath); err == nil {
			var p toolsPayload
			if err := json.Unmarshal(raw, &p); err == nil {
				tools := make([]model.Tool, 0, len(p.Tools))
				for _, t := range p.Tools {
					tools = append(tools, model.Tool{ID: t.ID, Name: t.Name, URL: t.URL, Icon: t.Icon, Position: t.Position})
				}
				if err := e.st.RestoreTools(ctx, userID, tools); err != nil {
					e.log.Warn("恢复工具栏失败", "user", userID, "err", err)
				}
			}
		}
	}
}

func (e *Engine) applyPayload(ctx context.Context, userID int64, p *bookmarksPayload, expectDirtyAt int64) error {
	folders := make([]model.Folder, 0, len(p.Folders))
	for _, f := range p.Folders {
		folders = append(folders, model.Folder{ID: f.ID, ParentID: f.ParentID, Name: f.Name, Position: f.Position})
	}
	bookmarks := make([]model.Bookmark, 0, len(p.Bookmarks))
	for _, b := range p.Bookmarks {
		norm := b.URLNorm
		if norm == "" {
			norm = b.URL
		}
		bookmarks = append(bookmarks, model.Bookmark{
			ID: b.ID, URL: b.URL, URLNorm: norm, Title: b.Title, Description: b.Description,
			FolderID: b.FolderID, Tags: b.Tags, Favorite: b.Favorite, Status: "ok",
			CreatedAt: b.CreatedAt, UpdatedAt: b.UpdatedAt,
		})
	}
	// 归一化键由 URL 重新计算，保证跨端一致
	for i := range bookmarks {
		if n, err := normalizeURL(bookmarks[i].URL); err == nil {
			bookmarks[i].URLNorm = n
		}
	}
	if err := e.st.ReplaceAllBookmarks(ctx, userID, folders, bookmarks); err != nil {
		return err
	}
	// 应用远端数据期间若又有本地改动，保持 dirty，让后续推送把新改动带上去
	return e.st.SetSyncedIfUnchanged(ctx, userID, p.Revision, expectDirtyAt)
}

// remoteRevision 读取网盘 bookmarks.json 的 revision；文件不存在视为 0。
func (e *Engine) remoteRevision(ctx context.Context, token, bmPath string) (int64, error) {
	raw, err := e.pan.ReadAll(ctx, token, bmPath)
	if err != nil {
		if errors.Is(err, pan.ErrNotFound) {
			return 0, nil
		}
		return 0, err
	}
	var p bookmarksPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return 0, fmt.Errorf("decode remote bookmarks.json: %w", err)
	}
	return p.Revision, nil
}

// pushTools 与远端 tools.json 按 id 合并后上传，避免一台设备覆盖掉另一台新增的工具。
func (e *Engine) pushTools(ctx context.Context, token string, userID int64, toolsPath string) {
	tools, err := e.st.ListTools(ctx, userID)
	if err != nil {
		return
	}
	merged := map[string]toolDTO{}
	var order []string
	if raw, err := e.pan.ReadAll(ctx, token, toolsPath); err == nil {
		var rp toolsPayload
		if json.Unmarshal(raw, &rp) == nil {
			for _, t := range rp.Tools {
				if t.ID == "" {
					continue
				}
				if _, ok := merged[t.ID]; !ok {
					order = append(order, t.ID)
				}
				merged[t.ID] = t
			}
		}
	}
	for _, t := range tools {
		if _, ok := merged[t.ID]; !ok {
			order = append(order, t.ID)
		}
		merged[t.ID] = toolDTO{ID: t.ID, Name: t.Name, URL: t.URL, Icon: t.Icon, Position: t.Position}
	}
	out := make([]toolDTO, 0, len(order))
	for i, id := range order {
		if len(out) >= 20 {
			break
		}
		d := merged[id]
		d.Position = i
		out = append(out, d)
	}
	tp := toolsPayload{Version: 1, UpdatedAt: time.Now().Unix(), Tools: out}
	if err := e.writeJSON(ctx, token, toolsPath, tp); err != nil {
		e.log.Warn("upload tools failed", "user", userID, "err", err)
	}
}

// pushClipboard 与远端 clipboard.json 按 id 合并后上传（按时间倒序保留最近 100 条）。
// 合并逻辑按 id 把密文字符串当值处理，不感知内容；本地条目在写网盘前加密
// （文本 content / 文件 fileName），保证网盘 clipboard.json 永远只有密文。
func (e *Engine) pushClipboard(ctx context.Context, token string, userID int64, cbPath string) error {
	entries, err := e.st.ListClipboard(ctx, userID, 100)
	if err != nil {
		return err
	}
	merged := map[string]clipboardDTO{}
	if raw, err := e.pan.ReadAll(ctx, token, cbPath); err == nil {
		var rp clipboardPayload
		if json.Unmarshal(raw, &rp) == nil {
			for _, c := range rp.Entries {
				if c.ID != "" {
					merged[c.ID] = c
				}
			}
		}
	}
	for _, c := range entries {
		dto := clipboardDTO{
			ID: c.ID, Type: c.Type, FileSize: c.FileSize, Sha256: c.Sha256,
			Device: c.Device, CreatedAt: c.CreatedAt,
		}
		// 敏感字段加密失败则跳过该条目（宁可不推，也不把明文写进网盘）
		if c.Type == "file" {
			enc, err := e.st.EncryptClipboardField(c.FileName)
			if err != nil {
				e.log.Warn("加密剪贴板文件名失败，跳过该条目", "user", userID, "id", c.ID, "err", err)
				continue
			}
			dto.FileName = enc
		} else {
			enc, err := e.st.EncryptClipboardField(c.Content)
			if err != nil {
				e.log.Warn("加密剪贴板内容失败，跳过该条目", "user", userID, "id", c.ID, "err", err)
				continue
			}
			dto.Content = enc
		}
		merged[c.ID] = dto
	}
	all := make([]clipboardDTO, 0, len(merged))
	for _, c := range merged {
		all = append(all, c)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].CreatedAt > all[j].CreatedAt })
	if len(all) > 100 {
		all = all[:100]
	}
	cp := clipboardPayload{Version: 1, UpdatedAt: time.Now().Unix(), Entries: all}
	if err := e.writeJSON(ctx, token, cbPath, cp); err != nil {
		e.log.Warn("upload clipboard failed", "user", userID, "err", err)
		return err
	}
	return nil
}

// Status 返回同步状态。
func (e *Engine) Status(ctx context.Context, userID int64) (model.SyncState, error) {
	return e.st.GetSyncState(ctx, userID)
}

func (e *Engine) writeJSON(ctx context.Context, token, path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return e.pan.WriteAll(ctx, token, path, b)
}

func (e *Engine) pushHistory(ctx context.Context, token string, userID int64, histDir string) error {
	months, err := e.st.HistoryMonths(ctx, userID)
	if err != nil || len(months) == 0 {
		return err
	}
	// 只同步最近两个月，避免每次都上传全部历史
	if len(months) > 2 {
		months = months[:2]
	}
	for _, ym := range months {
		events, err := e.st.HistoryByMonth(ctx, userID, ym)
		if err != nil || len(events) == 0 {
			continue
		}
		var sb strings.Builder
		for _, ev := range events {
			line, err := json.Marshal(map[string]any{
				"url": ev.URL, "title": ev.Title, "visit_time": ev.VisitTime, "source": ev.Source,
			})
			if err != nil {
				continue
			}
			sb.Write(line)
			sb.WriteByte(10)
		}
		path := histDir + "/" + ym + ".jsonl"
		if err := e.pan.WriteAll(ctx, token, path, []byte(sb.String())); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) acquire(userID int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running[userID] {
		return false
	}
	e.running[userID] = true
	return true
}

func (e *Engine) release(userID int64) {
	e.mu.Lock()
	delete(e.running, userID)
	e.mu.Unlock()
}
