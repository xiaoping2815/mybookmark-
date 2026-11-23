// Package auth 负责百度 OAuth 登录、会话 Cookie、API Token 与访问令牌刷新。
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"gitee.com/e7e7e7/mybookmark/internal/config"
	"gitee.com/e7e7e7/mybookmark/internal/model"
	"gitee.com/e7e7e7/mybookmark/internal/pan"
	"gitee.com/e7e7e7/mybookmark/internal/store"
)

const (
	sessionCookie = "bm_session"
	stateCookie   = "bm_oauth_state"
	sessionTTL    = 30 * 24 * time.Hour
	tokenRefresh  = 24 * time.Hour // 剩余有效期不足 1 天时刷新
)

// Service 封装认证相关操作。
type Service struct {
	store         *store.Store
	cipher        *config.Cipher
	pan           *pan.Client
	redirectURI   string
	secureCookie  bool
	allowlistOnly bool
	allowlist     map[string]struct{}
}

// New 构造认证服务。
func New(st *store.Store, cipher *config.Cipher, panClient *pan.Client, cfg *config.Config) *Service {
	allow := make(map[string]struct{}, len(cfg.Auth.AllowlistUKs))
	for _, uk := range cfg.Auth.AllowlistUKs {
		allow[strings.TrimSpace(uk)] = struct{}{}
	}
	return &Service{
		store:         st,
		cipher:        cipher,
		pan:           panClient,
		redirectURI:   cfg.Server.RedirectURI,
		secureCookie:  !cfg.Server.InsecureCookie,
		allowlistOnly: cfg.Auth.AllowlistOnly,
		allowlist:     allow,
	}
}

// AuthorizeURL 生成百度授权页地址，并把 state 写入 Cookie。
func (s *Service) AuthorizeURL(w http.ResponseWriter, r *http.Request) string {
	state := randomToken(24)
	http.SetCookie(w, &http.Cookie{
		Name:     stateCookie,
		Value:    state,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.secureCookie,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   600,
	})
	return s.pan.AuthorizeURL(state, s.redirectURI)
}

// VerifyState 校验回调 state。
func (s *Service) VerifyState(r *http.Request, state string) bool {
	c, err := r.Cookie(stateCookie)
	if err != nil || c.Value == "" {
		return false
	}
	return subtleEqual(c.Value, state)
}

// HandleCallback 用授权码换取 token、拉取用户信息并落库，返回用户 ID。
func (s *Service) HandleCallback(ctx context.Context, code string) (int64, error) {
	tok, err := s.pan.ExchangeCode(ctx, code, s.redirectURI)
	if err != nil {
		return 0, fmt.Errorf("exchange code: %w", err)
	}
	ui, err := s.pan.UInfo(ctx, tok.AccessToken)
	if err != nil {
		return 0, fmt.Errorf("fetch user info: %w", err)
	}
	if ui.UK == "" {
		return 0, errors.New("百度未返回 uk")
	}
	if s.allowlistOnly {
		if _, ok := s.allowlist[ui.UK]; !ok {
			return 0, ErrNotAllowed
		}
	}
	encAccess, err := s.cipher.Encrypt([]byte(tok.AccessToken))
	if err != nil {
		return 0, err
	}
	encRefresh, err := s.cipher.Encrypt([]byte(tok.RefreshToken))
	if err != nil {
		return 0, err
	}
	expires := time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	return s.store.UpsertUser(ctx, ui.UK, displayName(ui), encAccess, encRefresh, expires)
}

// ErrNotAllowed 表示用户不在白名单。
var ErrNotAllowed = errors.New("user not allowed")

// AccessToken 返回可用的 access token，必要时自动刷新并写回。
func (s *Service) AccessToken(ctx context.Context, userID int64) (string, error) {
	u, err := s.store.GetUser(ctx, userID)
	if err != nil {
		return "", err
	}
	if time.Now().Add(tokenRefresh).Unix() < u.TokenExpires {
		plain, err := s.cipher.Decrypt(u.AccessToken)
		if err != nil {
			return "", fmt.Errorf("decrypt access token: %w", err)
		}
		return string(plain), nil
	}
	refreshPlain, err := s.cipher.Decrypt(u.RefreshToken)
	if err != nil || len(refreshPlain) == 0 {
		return "", fmt.Errorf("invalid refresh token for user %d", userID)
	}
	tok, err := s.pan.Refresh(ctx, string(refreshPlain))
	if err != nil {
		return "", fmt.Errorf("refresh token: %w", err)
	}
	encAccess, err := s.cipher.Encrypt([]byte(tok.AccessToken))
	if err != nil {
		return "", err
	}
	encRefresh, err := s.cipher.Encrypt([]byte(tok.RefreshToken))
	if err != nil {
		return "", err
	}
	expires := time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	if err := s.store.UpdateTokens(ctx, userID, encAccess, encRefresh, expires); err != nil {
		return "", err
	}
	return tok.AccessToken, nil
}

// StartSession 创建会话并写 Cookie。
func (s *Service) StartSession(ctx context.Context, w http.ResponseWriter, userID int64) error {
	tok := randomToken(32)
	hash := hashCode(tok)
	if err := s.store.CreateSession(ctx, userID, hash, time.Now().Add(sessionTTL).Unix()); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    tok,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.secureCookie,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(sessionTTL.Seconds()),
	})
	return nil
}

// EndSession 删除会话并清 Cookie。
func (s *Service) EndSession(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		_ = s.store.DeleteSession(ctx, hashCode(c.Value))
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", HttpOnly: true,
		Secure: s.secureCookie, SameSite: http.SameSiteLaxMode, MaxAge: -1,
	})
}

// UserFromRequest 依次尝试会话 Cookie 与 Bearer API Token。
func (s *Service) UserFromRequest(r *http.Request) (int64, bool) {
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		if uid, err := s.store.SessionUser(r.Context(), hashCode(c.Value)); err == nil {
			return uid, true
		}
	}
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		tok := strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
		if uid, err := s.store.UserByAPIToken(r.Context(), hashCode(tok)); err == nil {
			return uid, true
		}
	}
	return 0, false
}

// IssueAPIToken 生成长期 API Token（用于浏览器扩展），明文只返回一次。
func (s *Service) IssueAPIToken(ctx context.Context, userID int64, label string) (string, error) {
	tok := "bmt_" + randomToken(32)
	if err := s.store.CreateAPIToken(ctx, userID, hashCode(tok), label); err != nil {
		return "", err
	}
	return tok, nil
}

// User 读取用户实体（供界面展示）。
func (s *Service) User(ctx context.Context, userID int64) (*model.User, error) {
	return s.store.GetUser(ctx, userID)
}

func displayName(ui *pan.UserInfo) string {
	if ui.Name != "" {
		return ui.Name
	}
	if ui.UK != "" {
		return "百度用户 " + ui.UK
	}
	return "百度用户"
}

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashCode(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func subtleEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var v byte
	for i := 0; i < len(a); i++ {
		v |= a[i] ^ b[i]
	}
	return v == 0
}
