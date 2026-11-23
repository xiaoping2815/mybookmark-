package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"gitee.com/e7e7e7/mybookmark/internal/model"
)

// ListFolders 返回某用户的全部目录（按位置排序）。
func (s *Store) ListFolders(ctx context.Context, userID int64) ([]model.Folder, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, IFNULL(parent_id,''), name, position
		FROM folders WHERE user_id = ? ORDER BY position ASC, name ASC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Folder
	for rows.Next() {
		var f model.Folder
		if err := rows.Scan(&f.ID, &f.ParentID, &f.Name, &f.Position); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// CreateFolder 新建目录，重名返回 ErrDuplicate。
func (s *Store) CreateFolder(ctx context.Context, userID int64, folder *model.Folder) error {
	if folder.ID == "" {
		folder.ID = newID()
	}
	var parent any
	if folder.ParentID != "" {
		parent = folder.ParentID
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO folders (id, user_id, parent_id, name, position)
		VALUES (?, ?, ?, ?, ?)`, folder.ID, userID, parent, folder.Name, folder.Position)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrDuplicate
		}
		return fmt.Errorf("create folder: %w", err)
	}
	return nil
}

// RenameFolder 重命名目录。
func (s *Store) RenameFolder(ctx context.Context, userID int64, id, name string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE folders SET name = ? WHERE user_id = ? AND id = ?`, name, userID, id)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrDuplicate
		}
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteFolder 删除目录：子目录上提，目录内书签移到未分类（不级联删除，见 DESIGN.md §17.2）。
func (s *Store) DeleteFolder(ctx context.Context, userID int64, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var parent sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT parent_id FROM folders WHERE user_id = ? AND id = ?`, userID, id).Scan(&parent); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}

	if _, err := tx.ExecContext(ctx, `UPDATE folders SET parent_id = ? WHERE user_id = ? AND parent_id = ?`,
		nullableStr(parent.String), userID, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE bookmarks SET folder_id = NULL, updated_at = ? WHERE user_id = ? AND folder_id = ?`,
		nowUnix(), userID, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM folders WHERE user_id = ? AND id = ?`, userID, id); err != nil {
		return err
	}
	return tx.Commit()
}

// FolderCounts 返回每个目录下的书签数量（一次查询）。
func (s *Store) FolderCounts(ctx context.Context, userID int64) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT folder_id, COUNT(*) FROM bookmarks
		WHERE user_id = ? AND folder_id IS NOT NULL GROUP BY folder_id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// ListTags 返回标签及计数。
func (s *Store) ListTags(ctx context.Context, userID int64) ([]model.Tag, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.id, t.name, COUNT(bt.bookmark_id)
		FROM tags t LEFT JOIN bookmark_tags bt ON bt.tag_id = t.id
		WHERE t.user_id = ? GROUP BY t.id, t.name ORDER BY COUNT(bt.bookmark_id) DESC, t.name ASC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Tag
	for rows.Next() {
		var t model.Tag
		if err := rows.Scan(&t.ID, &t.Name, &t.Count); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func nullableStr(v string) any {
	if v == "" {
		return nil
	}
	return v
}
