package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// QLClient 只走青龙面板官方 OpenAPI（/open/*），不调用 CLI、不拼 shell。
// 所有业务工具统一使用 OpenAPI 应用 token（clientId/clientSecret 换取），
// 绝不使用管理员密码登录会话或静态 token 执行写操作。
type QLClient struct {
	mu         sync.Mutex
	cfg        QingLongConfig
	token      string
	names      map[string]string // id -> 任务名缓存
	refreshMu  sync.Mutex        // 单 flight token 刷新锁
	http       *http.Client
	tokenCalls int // 统计换取 token 次数（用于测试验证 scope 不足不触发重登）
}

type qlHTTPResult struct {
	HTTPStatus int
	BizCode    int // 响应无 code 字段时为 -1
	Raw        string

	bizFailed  bool
	bizMessage string
}

// QLError 青龙调用错误（携带结构化信息供确认事件与审计使用）。
type QLError struct {
	HTTPStatus  int
	BizCode     int
	Message     string
	ScopeDenied bool
	NotBound    bool
	Root        string
	Method      string
}

func (e *QLError) Error() string {
	if e == nil {
		return ""
	}
	if e.ScopeDenied {
		return scopeDeniedMessage(e.Root, e.Method, e.Message)
	}
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("青龙接口返回异常（HTTP %d，code %d）", e.HTTPStatus, e.BizCode)
}

func newQLClient(cfg QingLongConfig) *QLClient {
	return &QLClient{
		cfg:   cfg,
		http:  &http.Client{Timeout: 60 * time.Second},
		names: map[string]string{},
	}
}

func (c *QLClient) UpdateConfig(cfg QingLongConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cfg.ClientID != c.cfg.ClientID || cfg.ClientSecret != c.cfg.ClientSecret {
		c.token = "" // 凭据变更，旧 token 立即作废
	}
	c.cfg = cfg
}

func (c *QLClient) snapshotConfig() QingLongConfig {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cfg
}

// networkErrSafe 剥离 *url.Error 里的完整 URL（换 token URL 的 query 含 client_secret，绝不能进错误/日志）。
func networkErrSafe(err error) error {
	if err == nil {
		return nil
	}
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return fmt.Errorf("网络请求失败（%s）：%v", uerr.Op, uerr.Err)
	}
	return fmt.Errorf("网络请求失败：%s", redactText(err.Error()))
}

// exchangeToken 向 GET {base}/open/auth/token?client_id=...&client_secret=... 换取应用 token。
func (c *QLClient) exchangeToken(cfg QingLongConfig) (string, error) {
	endpoint := cfg.EffectiveBaseURL() + "/open/auth/token?client_id=" +
		url.QueryEscape(cfg.ClientID) + "&client_secret=" + url.QueryEscape(cfg.ClientSecret)
	// 青龙 2.x 应用 token 接口是 GET，POST 会 404
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("构造 token 请求失败")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", networkErrSafe(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	redactedBody := redactText(string(data), cfg.ClientSecret)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("换取青龙应用 token 失败：HTTP %d %s", resp.StatusCode, truncateRunes(redactedBody, 200))
	}
	var parsed map[string]any
	if err := json.Unmarshal(data, &parsed); err != nil {
		return "", fmt.Errorf("青龙 token 响应不是合法 JSON")
	}
	if codeVal, ok := parsed["code"]; ok && toInt(codeVal) != 200 {
		msg, _ := parsed["message"].(string)
		return "", fmt.Errorf("换取青龙应用 token 业务失败（code=%v）：%s（请检查 client_id/client_secret 是否正确）", codeVal, redactText(msg, cfg.ClientSecret))
	}
	token := ""
	if d, ok := parsed["data"].(map[string]any); ok {
		if v, ok := d["token"].(string); ok {
			token = v
		}
	}
	if token == "" {
		// 兼容个别旧版把 token 放在顶层
		if v, ok := parsed["token"].(string); ok {
			token = v
		}
	}
	if token == "" {
		return "", fmt.Errorf("青龙 token 响应 data.token 为空（业务 code 非成功或凭据错误）")
	}
	return token, nil
}

// appToken 获取缓存的应用 token；force=true 时走单 flight 刷新（并发共用一个刷新结果）。
func (c *QLClient) appToken(force bool, usedToken string) (string, error) {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	c.mu.Lock()
	cached := c.token
	cfg := c.cfg
	c.mu.Unlock()

	if !cfg.HasAppCredential() {
		return "", &QLError{NotBound: true, Message: "请先在 Core 配置中绑定青龙 OpenAPI 应用（client_id/client_secret）"}
	}
	// 并发请求都在等这把锁：若前一个请求已经把旧 token 换成了新 token，直接复用，不再重复刷。
	if cached != "" && (!force || (usedToken != "" && cached != usedToken)) {
		return cached, nil
	}
	tok, err := c.exchangeToken(cfg)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	c.token = tok
	c.tokenCalls++
	c.mu.Unlock()
	return tok, nil
}

