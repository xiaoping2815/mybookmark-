package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"gitee.com/e7e7e7/mybookmark/internal/model"
)

// BookmarkFilter 是列表查询条件。
type BookmarkFilter struct {
	Query    string
	FolderID string
	Tag      string
	Favorite bool
	Page     int
	PageSize int
}

// NormalizePaging 应用默认分页：每页 50，最大 200（DESIGN.md §10）。
func NormalizePaging(page, size int) (int, int) {
	if page < 1 {
		page = 1
	}
	if page > 2000 { // 防止 (page-1)*size 溢出成负 offset
		page = 2000
	}
	switch {
	case size <= 0:
		size = 50
	case size > 200:
		size = 200
	}
	return page, size
}

// likeEscape 转义 LIKE 的通配符，避免搜索 "100%" 命中全部。
func likeEscape(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "%", "\\%")
	s = strings.ReplaceAll(s, "_", "\\_")
	return s
}

// ListBookmarks 返回书签分页结果与总数。
func (s *Store) ListBookmarks(ctx context.Context, userID int64, f BookmarkFilter) ([]model.Bookmark, int, error) {
	page, size := NormalizePaging(f.Page, f.PageSize)

	var where []string
	var args []any
	where = append(where, "b.user_id = ?")
	args = append(args, userID)

	if f.FolderID != "" {
		where = append(where, "b.folder_id = ?")
		args = append(args, f.FolderID)
	}
	if f.Favorite {
		where = append(where, "b.favorite = 1")
	}
	if f.Tag != "" {
		where = append(where, `b.id IN (SELECT bt.bookmark_id FROM bookmark_tags bt
			JOIN tags t ON t.id = bt.tag_id WHERE t.user_id = ? AND t.name = ?)`)
		args = append(args, userID, f.Tag)
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		if len(q) > 200 {
			q = q[:200]
		}
		if utf8.RuneCountInString(q) >= 3 {
			where = append(where, `b.id IN (SELECT bookmark_id FROM bookmarks_fts WHERE user_id = ? AND bookmarks_fts MATCH ?)`)
			args = append(args, userID, ftsQuery(q))
		} else {
			like := "%" + likeEscape(q) + "%"
			// 短词兜底除标题/描述/URL 外，还要覆盖标签名（中文标签常只有 2 个字，够不到 FTS 分支）
			where = append(where, `(b.title LIKE ? ESCAPE '\' OR b.description LIKE ? ESCAPE '\' OR b.url LIKE ? ESCAPE '\'
				OR b.id IN (SELECT bt.bookmark_id FROM bookmark_tags bt
					JOIN tags t ON t.id = bt.tag_id
					WHERE t.user_id = ? AND t.name LIKE ? ESCAPE '\'))`)
			args = append(args, like, like, like, userID, like)
		}
	}

	whereSQL := strings.Join(where, " AND ")
	var total int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM bookmarks b WHERE "+whereSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count bookmarks: %w", err)
	}

	listSQL := "SELECT b.id, b.url, b.url_norm, b.title, b.description, IFNULL(b.folder_id,''), b.favorite, b.status, b.created_at, b.updated_at " +
		"FROM bookmarks b WHERE " + whereSQL + " ORDER BY b.created_at DESC, b.id DESC LIMIT ? OFFSET ?"
	listArgs := append(append([]any{}, args...), size, (page-1)*size)

	rows, err := s.db.QueryContext(ctx, listSQL, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list bookmarks: %w", err)
	}
	defer rows.Close()

	out := make([]model.Bookmark, 0, size)
	ids := make([]string, 0, size)
	for rows.Next() {
		var b model.Bookmark
		var fav int
		if err := rows.Scan(&b.ID, &b.URL, &b.URLNorm, &b.Title, &b.Description, &b.FolderID,
			&fav, &b.Status, &b.CreatedAt, &b.UpdatedAt); err != nil {
			return nil, 0, fmt.Errorf("scan bookmark: %w", err)
		}
		b.Favorite = fav == 1
		out = append(out, b)
		ids = append(ids, b.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	tagMap, err := s.tagsFor(ctx, userID, ids)
	if err != nil {
		return nil, 0, err
	}
	for i := range out {
		out[i].Tags = tagMap[out[i].ID]
	}
	return out, total, nil
}

// GetBookmark 读取单条书签。
func (s *Store) GetBookmark(ctx context.Context, userID int64, id string) (*model.Bookmark, error) {
	var b model.Bookmark
	var fav int
	err := s.db.QueryRowContext(ctx, `SELECT id, url, url_norm, title, description, IFNULL(folder_id,''),
		favorite, status, created_at, updated_at FROM bookmarks WHERE user_id = ? AND id = ?`, userID, id).
		Scan(&b.ID, &b.URL, &b.URLNorm, &b.Title, &b.Description, &b.FolderID, &fav, &b.Status, &b.CreatedAt, &b.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("get bookmark: %w", err)
	}
	b.Favorite = fav == 1
	tagMap, err := s.tagsFor(ctx, userID, []string{b.ID})
	if err != nil {
		return nil, err
	}
	b.Tags = tagMap[b.ID]
	return &b, nil
}

// FindByURLNorm 按归一化 URL 查重。
func (s *Store) FindByURLNorm(ctx context.Context, userID int64, urlNorm string) (*model.Bookmark, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM bookmarks WHERE user_id = ? AND url_norm = ?`, userID, urlNorm).Scan(&id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return s.GetBookmark(ctx, userID, id)
}

// CreateBookmark 插入书签（含标签与全文索引）。UNIQUE 冲突返回 ErrDuplicate。
func (s *Store) CreateBookmark(ctx context.Context, userID int64, b *model.Bookmark) error {
	now := nowUnix()
	if b.CreatedAt == 0 {
		b.CreatedAt = now
	}
	b.UpdatedAt = now

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var folderID any
	if b.FolderID != "" {
		folderID = b.FolderID
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO bookmarks
		(id, user_id, url, url_norm, title, description, folder_id, favorite, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		b.ID, userID, b.URL, b.URLNorm, b.Title, b.Description, folderID, boolInt(b.Favorite),
		defaultStr(b.Status, "ok"), b.CreatedAt, b.UpdatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrDuplicate
		}
		return fmt.Errorf("insert bookmark: %w", err)
	}
	if err := s.replaceTagsTx(ctx, tx, userID, b.ID, b.Tags); err != nil {
		return err
	}
	if err := s.reindexTx(ctx, tx, userID, b); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateBookmark 更新书签字段（URL 变更时归一化由上层负责）。
func (s *Store) UpdateBookmark(ctx context.Context, userID int64, b *model.Bookmark) error {
	b.UpdatedAt = nowUnix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var folderID any
	if b.FolderID != "" {
		folderID = b.FolderID
	}
	res, err := tx.ExecContext(ctx, `UPDATE bookmarks SET url = ?, url_norm = ?, title = ?, description = ?,
		folder_id = ?, favorite = ?, status = ?, updated_at = ? WHERE user_id = ? AND id = ?`,
		b.URL, b.URLNorm, b.Title, b.Description, folderID, boolInt(b.Favorite), defaultStr(b.Status, "ok"),
		b.UpdatedAt, userID, b.ID)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrDuplicate
		}
		return fmt.Errorf("update bookmark: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if err := s.replaceTagsTx(ctx, tx, userID, b.ID, b.Tags); err != nil {
		return err
	}
	if err := s.reindexTx(ctx, tx, userID, b); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteBookmark 删除书签及其索引。
func (s *Store) DeleteBookmark(ctx context.Context, userID int64, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `DELETE FROM bookmarks WHERE user_id = ? AND id = ?`, userID, id)
	if err != nil {
		return fmt.Errorf("delete bookmark: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM bookmarks_fts WHERE bookmark_id = ? AND user_id = ?`, id, userID); err != nil {
		return err
	}
	return tx.Commit()
}

