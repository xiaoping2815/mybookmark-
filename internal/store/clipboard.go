package store

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"

	"gitee.com/e7e7e7/mybookmark/internal/model"
)

// 剪贴板敏感字段的存储格式：enc:<base64(nonce||ciphertext)>。
// - 文本条目：content 加密；文件条目：file_name（显示名）加密，content 是网盘路径（按设计不加密）。
// - 无 enc: 前缀视为旧明文：读出明文、写回自动重加密（惰性迁移），对调用方完全透明。
const encPrefix = "enc:"

// AddClipboard 写入剪贴板条目（敏感字段加密后落库：文本 content / 文件 fileName）。
func (s *Store) AddClipboard(ctx context.Context, userID int64, e *model.ClipboardEntry) error {
	if e.ID == "" {
		e.ID = newID()
	}
	e.CreatedAt = nowUnix()
	// 加密只发生在写库前；内存中始终是明文（API 契约不变）
	if e.Type == "file" {
		// 文件条目：只加密显示名；Content 为网盘路径，按设计保持明文
		enc, err := s.encField(e.FileName)
		if err != nil {
			return err
		}
		e.FileName = enc
	} else {
		enc, err := s.encField(e.Content)
		if err != nil {
			return err
		}
		e.Content = enc
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO clipboard_entries
		(id, user_id, type, content, file_name, file_size, sha256, device, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.ID, userID, e.Type, e.Content, e.FileName, e.FileSize, e.Sha256, defaultStr(e.Device, "web"), e.CreatedAt)
	if err != nil {
		return fmt.Errorf("add clipboard: %w", err)
	}
	return nil
}

// ListClipboard 返回最近 N 条剪贴板（读出后解密为内存明文；旧明文行触发惰性迁移）。
func (s *Store) ListClipboard(ctx context.Context, userID int64, limit int) ([]model.ClipboardEntry, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, type, content, file_name, file_size, sha256, device, created_at
		FROM clipboard_entries WHERE user_id = ? ORDER BY created_at DESC, id DESC LIMIT ?`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out, migrate []model.ClipboardEntry
	for rows.Next() {
		var e model.ClipboardEntry
		if err := rows.Scan(&e.ID, &e.Type, &e.Content, &e.FileName, &e.FileSize, &e.Sha256, &e.Device, &e.CreatedAt); err != nil {
			return nil, err
		}
		storedContent, storedFileName := e.Content, e.FileName
		// 敏感字段解密为明文（内存）；无前缀的旧明文原样返回
		e.Content = s.decField(storedContent)
		e.FileName = s.decField(storedFileName)
		// 惰性迁移：旧明文行读出后回写重加密，下次读取即全部密文
		if (e.Type == "file" && !isEnc(storedFileName)) || (e.Type != "file" && !isEnc(storedContent)) {
			migrate = append(migrate, e)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.reencryptClipboard(ctx, userID, migrate)
	return out, nil
}

// reencryptClipboard 把读出的旧明文行重加密回写（best-effort：失败不影响本次读取结果，下次读取重试）。
func (s *Store) reencryptClipboard(ctx context.Context, userID int64, entries []model.ClipboardEntry) {
	for _, e := range entries {
		content, fileName := e.Content, e.FileName
		if e.Type == "file" {
			enc, err := s.encField(fileName)
			if err != nil {
				continue
			}
			fileName = enc
		} else {
			enc, err := s.encField(content)
			if err != nil {
				continue
			}
			content = enc
		}
		_, _ = s.db.ExecContext(ctx, `UPDATE clipboard_entries SET content = ?, file_name = ?
			WHERE user_id = ? AND id = ?`, content, fileName, userID, e.ID)
	}
}

// EncryptClipboardField 加密单个剪贴板敏感字段（供 syncer 写网盘前调用；返回 enc: 前缀密文）。
func (s *Store) EncryptClipboardField(plain string) (string, error) {
	return s.encField(plain)
}

// encField 加密单个敏感字段；空串原样返回（不产生 enc: 前缀）。
func (s *Store) encField(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	if s.cipher == nil {
		return "", fmt.Errorf("clipboard cipher 未注入：拒绝以明文写入敏感字段")
	}
	blob, err := s.cipher.Encrypt([]byte(plain))
	if err != nil {
		return "", fmt.Errorf("encrypt clipboard field: %w", err)
	}
	return encPrefix + base64.StdEncoding.EncodeToString(blob), nil
}

// decField 解密单个敏感字段；无前缀（旧明文）原样返回。
// base64/解密失败时保留原值兜底，避免一行坏数据导致整表读取失败。
func (s *Store) decField(stored string) string {
	if !isEnc(stored) || s.cipher == nil {
		return stored
	}
	blob, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, encPrefix))
	if err != nil {
		return stored
	}
	plain, err := s.cipher.Decrypt(blob)
	if err != nil {
		return stored
	}
	return string(plain)
}

// isEnc 判断字段是否已是 enc: 前缀密文。
func isEnc(v string) bool { return strings.HasPrefix(v, encPrefix) }

// DeleteClipboard 删除条目。
func (s *Store) DeleteClipboard(ctx context.Context, userID int64, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM clipboard_entries WHERE user_id = ? AND id = ?`, userID, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// TrimClipboard 只保留最近 keep 条文本记录（文件记录不动）。
func (s *Store) TrimClipboard(ctx context.Context, userID int64, keep int) error {
	if keep <= 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM clipboard_entries WHERE user_id = ? AND type = 'text'
		AND id NOT IN (SELECT id FROM clipboard_entries WHERE user_id = ? AND type = 'text'
			ORDER BY created_at DESC LIMIT ?)`, userID, userID, keep)
	return err
}

// CountFilesSince 统计某时间之后上传的文件数（配额校验）。
func (s *Store) CountFilesSince(ctx context.Context, userID int64, since int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM clipboard_entries
		WHERE user_id = ? AND type = 'file' AND created_at >= ?`, userID, since).Scan(&n)
	return n, err
}

// CountClipboard 统计剪贴板条目数。
func (s *Store) CountClipboard(ctx context.Context, userID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM clipboard_entries WHERE user_id = ?`, userID).Scan(&n)
	return n, err
}

// RestoreClipboard 从远端恢复剪贴板（仅在本地为空时调用，避免把本地已删除的条目复活）。
// 条目按远端原样落库：远端已是密文则存密文，旧版远端的明文由 ListClipboard 的惰性迁移
// 透明处理——本函数不做加解密，保持「网盘密文进库」的数据归属规则。
func (s *Store) RestoreClipboard(ctx context.Context, userID int64, entries []model.ClipboardEntry) error {
	if len(entries) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, e := range entries {
		if e.ID == "" || e.Type == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO clipboard_entries
			(id, user_id, type, content, file_name, file_size, sha256, device, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			e.ID, userID, e.Type, e.Content, e.FileName, e.FileSize, e.Sha256,
			defaultStr(e.Device, "web"), e.CreatedAt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// CountTools 统计自定义工具数。
func (s *Store) CountTools(ctx context.Context, userID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tools WHERE user_id = ?`, userID).Scan(&n)
	return n, err
}

// RestoreTools 从远端恢复工具栏（仅在本地为空时调用）。
func (s *Store) RestoreTools(ctx context.Context, userID int64, tools []model.Tool) error {
	if len(tools) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for i, t := range tools {
		if i >= 20 {
			break
		}
		if t.ID == "" || t.Name == "" || t.URL == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO tools (id, user_id, name, url, icon, position)
			VALUES (?, ?, ?, ?, ?, ?)`, t.ID, userID, t.Name, t.URL, t.Icon, t.Position); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// CountPendingUploads 统计该用户进行中的上传会话。
func (s *Store) CountPendingUploads(ctx context.Context, userID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM uploads WHERE user_id = ? AND state != 'done'`, userID).Scan(&n)
	return n, err
}

// CountAllPendingUploads 统计全局进行中的上传会话。
func (s *Store) CountAllPendingUploads(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM uploads WHERE state != 'done'`).Scan(&n)
	return n, err
}