func (c *QLClient) tokenRefreshCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tokenCalls
}

// doOpen 统一请求青龙 /open/* 接口（禁止访问 /api/* 等管理员接口）。
// 返回原始结果与结构化错误；业务 code != 200 或 HTTP 非 2xx 都视为失败。
func (c *QLClient) doOpen(method, fullPath string, query map[string]string, body any) (*qlHTTPResult, error) {
	if !strings.HasPrefix(fullPath, "/open/") {
		return nil, fmt.Errorf("内部安全限制：禁止请求非 /open/ 路径")
	}
	method = strings.ToUpper(strings.TrimSpace(method))
	cfg := c.snapshotConfig()

	bearer := ""
	isAppToken := false
	if cfg.HasAppCredential() {
		isAppToken = true
	} else if method == httpMethodGet && strings.TrimSpace(cfg.Token) != "" {
		// 兼容只读 token：仅限显式配置的静态 token 做 GET 查询，写操作绝不用
		bearer = strings.TrimSpace(cfg.Token)
	} else {
		return nil, &QLError{
			NotBound: true, Method: method,
			Root:    strings.Split(strings.TrimPrefix(fullPath, "/open/"), "/")[0],
			Message: "请先在 Core 配置中绑定青龙 OpenAPI 应用（client_id/client_secret）。未绑定前写工具一律拒绝执行，绝不回退到管理员或静态 token 写面板。",
		}
	}

	allowRefreshRetry := isAppToken
	for attempt := 0; attempt < 2; attempt++ {
		if isAppToken {
			tok, err := c.appToken(attempt > 0, bearer)
			if err != nil {
				return nil, err
			}
			bearer = tok
		}

		res, err := c.doOnce(method, cfg.EffectiveBaseURL()+fullPath, query, body, bearer, cfg.ClientSecret)
		if err != nil {
			return nil, err
		}
		if rerr := res.err(); rerr != nil {
			var qerr *QLError
			if errors.As(rerr, &qerr) {
				if qerr.HTTPStatus == 401 && !qerr.ScopeDenied && allowRefreshRetry && isAppToken {
					allowRefreshRetry = false // 仅对真正的 token 失效重刷并重试一次
					continue
				}
				if qerr.ScopeDenied {
					qerr.Root = strings.Split(strings.TrimPrefix(fullPath, "/open/"), "/")[0]
					qerr.Method = method
				}
			}
			return nil, rerr
		}
		return res, nil
	}
	return nil, &QLError{HTTPStatus: 401, Message: "青龙 token 刷新后请求仍未通过认证", Method: method, Root: strings.Split(strings.TrimPrefix(fullPath, "/open/"), "/")[0]}
}

func (r *qlHTTPResult) err() error {
	if r == nil {
		return &QLError{Message: "无响应"}
	}
	// 由 doOnce 填充的隐藏字段判断
	if r.bizFailed {
		msg := r.bizMessage
		if msg == "" {
			msg = fmt.Sprintf("青龙接口业务失败（HTTP %d，code %d）", r.HTTPStatus, r.BizCode)
		}
		isScope := r.HTTPStatus == 401 && strings.Contains(msg, "暂无权限")
		// 业务体里 code=401 且 message 含暂无权限（HTTP 200 或 401 包装）同样视为 scope 不足
		if r.BizCode == 401 && strings.Contains(msg, "暂无权限") {
			isScope = true
		}
		return &QLError{
			HTTPStatus: r.HTTPStatus, BizCode: r.BizCode,
			Message: msg, ScopeDenied: isScope,
		}
	}
	return nil
}

