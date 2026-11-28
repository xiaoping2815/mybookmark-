package store

import (
	"context"
	"time"

	"gitee.com/e7e7e7/mybookmark/internal/model"
)

// HistoryEvent 是一条浏览历史。
type HistoryEvent struct {
	URL       string
	Title     string
	VisitTime int64
	Source    string
}

// InsertHistory 批量写入历史（按 dedupe_key 去重），返回实际新增条数。
func (s *Store) InsertHistory(ctx context.Context, userID int64, events []HistoryEvent) (int, error) {
	return s.InsertHistoryFrom(ctx, userID, "", events)
}

// InsertHistoryFrom 带设备标识写入历史，便于跨端拉取时排除本机上报的条目。
func (s *Store) InsertHistoryFrom(ctx context.Context, userID int64, deviceID string, events []HistoryEvent) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	added := 0
	for _, e := range events {
		key := e.URL + "|" + time.Unix(e.VisitTime, 0).UTC().Format("2006-01-02T15:04")
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO history_events
			(user_id, dedupe_key, url, title, visit_time, source, device_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			userID, key, e.URL, e.Title, e.VisitTime, e.Source, deviceID)
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			added++
		}
	}
	return added, tx.Commit()
}

// ListHistory 返回历史记录（visit_time 倒序）。
func (s *Store) ListHistory(ctx context.Context, userID int64, from, to int64, limit int) ([]HistoryEvent, error) {
	if limit <= 0 || limit > 2000 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `SELECT url, title, visit_time, source FROM history_events
		WHERE user_id = ? AND visit_time >= ? AND visit_time <= ?
		ORDER BY visit_time DESC LIMIT ?`, userID, from, to, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HistoryEvent
	for rows.Next() {
		var e HistoryEvent
		if err := rows.Scan(&e.URL, &e.Title, &e.VisitTime, &e.Source); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// HistoryMonths 返回有历史数据的年月列表（供网盘按月导出）。
func (s *Store) HistoryMonths(ctx context.Context, userID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT strftime('%Y-%m', visit_time, 'unixepoch', 'localtime') AS m
		FROM history_events WHERE user_id = ? ORDER BY m DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// HistoryByMonth 返回某年月的全部历史。
func (s *Store) HistoryByMonth(ctx context.Context, userID int64, ym string) ([]HistoryEvent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT url, title, visit_time, source FROM history_events
		WHERE user_id = ? AND strftime('%Y-%m', visit_time, 'unixepoch', 'localtime') = ?
		ORDER BY visit_time ASC`, userID, ym)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HistoryEvent
	for rows.Next() {
		var e HistoryEvent
		if err := rows.Scan(&e.URL, &e.Title, &e.VisitTime, &e.Source); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// PruneHistory 删除早于 cutoff 的历史。
func (s *Store) PruneHistory(ctx context.Context, userID int64, cutoff int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM history_events WHERE user_id = ? AND visit_time < ?`, userID, cutoff)
	return err
}

// CountBookmarks 统计书签数量（用于导出/同步元信息）。
func (s *Store) CountBookmarks(ctx context.Context, userID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM bookmarks WHERE user_id = ?`, userID).Scan(&n)
	return n, err
}

var _ = model.Bookmark{}
