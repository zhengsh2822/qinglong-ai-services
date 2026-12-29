package main

import (
	"strings"
	"testing"
)

func TestConfirmEventNoteAndAntiDuplicateWrite(t *testing.T) {
	env := newCoreTestEnv(t, nil,
		llmStep{toolName: "open_api", toolArgs: map[string]any{
			"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "remarks": "防重测试"},
		}},
		// 模型刚执行成功后犯糊涂又发起完全相同的写调用 → 应被防重护栏拦截不弹新卡
		llmStep{toolName: "open_api", toolArgs: map[string]any{
			"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "remarks": "防重测试"},
		}},
		llmStep{text: "已经按你的确认修改完成了，无需重复确认。"},
	)
	r := env.post(t, "/v1/agent/message", map[string]any{"text": "把备注改为防重测试", "sessionId": "guard-dup-1"}, nil)
	p := nextPending(t, r)
	cf := env.post(t, "/v1/agent/confirm", map[string]any{"action": p, "approved": true, "sessionId": "guard-dup-1"}, nil)
	if asEvents(t, cf)[0]["type"] != eventMessage {
		t.Fatalf("首次确认执行应成功：%v", cf)
	}
	putAfterFirst := env.panel.countRequests(func(r recordedPanelReq) bool { return r.Method == "PUT" })

	// 用户追问「我确认了吗 / 改好了吗」，模型收到【系统确认事件】但尝试重发相同写请求
	r2 := env.post(t, "/v1/agent/message", map[string]any{"text": "我刚才确认了吗，到底执行了没有呀", "sessionId": "guard-dup-1"}, nil)
	for _, ev := range asEvents(t, r2) {
		if ev["type"] == eventNeedConfirmation {
			t.Fatalf("刚执行成功的相同参数不应再弹确认卡：%v", ev)
		}
	}
	if env.panel.countRequests(func(r recordedPanelReq) bool { return r.Method == "PUT" }) != putAfterFirst {
		t.Fatal("防重护栏失效，重复执行了 PUT！")
	}

	// 验证模型收到的上下文中包含明确的「用户已点击确认」事件
	lastSysMsgs := mustJSONString(env.llm.received[len(env.llm.received)-1])
	if !strings.Contains(lastSysMsgs, "用户已在确认卡片上点击了「确认」") {
		t.Fatalf("模型上下文中缺少明确的用户点击确认事件：%s", lastSysMsgs[:1200])
	}
	t.Log("证据-确认事件明确回写：历史中包含「用户已点击了确认」；模型犯糊涂重发同参数时被防重护栏拦截（零二次执行、零新确认卡）")
}

func TestExtraClearIntentGuard(t *testing.T) {
	env := newCoreTestEnv(t, nil,
		// 用户没让清空，模型传 [] → 应被护栏 A 拦截；下一轮模型改为正确传新增数组
		llmStep{toolName: "open_api", toolArgs: map[string]any{
			"method": "PUT", "path": "crons", "body": map[string]any{"id": 10, "extra_schedules": []any{}},
		}},
		llmStep{toolName: "open_api", toolArgs: map[string]any{
			"method": "PUT", "path": "crons", "body": map[string]any{"id": 10, "extra_schedules": []any{map[string]any{"schedule": "0 10 * * *"}}},
		}},
	)
	env.panel.mu.Lock()
	env.panel.crons[10]["extra_schedules"] = []any{map[string]any{"schedule": "15 6 * * *"}}
	env.panel.mu.Unlock()

	r := env.post(t, "/v1/agent/message", map[string]any{"text": "给任务10加一个早上10点的附加规则", "sessionId": "guard-clear-1"}, nil)
	evs := asEvents(t, r)
	if len(evs) != 1 || evs[0]["type"] != eventNeedConfirmation {
		t.Fatalf("护栏 A 应拦掉空数组卡只留正确新增卡：%v", evs)
	}
	p := nextPending(t, r)
	sum := str(p["summary"])
	if strings.Contains(sum, "清空") || !strings.Contains(sum, "新增 [0 10 * * *]") {
		t.Fatalf("最终确认卡不是新增附加规则：%s", sum)
	}
	// 拦截空数组期间面板未收到任何 PUT
	if n := env.panel.countRequests(func(r recordedPanelReq) bool { return r.Method == "PUT" }); n != 0 {
		t.Fatalf("确认前不应有 PUT 写请求，got %d", n)
	}
	t.Logf("证据-防误清空护栏：用户只让加规则时模型误传 [] 被本地拦截回喂纠正，最终只弹正确的新增卡：%s", sum)
}
