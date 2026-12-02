// Package store 封装 SQLite 访问。所有 SQL 只出现在本包内（见 DESIGN.md §13）。
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"strings"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

// ClipboardCipher 是剪贴板敏感字段加解密所需的最小接口（config.Cipher 实现）。
type ClipboardCipher interface {
	Encrypt(plain []byte) ([]byte, error)
	Decrypt(blob []byte) ([]byte, error)
}

// Store 是数据库句柄包装。
type Store struct {
	db     *sql.DB
	cipher ClipboardCipher // 剪贴板加密器（启动时注入；未注入时敏感字段读写报错）
}

// SetClipboardCipher 注入剪贴板加密器（须在首次剪贴板读写前调用一次）。
func (s *Store) SetClipboardCipher(c ClipboardCipher) { s.cipher = c }

// Open 打开（必要时创建）SQLite 数据库并应用 schema。
func Open(path string) (*Store, error) {
	dsn := path
	if !strings.HasPrefix(dsn, "file:") {
		dsn = "file:" + dsn
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	// _txlock=immediate：事务一开始就拿写锁，避免“先读后写”时 busy_timeout 不生效直接 SQLITE_BUSY
	dsn += sep + "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_txlock=immediate"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)

	s := &Store{db: db}
	if err := s.execSchema(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) execSchema(ctx context.Context) error {
	for _, stmt := range splitStatements(schemaSQL) {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("apply schema: %w (stmt: %.60s)", err, stmt)
		}
	}
	return s.migrate(ctx)
}

// migrate 给老库补新增列（SQLite 不支持 ADD COLUMN IF NOT EXISTS）。
func (s *Store) migrate(ctx context.Context) error {
	cols := []struct{ table, column, ddl string }{
		{"clipboard_entries", "sha256", `ALTER TABLE clipboard_entries ADD COLUMN sha256 TEXT NOT NULL DEFAULT ''`},
		{"sync_state", "dirty_at", `ALTER TABLE sync_state ADD COLUMN dirty_at INTEGER NOT NULL DEFAULT 0`},
		{"sync_state", "remote_size", `ALTER TABLE sync_state ADD COLUMN remote_size INTEGER NOT NULL DEFAULT 0`},
		{"sync_state", "remote_mtime", `ALTER TABLE sync_state ADD COLUMN remote_mtime INTEGER NOT NULL DEFAULT 0`},
		{"history_events", "device_id", `ALTER TABLE history_events ADD COLUMN device_id TEXT NOT NULL DEFAULT ''`},
	}
	for _, c := range cols {
		ok, err := s.hasColumn(ctx, c.table, c.column)
		if err != nil {
			return err
		}
		if ok {
			continue
		}
		if _, err := s.db.ExecContext(ctx, c.ddl); err != nil {
			return fmt.Errorf("migrate %s.%s: %w", c.table, c.column, err)
		}
	}
	return nil
}

// hasColumn 用 PRAGMA table_info 判断列是否已存在（不依赖错误文本）。
func (s *Store) hasColumn(ctx context.Context, table, column string) (bool, error) {
	rows, err := s.db.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid     int
			name    string
			typ     string
			notnull int
			dflt    any
			pk      int
		)
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

// splitStatements 粗略按分号切分 schema（无存储过程，安全）。
func splitStatements(sqlText string) []string {
	var out []string
	for _, part := range strings.Split(sqlText, ";") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		out = append(out, p)
	}
	return out
}

// Close 关闭数据库。
func (s *Store) Close() error { return s.db.Close() }

// Ping 健康检查。
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// DB 暴露底层句柄供极少数需要事务编排的调用方使用（同包内优先）。
func (s *Store) DB() *sql.DB { return s.db }
