package summarizer

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gitee.com/e7e7e7/mybookmark/internal/config"
)

func newFakeLLM(t *testing.T, title, desc string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.NotFound(w, r)
			return
		}
		content := fmt.Sprintf(`{"title":"%s","description":"%s"}`, title, desc)
		resp := map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": content}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	}))
}

func TestNewDisabled(t *testing.T) {
	c, err := New(config.LLM{Enabled: false})
	if err != nil || c != nil {
		t.Fatalf("disabled 应返回 nil，got %v err %v", c, err)
	}
}

func TestNewRequiresURLAndModel(t *testing.T) {
	if _, err := New(config.LLM{Enabled: true}); err == nil {
		t.Fatal("缺 base_url/model 应报错")
	}
}

func TestSummarizeParsesJSON(t *testing.T) {
	srv := newFakeLLM(t, "页面标题", "这是内容概述")
	defer srv.Close()
	c, err := New(config.LLM{Enabled: true, BaseURL: srv.URL, Model: "test-model"})
	if err != nil {
		t.Fatal(err)
	}
	title, desc, err := c.Summarize(context.Background(), "正文内容…")
	if err != nil {
		t.Fatalf("Summarize 失败: %v", err)
	}
	if title != "页面标题" || desc != "这是内容概述" {
		t.Fatalf("解析错误: %q %q", title, desc)
	}
}

func TestEnrichURLLLMFallback(t *testing.T) {
	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><head><title></title></head><body><p>这是页面正文内容</p></body></html>"))
	}))
	defer pageSrv.Close()
	llmSrv := newFakeLLM(t, "生成标题", "生成概述")
	defer llmSrv.Close()
	c, _ := New(config.LLM{Enabled: true, BaseURL: llmSrv.URL, Model: "m"})
	c.http = llmSrv.Client()
	title, desc, err := c.EnrichURL(context.Background(), pageSrv.URL)
	if err != nil {
		t.Fatalf("EnrichURL 失败: %v", err)
	}
	if title != "生成标题" || desc != "生成概述" {
		t.Fatalf("LLM 回填错误: %q %q", title, desc)
	}
}

func TestEnrichURLUsesOgWhenPresent(t *testing.T) {
	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html><head><meta property=\"og:title\" content=\"OG标题\"><meta property=\"og:description\" content=\"OG描述\"></head></html>"))
	}))
	defer pageSrv.Close()
	llmCalled := false
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		llmCalled = true
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{}})
	}))
	defer llmSrv.Close()
	c, _ := New(config.LLM{Enabled: true, BaseURL: llmSrv.URL, Model: "m"})
	c.http = llmSrv.Client()
	title, desc, err := c.EnrichURL(context.Background(), pageSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if llmCalled {
		t.Fatal("有 og meta 时不应调用 LLM")
	}
	if title != "OG标题" || desc != "OG描述" {
		t.Fatalf("应直接用 og: %q %q", title, desc)
	}
}

func TestSummarizeRejectsBadJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{
			{"message": map[string]string{"content": "不是JSON"}},
		}})
	}))
	defer srv.Close()
	c, _ := New(config.LLM{Enabled: true, BaseURL: srv.URL, Model: "m"})
	if _, _, err := c.Summarize(context.Background(), "正文"); err == nil {
		t.Fatal("坏 JSON 应报错")
	}
}
