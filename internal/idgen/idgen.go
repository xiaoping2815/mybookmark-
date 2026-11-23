// Package idgen 生成短小、按时间粗略有序、可读性尚可的 ID。
// 格式：<毫秒时间戳的 36 进制 8 字符><随机 8 hex>，共 16 字符。
package idgen

import (
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"time"
)

// New 返回一个新的 ID。
func New() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return strconv.FormatInt(time.Now().UnixMilli(), 36) + hex.EncodeToString(b[:])
}
