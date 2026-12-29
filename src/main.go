package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // 内嵌时区库：Android 的 zoneinfo 路径不被 Go 默认识别
)

// serviceVersion 由 build.sh 用 -ldflags -X 从 module.prop 注入，
// 保证日志版本与 KSU 管理器显示的模块版本一致。
var serviceVersion = "dev"

func main() {
	dataDir := defaultDataDir()
	configPath := flag.String("config", filepath.Join(dataDir, "config.json"), "配置文件路径")
	auditPath := flag.String("audit", filepath.Join(dataDir, "audit.jsonl"), "审计日志路径")
	logPath := flag.String("log", "", "运行日志路径（缺省用审计文件同目录的 stdout.log）")
	webRoot := flag.String("webroot", defaultWebRoot(), "WebUI 静态目录（缺省用内嵌副本）")
	// 一次性模型列表查询：KSU WebUI 里页面拿不到 /api/*，由 ksu.exec 调这个子命令代取。
	// API Key 走 stdin，避免出现在 ps 的命令行里。
	listModels := flag.Bool("list-models", false, "拉取模型列表（JSON 输出）后退出")
	modelBase := flag.String("base-url", "", "配合 -list-models：模型服务 Base URL")
	modelProtocol := flag.String("protocol", "", "配合 -list-models：openai_chat / openai_responses / anthropic")
	printConfigSafe := flag.Bool("print-config-safe", false, "输出脱敏后的配置 JSON（不回显 clientSecret 明文）后退出")
	patchOpenAPI := flag.Bool("patch-openapi", false, "从 stdin 读取 JSON 补丁更新 OpenAPI 应用绑定配置（0600）后退出")
	flag.Parse()

	if *listModels {
		os.Exit(runListModels(*modelBase, *modelProtocol))
	}
	if *printConfigSafe {
		os.Exit(runPrintConfigSafe(*configPath))
	}
	if *patchOpenAPI {
		os.Exit(runPatchOpenAPIStdin(*configPath))
	}

	effectiveLog := strings.TrimSpace(*logPath)
	if effectiveLog == "" {
		effectiveLog = filepath.Join(filepath.Dir(*auditPath), "stdout.log")
	}

	initTimezone()
	now := time.Now()
	log.Printf("agentcore %s | timezone=%s | now=%s",
		serviceVersion, time.Local.String(), now.Format("2006-01-02 15:04:05 MST"))

	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Fatalf("加载配置失败：%v", err)
	}
	initResolver(cfg.DNS)
	agent := newAgent(cfg, *auditPath)
	agent.cfgPath = *configPath

	if cfg.QQBot.Enabled && cfg.QQBot.AppID != "" && cfg.QQBot.AppSecret != "" {
		go newQQBot(cfg.QQBot, agent).Run(context.Background())
		log.Printf("qqbot: 已启用（appId=%s）", cfg.QQBot.AppID)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "service": "agentcore", "version": serviceVersion,
			"timezone": time.Local.String(),
			"now":      time.Now().Format(time.RFC3339),
		})
	})
	mux.HandleFunc("/v1/agent/message", agent.handleMessageHTTP)
	mux.HandleFunc("/v1/agent/confirm", agent.handleConfirmHTTP)
	mux.HandleFunc("/v1/agent/audit", agent.handleAuditHTTP)
	mux.HandleFunc("/v1/agent/config", agent.handleAgentConfigHTTP)
	mux.HandleFunc("/v1/agent/openapi/binding", agent.handleOpenAPIBindingHTTP)
	mcpPath := ""
	if cfg.MCP.IsEnabled() {
		mcpPath = cfg.MCP.NormalizePath()
		mux.Handle(mcpPath, &MCPHandler{agent: agent})
		log.Printf("MCP endpoint: %s", mcpEndpointHint(cfg.Listen, mcpPath))
	}

	// 云端/服务器模式：进程自带管理页。KSU 模块下由管理器提供 WebUI，
	// 这个开关默认关闭，打开也只是多监听一个端口。
	if cfg.WebUI.IsEnabled() {
		startWebUI(cfg, *configPath, *auditPath, effectiveLog, *webRoot)
	}

	server := &http.Server{
		Addr:              cfg.Listen,
		Handler:           withAuth(cfg.AuthToken, mcpPath, cfg.MCP.Token, mux),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("agentcore listening on %s", cfg.Listen)
	log.Fatal(server.ListenAndServe())
}