func (c *QLClient) doOnce(method, baseEndpoint string, query map[string]string, body any, bearer, clientSecret string) (*qlHTTPResult, error) {
	endpoint := baseEndpoint
	if len(query) > 0 {
		q := url.Values{}
		for k, v := range query {
			if strings.TrimSpace(v) != "" {
				q.Set(k, v)
			}
		}
		if enc := q.Encode(); enc != "" {
			endpoint += "?" + enc
		}
	}
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("请求参数序列化失败：%w", err)
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequest(method, endpoint, reader)
	if err != nil {
		return nil, fmt.Errorf("构造请求失败")
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, networkErrSafe(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	raw := string(data)

	out := &qlHTTPResult{HTTPStatus: resp.StatusCode, BizCode: -1, Raw: raw}
	var parsed map[string]any
	if json.Unmarshal(data, &parsed) == nil {
		if codeVal, ok := parsed["code"]; ok {
			out.BizCode = toInt(codeVal)
		} else if scVal, ok := parsed["statusCode"]; ok {
			// 新版面板参数校验失败返回 {"statusCode":400,"message":"Validation failed","validation":{...}}
			out.BizCode = toInt(scVal)
		}
		msg := firstString(parsed, "message", "msg")
		// 提取 validation 里具体哪个字段报错（避免只给一句笼统的 Validation failed）
		if details := extractValidationMessages(parsed["validation"]); len(details) > 0 {
			detailStr := strings.Join(details, "；")
			if msg == "" || strings.EqualFold(msg, "Validation failed") {
				msg = "参数校验失败：" + detailStr
			} else {
				msg = msg + "（具体原因：" + detailStr + "）"
			}
		}
		httpOK := resp.StatusCode >= 200 && resp.StatusCode < 300
		bizOK := out.BizCode == -1 || out.BizCode == 200
		if !httpOK || !bizOK {
			out.bizFailed = true
			if msg == "" {
				msg = firstString(parsed, "error")
			}
			if msg == "" {
				msg = truncateRunes(redactText(raw, clientSecret, bearer), 200)
			}
			out.bizMessage = redactText(msg, clientSecret, bearer)
		}
	} else if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		out.bizFailed = true
		out.bizMessage = fmt.Sprintf("HTTP %d：%s", resp.StatusCode, truncateRunes(redactText(raw, clientSecret, bearer), 200))
	}
	return out, nil
}

// extractValidationMessages 从青龙 Joi validation 嵌套结构中提取具体报错（如 "\"value\" is required"）。
func extractValidationMessages(v any) []string {
	out := make([]string, 0, 3)
	seen := map[string]bool{}
	var walk func(x any)
	walk = func(x any) {
		if len(out) >= 3 {
			return
		}
		switch t := x.(type) {
		case map[string]any:
			if m, ok := t["message"].(string); ok && m != "" && !seen[m] {
				seen[m] = true
				out = append(out, m)
			}
			for _, k := range sortedKeys(t) {
				walk(t[k])
			}
		case []any:
			for _, item := range t {
				walk(item)
			}
		}
	}
	if v != nil {
		walk(v)
	}
	return out
}

// encodeArrayBodyEndpoint 把模型传的 JSON 对象编码为面板要求的「对象数组 body」端点（如 POST envs / POST dependencies）。
// 支持单对象直接展开或 {"items":[...]} 批量结构。
func encodeArrayBodyEndpoint(method, cleanPath string, bodyMap map[string]any) (any, bool) {
	if method != "POST" {
		return nil, false
	}
	switch cleanPath {
	case "envs", "dependencies":
		if items, ok := bodyMap["items"].([]any); ok {
			out := make([]any, 0, len(items))
			for _, it := range items {
				if m, ok := it.(map[string]any); ok {
					out = append(out, deepCopyMap(m))
				}
			}
			return out, true
		}
		return []any{deepCopyMap(bodyMap)}, true
	}
	return nil, false
}

func toInt(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(t))
		return n
	}
	return -1
}

func (c *QLClient) get(path string, query map[string]string, maxChars int) (string, error) {
	res, err := c.doOpen(http.MethodGet, path, query, nil)
	if err != nil {
		return "", err
	}
	return sanitize(res.Raw, maxChars), nil
}

