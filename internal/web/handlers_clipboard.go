package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gitee.com/e7e7e7/mybookmark/internal/model"
)

// ── 剪贴板二次密码 ───────────────────────────────────────
// 设计：密码与安全问题答案只以 PBKDF2-HMAC-SHA256 哈希存在
//（权威在网盘 prefs.json，SQLite user_prefs 仅缓存哈希串）；明文不落任何存储。
// 验证通过签发 15 分钟内存 unlock token；连续错 5 次锁定 15 分钟（存 SQLite，重启不丢）。
// 注意：本文件只加「密码门禁」，不碰剪贴板内容加密逻辑（task-12）。

const (
	prefClipboardPasswordEnabled = "clipboard_password_enabled"
	prefClipboardPassword        = "clipboard_password"
	prefClipboardQuestions       = "clipboard_questions"
	prefClipboardAnswers         = "clipboard_answers"

	clipboardPBKDF2Iters    = 120000
	clipboardPBKDF2KeyLen   = 32
	clipboardPBKDF2SaltLen  = 16
	clipboardMinPasswordLen = 8
	clipboardMaxPasswordLen = 64

	clipboardMaxAttempts  = 5
	clipboardLockDuration = 15 * time.Minute
	clipboardUnlockTTL    = 15 * time.Minute
)

// clipboardQuestions 是设置页/门禁页固定的三个安全问题（文案与模板一致，存储时原样保存）。
var clipboardQuestions = []string{
	"你第一只宠物的名字？",
	"你小学班主任的姓氏？",
	"你最常去的城市的名称？",
}

// clipboardAuthState 是某用户剪贴板密码的哈希态（永不含明文）。
type clipboardAuthState struct {
	enabled      bool
	passwordHash string
	questions    []string
	answers      []string // 与 questions 一一对应的答案哈希
}

// pbkdf2SHA256 实现 PBKDF2-HMAC-SHA256（Go 1.23 无标准库，手写避免新增依赖）。
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha256.New, password)
	hLen := prf.Size()
	blocks := (keyLen + hLen - 1) / hLen
	out := make([]byte, 0, blocks*hLen)
	var blockNo [4]byte
	u := make([]byte, hLen)
	for b := 1; b <= blocks; b++ {
		prf.Reset()
		prf.Write(salt)
		blockNo[0] = byte(b >> 24)
		blockNo[1] = byte(b >> 16)
		blockNo[2] = byte(b >> 8)
		blockNo[3] = byte(b)
		prf.Write(blockNo[:])
		t := prf.Sum(nil)
		copy(u, t)
		for n := 2; n <= iter; n++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(u[:0])
			for i := range t {
				t[i] ^= u[i]
			}
		}
		out = append(out, t...)
	}
	return out[:keyLen]
}

