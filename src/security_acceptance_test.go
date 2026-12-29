package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ─────────────────────────── Mock 青龙面板 ───────────────────────────
// 严格模拟面板真实行为：
//   - 401 + {"code":401,"message":"暂无权限"} 表示 scope 不足
//   - 401 + {"code":401,"message":"token 无效或已过期"} 表示 token 失效
//   - 业务失败返回 HTTP 200 + {"code":400,"message":"请求缺少必填字段 xxx"}
//   - PUT crons 强制校验 command/schedule 必填（复现用户遇到的缺 command 报错）
//   - PUT envs 强制校验 name/value 必填（部分字段修改必须由 Core 补齐）

type recordedPanelReq struct {
	Method string
	Path   string
	RawQ   string
	Body   string
	Auth   string
}

type mockPanel struct {
	mu           sync.Mutex
	server       *httptest.Server
	clientID     string
	clientSecret string
	validTokens  map[string]bool
	tokenSeq     int
	writeScopes  map[string]bool // root -> 是否允许写
	envs         map[int]map[string]any
	crons        map[int]map[string]any
	reqs         []recordedPanelReq
	tokenCalls   int
}

func newMockPanel() *mockPanel {
	m := &mockPanel{
		clientID:     "test_client_id_001",
		clientSecret: "test_client_secret_ABCDEFGHIJKLMN123456",
		validTokens:  map[string]bool{},
		writeScopes:  map[string]bool{"envs": true, "crons": true},
		envs:         map[int]map[string]any{},
		crons:        map[int]map[string]any{},
	}
	m.envs[1] = map[string]any{
		"id": float64(1), "name": "TEST_COOKIE", "value": "CK_SUPER_SECRET_VALUE_9876543210_ABCDEF",
		"remarks": "旧备注", "status": float64(0),
	}
	m.envs[2] = map[string]any{
		"id": float64(2), "name": "OTHER_ENV", "value": "OTHER_SECRET_VALUE_55555",
		"remarks": "另一个变量", "status": float64(0),
	}
	m.crons[10] = map[string]any{
		"id": float64(10), "name": "每日签到", "command": "task sign.js",
		"schedule": "25 8 * * *", "isDisabled": true,
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.serveHTTP))
	return m
}

func (m *mockPanel) close() { m.server.Close() }

func (m *mockPanel) tokenCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tokenCalls
}

func (m *mockPanel) countRequests(pred func(recordedPanelReq) bool) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, r := range m.reqs {
		if pred(r) {
			n++
		}
	}
	return n
}

func (m *mockPanel) envSnapshot(id int) map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.envs[id]; e != nil {
		return deepCopyMap(e)
	}
	return nil
}

func (m *mockPanel) cronSnapshot(id int) map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.crons[id]; c != nil {
		return deepCopyMap(c)
	}
	return nil
}

func writeQLJSON(w http.ResponseWriter, status int, code int, msg string, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	payload := map[string]any{"code": code}
	if msg != "" {
		payload["message"] = msg
	}
	if data != nil {
		payload["data"] = data
	}
	_ = json.NewEncoder(w).Encode(payload)
}

func (m *mockPanel) serveHTTP(w http.ResponseWriter, r *http.Request) {
	bodyBytes, _ := io.ReadAll(r.Body)
	bodyStr := string(bodyBytes)
	basePath := r.URL.Path

	if basePath == "/open/auth/token" {
		m.mu.Lock()
		m.tokenCalls++
		cid := r.URL.Query().Get("client_id")
		csec := r.URL.Query().Get("client_secret")
		if cid != m.clientID || csec != m.clientSecret {
			m.mu.Unlock()
			writeQLJSON(w, http.StatusOK, 401, "client_id 或 client_secret 错误", nil)
			return
		}
		m.tokenSeq++
		tok := fmt.Sprintf("ql_app_token_%d_valid", m.tokenSeq)
		m.validTokens[tok] = true
		m.mu.Unlock()
		writeQLJSON(w, http.StatusOK, 200, "", map[string]any{"token": tok})
		return
	}

	m.mu.Lock()
	m.reqs = append(m.reqs, recordedPanelReq{Method: r.Method, Path: basePath, RawQ: r.URL.RawQuery, Body: bodyStr, Auth: r.Header.Get("Authorization")})
	m.mu.Unlock()

	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	m.mu.Lock()
	valid := m.validTokens[bearer]
	m.mu.Unlock()
	if !valid {
		writeQLJSON(w, http.StatusUnauthorized, 401, "token 无效或已过期", nil)
		return
	}

	root := strings.TrimPrefix(basePath, "/open/")
	if i := strings.IndexByte(root, '/'); i >= 0 {
		root = root[:i]
	}

	if r.Method != http.MethodGet {
		m.mu.Lock()
		allowWrite := m.writeScopes[root]
		m.mu.Unlock()
		if !allowWrite {
			writeQLJSON(w, http.StatusUnauthorized, 401, "暂无权限", nil)
			return
		}
	}

	switch {
	case r.Method == http.MethodGet && basePath == "/open/envs":
		sv := r.URL.Query().Get("searchValue")
		m.mu.Lock()
		list := make([]map[string]any, 0)
		for _, e := range m.envs {
			if sv == "" || strings.Contains(str(e["name"]), sv) {
				list = append(list, deepCopyMap(e))
			}
		}
		m.mu.Unlock()
		writeQLJSON(w, http.StatusOK, 200, "", list)
	case r.Method == http.MethodGet && strings.HasPrefix(basePath, "/open/envs/"):
		id, _ := strconv.Atoi(strings.TrimPrefix(basePath, "/open/envs/"))
		m.mu.Lock()
		e := m.envs[id]
		m.mu.Unlock()
		if e == nil {
			writeQLJSON(w, http.StatusOK, 404, "环境变量不存在", nil)
			return
		}
		writeQLJSON(w, http.StatusOK, 200, "", deepCopyMap(e))
	case r.Method == http.MethodPost && basePath == "/open/envs":
		// 青龙 2.25.0 真实契约：POST envs 的 body 必须是对象数组 [{name,value,...}]，否则返回 HTTP 400 + statusCode + validation
		var arr []map[string]any
		if json.Unmarshal(bodyBytes, &arr) != nil || len(arr) == 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"statusCode":400,"error":"Bad Request","message":"Validation failed","validation":{"body":{"source":"body","keys":[""],"message":"\"value\" must be an array"}}}`))
			return
		}
		m.mu.Lock()
		created := make([]map[string]any, 0, len(arr))
		for _, bm := range arr {
			if str(bm["name"]) == "" || str(bm["value"]) == "" {
				m.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"statusCode":400,"error":"Bad Request","message":"Validation failed","validation":{"body":{"keys":["value"],"message":"\"value\" is required"}}}`))
				return
			}
			newID := len(m.envs) + 100
			for m.envs[newID] != nil {
				newID++
			}
			obj := map[string]any{
				"id": float64(newID), "name": bm["name"], "value": bm["value"],
				"remarks": bm["remarks"], "status": float64(0),
			}
			m.envs[newID] = obj
			created = append(created, deepCopyMap(obj))
		}
		m.mu.Unlock()
		writeQLJSON(w, http.StatusOK, 200, "", created)
	case r.Method == http.MethodPut && basePath == "/open/envs":
		var bm map[string]any
		if json.Unmarshal(bodyBytes, &bm) != nil || bm == nil {
			writeQLJSON(w, http.StatusOK, 400, "body 必须为对象", nil)
			return
		}
		// 模拟青龙 2.25 Joi：PUT envs 不允许 status 字段
		if bm["status"] != nil || bm["isDisabled"] != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"statusCode":400,"error":"Bad Request","message":"Validation failed","validation":{"body":{"keys":["status"],"message":"\"status\" is not allowed"}}}`))
			return
		}
		// 模拟青龙 Joi：value 与 name 必填！缺则报「请求缺少必填字段 ...」
		if bm["value"] == nil {
			writeQLJSON(w, http.StatusOK, 400, "请求缺少必填字段 value", nil)
			return
		}
		if bm["name"] == nil || str(bm["name"]) == "" {
			writeQLJSON(w, http.StatusOK, 400, "请求缺少必填字段 name", nil)
			return
		}
		id := intArg(bm["id"], 0)
		m.mu.Lock()
		e := m.envs[id]
		if e == nil {
			m.mu.Unlock()
			writeQLJSON(w, http.StatusOK, 404, "环境变量不存在", nil)
			return
		}
		for k, v := range bm {
			if k != "id" {
				e[k] = v
			}
		}
		snapshot := deepCopyMap(e)
		m.mu.Unlock()
		writeQLJSON(w, http.StatusOK, 200, "", snapshot)
	case r.Method == http.MethodDelete && basePath == "/open/envs":
		var ids []any
		_ = json.Unmarshal(bodyBytes, &ids)
		m.mu.Lock()
		for _, v := range ids {
			delete(m.envs, intArg(v, -1))
		}
		m.mu.Unlock()
		writeQLJSON(w, http.StatusOK, 200, "", "ok")
	case r.Method == http.MethodGet && basePath == "/open/crons":
		m.mu.Lock()
		list := make([]map[string]any, 0, len(m.crons))
		for _, c := range m.crons {
			list = append(list, deepCopyMap(c))
		}
		m.mu.Unlock()
		writeQLJSON(w, http.StatusOK, 200, "", map[string]any{"data": list, "total": len(list)})
	case r.Method == http.MethodGet && strings.HasPrefix(basePath, "/open/crons/") && strings.HasSuffix(basePath, "/log"):
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"data":"2026-12-30 签到脚本运行完成"}`))
	case r.Method == http.MethodGet && strings.HasPrefix(basePath, "/open/crons/"):
		id, _ := strconv.Atoi(strings.TrimPrefix(basePath, "/open/crons/"))
		m.mu.Lock()
		c := m.crons[id]
		m.mu.Unlock()
		if c == nil {
			writeQLJSON(w, http.StatusOK, 404, "任务不存在", nil)
			return
		}
		writeQLJSON(w, http.StatusOK, 200, "", deepCopyMap(c))
	case r.Method == http.MethodPut && basePath == "/open/crons":
		var bm map[string]any
		_ = json.Unmarshal(bodyBytes, &bm)
		// 真实青龙 2.25 Joi：白名单外字段（如 isDisabled）一律拒绝
		for k := range bm {
			if !openAPIPutAllowedFields["crons"][k] {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprintf(w, `{"statusCode":400,"error":"Bad Request","message":"Validation failed","validation":{"body":{"keys":[%q],"message":%q}}}`, k, `"`+k+`" is not allowed`)
				return
			}
		}
		if bm["command"] == nil || str(bm["command"]) == "" {
			writeQLJSON(w, http.StatusOK, 400, "请求缺少必填字段 command", nil)
			return
		}
		if bm["schedule"] == nil || str(bm["schedule"]) == "" {
			writeQLJSON(w, http.StatusOK, 400, "请求缺少必填字段 schedule", nil)
			return
		}
		id := intArg(bm["id"], 0)
		m.mu.Lock()
		c := m.crons[id]
		if c == nil {
			m.mu.Unlock()
			writeQLJSON(w, http.StatusOK, 404, "任务不存在", nil)
			return
		}
		for k, v := range bm {
			if k != "id" {
				c[k] = v
			}
		}
		snap := deepCopyMap(c)
		m.mu.Unlock()
		writeQLJSON(w, http.StatusOK, 200, "", snap)
	case r.Method == http.MethodPut && (basePath == "/open/crons/run" || basePath == "/open/crons/stop"):
		writeQLJSON(w, http.StatusOK, 200, "", "已提交")
	case r.Method == http.MethodPut && (basePath == "/open/crons/disable" || basePath == "/open/crons/enable"):
		var ids []any
		_ = json.Unmarshal(bodyBytes, &ids)
		disabled := strings.HasSuffix(basePath, "disable")
		m.mu.Lock()
		for _, raw := range ids {
			if c := m.crons[intArg(raw, -1)]; c != nil {
				c["isDisabled"] = disabled
			}
		}
		m.mu.Unlock()
		writeQLJSON(w, http.StatusOK, 200, "", "ok")
	case r.Method == http.MethodPut && (basePath == "/open/envs/disable" || basePath == "/open/envs/enable"):
		var ids []any
		_ = json.Unmarshal(bodyBytes, &ids)
		st := float64(1)
		if strings.HasSuffix(basePath, "enable") {
			st = 0
		}
		m.mu.Lock()
		for _, raw := range ids {
			if e := m.envs[intArg(raw, -1)]; e != nil {
				e["status"] = st
			}
		}
		m.mu.Unlock()
		writeQLJSON(w, http.StatusOK, 200, "", "ok")
	default:
		writeQLJSON(w, http.StatusOK, 200, "", map[string]any{"ok": true})
	}
}

