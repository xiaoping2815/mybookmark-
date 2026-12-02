// Command bookmarkd 是书签服务的入口：Web + API + 同步引擎。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"gitee.com/e7e7e7/mybookmark/internal/auth"
	"gitee.com/e7e7e7/mybookmark/internal/config"
	"gitee.com/e7e7e7/mybookmark/internal/pan"
	"gitee.com/e7e7e7/mybookmark/internal/store"
	"gitee.com/e7e7e7/mybookmark/internal/syncer"
	"gitee.com/e7e7e7/mybookmark/internal/web"
)

var version = "dev"

func main() {
	var (
		cfgPath     = flag.String("config", "configs/config.yaml", "配置文件路径")
		healthcheck = flag.Bool("healthcheck", false, "容器健康检查：探测本地 /api/v1/health")
		showVersion = flag.Bool("version", false, "打印版本号")
	)
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		return
	}
	if *healthcheck {
		os.Exit(healthcheckProbe())
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)
	if err := run(*cfgPath, logger); err != nil {
		logger.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(cfgPath string, logger *slog.Logger) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.Data.Dir, 0o700); err != nil {
		return fmt.Errorf("创建数据目录: %w", err)
	}

	dbPath := filepath.Join(cfg.Data.Dir, "bookmark.db")
	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	key, err := config.DecryptKey(cfg.Data.TokenEncKey)
	if err != nil {
		return err
	}
	cipher, err := config.NewCipher(key)
	if err != nil {
		return err
	}

	// 剪贴板敏感字段用独立密钥（与 token 密钥互不轮换）；config.Load 已 fail-fast 校验
	cbKey, err := config.DecryptKey(cfg.Data.ClipboardEncKey)
	if err != nil {
		return err
	}
	cbCipher, err := config.NewCipher(cbKey)
	if err != nil {
		return err
	}
	st.SetClipboardCipher(cbCipher)

	panClient := pan.New(cfg.Baidu.AppKey, cfg.Baidu.SecretKey)
	authSvc := auth.New(st, cipher, panClient, cfg)

	engine := syncer.New(st, panClient, authSvc,
		time.Duration(cfg.Sync.DebounceSeconds)*time.Second,
		time.Duration(cfg.Sync.PullIntervalMinutes)*time.Minute,
		logger)

	srv, err := web.New(cfg, st, authSvc, engine, panClient, logger)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go engine.Start(ctx)
	go janitor(ctx, st, cfg, logger)

	httpSrv := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           srv.Router(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute,
		WriteTimeout:      30 * time.Minute, // 1GB 上传/下载在普通网盘账号上可能很久
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("bookmarkd listening", "addr", cfg.Server.Listen, "base_url", cfg.Server.BaseURL, "version", version)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		logger.Info("shutting down")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return httpSrv.Shutdown(shutdownCtx)
}

// janitor 周期性清理会话、陈旧上传与超期历史。
func janitor(ctx context.Context, st *store.Store, cfg *config.Config, logger *slog.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := st.PurgeExpiredSessions(ctx); err != nil {
				logger.Warn("清理会话失败", "err", err)
			}
			if err := st.CleanupUploads(ctx); err != nil {
				logger.Warn("清理上传记录失败", "err", err)
			}
			if cfg.History.RetentionMonths > 0 {
				cutoff := time.Now().AddDate(0, -cfg.History.RetentionMonths, 0).Unix()
				users, err := st.AllUserIDs(ctx)
				if err == nil {
					for _, uid := range users {
						if err := st.PruneHistory(ctx, uid, cutoff); err != nil {
							logger.Warn("清理历史失败", "user", uid, "err", err)
						}
					}
				}
			}
			// 清理本地分片临时目录（对应记录已删除的）
			dir := filepath.Join(cfg.Data.Dir, "tmp")
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, e := range entries {
				info, err := e.Info()
				if err != nil {
					continue
				}
				if time.Since(info.ModTime()) > 24*time.Hour {
					_ = os.RemoveAll(filepath.Join(dir, e.Name()))
				}
			}
		}
	}
}

func healthcheckProbe() int {
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	if _, port, ok := splitHostPort(addr); ok {
		addr = "127.0.0.1:" + port
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + addr + "/api/v1/health")
	if err != nil {
		fmt.Fprintln(os.Stderr, "healthcheck failed:", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "healthcheck status:", resp.StatusCode)
		return 1
	}
	return 0
}

func splitHostPort(addr string) (string, string, bool) {
	// 避免引入 net.SplitHostPort 的额外分支
	for i := len(addr) - 1; i >= 0; i-- {
		if addr[i] == ':' {
			return addr[:i], addr[i+1:], true
		}
	}
	return "", "", false
}
