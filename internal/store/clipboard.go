package store

import (
	"context"
	"fmt"

	"gitee.com/e7e7e7/mybookmark/internal/model"
)

// AddClipboard 写入剪贴板条目。
func (s *Store) AddClipboard(ctx context.Context, userID int64, e *model.ClipboardEntry) error {
	if e.ID == "" {
		e.ID = newID()
	}
	e.CreatedAt = nowUnix()
	_, err := s.db.ExecContext(ctx, `INSERT INTO clipboard_entries
		(id, user_id, type, content, file_name, file_size, sha256, device, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.ID, userID, e.Type, e.Content, e.FileName, e.FileSize, e.Sha256, defaultStr(e.Device, "web"), e.CreatedAt)
	if err != nil {
		return fmt.Errorf("add clipboard: %w", err)
	}
	return nil
}

// ListClipboard 返回最近 N 条剪贴板。
func (s *Store) ListClipboard(ctx context.Context, userID int64, limit int) ([]model.ClipboardEntry, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, type, content, file_name, file_size, sha256, device, created_at
		FROM clipboard_entries WHERE user_id = ? ORDER BY created_at DESC, id DESC LIMIT ?`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.ClipboardEntry
	for rows.Next() {
		var e model.ClipboardEntry
		if err := rows.Scan(&e.ID, &e.Type, &e.Content, &e.FileName, &e.FileSize, &e.Sha256, &e.Device, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// DeleteClipboard 删除条目。
func (s *Store) DeleteClipboard(ctx context.Context, userID int64, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM clipboard_entries WHERE user_id = ? AND id = ?`, userID, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// TrimClipboard 只保留最近 keep 条文本记录（文件记录不动）。
func (s *Store) TrimClipboard(ctx context.Context, userID int64, keep int) error {
	if keep <= 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM clipboard_entries WHERE user_id = ? AND type = 'text'
		AND id NOT IN (SELECT id FROM clipboard_entries WHERE user_id = ? AND type = 'text'
			ORDER BY created_at DESC LIMIT ?)`, userID, userID, keep)
	return err
}

// CountFilesSince 统计某时间之后上传的文件数（配额校验）。
func (s *Store) CountFilesSince(ctx context.Context, userID int64, since int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM clipboard_entries
		WHERE user_id = ? AND type = 'file' AND created_at >= ?`, userID, since).Scan(&n)
	return n, err
}

// CountClipboard 统计剪贴板条目数。
func (s *Store) CountClipboard(ctx context.Context, userID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM clipboard_entries WHERE user_id = ?`, userID).Scan(&n)
	return n, err
}

// RestoreClipboard 从远端恢复剪贴板（仅在本地为空时调用，避免把本地已删除的条目复活）。
func (s *Store) RestoreClipboard(ctx context.Context, userID int64, entries []model.ClipboardEntry) error {
	if len(entries) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, e := range entries {
		if e.ID == "" || e.Type == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO clipboard_entries
			(id, user_id, type, content, file_name, file_size, sha256, device, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			e.ID, userID, e.Type, e.Content, e.FileName, e.FileSize, e.Sha256,
			defaultStr(e.Device, "web"), e.CreatedAt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// CountTools 统计自定义工具数。
func (s *Store) CountTools(ctx context.Context, userID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tools WHERE user_id = ?`, userID).Scan(&n)
	return n, err
}

// RestoreTools 从远端恢复工具栏（仅在本地为空时调用）。
func (s *Store) RestoreTools(ctx context.Context, userID int64, tools []model.Tool) error {
	if len(tools) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for i, t := range tools {
		if i >= 20 {
			break
		}
		if t.ID == "" || t.Name == "" || t.URL == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO tools (id, user_id, name, url, icon, position)
			VALUES (?, ?, ?, ?, ?, ?)`, t.ID, userID, t.Name, t.URL, t.Icon, t.Position); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// CountPendingUploads 统计该用户进行中的上传会话。
func (s *Store) CountPendingUploads(ctx context.Context, userID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM uploads WHERE user_id = ? AND state != 'done'`, userID).Scan(&n)
	return n, err
}

// CountAllPendingUploads 统计全局进行中的上传会话。
func (s *Store) CountAllPendingUploads(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM uploads WHERE state != 'done'`).Scan(&n)
	return n, err
}