// executeTool 执行内置工具，返回脱敏后的文本（供模型阅读）与原始 HTTP/业务元信息（供审计）。
func (c *QLClient) executeTool(name string, args map[string]any) (string, *qlHTTPResult, error) {
	switch name {
	case "server_status":
		return c.getText("/open/system", nil, 3000)
	case "list_tasks":
		res, err := c.doOpen(http.MethodGet, "/open/crons", map[string]string{
			"searchValue": str(args["search"]),
			"page":        def(str(args["page"]), "1"),
			"size":        def(str(args["limit"]), "20"),
		}, nil)
		if err != nil {
			return "", nil, err
		}
		c.cacheTaskNames(res.Raw)
		return sanitize(res.Raw, 3000), res, nil
	case "today_runs":
		return c.getText("/open/dashboard/top-count", nil, 3000)
	case "today_successes":
		return c.getText("/open/dashboard/successes", nil, 3000)
	case "today_failures":
		return c.getText("/open/dashboard/failures", nil, 3000)
	case "runtime_status":
		return c.getText("/open/dashboard/runtime", nil, 3000)
	case "task_trend":
		return c.getText("/open/dashboard/trend", map[string]string{
			"days": def(str(args["days"]), "7"),
		}, 3000)
	case "label_stats":
		return c.getText("/open/dashboard/labels", nil, 3000)
	case "task_instances":
		return c.getText("/open/crons/"+url.PathEscape(str(args["id"]))+"/instances", nil, 2000)
	case "list_envs":
		res, err := c.doOpen(http.MethodGet, "/open/envs", map[string]string{
			"searchValue": str(args["search"]),
			"page":        "1",
			"size":        def(str(args["limit"]), "50"),
			"limit":       def(str(args["limit"]), "50"),
		}, nil)
		if err != nil {
			return "", nil, err
		}
		return sanitize(res.Raw, 4000), res, nil
	case "list_scripts":
		return c.getText("/open/scripts/files", map[string]string{
			"limit": def(str(args["limit"]), "20"),
		}, 3000)
	case "task_log":
		res, err := c.doOpen(http.MethodGet, "/open/crons/"+url.PathEscape(str(args["id"]))+"/log", nil, nil)
		if err != nil {
			return "", nil, err
		}
		// 日志的结论/汇总通常在末尾，截断必须保留尾部（先脱敏再保留尾部）
		return truncateTail(sanitize(res.Raw, 0), 6000), res, nil
	case "list_logs":
		text, err := c.listLogs(str(args["keyword"]), intArg(args["limit"], 40))
		return text, nil, err
	case "read_log":
		text, err := c.readLog(str(args["file"]), str(args["keyword"]), str(args["date"]))
		return text, nil, err
	case "open_api":
		cleanMethod := strings.ToUpper(strings.TrimSpace(str(args["method"])))
		cleanPath, _, _ := normalizeOpenPath(str(args["path"]))
		qm, _ := args["query"].(map[string]any)
		bm, _ := args["body"].(map[string]any)
		res, err := c.callOpenAPI(cleanMethod, cleanPath, qm, bm)
		if err != nil {
			return "", res, err
		}
		return sanitize(res.Raw, 6000), res, nil
	case "run_task":
		id := str(args["id"])
		if _, err := c.doOpen(http.MethodPut, "/open/crons/run", nil, []any{toNumber(id)}); err != nil {
			return "", nil, err
		}
		// run 只代表请求已提交，补读最新日志辅助判断，不谎称「已完成」
		logText := ""
		for attempt := 0; attempt < 2; attempt++ {
			wait := 4 * time.Second
			if attempt > 0 {
				wait = 3 * time.Second
			}
			time.Sleep(wait)
			res, err := c.doOpen(http.MethodGet, "/open/crons/"+url.PathEscape(id)+"/log", nil, nil)
			if err == nil && res != nil && strings.TrimSpace(res.Raw) != "" {
				logText = truncateTail(sanitize(res.Raw, 0), 2000)
				break
			}
		}
		if logText == "" {
			return "任务运行请求已提交（青龙返回 accepted），但暂未读到最新日志；请稍后通过 task_log 查询实际运行结果。", nil, nil
		}
		return "任务运行请求已提交（青龙返回 accepted）。最新日志：\n" + logText, nil, nil
	case "stop_task":
		id := str(args["id"])
		if _, err := c.doOpen(http.MethodPut, "/open/crons/stop", nil,
			[]any{toNumber(id)}); err != nil {
			return "", nil, err
		}
		return "停止任务请求已提交（青龙返回 accepted，任务停止进度以后台实际状态为准）。", nil, nil
	}
	return "", nil, fmt.Errorf("未知工具：%s", name)
}

func (c *QLClient) getText(path string, q map[string]string, max int) (string, *qlHTTPResult, error) {
	res, err := c.doOpen(http.MethodGet, path, q, nil)
	if err != nil {
		return "", res, err
	}
	return sanitize(res.Raw, max), res, nil
}

// lookupByID 只读查询资源详情（绝不脱敏 value，仅供 Core 内部补齐执行参数与回读核对使用）。
func (c *QLClient) lookupByID(root, id string) map[string]any {
	id = strings.TrimSpace(id)
	if id == "" || !hasValidID(id) {
		return nil
	}
	// 优先 GET /open/{root}/{id}
	if res, err := c.doOpen(http.MethodGet, "/open/"+root+"/"+url.PathEscape(id), nil, nil); err == nil && res != nil {
		if m := extractObject(res.Raw); m != nil {
			return m
		}
	}
	// 回退列表查询匹配 id
	res, err := c.doOpen(http.MethodGet, "/open/"+root, map[string]string{"page": "1", "size": "200", "limit": "200"}, nil)
	if err != nil || res == nil {
		return nil
	}
	var parsed any
	if json.Unmarshal([]byte(res.Raw), &parsed) != nil {
		return nil
	}
	for _, item := range extractList(parsed) {
		if m, ok := item.(map[string]any); ok && str(m["id"]) == id {
			return m
		}
	}
	return nil
}