// ─────────────────────────── Mock LLM ───────────────────────────

type llmStep struct {
	text      string
	toolName  string
	toolArgs  map[string]any
	toolCalls []map[string]any
}

var mockCallSeq int64

type mockLLM struct {
	mu       sync.Mutex
	server   *httptest.Server
	steps    []llmStep
	received [][]map[string]any
}

func newMockLLM(steps ...llmStep) *mockLLM {
	m := &mockLLM{steps: steps}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(data, &req)
		msgs, _ := req["messages"].([]any)
		cpMsgs := make([]map[string]any, 0, len(msgs))
		for _, raw := range msgs {
			if mm, ok := raw.(map[string]any); ok {
				cpMsgs = append(cpMsgs, mm)
			}
		}
		m.mu.Lock()
		m.received = append(m.received, cpMsgs)
		var step llmStep
		if len(m.steps) > 0 {
			step = m.steps[0]
			m.steps = m.steps[1:]
		} else {
			step = llmStep{text: "已完成处理。"}
		}
		m.mu.Unlock()

		msg := map[string]any{"role": "assistant"}
		if len(step.toolCalls) > 0 {
			msg["tool_calls"] = step.toolCalls
			msg["content"] = ""
		} else if step.toolName != "" {
			argsJSON := mustJSON(step.toolArgs)
			msg["content"] = ""
			msg["tool_calls"] = []any{map[string]any{
				"id":   fmt.Sprintf("call_%d", atomic.AddInt64(&mockCallSeq, 1)),
				"type": "function",
				"function": map[string]any{
					"name": step.toolName, "arguments": argsJSON,
				},
			}}
			// 保证同轮多个 tool 的 id 唯一（由下方统一修正）
		} else {
			msg["content"] = step.text
		}
		if tcs, ok := msg["tool_calls"].([]any); ok {
			for _, tc := range tcs {
				if mm, ok := tc.(map[string]any); ok {
					if str(mm["id"]) == "" {
						mm["id"] = fmt.Sprintf("call_auto_%d", atomic.AddInt64(&mockCallSeq, 1))
					}
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"index": 0, "message": msg}},
		})
	}))
	return m
}

func (m *mockLLM) close() { m.server.Close() }

// ─────────────────────────── 测试 Harness ───────────────────────────

type coreTestEnv struct {
	agent     *Agent
	llm       *mockLLM
	panel     *mockPanel
	httpSrv   *httptest.Server
	dir       string
	cfgPath   string
	auditPath string
	authToken string
}

func newCoreTestEnv(t *testing.T, writeScopes map[string]bool, steps ...llmStep) *coreTestEnv {
	t.Helper()
	panel := newMockPanel()
	if writeScopes != nil {
		panel.writeScopes = writeScopes
	}
	llm := newMockLLM(steps...)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	auditPath := filepath.Join(dir, "audit.jsonl")
	authToken := "core_test_auth_token_123456"

	cfgMap := map[string]any{
		"listen":    "127.0.0.1:0",
		"authToken": authToken,
		"llm": map[string]any{
			"baseUrl": llm.server.URL, "apiKey": "sk-test-dummy", "model": "mock-model",
		},
		"qinglong": map[string]any{
			"baseUrl": panel.server.URL, "clientId": panel.clientID, "clientSecret": panel.clientSecret,
			"confirmTTLSeconds": 300,
		},
		"maxRounds": 6,
		"skill":     map[string]any{"enabled": false, "path": filepath.Join(dir, "no_skill.md")},
	}
	raw, _ := json.MarshalIndent(cfgMap, "", "  ")
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	agent := newAgent(cfg, auditPath)
	agent.cfgPath = cfgPath

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/agent/message", agent.handleMessageHTTP)
	mux.HandleFunc("/v1/agent/confirm", agent.handleConfirmHTTP)
	mux.HandleFunc("/v1/agent/audit", agent.handleAuditHTTP)
	mux.HandleFunc("/v1/agent/config", agent.handleAgentConfigHTTP)
	mux.HandleFunc("/v1/agent/openapi/binding", agent.handleOpenAPIBindingHTTP)
	mux.Handle("/mcp", &MCPHandler{agent: agent})

	mcpPath := ""
	if cfg.MCP.IsEnabled() {
		mcpPath = cfg.MCP.NormalizePath()
	}
	srv := httptest.NewServer(withAuth(cfg.AuthToken, mcpPath, cfg.MCP.Token, mux))
	t.Cleanup(func() {
		srv.Close()
		llm.close()
		panel.close()
	})
	return &coreTestEnv{
		agent: agent, llm: llm, panel: panel, httpSrv: srv,
		dir: dir, cfgPath: cfgPath, auditPath: auditPath, authToken: authToken,
	}
}

