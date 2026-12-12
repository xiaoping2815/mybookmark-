package web

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"gitee.com/e7e7e7/mybookmark/internal/store"

	qrcode "github.com/skip2/go-qrcode"
)

// 扫码登录（会话迁移）常量。
const (
	loginQRTTL       = 5 * time.Minute
	loginQRIDBytes   = 18 // 144bit，进二维码
	loginQRSecretLen = 32 // 256bit，仅发起端持有
)

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func hashPollSecret(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// handleLoginQRCreate POST /api/v1/login/qr/create（无需登录，新设备发起）。
// 返回 qrID（进二维码）、pollSecret（仅本页 JS 内存）、qrData（二维码 PNG）。
// csrfToken 只存库、由确认页从库中读出后放入表单，不进二维码、不返回给发起端。
func (s *Server) handleLoginQRCreate(w http.ResponseWriter, r *http.Request) {
	// 简单限流：同一 IP 一分钟最多 10 次生成，防匿名刷码占满库。
	ip := strings.Split(r.RemoteAddr, ":")[0]
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		ip = strings.TrimSpace(strings.Split(fwd, ",")[0])
	}
	s.qrCreateMu.Lock()
	now := time.Now()
	hits := s.qrCreateHits[ip][:0]
	for _, t := range s.qrCreateHits[ip] {
		if now.Sub(t) < time.Minute {
			hits = append(hits, t)
		}
	}
	if len(hits) >= 10 {
		s.qrCreateHits[ip] = hits
		s.qrCreateMu.Unlock()
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "请求过于频繁，请稍后再试"})
		return
	}
	s.qrCreateHits[ip] = append(hits, now)
	s.qrCreateMu.Unlock()

	_ = s.st.PruneLoginQR(r.Context()) // 顺带清理过期码
	qrID, err := randomHex(loginQRIDBytes)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "生成失败"})
		return
	}
	pollSecret, err := randomHex(loginQRSecretLen)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "生成失败"})
		return
	}
	csrf, err := randomHex(24)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "生成失败"})
		return
	}
	if err := s.st.CreateLoginQR(r.Context(), qrID, hashPollSecret(pollSecret), csrf, loginQRTTL); err != nil {
		s.log.Error("create login qr failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存失败"})
		return
	}
	// 二维码内容 = 确认页 URL（只含 qrId，不含 pollSecret/csrf 明文）。
	base := strings.TrimRight(s.cfg.Server.BaseURL, "/")
	confirmURL := base + "/login/qr/confirm?code=" + qrID
	png, err := qrcode.Encode(confirmURL, qrcode.Medium, 256)
	if err != nil {
		s.log.Error("encode login qr failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "二维码生成失败"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"qrId":       qrID,
		"pollSecret": pollSecret,
		"qrData":     "data:image/png;base64," + base64.StdEncoding.EncodeToString(png),
		"expiresIn":  int(loginQRTTL.Seconds()),
	})
}

// handleLoginQRConfirmPage GET /login/qr/confirm?code=…（必须已登录）。
// 显示确认页；CSRF token 从二维码 URL 的 code 查库得到，作为隐藏字段输出到表单，
// 跨站攻击者拿不到这个 token，无法伪造确认请求。
func (s *Server) handleLoginQRConfirmPage(w http.ResponseWriter, r *http.Request, uid int64) {
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	q, err := s.st.GetLoginQR(r.Context(), code)
	if err != nil || q.Status != "pending" || q.ExpiresAt <= time.Now().Unix() {
		s.renderFragment(w, "qrconfirm", QRConfirmPage{Error: "二维码无效或已过期，请在电脑上重新生成"})
		return
	}
	s.renderFragment(w, "qrconfirm", QRConfirmPage{
		QRID: code, CSRFToken: q.CSRFToken,
		Expires: time.Unix(q.ExpiresAt, 0).Format("15:04:05"),
	})
}

// handleLoginQRConfirm POST /login/qr/confirm（必须已登录）。
// 表单带 qrId + csrf，服务端与库中比对，原子条件更新（仅 pending 可确认）。
func (s *Server) handleLoginQRConfirm(w http.ResponseWriter, r *http.Request, uid int64) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "表单解析失败", http.StatusBadRequest)
		return
	}
	qrID := strings.TrimSpace(r.PostFormValue("qrId"))
	csrf := strings.TrimSpace(r.PostFormValue("csrf"))
	ok, err := s.st.ConfirmLoginQR(r.Context(), qrID, csrf, uid)
	if err != nil {
		s.log.Error("confirm login qr failed", "err", err)
		s.renderFragment(w, "qrconfirm", QRConfirmPage{Error: "确认失败，请重试"})
		return
	}
	if !ok {
		s.renderFragment(w, "qrconfirm", QRConfirmPage{Error: "二维码已失效或已被确认，请在电脑上重新生成"})
		return
	}
	s.renderFragment(w, "qrconfirm", QRConfirmPage{Done: true})
}

// handleLoginQRStatus GET /api/v1/login/qr/status?code=&secret=…（无需登录，发起端轮询）。
// 必须同时持有 qrID（公开）与 pollSecret（私有）才返回状态；
// 偷拍二维码者只有 qrID 没有 pollSecret → 一律 404，无法窃取会话。
func (s *Server) handleLoginQRStatus(w http.ResponseWriter, r *http.Request) {
	qrID := strings.TrimSpace(r.URL.Query().Get("code"))
	secret := strings.TrimSpace(r.URL.Query().Get("secret"))
	if qrID == "" || secret == "" {
		writeJSON(w, http.StatusOK, map[string]string{"status": "expired"})
		return
	}
	q, err := s.st.GetLoginQR(r.Context(), qrID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, store.ErrNotFound) {
			s.log.Error("get login qr failed", "err", err)
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "expired"})
		return
	}
	if q.PollHash != hashPollSecret(secret) {
		// secret 错误：不泄漏该码是否存在，统一按过期处理
		writeJSON(w, http.StatusOK, map[string]string{"status": "expired"})
		return
	}
	if q.ExpiresAt <= time.Now().Unix() {
		_ = s.st.DeleteLoginQR(r.Context(), qrID)
		writeJSON(w, http.StatusOK, map[string]string{"status": "expired"})
		return
	}
	if q.Status != "confirmed" {
		writeJSON(w, http.StatusOK, map[string]string{"status": "pending"})
		return
	}
	// confirmed：原子消费（校验 hash + 一次性删除），拿到 uid 后签发新会话。
	uid, err := s.st.ConsumeLoginQR(r.Context(), qrID, hashPollSecret(secret))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]string{"status": "expired"})
		return
	}
	if err := s.auth.StartSession(r.Context(), w, uid); err != nil {
		s.log.Error("login qr start session failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
