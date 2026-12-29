package main

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// openAPIRoots 是 open_api 允许访问的资源根白名单（严格按安全规范收口）。
var openAPIRoots = map[string]bool{
	"crons": true, "subscriptions": true, "apps": true, "envs": true,
	"configs": true, "scripts": true, "dependencies": true, "system": true,
	"dashboard": true, "logs": true, "user": true, "auth": true,
	"health": true,
}

// openAPIBlacklist 禁止前缀（完全匹配或前缀后紧跟 /）。
// 包含规范强制 7 项 + 同类高危项（命令停止、面板自更新/重载、密钥重置、GET 有副作用的导入）。
var openAPIBlacklist = []string{
	"system/auth/reset",
	"system/command-run",
	"system/data/import",
	"system/data/export",
	"system/config/global-ssh-key",
	"user/init",
	"user/two-factor/deactivate",
	// 同类风险收口：防止模型绕过环境变量/任务权限或执行破坏性系统操作
	"system/command-stop",
	"system/update",
	"system/update-check",
	"system/reload",
	"update/reload",
	"update/system",
	"update/data",
	"crons/import", // 真实后端中该 GET 会触发任务导入（写副作用），不能当只读放行
	"user/login",
	"user/logout",
}

var (
	openPathRe = regexp.MustCompile(`^[A-Za-z0-9_\-]+(/[A-Za-z0-9_\-:]+)*$`)
	cronPartRe = regexp.MustCompile(`^[0-9A-Za-z*,/\-?LW#]+$`)
	paramSegRe = regexp.MustCompile(`^:([A-Za-z0-9_]+)$`)
)

// openAPIPutAllowedFields 对照青龙 2.25.0 后端 Joi schema（back/api/*.ts 与 validation/schedule.ts）。
// 预检在弹确认卡前拦截 Joi 白名单外字段（is not allowed），回喂模型当轮纠正。
var openAPIPutAllowedFields = map[string]map[string]bool{
	"envs": {
		"id": true, "value": true, "name": true, "remarks": true, "labels": true,
	},
	"crons": {
		"id": true, "name": true, "command": true, "schedule": true, "labels": true,
		"sub_id": true, "extra_schedules": true, "task_before": true, "task_after": true,
		"log_name": true, "skip_if_pending": true, "max_queue_wait": true,
		"catchup_seconds": true, "allow_multiple_instances": true, "work_dir": true,
	},
	"apps": {
		"id": true, "name": true, "scopes": true,
	},
	"subscriptions": {
		"id": true, "type": true, "schedule": true, "interval_schedule": true, "name": true,
		"url": true, "whitelist": true, "blacklist": true, "branch": true, "dependences": true,
		"pull_type": true, "pull_option": true, "schedule_type": true, "extensions": true,
		"sub_before": true, "sub_after": true, "alias": true, "proxy": true,
		"autoAddCron": true, "autoDelCron": true,
	},
	"dependencies": {
		"id": true, "name": true, "type": true, "remark": true,
	},
}

// idsArrayEndpoints 是后端 Joi/控制器要求「JSON 数组 body」的端点（来源：ql CLI 路由元数据 body:"ids"）。
// 模型侧 open_api 的 body schema 始终是 object，统一传 {"ids":[...]} 或 {"id":...}，
// Core 在发往面板时按此清单精确对齐为数组 body，既守住 schema 又保证面板收到正确格式。
var idsArrayEndpoints = map[string]bool{
	"PUT crons/run": true, "PUT crons/stop": true, "PUT crons/disable": true,
	"PUT crons/enable": true, "PUT crons/pin": true, "PUT crons/unpin": true,
	"PUT crons/views/disable": true, "PUT crons/views/enable": true,
	"PUT subscriptions/run": true, "PUT subscriptions/stop": true,
	"PUT subscriptions/disable": true, "PUT subscriptions/enable": true,
	"PUT envs/disable": true, "PUT envs/enable": true, "PUT envs/pin": true, "PUT envs/unpin": true,
	"PUT dependencies/reinstall": true, "PUT dependencies/cancel": true,
	"DELETE crons": true, "DELETE crons/views": true, "DELETE subscriptions": true,
	"DELETE apps": true, "DELETE envs": true, "DELETE dependencies": true,
	"DELETE dependencies/force": true,
}