func (c *QLClient) findEnvsByName(name string) []map[string]any {
	res, err := c.doOpen(http.MethodGet, "/open/envs", map[string]string{"searchValue": name, "page": "1", "size": "50"}, nil)
	if err != nil || res == nil {
		return nil
	}
	var parsed any
	if json.Unmarshal([]byte(res.Raw), &parsed) != nil {
		return nil
	}
	out := make([]map[string]any, 0, 4)
	for _, item := range extractList(parsed) {
		if m, ok := item.(map[string]any); ok && strings.EqualFold(str(m["name"]), name) {
			out = append(out, m)
		}
	}
	return out
}

func extractObject(raw string) map[string]any {
	var m map[string]any
	if json.Unmarshal([]byte(raw), &m) != nil {
		return nil
	}
	if d, ok := m["data"].(map[string]any); ok {
		return d
	}
	if _, hasID := m["id"]; hasID {
		return m
	}
	return nil
}

// objectIDEndpoints 是后端 body="object-id" 的 PUT 端点。
var objectIDEndpoints = map[string]bool{
	"PUT crons": true, "PUT envs": true, "PUT apps": true,
	"PUT subscriptions": true, "PUT dependencies": true, "PUT crons/views": true,
}

// objectIDUpdateRequiredFields 直接对照青龙 2.25.0 后端 Joi schema（back/api/*.ts 与 validation/schedule.ts）：
// 只从原对象补齐「必填」字段，绝不把原对象里的其它可选/状态字段（isDisabled、status、scheduleType 等）塞回 PUT body。
var objectIDUpdateRequiredFields = map[string][]string{
	"crons":         {"command", "schedule"},
	"envs":          {"name", "value"},
	"apps":          {},
	"subscriptions": {"type", "url", "alias"},
	"dependencies":  {"name", "type"},
}

