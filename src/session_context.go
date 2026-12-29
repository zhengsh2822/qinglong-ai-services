package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// 会话上下文持久化与「焦点对象」锚点：
// 解决两大导致模型失忆的真实场景：
//  1. App 重进 AI 页新建 RemoteAgentBackend 导致 sessionId 变化（首句传空串）、或 Core 重启导致内存 sessions 清空；
//  2. 工具返回长列表 JSON 让模型分不清用户说的「它/这个任务/再加一条附加规则」指哪一个。

type focusTarget struct {
	Kind   string `json:"kind"` // crons / envs
	ID     string `json:"id"`
	Name   string `json:"name"`
	Detail string `json:"detail"`
}

type channelContextSnapshot struct {
	Messages  []map[string]any `json:"messages"`
	Focus     *focusTarget     `json:"focus,omitempty"`
	Recent    []focusTarget    `json:"recent,omitempty"`
	UpdatedAt int64            `json:"updatedAt"` // 毫秒
}

const contextInheritWindow = 30 * time.Minute

func (a *Agent) initSessionContextStore(auditPath string) {
	a.channelSnaps = map[string]channelContextSnapshot{}
	a.snapPath = filepath.Join(filepath.Dir(auditPath), "sessions.json")
	data, err := os.ReadFile(a.snapPath)
	if err == nil {
		_ = json.Unmarshal(data, &a.channelSnaps)
	}
	// 清理过期快照（超过 24 小时的不加载进内存，避免占用）
	now := time.Now().UnixMilli()
	for k, snap := range a.channelSnaps {
		if now-snap.UpdatedAt > 24*3600*1000 {
			delete(a.channelSnaps, k)
		}
	}
}

// inheritChannelContextIfNew 在 session 尚无历史时，若该渠道近 30 分钟内存在活跃上下文快照则自动接续。
// 调用方须持有 s.mu。
func (a *Agent) inheritChannelContextIfNew(channel string, s *Session) bool {
	if len(s.messages) > 0 {
		return false
	}
	a.snapMu.Lock()
	snap, ok := a.channelSnaps[channel]
	a.snapMu.Unlock()
	if !ok || len(snap.Messages) == 0 {
		return false
	}
	if time.Since(time.UnixMilli(snap.UpdatedAt)) > contextInheritWindow {
		return false
	}
	s.messages = trimSessionMessages(deepCopyMessagesSlice(snap.Messages), 30)
	if snap.Focus != nil {
		f := *snap.Focus
		s.focus = &f
	}
	s.recent = append([]focusTarget(nil), snap.Recent...)
	return true
}

// persistSessionSnapshot 将当前会话历史（最近 30 条）与焦点写入渠道快照并落盘 0600。
// 调用方须持有 s.mu。
func (a *Agent) persistSessionSnapshot(channel string, s *Session) {
	if a.snapPath == "" {
		return
	}
	snap := channelContextSnapshot{
		Messages:  deepCopyMessagesSlice(trimSessionMessages(s.messages, 30)),
		Focus:     s.focus,
		Recent:    append([]focusTarget(nil), s.recent...),
		UpdatedAt: time.Now().UnixMilli(),
	}
	a.snapMu.Lock()
	a.channelSnaps[channel] = snap
	data, err := json.Marshal(a.channelSnaps)
	a.snapMu.Unlock()
	if err == nil {
		_ = writeFileAtomic(a.snapPath, data, 0o600)
		_ = os.Chmod(a.snapPath, 0o600)
	}
}

func deepCopyMessagesSlice(in []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(in))
	for _, m := range in {
		out = append(out, deepCopyMap(m))
	}
	return out
}

func isResetContextText(text string) bool {
	for _, kw := range []string{"清空上下文", "清空记忆", "清除上下文", "重置上下文", "重置对话", "重新开始对话", "忘掉刚才", "开启新话题"} {
		if strings.Contains(text, kw) {
			return true
		}
	}
	return false
}

func (a *Agent) resetSessionContextLocked(channel string, s *Session) {
	s.messages = nil
	s.focus = nil
	s.recent = nil
	a.persistSessionSnapshot(channel, s)
}

// trackFocusFromToolCall 根据工具调用识别本次涉及的「具体单个对象」并更新会话焦点与近期对象列表。
// 只针对明确 id 的操作（查详情、日志、写操作、run/stop），普通列表搜索不抢占当前焦点。
func (a *Agent) trackFocusFromToolCall(s *Session, name string, args map[string]any, resultText string) {
	kind, ids := extractTargetRefsFromArgs(name, args)
	if kind == "" || len(ids) == 0 {
		// 列表搜索：把结果记入近期候选列表供「另一个」参考，不抢占当前焦点
		if name == "list_tasks" {
			s.recordListCandidates("crons", resultText)
		} else if name == "list_envs" {
			s.recordListCandidates("envs", resultText)
		}
		return
	}
	for i, id := range ids {
		if i >= 3 {
			break
		}
		ft := a.describeTarget(kind, id)
		if ft == nil {
			continue
		}
		// 列表中最后一个具体目标作为当前焦点（通常是最新明确指定的那个）
		fcopy := *ft
		s.focus = &fcopy
		s.upsertRecent(*ft)
	}
}