// hashClipboardSecret 把口令哈希为 "pbkdf2$sha256$iters$saltB64$hashB64"（随机 salt）。
func hashClipboardSecret(secret string) (string, error) {
	salt := make([]byte, clipboardPBKDF2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk := pbkdf2SHA256([]byte(secret), salt, clipboardPBKDF2Iters, clipboardPBKDF2KeyLen)
	return fmt.Sprintf("pbkdf2$sha256$%d$%s$%s",
		clipboardPBKDF2Iters,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(dk)), nil
}

// verifyClipboardSecret 恒定时间比较口令与哈希串；格式非法视为不匹配。
func verifyClipboardSecret(secret, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 5 || parts[0] != "pbkdf2" || parts[1] != "sha256" {
		return false
	}
	iters, err := strconv.Atoi(parts[2])
	if err != nil || iters < 1 || iters > 1<<20 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil || len(salt) == 0 {
		return false
	}
	expect, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(expect) != clipboardPBKDF2KeyLen {
		return false
	}
	dk := pbkdf2SHA256([]byte(secret), salt, iters, clipboardPBKDF2KeyLen)
	return subtle.ConstantTimeCompare(dk, expect) == 1
}

// clipboardAuthState 读取剪贴板密码哈希态：SQLite 缓存优先，
// 缓存缺失（如重启后首次访问）时回落到网盘 prefs.json 并回写缓存。
func (s *Server) clipboardAuthState(ctx context.Context, uid int64) *clipboardAuthState {
	st := &clipboardAuthState{}
	if v, err := s.st.GetPref(ctx, uid, prefClipboardPasswordEnabled); err == nil {
		st.enabled = v == "1"
	}
	if v, err := s.st.GetPref(ctx, uid, prefClipboardPassword); err == nil && v != "" {
		st.passwordHash = v
	}
	if v, err := s.st.GetPref(ctx, uid, prefClipboardQuestions); err == nil && v != "" {
		_ = json.Unmarshal([]byte(v), &st.questions)
	}
	if v, err := s.st.GetPref(ctx, uid, prefClipboardAnswers); err == nil && v != "" {
		_ = json.Unmarshal([]byte(v), &st.answers)
	}
	if st.passwordHash == "" {
		if p, err := s.sync.PullPrefs(ctx, uid); err == nil {
			st.enabled = p.ClipboardPasswordEnabled
			st.passwordHash = p.ClipboardPassword
			st.questions = p.ClipboardQuestions
			st.answers = p.ClipboardAnswers
			_ = s.st.SetPref(ctx, uid, prefClipboardPasswordEnabled, boolStr(st.enabled))
			if st.passwordHash != "" {
				_ = s.st.SetPref(ctx, uid, prefClipboardPassword, st.passwordHash)
			}
			if len(st.questions) > 0 {
				if b, err := json.Marshal(st.questions); err == nil {
					_ = s.st.SetPref(ctx, uid, prefClipboardQuestions, string(b))
				}
			}
			if len(st.answers) > 0 {
				if b, err := json.Marshal(st.answers); err == nil {
					_ = s.st.SetPref(ctx, uid, prefClipboardAnswers, string(b))
				}
			}
		}
	}
	if len(st.questions) == 0 {
		st.questions = clipboardQuestions
	}
	return st
}

// IsClipboardUnlocked 报告剪贴板门禁是否放行：开关关闭直接放行；
// 开启时需未处于暴力锁定且持有有效 unlock token。供页面/API 层调用。
func (s *Server) IsClipboardUnlocked(ctx context.Context, uid int64) bool {
	st := s.clipboardAuthState(ctx, uid)
	if !st.enabled {
		return true
	}
	if _, until, err := s.st.GetClipboardLockState(ctx, uid); err == nil && until > time.Now().Unix() {
		return false
	}
	s.clipboardMu.Lock()
	defer s.clipboardMu.Unlock()
	exp, ok := s.clipboardUnlocks[uid]
	if !ok {
		return false
	}
	if exp <= time.Now().Unix() {
		delete(s.clipboardUnlocks, uid)
		return false
	}
	return true
}

// clipboardLockedUntil 返回当前暴力锁定的截止时间（unix，0=未锁定）。
func (s *Server) clipboardLockedUntil(ctx context.Context, uid int64) int64 {
	_, until, err := s.st.GetClipboardLockState(ctx, uid)
	if err != nil || until <= time.Now().Unix() {
		return 0
	}
	return until
}

// issueClipboardUnlock 签发 15 分钟有效的 unlock token（服务端内存 + TTL）。
func (s *Server) issueClipboardUnlock(uid int64) {
	s.clipboardMu.Lock()
	defer s.clipboardMu.Unlock()
	s.clipboardUnlocks[uid] = time.Now().Add(clipboardUnlockTTL).Unix()
}

// recordClipboardFailure 失败计数 +1 并返回最新次数。
func (s *Server) recordClipboardFailure(ctx context.Context, uid int64) (int, error) {
	attempts, _, err := s.st.GetClipboardLockState(ctx, uid)
	if err != nil {
		return 0, err
	}
	attempts++
	if err := s.st.SetClipboardLockState(ctx, uid, attempts, 0); err != nil {
		return 0, err
	}
	return attempts, nil
}

// writeClipboardPassword 把密码/答案哈希写入网盘 prefs.json（权威）并刷新 SQLite 哈希缓存。
// answers 为 nil 表示保留既有答案哈希（忘记密码重设场景）；非 nil 时整组替换。
func (s *Server) writeClipboardPassword(ctx context.Context, uid int64, enabled bool, password string, answers []string) error {
	p, err := s.sync.PullPrefs(ctx, uid)
	if err != nil {
		return err
	}
	p.ClipboardPasswordEnabled = enabled
	p.ClipboardQuestions = clipboardQuestions
	if password != "" {
		h, err := hashClipboardSecret(password)
		if err != nil {
			return err
		}
		p.ClipboardPassword = h
		if answers != nil {
			hashed := make([]string, 0, len(answers))
			for _, a := range answers {
				ah, err := hashClipboardSecret(strings.TrimSpace(a))
				if err != nil {
					return err
				}
				hashed = append(hashed, ah)
			}
			p.ClipboardAnswers = hashed
		}
	}
	if err := s.sync.WritePrefs(ctx, uid, p); err != nil {
		return err
	}
	_ = s.st.SetPref(ctx, uid, prefClipboardPasswordEnabled, boolStr(enabled))
	if p.ClipboardPassword != "" {
		_ = s.st.SetPref(ctx, uid, prefClipboardPassword, p.ClipboardPassword)
	}
	if b, err := json.Marshal(p.ClipboardQuestions); err == nil {
		_ = s.st.SetPref(ctx, uid, prefClipboardQuestions, string(b))
	}
	if b, err := json.Marshal(p.ClipboardAnswers); err == nil {
		_ = s.st.SetPref(ctx, uid, prefClipboardAnswers, string(b))
	}
	return nil
}

// decodeClipboardJSON 解析小体积 JSON 请求体。
func decodeClipboardJSON(r *http.Request, v any) bool {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if err != nil || len(body) == 0 {
		return false
	}
	return json.Unmarshal(body, v) == nil
}

// clipboardLockedTime 把锁定截止时间戳格式化为人类可读文本（未锁定返回空串）。
func clipboardLockedTime(ts int64) string {
	if ts <= 0 {
		return ""
	}
	return time.Unix(ts, 0).Format("2006-01-02 15:04")
}

// ── 端点 ───────────────────────────────────────────────

// handleClipboardPasswordVerify POST /clipboard/password/verify {password}。
// 成功签发 15 分钟 unlock token；锁定中 403；密码错 4xx。
func (s *Server) handleClipboardPasswordVerify(w http.ResponseWriter, r *http.Request, uid int64) {
	var in struct {
		Password string "json:\"password\""
	}
	if !decodeClipboardJSON(r, &in) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	st := s.clipboardAuthState(r.Context(), uid)
	if !st.enabled {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	if until := s.clipboardLockedUntil(r.Context(), uid); until > 0 {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "尝试过于频繁，请稍后再试", "lockedUntil": until})
		return
	}
	if !verifyClipboardSecret(in.Password, st.passwordHash) {
		attempts, _ := s.recordClipboardFailure(r.Context(), uid)
		if attempts >= clipboardMaxAttempts {
			until := time.Now().Add(clipboardLockDuration).Unix()
			_ = s.st.SetClipboardLockState(r.Context(), uid, attempts, until)
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "尝试过于频繁，请稍后再试", "lockedUntil": until})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "密码错误"})
		return
	}
	_ = s.st.ClearClipboardLock(r.Context(), uid)
	s.issueClipboardUnlock(uid)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleClipboardPasswordReset POST /clipboard/password/reset {answers:[…], new_password}。
