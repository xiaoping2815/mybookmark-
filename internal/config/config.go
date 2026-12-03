// Package config 加载 YAML 配置并应用环境变量覆盖与默认值。
package config

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

type Baidu struct {
	AppID     string `yaml:"app_id"`
	AppKey    string `yaml:"app_key"`
	SecretKey string `yaml:"secret_key"`
	SignKey   string `yaml:"sign_key"`
}

type Server struct {
	Listen         string `yaml:"listen"`
	BaseURL        string `yaml:"base_url"`
	RedirectURI    string `yaml:"redirect_uri"`
	InsecureCookie bool   `yaml:"insecure_cookie"`
}

type Data struct {
	Dir             string `yaml:"dir"`
	TokenEncKey     string `yaml:"token_enc_key"`
	ClipboardEncKey string `yaml:"clipboard_enc_key"` // 剪贴板敏感字段独立密钥（64 hex）
}

type Sync struct {
	DebounceSeconds          int `yaml:"debounce_seconds"`
	ClipboardDebounceSeconds int `yaml:"clipboard_debounce_seconds"`
	PullIntervalMinutes      int `yaml:"pull_interval_minutes"`
}

type Upload struct {
	MaxBytes      int64 `yaml:"max_bytes"`
	DailyQuota    int   `yaml:"daily_quota"`
	MaxConcurrent int   `yaml:"max_concurrent"`
}

type HistoryCfg struct {
	RetentionMonths int `yaml:"retention_months"`
}

type Auth struct {
	AllowlistOnly bool     `yaml:"allowlist_only"`
	AllowlistUKs  []string `yaml:"allowlist_uks"`
}

type Config struct {
	Baidu   Baidu      `yaml:"baidu"`
	Server  Server     `yaml:"server"`
	Data    Data       `yaml:"data"`
	Sync    Sync       `yaml:"sync"`
	Upload  Upload     `yaml:"upload"`
	History HistoryCfg `yaml:"history"`
	Auth    Auth       `yaml:"auth"`
	LLM     LLM        `yaml:"llm"`
}

// LLM 摘要配置（OpenAI 兼容 chat/completions）。enabled=false 时完全不初始化，
// 元数据抓取失败/缺失时不用 LLM，行为与旧版一致。
type LLM struct {
	Enabled bool   `yaml:"enabled"`
	BaseURL string `yaml:"base_url"` // 例如 https://api.example.com/v1
	APIKey  string `yaml:"api_key"`  // 可空（本地 vLLM 等无需鉴权）
	Model   string `yaml:"model"`    // 例如 gpt-4o-mini / deepseek-chat
	Timeout int    `yaml:"timeout_seconds"`
}

// Load 读取配置文件；文件不存在时仅使用默认值与环境变量（便于容器内测试）。
func Load(path string) (*Config, error) {
	cfg := &Config{}
	if path != "" {
		b, err := os.ReadFile(path)
		switch {
		case err == nil:
			if err := yaml.Unmarshal(b, cfg); err != nil {
				return nil, fmt.Errorf("parse config %s: %w", path, err)
			}
		case os.IsNotExist(err):
			// 忽略：靠环境变量与默认值
		default:
			return nil, fmt.Errorf("read config %s: %w", path, err)
		}
	}
	applyEnv(cfg)
	applyDefaults(cfg)
	if err := validate(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

func applyEnv(c *Config) {
	set := func(dst *string, key string) {
		if v := os.Getenv(key); v != "" {
			*dst = v
		}
	}
	set(&c.Baidu.AppKey, "BAIDU_APP_KEY")
	set(&c.Baidu.SecretKey, "BAIDU_SECRET_KEY")
	set(&c.Server.Listen, "LISTEN_ADDR")
	set(&c.Server.BaseURL, "APP_BASE_URL")
	set(&c.Server.RedirectURI, "APP_REDIRECT_URI")
	set(&c.Data.Dir, "DATA_DIR")
	set(&c.Data.TokenEncKey, "TOKEN_ENC_KEY")
	set(&c.Data.ClipboardEncKey, "CLIPBOARD_ENC_KEY")
	set(&c.LLM.BaseURL, "LLM_BASE_URL")
	set(&c.LLM.APIKey, "LLM_API_KEY")
	set(&c.LLM.Model, "LLM_MODEL")
}

func applyDefaults(c *Config) {
	if c.Server.Listen == "" {
		c.Server.Listen = "127.0.0.1:8080"
	}
	if c.Server.RedirectURI == "" && c.Server.BaseURL != "" {
		c.Server.RedirectURI = strings.TrimRight(c.Server.BaseURL, "/") + "/oauth/callback"
	}
	if c.Data.Dir == "" {
		c.Data.Dir = "./data"
	}
	if c.LLM.Timeout <= 0 {
		c.LLM.Timeout = 30
	}
	if c.Sync.DebounceSeconds <= 0 {
		c.Sync.DebounceSeconds = 1
	}
	if c.Sync.ClipboardDebounceSeconds <= 0 {
		c.Sync.ClipboardDebounceSeconds = 2
	}
	if c.Sync.PullIntervalMinutes <= 0 {
		c.Sync.PullIntervalMinutes = 60
	}
	if c.Upload.MaxBytes <= 0 {
		c.Upload.MaxBytes = 1 << 30 // 1GB
	}
	if c.Upload.DailyQuota <= 0 {
		c.Upload.DailyQuota = 20
	}
	if c.Upload.MaxConcurrent <= 0 {
		c.Upload.MaxConcurrent = 8
	}
	if c.History.RetentionMonths == 0 {
		c.History.RetentionMonths = 24
	}
}

func validate(c *Config) error {
	if c.Baidu.AppKey == "" || c.Baidu.SecretKey == "" {
		return fmt.Errorf("baidu.app_key / baidu.secret_key 不能为空（或设置 BAIDU_APP_KEY / BAIDU_SECRET_KEY）")
	}
	if len(c.Data.TokenEncKey) != 64 {
		return fmt.Errorf("data.token_enc_key 必须是 64 位 hex（openssl rand -hex 32）")
	}
	if _, err := DecryptKey(c.Data.TokenEncKey); err != nil {
		return err
	}
	// 剪贴板密钥与 token 密钥独立：缺失或非法时启动即失败，绝不静默降级为明文存储
	if len(c.Data.ClipboardEncKey) != 64 {
		return fmt.Errorf("data.clipboard_enc_key 必须是 64 位 hex（openssl rand -hex 32）")
	}
	if _, err := DecryptKey(c.Data.ClipboardEncKey); err != nil {
		return fmt.Errorf("data.clipboard_enc_key: %w", err)
	}
	if c.Server.BaseURL == "" {
		return fmt.Errorf("server.base_url 不能为空")
	}
	return nil
}
