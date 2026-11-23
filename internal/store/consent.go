package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"
)

// NewConsentToken 生成一次登录同意的随机标识（放 cookie，回传后关联用户）。
func NewConsentToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// CreateConsent 记录一次“已阅读并同意”。user_id 此时尚未登录，先留空。
func (s *Store) CreateConsent(ctx context.Context, token, ip, userAgent string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO consent_logs (token, ip, user_agent, created_at)
		VALUES (?, ?, ?, ?)`, token, ip, userAgent, time.Now().Unix())
	return err
}

// HasConsent 判断 token 是否存在（登录入口的放行凭据）。
func (s *Store) HasConsent(ctx context.Context, token string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM consent_logs WHERE token = ?`, token).Scan(&one)
	if err != nil {
		return false, err
	}
	return true, nil
}

// LinkConsent OAuth 成功后把同意记录关联到具体用户。
func (s *Store) LinkConsent(ctx context.Context, token string, userID int64, uk string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE consent_logs SET user_id = ?, baidu_uk = ?
		WHERE token = ? AND user_id IS NULL`, userID, uk, token)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("consent %s not found or already linked", token)
	}
	return nil
}

// CountLinkedConsents 测试/审计用：已关联用户的同意条数。
func (s *Store) CountLinkedConsents(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM consent_logs WHERE user_id IS NOT NULL`).Scan(&n)
	return n, err
}