func (a *Agent) describeTarget(kind, id string) *focusTarget {
	id = strings.TrimSpace(id)
	if id == "" || !hasValidID(id) {
		return nil
	}
	m := a.ql.lookupByID(kind, id)
	if m == nil {
		name := ""
		if kind == "crons" {
			name = a.ql.taskName(id)
		}
		return &focusTarget{Kind: kind, ID: id, Name: name, Detail: ""}
	}
	name := firstString(m, "name")
	if kind == "envs" {
		st := "启用"
		if toInt(m["status"]) == 1 {
			st = "禁用"
		}
		return &focusTarget{Kind: kind, ID: id, Name: name, Detail: fmt.Sprintf("备注「%s」，状态%s（值已隐藏，长度 %d）", str(m["remarks"]), st, len([]rune(str(m["value"]))))}
	}
	st := "启用"
	if truthyBool(m["isDisabled"]) {
		st = "禁用"
	}
	exList := normalizeExtraScheduleStrings(m["extra_schedules"])
	exDesc := "无"
	if len(exList) > 0 {
		exDesc = strings.Join(exList, ", ")
	}
	return &focusTarget{Kind: kind, ID: id, Name: name, Detail: fmt.Sprintf("主定时 %s，附加规则(%d条)：%s，状态%s", str(m["schedule"]), len(exList), exDesc, st)}
}

func (s *Session) upsertRecent(ft focusTarget) {
	out := make([]focusTarget, 0, len(s.recent)+1)
	out = append(out, ft)
	for _, r := range s.recent {
		if r.Kind == ft.Kind && r.ID == ft.ID {
			continue
		}
		out = append(out, r)
	}
	if len(out) > 4 {
		out = out[:4]
	}
	s.recent = out
}

func (s *Session) recordRecentCandidate(kind, id, name string) {
	if id == "" {
		return
	}
	for _, r := range s.recent {
		if r.Kind == kind && r.ID == id {
			return // 已在近期列表中，不重复插入覆盖顺序
		}
	}
	s.recent = append(s.recent, focusTarget{Kind: kind, ID: id, Name: name})
	if len(s.recent) > 4 {
		s.recent = s.recent[:4]
	}
}

// extractTargetRefsFromArgs 从工具参数中解析明确的对象类型与 id 列表。
func extractTargetRefsFromArgs(name string, args map[string]any) (string, []string) {
	switch name {
	case "run_task", "stop_task", "task_log", "task_instances":
		id := strings.TrimSpace(str(args["id"]))
		if hasValidID(id) {
			return "crons", []string{id}
		}
		return "", nil
	case "open_api":
		method := strings.ToUpper(strings.TrimSpace(str(args["method"])))
		cleanPath, root, err := normalizeOpenPath(str(args["path"]))
		if err != nil || (root != "crons" && root != "envs") {
			return "", nil
		}
		bm, _ := args["body"].(map[string]any)
		qm, _ := args["query"].(map[string]any)
		// 排除纯列表查询 GET crons / GET envs（无具体路径段 id 且无 body id）
		if method == "GET" && cleanPath == root {
			return "", nil
		}
		ids := make([]string, 0, 3)
		add := func(v any) {
			s := strings.TrimSpace(str(v))
			if hasValidID(s) && !containsStr(ids, s) {
				ids = append(ids, s)
			}
		}
		if bm != nil {
			add(bm["id"])
		}
		if qm != nil {
			add(qm["id"])
		}
		segs := strings.Split(cleanPath, "/")
		for _, seg := range segs[1:] {
			if hasValidID(seg) {
				add(seg)
			}
		}
		return root, ids
	}
	return "", nil
}

func (s *Session) recordListCandidates(kind string, raw string) {
	var root any
	if json.Unmarshal([]byte(raw), &root) != nil {
		return
	}
	items := extractList(root)
	for i, it := range items {
		if i >= 4 {
			break
		}
		if m, ok := it.(map[string]any); ok {
			s.recordRecentCandidate(kind, str(m["id"]), firstString(m, "name"))
		}
	}
}

