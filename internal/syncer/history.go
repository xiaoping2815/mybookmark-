package syncer

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Prefs 是网盘 prefs.json 的结构：同步开关、保留策略、设备清单。
// 权威副本在用户网盘，服务端只做缓存；设备游标属技术状态，单独存索引库。
type Prefs struct {
	Version       int          "json:\"version\""
	UpdatedAt     int64        "json:\"updated_at\""
	HistorySync   bool         "json:\"history_sync\""
	RetentionDays int          "json:\"history_retention_days\""
	Devices       []DeviceInfo "json:\"devices,omitempty\""

	// 剪贴板二次密码（哈希串，明文不落网盘）：
	// ClipboardPassword 为 PBKDF2 哈希串；ClipboardAnswers 与 ClipboardQuestions 一一对应，
	// 每个答案各自独立 PBKDF2 哈希；开关 ClipboardPasswordEnabled 默认 false。
	ClipboardPasswordEnabled bool     "json:\"clipboard_password_enabled\""
	ClipboardPassword        string   "json:\"clipboard_password\""
	ClipboardQuestions       []string "json:\"clipboard_questions,omitempty\""
	ClipboardAnswers         []string "json:\"clipboard_answers,omitempty\""
}

// DeviceInfo 是 prefs.json 中记录的设备条目（供用户在多端列表里辨认）。
type DeviceInfo struct {
	ID       string "json:\"id\""
	Name     string "json:\"name\""
	Platform string "json:\"platform\""
	LastSeen int64  "json:\"last_seen\""
}

// HistoryRec 是从网盘 JSONL 读出的一条历史。
type HistoryRec struct {
	URL       string
	Title     string
	VisitTime int64
	Source    string
}

// PrefsPath 返回该用户 prefs.json 的网盘路径。
func (e *Engine) PrefsPath(ctx context.Context, userID int64) (string, error) {
	root, _, _, _, _, _, err := e.Paths(ctx, userID)
	if err != nil {
		return "", err
	}
	return root + "/prefs.json", nil
}

// PullPrefs 读取网盘 prefs.json；不存在时返回默认值（历史同步默认关闭）。
func (e *Engine) PullPrefs(ctx context.Context, userID int64) (*Prefs, error) {
	token, err := e.tokens.AccessToken(ctx, userID)
	if err != nil {
		return nil, err
	}
	p, err := e.PrefsPath(ctx, userID)
	if err != nil {
		return nil, err
	}
	raw, err := e.pan.ReadAll(ctx, token, p)
	if err != nil {
		// 文件缺失视为「从未开启」，返回默认值而不是报错
		return &Prefs{Version: 1, HistorySync: false, RetentionDays: 90}, nil
	}
	var out Prefs
	if err := json.Unmarshal(raw, &out); err != nil {
		return &Prefs{Version: 1, HistorySync: false, RetentionDays: 90}, nil
	}
	if out.RetentionDays <= 0 {
		out.RetentionDays = 90
	}
	return &out, nil
}

// WritePrefs 把偏好写回网盘（权威存储）。
func (e *Engine) WritePrefs(ctx context.Context, userID int64, p *Prefs) error {
	token, err := e.tokens.AccessToken(ctx, userID)
	if err != nil {
		return err
	}
	path, err := e.PrefsPath(ctx, userID)
	if err != nil {
		return err
	}
	p.Version = 1
	p.UpdatedAt = time.Now().Unix()
	return e.writeJSON(ctx, token, path, p)
}

// PullHistory 从网盘 history/ 目录读取历史，返回 visit_time > sinceUnix 的条目。
// 按月文件倒序读取，读够 limit 条即停止，避免把全部历史拉进内存。
func (e *Engine) PullHistory(ctx context.Context, userID int64, sinceUnix int64, limit int) ([]HistoryRec, error) {
	token, err := e.tokens.AccessToken(ctx, userID)
	if err != nil {
		return nil, err
	}
	_, _, _, _, histDir, _, err := e.Paths(ctx, userID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 5000 {
		limit = 2000
	}
	files, err := e.pan.ListDir(ctx, token, histDir)
	if err != nil {
		// 目录还没建（从未上传过历史）→ 空结果
		return nil, nil
	}
	type monthFile struct {
		month string
		name  string
	}
	var months []monthFile
	for _, f := range files {
		if f.IsDir || !strings.HasSuffix(f.Name, ".jsonl") {
			continue
		}
		months = append(months, monthFile{month: strings.TrimSuffix(f.Name, ".jsonl"), name: f.Name})
	}
	// 新的月份优先（文件名 YYYY-MM 可直接字典序倒排）
	sort.Slice(months, func(i, j int) bool { return months[i].month > months[j].month })
	var out []HistoryRec
	for _, mf := range months {
		raw, err := e.pan.ReadAll(ctx, token, histDir+"/"+mf.name)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var row struct {
				URL       string "json:\"url\""
				Title     string "json:\"title\""
				VisitTime int64  "json:\"visit_time\""
				Source    string "json:\"source\""
			}
			if err := json.Unmarshal([]byte(line), &row); err != nil || row.URL == "" {
				continue
			}
			if row.VisitTime <= sinceUnix {
				continue
			}
			out = append(out, HistoryRec{URL: row.URL, Title: row.Title, VisitTime: row.VisitTime, Source: row.Source})
			if len(out) >= limit {
				return out, nil
			}
		}
	}
	return out, nil
}

// PurgeHistoryBefore 从网盘历史的月文件中删除 visit_time < cutoff 的条目（保留最近），
// 返回删除条数。空文件会被直接删掉，避免留下空壳。
func (e *Engine) PurgeHistoryBefore(ctx context.Context, userID int64, cutoff int64) (int, error) {
	token, err := e.tokens.AccessToken(ctx, userID)
	if err != nil {
		return 0, err
	}
	_, _, _, _, histDir, _, err := e.Paths(ctx, userID)
	if err != nil {
		return 0, err
	}
	files, err := e.pan.ListDir(ctx, token, histDir)
	if err != nil {
		return 0, nil
	}
	removed := 0
	for _, f := range files {
		if f.IsDir || !strings.HasSuffix(f.Name, ".jsonl") {
			continue
		}
		path := histDir + "/" + f.Name
		raw, err := e.pan.ReadAll(ctx, token, path)
		if err != nil {
			continue
		}
		var kept strings.Builder
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var row struct {
				VisitTime int64 "json:\"visit_time\""
			}
			if json.Unmarshal([]byte(line), &row) == nil && row.VisitTime < cutoff {
				removed++
				continue
			}
			kept.WriteString(line)
			kept.WriteByte(10)
		}
		if kept.Len() == 0 {
			if err := e.pan.Delete(ctx, token, path); err != nil {
				return removed, fmt.Errorf("删除空月文件: %w", err)
			}
			continue
		}
		if err := e.pan.WriteAll(ctx, token, path, []byte(kept.String())); err != nil {
			return removed, fmt.Errorf("重写月文件: %w", err)
		}
	}
	return removed, nil
}