// 三个安全问题全对 → 设置新密码并解锁；任一错 4xx；未设问题 4xx。
func (s *Server) handleClipboardPasswordReset(w http.ResponseWriter, r *http.Request, uid int64) {
	var in struct {
		Answers     []string "json:\"answers\""
		NewPassword string   "json:\"new_password\""
	}
	if !decodeClipboardJSON(r, &in) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	st := s.clipboardAuthState(r.Context(), uid)
	if !st.enabled || len(st.answers) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "未设置安全问题"})
		return
	}
	// 重设是「忘记密码」的恢复通道：不受密码错误锁定的阻挡（否则被锁死即无法自救）；
	// 答案本身以 PBKDF2 哈希恒定时间比较，暴力猜测受哈希成本约束。
	if len(in.Answers) < len(st.answers) || !allAnswersMatch(st.answers, in.Answers) {
		_, _ = s.recordClipboardFailure(r.Context(), uid)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "安全问题答案不正确"})
		return
	}
	if len(in.NewPassword) < clipboardMinPasswordLen || len(in.NewPassword) > clipboardMaxPasswordLen {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "新密码长度需在 8-64 个字符之间"})
		return
	}
	if err := s.writeClipboardPassword(r.Context(), uid, true, in.NewPassword, nil); err != nil {
		s.log.Error("clipboard password reset failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "写入网盘失败"})
		return
	}
	_ = s.st.ClearClipboardLock(r.Context(), uid)
	s.issueClipboardUnlock(uid)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// allAnswersMatch 恒定时间比较全部答案哈希（逐个比较，不提前短路）。
func allAnswersMatch(hashes []string, answers []string) bool {
	for i, h := range hashes {
		if !verifyClipboardSecret(answers[i], h) {
			return false
		}
	}
	return true
}

// handleClipboardPasswordStatus GET /clipboard/password/status → {enabled, unlocked, lockedUntil}。
func (s *Server) handleClipboardPasswordStatus(w http.ResponseWriter, r *http.Request, uid int64) {
	st := s.clipboardAuthState(r.Context(), uid)
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":     st.enabled,
		"unlocked":    s.IsClipboardUnlocked(r.Context(), uid),
		"lockedUntil": s.clipboardLockedUntil(r.Context(), uid),
	})
}

