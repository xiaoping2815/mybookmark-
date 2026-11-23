package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gitee.com/e7e7e7/mybookmark/internal/model"
)

// CreateUpload 记录一个分片上传会话。
func (s *Store) CreateUpload(ctx context.Context, userID int64, path string, size int64) (*model.Upload, error) {
	u := &model.Upload{ID: newID(), Path: path, Size: size, State: "init", Done: []int{}}
	now := nowUnix()
	u.CreatedAt, u.UpdatedAt = now, now
	_, err := s.db.ExecContext(ctx, `INSERT INTO uploads (id, user_id, path, size, state, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, u.ID, userID, path, size, u.State, now, now)
	if err != nil {
		return nil, fmt.Errorf("create upload: %w", err)
	}
	return u, nil
}

// SetUploadPrepared 保存预上传返回的 uploadid 与分片 md5 列表。
func (s *Store) SetUploadPrepared(ctx context.Context, userID int64, id, uploadID string, blockList []string) error {
	blob, _ := json.Marshal(blockList)
	_, err := s.db.ExecContext(ctx, `UPDATE uploads SET upload_id = ?, block_list = ?, state = 'uploading', updated_at = ?
		WHERE user_id = ? AND id = ?`, uploadID, string(blob), nowUnix(), userID, id)
	return err
}

// MarkBlockDone 记录已完成的分片序号（幂等）。
func (s *Store) MarkBlockDone(ctx context.Context, userID int64, id string, seq int) error {
	u, err := s.GetUpload(ctx, userID, id)
	if err != nil {
		return err
	}
	for _, d := range u.Done {
		if d == seq {
			return nil
		}
	}
	u.Done = append(u.Done, seq)
	blob, _ := json.Marshal(u.Done)
	_, err = s.db.ExecContext(ctx, `UPDATE uploads SET done = ?, updated_at = ? WHERE user_id = ? AND id = ?`,
		string(blob), nowUnix(), userID, id)
	return err
}

// GetUpload 读取上传会话。
func (s *Store) GetUpload(ctx context.Context, userID int64, id string) (*model.Upload, error) {
	var u model.Upload
	var bl, done string
	err := s.db.QueryRowContext(ctx, `SELECT id, path, size, upload_id, block_list, done, state, created_at, updated_at
		FROM uploads WHERE user_id = ? AND id = ?`, userID, id).
		Scan(&u.ID, &u.Path, &u.Size, &u.UploadID, &bl, &done, &u.State, &u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	_ = json.Unmarshal([]byte(bl), &u.BlockList)
	_ = json.Unmarshal([]byte(done), &u.Done)
	return &u, nil
}

// FinishUpload 标记上传完成并可续传复核。
func (s *Store) FinishUpload(ctx context.Context, userID int64, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE uploads SET state = 'done', updated_at = ? WHERE user_id = ? AND id = ?`,
		nowUnix(), userID, id)
	return err
}

// ListPendingUploads 返回未完成的上传（用于界面续传提示）。
func (s *Store) ListPendingUploads(ctx context.Context, userID int64) ([]model.Upload, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, path, size, upload_id, block_list, done, state, created_at, updated_at
		FROM uploads WHERE user_id = ? AND state <> 'done' ORDER BY created_at DESC LIMIT 20`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Upload
	for rows.Next() {
		var u model.Upload
		var bl, done string
		if err := rows.Scan(&u.ID, &u.Path, &u.Size, &u.UploadID, &bl, &done, &u.State, &u.CreatedAt, &u.UpdatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(bl), &u.BlockList)
		_ = json.Unmarshal([]byte(done), &u.Done)
		out = append(out, u)
	}
	return out, rows.Err()
}

// CleanupUploads 清理超过 24 小时的陈旧上传会话。
func (s *Store) CleanupUploads(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM uploads WHERE updated_at < ?`,
		time.Now().Add(-24*time.Hour).Unix())
	return err
}
