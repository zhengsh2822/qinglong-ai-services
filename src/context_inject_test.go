package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestContextPrefetchContractAndScope(t *testing.T) {
	env := newCoreTestEnv(t, nil,
		// 模型直接从预检索上下文拿到真实 id=1326，一轮直接发起正确的 PUT crons
		llmStep{toolName: "open_api", toolArgs: map[string]any{
			"method": "PUT", "path": "crons", "body": map[string]any{"id": 1326, "schedule": "0 9,21 * * *"},
		}},
	)
	// 往 Mock 面板塞入用户的「蜜雪冰城」任务
	env.panel.mu.Lock()
	env.panel.crons[1326] = map[string]any{
		"id": float64(1326), "name": "蜜雪冰城.js", "command": "task 蜜雪冰城.js",
		"schedule": "11 10 * * *", "isDisabled": false,
	}
	env.panel.mu.Unlock()
	// 配置本地 allowedScopes：只允许 crons 写和 envs 只读
	env.agent.cfg.QingLong.AllowedScopes = []string{"crons", "envs:read"}

	r := env.post(t, "/v1/agent/message", map[string]any{
		"text": "把蜜雪冰城的定时改成 0 9,21 * * *", "sessionId": "ctx-test-1",
	}, nil)
	evs := asEvents(t, r)
	if len(evs) == 0 || evs[0]["type"] != eventNeedConfirmation {
		t.Fatalf("期望直接生成确认卡：%v", evs)
	}
	// 关键：只调用了 1 次 LLM 就出确认卡（预检索免去了模型自己先查列表的轮次）
	if len(env.llm.received) != 1 {
		t.Fatalf("期望第 1 次 LLM 调用即出确认卡（预检索生效），实际调用 %d 次", len(env.llm.received))
	}
	msgs := env.llm.received[0]
	if len(msgs) == 0 || str(msgs[0]["role"]) != "system" {
		t.Fatal("首条消息应为 system")
	}
	sysText := str(msgs[0]["content"])
	for _, want := range []string{"蜜雪冰城.js", "1326", "11 10 * * *", "searchValue", "crons/enable", "禁止在 PUT crons 传 isDisabled", "仅限只读 GET 的资源 [envs]"} {
		if !strings.Contains(sysText, want) {
			// 「禁止在 PUT crons 传 isDisabled」契约卡里写法为【严禁在 PUT crons 传 isDisabled 或 status】，检查核心子串即可
			if want == "禁止在 PUT crons 传 isDisabled" && strings.Contains(sysText, "严禁在 PUT crons 传 isDisabled") {
				continue
			}
			t.Fatalf("system 上下文缺少 %q，system 片段：%s", want, sysText[:1500])
		}
	}

	// 确认后执行落库成功
	p := evs[0]["pending"].(map[string]any)
	cf := env.post(t, "/v1/agent/confirm", map[string]any{"action": p, "approved": true, "sessionId": "ctx-test-1"}, nil)
	if asEvents(t, cf)[0]["type"] != eventMessage || str(env.panel.cronSnapshot(1326)["schedule"]) != "0 9,21 * * *" {
		t.Fatalf("确认后定时未成功落库：%v", cf)
	}

	// 确认预检索只发了 GET，未发写请求
	if n := env.panel.countRequests(func(r recordedPanelReq) bool { return r.Method != httpMethodGet }); n != 1 {
		// 只有 confirm 批准后的那 1 次 PUT
		t.Fatalf("面板写请求数期望 1（仅 confirm 后那次），实际 %d", n)
	}
	t.Log("证据-预检索与契约上下文：模型第 1 轮即拿到蜜雪冰城 ID=1326 并准确生成 PUT crons，未再瞎查 keyword 参数")
}

func TestPrefetchRespectsLocalScopeLimit(t *testing.T) {
	env := newCoreTestEnv(t, nil, llmStep{text: "好的"})
	env.agent.cfg.QingLong.AllowedScopes = []string{"crons"} // 本地只允许 crons，不含 envs

	ctx := env.agent.prefetchRelevantContext("app", "test-sid", "把环境变量 TEST_COOKIE 备注改为 123", nil)
	// envs 不在本地允许范围，预检索不应去搜 envs
	for _, q := range env.panel.reqs {
		if strings.HasPrefix(q.Path, "/open/envs") {
			t.Fatalf("本地未允许 envs 时预检索不应查询 envs：%s", q.Path)
		}
	}
	_ = ctx
}

func TestTrimSessionMessages30AlignsUser(t *testing.T) {
	msgs := make([]map[string]any, 0, 40)
	for i := 0; i < 10; i++ {
		msgs = append(msgs,
			map[string]any{"role": "user", "content": "u"},
			map[string]any{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{"id": "c", "type": "function", "function": map[string]any{"name": "list_tasks", "arguments": "{}"}}}},
			map[string]any{"role": "tool", "tool_call_id": "c", "content": "r"},
			map[string]any{"role": "assistant", "content": "a"},
		)
	}
	got := trimSessionMessages(msgs, 30)
	if len(got) > 30 {
		t.Fatalf("裁剪后长度 %d 超过 30", len(got))
	}
	if str(got[0]["role"]) != "user" {
		t.Fatalf("裁剪后首条应为 user，避免孤儿 tool 消息，got %s", got[0]["role"])
	}
	if string(mustJSONBytes(got)) != string(mustJSONBytes(trimSessionMessages(msgs, 30))) {
		t.Fatal("非确定性")
	}
	_ = json.Marshal
}

func mustJSONBytes(v any) []byte { b, _ := json.Marshal(v); return b }
