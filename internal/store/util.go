package store

import (
	"errors"
	"strings"
	"time"

	"gitee.com/e7e7e7/mybookmark/internal/idgen"
)

// ErrDuplicate 表示唯一键冲突（如 URL 归一化后重复、目录同名）。
var ErrDuplicate = errors.New("duplicate")

// ErrQuota 表示超出配额（文件数、工具数等）。
var ErrQuota = errors.New("quota exceeded")

func nowUnix() int64 { return time.Now().Unix() }

func newID() string { return idgen.New() }

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint failed") || strings.Contains(msg, "constraint failed: unique")
}
