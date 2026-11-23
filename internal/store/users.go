package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"gitee.com/e7e7e7/mybookmark/internal/model"
)

// ErrNotFound 表示记录不存在。
var ErrNotFound = errors.New("not found")

// UpsertUser 以百度 uk 为唯一键创建或更新用户，返回用户 ID。
func (s *Store) UpsertUser(ctx context.Context, uk, name string, accessToken, refreshToken []byte, expires int64) (int64, error) {
	now := nowUnix()
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO users (baidu_uk, display_name, access_token, refresh_token, token_expires, created_at, last_login_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(baidu_uk) DO UPDATE SET
			display_name  = excluded.display_name,
			access_token  = excluded.access_token,
			refresh_token = excluded.refresh_token,
			token_expires = excluded.token_expires,
			last_login_at = excluded.last_login_at`,
		uk, name, accessToken, refreshToken, expires, now, now)
	if err != nil {
		return 0, fmt.Errorf("upsert user: %w", err)
	}
	id, err := res.LastInsertId()
	if err == nil && id > 0 {
		// 冲突更新时 LastInsertId 可能不可靠，回查确保正确
		var realID int64
		if e := s.db.QueryRowContext(ctx, `SELECT id FROM users WHERE baidu_uk = ?`, uk).Scan(&realID); e == nil {
			return realID, nil
		}
	}
	var realID int64
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM users WHERE baidu_uk = ?`, uk).Scan(&realID); err != nil {
		return 0, fmt.Errorf("read user id: %w", err)
	}
	return realID, nil
}

// GetUser 按 ID 读取用户。
func (s *Store) GetUser(ctx context.Context, id int64) (*model.User, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, baidu_uk, display_name, access_token, refresh_token, token_expires, created_at, last_login_at
		FROM users WHERE id = ?`, id)
	var u model.User
	if err := row.Scan(&u.ID, &u.BaiduUK, &u.DisplayName, &u.AccessToken, &u.RefreshToken,
		&u.TokenExpires, &u.CreatedAt, &u.LastLoginAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("get user: %w", err)
	}
	return &u, nil
}

// UpdateTokens 更新某用户的 OAuth 凭据。
func (s *Store) UpdateTokens(ctx context.Context, id int64, accessToken, refreshToken []byte, expires int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET access_token = ?, refresh_token = ?, token_expires = ? WHERE id = ?`,
		accessToken, refreshToken, expires, id)
	if err != nil {
		return fmt.Errorf("update tokens: %w", err)
	}
	return nil
}

// CreateSession 保存会话（仅存 token 的 SHA-256）。
func (s *Store) CreateSession(ctx context.Context, userID int64, tokenHash string, expiresAt int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO sessions (token_hash, user_id, expires_at) VALUES (?, ?, ?)`,
		tokenHash, userID, expiresAt)
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	return nil
}

// SessionUser 返回会话对应的用户 ID；过期或不存在返回 ErrNotFound。
func (s *Store) SessionUser(ctx context.Context, tokenHash string) (int64, error) {
	var userID, expires int64
	err := s.db.QueryRowContext(ctx, `SELECT user_id, expires_at FROM sessions WHERE token_hash = ?`, tokenHash).
		Scan(&userID, &expires)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrNotFound
		}
		return 0, fmt.Errorf("session lookup: %w", err)
	}
	if expires < nowUnix() {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
		return 0, ErrNotFound
	}
	return userID, nil
}

// DeleteSession 删除会话（登出）。
func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// PurgeExpiredSessions 清理过期会话。
func (s *Store) PurgeExpiredSessions(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`, nowUnix())
	return err
}
