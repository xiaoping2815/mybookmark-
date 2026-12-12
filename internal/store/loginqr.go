package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// LoginQR 是一次扫码登录会话（双令牌：qrID 公开进二维码，pollHash 由发起端 secret 派生）。
type LoginQR struct {
	QRID      string
	PollHash  string
	UID       int64
	Status    string // pending / confirmed
	CSRFToken string
	ExpiresAt int64
	CreatedAt int64
}

// CreateLoginQR 插入一条待确认的扫码会话。
func (s *Store) CreateLoginQR(ctx context.Context, qrID, pollHash, csrfToken string, ttl time.Duration) error {
	now := time.Now()
	_, err := s.db.ExecContext(ctx,
		"INSERT INTO login_qr (qr_id, poll_hash, csrf_token, expires_at, created_at) VALUES (?, ?, ?, ?, ?)",
		qrID, pollHash, csrfToken, now.Add(ttl).Unix(), now.Unix())
	return err
}

// GetLoginQR 按 qrID 读取（含 poll_hash 用于校验发起端 secret）。
func (s *Store) GetLoginQR(ctx context.Context, qrID string) (*LoginQR, error) {
	row := s.db.QueryRowContext(ctx,
		"SELECT qr_id, poll_hash, uid, status, csrf_token, expires_at, created_at FROM login_qr WHERE qr_id = ?", qrID)
	var q LoginQR
	if err := row.Scan(&q.QRID, &q.PollHash, &q.UID, &q.Status, &q.CSRFToken, &q.ExpiresAt, &q.CreatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &q, nil
}

// ConfirmLoginQR 原子确认：仅 pending 且未过期时可确认，写入 uid。
// 用条件 UPDATE 防止重复确认/竞态，返回是否成功。
func (s *Store) ConfirmLoginQR(ctx context.Context, qrID, csrfToken string, uid int64) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		"UPDATE login_qr SET uid = ?, status = 'confirmed' WHERE qr_id = ? AND status = 'pending' AND csrf_token = ? AND expires_at > ?",
		uid, qrID, csrfToken, time.Now().Unix())
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ConsumeLoginQR 原子消费：校验 poll_hash + status=confirmed + 未过期，成功后删除记录，
// 防止同一码被重复轮询拿到会话（一次性）。uid 在这里读出用于签发会话。
func (s *Store) ConsumeLoginQR(ctx context.Context, qrID, pollHash string) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var uid int64
	var status string
	var storedHash string
	var expires int64
	err = tx.QueryRowContext(ctx,
		"SELECT uid, status, poll_hash, expires_at FROM login_qr WHERE qr_id = ?", qrID).
		Scan(&uid, &status, &storedHash, &expires)
	if err != nil {
		return 0, err
	}
	if storedHash != pollHash || status != "confirmed" || expires <= time.Now().Unix() {
		return 0, ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM login_qr WHERE qr_id = ?", qrID); err != nil {
		return 0, err
	}
	return uid, tx.Commit()
}

// DeleteLoginQR 删除单条（用户取消时）。
func (s *Store) DeleteLoginQR(ctx context.Context, qrID string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM login_qr WHERE qr_id = ?", qrID)
	return err
}

// PruneLoginQR 清理过期码（防止表膨胀；生成时顺带调用）。
func (s *Store) PruneLoginQR(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM login_qr WHERE expires_at <= ?", time.Now().Unix())
	return err
}