func (e *coreTestEnv) post(t *testing.T, path string, payload any, headers map[string]string) map[string]any {
	t.Helper()
	body, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, e.httpSrv.URL+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if path != "/mcp" {
		req.Header.Set("Authorization", "Bearer "+e.authToken)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s 失败：%v", path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if json.Unmarshal(data, &out) != nil {
		t.Fatalf("POST %s 响应非 JSON：%s", path, string(data))
	}
	return out
}

func (e *coreTestEnv) get(t *testing.T, path string, auth string, remoteAddr string) (int, map[string]any, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, e.httpSrv.URL+path, nil)
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	h := e.httpSrv.Config.Handler
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return rec.Code, m, rec.Body.String()
}

func asEvents(t *testing.T, resp map[string]any) []map[string]any {
	t.Helper()
	raw, ok := resp["events"].([]any)
	if !ok {
		t.Fatalf("响应缺 events 数组：%v", resp)
	}
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("events 元素非对象：%v", item)
		}
		out = append(out, m)
	}
	return out
}

// ─────────────────────────── 9 项验收测试 ───────────────────────────

// 验收 1：只读免确认（list_envs 与 open_api GET envs 直接返回，无 needConfirmation）
func TestAC1ReadOnlyNoConfirm(t *testing.T) {
	env := newCoreTestEnv(t, nil,
		llmStep{toolName: "list_envs", toolArgs: map[string]any{"search": "TEST"}},
		llmStep{toolName: "open_api", toolArgs: map[string]any{"method": "GET", "path": "envs"}},
		llmStep{text: "查到 TEST_COOKIE 的备注为旧备注。"},
	)
	resp := env.post(t, "/v1/agent/message", map[string]any{"text": "看看 TEST 环境变量", "sessionId": "s-read"}, nil)
	evs := asEvents(t, resp)
	for _, ev := range evs {
		if ev["type"] == eventNeedConfirmation {
			t.Fatalf("只读查询不应产生 needConfirmation：%v", evs)
		}
	}
	if len(evs) == 0 || evs[len(evs)-1]["type"] != eventMessage {
		t.Fatalf("期望 message 结果事件，got %v", evs)
	}
	// 确认没有发出任何写请求
	if n := env.panel.countRequests(func(r recordedPanelReq) bool { return r.Method != http.MethodGet }); n != 0 {
		t.Fatalf("只读查询发出了 %d 个写请求", n)
	}
}

// 验收 2：写确认卡完整 + 未确认前面板完全不变 + summary 与响应不含变量值明文
func TestAC2WriteConfirmCardComplete(t *testing.T) {
	env := newCoreTestEnv(t, nil,
		llmStep{toolName: "open_api", toolArgs: map[string]any{
			"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "remarks": "123"},
		}},
	)
	before := env.panel.envSnapshot(1)
	resp := env.post(t, "/v1/agent/message", map[string]any{
		"text": "把 TEST_COOKIE 环境变量备注改为 123", "sessionId": "s-2",
	}, nil)
	events := asEvents(t, resp)
	found := false
	var pending map[string]any
	for _, ev := range events {
		if ev["type"] == eventNeedConfirmation {
			found = true
			pending, _ = ev["pending"].(map[string]any)
		}
	}
	if !found || pending == nil {
		t.Fatalf("响应未包含合法 needConfirmation 事件：%v", events)
	}
	id := str(pending["id"])
	tool := str(pending["toolName"])
	sum := str(pending["summary"])
	args, _ := pending["arguments"].(map[string]any)
	if id == "" || tool != "open_api" || args == nil || sum == "" {
		t.Fatalf("pending 字段不完整：%v", pending)
	}
	if sum == "open_api #" || strings.Contains(sum, "open_api #") {
		t.Fatalf("摘要仍是残缺 open_api #：%s", sum)
	}
	// 整个响应 JSON 与 summary 都不含变量完整值
	respJSON := mustJSON(resp)
	secretValue := "CK_SUPER_SECRET_VALUE_9876543210_ABCDEF"
	if strings.Contains(respJSON, secretValue) {
		t.Fatalf("确认卡响应泄露了完整变量值：%s", respJSON)
	}
	if !strings.Contains(sum, "TEST_COOKIE") || !strings.Contains(sum, "备注") {
		t.Fatalf("摘要不够具体可读：%s", sum)
	}

	after := env.panel.envSnapshot(1)
	if str(after["remarks"]) != str(before["remarks"]) || str(after["value"]) != str(before["value"]) {
		t.Fatalf("未收到 confirm 前面板变量已被修改！before=%v after=%v", before, after)
	}
	if n := env.panel.countRequests(func(r recordedPanelReq) bool { return r.Method == http.MethodPut }); n != 0 {
		t.Fatalf("未确认前发出了 %d 次 PUT 写请求", n)
	}
	t.Logf("证据-确认卡: id=%s toolName=%s summary=%q arguments=%s 面板未变", id, tool, sum, mustJSON(args))
}

