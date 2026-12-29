package main

import (
	"strings"
	"testing"
)

// 复现并验证修复：用户确认执行完成后，再追问「改好了吗」或打字「确认」，绝不能再说没执行或重复执行
func TestConfirmOutcomeSyncsSessionContext(t *testing.T) {
	env := newCoreTestEnv(t, nil,
		llmStep{toolName: "open_api", toolArgs: map[string]any{
			"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "remarks": "123"},
		}},
		llmStep{text: "当前会话状态正常（普通后续问题回复）。"},
	)

	r := env.post(t, "/v1/agent/message", map[string]any{
		"text": "把 TEST_COOKIE 备注改为 123", "sessionId": "confirm-sync-1",
	}, nil)
	p := asEvents(t, r)[0]["pending"].(map[string]any)
	pid := str(p["id"])

	cf := env.post(t, "/v1/agent/confirm", map[string]any{"action": p, "approved": true, "sessionId": "confirm-sync-1"}, nil)
	if asEvents(t, cf)[0]["type"] != eventMessage {
		t.Fatalf("确认执行应成功：%v", cf)
	}
	putBefore := env.panel.countRequests(func(r recordedPanelReq) bool { return r.Method == "PUT" })

	// 1) 打字「确认」（已完成过的动作）→ 防重放短路拦截，不重弹卡也不重复写
	q2 := env.post(t, "/v1/agent/message", map[string]any{"text": "确认", "sessionId": "confirm-sync-1"}, nil)
	q2e := asEvents(t, q2)[0]
	if q2e["type"] != eventMessage || !strings.Contains(str(q2e["text"]), "没有重复修改") {
		t.Fatalf("打字重复确认回复不正确：%v", q2e)
	}

	// 2) 状态追问「改好了吗？」走正常模型对话，但模型看到的历史已同步为【已执行成功】且绝不重复写
	q := env.post(t, "/v1/agent/message", map[string]any{"text": "改好了吗？", "sessionId": "confirm-sync-1"}, nil)
	_ = q
	if env.panel.countRequests(func(r recordedPanelReq) bool { return r.Method == "PUT" }) != putBefore {
		t.Fatal("追问后重复执行了 PUT 写请求！")
	}
	lastMsgs := env.llm.received[len(env.llm.received)-1]
	foundUpdated := false
	for _, m := range lastMsgs {
		if str(m["role"]) == "tool" && strings.Contains(str(m["content"]), "actionId="+pid) {
			if strings.Contains(str(m["content"]), "【已执行成功】") {
				foundUpdated = true
			}
		}
	}
	if !foundUpdated {
		t.Fatalf("发给模型的历史未包含 actionId=%s 的已执行状态更新", pid)
	}
	t.Log("证据-状态同步：打字重复确认防重拦截零重弹；状态追问走模型但历史已原地更新为【已执行成功】且零重复 PUT")
}

func TestPendingTypingConfirmReusesSameCard(t *testing.T) {
	env := newCoreTestEnv(t, nil,
		llmStep{toolName: "open_api", toolArgs: map[string]any{
			"method": "PUT", "path": "envs", "body": map[string]any{"id": 1, "remarks": "未点卡"},
		}},
		llmStep{text: "刚才的操作你已取消，没有修改面板。"},
	)
	r := env.post(t, "/v1/agent/message", map[string]any{"text": "改备注为未点卡", "sessionId": "confirm-sync-2"}, nil)
	p1 := asEvents(t, r)[0]["pending"].(map[string]any)

	// 用户没点卡片而是在聊天里打字「确认」→ 重发同一张卡（相同 id），不执行写
	r2 := env.post(t, "/v1/agent/message", map[string]any{"text": "确认", "sessionId": "confirm-sync-2"}, nil)
	ev2 := asEvents(t, r2)[0]
	if ev2["type"] != eventNeedConfirmation || str(ev2["pending"].(map[string]any)["id"]) != str(p1["id"]) {
		t.Fatalf("打字确认未复用原确认卡：%v", ev2)
	}
	if str(env.panel.envSnapshot(1)["remarks"]) != "旧备注" {
		t.Fatal("打字确认不应绕过卡片直接执行")
	}

	// 取消后再追问「执行了吗」→ 如实告知已取消未修改
	env.post(t, "/v1/agent/confirm", map[string]any{"action": p1, "approved": false, "sessionId": "confirm-sync-2"}, nil)
	env.post(t, "/v1/agent/message", map[string]any{"text": "执行了吗", "sessionId": "confirm-sync-2"}, nil)
	// 验证发给模型的历史里该条已更新为【已取消】，且取消本身未触发任何写请求
	lastM := env.llm.received[len(env.llm.received)-1]
	foundCancel := false
	for _, m := range lastM {
		if str(m["role"]) == "tool" && strings.Contains(str(m["content"]), "【已取消】") {
			foundCancel = true
		}
	}
	if !foundCancel {
		t.Fatal("取消后未在模型历史中同步【已取消】状态")
	}
	if n := env.panel.countRequests(func(r recordedPanelReq) bool { return r.Method == "PUT" }); n != 0 {
		t.Fatalf("取消流程不应产生 PUT 请求，got %d", n)
	}
	t.Log("证据-打字确认与取消同步：未点卡时打字确认复用原 id 重发卡且零写请求；取消后追问如实告知未修改")
}
