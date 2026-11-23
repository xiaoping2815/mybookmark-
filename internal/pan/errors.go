package pan

import (
	"errors"
	"fmt"
)

// 哨兵错误，调用方用 errors.Is 判断。
var (
	ErrNotFound      = errors.New("pan: file not found")
	ErrAlreadyExists = errors.New("pan: already exists")
	ErrRateLimited   = errors.New("pan: rate limited")
	ErrUnauthorized  = errors.New("pan: unauthorized")
	ErrTooLarge      = errors.New("pan: file too large")
)

// APIError 是百度网盘返回的业务错误。
type APIError struct {
	Errno int
	Msg   string
	Op    string
}

func (e *APIError) Error() string {
	if e.Op != "" {
		return fmt.Sprintf("pan: %s errno=%d msg=%s", e.Op, e.Errno, e.Msg)
	}
	return fmt.Sprintf("pan: errno=%d msg=%s", e.Errno, e.Msg)
}

func (e *APIError) Is(target error) bool {
	switch target {
	case ErrNotFound:
		return e.Errno == -9
	case ErrAlreadyExists:
		return e.Errno == -8
	case ErrRateLimited:
		return e.Errno == 31064 || e.Errno == 429 || e.Errno == -62
	case ErrUnauthorized:
		// 110/111: token 无效/过期；-6: 未授权；31045: access_token 校验未通过
		return e.Errno == -6 || e.Errno == 111 || e.Errno == 110 ||
			e.Errno == 31045 || e.Errno == 401 || e.Errno == 403
	}
	return false
}

func apiErr(op string, errno int, msg string) error {
	if errno == 0 {
		return nil
	}
	return &APIError{Errno: errno, Msg: msg, Op: op}
}
