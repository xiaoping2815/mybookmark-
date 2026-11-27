package store

import (
	"context"
	"fmt"
	"time"

	"gitee.com/e7e7e7/mybookmark/internal/model"
)

// Share 分享记录。kind: tag(书签标签，动态) | file(本人网盘 filesDir 内路径)。
// 剪贴板明确不允许分享，不提供 kind。
type Share struct {
	ID         string
	UserID     int64
	Kind       string
	Ref        string
	Slug       string
	Password   string
	Enabled    bool
	OpenCount  int
	Recipients int
	CreatedAt  int64
}

// ShareOpen 「分享给我」记录（接收方凭密码首次打开后生成）。
type ShareOpen struct {
	ShareID  string
	UserID   int64
	OpenedAt int64
	// 冗余展示字段
	Kind      string
	Ref       string
	OwnerName string
	Enabled   bool
}

// CreateShare 新建分享。
func (s *Store) CreateShare(ctx context.Context, userID int64, kind, ref, slug, password string) (string, error) {
	id := newID()
	_, err := s.db.ExecContext(ctx, `INSERT INTO shares (id, user_id, kind, ref, slug, password, enabled, open_count, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 1, 0, ?)`, id, userID, kind, ref, slug, password, nowUnix())
	if err != nil {
		return "", fmt.Errorf("create share: %w", err)
	}
	return id, nil
}

// ListShares 某用户的「我的分享」（含打开次数与接收人数）。
func (s *Store) ListShares(ctx context.Context, userID int64) ([]Share, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT sh.id, sh.user_id, sh.kind, sh.ref, sh.slug, sh.password,
		sh.enabled, sh.open_count,
		(SELECT COUNT(*) FROM share_opens so WHERE so.share_id = sh.id), sh.created_at
		FROM shares sh WHERE sh.user_id = ? ORDER BY sh.created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Share
	for rows.Next() {
		var v Share
		var en int
		if err := rows.Scan(&v.ID, &v.UserID, &v.Kind, &v.Ref, &v.Slug, &v.Password, &en, &v.OpenCount, &v.Recipients, &v.CreatedAt); err != nil {
			return nil, err
		}
		v.Enabled = en == 1
		out = append(out, v)
	}
	return out, rows.Err()
}

// GetShareBySlug 按链接 slug 取分享（校验用，含密码）。
func (s *Store) GetShareBySlug(ctx context.Context, slug string) (*Share, error) {
	var v Share
	var en int
	err := s.db.QueryRowContext(ctx, `SELECT id, user_id, kind, ref, slug, password, enabled, open_count, created_at
		FROM shares WHERE slug = ?`, slug).
		Scan(&v.ID, &v.UserID, &v.Kind, &v.Ref, &v.Slug, &v.Password, &en, &v.OpenCount, &v.CreatedAt)
	if err != nil {
		return nil, err
	}
	v.Enabled = en == 1
	return &v, nil
}

// SetShareEnabled 停用/启用。
func (s *Store) SetShareEnabled(ctx context.Context, userID int64, id string, enabled bool) error {
	en := 0
	if enabled {
		en = 1
	}
	res, err := s.db.ExecContext(ctx, `UPDATE shares SET enabled = ? WHERE id = ? AND user_id = ?`, en, id, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ResetSharePassword 属主重置分享密码。
func (s *Store) ResetSharePassword(ctx context.Context, userID int64, id, password string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE shares SET password = ? WHERE id = ? AND user_id = ?`, password, id, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteShare 删除分享及其接收记录。
func (s *Store) DeleteShare(ctx context.Context, userID int64, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM shares WHERE id = ? AND user_id = ?`, id, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// RecordShareOpen 凭密码成功打开：进入接收方「分享给我」并计数。
func (s *Store) RecordShareOpen(ctx context.Context, shareID string, userID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ins, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO share_opens (share_id, user_id, opened_at) VALUES (?, ?, ?)`,
		shareID, userID, time.Now().Unix())
	if err != nil {
		return err
	}
	if n, _ := ins.RowsAffected(); n > 0 {
		// 只有首次接收才计数，避免重复打开虚增
		if _, err := tx.ExecContext(ctx, `UPDATE shares SET open_count = open_count + 1 WHERE id = ?`, shareID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListReceived 「分享给我」：接收方打开过的分享（停用的仍列出但标记）。
func (s *Store) ListReceived(ctx context.Context, userID int64) ([]ShareOpen, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT so.share_id, so.user_id, so.opened_at, sh.kind, sh.ref,
		IFNULL(u.display_name, ""), sh.enabled
		FROM share_opens so JOIN shares sh ON sh.id = so.share_id
		LEFT JOIN users u ON u.id = sh.user_id
		WHERE so.user_id = ? ORDER BY so.opened_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShareOpen
	for rows.Next() {
		var v ShareOpen
		var en int
		if err := rows.Scan(&v.ShareID, &v.UserID, &v.OpenedAt, &v.Kind, &v.Ref, &v.OwnerName, &en); err != nil {
			return nil, err
		}
		v.Enabled = en == 1
		out = append(out, v)
	}
	return out, rows.Err()
}

// ShareTagOwned 校验标签属于该用户（分享前校验）。
func (s *Store) ShareTagOwned(ctx context.Context, userID int64, name string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM tags WHERE user_id = ? AND name = ?`, userID, name).Scan(&one)
	if err != nil {
		return false, err
	}
	return true, nil
}

// ListBookmarksByTag 某标签下的全部书签（分享访客页用）。
func (s *Store) ListBookmarksByTag(ctx context.Context, userID int64, tagName string) ([]model.Bookmark, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT b.id, b.url, b.title, b.description, IFNULL(b.folder_id, '')
		FROM bookmarks b JOIN bookmark_tags bt ON bt.bookmark_id = b.id
		JOIN tags t ON t.id = bt.tag_id
		WHERE b.user_id = ? AND t.user_id = ? AND t.name = ?
		ORDER BY b.created_at DESC`, userID, userID, tagName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Bookmark
	for rows.Next() {
		var m model.Bookmark
		if err := rows.Scan(&m.ID, &m.URL, &m.Title, &m.Description, &m.FolderID); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