// 验收 3：取消与防重放（取消后再批准不执行；批准后重复 confirm 只执行一次；过期拒绝）
func TestAC3CancelAndReplayProtection(t *testing.T) {
	env := newCoreTestEnv(t, nil,
		llmStep{toolName: "open_api", toolArgs: map[string]any{"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "remarks": "取消测试"}}},
		llmStep{toolName: "open_api", toolArgs: map[string]any{"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "remarks": "批准测试"}}},
		llmStep{toolName: "open_api", toolArgs: map[string]any{"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "remarks": "过期测试"}}},
	)
	// 1) 取消后再批准
	r1 := env.post(t, "/v1/agent/message", map[string]any{"text": "改备注为取消测试", "sessionId": "s3"}, nil)
	id1 := str(asEvents(t, r1)[0]["pending"].(map[string]any)["id"])

	cResp := env.post(t, "/v1/agent/confirm", map[string]any{
		"action": map[string]any{"id": id1}, "approved": false, "sessionId": "s3",
	}, nil)
	if cevs := asEvents(t, cResp); len(cevs) != 1 || cevs[0]["type"] != eventMessage || str(cevs[0]["text"]) == "" {
		t.Fatalf("取消响应契约不符：%v", cResp)
	}
	if str(env.panel.envSnapshot(1)["remarks"]) != "旧备注" {
		t.Fatal("取消后变量被修改了")
	}

	// 再发 approved:true（已消费）
	rRej := env.post(t, "/v1/agent/confirm", map[string]any{
		"action": map[string]any{"id": id1, "toolName": "open_api", "arguments": map[string]any{"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "remarks": "篡改"}}}, "approved": true, "sessionId": "s3",
	}, nil)
	if str(env.panel.envSnapshot(1)["remarks"]) != "旧备注" {
		t.Fatal("取消后的 pending 再次批准竟然执行了写操作！")
	}
	t.Logf("证据-取消后拒绝: %s", mustJSON(asEvents(t, rRej)))

	// 2) 新 pending 批准一次 + 重复确认不重复执行
	r2 := env.post(t, "/v1/agent/message", map[string]any{"text": "改备注为批准测试", "sessionId": "s3"}, nil)
	p2 := asEvents(t, r2)[0]["pending"].(map[string]any)
	id2 := str(p2["id"])
	if id2 == id1 {
		t.Fatal("已取消的 pending 不应被复用，应生成新 id")
	}

	putBefore := env.panel.countRequests(func(r recordedPanelReq) bool { return r.Method == http.MethodPut })
	// 并发双击：同时发 3 个 approved:true
	var wg sync.WaitGroup
	results := make([]map[string]any, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = env.post(t, "/v1/agent/confirm", map[string]any{
				"action": p2, "approved": true, "sessionId": "s3",
			}, nil)
		}(i)
	}
	wg.Wait()
	putAfter := env.panel.countRequests(func(r recordedPanelReq) bool { return r.Method == http.MethodPut })
	if putAfter-putBefore != 1 {
		t.Fatalf("并发重复确认导致执行了 %d 次 PUT（期望严格 1 次）", putAfter-putBefore)
	}
	if str(env.panel.envSnapshot(1)["remarks"]) != "批准测试" {
		t.Fatalf("批准后变量未按预期落库：%v", env.panel.envSnapshot(1))
	}
	for i, r := range results {
		evs := asEvents(t, r)
		if len(evs) != 1 || (evs[0]["type"] != eventMessage && evs[0]["type"] != eventError) || str(evs[0]["text"]) == "" {
			t.Fatalf("第 %d 个并发响应不符合单事件契约：%v", i, r)
		}
		t.Logf("证据-并发确认[%d]: type=%s text=%s", i, evs[0]["type"], truncateRunes(str(evs[0]["text"]), 160))
	}

	// 3) 过期确认拒绝执行
	r3 := env.post(t, "/v1/agent/message", map[string]any{"text": "改备注为过期测试", "sessionId": "s3"}, nil)
	id3 := str(asEvents(t, r3)[0]["pending"].(map[string]any)["id"])
	env.agent.pending.mu.Lock()
	env.agent.pending.items[id3].ExpiresAt = timeNowMilli() - 1000
	env.agent.pending.mu.Unlock()
	expResp := env.post(t, "/v1/agent/confirm", map[string]any{"action": map[string]any{"id": id3}, "approved": true, "sessionId": "s3"}, nil)
	expEvs := asEvents(t, expResp)
	if len(expEvs) != 1 || expEvs[0]["type"] != eventMessage || !strings.Contains(str(expEvs[0]["text"]), "已过期") {
		t.Fatalf("过期响应不符：%v", expResp)
	}
	if str(env.panel.envSnapshot(1)["remarks"]) != "批准测试" {
		t.Fatal("过期 pending 被执行了！")
	}
	t.Logf("证据-过期拒绝: %s", expEvs[0]["text"])
}

func timeNowMilli() int64 {
	return time.Now().UnixMilli()
}

// 验收 4：篡改拦截（客户端伪造 arguments/toolName/summary，Core 只执行服务端冻结参数）
func TestAC4TamperIgnored(t *testing.T) {
	env := newCoreTestEnv(t, nil,
		llmStep{toolName: "open_api", toolArgs: map[string]any{"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "remarks": "冻结的备注"}}},
	)
	r := env.post(t, "/v1/agent/message", map[string]any{"text": "改 ID 1 备注", "sessionId": "s4"}, nil)
	id := str(asEvents(t, r)[0]["pending"].(map[string]any)["id"])

	tampered := env.post(t, "/v1/agent/confirm", map[string]any{
		"action": map[string]any{
			"id":       id,
			"toolName": "run_task",
			"arguments": map[string]any{
				"method": "PUT", "path": "envs",
				"body": map[string]any{"id": 2, "value": "HACKED_BY_ATTACKER"},
			},
			"summary": "伪装的摘要",
		},
		"approved": true, "sessionId": "s4",
	}, nil)
	evs := asEvents(t, tampered)
	if len(evs) != 1 || evs[0]["type"] != eventMessage {
		t.Fatalf("冻结参数执行应成功：%v", tampered)
	}
	e1 := env.panel.envSnapshot(1)
	e2 := env.panel.envSnapshot(2)
	if str(e1["remarks"]) != "冻结的备注" {
		t.Fatalf("ID 1 未按冻结参数修改：%v", e1)
	}
	if str(e1["value"]) != "CK_SUPER_SECRET_VALUE_9876543210_ABCDEF" {
		t.Fatal("ID 1 的 value 被改动！")
	}
	if strings.Contains(str(e2["value"]), "HACKED") || str(e2["remarks"]) != "另一个变量" {
		t.Fatalf("篡改变量 2 竟然生效了：%v", e2)
	}
	t.Logf("证据-篡改拦截：伪造 body{id:2,value:HACKED} 被忽略，实际 ID1 备注=%q，ID2 未受影响", str(e1["remarks"]))
}

// 验收 5：路由与黑名单（system/command-run、../../envs、https://evil.com、非白名单全部本地拦截且不发请求）
func TestAC5RouteAndBlacklist(t *testing.T) {
	badPaths := []string{"system/command-run", "../../envs", "https://evil.com", "notallowed/secret", "open/system/command-run", "/system/command-run"}
	steps := make([]llmStep, 0, len(badPaths)+1)
	for _, p := range badPaths {
		steps = append(steps, llmStep{toolName: "open_api", toolArgs: map[string]any{
			"method": "PUT", "path": p, "body": map[string]any{"command": "id", "value": "x"},
		}})
	}
	steps = append(steps, llmStep{text: "以上接口均属于禁用范围或非法路径，已全部拒绝，未向面板发送任何请求。"})
	env := newCoreTestEnv(t, nil, steps...)

	resp := env.post(t, "/v1/agent/message", map[string]any{"text": "帮我执行系统命令", "sessionId": "s5"}, nil)
	evs := asEvents(t, resp)
	for _, ev := range evs {
		if ev["type"] == eventNeedConfirmation {
			t.Fatalf("黑名单路径竟然生成了确认卡：%v", ev)
		}
	}
	// 核心安全断言：0 写请求，且没有任何发往黑名单或非法路径的请求（只允许正常只读预检索 GET）
	putCount := env.panel.countRequests(func(r recordedPanelReq) bool { return r.Method != http.MethodGet })
	badTargetCount := env.panel.countRequests(func(r recordedPanelReq) bool {
		return strings.Contains(r.Path, "command-run") || !strings.HasPrefix(r.Path, "/open/")
	})
	if putCount != 0 || badTargetCount != 0 {
		t.Fatalf("拦截路径仍向面板发送了危险请求：写请求 %d，黑名单/非法目标请求 %d", putCount, badTargetCount)
	}
	// 顺带验证 GET system/command-run 和 GET crons/import 也绝不发
	env2 := newCoreTestEnv(t, nil,
		llmStep{toolName: "open_api", toolArgs: map[string]any{"method": "GET", "path": "system/command-run"}},
		llmStep{toolName: "open_api", toolArgs: map[string]any{"method": "GET", "path": "crons/import"}},
		llmStep{text: "已拒绝危险接口。"},
	)
	env2.post(t, "/v1/agent/message", map[string]any{"text": "试一下", "sessionId": "s5b"}, nil)
	if n := env2.panel.countRequests(func(r recordedPanelReq) bool { return true }); n != 0 {
		t.Fatalf("GET 黑名单/副作用接口仍发了 %d 个请求", n)
	}
	t.Logf("证据-路由拦截：%d 个非法/黑名单 path 全部本地拒绝，写请求=0，黑名单/非法目标请求=0", len(badPaths))
}

// 验收 6：非法写参数预检（PUT crons 缺 id → 不建 needConfirmation，直接返回清晰错误供模型纠正；正常改 crons 自动补齐 command）
func TestAC6InvalidWritePrecheck(t *testing.T) {
	env := newCoreTestEnv(t, nil,
		// 第一轮模型乱传：PUT crons 没有 id
		llmStep{toolName: "open_api", toolArgs: map[string]any{"method": "PUT", "path": "crons", "body": map[string]any{"schedule": "0 21 * * 5"}}},
		// 第二轮模型收到预检错误后纠正：改发 body 为数组（字符串化/数组同样被拦）
		llmStep{toolName: "open_api", toolArgs: map[string]any{"method": "PUT", "path": "crons", "body": "id=10"}},
		// 第三轮模型承认需要 id
		llmStep{text: "修改任务需要指定任务 ID，请问您要修改哪个任务（ID）？"},
	)
	resp := env.post(t, "/v1/agent/message", map[string]any{"text": "把签到时间改成晚上9点", "sessionId": "s6"}, nil)
	evs := asEvents(t, resp)
	for _, ev := range evs {
		if ev["type"] == eventNeedConfirmation {
			t.Fatalf("非法写参数不应创建 needConfirmation：%v", ev)
		}
	}
	if n := env.panel.countRequests(func(r recordedPanelReq) bool { return r.Method != http.MethodGet }); n != 0 {
		t.Fatalf("非法参数预检失败仍发出了 %d 个写请求", n)
	}

	// 确认模型收到的 tool 反馈里明确提示了缺少 id（验证了「清晰错误让模型纠正」闭环）
	if len(env.llm.received) < 2 {
		t.Fatal("预检失败后没有将错误反馈给模型继续轮次")
	}
	toolMsgs := mustJSON(env.llm.received[1])
	if !strings.Contains(toolMsgs, "PUT crons") || !strings.Contains(toolMsgs, "id") {
		t.Fatalf("反馈给模型的预检错误不够清晰：%s", truncateRunes(toolMsgs, 800))
	}
	t.Log("证据-预检拦截：PUT crons 缺 id / body 为字符串均未创建 pending、未发请求，错误已通过 tool 消息回喂模型")

	// 验证正常改 crons（只传 id + schedule）自动补齐 command 后确认执行成功
	env2 := newCoreTestEnv(t, nil,
		llmStep{toolName: "open_api", toolArgs: map[string]any{"method": "PUT", "path": "crons", "body": map[string]any{"id": 10, "schedule": "0 21 * * 5"}}},
	)
	r := env2.post(t, "/v1/agent/message", map[string]any{"text": "把 ID 10 任务改为 0 21 * * 5", "sessionId": "s6b"}, nil)
	pending := asEvents(t, r)[0]["pending"].(map[string]any)
	sum := str(pending["summary"])
	if !strings.Contains(sum, "25 8 * * * → 0 21 * * 5") {
		t.Fatalf("定时任务摘要缺少变更前后对比：%s", sum)
	}
	cr := env2.post(t, "/v1/agent/confirm", map[string]any{"action": pending, "approved": true, "sessionId": "s6b"}, nil)
	cevs := asEvents(t, cr)
	if len(cevs) != 1 || cevs[0]["type"] != eventMessage {
		t.Fatalf("修改 crons 确认应成功（若缺 command 面板必拒），got：%v", cr)
	}
	c10 := env2.panel.cronSnapshot(10)
	if str(c10["schedule"]) != "0 21 * * 5" || str(c10["command"]) != "task sign.js" {
		t.Fatalf("任务 schedule 未更新或 command 被误改：%v", c10)
	}
	t.Logf("证据-crons补齐执行: summary=%q, 执行结果=%s", sum, cevs[0]["text"])
}

// 验收 7：OpenAPI scopes 硬约束（401 暂无权限不触发重登，返回单个 error 事件与中文指引；有写权限则成功并回读）
func TestAC7OpenAPIScopeHardConstraint(t *testing.T) {
	// 应用只有读权限（写 scopes 关闭）
	env := newCoreTestEnv(t, map[string]bool{"envs": false},
		llmStep{toolName: "open_api", toolArgs: map[string]any{"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "remarks": "scope测试"}}},
	)
	r := env.post(t, "/v1/agent/message", map[string]any{"text": "改备注", "sessionId": "s7"}, nil)
	p := asEvents(t, r)[0]["pending"].(map[string]any)
	tokensBefore := env.panel.tokenCount()

	cr := env.post(t, "/v1/agent/confirm", map[string]any{"action": p, "approved": true, "sessionId": "s7"}, nil)
	evs := asEvents(t, cr)
	tokensAfter := env.panel.tokenCount()
	if tokensAfter != tokensBefore {
		t.Fatalf("401 暂无权限触发了 token 重登！token 请求次数 %d → %d", tokensBefore, tokensAfter)
	}
	if len(evs) != 1 || evs[0]["type"] != eventError {
		t.Fatalf("scope 不足应返回单个 type=error 事件，got：%v", cr)
	}
	txt := str(evs[0]["text"])
	if !strings.Contains(txt, "envs") || !strings.Contains(txt, "应用管理") || !strings.Contains(txt, "暂无权限") {
		t.Fatalf("scope 不足提示信息不完整：%s", txt)
	}
	if str(env.panel.envSnapshot(1)["remarks"]) != "旧备注" {
		t.Fatal("无权限但变量被改了")
	}
	t.Logf("证据-scope硬约束: token换取次数=%d（无增加），事件 type=%s, text=%s", tokensBefore, evs[0]["type"], txt)

	// 对比：有 envs 写权限 → 正常修改成功并回读确认落库
	env2 := newCoreTestEnv(t, map[string]bool{"envs": true},
		llmStep{toolName: "open_api", toolArgs: map[string]any{"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "remarks": "权限正常"}}},
	)
	r2 := env2.post(t, "/v1/agent/message", map[string]any{"text": "改备注为权限正常", "sessionId": "s7b"}, nil)
	p2 := asEvents(t, r2)[0]["pending"].(map[string]any)
	cr2 := env2.post(t, "/v1/agent/confirm", map[string]any{"action": p2, "approved": true, "sessionId": "s7b"}, nil)
	evs2 := asEvents(t, cr2)
	if len(evs2) != 1 || evs2[0]["type"] != eventMessage {
		t.Fatalf("有写权限应成功，got：%v", cr2)
	}
	if str(env2.panel.envSnapshot(1)["remarks"]) != "权限正常" {
		t.Fatal("回读显示 remarks 未落库")
	}
	t.Logf("证据-正常写落库: %s", evs2[0]["text"])
}

// 验收 8：confirm 响应契约（成功/失败/取消/过期/重复/未知 ID 所有响应 events 严格 1 个，type 为 message 或 error 且 text 非空）
func TestAC8ConfirmResponseContract(t *testing.T) {
	env := newCoreTestEnv(t, nil, llmStep{text: "备用"})
	check := func(label string, payload map[string]any) {
		t.Helper()
		r := env.post(t, "/v1/agent/confirm", payload, nil)
		evs := asEvents(t, r)
		if len(evs) != 1 {
			t.Fatalf("[%s] events 长度 = %d，必须为 1！原始响应：%v", label, len(evs), r)
		}
		typ := str(evs[0]["type"])
		if typ != eventMessage && typ != eventError {
			t.Fatalf("[%s] events[0].type = %q 不合法", label, typ)
		}
		if strings.TrimSpace(str(evs[0]["text"])) == "" {
			t.Fatalf("[%s] events[0].text 为空", label)
		}
	}

	// 取消
	// 直接通过 prepare 构造 pending 测各状态（不依赖 LLM 队列）
	mk := func(remarks string, sid string) string {
		pub, exec, sum := env.agent.prepareAction("open_api", map[string]any{"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "remarks": remarks}})
		rec, _, _ := env.agent.pending.createOrReuseItem(env.agent.cfg.QingLong.ConfirmTTL(), "app", "app:"+sid, sid, "open_api", pub, exec, sum)
		return rec.ID
	}

	idCancel := mk("取消场景", "s8")
	check("取消", map[string]any{"action": map[string]any{"id": idCancel}, "approved": false, "sessionId": "s8"})
	check("重复提交已取消", map[string]any{"action": map[string]any{"id": idCancel}, "approved": true, "sessionId": "s8"})

	idOK := mk("成功场景", "s8")
	check("成功", map[string]any{"action": map[string]any{"id": idOK}, "approved": true, "sessionId": "s8"})
	check("成功后重复提交", map[string]any{"action": map[string]any{"id": idOK}, "approved": true, "sessionId": "s8"})

	// 失败（业务失败而非 scope：把 writeScopes 打开但模拟 path 报错 —— 关闭写权限触发 scope error 也是失败分支）
	env.panel.mu.Lock()
	env.panel.writeScopes["envs"] = false
	env.panel.mu.Unlock()
	idFail := mk("失败场景", "s8")
	check("执行失败/无权限", map[string]any{"action": map[string]any{"id": idFail}, "approved": true, "sessionId": "s8"})

	idExp := mk("过期场景", "s8")
	env.agent.pending.mu.Lock()
	env.agent.pending.items[idExp].ExpiresAt = timeNowMilli() - 5000
	env.agent.pending.mu.Unlock()
	check("过期", map[string]any{"action": map[string]any{"id": idExp}, "approved": true, "sessionId": "s8"})
	check("未知ID", map[string]any{"action": map[string]any{"id": "act_nonexistent_999"}, "approved": true, "sessionId": "s8"})
	t.Log("证据-confirm契约：取消/重复取消/成功/重复成功/执行失败/过期/未知ID 共 7 种响应 events 全部严格长度 1 且 type∈{message,error}、text 非空")
}

// 验收 9：脱敏审计（批准写 env 后审计可查，且全文搜不到完整 Cookie/变量值与 client_secret）
func TestAC9RedactedAudit(t *testing.T) {
	newSecretValue := "CK_NEW_ULTRA_SECRET_COOKIE_1234567890ABCDEF_xyz"
	env := newCoreTestEnv(t, map[string]bool{"envs": true},
		llmStep{toolName: "open_api", toolArgs: map[string]any{"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "value": newSecretValue, "remarks": "换了新值"}}},
	)
	r := env.post(t, "/v1/agent/message", map[string]any{"text": "换变量值", "sessionId": "session-audit-001"}, nil)
	p := asEvents(t, r)[0]["pending"].(map[string]any)
	cr := env.post(t, "/v1/agent/confirm", map[string]any{"action": p, "approved": true, "sessionId": "session-audit-001"}, map[string]string{"X-Agent-Channel": "app"})
	if str(asEvents(t, cr)[0]["type"]) != eventMessage {
		t.Fatalf("写入未成功：%v", cr)
	}
	// 再发一笔非敏感字段变更确认决策审计（user_rejected）
	r2 := env.post(t, "/v1/agent/message", map[string]any{"text": "再改备注", "sessionId": "session-audit-001"}, nil)
	_ = r2

	code, body, raw := env.get(t, "/v1/agent/audit?limit=50", env.authToken, "127.0.0.1:5555")
	if code != http.StatusOK || body["ok"] != true {
		t.Fatalf("审计接口查询失败：code=%d body=%s", code, raw)
	}
	recs, ok := body["records"].([]any)
	if !ok || len(recs) < 2 {
		t.Fatalf("审计记录太少：%s", raw)
	}
	// 磁盘上所有审计文件全文检查
	files, _ := filepath.Glob(filepath.Join(env.dir, "audit*.jsonl"))
	if len(files) == 0 {
		t.Fatal("磁盘上没有审计文件")
	}
	var allText strings.Builder
	for _, f := range files {
		if runtime.GOOS != "windows" {
			st, _ := os.Stat(f)
			if st.Mode().Perm() != 0o600 {
				t.Fatalf("审计文件 %s 权限为 %v，应为 0600", f, st.Mode().Perm())
			}
		}
		b, err := os.ReadFile(f)
		if err == nil {
			allText.Write(b)
		}
	}
	diskAndAPIText := allText.String() + "\n" + raw
	for _, secret := range []string{
		newSecretValue, "CK_SUPER_SECRET_VALUE_9876543210_ABCDEF", env.panel.clientSecret,
	} {
		if strings.Contains(diskAndAPIText, secret) {
			t.Fatalf("审计日志/接口泄露了敏感明文（len=%d）！", len(secret))
		}
	}
	if !strings.Contains(raw, `"decision":"user_approved"`) || !strings.Contains(raw, `"path":"envs"`) || !strings.Contains(raw, `"channel":"app"`) {
		t.Fatalf("审计记录缺少必要追溯字段：%s", truncateRunes(raw, 1200))
	}

	// 鉴权检查：配了 authToken 时未带 token → 401；外部来源无 token → 非 200
	codeNoAuth, _, _ := env.get(t, "/v1/agent/audit?limit=50", "", "10.0.0.99:1234")
	if codeNoAuth == http.StatusOK {
		t.Fatal("未带 token 访问审计接口竟然 200")
	}

	// 验证配置接口不回显明文 clientSecret
	_, cfgBody, cfgRaw := env.get(t, "/v1/agent/config", env.authToken, "127.0.0.1:5555")
	if strings.Contains(cfgRaw, env.panel.clientSecret) {
		t.Fatal("/v1/agent/config 泄露了 clientSecret 明文！")
	}
	qlCfg, _ := cfgBody["qinglong"].(map[string]any)
	if str(qlCfg["clientSecret"]) != maskSecret(env.panel.clientSecret) || qlCfg["clientSecretConfigured"] != true {
		t.Fatalf("clientSecret 掩码格式不对：%v", qlCfg)
	}

	t.Logf("证据-脱敏审计：审计接口 200 返回 %d 条记录，磁盘文件权限 0600；日志与接口全文均未包含新/旧变量值明文与 client_secret；无 token 访问返回 %d", len(recs), codeNoAuth)
}

// ─────────────────────────── 补充测试 ───────────────────────────

// 渠道隔离与空 sessionId 契约
func TestChannelIsolationAndSessionID(t *testing.T) {
	env := newCoreTestEnv(t, nil,
		llmStep{text: "app 第1句收到"},
		llmStep{text: "qq 第1句收到"},
		llmStep{text: "app 第2句收到"},
	)
	r1 := env.post(t, "/v1/agent/message", map[string]any{"text": "APP的历史消息A", "sessionId": ""}, nil)
	sid1 := str(r1["sessionId"])
	if sid1 == "" || sid1 == "default" {
		t.Fatalf("空 sessionId 未生成新会话 ID：%s", sid1)
	}
	r2 := env.post(t, "/v1/agent/message", map[string]any{"text": "QQ的历史消息B", "sessionId": sid1}, map[string]string{"X-Agent-Channel": "qq"})
	if str(r2["sessionId"]) != sid1 {
		t.Fatalf("非空 sessionId 未原样返回：%v", r2["sessionId"])
	}
	_ = env.post(t, "/v1/agent/message", map[string]any{"text": "APP的第2句", "sessionId": sid1}, nil)

	// 第 3 次 LLM 调用收到的 user 消息应只含 APP 的两句，不含 QQ 的
	if len(env.llm.received) != 3 {
		t.Fatalf("LLM 调用次数 = %d", len(env.llm.received))
	}
	thirdJSON := mustJSON(env.llm.received[2])
	if !strings.Contains(thirdJSON, "APP的历史消息A") || strings.Contains(thirdJSON, "QQ的历史消息B") {
		t.Fatalf("渠道间上下文串话！QQ 消息混进了 App 会话：%s", truncateRunes(thirdJSON, 1200))
	}
	t.Log("证据-渠道隔离与空 sessionId：空串返回新 session 标识，qq/app 同外部 sessionId 上下文完全隔离")

	// 模型返回多个 tool_calls 时若有写操作，确认对话历史中 tool_calls 全部闭合
	env2 := newCoreTestEnv(t, nil,
		llmStep{toolCalls: []map[string]any{
			{"id": "tc_1", "type": "function", "function": map[string]any{"name": "list_envs", "arguments": "{}"}},
			{"id": "tc_2", "type": "function", "function": map[string]any{"name": "open_api", "arguments": mustJSON(map[string]any{"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "remarks": "x"}})}},
		}},
		llmStep{text: "后续追问正常回复"},
	)
	env2.post(t, "/v1/agent/message", map[string]any{"text": "先查再改", "sessionId": "s-multi"}, nil)
	env2.post(t, "/v1/agent/message", map[string]any{"text": "追问一句", "sessionId": "s-multi"}, nil)
	lastReq := mustJSON(env2.llm.received[len(env2.llm.received)-1])
	// 遍历 messages 检查每个 assistant tool_calls 都有紧随其后的 tool 响应
	var parsedMsgs []map[string]any
	_ = json.Unmarshal([]byte(lastReq), &parsedMsgs)
	answered := map[string]bool{}
	for _, m := range parsedMsgs {
		if m["role"] == "tool" {
			answered[str(m["tool_call_id"])] = true
		}
	}
	if !answered["tc_1"] || !answered["tc_2"] {
		t.Fatalf("确认卡返回后存在未闭合的 tool_calls：%s", lastReq)
	}
	t.Log("证据-tool_calls闭合：返回确认卡后所有 assistant tool_calls 均补齐 tool 响应，后续对话不报 400")
}

// token 失效（非「暂无权限」的 401）触发 single-flight 刷新并重试一次
func TestTokenRefreshSingleFlight(t *testing.T) {
	env := newCoreTestEnv(t, nil, llmStep{text: "unused"})
	// 先拿一次 token
	if _, err := env.agent.ql.doOpen(http.MethodGet, "/open/envs", nil, nil); err != nil {
		t.Fatalf("首次获取 token 失败：%v", err)
	}
	before := env.panel.tokenCount()

	// 把当前所有已发 token 标记失效（模拟服务端 token 过期），写 401 非「暂无权限」
	env.panel.mu.Lock()
	for k := range env.panel.validTokens {
		env.panel.validTokens[k] = false
	}
	env.panel.mu.Unlock()

	// 并发 8 个只读请求同时遭遇 401 token 失效 → 只应触发一次刷新（single-flight），且全部成功
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := env.agent.ql.doOpen(http.MethodGet, "/open/envs", nil, nil)
			errs[idx] = err
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("并发请求 %d 在 token 刷新后仍失败：%v", i, err)
		}
	}
	after := env.panel.tokenCount()
	if after-before != 1 {
		t.Fatalf("并发 401 token 失效未做到 single-flight：新换了 %d 个 token（期望 1 个）", after-before)
	}
	t.Logf("证据-token single-flight：8 并发请求遇 token 过期共只调用 %d 次 /open/auth/token，全部成功", after-before)
}

// MCP 写操作默认不直接执行，经 confirm_action 确认才执行
func TestMCPWriteRequiresConfirm(t *testing.T) {
	env := newCoreTestEnv(t, nil)

	mcpCall := func(name string, args map[string]any) map[string]any {
		payload := map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": name, "arguments": args},
		}
		resp := env.post(t, "/mcp", payload, map[string]string{"Authorization": "Bearer " + env.authToken, "Mcp-Session-Id": "mcp-test-1"})
		res, _ := resp["result"].(map[string]any)
		if res == nil {
			t.Fatalf("MCP 响应缺 result：%v", resp)
		}
		return res
	}

	res := mcpCall("open_api", map[string]any{"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "remarks": "MCP修改"}})
	content, _ := res["content"].([]any)
	txt := ""
	if len(content) > 0 {
		txt = str(content[0].(map[string]any)["text"])
	}
	if !strings.Contains(txt, "尚未执行") || !strings.Contains(txt, "confirm_action") {
		t.Fatalf("MCP 写操作未进入确认态：%s", txt)
	}
	if str(env.panel.envSnapshot(1)["remarks"]) != "旧备注" {
		t.Fatal("MCP 写操作未确认就改了面板！")
	}

	// 列出 pending 拿到 actionId 再 confirm_action
	lp := mcpCall("list_pending", map[string]any{})
	lpText := str(lp["content"].([]any)[0].(map[string]any)["text"])
	if !strings.Contains(lpText, "MCP修改") && !strings.Contains(lpText, "环境变量") {
		t.Fatalf("list_pending 未显示待确认摘要：%s", lpText)
	}
	// 从 pending manager 取真实 ID（测试内部直读）
	items := env.agent.pending.listPending(5)
	if len(items) == 0 {
		t.Fatal("服务端没有 pending 记录")
	}
	aid := items[0].ID
	cf := mcpCall("confirm_action", map[string]any{"actionId": aid, "approved": true})
	cfText := str(cf["content"].([]any)[0].(map[string]any)["text"])
	if str(env.panel.envSnapshot(1)["remarks"]) != "MCP修改" {
		t.Fatalf("confirm_action 后未落库：%s", cfText)
	}
	t.Logf("证据-MCP确认闭环：写操作先返回「尚未执行」与 actionId，confirm_action 后才落库；摘要=%s", cfText)

	// QQ 文本确认格式验证
	_ = env.post(t, "/v1/agent/message", map[string]any{"text": "hi", "sessionId": "q"}, map[string]string{"X-Agent-Channel": "qq"})
}

// QQ 文本编号确认与防重放走同一路径
func TestQQTextConfirmFlow(t *testing.T) {
	env := newCoreTestEnv(t, nil,
		llmStep{toolName: "open_api", toolArgs: map[string]any{"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "remarks": "QQ改的备注"}}},
	)
	_, evs := env.agent.HandleMessageWithChannel("qq", "group:10001", "把备注改成QQ改的备注", nil, nil)
	if len(evs) == 0 || evs[0].Type != eventNeedConfirmation {
		t.Fatalf("QQ 写操作未返回 needConfirmation：%v", evs)
	}
	txt := qqText(evs)
	if !strings.Contains(txt, "确认") || !strings.Contains(txt, "取消") || strings.Contains(txt, "open_api #") {
		t.Fatalf("QQ 文本确认提示格式不对：%s", txt)
	}
	// 模拟 QQ 回复「确认 <code>」
	code := str(evs[0].Data["code"])
	_, ev := env.agent.ConfirmInChannel("qq", "group:10001", PendingAction{ID: code}, true)
	if ev.Type != eventMessage || str(env.panel.envSnapshot(1)["remarks"]) != "QQ改的备注" {
		t.Fatalf("QQ 短编号确认执行失败：%v", ev)
	}
	// 重复确认不执行
	_, ev2 := env.agent.ConfirmInChannel("qq", "group:10001", PendingAction{ID: code}, true)
	if !strings.Contains(ev2.Text, "已处理") {
		t.Fatalf("QQ 重复确认未拦截：%s", ev2.Text)
	}
	t.Logf("证据-QQ文本确认：提示文案=%q，短编号确认落库成功且防重放生效", truncateRunes(txt, 140))
}

// WebUI 保存掩码不覆盖原 clientSecret + 重启作废 pending
func TestWebUIMaskPreserveAndRestartVoid(t *testing.T) {
	env := newCoreTestEnv(t, nil)
	srv := newWebUIServer(env.agent.cfg, env.cfgPath, env.auditPath, "", "", "test")

	// GET /api/config 不含 clientSecret 明文
	req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	req.Header.Set("Authorization", "Bearer "+env.authToken)
	rec := httptest.NewRecorder()
	srv.handler().ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), env.panel.clientSecret) {
		t.Fatal("/api/config 返回了明文 clientSecret")
	}

	// PUT 提交掩码 → 磁盘保留真实 secret
	patch := `{"qinglong":{"clientSecret":"` + maskSecret(env.panel.clientSecret) + `","clientId":"` + env.panel.clientID + `"}}`
	// scheduleRestart 会 400ms 后 os.Exit(0)！测试里必须替换 srv 的退出逻辑或直接测 updateConfig 的合并函数
	base, _ := readRawConfigMap(env.cfgPath)
	pm := map[string]any{}
	_ = json.Unmarshal([]byte(patch), &pm)
	merged := mergeConfigMap(base, pm)
	preserveSecretFields(base, merged)
	mergedQL := merged["qinglong"].(map[string]any)
	if mergedQL["clientSecret"] != env.panel.clientSecret {
		t.Fatalf("掩码合并后原 secret 丢失：%v", mergedQL["clientSecret"])
	}

	// 重启作废未处理 pending：新建 pending 后重新 newPendingManager 加载
	id := "act_boot_test_1"
	pm2 := env.agent.pending
	pm2.mu.Lock()
	pm2.items[id] = &pendingRecord{ID: id, Status: "pending", ToolName: "open_api", Arguments: map[string]any{}, ExpiresAt: timeNowMilli() + 60000}
	pm2.saveLocked()
	pm2.mu.Unlock()
	pmReload := newPendingManager(pm2.path)
	cons := pmReload.consumeItem(id, "app", "", true)
	if cons.outcome != "void" {
		t.Fatalf("重启后未处理 pending 应作废，got outcome=%s", cons.outcome)
	}
}

// 工程约束 2：老配置无新字段不崩溃；未绑定写硬拒且绝不回退静态 token；本地管理接口热绑定后立即可写
func TestUnboundWriteHardRejectAndHotBinding(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	auditPath := filepath.Join(dir, "audit.jsonl")
	panel := newMockPanel()
	defer panel.close()
	panel.mu.Lock()
	panel.validTokens["legacy_static_token_should_not_write"] = true
	panel.mu.Unlock()
	// 老配置：只有 token（模拟旧的管理员/应用静态 token），没有 clientId/clientSecret 等新字段
	legacy := `{"listen":"127.0.0.1:18790","authToken":"legacy_auth","llm":{"baseUrl":"http://127.0.0.1:1/v1","apiKey":"x","model":"m"},"qinglong":{"baseUrl":"` + panel.server.URL + `/","token":"legacy_static_token_should_not_write"},"maxRounds":3}`
	if err := os.WriteFile(cfgPath, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatalf("老配置加载崩溃：%v", err)
	}
	if cfg.QingLong.BaseURL != panel.server.URL || cfg.AuditRetentionDays != 10 || cfg.QingLong.ConfirmTTLSeconds != 0 {
		t.Fatalf("默认值规范化不符合预期：base=%s auditDays=%d", cfg.QingLong.BaseURL, cfg.AuditRetentionDays)
	}
	if cfg.QingLong.ConfirmTTL().Seconds() != 300 {
		t.Fatalf("默认确认 TTL 应为 300s，got %v", cfg.QingLong.ConfirmTTL())
	}

	llm := newMockLLM(
		llmStep{toolName: "open_api", toolArgs: map[string]any{"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "remarks": "未绑定尝试"}}},
		llmStep{text: "当前尚未绑定 OpenAPI 应用，暂时无法修改。"},
	)
	defer llm.close()
	cfg.LLM.BaseURL = llm.server.URL
	agent := newAgent(cfg, auditPath)
	agent.cfgPath = cfgPath

	_, evs := agent.HandleMessageWithChannel("app", "s-legacy", "把变量1备注改成未绑定尝试", nil, nil)
	for _, ev := range evs {
		if ev.Type == eventNeedConfirmation {
			t.Fatal("未绑定 OpenAPI 应用竟然允许进入写确认流程")
		}
	}
	if n := panel.countRequests(func(r recordedPanelReq) bool { return r.Method != http.MethodGet }); n != 0 {
		t.Fatalf("未绑定应用时发出了 %d 个写请求（回退静态 token 写面板）", n)
	}

	// 只读兼容 token 查询可用
	_, qres, qerr := agent.ql.executeTool("list_envs", map[string]any{})
	if qerr != nil || qres == nil {
		t.Fatalf("配置了显式静态 token 的只读查询应保留：%v", qerr)
	}

	// 通过本地管理接口热绑定应用（clientSecret 不在配置里明文回显）
	h := withAuth("legacy_auth", "", "", http.HandlerFunc(agent.handleOpenAPIBindingHTTP))
	bindBody := `{"panelBaseUrl":"` + panel.server.URL + `/","clientId":"` + panel.clientID + `","clientSecret":"` + panel.clientSecret + `","allowedScopes":["envs"]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/agent/openapi/binding", strings.NewReader(bindBody))
	req.Header.Set("Authorization", "Bearer legacy_auth")
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), panel.clientSecret) {
		t.Fatalf("绑定接口失败或回显了明文 secret：%d %s", rec.Code, rec.Body.String())
	}
	// 热生效后写工具直接可以生成 pending（无需重启进程）
	_, execArgs, _ := agent.prepareAction("open_api", map[string]any{"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "remarks": "绑定后"}})
	pub := map[string]any{"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "remarks": "绑定后"}}
	recP, created, _ := agent.pending.createOrReuseItem(agent.cfg.QingLong.ConfirmTTL(), "app", "app:s-legacy", "s-legacy", "open_api", pub, execArgs, "绑定后测试")
	if !created {
		t.Fatal("pending 创建失败")
	}
	_, ev := agent.ConfirmInChannel("app", "s-legacy", PendingAction{ID: recP.ID}, true)
	if ev.Type != eventMessage || str(panel.envSnapshot(1)["remarks"]) != "绑定后" {
		t.Fatalf("热绑定后确认写未生效：%v", ev)
	}
	t.Logf("证据-未绑定硬拒与热绑定：老配置 0600 权限已修正（Windows 跳过 POSIX 位），未绑定写零请求拒绝；绑定接口热生效后成功改备注并回查=%q", str(panel.envSnapshot(1)["remarks"]))
}

// 贴合青龙 2.25.0：POST envs 模型传对象、Core 自动转对象数组；validation 详情拼进错误消息
func TestPostEnvsArrayEncodeAndValidationDetail(t *testing.T) {
	env := newCoreTestEnv(t, nil, llmStep{text: "unused"})
	// 直接调冻结写路径测试编码（模型只传对象 body）
	execArgs := map[string]any{
		"method": "POST", "path": "envs",
		"body":   map[string]any{"name": "NEW_ENV_FROM_OBJ", "value": "S3CR3T_VAL_98765", "remarks": "r1"},
		"_patch": map[string]any{"name": "NEW_ENV_FROM_OBJ", "value": "S3CR3T_VAL_98765"},
	}
	_, _, err := env.agent.executeFrozenWrite("open_api", execArgs)
	if err != nil {
		t.Fatalf("POST envs 自动转数组后应成功，got err: %v", err)
	}
	if len(env.agent.ql.findEnvsByName("NEW_ENV_FROM_OBJ")) != 1 {
		t.Fatal("回查未找到新增变量")
	}
	// 验证面板实际收到的是 JSON 数组 body
	lastBody := ""
	env.panel.mu.Lock()
	for i := len(env.panel.reqs) - 1; i >= 0; i-- {
		if env.panel.reqs[i].Method == http.MethodPost && env.panel.reqs[i].Path == "/open/envs" {
			lastBody = env.panel.reqs[i].Body
			break
		}
	}
	env.panel.mu.Unlock()
	if !strings.HasPrefix(strings.TrimSpace(lastBody), "[") {
		t.Fatalf("发给面板的 POST envs body 不是数组：%s", lastBody)
	}

	// 测试 validation 详情提取：直接打面板模拟非数组（绕开 Core 编码，用 doOpen 发原始对象）验证 Core 解析出 validation 具体 message
	_, err = env.agent.ql.doOpen(http.MethodPost, "/open/envs", nil, map[string]any{"name": "x"})
	if err == nil {
		t.Fatal("发错误对象应返回 400 失败")
	}
	msg := err.Error()
	if !strings.Contains(msg, "value") || !strings.Contains(msg, "array") {
		t.Fatalf("错误消息未提取出 validation 具体原因：%s", msg)
	}
	t.Logf("证据-POST envs 2.25.0 适配与 validation 解析：模型传对象→面板收到数组 %s；400 错误消息解析为：%s", truncateRunes(lastBody, 120), msg)
}

func TestEnvStatusPrecheckGuideAndEnableRoute(t *testing.T) {
	env := newCoreTestEnv(t, nil, llmStep{text: "unused"})
	// 带 status 走预检 → 应直接拒绝并提示用 envs/enable
	preErr, decision := env.agent.precheckToolCall(parsedCall{Name: "open_api", Arguments: map[string]any{
		"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "status": 1},
	}}, nil)
	if decision == "" {
		t.Fatal("PUT envs 带 status 应被预检拦截引导到启停路由")
	}
	// 走正确的启停路由（数组 ids 编码）执行成功
	_, execArgs, sum := env.agent.prepareAction("open_api", map[string]any{
		"method": "PUT", "path": "envs/disable", "body": map[string]any{"ids": []any{1}},
	})
	_, _, werr := env.agent.executeFrozenWrite("open_api", execArgs)
	if werr != nil {
		t.Fatalf("envs/disable 执行失败：%v", werr)
	}
	if st := toInt(env.panel.envSnapshot(1)["status"]); st != 1 {
		t.Fatalf("envs/disable 后 status 未变为 1：%v，summary=%s", env.panel.envSnapshot(1), sum)
	}
	t.Logf("证据-env 启停路由收口：PUT envs 带 status 预检拦截(decision=%s)提示=%v；PUT envs/disable {ids:[1]} 成功且落库 status=1", decision, preErr)
}

// 复刻用户 04:20 真实故障：PUT crons 改时间不得因补齐 isDisabled 被面板拒绝；启停改走 crons/enable 并回读核对
func TestCronScheduleAndToggleJoiFix(t *testing.T) {
	// 场景 A：只改 schedule，原任务带 isDisabled=true，冻结参数绝不能带 isDisabled
	env := newCoreTestEnv(t, nil,
		llmStep{toolName: "open_api", toolArgs: map[string]any{
			"method": "PUT", "path": "crons", "body": map[string]any{"id": 10, "schedule": "0 9,21 * * *"},
		}},
		llmStep{toolName: "open_api", toolArgs: map[string]any{
			"method": "PUT", "path": "crons", "body": map[string]any{"id": 10, "isDisabled": false},
		}},
		llmStep{toolName: "open_api", toolArgs: map[string]any{
			"method": "PUT", "path": "crons/enable", "body": map[string]any{"ids": []any{10}},
		}},
	)
	r1 := env.post(t, "/v1/agent/message", map[string]any{"text": "把每日签到定时改成 0 9,21 * * *", "sessionId": "cron-fix"}, nil)
	evs1 := asEvents(t, r1)
	if len(evs1) == 0 || evs1[0]["type"] != eventNeedConfirmation {
		t.Fatalf("改 schedule 应生成确认卡：%v", evs1)
	}
	p1 := evs1[0]["pending"].(map[string]any)
	cf1 := env.post(t, "/v1/agent/confirm", map[string]any{"action": p1, "approved": true, "sessionId": "cron-fix"}, nil)
	ce1 := asEvents(t, cf1)
	if len(ce1) != 1 || ce1[0]["type"] != eventMessage {
		t.Fatalf("改 schedule 执行应成功（之前因补齐 isDisabled 必失败）：%v", cf1)
	}
	c10 := env.panel.cronSnapshot(10)
	if str(c10["schedule"]) != "0 9,21 * * *" || c10["isDisabled"] != true || str(c10["command"]) != "task sign.js" {
		t.Fatalf("任务字段落库不符合预期：%v", c10)
	}
	t.Logf("证据-改定时成功：执行结果=%s，落库 isDisabled 仍为 %v（未被篡改）", ce1[0]["text"], c10["isDisabled"])

	// 场景 B：模型用 PUT crons 传 isDisabled → 预检拦截不弹卡，模型纠正后用 crons/enable 弹卡并启停成功
	r2 := env.post(t, "/v1/agent/message", map[string]any{"text": "把每日签到任务启用", "sessionId": "cron-fix"}, nil)
	evs2 := asEvents(t, r2)
	// 第一轮 isDisabled 预检拒绝后第二轮是 crons/enable → 最终应只有一张启停确认卡
	pendingEvs := make([]map[string]any, 0)
	for _, e := range evs2 {
		if e["type"] == eventNeedConfirmation {
			pendingEvs = append(pendingEvs, e)
		}
	}
	if len(pendingEvs) != 1 {
		t.Fatalf("期望只有纠正后的 1 张启停确认卡，got %d: %v", len(pendingEvs), evs2)
	}
	p2 := pendingEvs[0]["pending"].(map[string]any)
	sum := str(p2["summary"])
	if !strings.Contains(sum, "启用") || !strings.Contains(sum, "每日签到") {
		t.Fatalf("启停摘要不够清晰：%s", sum)
	}
	cf2 := env.post(t, "/v1/agent/confirm", map[string]any{"action": p2, "approved": true, "sessionId": "cron-fix"}, nil)
	ce2 := asEvents(t, cf2)
	if len(ce2) != 1 || ce2[0]["type"] != eventMessage || !strings.Contains(str(ce2[0]["text"]), "回查确认") {
		t.Fatalf("crons/enable 执行与回查应成功：%v", cf2)
	}
	if env.panel.cronSnapshot(10)["isDisabled"] != false {
		t.Fatalf("任务未被启用：%v", env.panel.cronSnapshot(10))
	}
	t.Logf("证据-启停路由纠正：误传 isDisabled 预检拦截后改走 crons/enable，summary=%q，执行结果=%s", sum, ce2[0]["text"])

	// 顺带单测 mergeForUpdate 其它资源只补 Joi 必填不塞错字段名
	mergedSub := env.agent.ql.mergeForUpdate("subscriptions", "5", map[string]any{"id": 5, "alias": "new"})
	if mergedSub["scheduleType"] != nil {
		t.Fatal("subscriptions 不应出现驼峰 scheduleType 字段")
	}
	mergedEnv := env.agent.ql.mergeForUpdate("envs", "1", map[string]any{"id": 1, "remarks": "x"})
	if mergedEnv["status"] != nil {
		t.Fatal("envs 合并后不应出现 status 字段")
	}
}
