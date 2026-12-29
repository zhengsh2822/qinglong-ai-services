package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
)

// 模型上下文增强：
//  1. 接口契约卡：告诉模型后端真实 query 参数、Joi 字段约束与启停路由（防止猜 keyword / isDisabled）；
//  2. 权限上下文：告知当前 Core 本地 allowedScopes 限制与绑定状态；
//  3. 相关目标预检索：用户发起操作指令时，Core 先只读预搜候选任务/环境变量，直接把真实 id 等上下文递给模型，
//     减少模型自己多轮瞎查的轮次与错误路径。

func openAPIContractCard() string {
	return `【青龙 OpenAPI 接口契约卡（必须严格遵循，不要猜参数名）】
1. open_api 参数：method/path/query/body。path 不带 /open 前缀（如 envs、crons）；body 必须是 JSON 对象（严禁字符串化 JSON 或数组；批量 ID 端点传 {"ids":[1,2]} 或 {"id":1}，Core 自动转换为面板要求的数字数组）。
2. 只读列表真实 query 参数（仅支持这些，不要乱传 keyword/isDisabled）：
   - 定时任务 GET crons：query 用 {"searchValue":"任务名关键词","page":1,"size":20}；返回列表元素含 id、name、command、schedule、isDisabled（isDisabled=true 表示禁用，false 表示启用；面板不支持按 isDisabled 过滤 query，筛选启用状态请取回列表后自行判断或用 crons/enable|disable 操作）。详情 GET crons/<id>，日志 GET crons/<id>/log。
   - 环境变量 GET envs：query 用 {"searchValue":"变量名关键词","page":1,"size":20}；返回 data 数组，字段 id、name、value、remarks、status（status=0 启用，status=1 禁用）。
3. 写接口字段白名单（白名单外字段面板一律报 is not allowed）：
   - PUT crons：body 带 id，改主定时用 schedule（如 {"method":"PUT","path":"crons","body":{"id":123,"schedule":"0 9,21 * * *"}}），Core 自动补原 command；【严禁在 PUT crons 传 isDisabled 或 status】；schedule 支持 5 段或 6 段 cron。定时启停单独用 PUT crons/enable 或 PUT crons/disable（body 传 {"ids":[123]}）。删除用 DELETE crons（body {"ids":[123]}）。
   - 【附加定时规则 extra_schedules】：主定时字段是 schedule（只有一个表达式）；任务的附加/额外定时规则字段是 extra_schedules（数组，每项形如 {"schedule":"0 10 * * *"}），不要把附加规则写进主 schedule！给任务「加一个/新增附加规则」时传 {"id":123,"extra_schedules":[{"schedule":"0 10 * * *"}]}，Core 会自动保留并合并原有附加规则去重追加，不会覆盖旧附加规则；若要修改全部附加规则传完整数组；传 {"extra_schedules":[]} 表示清空所有附加规则。
   - PUT envs：body 带 id，只改 name/value/remarks/labels（如 {"method":"PUT","path":"envs","body":{"id":123,"remarks":"新备注"}}），Core 自动补原 name/value；【严禁传 status/isDisabled】；变量启停单独用 PUT envs/enable 或 PUT envs/disable（body {"ids":[123]}）。新增 POST envs（body {"name":"...","value":"字符串值","remarks":"可选"}，Core 自动转对象数组）。删除用 DELETE envs（body {"ids":[123]}）。
   - 运行/停止定时任务优先调用内置 run_task / stop_task（带 id 和 name）。
4. 若下方已提供「预检索候选对象」且目标明确，请直接使用其中的真实 id 发起对应写工具调用，不要重复去查全量列表。`
}

