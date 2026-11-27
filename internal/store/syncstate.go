package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"gitee.com/e7e7e7/mybookmark/internal/model"
)

// GetSyncState 读取同步状态（不存在时返回零值）。
func (s *Store) GetSyncState(ctx context.Context, userID int64) (model.SyncState, error) {
	var st model.SyncState
	var dirty int
	err := s.db.QueryRowContext(ctx, `SELECT revision, dirty, IFNULL(dirty_at,0), last_sync_at, IFNULL(last_error,''),
		IFNULL(remote_size,0), IFNULL(remote_mtime,0)
		FROM sync_state WHERE user_id = ?`, userID).Scan(&st.Revision, &dirty, &st.DirtyAt, &st.LastSyncAt, &st.LastError,
		&st.RemoteSize, &st.RemoteMtime)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.SyncState{}, nil
		}
		return st, err
	}
	st.Dirty = dirty == 1
	return st, nil
}

// MarkDirty 标记有本地变更待同步。
func (s *Store) MarkDirty(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO sync_state (user_id, revision, dirty, dirty_at, last_sync_at, last_error)
		VALUES (?, 0, 1, 1, 0, '')
		ON CONFLICT(user_id) DO UPDATE SET dirty = 1, dirty_at = dirty_at + 1`, userID)
	return err
}

// SetSyncedIfUnchanged 推送成功后落盘；若推送期间有新的本地变更（dirty_at 变化），
// 保留 dirty=1，让重试/对账继续推送，避免把新改动误标成已同步。
func (s *Store) SetSyncedIfUnchanged(ctx context.Context, userID int64, revision int64, expectDirtyAt int64) error {
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx, `INSERT INTO sync_state (user_id, revision, dirty, dirty_at, last_sync_at, last_error)
		VALUES (?, ?, 0, 0, ?, '')
		ON CONFLICT(user_id) DO UPDATE SET revision = ?, last_sync_at = ?, last_error = '',
			dirty = CASE WHEN dirty_at = ? THEN 0 ELSE 1 END`,
		userID, revision, now, revision, now, expectDirtyAt)
	return err
}

// SetSynced 记录同步成功并递增 revision（本地单调递增，用于冲突检测）。
func (s *Store) SetSynced(ctx context.Context, userID int64, revision int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO sync_state (user_id, revision, dirty, last_sync_at, last_error)
		VALUES (?, ?, 0, ?, '')
		ON CONFLICT(user_id) DO UPDATE SET revision = ?, dirty = 0, last_sync_at = ?, last_error = ''`,
		userID, revision, time.Now().Unix(), revision, time.Now().Unix())
	return err
}

// BumpRevision 只递增本地 revision（不改变 dirty 状态）。
func (s *Store) BumpRevision(ctx context.Context, userID int64) (int64, error) {
	st, err := s.GetSyncState(ctx, userID)
	if err != nil {
		return 0, err
	}
	rev := st.Revision + 1
	if err := s.SetSynced(ctx, userID, rev); err != nil {
		return 0, err
	}
	if err := s.MarkDirty(ctx, userID); err != nil {
		return 0, err
	}
	return rev, nil
}

// SetRemoteMeta 记录远端 bookmarks.json 最近一次成功同步时的 size 与 mtime，
// 供对账用「size+mtime 未变化」跳过完整下载。行不存在时补建（不影响其余状态列）。
func (s *Store) SetRemoteMeta(ctx context.Context, userID int64, size, mtime int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO sync_state (user_id, remote_size, remote_mtime)
		VALUES (?, ?, ?)
		ON CONFLICT(user_id) DO UPDATE SET remote_size = excluded.remote_size, remote_mtime = excluded.remote_mtime`,
		userID, size, mtime)
	return err
}

// SetSyncError 记录最近一次同步错误。
func (s *Store) SetSyncError(ctx context.Context, userID int64, msg string) error {
	if len(msg) > 500 {
		msg = msg[:500]
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO sync_state (user_id, revision, dirty, last_sync_at, last_error)
		VALUES (?, 0, 1, 0, ?)
		ON CONFLICT(user_id) DO UPDATE SET last_error = ?`, userID, msg, msg)
	return err
}

// DirtyUsers 返回有待同步变更的用户 ID。
func (s *Store) DirtyUsers(ctx context.Context) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT user_id FROM sync_state WHERE dirty = 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// AllUserIDs 返回所有用户 ID（定时拉取用）。
func (s *Store) AllUserIDs(ctx context.Context) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM users`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan user id: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