// defaultDataDir 兼顾两种部署形态：KSU 模块固定 /data/adb/agentcore，
// 服务器上则落在二进制同目录，方便 install.sh 把整个服务装进一个路径。
func defaultDataDir() string {
	if st, err := os.Stat("/data/adb/agentcore"); err == nil && st.IsDir() {
		return "/data/adb/agentcore"
	}
	if exe, err := os.Executable(); err == nil {
		return filepath.Dir(exe)
	}
	return "."
}

// defaultWebRoot 优先用磁盘上的 webroot（服务器上换界面不必重编二进制），
// 找不到就返回空串，由内嵌副本兜底。
func defaultWebRoot() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	base := filepath.Dir(exe)
	for _, dir := range []string{
		filepath.Join(base, "webroot"),
		filepath.Join(base, "..", "webroot"),
	} {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			return dir
		}
	}
	return ""
}

func startWebUI(cfg *Config, cfgPath, auditPath, logPath, webRoot string) {
	addr := cfg.WebUI.NormalizeListen()
	if addr == cfg.Listen {
		log.Printf("webui: 监听地址与主服务重复（%s），已跳过", addr)
		return
	}
	srv := newWebUIServer(cfg, cfgPath, auditPath, logPath, webRoot, serviceVersion)
	if isWildcardHost(addr) && srv.adminToken() == "" {
		log.Printf("webui: 监听 %s 但没配令牌，非本机访问会被拒绝；先设 authToken 或 webui.token", addr)
	}
	go func() {
		log.Printf("webui: %s", webuiHint(addr))
		if err := http.ListenAndServe(addr, srv.handler()); err != nil {
			log.Printf("webui 启动失败：%v", err)
		}
	}()
}

func isWildcardHost(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	return host == "" || host == "0.0.0.0" || host == "::"
}

// initTimezone 修正 init 服务环境没有 TZ 的问题。
// 优先级：TZ 环境变量 → 设备系统属性 persist.sys.timezone。
// tzdata 已内嵌，LoadLocation 在 Android 上也能解析 Asia/Shanghai。
func initTimezone() {
	if tz := strings.TrimSpace(os.Getenv("TZ")); tz != "" {
		if loc, err := time.LoadLocation(tz); err == nil {
			time.Local = loc
			return
		}
	}
	for _, bin := range []string{"/system/bin/getprop", "getprop"} {
		out, err := exec.Command(bin, "persist.sys.timezone").Output()
		if err != nil {
			continue
		}
		tz := strings.TrimSpace(string(out))
		if tz == "" {
			continue
		}
		loc, err := time.LoadLocation(tz)
		if err != nil {
			continue
		}
		time.Local = loc
		_ = os.Setenv("TZ", tz)
		return
	}
}