func buildPermissionContext(ql QingLongConfig) string {
	var b strings.Builder
	b.WriteString("【当前 Core 权限上下文】\n")
	if ql.HasAppCredential() {
		b.WriteString("- 已绑定青龙 OpenAPI 应用（client_id 已配置），业务接口通过应用 token 访问 /open/*。\n")
	} else {
		b.WriteString("- 【重要】尚未绑定青龙 OpenAPI 应用 client_id/client_secret：所有写工具都会被 Core 拒绝执行。若用户要求修改，请直接提示用户在 Core 配置中绑定应用，不要反复尝试写调用。\n")
	}
	if len(ql.AllowedScopes) > 0 {
		reads := make([]string, 0)
		fulls := make([]string, 0)
		for _, s := range ql.AllowedScopes {
			if strings.HasSuffix(strings.ToLower(strings.TrimSpace(s)), ":read") {
				reads = append(reads, strings.SplitN(s, ":", 2)[0])
			} else {
				fulls = append(fulls, s)
			}
		}
		b.WriteString("- Core 本地 allowedScopes 上限（只能收窄）：允许资源 [" + strings.Join(fulls, ", ") + "]")
		if len(reads) > 0 {
			b.WriteString("；仅限只读 GET 的资源 [" + strings.Join(reads, ", ") + "]")
		}
		b.WriteString("。不要调用超出此本地范围的资源（会被本地策略拒绝）。\n")
	} else {
		b.WriteString("- 本地 allowedScopes 未做额外限制，权限跟随绑定应用自身的 scopes（若面板返回 401 暂无权限，按提示请用户去应用管理开启对应 scope，不要重试）。\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// trimSessionMessages 保留最近 maxKeep 条消息，并将首条对齐到 user 消息，
// 避免出现孤儿 tool 响应（没有对应 assistant tool_calls）导致模型 API 报 400。
func trimSessionMessages(msgs []map[string]any, maxKeep int) []map[string]any {
	if maxKeep <= 0 || len(msgs) <= maxKeep {
		return msgs
	}
	start := len(msgs) - maxKeep
	for start < len(msgs) && str(msgs[start]["role"]) != "user" {
		start++
	}
	if start >= len(msgs) {
		// 极端情况下窗口内没有 user（例如全是连续工具轮），退化为仅保留最后一条非 tool 起始
		return []map[string]any{msgs[len(msgs)-1]}
	}
	return msgs[start:]
}

var (
	reQuotedEntity = regexp.MustCompile(`[「"“']([^「」""“”'\n]{1,40})[」"”']`)
	reCronInText   = regexp.MustCompile(`\d{1,2}(?:/\d+)?(?:-\d+)?(?:,\d+(?:/\d+)?)*\s+\d{1,2}(?:/\d+)?(?:-\d+)?(?:,\d+(?:/\d+)?)*\s+\d{1,2}(?:\s+\d{1,2})?(?:\s+\d{1,2})?\s+\*?\d*\s*\*?\s*\d*`)
	reExplicitID   = regexp.MustCompile(`(?i)(?:id|编号)\s*[:：#=]?\s*(\d{2,})|(\d{3,})\s*(?:号)?(?:任务|变量)`)
	reTokenChunk   = regexp.MustCompile(`[\p{Han}A-Za-z0-9_.\-]{2,32}`)
	reAllDigits    = regexp.MustCompile(`^\d+$`)
	reEnvLikeIdent = regexp.MustCompile(`^(?:[A-Za-z][A-Z0-9_]{2,}|[A-Za-z0-9]+_[A-Za-z0-9_]+)$`)
)

// 意图停用词：从指令句里剥掉动作/资源通用词，剩下的才是目标名称关键词
var stopPhraseList = []string{
	"那就", "那就加", "顺便", "接着", "然后", "继续", "还有一个", "再来一个", "再来", "再",
	"附加定时规则", "附加规则", "额外定时规则", "额外规则", "附加", "额外", "规则",
	"一个", "一条", "某个", "某个任务", "每天", "每日", "每周", "每月",
	"早上", "上午", "中午", "下午", "晚上", "凌晨", "半夜", "点整", "点半", "点钟",
	"有没有", "到底有没有", "是否", "是不是", "告诉我", "告诉", "如实", "核实", "查询一下",
	"系统命令", "命令行", "命令", "指令", "面板", "控制台",
	"请帮我", "帮我", "帮忙", "麻烦", "请把", "给我", "把", "将", "一下", "一点点",
	"修改为", "修改成", "改成", "改为", "改成", "修改", "更新为", "更新成", "设置为", "设为", "设置成", "设置", "调整为", "调整成", "调成", "调整",
	"备注为", "备注改成", "备注", "定时任务", "定时时间", "定时", "执行时间", "时间", "任务", "脚本",
	"环境变量", "变量名", "变量值", "变量",
	"启用", "开启", "打开", "禁用", "停用", "关闭", "停止", "暂停", "开启它", "关掉",
	"删除掉", "删掉", "删除", "清掉", "清除", "运行一下", "运行", "执行一下", "执行", "跑一下", "跑一次", "跑", "新增", "添加", "创建",
	"改成多少", "改为多少", "多少", "现在", "当前", "一下", "这个", "那个", "刚才的", "刚才", "该", "此", "的", "了", "呢", "吧", "吗", "给我", "名称", "叫做", "名字叫",
}

var enStopWords = map[string]bool{
	"id": true, "IDs": true, "put": true, "post": true, "get": true, "delete": true,
	"open_api": true, "envs": true, "crons": true, "schedule": true, "remarks": true,
	"remark": true, "value": true, "name": true, "isdisabled": true, "status": true,
	"true": true, "false": true, "to": true, "set": true, "the": true, "and": true, "please": true,
}

func hasWriteOrRunIntent(text string) bool {
	for _, w := range []string{"改", "设置", "新增", "添加", "创建", "删除", "删", "启", "禁用", "停用", "停", "开", "关", "运行", "执行", "跑", "备注", "恢复"} {
		if strings.Contains(text, w) {
			return true
		}
	}
	return false
}

// extractPrefetchPlan 从用户消息中提取预检索计划（关键词与明确 ID），控制数量避免无谓请求。
type prefetchPlan struct {
	keywords []string // 用于 searchValue 模糊搜
	ids      []string // 明确提到的数字 ID
	wantEnv  bool
	wantCron bool
}

func buildPrefetchPlan(text string) prefetchPlan {
	p := prefetchPlan{wantEnv: true, wantCron: true}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || !hasWriteOrRunIntent(trimmed) {
		return p
	}

	// 只限定资源方向的意图，避免无关资源泛搜
	if strings.Contains(trimmed, "环境变量") || strings.Contains(trimmed, "变量") {
		p.wantCron = strings.Contains(trimmed, "定时") || strings.Contains(trimmed, "任务")
		p.wantEnv = true
	} else if strings.Contains(trimmed, "任务") || strings.Contains(trimmed, "定时") {
		p.wantCron = true
		p.wantEnv = false
	}

	// 1) 明确 ID 优先
	for _, m := range reExplicitID.FindAllStringSubmatch(trimmed, 4) {
		id := m[1]
		if id == "" {
			id = m[2]
		}
		p.ids = append(p.ids, id)
	}

	// 2) 引号内实体优先（用户特意标出的名字最可信）
	seen := map[string]bool{}
	addKw := func(k string) {
		k = strings.TrimSpace(k)
		r := []rune(k)
		if len(r) < 2 || len(r) > 28 || reAllDigits.MatchString(k) || seen[k] {
			return
		}
		low := strings.ToLower(k)
		if enStopWords[low] || strings.Contains(k, "*") || strings.Contains(k, ",") {
			return
		}
		// 过滤时间/分钟描述类词块（如「10点」「10分钟」「分」），不作为任务名去搜库
		if strings.Contains(k, "点") || strings.Contains(k, "分") || strings.Contains(k, "小时") {
			return
		}
		seen[k] = true
		p.keywords = append(p.keywords, k)
	}
	for _, m := range reQuotedEntity.FindAllStringSubmatch(trimmed, 4) {
		addKw(m[1])
	}

	// 3) 环境变量风格标识符（如 COOKIE_xxx、JD_COOKIE）单独优先
	rest := reCronInText.ReplaceAllString(trimmed, " ")
	for _, tok := range reTokenChunk.FindAllString(rest, -1) {
		if reEnvLikeIdent.MatchString(tok) && !enStopWords[strings.ToLower(tok)] {
			addKw(tok)
		}
	}

	// 4) 剥掉停用短语后提取中文/英文词块
	cleaned := rest
	for _, w := range stopPhraseList {
		cleaned = strings.ReplaceAll(cleaned, w, " ")
	}
	for _, tok := range reTokenChunk.FindAllString(cleaned, -1) {
		addKw(tok)
	}
	if len(p.keywords) > 3 {
		p.keywords = p.keywords[:3]
	}
	return p
}

// prefetchRelevantContext 按提取的关键词只读预搜候选对象，生成给模型的上下文文本。
// 只发 GET 只读请求（不触发任何写），并遵守 Core 本地 allowedScopes 对资源的可见范围。
func (a *Agent) prefetchRelevantContext(channel, publicSID, text string, reqScopes []string) string {
	plan := buildPrefetchPlan(text)
	if len(plan.ids) == 0 && len(plan.keywords) == 0 {
		return ""
	}
	allowedLocal := a.cfg.QingLong.AllowedScopes
	allowRoot := func(root string) bool {
		if checkScopesNarrowing(allowedLocal, root, http.MethodGet, "") != "" {
			return false
		}
		if checkScopesNarrowing(reqScopes, root, http.MethodGet, "") != "" {
			return false
		}
		return true
	}

	type cand struct {
		root  string
		id    string
		score int // name 直接包含关键词的排前面
		text  string
	}
	seenKey := map[string]bool{}
	items := make([]cand, 0, 12)

	addObj := func(root string, m map[string]any, matchedKw string) {
		id := str(m["id"])
		if id == "" {
			return
		}
		key := root + ":" + id
		if seenKey[key] {
			return
		}
		seenKey[key] = true
		name := firstString(m, "name")
		// 强相关校验：候选名称必须包含搜索关键词（至少 2 字连续子串），防止分词搜出一堆无关任务污染上下文
		if matchedKw != "" && !strings.Contains(strings.ToLower(name), strings.ToLower(matchedKw)) {
			return
		}
		score := 0
		if matchedKw != "" && strings.Contains(name, matchedKw) {
			score = 2
		} else if matchedKw != "" && strings.Contains(name, strings.ToLower(matchedKw)) {
			score = 1
		}
		if root == "envs" {
			st := "启用"
			if toInt(m["status"]) == 1 {
				st = "禁用"
			}
			vlen := len([]rune(str(m["value"])))
			items = append(items, cand{root: root, id: id, score: score, text: fmt.Sprintf(
				"- 环境变量：ID=%s，名称=%s，状态=%s，备注=%s，变量值=<已隐藏，长度 %d 字符>", id, name, st, str(m["remarks"]), vlen)})
		} else {
			st := "启用"
			if truthyBool(m["isDisabled"]) {
				st = "禁用"
			}
			cmd := truncateRunes(redactText(firstString(m, "command"), collectKnownSecrets(a.cfg)...), 60)
			items = append(items, cand{root: root, id: id, score: score, text: fmt.Sprintf(
				"- 定时任务：ID=%s，名称=%s，定时=%s，状态=%s，命令=%s", id, name, str(m["schedule"]), st, cmd)})
		}
	}

	// 明确 ID 直接查详情（最精准）
	for _, id := range plan.ids[:minInt(3, len(plan.ids))] {
		if allowRoot("crons") && (!plan.wantEnv || plan.wantCron) {
			if m := a.ql.lookupByID("crons", id); m != nil {
				addObj("crons", m, "")
			}
		}
		if allowRoot("envs") && (!plan.wantCron || plan.wantEnv) {
			if m := a.ql.lookupByID("envs", id); m != nil {
				addObj("envs", m, "")
			}
		}
	}

	// 关键词模糊搜（每个资源根最多发起 2 个 searchValue 查询）
	searchKwCount := 0
	for _, kw := range plan.keywords {
		if searchKwCount >= 3 {
			break
		}
		searchKwCount++
		q := map[string]string{"searchValue": kw, "page": "1", "size": "6", "limit": "6"}
		if plan.wantCron && allowRoot("crons") {
			if res, err := a.ql.doOpen(http.MethodGet, "/open/crons", q, nil); err == nil && res != nil {
				if list := extractList(mustUnmarshalAny(res.Raw)); len(list) > 0 {
					for i, it := range list {
						if m, ok := it.(map[string]any); ok {
							if i >= 5 {
								break
							}
							addObj("crons", m, kw)
						}
					}
				}
			}
		}
		if plan.wantEnv && allowRoot("envs") {
			if res, err := a.ql.doOpen(http.MethodGet, "/open/envs", q, nil); err == nil && res != nil {
				if list := extractList(mustUnmarshalAny(res.Raw)); len(list) > 0 {
					for i, it := range list {
						if m, ok := it.(map[string]any); ok {
							if i >= 5 {
								break
							}
							addObj("envs", m, kw)
						}
					}
				}
			}
		}
	}

	if len(items) == 0 {
		return ""
	}
	// 按匹配度排序（名称含关键词优先）
	sort.SliceStable(items, func(i, j int) bool { return items[i].score > items[j].score })
	if len(items) > 8 {
		items = items[:8]
	}
	lines := make([]string, 0, len(items))
	for _, it := range items {
		lines = append(lines, it.text)
	}
	a.logToolAudit(channel, publicSID, "", "context_prefetch", map[string]any{"keywords": plan.keywords, "ids": plan.ids}, "direct_read", http.StatusOK, 200, true,
		fmt.Sprintf("预检索注入 %d 个强相关候选上下文", len(lines)))
	return "【自动粗搜到的候选参考（仅作参考，需结合对话历史核实是否为用户目标）】\n" +
		strings.Join(lines, "\n") +
		"\n说明：若候选名称与用户明确指出的目标一致，可直接用其 ID 发起写调用；若只是口语承接或指代对话历史里提到的任务，请优先按对话历史中确定的目标调用 list_tasks/open_api 核实，不要仅凭此粗搜列表判断目标。"
}

func mustUnmarshalAny(raw string) any {
	var v any
	_ = json.Unmarshal([]byte(raw), &v)
	return v
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
