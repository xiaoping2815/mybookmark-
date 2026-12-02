package store

import (
	"context"
	"database/sql"
	"errors"
)

// ── 剪贴板二次密码：暴力破解锁定状态 ─────────────────────
// 密码哈希与问题答案哈希不在本表（权威在网盘 prefs.json，SQLite 仅缓存哈希串）；
// 这里只保存「连续失败次数 + 锁定截止时间」，保证服务重启后锁定不丢。

// GetClipboardLockState 读取某用户的失败次数与锁定截止时间（unix 秒，0=未锁定）。
// 记录不存在时返回 (0, 0, nil)。
func (s *Store) GetClipboardLockState(ctx context.Context, userID int64) (int, int64, error) {
	var attempts int
	var lockedUntil int64
	err := s.db.QueryRowContext(ctx,
		`SELECT failed_attempts, locked_until FROM clipboard_password_lock WHERE user_id = ?`, userID).
		Scan(&attempts, &lockedUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	return attempts, lockedUntil, nil
}

// SetClipboardLockState 覆盖写入失败次数与锁定截止时间。
func (s *Store) SetClipboardLockState(ctx context.Context, userID int64, attempts int, lockedUntil int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO clipboard_password_lock (user_id, failed_attempts, locked_until)
		 VALUES (?, ?, ?)
		 ON CONFLICT(user_id) DO UPDATE SET failed_attempts = excluded.failed_attempts, locked_until = excluded.locked_until`,
		userID, attempts, lockedUntil)
	return err
}

// ClearClipboardLock 清零失败计数并解除锁定（验证通过 / 密码重设成功后调用）。
func (s *Store) ClearClipboardLock(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO clipboard_password_lock (user_id, failed_attempts, locked_until)
		 VALUES (?, 0, 0)
		 ON CONFLICT(user_id) DO UPDATE SET failed_attempts = 0, locked_until = 0`, userID)
	return err
}
