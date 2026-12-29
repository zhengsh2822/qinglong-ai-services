package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// MCP Server：把青龙工具按 Model Context Protocol 暴露出去，
// 让 Cursor / Claude Code / Cherry Studio 等 MCP 客户端直接调用青龙能力。
//
// 传输：Streamable HTTP（POST /mcp 单次 JSON-RPC 请求/响应，不开 SSE 长连接）。
// 方法：initialize / ping / tools/list / tools/call；
// resources/list、prompts/list 返回空列表，避免客户端探测时判定服务端异常。
//
// 兼容行为与 App 端 agent_mcp_server.dart 保持一致：
// 版本回显、通知 202、GET 405 降级、DELETE 200、CORS 放开。
type MCPHandler struct {
	agent *Agent
}

func (h *MCPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Headers",
		"Content-Type, Accept, Mcp-Session-Id, MCP-Protocol-Version")
	w.Header().Set("Access-Control-Allow-Methods", "POST, GET, DELETE, OPTIONS")

	switch r.Method {
	case http.MethodOptions:
		// CORS 预检
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodDelete:
		// 会话终止：本服务无状态，直接确认
		w.WriteHeader(http.StatusOK)
		return
	case http.MethodGet:
		// 客户端探测 SSE 长连接：本服务只做请求-响应，回 405 让其降级为 POST
		w.Header().Set("Allow", "POST, OPTIONS, DELETE")
		http.Error(w, "SSE stream not supported, use POST", http.StatusMethodNotAllowed)
		return
	case http.MethodPost:
		// 继续处理
	default:
		w.Header().Set("Allow", "POST, OPTIONS, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeRPCError(w, nil, -32700, "parse error")
		return
	}

	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(data, &req); err != nil {
		writeRPCError(w, nil, -32700, "invalid json")
		return
	}

	// 通知（notifications/initialized 等）无 id：按规范回 202 空体。
	// 回 JSON-RPC 响应会让严格客户端判定握手失败。
	if len(req.ID) == 0 || strings.HasPrefix(req.Method, "notifications/") {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	var result any
	switch req.Method {
	case "initialize":
		result = mcpInitialize(req.Params)
	case "ping":
		result = map[string]any{}
	case "tools/list":
		result = map[string]any{"tools": mcpToolDefs()}
	case "tools/call":
		result = h.mcpToolCall(req.Params, r)
	case "resources/list":
		result = map[string]any{"resources": []any{}}
	case "resources/templates/list":
		result = map[string]any{"resourceTemplates": []any{}}
	case "prompts/list":
		result = map[string]any{"prompts": []any{}}
	case "logging/setLevel":
		result = map[string]any{}
	default:
		writeRPCError(w, req.ID, -32601, "method not found: "+req.Method)
		return
	}

	writeRPCResult(w, req.ID, result)
}

// mcpInitialize 回显客户端请求的协议版本。
// 固定写死某一版会让另一侧的客户端直接判定版本不兼容、中止握手。
func mcpInitialize(params json.RawMessage) map[string]any {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(params, &p)
	pv := p.ProtocolVersion
	if pv == "" {
		pv = "2025-06-18"
	}
	return map[string]any{
		"protocolVersion": pv,
		"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
		"serverInfo": map[string]any{
			"name":    "qinglong-agent",
			"version": "1.0.0",
		},
		"instructions": "青龙面板工具集。调用 tools/list 查看可用能力。",
	}
}

func mcpTextResult(text string, isErr bool) map[string]any {
	res := map[string]any{
		"content": []any{map[string]any{"type": "text", "text": text}},
	}
	if isErr {
		res["isError"] = true
	}
	return res
}

// mcpToolCall MCP 工具调用入口：与 App 渠道走同一套预检、确认状态机、幂等消费与审计。
// 写工具默认绝不直接执行：先创建服务端冻结 pending，返回编号与说明，经 confirm_action 确认后才执行。
func (h *MCPHandler) mcpToolCall(params json.RawMessage, r *http.Request) any {
	var p struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	_ = json.Unmarshal(params, &p)
	if p.Arguments == nil {
		p.Arguments = map[string]any{}
	}
	if h.agent == nil || h.agent.ql == nil {
		return mcpTextResult("服务未就绪", true)
	}

	channel := "mcp"
	if r != nil {
		if ch := r.Header.Get("X-Agent-Channel"); strings.TrimSpace(ch) != "" {
			channel = normalizeChannel(ch)
		}
	}
	sessionID := ""
	if r != nil {
		sessionID = strings.TrimSpace(r.Header.Get("Mcp-Session-Id"))
	}
	if sessionID == "" {
		sessionID = "mcp-default"
	}
	sessionKey := channel + ":" + sessionID

	// 1) MCP 专用确认工具：与 /v1/agent/confirm 完全同一执行路径
	if p.Name == "confirm_action" {
		actionID := strings.TrimSpace(str(p.Arguments["actionId"]))
		if actionID == "" {
			actionID = strings.TrimSpace(str(p.Arguments["id"]))
		}
		if actionID == "" {
			return mcpTextResult("缺少必填参数 actionId", true)
		}
		approved := true
		if v, ok := p.Arguments["approved"]; ok {
			approved = truthyBool(v)
		}
		_, ev := h.agent.ConfirmInChannel(channel, sessionID, PendingAction{ID: actionID}, approved)
		return mcpTextResult(ev.Text, ev.Type == eventError)
	}
	if p.Name == "list_pending" {
		items := h.agent.pending.listPending(20)
		if len(items) == 0 {
			return mcpTextResult("当前没有待确认的操作。", false)
		}
		var b strings.Builder
		b.WriteString("当前待确认操作（均未执行）：\n")
		for i, it := range items {
			fmt.Fprintf(&b, "%d. actionId=%s（编号 %s）\n   %s\n   过期时间：%s\n",
				i+1, it.ID, it.Code, it.Summary, time.UnixMilli(it.ExpiresAt).Format("15:04:05"))
		}
		return mcpTextResult(b.String(), false)
	}

	// 2) 业务工具：本地预检（含 scopes 收窄、黑名单、白名单、必填字段、未绑定硬拒）
	if preErr, _ := h.agent.precheckToolCall(parsedCall{ID: "mcp", Name: p.Name, Arguments: p.Arguments}, nil); preErr != nil {
		h.agent.logToolAudit(channel, sessionID, "", p.Name, p.Arguments, "denied_policy", 0, 0, false, preErr.Error())
		return mcpTextResult("本地校验未通过（未执行任何面板请求）："+preErr.Error(), true)
	}

	// 3) 写操作：默认必须确认
	if requiresConfirmationCall(parsedCall{Name: p.Name, Arguments: p.Arguments}) {
		m, cp, _, _, _ := extractOpenMeta(parsedCall{Name: p.Name, Arguments: p.Arguments})
		if !h.agent.cfg.QingLong.AutoApproveAllowed(channel, p.Name, cp, m) {
			publicArgs, execArgs, summary := h.agent.prepareAction(p.Name, p.Arguments)
			ttl := h.agent.cfg.QingLong.ConfirmTTL()
			rec, _, _ := h.agent.pending.createOrReuseItem(ttl, channel, sessionKey, sessionID, p.Name, publicArgs, execArgs, summary)
			h.agent.logToolAudit(channel, sessionID, rec.ID, rec.ToolName, rec.Arguments, "pending_created", 0, 0, true, "MCP 写操作进入待确认："+rec.Summary)
			msg := fmt.Sprintf("尚未执行（写操作必须经人工确认，MCP 不会自动放行写面板请求）。\n变更摘要：%s\n动作 ID：%s（短编号 %s）\n确认有效期：%d 分钟。\n确认执行请调用工具 confirm_action，参数 {\"actionId\":\"%s\",\"approved\":true}；放弃执行传 approved:false。也可在 App 远程服务对应会话中确认。\n在用户明确确认前，面板数据不会发生任何变化。",
				rec.Summary, rec.ID, rec.Code, int(ttl/time.Minute), rec.ID)
			return mcpTextResult(msg, false)
		}
	}

	// 4) 只读或显式配置免确认直执：走统一工具执行并写脱敏审计
	out, qres, err := h.agent.ql.executeTool(p.Name, p.Arguments)
	decision := "direct_read"
	if requiresConfirmationCall(parsedCall{Name: p.Name, Arguments: p.Arguments}) {
		decision = "user_approved"
	}
	isErr := false
	if err != nil {
		out = toolFailureText(err)
		isErr = true
		var qerr *QLError
		if errors.As(err, &qerr) && qerr.ScopeDenied {
			decision = "denied_scope"
		}
	}
	httpStatus, bizCode := resultMeta(qres, err)
	h.agent.logToolAudit(channel, sessionID, "", p.Name, p.Arguments, decision, httpStatus, bizCode, !isErr, out)
	return mcpTextResult(out, isErr)
}

// mcpToolDefs 把 Agent 的工具定义映射为 MCP 的 inputSchema 格式，并附加 MCP 专用确认工具。
func mcpToolDefs() []map[string]any {
	defs := toolDefs()
	out := make([]map[string]any, 0, len(defs)+2)
	for _, d := range defs {
		out = append(out, map[string]any{
			"name":        d.Function.Name,
			"description": d.Function.Description,
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": d.Function.Parameters["properties"],
				"required":   d.Function.Parameters["required"],
			},
		})
	}
	// 仅对 MCP 客户端暴露的确认工具（绝不加入 LLM toolDefs，防止模型自己调用绕过人工确认）
	out = append(out, map[string]any{
		"name":        "confirm_action",
		"description": "确认或取消一笔处于待确认状态的操作（执行服务端当初冻结的参数，忽略其它参数，一次性消费防重放）。",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"actionId": map[string]any{"type": "string", "description": "待确认动作 ID 或短编号"},
				"approved": map[string]any{"type": "boolean", "description": "true=批准执行，false=取消"},
			},
			"required": []string{"actionId", "approved"},
		},
	})
	out = append(out, map[string]any{
		"name":        "list_pending",
		"description": "只读列出当前尚未处理的待确认操作摘要（不会执行它们）。",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "required": []string{}},
	})
	return out
}

func writeRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	if len(id) == 0 {
		id = json.RawMessage("0")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
}

func writeRPCError(w http.ResponseWriter, id json.RawMessage, code int, msg string) {
	if len(id) == 0 {
		id = json.RawMessage("0")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": msg},
	})
}

// MCP 端点说明（给客户端配置用）。
// 监听在 0.0.0.0 / :: / 空 host 时，提示地址回落到 127.0.0.1，避免拼出
// "http://127.0.0.10.0.0.0:18790/mcp" 这类错误 URL。
func mcpEndpointHint(listen, path string) string {
	if path == "" {
		path = "/mcp"
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "http://127.0.0.1:18790" + path
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + path
}