// withAuth：配置了 authToken 就强制 Bearer；没配置则只接受本机回环访问。
// withAuth 统一鉴权（唯一例外：/health 探活固定公开）。
//
// MCP 端点可以配独立令牌（mcp.token）：配了之后该路径只认这个令牌，
// 方便把 MCP 单独发给 Cursor / Claude Code 而不暴露全局 authToken。
// 未配独立令牌时沿用全局规则（authToken 为空则只允许本机）。
func withAuth(token, mcpPath, mcpToken string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 探活接口固定免鉴权：deploy/install.sh 的就绪检查、systemd/容器探针、
		// 反代与监控都是裸打 /health，要求令牌会让它们把正常服务误判成挂了。
		// 该接口只回 ok/version/timezone，不含任何业务数据。
		if r.URL.Path == "/health" {
			next.ServeHTTP(w, r)
			return
		}
		if mcpPath != "" && r.URL.Path == mcpPath && mcpToken != "" {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(mcpToken)) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "UNAUTHORIZED"})
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		if token == "" {
			host, _, err := net.SplitHostPort(r.RemoteAddr)
			if err != nil || (host != "127.0.0.1" && host != "::1") {
				writeJSON(w, http.StatusForbidden, map[string]any{
					"error": "未配置 authToken 时只接受本机访问",
				})
				return
			}
		} else {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "UNAUTHORIZED"})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (a *Agent) handleMessageHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "only POST"})
		return
	}
	var req struct {
		Text      string          `json:"text"`
		SessionID any             `json:"sessionId"`
		UseSkill  *bool           `json:"useSkill,omitempty"`
		Scopes    []string        `json:"scopes,omitempty"`
		Channel   string          `json:"channel,omitempty"`
		History   json.RawMessage `json:"history,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求体不是合法 JSON"})
		return
	}
	if strings.TrimSpace(req.Text) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "text 不能为空"})
		return
	}
	// sessionId 类型容错：null/空串按新会话处理并在响应顶层返回新 sessionId；数字等标量转字符串
	reqSID := ""
	if req.SessionID != nil {
		reqSID = strings.TrimSpace(str(req.SessionID))
		if s, ok := req.SessionID.(map[string]any); ok {
			_ = s
			reqSID = ""
		}
	}
	channel := req.Channel
	if strings.TrimSpace(channel) == "" {
		channel = r.Header.Get("X-Agent-Channel")
	}
	channel = normalizeChannel(channel)

	clientHist, histProvided := parseClientHistory(req.History)
	respSID, events := a.HandleMessageWithOptions(channel, reqSID, req.Text, req.UseSkill, req.Scopes, clientHist, histProvided)
	if events == nil {
		events = []Event{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sessionId": respSID,
		"events":    events,
	})
}

func (a *Agent) handleConfirmHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "only POST"})
		return
	}
	var req struct {
		Action    map[string]any `json:"action"`
		Approved  bool           `json:"approved"`
		SessionID any            `json:"sessionId"`
		Scopes    []string       `json:"scopes,omitempty"`
		Channel   string         `json:"channel,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求体不是合法 JSON"})
		return
	}
	// 极重要防篡改：只取 action.id 作为索引，其余 toolName/arguments/summary 一律忽略！
	actionID := ""
	if req.Action != nil {
		actionID = strings.TrimSpace(str(req.Action["id"]))
	}
	reqSID := ""
	if req.SessionID != nil {
		if _, isObj := req.SessionID.(map[string]any); !isObj {
			reqSID = strings.TrimSpace(str(req.SessionID))
		}
	}
	channel := req.Channel
	if strings.TrimSpace(channel) == "" {
		channel = r.Header.Get("X-Agent-Channel")
	}
	channel = normalizeChannel(channel)

	respSID, ev := a.ConfirmInChannel(channel, reqSID, PendingAction{ID: actionID}, req.Approved)
	// 契约硬要求：events 数组长度严格为 1，元素 type 为 message 或 error 且 text 非空
	if ev.Type != eventError {
		ev.Type = eventMessage
	}
	if strings.TrimSpace(ev.Text) == "" {
		ev.Text = "请求已处理（未返回详细文本）。"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sessionId": respSID,
		"events":    []Event{ev},
	})
}

// handleAuditHTTP 只读审计查询：GET /v1/agent/audit?limit=50&date=YYYY-MM-DD。
// 复用主服务 withAuth：配了 authToken 强制 Bearer；未配时仅本机回环可访问，绝不无鉴权暴露给局域网。
func (a *Agent) handleAuditHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "only GET"})
		return
	}
	limit := 50
	if v := strings.TrimSpace(r.URL.Query().Get("limit")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	date := strings.TrimSpace(r.URL.Query().Get("date"))
	records, err := readAuditRecords(filepath.Dir(a.auditPath), date, limit)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "查询失败：日期格式需为 YYYY-MM-DD 或目录不可读"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"dir":     filepath.Dir(a.auditPath),
		"date":    date,
		"count":   len(records),
		"records": records,
	})
}

func (a *Agent) handleAgentConfigHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "only GET"})
		return
	}
	raw, err := readRawConfigMap(a.cfgPath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "读取配置失败：" + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, configMapForRead(raw))
}