// ReplaceAllBookmarks 用远端数据整体覆盖某用户的书签与目录（同步拉取用）。
func (s *Store) ReplaceAllBookmarks(ctx context.Context, userID int64, folders []model.Folder, bookmarks []model.Bookmark) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM bookmark_tags WHERE bookmark_id IN (SELECT id FROM bookmarks WHERE user_id = ?)`, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM bookmarks WHERE user_id = ?`, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM bookmarks_fts WHERE user_id = ?`, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM folders WHERE user_id = ?`, userID); err != nil {
		return err
	}

	for _, f := range folders {
		var parent any
		if f.ParentID != "" {
			parent = f.ParentID
		}
		// 用 INSERT OR IGNORE：id 是全局主键，远端 JSON 若带别人的 id 绝不能 REPLACE 掉对方数据
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO folders (id, user_id, parent_id, name, position)
			VALUES (?, ?, ?, ?, ?)`, f.ID, userID, parent, f.Name, f.Position); err != nil {
			return fmt.Errorf("restore folder: %w", err)
		}
	}
	for i := range bookmarks {
		b := bookmarks[i]
		var folderID any
		if b.FolderID != "" {
			folderID = b.FolderID
		}
		// 同上：INSERT OR IGNORE，既避免跨用户 REPLACE，也避免同一 payload 内 url_norm 重复导致整事务失败
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO bookmarks
			(id, user_id, url, url_norm, title, description, folder_id, favorite, status, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			b.ID, userID, b.URL, b.URLNorm, b.Title, b.Description, folderID, boolInt(b.Favorite),
			defaultStr(b.Status, "ok"), b.CreatedAt, b.UpdatedAt)
		if err != nil {
			return fmt.Errorf("restore bookmark: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue // 被忽略（id 属于别人 / 归一化重复），不要再建标签和索引
		}
		if err := s.replaceTagsTx(ctx, tx, userID, b.ID, b.Tags); err != nil {
			return err
		}
		if err := s.reindexTx(ctx, tx, userID, &b); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AllBookmarks 返回某用户全部书签（导出/同步用）。
func (s *Store) AllBookmarks(ctx context.Context, userID int64) ([]model.Bookmark, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, url, url_norm, title, description, IFNULL(folder_id,''),
		favorite, status, created_at, updated_at FROM bookmarks WHERE user_id = ? ORDER BY created_at ASC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []model.Bookmark
	var ids []string
	for rows.Next() {
		var b model.Bookmark
		var fav int
		if err := rows.Scan(&b.ID, &b.URL, &b.URLNorm, &b.Title, &b.Description, &b.FolderID,
			&fav, &b.Status, &b.CreatedAt, &b.UpdatedAt); err != nil {
			return nil, err
		}
		b.Favorite = fav == 1
		out = append(out, b)
		ids = append(ids, b.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	tagMap, err := s.tagsFor(ctx, userID, ids)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Tags = tagMap[out[i].ID]
	}
	return out, nil
}

// ── 内部辅助 ─────────────────────────────────────────────

func (s *Store) replaceTagsTx(ctx context.Context, tx *sql.Tx, userID int64, bookmarkID string, tags []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM bookmark_tags WHERE bookmark_id = ?`, bookmarkID); err != nil {
		return err
	}
	for _, raw := range tags {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		var tagID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM tags WHERE user_id = ? AND name = ?`, userID, name).Scan(&tagID)
		if errors.Is(err, sql.ErrNoRows) {
			tagID = newID()
			if _, err := tx.ExecContext(ctx, `INSERT INTO tags (id, user_id, name) VALUES (?, ?, ?)`, tagID, userID, name); err != nil {
				return fmt.Errorf("insert tag: %w", err)
			}
		} else if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO bookmark_tags (bookmark_id, tag_id) VALUES (?, ?)`, bookmarkID, tagID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) reindexTx(ctx context.Context, tx *sql.Tx, userID int64, b *model.Bookmark) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM bookmarks_fts WHERE bookmark_id = ?`, b.ID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO bookmarks_fts (bookmark_id, user_id, title, description, url, tags)
		VALUES (?, ?, ?, ?, ?, ?)`, b.ID, userID, b.Title, b.Description, b.URL, strings.Join(b.Tags, " "))
	if err != nil {
		return fmt.Errorf("index bookmark: %w", err)
	}
	return nil
}

func (s *Store) tagsFor(ctx context.Context, userID int64, bookmarkIDs []string) (map[string][]string, error) {
	if len(bookmarkIDs) == 0 {
		return map[string][]string{}, nil
	}
	ph := strings.Repeat("?,", len(bookmarkIDs))
	ph = strings.TrimSuffix(ph, ",")
	args := make([]any, 0, len(bookmarkIDs)+1)
	args = append(args, userID)
	for _, id := range bookmarkIDs {
		args = append(args, id)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT bt.bookmark_id, t.name FROM bookmark_tags bt
		JOIN tags t ON t.id = bt.tag_id
		WHERE t.user_id = ? AND bt.bookmark_id IN (`+ph+`) ORDER BY t.name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string][]string, len(bookmarkIDs))
	for rows.Next() {
		var bid, name string
		if err := rows.Scan(&bid, &name); err != nil {
			return nil, err
		}
		out[bid] = append(out[bid], name)
	}
	return out, rows.Err()
}

// ftsQuery 把用户输入转成 FTS5 短语查询，避免语法错误注入。
func ftsQuery(q string) string {
	q = strings.ReplaceAll(q, `"`, `""`)
	return `"` + q + `"`
}

func defaultStr(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