func (c *QLClient) mergeForUpdate(cleanPath, id string, patch map[string]any) map[string]any {
	merged := map[string]any{"id": toNumber(id)}
	// 模型显式传入的字段全部保留（预检已保证均为 Joi 允许字段）
	for k, v := range patch {
		merged[k] = v
	}
	// 只补齐 Joi 必填且模型未传的字段，值取自当前资源原快照
	missing := make([]string, 0, 3)
	for _, k := range objectIDUpdateRequiredFields[cleanPath] {
		if _, ok := patch[k]; !ok {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		root := strings.Split(cleanPath, "/")[0]
		if orig := c.lookupByID(root, id); orig != nil {
			for _, k := range missing {
				if v, ok := orig[k]; ok {
					merged[k] = v
				}
			}
		}
	}
	return merged
}

// callOpenAPI 按面板真实路由编码发送 open_api 请求（输入必须已通过 precheckOpenAPI）。
func (c *QLClient) callOpenAPI(method, cleanPath string, queryMap, bodyMap map[string]any) (*qlHTTPResult, error) {
	q := map[string]string{}
	for k, v := range queryMap {
		if s := str(v); s != "" {
			q[k] = s
		}
	}
	key := method + " " + cleanPath
	fullPath := "/open/" + cleanPath

	// PUT envs 批量 ids 明确支持的结构：{"ids":[1,2], ...变更字段}，Core 逐个执行并汇总真实结果
	if method == "PUT" && cleanPath == "envs" && hasValidIDs(bodyMap["ids"]) {
		ids := bodyMap["ids"].([]any)
		results := make([]string, 0, len(ids))
		failCount := 0
		var lastRes *qlHTTPResult
		for _, rawID := range ids {
			id := str(rawID)
			patch := map[string]any{}
			for k, v := range bodyMap {
				if k != "ids" {
					patch[k] = v
				}
			}
			merged := c.mergeForUpdate(cleanPath, id, patch)
			res, err := c.doOpen(method, fullPath, q, merged)
			lastRes = res
			if err != nil {
				failCount++
				results = append(results, fmt.Sprintf("ID %s：失败（%s）", id, err.Error()))
			} else {
				results = append(results, fmt.Sprintf("ID %s：成功", id))
			}
		}
		summary := fmt.Sprintf("批量更新环境变量完成：成功 %d 个，失败 %d 个。明细：%s",
			len(ids)-failCount, failCount, strings.Join(results, "；"))
		if failCount > 0 {
			return lastRes, &QLError{HTTPStatus: 200, BizCode: 200, Message: summary}
		}
		return lastRes, nil
	}

	var payload any
	if bodyMap != nil && len(bodyMap) > 0 {
		payload = deepCopyMap(bodyMap)
		if method == "POST" && (cleanPath == "crons" || cleanPath == "envs") {
			delete(payload.(map[string]any), "id")
		}
	}
	if encoded, ok := encodeArrayBodyEndpoint(method, cleanPath, bodyMap); ok {
		payload = encoded
	} else if idsArrayEndpoints[key] {
		rawIDs := firstNonNil(bodyMap["ids"], bodyMap["id"], queryMap["ids"], queryMap["id"])
		payload = toIDList(rawIDs)
		for _, k := range []string{"id", "ids"} {
			delete(q, k)
		}
	} else if objectIDEndpoints[key] {
		id := str(firstNonNil(bodyMap["id"], queryMap["id"]))
		if id != "" {
			patch := deepCopyMap(bodyMap)
			delete(patch, "id")
			payload = c.mergeForUpdate(cleanPath, id, patch)
		}
	}
	return c.doOpen(method, fullPath, q, payload)
}

type logEntry struct {
	key  string
	size int64
}

// logFiles 把 /open/logs 的目录树压成扁平文件列表（按 key 倒序，最新在前）。
func (c *QLClient) logFiles() ([]logEntry, error) {
	res, err := c.doOpen(http.MethodGet, "/open/logs", nil, nil)
	if err != nil {
		return nil, err
	}
	raw := res.Raw
	var root struct {
		Data []struct {
			Children []struct {
				Key  string `json:"key"`
				Size int64  `json:"size"`
			} `json:"children"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(raw), &root) != nil {
		return nil, fmt.Errorf("日志列表解析失败")
	}
	entries := make([]logEntry, 0, 64)
	for _, dir := range root.Data {
		for _, file := range dir.Children {
			if file.Key == "" {
				continue
			}
			entries = append(entries, logEntry{key: file.Key, size: file.Size})
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].key > entries[j].key })
	return entries, nil
}

// listLogs 列出日志文件，支持 keyword 过滤。
func (c *QLClient) listLogs(keyword string, limit int) (string, error) {
	all, err := c.logFiles()
	if err != nil {
		return "", err
	}
	entries := make([]logEntry, 0, len(all))
	for _, e := range all {
		if keyword != "" && !strings.Contains(e.key, keyword) {
			continue
		}
		entries = append(entries, e)
	}
	if limit <= 0 || limit > 200 {
		limit = 40
	}
	total := len(entries)
	if len(entries) > limit {
		entries = entries[:limit]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "共 %d 个日志文件（按时间倒序，展示 %d 条）：\n", total, len(entries))
	for _, e := range entries {
		fmt.Fprintf(&b, "%s  (%d 字节)\n", e.key, e.size)
	}
	return b.String(), nil
}

// findLog 按任务名/日期找最新匹配的日志文件。
func (c *QLClient) findLog(keyword, date string) string {
	entries, err := c.logFiles()
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if keyword != "" && !strings.Contains(e.key, keyword) {
			continue
		}
		if date != "" && !strings.Contains(e.key, date) {
			continue
		}
		return e.key
	}
	return ""
}

// readLog 读指定日志正文；file 为空时用 keyword/date 自动找最新匹配。
func (c *QLClient) readLog(file, keyword, date string) (string, error) {
	file = strings.TrimPrefix(strings.TrimSpace(file), "/")
	if file == "" {
		file = c.findLog(keyword, date)
		if file == "" {
			return "没有找到匹配的日志文件，请换一个 keyword 或 date（如 2026-11-13）。", nil
		}
	}
	dir, name := "", file
	if i := strings.LastIndex(file, "/"); i >= 0 {
		dir, name = file[:i], file[i+1:]
	}
	res, err := c.doOpen(http.MethodGet, "/open/logs/detail",
		map[string]string{"path": dir, "file": name}, nil)
	if err != nil {
		return "", err
	}
	var out struct {
		Data string `json:"data"`
	}
	if json.Unmarshal([]byte(res.Raw), &out) != nil {
		return "", fmt.Errorf("日志内容解析失败")
	}
	if strings.TrimSpace(out.Data) == "" {
		return "（日志为空）", nil
	}
	return "读取：" + file + "\n" + truncateTail(sanitize(out.Data, 0), 6000), nil
}

func toolDefs() []ToolDef {
	emptySchema := map[string]any{
		"type":       "object",
		"properties": map[string]any{},
		"required":   []string{},
	}
	makeSchema := func(props map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		return map[string]any{"type": "object", "properties": props, "required": required}
	}
	stringProp := map[string]any{"type": "string"}
	intProp := map[string]any{"type": "integer", "minimum": 1}

	makeTool := func(name, desc string, params map[string]any) ToolDef {
		return ToolDef{Type: "function", Function: FunctionDef{
			Name: name, Description: desc, Parameters: params,
		}}
	}

	return []ToolDef{
		makeTool("server_status", "读取青龙面板系统信息与当前状态。", emptySchema),
		makeTool("list_tasks", "按任务名称模糊搜索「任务定义」列表。只在定位某个脚本/任务或查看任务配置时用；不要用它回答「今天运行了哪些任务」。",
			makeSchema(map[string]any{"search": stringProp, "page": intProp, "limit": intProp})),
		makeTool("today_runs", "今日运行次数最多的任务 Top 列表。用户问「今天运行了哪些任务/今天跑了什么」时必须优先用它。", emptySchema),
		makeTool("today_successes", "今日成功执行的任务明细。", emptySchema),
		makeTool("today_failures", "今日失败任务明细（按失败次数降序）。", emptySchema),
		makeTool("runtime_status", "实时运行态：运行中/排队中的任务、24 小时未运行的任务。", emptySchema),
		makeTool("task_trend", "近 N 日任务执行趋势。", makeSchema(map[string]any{"days": intProp})),
		makeTool("label_stats", "按标签统计的任务执行情况。", emptySchema),
		makeTool("task_instances", "指定任务的运行实例列表。", makeSchema(map[string]any{"id": stringProp}, "id")),
		makeTool("list_envs", "列出环境变量元数据（值已脱敏）。", makeSchema(map[string]any{"search": stringProp, "limit": intProp})),
		makeTool("list_scripts", "列出脚本与目录元数据，不读取正文。", makeSchema(map[string]any{"limit": intProp})),
		makeTool("task_log", "读取指定任务的最新运行日志正文（不是日志文件清单，只保留尾部）。用户问「某任务跑了什么/成功失败原因」时用它。",
			makeSchema(map[string]any{"id": stringProp}, "id")),
		makeTool("list_logs", "列出青龙的日志文件（按时间倒序），用于查找历史某次运行的日志。keyword 可过滤任务名。",
			makeSchema(map[string]any{"keyword": stringProp, "limit": intProp})),
		makeTool("read_log", "读取日志正文（保留尾部）。file 可留空，改传 keyword（任务名/脚本名）与 date（如 2026-11-13）自动找最新匹配的日志；file 与 keyword 至少给一个。",
			makeSchema(map[string]any{"file": stringProp, "keyword": stringProp, "date": stringProp})),
		makeTool("open_api", `通用青龙 OpenAPI 请求，仅在现有工具覆盖不到时用（订阅、应用、依赖、配置等）。
参数严格为 method/path/query/body：path 不带 /open 前缀（如 envs、crons），query 为可选 object，body 为可选 JSON 对象（严禁字符串化 JSON 或直接传数组）。
写请求（POST/PUT/DELETE）必须通过确认卡片由用户确认后才会执行，未确认前绝不会修改面板。
严禁把修改环境变量或定时任务参数写成需要 command 的其它接口或 system/command-run 等命令执行接口（这些接口在黑名单中，调用会被本地拦截）。
常用端点与 body 格式（body 一律传对象）：
- 环境变量：POST envs 新增传单个对象 {name:"变量名", value:"变量值字符串", remarks:"可选备注"}（Core 会自动转成青龙 2.25+ 要求的对象数组发送；批量新增多个变量传 {"items":[{"name":"A","value":"v1"},{"name":"B","value":"v2"}]}，value 传字符串不要传数组）；PUT envs 只改 name/value/remarks（必填 id，改备注传 {id, remarks}，改值传 {id, value}，禁止在 PUT envs 传 status/isDisabled）；启用/禁用环境变量改用 PUT envs/enable、PUT envs/disable（body 传 {"ids":[id]}）；删除用 DELETE envs（body 传 {"ids":[id]}）。
- 定时任务：POST crons（必填 name、command、schedule）；PUT crons 改主定时用 schedule（传 {id, schedule:"0 21 * * *"}，Core 自动补原 command，禁止传 isDisabled/status）；【附加定时规则】用 extra_schedules 数组（[{"schedule":"0 10 * * *"}]），新增附加规则直接传你要加的那条即可，Core 自动保留原有附加规则合并去重追加，传 [] 清空全部附加规则，不要把附加规则写进主 schedule；启停用 PUT crons/enable、PUT crons/disable（{"ids":[id]}）；运行/停止优先用 run_task/stop_task。
- 其它批量 ID 端点（subscriptions/run、subscriptions/stop、subscriptions/disable、subscriptions/enable、dependencies/reinstall、dependencies/cancel）同样传对象 {"ids":[1,2]}，Core 会按面板端点自动转换为所需数组格式。
若只知道变量名/任务名不知道 id，必须先调 list_envs / list_tasks 或 GET envs/crons 查清楚再改，匹配到多个同名时用候选让用户指明。`,
			makeSchema(map[string]any{
				"method": stringProp,
				"path":   stringProp,
				"query":  map[string]any{"type": "object"},
				"body":   map[string]any{"type": "object"},
			}, "method", "path")),
		makeTool("run_task", "运行一个定时任务。调用时必须把任务名称放进 name，便于用户确认；需要用户确认后才会执行。",
			makeSchema(map[string]any{"id": intProp, "name": stringProp}, "id")),
		makeTool("stop_task", "停止一个定时任务。调用时必须把任务名称放进 name，便于用户确认；需要用户确认后才会执行。",
			makeSchema(map[string]any{"id": intProp, "name": stringProp}, "id")),
	}
}

func requiresConfirmation(name string) bool {
	return name == "run_task" || name == "stop_task"
}

// cacheTaskNames 从 list_tasks 结果中缓存 id -> 任务名，供确认卡片使用。
func (c *QLClient) cacheTaskNames(raw string) {
	var root any
	if err := json.Unmarshal([]byte(raw), &root); err != nil {
		return
	}
	items := extractList(root)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.names == nil {
		c.names = map[string]string{}
	}
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id := firstString(m, "id", "_id")
		name := firstString(m, "name")
		if id != "" && name != "" {
			c.names[id] = name
		}
	}
}

// taskName 先查缓存，未命中再向青龙查单个任务。
func (c *QLClient) taskName(id string) string {
	if id == "" {
		return ""
	}
	c.mu.Lock()
	name := c.names[id]
	c.mu.Unlock()
	if name != "" {
		return name
	}
	if m := c.lookupByID("crons", id); m != nil {
		if n := firstString(m, "name"); n != "" {
			return n
		}
	}
	return ""
}

func parseCandidates(raw string) []Candidate {
	var root any
	if err := json.Unmarshal([]byte(raw), &root); err != nil {
		return nil
	}
	items := extractList(root)
	out := make([]Candidate, 0, 8)
	for _, item := range items {
		if len(out) >= 8 {
			break
		}
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id := firstString(m, "id", "_id")
		title := firstString(m, "name", "command")
		if title == "" {
			title = id
		}
		parts := make([]string, 0, 2)
		if v := firstString(m, "status"); v != "" {
			parts = append(parts, "状态="+v)
		}
		if v := firstString(m, "schedule"); v != "" {
			parts = append(parts, v)
		}
		if v := firstString(m, "remarks"); v != "" {
			parts = append(parts, truncateRunes(v, 30))
		}
		out = append(out, Candidate{ID: id, Title: title, Subtitle: strings.Join(parts, " · ")})
	}
	return out
}

func extractList(root any) []any {
	m, ok := root.(map[string]any)
	if !ok {
		if list, ok := root.([]any); ok {
			return list
		}
		return nil
	}
	if list, ok := m["data"].([]any); ok {
		return list
	}
	if d, ok := m["data"].(map[string]any); ok {
		if list, ok := d["data"].([]any); ok {
			return list
		}
	}
	return nil
}

// sanitize 工具输出脱敏：统一走 redactText + rune 安全截断。
func sanitize(raw string, maxChars int) string {
	text := redactText(raw)
	return truncateRunes(text, maxChars)
}

func truncate(s string, max int) string {
	return truncateRunes(s, max)
}

// truncateTail 保留尾部：日志的结论/汇总通常在最后，不能砍尾。
func truncateTail(s string, maxRunes int) string {
	runes := []rune(s)
	if maxRunes <= 0 || len(runes) <= maxRunes {
		return s
	}
	return fmt.Sprintf("…(前面 %d 字符已省略)\n", len(runes)-maxRunes) +
		string(runes[len(runes)-maxRunes:])
}

func intArg(v any, fallback int) int {
	switch t := v.(type) {
	case int:
		return t
	case float64:
		return int(t)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(t)); err == nil {
			return n
		}
	}
	return fallback
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			switch t := v.(type) {
			case string:
				if t != "" {
					return t
				}
			case float64:
				return strconv.FormatFloat(t, 'f', -1, 64)
			}
		}
	}
	return ""
}

func str(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int:
		return strconv.Itoa(t)
	case bool:
		return strconv.FormatBool(t)
	default:
		return fmt.Sprint(t)
	}
}

func def(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

func toNumber(s string) any {
	if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
		return n
	}
	return s
}
