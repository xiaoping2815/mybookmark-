package store

import (
	"context"
	"database/sql"
	"errors"
)

// CreateAPIToken 保存 API Token 的哈希（仅存 SHA-256，明文只返回一次）。
func (s *Store) CreateAPIToken(ctx context.Context, userID int64, tokenHash, label string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO api_tokens (token_hash, user_id, label, created_at)
		VALUES (?, ?, ?, ?)`, tokenHash, userID, label, nowUnix())
	return err
}

// UserByAPIToken 校验 API Token 并返回用户 ID，同时刷新 last_used_at。
func (s *Store) UserByAPIToken(ctx context.Context, tokenHash string) (int64, error) {
	var userID int64
	err := s.db.QueryRowContext(ctx, `SELECT user_id FROM api_tokens WHERE token_hash = ?`, tokenHash).Scan(&userID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrNotFound
		}
		return 0, err
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE api_tokens SET last_used_at = ? WHERE token_hash = ?`, nowUnix(), tokenHash)
	return userID, nil
}

// ListAPITokens 返回某用户的 token 记录（不含明文）。
func (s *Store) ListAPITokens(ctx context.Context, userID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT label FROM api_tokens WHERE user_id = ? ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			return nil, err
		}
		out = append(out, label)
	}
	return out, rows.Err()
}

// DeleteAPITokens 吊销某用户全部 token。
func (s *Store) DeleteAPITokens(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM api_tokens WHERE user_id = ?`, userID)
	return err
}

// DeleteAPITokensByLabel 吊销某用户指定标签的 Token（用于一键连接时替换旧连接凭据）。
func (s *Store) DeleteAPITokensByLabel(ctx context.Context, userID int64, label string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM api_tokens WHERE user_id = ? AND label = ?", userID, label)
	return err
}