func normalizeOpenMethod(method string) (string, error) {
	m := strings.ToUpper(strings.TrimSpace(method))
	switch m {
	case "GET", "POST", "PUT", "DELETE":
		return m, nil
	default:
		return "", fmt.Errorf("不支持的 method：%s（仅允许 GET/POST/PUT/DELETE）", method)
	}
}

// normalizeOpenPath 规范化 path：去前导 /、去 open/ 前缀、去尾部 /，拒绝路径穿越与外部 URL。
func normalizeOpenPath(rawPath string) (string, string, error) {
	p := strings.TrimSpace(rawPath)
	for strings.HasPrefix(p, "/") {
		p = p[1:]
	}
	if strings.HasPrefix(p, "open/") {
		p = strings.TrimPrefix(p, "open/")
	}
	p = strings.TrimRight(p, "/")
	if p == "" {
		return "", "", fmt.Errorf("path 不能为空（示例：envs、crons）")
	}
	// 显式特征拦截（正则也会拦，这里给出更明确原因）
	if strings.Contains(p, "..") || strings.Contains(p, "\\") || strings.Contains(p, "://") ||
		strings.Contains(p, "?") || strings.Contains(p, "%") || strings.Contains(p, "#") {
		return "", "", fmt.Errorf("path 含非法字符或路径穿越/外部 URL 特征，已本地拒绝")
	}
	if !openPathRe.MatchString(p) {
		return "", "", fmt.Errorf("path 格式不合法（仅允许字母/数字/下划线/短横线分段）：%s", truncateRunes(p, 80))
	}
	root := p
	if i := strings.IndexByte(p, '/'); i >= 0 {
		root = p[:i]
	}
	if !openAPIRoots[root] {
		return "", "", fmt.Errorf("path 根资源 %s 不在白名单内（允许：crons, subscriptions, apps, envs, configs, scripts, dependencies, system, dashboard, logs, user, auth, health）", root)
	}
	return p, root, nil
}

func isBlacklistedPath(cleanPath string) bool {
	for _, b := range openAPIBlacklist {
		if cleanPath == b || strings.HasPrefix(cleanPath, b+"/") {
			return true
		}
	}
	// apps/:id/reset-secret 重置密钥，段级拦截
	segs := strings.Split(cleanPath, "/")
	for _, s := range segs {
		if s == "reset-secret" {
			return true
		}
	}
	return false
}

