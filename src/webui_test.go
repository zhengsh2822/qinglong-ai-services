package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestMergeConfigMapPreservesUnknownFields(t *testing.T) {
	base := map[string]any{
		"listen": "0.0.0.0:18790",
		"skill":  map[string]any{"enabled": true, "path": "/opt/openapi.md"},
		"llm":    map[string]any{"baseUrl": "https://a/v1", "protocol": "anthropic"},
	}
	patch := map[string]any{
		"llm":       map[string]any{"baseUrl": "https://b/v1"},
		"maxRounds": float64(3),
	}
	out := mergeConfigMap(base, patch)

	llm, _ := out["llm"].(map[string]any)
	if llm["baseUrl"] != "https://b/v1" {
		t.Fatalf("patch 未覆盖 llm.baseUrl：%v", llm)
	}
	if llm["protocol"] != "anthropic" {
		t.Fatalf("页面没提交的子字段被丢了：%v", llm)
	}
	if _, ok := out["skill"]; !ok {
		t.Fatalf("页面不编辑的 skill 段被丢了")
	}
	if out["maxRounds"] != float64(3) {
		t.Fatalf("maxRounds 未更新：%v", out["maxRounds"])
	}
}

func TestTailFileKeepsLastLines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stdout.log")
	var sb strings.Builder
	for i := 1; i <= 200; i++ {
		sb.WriteString("line-")
		sb.WriteString(strconv.Itoa(i))
		sb.WriteString("\n")
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := tailFile(path, 3)
	if err != nil {
		t.Fatalf("tailFile 失败：%v", err)
	}
	want := "line-198\nline-199\nline-200"
	if got != want {
		t.Fatalf("tail 结果不对，want %q got %q", want, got)
	}

	empty := filepath.Join(dir, "empty.log")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := tailFile(empty, 5); err != nil || got != "" {
		t.Fatalf("空文件应返回空串，got %q err %v", got, err)
	}
}

func TestWebUIAuthToken(t *testing.T) {
	cfg := &Config{AuthToken: "global", WebUI: WebUIConfig{Token: "admin"}}
	srv := newWebUIServer(cfg, "", "", "", "", "test")
	h := srv.handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无令牌应 401，got %d", rec.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.Header.Set("Authorization", "Bearer global")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("webui.token 配了之后不该认全局令牌，got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.Header.Set("X-Admin-Token", "admin")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("正确令牌应 200，got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"mode":"server"`) {
		t.Fatalf("status 缺 mode 字段：%s", rec.Body.String())
	}
}

func TestWebUINoTokenOnlyLoopback(t *testing.T) {
	srv := newWebUIServer(&Config{}, "", "", "", "", "test")
	h := srv.handler()

	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.RemoteAddr = "196.1.2.3:5555"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("未配令牌时外部地址应 403，got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.RemoteAddr = "127.0.0.1:5555"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("本机访问应 200，got %d", rec.Code)
	}
}

func TestPublicBaseHeuristics(t *testing.T) {
	cfg := &Config{Listen: "0.0.0.0:18790"}
	srv := newWebUIServer(cfg, "", "", "", "", "test")

	// 直连管理端口：Host 带端口 → 换成主服务端口
	req := httptest.NewRequest(http.MethodGet, "http://1.2.3.4:18791/api/status", nil)
	if got := srv.publicBase(req); got != "http://1.2.3.4:18790" {
		t.Fatalf("直连推导错误：%s", got)
	}

	// 反代：Host 无端口 → 保持 scheme://host
	req = httptest.NewRequest(http.MethodGet, "https://ai.example.com/api/status", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	if got := srv.publicBase(req); got != "https://ai.example.com" {
		t.Fatalf("反代推导错误：%s", got)
	}

	// 配了 publicUrl 就完全听它的
	cfg.WebUI.PublicURL = "https://ai.example.com/qas/"
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18791/api/status", nil)
	if got := srv.publicBase(req); got != "https://ai.example.com/qas" {
		t.Fatalf("publicUrl 未生效：%s", got)
	}
}

// /api/llm/models：页面只传 baseUrl 时，apiKey / protocol 回落到已保存配置。
func TestHandleLLMModelsFallbackToSavedConfig(t *testing.T) {
	var gotKey string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("x-api-key")
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-a"}],"has_more":false}`))
	}))
	defer upstream.Close()

	cfg := &Config{LLM: LLMConfig{
		BaseURL: upstream.URL, APIKey: "sk-saved", Protocol: "anthropic",
	}}
	srv := newWebUIServer(cfg, "", "", "", "", "test")
	h := srv.handler()

	req := httptest.NewRequest(http.MethodPost, "/api/llm/models",
		strings.NewReader(`{"baseUrl":"`+upstream.URL+`"}`))
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，got %d body=%s", rec.Code, rec.Body.String())
	}
	if gotKey != "sk-saved" {
		t.Fatalf("apiKey 未回落到配置，got %q", gotKey)
	}
	if !strings.Contains(rec.Body.String(), `"claude-a"`) {
		t.Fatalf("响应缺模型：%s", rec.Body.String())
	}

	// 非 POST 直接拒绝，避免把密钥塞进 URL 查询串
	req = httptest.NewRequest(http.MethodGet, "/api/llm/models", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET 应 405，got %d", rec.Code)
	}
}

func TestWebUIQingLongTest(t *testing.T) {
	const sec = "top_secret_client_value_998877"
	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/open/auth/token" &&
			r.URL.Query().Get("client_id") == "cid_1" &&
			r.URL.Query().Get("client_secret") == sec {
			_, _ = w.Write([]byte(`{"code":200,"data":{"token":"real_app_token_never_echo"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":401,"message":"invalid client"}`))
	}))
	defer panel.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(cfgPath, []byte(`{"qinglong":{"baseUrl":"`+panel.URL+`","clientId":"cid_1","clientSecret":"`+sec+`"}}`), 0o600)
	cfg := &Config{AuthToken: "adm_tok"}
	cfg.WebUI.Token = ""
	srv := newWebUIServer(cfg, cfgPath, "", "", "", "test")
	h := srv.handler()

	// 1) 传掩码 secret → 应回落磁盘原值并成功，且响应不含 token/secret 明文
	req := httptest.NewRequest(http.MethodPost, "/api/qinglong/test", strings.NewReader(`{"clientSecret":"****9877"}`))
	req.Header.Set("Authorization", "Bearer adm_tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("掩码测试应成功：code=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "real_app_token_never_echo") || strings.Contains(rec.Body.String(), sec) {
		t.Fatalf("测试接口泄露了敏感信息：%s", rec.Body.String())
	}

	// 2) 传错误 secret → 400 且不含 secret 明文
	req2 := httptest.NewRequest(http.MethodPost, "/api/qinglong/test", strings.NewReader(`{"clientId":"cid_1","clientSecret":"wrong_secret_value_123"}`))
	req2.Header.Set("Authorization", "Bearer adm_tok")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusBadGateway {
		t.Fatalf("错误 secret 应 502/失败，got %d body=%s", rec2.Code, rec2.Body.String())
	}
	if strings.Contains(rec2.Body.String(), "wrong_secret_value_123") || strings.Contains(rec2.Body.String(), sec) {
		t.Fatalf("错误响应泄露了 secret：%s", rec2.Body.String())
	}

	// 3) 未带管理 token → 401
	req3 := httptest.NewRequest(http.MethodPost, "/api/qinglong/test", nil)
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusUnauthorized {
		t.Fatalf("未鉴权应 401，got %d", rec3.Code)
	}
}
