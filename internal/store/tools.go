package store

import (
	"context"
	"fmt"

	"gitee.com/e7e7e7/mybookmark/internal/model"
)

// ListTools 返回自定义工具。
func (s *Store) ListTools(ctx context.Context, userID int64) ([]model.Tool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, url, icon, position FROM tools
		WHERE user_id = ? ORDER BY position ASC, name ASC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Tool
	for rows.Next() {
		var t model.Tool
		if err := rows.Scan(&t.ID, &t.Name, &t.URL, &t.Icon, &t.Position); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// AddTool 新增工具（上限 20 个，见 DESIGN.md §15.1）。
func (s *Store) AddTool(ctx context.Context, userID int64, t *model.Tool) error {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tools WHERE user_id = ?`, userID).Scan(&n); err != nil {
		return err
	}
	if n >= 20 {
		return ErrQuota
	}
	if t.ID == "" {
		t.ID = newID()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO tools (id, user_id, name, url, icon, position)
		VALUES (?, ?, ?, ?, ?, ?)`, t.ID, userID, t.Name, t.URL, t.Icon, t.Position)
	if err != nil {
		return fmt.Errorf("add tool: %w", err)
	}
	return nil
}

// DeleteTool 删除工具。
func (s *Store) DeleteTool(ctx context.Context, userID int64, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM tools WHERE user_id = ? AND id = ?`, userID, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