// precheckOpenAPI 本地预检 open_api 参数（不发任何面板请求、不创建 pending）。
// 返回规范化后的 method、cleanPath、queryMap、bodyMap（均非 nil）以及错误。
func precheckOpenAPI(methodRaw, pathRaw string, query, body any) (method, cleanPath, root string, queryMap, bodyMap map[string]any, err error) {
	method, err = normalizeOpenMethod(methodRaw)
	if err != nil {
		return
	}
	cleanPath, root, err = normalizeOpenPath(pathRaw)
	if err != nil {
		return
	}
	if isBlacklistedPath(cleanPath) {
		err = fmt.Errorf("该接口不允许 AI 调用（命中安全黑名单 %s），本次未向面板发送任何请求", cleanPath)
		return
	}

	queryMap = map[string]any{}
	if query != nil {
		qm, ok := query.(map[string]any)
		if !ok {
			err = fmt.Errorf("query 必须是 JSON 对象（object），不能是字符串或数组")
			return
		}
		queryMap = deepCopyMap(qm)
	}
	bodyMap = map[string]any{}
	if body != nil {
		bm, ok := body.(map[string]any)
		if !ok {
			err = fmt.Errorf("body 必须是 JSON 对象（Map），不能是字符串化 JSON 或数组；批量 ID 端点请传对象 {\"ids\":[1,2]}，由 Core 自动按面板格式转换")
			return
		}
		bodyMap = deepCopyMap(bm)
	}

	// path 中的 :param 占位符：用 body/query 里对应值替换（兼容路由手册 crons/:id 写法）
	if strings.Contains(cleanPath, ":") {
		segs := strings.Split(cleanPath, "/")
		for i, seg := range segs {
			if m := paramSegRe.FindStringSubmatch(seg); m != nil {
				pname := m[1]
				val := firstNonNil(queryMap[pname], bodyMap[pname])
				if pname == "id" {
					val = firstNonNil(val, queryMap["id"], bodyMap["id"])
				}
				sv := strings.TrimSpace(str(val))
				if sv == "" || strings.ContainsAny(sv, "/: ") {
					err = fmt.Errorf("path 含路由占位符 %s，但未提供具体参数值（请在 path 中写真实 ID 或在 query/body 提供 %s）", seg, pname)
					return
				}
				segs[i] = sv
			}
		}
		cleanPath = strings.Join(segs, "/")
	}

	if method == httpMethodGet {
		return
	}

	// 写请求必填预检
	switch {
	case method == "POST" && cleanPath == "envs":
		if itemsRaw, ok := bodyMap["items"]; ok {
			// 明确支持的批量新增结构：{"items":[{"name":...,"value":...},...]}，Core 转成面板对象数组
			items, isArr := itemsRaw.([]any)
			if !isArr || len(items) == 0 || len(items) > 100 {
				err = fmt.Errorf("POST envs 批量新增时 body.items 必须是非空数组（1~100 项），每项为含 name/value 的对象")
				return
			}
			for i, item := range items {
				m, isM := item.(map[string]any)
				if !isM || strings.TrimSpace(str(m["name"])) == "" || strings.TrimSpace(str(m["value"])) == "" {
					err = fmt.Errorf("POST envs 批量新增第 %d 项缺少非空 name 或 value", i+1)
					return
				}
			}
		} else {
			name := strings.TrimSpace(str(bodyMap["name"]))
			valStr, isStr := bodyMap["value"].(string)
			if name == "" || !isStr || strings.TrimSpace(valStr) == "" {
				err = fmt.Errorf("POST envs 新增环境变量必须提供非空字符串 name 和 value（value 传字符串值本身；批量新增请用 {\"items\":[...]} 对象结构，Core 会自动转换为面板数组格式）")
				return
			}
		}
	case method == "POST" && cleanPath == "dependencies":
		// 依赖新增后端同样要求对象数组 body；支持单对象或 {"items":[...]}
		if itemsRaw, ok := bodyMap["items"]; ok {
			if _, isArr := itemsRaw.([]any); !isArr {
				err = fmt.Errorf("POST dependencies 的 items 必须是对象数组")
				return
			}
		} else if strings.TrimSpace(str(bodyMap["name"])) == "" {
			err = fmt.Errorf("POST dependencies 新增依赖必须提供非空 name（以及 type 等）")
			return
		}
	case method == "PUT" && cleanPath == "envs":
		if !hasValidID(bodyMap["id"]) && !hasValidIDs(bodyMap["ids"]) {
			// 允许模型只给 name 时由上层只读解析 id；这里先放过有非空 name 的情况，其余拦截
			if strings.TrimSpace(str(bodyMap["name"])) == "" {
				err = fmt.Errorf("PUT envs 修改环境变量必须包含目标环境变量 id（或明确批量 ids）；若不知道 id，请先调用 list_envs 或 GET envs 查询后再改")
				return
			}
		}
	case method == "PUT" && cleanPath == "envs":
		if !hasValidID(bodyMap["id"]) && !hasValidIDs(bodyMap["ids"]) {
			// 允许模型只给 name 时由上层只读解析 id；这里先放过有非空 name 的情况，其余拦截
			if strings.TrimSpace(str(bodyMap["name"])) == "" {
				err = fmt.Errorf("PUT envs 修改环境变量必须包含目标环境变量 id（或明确批量 ids）；若不知道 id，请先调用 list_envs 或 GET envs 查询后再改")
				return
			}
		}
	case method == "POST" && cleanPath == "crons":
		if strings.TrimSpace(str(bodyMap["name"])) == "" || strings.TrimSpace(str(bodyMap["command"])) == "" ||
			strings.TrimSpace(str(bodyMap["schedule"])) == "" {
			err = fmt.Errorf("POST crons 新增定时任务必须包含非空 name、command、schedule")
			return
		}
	case method == "PUT" && cleanPath == "crons":
		if !hasValidID(bodyMap["id"]) {
			err = fmt.Errorf("PUT crons 修改定时任务 body 必须含合法任务 id；若不知道 id，请先调用 list_tasks 查询，不要直接猜 id 或把修改请求发到其它接口")
			return
		}
		if len(bodyMap) < 2 {
			err = fmt.Errorf("PUT crons 除 id 外必须至少包含一个待修改字段（如 schedule、name、isDisabled）")
			return
		}
	}

	// POST 创建端点的 Joi 字段白名单（与 PUT 共用字段集合，去掉 id）
	if method == "POST" && (cleanPath == "crons" || cleanPath == "envs") {
		for _, k := range sortedKeys(bodyMap) {
			if cleanPath == "envs" && k == "items" {
				continue
			}
			if k == "id" || !openAPIPutAllowedFields[cleanPath][k] {
				if (cleanPath == "envs" && (k == "status" || k == "isDisabled")) || (cleanPath == "crons" && (k == "isDisabled" || k == "status")) {
					err = fmt.Errorf("POST %s 不支持启停字段 %q（Joi 会拒绝）。如需创建后默认禁用/启用，请先创建再调用 PUT %s/disable 或 PUT %s/enable（body 传 {\"ids\":[新id]}）", cleanPath, k, cleanPath, cleanPath)
					return
				}
				if k == "id" {
					continue // POST 自动分配 id，兼容模型多带 id 时忽略
				}
				err = fmt.Errorf("POST %s 不支持字段 %q（青龙 Joi 校验会拒绝），请去掉该字段后重试", cleanPath, k)
				return
			}
		}
	}

	// PUT object-id 端点：Joi 字段白名单预检（拦截 status / isDisabled 等非法字段，在弹卡前纠正模型）
	if method == "PUT" {
		if allowed, ok := openAPIPutAllowedFields[cleanPath]; ok {
			for _, k := range sortedKeys(bodyMap) {
				if allowed[k] {
					continue
				}
				idList := strings.Join(collectTargetIDs(cleanPath, queryMap, bodyMap), ", ")
				if cleanPath == "envs" && (k == "status" || k == "isDisabled") {
					err = fmt.Errorf("PUT envs 不支持字段 %s（启用/禁用环境变量请改用 PUT envs/enable 或 PUT envs/disable，body 传对象 {\"ids\":[%s]}）", k, idList)
					return
				}
				if cleanPath == "crons" && (k == "isDisabled" || k == "status") {
					err = fmt.Errorf("PUT crons 不支持字段 %s（启用/禁用定时任务请改用 PUT crons/enable 或 PUT crons/disable，body 传对象 {\"ids\":[%s]}，不要把改启停与改 schedule 混在一个请求里）", k, idList)
					return
				}
				allowedList := make([]string, 0, len(allowed))
				for ak := range allowed {
					allowedList = append(allowedList, ak)
				}
				sort.Strings(allowedList)
				err = fmt.Errorf("PUT %s 不支持字段 %q（青龙 Joi 白名单只允许：%s），请去掉该字段后重新调用", cleanPath, k, strings.Join(allowedList, ", "))
				return
			}
			if cleanPath == "apps" {
				if scopes, ok := bodyMap["scopes"].([]any); ok {
					for _, s := range scopes {
						if str(s) == "apps" {
							err = fmt.Errorf("修改应用 scopes 时不能包含 apps 自身权限（面板限制不允许给应用授 apps scope）")
							return
						}
					}
				}
			}
		}
	}

	// 附加定时规则 extra_schedules 预检（支持传数组或单个表达式字符串，格式必须为合法 cron）
	if bodyMap["extra_schedules"] != nil {
		rawEx := bodyMap["extra_schedules"]
		if _, isStr := rawEx.(string); !isStr {
			if _, isArr := rawEx.([]any); !isArr {
				err = fmt.Errorf("extra_schedules 格式应为数组，如 [{\"schedule\":\"0 10 * * *\"}]；新增一条附加规则也请放在数组里传")
				return
			}
		}
		for _, ex := range normalizeExtraScheduleStrings(rawEx) {
			if !validCronExpr(ex) {
				err = fmt.Errorf("附加定时规则 extra_schedules 中的表达式 %q 不合法（支持 5 段或 6 段 cron）", ex)
				return
			}
		}
		if len(normalizeExtraScheduleStrings(rawEx)) == 0 {
			if s, ok := rawEx.(string); ok && strings.TrimSpace(s) != "" {
				err = fmt.Errorf("extra_schedules 字符串内容无法识别为 cron 表达式")
				return
			}
		}
	}
	// 常见错误字段名友好纠正提示
	for _, wrongK := range []string{"extraSchedule", "extraSchedules", "extra_schedule"} {
		if bodyMap[wrongK] != nil {
			err = fmt.Errorf("附加定时规则的正确字段名是 extra_schedules（不是 %s），格式为数组 [{\"schedule\":\"...\"}]；不要把附加规则写到主定时 schedule 字段", wrongK)
			return
		}
	}

	// cron 表达式格式校验（PUT crons 与 POST crons，5 段或 6 段）
	if (cleanPath == "crons" || cleanPath == "crons/status") && bodyMap["schedule"] != nil {
		sch := strings.TrimSpace(str(bodyMap["schedule"]))
		if !validCronExpr(sch) {
			err = fmt.Errorf("schedule cron 表达式不合法：%q。青龙支持 5 段（分 时 日 月 周）或 6 段（秒 分 时 日 月 周，推荐与面板一致的 6 段）", truncateRunes(sch, 60))
			return
		}
	}

	// DELETE 必须有明确目标 ID（path 具体数字段 / body.id(s) / query.id(s)），禁止全量删除
	if method == "DELETE" {
		if !hasExplicitDeleteTarget(cleanPath, queryMap, bodyMap) {
			err = fmt.Errorf("DELETE %s 必须明确指定删除目标 id（支持 body.id / body.ids / query.id / query.ids），禁止无目标全量删除", cleanPath)
			return
		}
		// 对 ids 端点，如果模型把 id 放在 query 或 path，也归并到 body.ids 方便执行与摘要去重
		if idsArrayEndpoints[method+" "+cleanPath] {
			if _, ok := bodyMap["ids"]; !ok {
				if v := firstNonNil(bodyMap["id"], queryMap["ids"], queryMap["id"]); v != nil {
					bodyMap["ids"] = toIDList(v)
				}
			}
		}
	}
	return
}