// handleOpenAPIBindingHTTP OpenAPI 应用绑定的本地管理接口（走主服务 withAuth 鉴权）：
// GET 查询绑定状态（脱敏，不回显 clientSecret）；PUT/POST 绑定或更新并热生效。
func (a *Agent) handleOpenAPIBindingHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		raw, err := readRawConfigMap(a.cfgPath)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		safe := configMapForRead(raw)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "qinglong": safe["qinglong"],
			"configPath": a.cfgPath,
		})
	case http.MethodPut, http.MethodPost:
		body, err := io.ReadAll(io.LimitReader(r.Body, maxAdminBody))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "读取请求体失败"})
			return
		}
		if err := applyOpenAPIPatch(a, body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		raw, _ := readRawConfigMap(a.cfgPath)
		safe := configMapForRead(raw)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "applied": true, "restarted": false, "qinglong": safe["qinglong"]})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "only GET/PUT"})
	}
}

func readRawConfigMap(cfgPath string) (map[string]any, error) {
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, err
	}
	m := map[string]any{}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// applyOpenAPIPatch 校验并合并 OpenAPI 绑定补丁，持久化 0600 并热更新运行中的 Agent（无需重启进程）。
func applyOpenAPIPatch(a *Agent, patchBytes []byte) error {
	patch := map[string]any{}
	if err := json.Unmarshal(patchBytes, &patch); err != nil {
		return fmt.Errorf("请求体不是合法 JSON 对象")
	}
	// 支持包在 qinglong 里或直接平铺两种写法
	if sub, ok := patch["qinglong"].(map[string]any); ok {
		patch = sub
	}
	base, err := readRawConfigMap(a.cfgPath)
	if err != nil {
		return fmt.Errorf("读取现有配置失败：%w", err)
	}
	bql, _ := base["qinglong"].(map[string]any)
	if bql == nil {
		bql = map[string]any{}
	}
	mergedQL := deepCopyMap(bql)
	for k, v := range patch {
		mergedQL[k] = v
	}
	// panelBaseUrl 优先，同步写回 baseUrl 兼容旧读取方
	if pb, ok := mergedQL["panelBaseUrl"].(string); ok && strings.TrimSpace(pb) != "" {
		pb = strings.TrimRight(strings.TrimSpace(pb), "/")
		mergedQL["baseUrl"] = pb
		mergedQL["panelBaseUrl"] = pb
	} else if bu, ok := mergedQL["baseUrl"].(string); ok && strings.TrimSpace(bu) != "" {
		mergedQL["baseUrl"] = strings.TrimRight(strings.TrimSpace(bu), "/")
	}
	// clientSecret 留空或掩码则保留磁盘原值
	if isMaskedSecret(str(mergedQL["clientSecret"])) {
		mergedQL["clientSecret"] = str(bql["clientSecret"])
	}
	delete(mergedQL, "clientSecretConfigured")
	base["qinglong"] = mergedQL
	if err := saveConfigAtomic(a.cfgPath, base); err != nil {
		return fmt.Errorf("保存配置失败：%w", err)
	}
	_ = os.Chmod(a.cfgPath, 0o600)

	// 解析完整 Config 热更新（保留其它配置段原值）
	fresh, err := loadConfig(a.cfgPath)
	if err != nil {
		return fmt.Errorf("配置已写入但解析失败（重启后生效）：%w", err)
	}
	a.cfg = fresh
	a.ql.UpdateConfig(fresh.QingLong)
	if a.audit != nil {
		a.audit.SetKnownSecrets(collectKnownSecrets(fresh))
	}
	return nil
}

func runPrintConfigSafe(configPath string) int {
	m, err := readRawConfigMap(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取配置失败：%v\n", err)
		return 1
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(configMapForRead(m))
	return 0
}

func runPatchOpenAPIStdin(configPath string) int {
	data, err := io.ReadAll(io.LimitReader(os.Stdin, maxAdminBody))
	if err != nil || len(strings.TrimSpace(string(data))) == 0 {
		fmt.Fprintln(os.Stderr, "stdin 需要 JSON 补丁")
		return 1
	}
	cfg, err := loadConfig(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "加载配置失败：%v\n", err)
		return 1
	}
	agent := &Agent{cfg: cfg, ql: newQLClient(cfg.QingLong), cfgPath: configPath}
	if err := applyOpenAPIPatch(agent, data); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	fmt.Println("OK")
	return 0
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
