package main

import (
	"strings"
	"testing"
)

func TestExtraSchedulesMergeClearAndPrecheck(t *testing.T) {
	env := newCoreTestEnv(t, nil,
		// 1) 加一个附加规则（只传新加的这条）
		llmStep{toolName: "open_api", toolArgs: map[string]any{
			"method": "PUT", "path": "crons", "body": map[string]any{"id": 10, "extra_schedules": []any{map[string]any{"schedule": "0 8 * * *"}}},
		}},
		// 2) 误传字段名 extraSchedule → 预检拦截提示后改用 extra_schedules 传 []
		llmStep{toolName: "open_api", toolArgs: map[string]any{
			"method": "PUT", "path": "crons", "body": map[string]any{"id": 10, "extraSchedule": "0 9 * * *"},
		}},
		llmStep{toolName: "open_api", toolArgs: map[string]any{
			"method": "PUT", "path": "crons", "body": map[string]any{"id": 10, "extra_schedules": []any{}},
		}},
	)
	// 预置任务已有 1 条附加规则 30 7 * * *
	env.panel.mu.Lock()
	env.panel.crons[10]["extra_schedules"] = []any{map[string]any{"schedule": "30 7 * * *"}}
	env.panel.mu.Unlock()

	// 1) 新增附加规则：必须保留原有 30 7，追加 0 8，主定时不变
	r1 := env.post(t, "/v1/agent/message", map[string]any{"text": "给任务 10 加一个早上 8 点的附加规则", "sessionId": "exs-1"}, nil)
	p1 := nextPending(t, r1)
	sum1 := str(p1["summary"])
	if !strings.Contains(sum1, "新增 [0 8 * * *]") || !strings.Contains(sum1, "原有附加规则已保留") {
		t.Fatalf("附加规则摘要未写清合并保留详情：%s", sum1)
	}
	if strings.Contains(sum1, "主定时：0 10") {
		t.Fatalf("摘要误报主定时变更：%s", sum1)
	}
	cf1 := env.post(t, "/v1/agent/confirm", map[string]any{"action": p1, "approved": true, "sessionId": "exs-1"}, nil)
	ce1 := asEvents(t, cf1)[0]
	if ce1["type"] != eventMessage || !strings.Contains(str(ce1["text"]), "共 2 条") {
		t.Fatalf("附加规则执行/回读应包含 2 条规则：%v", ce1)
	}
	ex := normalizeExtraScheduleStrings(env.panel.cronSnapshot(10)["extra_schedules"])
	if len(ex) != 2 || !sameStringSet(ex, []string{"30 7 * * *", "0 8 * * *"}) {
		t.Fatalf("附加规则合并结果不对（原有规则丢了？）：%v", ex)
	}
	if str(env.panel.cronSnapshot(10)["schedule"]) != "25 8 * * *" {
		t.Fatalf("主 schedule 被误改：%v", env.panel.cronSnapshot(10)["schedule"])
	}
	t.Logf("证据-新增附加规则：summary=%s；面板回读附加规则=%v，主 schedule 未动", sum1, ex)

	// 2) 误传 extraSchedule → 预检拦截纠正为 extra_schedules: [] 清空
	r2 := env.post(t, "/v1/agent/message", map[string]any{"text": "把任务 10 的附加规则全清掉", "sessionId": "exs-2"}, nil)
	p2 := nextPending(t, r2)
	cf2 := env.post(t, "/v1/agent/confirm", map[string]any{"action": p2, "approved": true, "sessionId": "exs-2"}, nil)
	ce2 := asEvents(t, cf2)[0]
	if ce2["type"] != eventMessage || !strings.Contains(str(ce2["text"]), "已全部清空") {
		t.Fatalf("清空附加规则未成功：%v", ce2)
	}
	if len(normalizeExtraScheduleStrings(env.panel.cronSnapshot(10)["extra_schedules"])) != 0 {
		t.Fatal("附加规则未清空")
	}
	t.Log("证据-字段名纠错与清空：extraSchedule 被预检提示正确名 extra_schedules，模型当轮纠正并清空回读确认")
}

func TestPrefetchIgnoresOralTimePhrases(t *testing.T) {
	plan := buildPrefetchPlan("那就加一个附加规则为早上10点")
	for _, k := range plan.keywords {
		if strings.Contains(k, "那就") || strings.Contains(k, "点") || strings.Contains(k, "规则") {
			t.Fatalf("口语/时间词不应进入预检索关键词：%v", plan.keywords)
		}
	}
	env := newCoreTestEnv(t, nil, llmStep{text: "ok"})
	// 预检索搜「那就」分词可能返回哈啰等无关任务，但强相关过滤要求名称包含关键词，应注入 0 个无关候选
	ctx := env.agent.prefetchRelevantContext("app", "s1", "那就加一个附加规则为早上10点", nil)
	if ctx != "" {
		t.Fatalf("无强相关名称匹配时不应注入预检索候选：%s", ctx)
	}
	t.Log("证据-预检索防污染：口语承接与时间词不产生脏关键词，名称不含关键词的泛搜结果一律不注入")
}

func nextPending(t *testing.T, r map[string]any) map[string]any {
	t.Helper()
	for _, e := range asEvents(t, r) {
		if e["type"] == eventNeedConfirmation && e["pending"] != nil {
			return e["pending"].(map[string]any)
		}
	}
	t.Fatalf("未找到确认卡：%v", r)
	return nil
}