func hasValidID(v any) bool {
	s := strings.TrimSpace(str(v))
	if s == "" {
		return false
	}
	// 拒绝布尔、map、数组等被 str 转成奇怪字符串的值
	switch v.(type) {
	case map[string]any, []any, bool:
		return false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return err == nil && n > 0
}

func hasValidIDs(v any) bool {
	list, ok := v.([]any)
	if !ok || len(list) == 0 || len(list) > 200 {
		return false
	}
	for _, item := range list {
		if !hasValidID(item) {
			return false
		}
	}
	return true
}

func toIDList(v any) []any {
	if list, ok := v.([]any); ok {
		out := make([]any, 0, len(list))
		for _, item := range list {
			out = append(out, toNumber(str(item)))
		}
		return out
	}
	return []any{toNumber(str(v))}
}

func hasExplicitDeleteTarget(cleanPath string, queryMap, bodyMap map[string]any) bool {
	if hasValidID(bodyMap["id"]) || hasValidIDs(bodyMap["ids"]) ||
		hasValidID(queryMap["id"]) || hasValidIDs(queryMap["ids"]) {
		return true
	}
	// 检查 path 最后一段是否为具体 ID（非 :param，非纯资源名）
	segs := strings.Split(cleanPath, "/")
	if len(segs) >= 2 {
		last := segs[len(segs)-1]
		if last != "labels" && last != "log" && last != "files" && last != "detail" && last != "force" {
			if hasValidID(last) {
				return true
			}
		}
	}
	return false
}

func validCronExpr(s string) bool {
	fields := strings.Fields(s)
	if len(fields) != 5 && len(fields) != 6 {
		return false
	}
	for _, f := range fields {
		if !cronPartRe.MatchString(f) {
			return false
		}
	}
	return true
}

func firstNonNil(vals ...any) any {
	for _, v := range vals {
		if v == nil {
			continue
		}
		if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
			continue
		}
		return v
	}
	return nil
}