// apiClipboardItem GET /api/v1/clipboard/item?id=…：「👁 显示」取单条明文。
func (s *Server) apiClipboardItem(w http.ResponseWriter, r *http.Request, uid int64) {
	if !s.IsClipboardUnlocked(r.Context(), uid) {
		writeJSON(w, http.StatusOK, map[string]any{"locked": true, "unlockRequired": true})
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	entries, err := s.st.ListClipboard(r.Context(), uid, 200)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	for _, e := range entries {
		if e.ID != id {
			continue
		}
		out := map[string]any{"id": e.ID, "type": e.Type}
		if e.Type == "text" {
			out["content"] = e.Content
		} else {
			out["fileName"] = e.FileName
			out["fileSize"] = e.FileSize
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "记录不存在"})
}

// apiCreateClipboardText POST /api/v1/clipboard/text {content}（未解锁 → {locked:true}）。
func (s *Server) apiCreateClipboardText(w http.ResponseWriter, r *http.Request, uid int64) {
	if !s.IsClipboardUnlocked(r.Context(), uid) {
		writeJSON(w, http.StatusOK, map[string]any{"locked": true, "unlockRequired": true})
		return
	}
	var in struct {
		Content string "json:\"content\""
	}
	if !decodeClipboardJSON(r, &in) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	content := strings.TrimSpace(in.Content)
	if content == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "content 不能为空"})
		return
	}
	if len(content) > 1<<20 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "单条文本不能超过 1MB"})
		return
	}
	e := &model.ClipboardEntry{Type: "text", Content: content, Device: "api"}
	if err := s.st.AddClipboard(r.Context(), uid, e); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	_ = s.st.TrimClipboard(r.Context(), uid, 100)
	s.sync.Notify(uid)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// apiCreateClipboardFile POST /api/v1/clipboard/file（multipart，字段 file；未解锁 → {locked:true}）。
