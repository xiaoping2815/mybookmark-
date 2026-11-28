package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// SyncDevice 是一台参与跨端同步的浏览器（游标属技术状态，可重建）。
type SyncDevice struct {
	DeviceID   string
	Name       string
	Platform   string
	HistCursor int64
	BmCursor   int64
	LastSeen   int64
	CreatedAt  int64
}

// Tombstone 是一条书签删除墓碑（跨端同步删除用，存于网盘 bookmarks.json）。
type Tombstone struct {
	URLNorm   string
	DeletedAt int64
}

// UpsertDevice 注册或刷新设备，返回其当前游标。
func (s *Store) UpsertDevice(ctx context.Context, userID int64, deviceID, name, platform string) (*SyncDevice, error) {
	now := time.Now().Unix()
	if _, err := s.db.ExecContext(ctx, "INSERT INTO sync_devices (user_id, device_id, name, platform, last_seen, created_at) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(user_id, device_id) DO UPDATE SET name = CASE WHEN excluded.name <> '' THEN excluded.name ELSE sync_devices.name END, platform = CASE WHEN excluded.platform <> '' THEN excluded.platform ELSE sync_devices.platform END, last_seen = excluded.last_seen",
		userID, deviceID, name, platform, now, now); err != nil {
		return nil, err
	}
	return s.GetDevice(ctx, userID, deviceID)
}

// GetDevice 读取单台设备。
func (s *Store) GetDevice(ctx context.Context, userID int64, deviceID string) (*SyncDevice, error) {
	row := s.db.QueryRowContext(ctx, "SELECT device_id, name, platform, hist_cursor, bm_cursor, last_seen, created_at FROM sync_devices WHERE user_id = ? AND device_id = ?", userID, deviceID)
	var d SyncDevice
	if err := row.Scan(&d.DeviceID, &d.Name, &d.Platform, &d.HistCursor, &d.BmCursor, &d.LastSeen, &d.CreatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &d, nil
}

// ListDevices 列出该用户所有设备（按最近活跃排序）。
func (s *Store) ListDevices(ctx context.Context, userID int64) ([]SyncDevice, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT device_id, name, platform, hist_cursor, bm_cursor, last_seen, created_at FROM sync_devices WHERE user_id = ? ORDER BY last_seen DESC", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SyncDevice
	for rows.Next() {
		var d SyncDevice
		if err := rows.Scan(&d.DeviceID, &d.Name, &d.Platform, &d.HistCursor, &d.BmCursor, &d.LastSeen, &d.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DeleteDevice 移除设备记录。
func (s *Store) DeleteDevice(ctx context.Context, userID int64, deviceID string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM sync_devices WHERE user_id = ? AND device_id = ?", userID, deviceID)
	return err
}

// SetDeviceCursors 导入成功后推进游标。
func (s *Store) SetDeviceCursors(ctx context.Context, userID int64, deviceID string, histCursor, bmCursor int64) error {
	_, err := s.db.ExecContext(ctx, "UPDATE sync_devices SET hist_cursor = MAX(hist_cursor, ?), bm_cursor = MAX(bm_cursor, ?), last_seen = ? WHERE user_id = ? AND device_id = ?", histCursor, bmCursor, time.Now().Unix(), userID, deviceID)
	return err
}

// GetPref 读取用户偏好（prefs.json 的本地缓存，权威在网盘）。
func (s *Store) GetPref(ctx context.Context, userID int64, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM user_prefs WHERE user_id = ? AND key = ?", userID, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetPref 写入用户偏好缓存。
func (s *Store) SetPref(ctx context.Context, userID int64, key, value string) error {
	_, err := s.db.ExecContext(ctx, "INSERT INTO user_prefs (user_id, key, value) VALUES (?, ?, ?) ON CONFLICT(user_id, key) DO UPDATE SET value = excluded.value", userID, key, value)
	return err
}

// HistorySince 返回 visit_time > since 的历史（按时间升序），供其他设备拉取。
// excludeDevice 非空时跳过该设备自己上报的记录，避免自我回灌。
func (s *Store) HistorySince(ctx context.Context, userID int64, since int64, excludeDevice string, limit int) ([]HistoryEvent, error) {
	if limit <= 0 || limit > 5000 {
		limit = 2000
	}
	q := "SELECT url, title, visit_time, source FROM history_events WHERE user_id = ? AND visit_time > ?"
	args := []any{userID, since}
	if excludeDevice != "" {
		q += " AND (device_id = '' OR device_id <> ?)"
		args = append(args, excludeDevice)
	}
	q += " ORDER BY visit_time ASC LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HistoryEvent
	for rows.Next() {
		var ev HistoryEvent
		if err := rows.Scan(&ev.URL, &ev.Title, &ev.VisitTime, &ev.Source); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// HistoryNewest 返回该用户最新一条历史的时间戳（无记录返回 0）。
func (s *Store) HistoryNewest(ctx context.Context, userID int64) (int64, error) {
	var ts sql.NullInt64
	if err := s.db.QueryRowContext(ctx, "SELECT MAX(visit_time) FROM history_events WHERE user_id = ?", userID).Scan(&ts); err != nil {
		return 0, err
	}
	return ts.Int64, nil
}

// HistoryCount 统计历史条数。
func (s *Store) HistoryCount(ctx context.Context, userID int64) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM history_events WHERE user_id = ?", userID).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// DeleteHistoryBefore 删除 visit_time >= since 的记录，返回删除条数。
func (s *Store) DeleteHistoryBefore(ctx context.Context, userID int64, since int64) (int64, error) {
	res, err := s.db.ExecContext(ctx, "DELETE FROM history_events WHERE user_id = ? AND visit_time >= ?", userID, since)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// DeleteHistoryOlder 删除 visit_time < cutoff 的记录（保留最近 N），返回删除条数。
func (s *Store) DeleteHistoryOlder(ctx context.Context, userID int64, cutoff int64) (int64, error) {
	res, err := s.db.ExecContext(ctx, "DELETE FROM history_events WHERE user_id = ? AND visit_time < ?", userID, cutoff)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// DeleteHistoryAll 清空该用户历史，返回删除条数。
func (s *Store) DeleteHistoryAll(ctx context.Context, userID int64) (int64, error) {
	res, err := s.db.ExecContext(ctx, "DELETE FROM history_events WHERE user_id = ?", userID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}