// checkScopesNarrowing 检查 allowedScopes / 请求可选 scopes（只能收窄不能放宽）。
func checkScopesNarrowing(scopes []string, cleanPath string, method string, sourceLabel string) string {
	if len(scopes) == 0 {
		return ""
	}
	root := cleanPath
	if i := strings.IndexByte(root, '/'); i >= 0 {
		root = root[:i]
	}
	// 只读查询还允许 dashboard/logs 等按资源匹配
	for _, raw := range scopes {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == "" {
			continue
		}
		if s == "*" || s == "all" {
			return ""
		}
		parts := strings.SplitN(s, ":", 2)
		r := parts[0]
		if r != root {
			continue
		}
		if len(parts) == 1 || parts[1] == "*" {
			return "" // 形如 envs：拥有该资源完整 scope
		}
		if parts[1] == "read" && method == httpMethodGet {
			return ""
		}
	}
	return fmt.Sprintf("%s 未包含资源 %s 的%s权限（本地 scopes 仅作收窄，不放宽绑定应用权限）",
		sourceLabel, root, map[bool]string{true: "只读", false: "写入"}[method == httpMethodGet])
}

func resourceDisplayName(root string) string {
	names := map[string]string{
		"envs": "环境变量", "crons": "定时任务", "subscriptions": "订阅",
		"apps": "应用", "configs": "配置", "scripts": "脚本",
		"dependencies": "依赖", "system": "系统", "dashboard": "面板看板",
		"logs": "日志", "user": "用户", "auth": "认证", "health": "健康状态",
	}
	if n, ok := names[root]; ok {
		return n
	}
	return root
}