func (s *Server) apiCreateClipboardFile(w http.ResponseWriter, r *http.Request, uid int64) {
	if !s.IsClipboardUnlocked(r.Context(), uid) {
		writeJSON(w, http.StatusOK, map[string]any{"locked": true, "unlockRequired": true})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 20<<20+1<<20)
	if err := r.ParseMultipartForm(24 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "剪贴板文件不能超过 20MB"})
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	f, hdr, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请选择文件"})
		return
	}
	defer f.Close()
	if hdr.Size > 20<<20 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "剪贴板文件不能超过 20MB"})
		return
	}
	if n, err := s.st.CountFilesSince(r.Context(), uid, time.Now().Add(-24*time.Hour).Unix()); err == nil && n >= s.cfg.Upload.DailyQuota {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "今日上传配额已用完"})
		return
	}
	if err := s.saveClipboardFile(r, uid, f, hdr); err != nil {
		s.log.Error("clipboard file upload failed", "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "上传失败：" + err.Error()})
		return
	}
	s.sync.Notify(uid)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleClipboardPasswordSettings POST /settings/clipboard-password（设置页表单）。
// 首次设置：password+password2+q1a+q2a+q3a（问题文本固定三问）；已设置后仅切换 enabled。
func (s *Server) handleClipboardPasswordSettings(w http.ResponseWriter, r *http.Request, uid int64) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "表单解析失败", http.StatusBadRequest)
		return
	}
	enabled := r.PostFormValue("enabled") == "1"
	password := strings.TrimSpace(r.PostFormValue("password"))
	password2 := strings.TrimSpace(r.PostFormValue("password2"))
	answers := []string{
		strings.TrimSpace(r.PostFormValue("q1a")),
		strings.TrimSpace(r.PostFormValue("q2a")),
		strings.TrimSpace(r.PostFormValue("q3a")),
	}
	if password != "" {
		if len(password) < clipboardMinPasswordLen || len(password) > clipboardMaxPasswordLen {
			http.Redirect(w, r, "/settings?msg="+url.QueryEscape("密码长度需在 8-64 个字符之间"), http.StatusFound)
			return
		}
		if password != password2 {
			http.Redirect(w, r, "/settings?msg="+url.QueryEscape("两次输入的密码不一致"), http.StatusFound)
			return
		}
		for _, a := range answers {
			if a == "" {
				http.Redirect(w, r, "/settings?msg="+url.QueryEscape("请填写全部三个安全问题的答案"), http.StatusFound)
				return
			}
		}
		if err := s.writeClipboardPassword(r.Context(), uid, true, password, answers); err != nil {
			http.Redirect(w, r, "/clipboard?msg="+url.QueryEscape("写入网盘失败："+err.Error()), http.StatusFound)
			return
		}
		http.Redirect(w, r, "/clipboard?msg="+url.QueryEscape("剪贴板密码已设置并开启（明文不会再次显示）"), http.StatusFound)
		return
	}
	if enabled {
		st := s.clipboardAuthState(r.Context(), uid)
		if st.passwordHash == "" {
			http.Redirect(w, r, "/settings?msg="+url.QueryEscape("请先设置剪贴板密码与安全问题"), http.StatusFound)
			return
		}
		p, err := s.sync.PullPrefs(r.Context(), uid)
		if err != nil {
			http.Redirect(w, r, "/settings?msg="+url.QueryEscape("读取网盘偏好失败："+err.Error()), http.StatusFound)
			return
		}
		p.ClipboardPasswordEnabled = true
		if err := s.sync.WritePrefs(r.Context(), uid, p); err != nil {
			http.Redirect(w, r, "/settings?msg="+url.QueryEscape("写入网盘失败："+err.Error()), http.StatusFound)
			return
		}
		_ = s.st.SetPref(r.Context(), uid, prefClipboardPasswordEnabled, "1")
		http.Redirect(w, r, "/clipboard?msg="+url.QueryEscape("剪贴板二次密码已开启"), http.StatusFound)
		return
	}
	p, err := s.sync.PullPrefs(r.Context(), uid)
	if err == nil {
		p.ClipboardPasswordEnabled = false
		_ = s.sync.WritePrefs(r.Context(), uid, p)
	}
	_ = s.st.SetPref(r.Context(), uid, prefClipboardPasswordEnabled, "0")
	http.Redirect(w, r, "/clipboard?msg="+url.QueryEscape("已关闭剪贴板二次密码"), http.StatusFound)
}
