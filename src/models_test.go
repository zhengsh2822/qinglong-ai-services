package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// OpenAI 兼容端点：首次 /models 404 时自动兜底 /v1/models，并完成去重排序。
func TestFetchOpenAIModelsFallsBackToV1(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/models", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test" {
			t.Errorf("unexpected auth header: %q", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []any{
				map[string]any{"id": "Qwen-Plus"},
				map[string]any{"id": "deepseek-chat", "owned_by": "deepseek"},
				map[string]any{"id": "Qwen-Plus", "owned_by": "dup"},
				"glm-4",
			},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	models, err := fetchLLMModels(srv.URL, "sk-test", "openai_chat")
	if err != nil {
		t.Fatalf("fetch failed: %v", err)
	}
	want := []string{"deepseek-chat", "glm-4", "Qwen-Plus"}
	if len(models) != len(want) {
		t.Fatalf("want %d models, got %+v", len(want), models)
	}
	for i, id := range want {
		if models[i].ID != id {
			t.Fatalf("model[%d] = %q, want %q", i, models[i].ID, id)
		}
	}
	if models[0].Owner != "deepseek" {
		t.Fatalf("owner lost: %+v", models[0])
	}
}

// Anthropic：/v1/models 分页，has_more + last_id 翻页后合并。
func TestFetchAnthropicModelsPagination(t *testing.T) {
	pages := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if got := r.Header.Get("x-api-key"); got != "sk-ant" {
			t.Errorf("unexpected api key: %q", got)
		}
		if got := r.Header.Get("anthropic-version"); got != "2023-06-01" {
			t.Errorf("unexpected version: %q", got)
		}
		pages++
		switch r.URL.Query().Get("after_id") {
		case "":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data":     []any{map[string]any{"id": "claude-b", "display_name": "Claude B"}},
				"has_more": true,
				"last_id":  "claude-b",
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data":     []any{map[string]any{"id": "claude-a"}},
				"has_more": false,
			})
		}
	}))
	defer srv.Close()

	models, err := fetchLLMModels(srv.URL, "sk-ant", "anthropic")
	if err != nil {
		t.Fatalf("fetch failed: %v", err)
	}
	if pages != 2 {
		t.Fatalf("want 2 pages, got %d", pages)
	}
	if len(models) != 2 || models[0].ID != "claude-a" || models[1].ID != "claude-b" {
		t.Fatalf("unexpected models: %+v", models)
	}
	if models[1].Owner != "Claude B" {
		t.Fatalf("display_name lost: %+v", models[1])
	}
}

// 鉴权失败要把服务商错误原文带回页面，不能被「换路径重试」吞掉。
func TestFetchModelsReportsAuthError(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
	}))
	defer srv.Close()

	_, err := fetchLLMModels(srv.URL, "bad-key", "openai_chat")
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "invalid api key") {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls != 1 {
		t.Fatalf("401 should not retry other paths, got %d calls", calls)
	}
}

// 中转站直接返回数组 / data.models 嵌套时也要能解析。
func TestParseModelsShapes(t *testing.T) {
	cases := []struct {
		name string
		body string
		want []string
	}{
		{"array", `["a","b"]`, []string{"a", "b"}},
		{"ollama", `{"models":[{"name":"llama3"},{"model":"qwen2"}]}`, []string{"llama3", "qwen2"}},
		{"nested", `{"data":{"models":[{"id":"x"}]}}`, []string{"x"}},
		{"empty", `{"data":[]}`, nil},
	}
	for _, c := range cases {
		models, err := parseModels([]byte(c.body))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if len(models) != len(c.want) {
			t.Fatalf("%s: got %+v", c.name, models)
		}
		for i, id := range c.want {
			if models[i].ID != id {
				t.Fatalf("%s: model[%d] = %q, want %q", c.name, i, models[i].ID, id)
			}
		}
	}
}

func TestNormalizeModelBase(t *testing.T) {
	cases := map[string]string{
		"api.deepseek.com/v1/":        "https://api.deepseek.com/v1",
		" http://127.0.0.1:11434/v1 ": "http://127.0.0.1:11434/v1",
		"":                            "",
	}
	for in, want := range cases {
		if got := normalizeModelBase(in); got != want {
			t.Fatalf("normalizeModelBase(%q) = %q, want %q", in, got, want)
		}
	}
}