func scopeActionLabel(method string) string {
	if method == httpMethodGet {
		return "读取权限"
	}
	return "写权限"
}

// scopeDeniedMessage 生成验收要求的可行动中文提示（同时覆盖规范两种表述关键词）。
func scopeDeniedMessage(root, method, upstreamMsg string) string {
	resName := resourceDisplayName(root)
	permShort := root + " 写权限"
	if method == httpMethodGet {
		permShort = root + " 读取权限"
	}
	msg := fmt.Sprintf("当前绑定的 OpenAPI 应用缺少所需权限（应用缺少 %s，即%s %s）：青龙返回「%s」。请到青龙面板『系统设置/应用管理』（青龙应用管理）为绑定的应用开启对应权限后重试。",
		permShort, resName, scopeActionLabel(method), upstreamMsg)
	if strings.Contains(upstreamMsg, "暂无权限") {
		// 保证文本里明确出现「应用缺少 envs 写权限，请到青龙应用管理开启」的关键连续语义
		msg = fmt.Sprintf("应用缺少 %s，请到青龙应用管理开启（面板路径：系统设置/应用管理，资源类型：%s %s）。当前绑定的 OpenAPI 应用缺少所需权限，青龙返回「%s」。本次未重登刷新 token，请到面板开启权限后重试。",
			permShort, resName, scopeActionLabel(method), upstreamMsg)
	}
	return msg
}

func normalizeArgsSignature(toolName string, args map[string]any) string {
	// map key 排序由 encoding/json 保证，直接序列化即可得到稳定签名
	return toolName + ":" + mustJSON(args)
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