// buildFocusContext 生成注入 system 的「当前对话焦点与指代解析规则」。
// 调用方须持有 s.mu。
func (a *Agent) buildFocusContext(s *Session) string {
	if s.focus == nil && len(s.recent) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("【当前对话焦点与上下文锚点（理解指代词的关键依据）】\n")
	if s.focus != nil {
		kindName := "定时任务"
		if s.focus.Kind == "envs" {
			kindName = "环境变量"
		}
		detail := ""
		if s.focus.Detail != "" {
			detail = "，" + s.focus.Detail
		}
		fmt.Fprintf(&b, "- 当前焦点对象：%s「%s」（ID %s%s）。\n", kindName, s.focus.Name, s.focus.ID, detail)
	}
	if len(s.recent) > 1 {
		parts := make([]string, 0, len(s.recent))
		for i, r := range s.recent {
			kn := "任务"
			if r.Kind == "envs" {
				kn = "变量"
			}
			parts = append(parts, fmt.Sprintf("%d.%s「%s」(ID %s)", i+1, kn, r.Name, r.ID))
		}
		b.WriteString("- 最近讨论/涉及过的对象（由近及远）：" + strings.Join(parts, "；") + "\n")
	}
	b.WriteString("- 指代规则：用户说「它/这个/这个任务/刚才那个/给它加一条附加规则/再改一下」且未明确给出新名称时，默认指【当前焦点对象】，直接用其 ID 调用工具（如 open_api PUT crons 带此 id），【不要】要求用户重新发一遍精准名称；若用户明确说「另一个/第二个」则对应上面列表序号或从近期对象中选择切换。")
	return b.String()
}

// updateFocusAfterConfirm 在确认执行完成后更新会话焦点对象详情并落盘快照（网络查询在锁外完成）。
func (a *Agent) updateFocusAfterConfirm(rec *pendingRecord) {
	if rec == nil || rec.Status == "done" && rec.ResultType != eventMessage {
		return
	}
	_, ids := extractTargetRefsFromArgs(rec.ToolName, map[string]any{
		"method": rec.ExecArguments["method"], "path": rec.ExecArguments["path"], "body": rec.ExecArguments["body"],
	})
	if rec.ToolName == "run_task" || rec.ToolName == "stop_task" {
		ids = []string{str(rec.ExecArguments["id"])}
	}
	if len(ids) == 0 {
		return
	}
	kind := strings.Split(str(firstNonEmptyStr(rec.ExecArguments["path"], "crons")), "/")[0]
	if rec.ToolName == "run_task" || rec.ToolName == "stop_task" {
		kind = "crons"
	}
	if kind != "crons" && kind != "envs" {
		kind = "crons"
	}
	ft := a.describeTarget(kind, ids[0])
	if ft == nil {
		return
	}
	a.mu.Lock()
	s := a.sessions[rec.SessionKey]
	a.mu.Unlock()
	if s == nil {
		return
	}
	s.mu.Lock()
	fcopy := *ft
	s.focus = &fcopy
	s.upsertRecent(*ft)
	a.persistSessionSnapshot(rec.Channel, s)
	s.mu.Unlock()
}

func firstNonEmptyStr(vals ...any) string {
	for _, v := range vals {
		if s := strings.TrimSpace(str(v)); s != "" {
			return s
		}
	}
	return ""
}

// parseClientHistory 解析 App 可选传入的 history 字段。
// provided=false 表示未传（走服务端会话记忆）；provided=true 时以客户端当前会话快照为准（空数组即清空会话）。
// 安全约束：只接受 role=user/assistant 的纯文本，丢弃 system/tool/伪造 tool_calls，防外部注入。
func parseClientHistory(raw []byte) ([]map[string]any, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	trim := strings.TrimSpace(string(raw))
	if trim == "" || trim == "null" {
		return nil, false
	}
	var arr []map[string]any
	if json.Unmarshal(raw, &arr) != nil {
		return nil, false
	}
	out := make([]map[string]any, 0, len(arr))
	for _, m := range arr {
		role := strings.ToLower(strings.TrimSpace(str(m["role"])))
		if role != "user" && role != "assistant" {
			continue
		}
		content, ok := m["content"].(string)
		if !ok || strings.TrimSpace(content) == "" {
			continue
		}
		out = append(out, map[string]any{"role": role, "content": truncateRunes(content, 2000)})
	}
	out = trimSessionMessages(out, 30)
	return out, true
}

// buildClientHistoryFocusHint 在 App 显式提供 history 时生成辅助参考锚点（优先级低于 App 真实对话历史）。
func (a *Agent) buildClientHistoryFocusHint(s *Session) string {
	if s.focus == nil {
		return ""
	}
	kindName := "定时任务"
	if s.focus.Kind == "envs" {
		kindName = "环境变量"
	}
	return fmt.Sprintf("【辅助焦点参考】服务端记录用户最近操作的对象是：%s「%s」（ID %s，%s）。若上方对话记录中用户最近明确了其他目标，以对话记录为准；若对话里使用「它/这个」未指明，可参考此 ID。", kindName, s.focus.Name, s.focus.ID, s.focus.Detail)
}
