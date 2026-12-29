package main

import (
	"encoding/json"
	"fmt"
	"strings"
)

// prepareAction 为写操作构建：
//   - publicArgs：放进确认卡片 pending.arguments 的参数（只含模型传入的变更字段，不含补齐的原 value 明文）
//   - execArgs：Core 服务端冻结的执行参数（补齐了青龙必填的原字段快照，0600 持久化，不回传给卡片）
//   - summary：面向人、敏感值脱敏的中文变更摘要
func (a *Agent) prepareAction(tool string, args map[string]any) (publicArgs map[string]any, execArgs map[string]any, summary string) {
	if tool == "run_task" || tool == "stop_task" {
		publicArgs = deepCopyMap(args)
		execArgs = deepCopyMap(args)
		summary = summarizeTaskAction(tool, args, a.ql)
		return
	}

	method := strings.ToUpper(strings.TrimSpace(str(args["method"])))
	cleanPath, root, _ := normalizeOpenPath(str(args["path"]))
	qm, _ := args["query"].(map[string]any)
	bm, _ := args["body"].(map[string]any)
	publicArgs = map[string]any{"method": method, "path": cleanPath}
	if len(qm) > 0 {
		publicArgs["query"] = deepCopyMap(qm)
	}
	if len(bm) > 0 {
		publicArgs["body"] = deepCopyMap(bm)
	}

	execBody := deepCopyMap(bm)
	frozen := map[string]any{"method": method, "path": cleanPath}
	if len(qm) > 0 {
		frozen["query"] = deepCopyMap(qm)
	}

	// 对 object-id 型 PUT 提前只读合并原字段快照，根治「修改任务缺少 command / 修改备注丢 value」
	mergedDone := false
	if method == "PUT" && objectIDEndpoints[method+" "+cleanPath] {
		if id := strings.TrimSpace(str(bm["id"])); hasValidID(id) {
			execBody = a.ql.mergeForUpdate(cleanPath, id, bm)
			mergedDone = true
		}
	}
	extraSummaryNote := ""
	if method == "PUT" && cleanPath == "crons" && bm["extra_schedules"] != nil {
		id := str(bm["id"])
		var origExtraRaw any
		if a.ql != nil {
			if orig := a.ql.lookupByID("crons", id); orig != nil {
				origExtraRaw = orig["extra_schedules"]
			}
		}
		mergedJSON, mergedList, isClear := mergeExtraSchedules(origExtraRaw, bm["extra_schedules"])
		execBody["extra_schedules"] = mergedJSON
		publicBody := deepCopyMap(bm)
		publicBody["extra_schedules"] = deepCopyMap(map[string]any{"v": mergedJSON})["v"]
		publicArgs["body"] = publicBody
		extraSummaryNote = extraScheduleSummaryText(origExtraRaw, mergedList, isClear)
	}
	frozen["body"] = execBody
	frozen["_patch"] = deepCopyMap(bm)
	execArgs = frozen

	summary = buildOpenAPISummary(method, cleanPath, root, qm, bm, mergedDone, a.ql)
	if extraSummaryNote != "" {
		summary = strings.TrimSuffix(summary, "：") + "；" + extraSummaryNote
	}
	return
}

func summarizeTaskAction(tool string, args map[string]any, ql *QLClient) string {
	id := str(args["id"])
	name := strings.TrimSpace(str(args["name"]))
	if name == "" && ql != nil {
		name = ql.taskName(id)
	}
	label := fmt.Sprintf("（ID %s）", id)
	if name != "" {
		label = fmt.Sprintf("「%s」（ID %s）", name, id)
	}
	if tool == "run_task" {
		return "运行定时任务" + label + "（任务将在后台提交执行，结果以实际运行日志为准）"
	}
	return "停止正在运行的定时任务" + label
}

func buildOpenAPISummary(method, cleanPath, root string, qm, bm map[string]any, mergedDone bool, ql *QLClient) string {
	// 启停/置顶类动作（PUT crons/enable、PUT envs/disable 等）生成具体中文摘要
	if method == "PUT" {
		if action, ok := statusActionLabel(cleanPath); ok {
			ids := collectTargetIDs(cleanPath, qm, bm)
			names := lookupNames(ql, root, ids)
			return fmt.Sprintf("%s%s（共 %d 个：%s）", action, resourceDisplayName(root), len(ids), strings.Join(names, "、"))
		}
	}
	switch root {
	case "envs":
		switch {
		case method == "POST" && cleanPath == "envs":
			if items, ok := bm["items"].([]any); ok {
				names := make([]string, 0, len(items))
				for _, it := range items {
					if m, ok := it.(map[string]any); ok {
						names = append(names, fmt.Sprintf("「%s」(值长度 %d)", str(m["name"]), len([]rune(str(m["value"])))))
					}
				}
				return fmt.Sprintf("批量新增 %d 个环境变量：%s（变量值均不展示明文）", len(names), strings.Join(names, "、"))
			}
			name := str(bm["name"])
			vlen := len([]rune(str(bm["value"])))
			s := fmt.Sprintf("新增环境变量「%s」（变量值长度 %d 字符，值已脱敏不展示明文", name, vlen)
			if r, ok := bm["remarks"]; ok && str(r) != "" {
				s += fmt.Sprintf("；备注：%s", str(r))
			}
			return s + "）"
		case method == "PUT" && cleanPath == "envs":
			if ids := bodyIDStrings(bm["ids"]); len(ids) > 0 && str(bm["id"]) == "" {
				fields := changedFieldDescriptions("envs", nil, bm)
				return fmt.Sprintf("批量修改 %d 个环境变量（ID：%s）的字段：%s", len(ids), strings.Join(ids, ", "), strings.Join(fields, "；"))
			}
			id := str(bm["id"])
			var orig map[string]any
			if ql != nil {
				orig = ql.lookupByID("envs", id)
			}
			name := firstString(orig, "name")
			label := fmt.Sprintf("（ID %s）", id)
			if name != "" {
				label = fmt.Sprintf("「%s」（ID %s）", name, id)
			}
			fields := changedFieldDescriptions("envs", orig, bm)
			if len(fields) == 0 {
				return "修改环境变量" + label
			}
			return "修改环境变量" + label + "：" + strings.Join(fields, "；")
		case method == "DELETE":
			ids := collectTargetIDs(cleanPath, qm, bm)
			names := lookupNames(ql, "envs", ids)
			return fmt.Sprintf("删除环境变量（共 %d 个）：%s（删除后不可恢复，请确认目标无误）", len(ids), strings.Join(names, "、"))
		}
	case "crons":
		switch {
		case method == "POST" && cleanPath == "crons":
			return fmt.Sprintf("新增定时任务「%s」（定时：%s）", str(bm["name"]), str(bm["schedule"]))
		case method == "PUT" && cleanPath == "crons":
			id := str(bm["id"])
			var orig map[string]any
			if ql != nil {
				orig = ql.lookupByID("crons", id)
			}
			name := firstString(orig, "name")
			label := fmt.Sprintf("（ID %s）", id)
			if name != "" {
				label = fmt.Sprintf("「%s」（ID %s）", name, id)
			}
			fields := changedFieldDescriptions("crons", orig, bm)
			return "修改定时任务" + label + "：" + strings.Join(fields, "；")
		case method == "DELETE":
			ids := collectTargetIDs(cleanPath, qm, bm)
			names := lookupNames(ql, "crons", ids)
			return fmt.Sprintf("删除定时任务（共 %d 个）：%s（删除后不可恢复，请确认目标无误）", len(ids), strings.Join(names, "、"))
		}
	}

	// 兜底摘要：动作 + 具体脱敏变更字段，绝不出现 "open_api #"
	actionName := map[string]string{"POST": "新增/提交", "PUT": "修改", "DELETE": "删除"}[method]
	if actionName == "" {
		actionName = method
	}
	red := redactValue("", bm).(map[string]any)
	jb, _ := json.Marshal(red)
	return fmt.Sprintf("%s %s（资源类型：%s）参数：%s", actionName, cleanPath, resourceDisplayName(root), truncateRunes(string(jb), 300))
}

func changedFieldDescriptions(kind string, orig, bm map[string]any) []string {
	out := make([]string, 0, len(bm))
	for _, k := range sortedKeys(bm) {
		if k == "id" || k == "ids" {
			continue
		}
		newVal := bm[k]
		switch k {
		case "value":
			newLen := len([]rune(str(newVal)))
			oldLen := -1
			if orig != nil {
				oldLen = len([]rune(str(orig["value"])))
			}
			if oldLen >= 0 && oldLen == newLen && orig != nil && str(orig["value"]) == str(newVal) {
				out = append(out, fmt.Sprintf("变量值未变化（长度 %d）", newLen))
			} else if oldLen >= 0 {
				out = append(out, fmt.Sprintf("变量值：修改变量值（原长度 %d → 新长度 %d），不展示明文", oldLen, newLen))
			} else {
				out = append(out, fmt.Sprintf("变量值：修改变量值（新长度 %d），不展示明文", newLen))
			}
		case "schedule":
			if orig != nil && str(orig["schedule"]) == str(newVal) {
				out = append(out, fmt.Sprintf("主定时不变（仍为 %s）", str(newVal)))
			} else {
				old := "（原值未知）"
				if orig != nil {
					old = str(orig["schedule"])
				}
				out = append(out, fmt.Sprintf("主定时：%s → %s", old, str(newVal)))
			}
		case "extra_schedules":
			// 附加规则详细对比由 extraSummaryNote 提供，这里跳过原始 JSON 罗列
		case "isDisabled", "status":
			oldStr, newStr := statusText(kind, orig, k), statusTextVal(kind, newVal)
			out = append(out, fmt.Sprintf("状态：%s → %s", oldStr, newStr))
		case "command":
			newS := str(newVal)
			out = append(out, fmt.Sprintf("执行命令：%s", truncateRunes(redactText(newS), 60)))
		case "remarks", "name":
			old := "（原值未知）"
			if orig != nil {
				old = str(orig[k])
			}
			out = append(out, fmt.Sprintf("%s：%s → %s", fieldLabelCN(k), quoteShort(old), quoteShort(str(newVal))))
		default:
			out = append(out, fmt.Sprintf("%s：设为 %s", k, truncateRunes(redactScalarIfSecret(k, newVal), 80)))
		}
	}
	return out
}

func fieldLabelCN(k string) string {
	switch k {
	case "remarks":
		return "备注"
	case "name":
		return "名称"
	}
	return k
}

func redactScalarIfSecret(k string, v any) string {
	if isSecretField(k) {
		return redactScalar(v)
	}
	return str(v)
}

func quoteShort(s string) string {
	return "「" + truncateRunes(s, 40) + "」"
}

func statusText(kind string, orig map[string]any, key string) string {
	if orig == nil {
		return "（原状态未知）"
	}
	return statusTextVal(kind, orig[key])
}

func statusTextVal(kind string, v any) string {
	s := strings.ToLower(strings.TrimSpace(str(v)))
	if kind == "envs" {
		if s == "0" {
			return "启用(0)"
		}
		if s == "1" {
			return "禁用(1)"
		}
	}
	if s == "true" || s == "1" {
		return "禁用"
	}
	if s == "false" || s == "0" {
		return "启用"
	}
	return str(v)
}

func bodyIDStrings(v any) []string {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		out = append(out, str(item))
	}
	return out
}

func collectTargetIDs(cleanPath string, qm, bm map[string]any) []string {
	v := firstNonNil(bm["ids"], bm["id"], qm["ids"], qm["id"])
	if ids := bodyIDStrings(v); len(ids) > 0 {
		return ids
	}
	if v != nil {
		return []string{str(v)}
	}
	segs := strings.Split(cleanPath, "/")
	if len(segs) >= 2 && hasValidID(segs[len(segs)-1]) {
		return []string{segs[len(segs)-1]}
	}
	return nil
}

func lookupNames(ql *QLClient, root string, ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		name := ""
		if ql != nil {
			if m := ql.lookupByID(root, id); m != nil {
				name = firstString(m, "name")
			}
		}
		if name != "" {
			out = append(out, fmt.Sprintf("「%s」（ID %s）", name, id))
		} else {
			out = append(out, fmt.Sprintf("ID %s", id))
		}
		if len(out) >= 10 {
			out = append(out, "…")
			break
		}
	}
	if len(out) == 0 {
		return []string{"未解析到具体 ID"}
	}
	return out
}

// verifyFrozenWrite 核心写操作执行成功后的只读回查核对：不编造已生效。
func (a *Agent) verifyFrozenWrite(tool string, execArgs map[string]any, execOut string) string {
	if tool != "open_api" {
		return execOut
	}
	method := str(execArgs["method"])
	cleanPath := str(execArgs["path"])
	qm, _ := execArgs["query"].(map[string]any)
	bm, _ := execArgs["body"].(map[string]any)
	root := strings.Split(cleanPath, "/")[0]

	switch root {
	case "envs":
		if method == "PUT" {
			if _, isStatus := statusActionLabel(cleanPath); isStatus {
				return verifyStatusChange(a, "envs", cleanPath, qm, bm)
			}
		}
		if method == "PUT" && cleanPath == "envs" {
			// 批量 ids
			if ids := bodyIDStrings(bm["ids"]); len(ids) > 0 && str(bm["id"]) == "" {
				matched, mismatched := 0, 0
				for _, id := range ids {
					actual := a.ql.lookupByID("envs", id)
					if actual == nil {
						mismatched++
						continue
					}
					if checkEnvFieldsMatch(actual, bm) {
						matched++
					} else {
						mismatched++
					}
				}
				if mismatched == 0 {
					return fmt.Sprintf("批量修改已回查核对：%d 个环境变量全部按预期落库（ID：%s）。%s", matched, strings.Join(ids, ", "), execOut)
				}
				return fmt.Sprintf("接口部分返回成功，但回查发现 %d 个变量未按预期变化（%d 个已核对一致），请登录青龙面板核实。明细：%s", mismatched, matched, execOut)
			}
			id := str(bm["id"])
			actual := a.ql.lookupByID("envs", id)
			if actual == nil {
				return fmt.Sprintf("接口返回成功，但回查时未能读取到 ID %s 的环境变量（可能已被并发删除），请到青龙面板核实。", id)
			}
			name := firstString(actual, "name")
			if !checkEnvFieldsMatch(actual, bm) {
				return fmt.Sprintf("接口返回成功，但回查发现字段未按预期变化：环境变量「%s」（ID %s）当前备注为「%s」、状态为 %s（变量值长度 %d）。请检查是否有其它进程同时修改。",
					name, id, str(actual["remarks"]), statusTextVal("envs", actual["status"]), len([]rune(str(actual["value"]))))
			}
			patch, _ := execArgs["_patch"].(map[string]any)
			if patch == nil {
				patch = bm
			}
			var lines []string
			lines = append(lines, fmt.Sprintf("已修改环境变量「%s」（ID %s）并回查确认已落库：", name, id))
			if _, changed := patch["remarks"]; changed {
				lines = append(lines, "备注（当前实际值）："+str(actual["remarks"]))
			}
			if _, changed := patch["value"]; changed {
				lines = append(lines, fmt.Sprintf("变量值：已更新（当前长度 %d 字符，值不展示）", len([]rune(str(actual["value"])))))
			} else {
				lines = append(lines, fmt.Sprintf("变量值：未改动（当前长度 %d 字符）", len([]rune(str(actual["value"])))))
			}
			if _, changed := patch["status"]; changed {
				lines = append(lines, "当前状态："+statusTextVal("envs", actual["status"]))
			}
			return strings.Join(dedupStrings(lines), "\n")
		}
		if method == "POST" && cleanPath == "envs" {
			if items, ok := bm["items"].([]any); ok {
				foundN := 0
				for _, it := range items {
					if m, ok := it.(map[string]any); ok && len(a.ql.findEnvsByName(str(m["name"]))) > 0 {
						foundN++
					}
				}
				if foundN == len(items) {
					return fmt.Sprintf("已批量新增 %d 个环境变量，回查确认全部已落库存在（变量值已脱敏）。", foundN)
				}
				return fmt.Sprintf("接口返回成功，但批量回查只确认到 %d/%d 个变量存在，请登录面板核实。", foundN, len(items))
			}
			name := str(bm["name"])
			matches := a.ql.findEnvsByName(name)
			if len(matches) == 0 {
				return fmt.Sprintf("接口返回成功，但回查暂未找到刚新增的环境变量「%s」，请稍后在面板确认。", name)
			}
			found := matches[0]
			return fmt.Sprintf("已新增环境变量「%s」（ID %s）并回查确认存在（变量值长度 %d 字符，备注：%s）。",
				firstString(found, "name"), str(found["id"]), len([]rune(str(found["value"]))), str(found["remarks"]))
		}
		if method == "DELETE" {
			ids := collectTargetIDs(cleanPath, qm, bm)
			remaining := 0
			for _, id := range ids {
				if a.ql.lookupByID("envs", id) != nil {
					remaining++
				}
			}
			if remaining == 0 {
				return fmt.Sprintf("已删除 %d 个环境变量（%s），回查确认目标均已不存在。", len(ids), strings.Join(ids, ", "))
			}
			return fmt.Sprintf("删除接口返回成功，但回查发现仍有 %d 个目标存在，请到面板核实。", remaining)
		}
	case "crons":
		if method == "PUT" {
			if _, isStatus := statusActionLabel(cleanPath); isStatus {
				return verifyStatusChange(a, "crons", cleanPath, qm, bm)
			}
		}
		if method == "PUT" && cleanPath == "crons" {
			id := str(bm["id"])
			actual := a.ql.lookupByID("crons", id)
			if actual == nil {
				return fmt.Sprintf("接口返回成功，但回查未读到定时任务（ID %s），请到青龙面板核实。", id)
			}
			name := firstString(actual, "name")
			if !checkCronFieldsMatch(actual, bm) {
				return fmt.Sprintf("接口返回成功，但回查发现定时任务「%s」（ID %s）字段未按预期变化（当前定时 %s，状态 %s）。请检查是否有其它进程同时修改。",
					name, id, str(actual["schedule"]), statusTextVal("crons", actual["isDisabled"]))
			}
			res := fmt.Sprintf("已修改定时任务「%s」（ID %s）并回查确认已落库：\n当前主定时：%s\n当前状态：%s",
				name, id, str(actual["schedule"]), statusTextVal("crons", actual["isDisabled"]))
			showExtra := false
			if _, ok := bm["extra_schedules"]; ok {
				showExtra = true
			}
			if pm, ok := execArgs["_patch"].(map[string]any); ok && pm["extra_schedules"] != nil {
				showExtra = true
			}
			if showExtra {
				actList := normalizeExtraScheduleStrings(actual["extra_schedules"])
				if len(actList) == 0 {
					res += "\n当前附加定时规则：无（已全部清空）"
				} else {
					res += fmt.Sprintf("\n当前附加定时规则（共 %d 条）：%s", len(actList), strings.Join(actList, "；"))
				}
			}
			return res
		}
		if method == "POST" && cleanPath == "crons" {
			return "已提交新增定时任务并收到青龙成功响应。回查列表确认：" + a.cronExistsHint(str(bm["name"]))
		}
		if method == "DELETE" {
			ids := collectTargetIDs(cleanPath, qm, bm)
			remaining := 0
			for _, id := range ids {
				if a.ql.lookupByID("crons", id) != nil {
					remaining++
				}
			}
			if remaining == 0 {
				return fmt.Sprintf("已删除 %d 个定时任务（%s），回查确认目标均已不存在。", len(ids), strings.Join(ids, ", "))
			}
			return fmt.Sprintf("删除接口返回成功，但回查发现仍有 %d 个目标任务存在，请到面板核实。", remaining)
		}
	}
	return execOut
}

func dedupStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func (a *Agent) cronExistsHint(name string) string {
	matches := 0
	var listRes *qlHTTPResult
	listRes, _ = a.ql.doOpen(httpMethodGet, "/open/crons", map[string]string{"searchValue": name, "page": "1", "size": "50"}, nil)
	if listRes != nil {
		var parsed any
		if json.Unmarshal([]byte(listRes.Raw), &parsed) == nil {
			for _, item := range extractList(parsed) {
				if m, ok := item.(map[string]any); ok && str(m["name"]) == name {
					matches++
				}
			}
		}
	}
	if matches > 0 {
		return fmt.Sprintf("已查到 %d 个名为「%s」的任务。", matches, name)
	}
	return "暂未检索到同名任务（可能受列表分页影响），请稍后在面板确认。"
}

func checkEnvFieldsMatch(actual, bm map[string]any) bool {
	for k, expected := range bm {
		if k == "id" || k == "ids" {
			continue
		}
		switch k {
		case "value":
			if truthyBool(actual["securityBlocked"]) {
				continue // 面板安全策略屏蔽 value 时跳过明文比对，不误判失败
			}
			if str(actual["value"]) != str(expected) {
				return false
			}
		case "status":
			if toIntOrStr(actual["status"]) != toIntOrStr(expected) {
				return false
			}
		case "name", "remarks":
			if str(actual[k]) != str(expected) {
				return false
			}
		}
	}
	return true
}

func checkCronFieldsMatch(actual, bm map[string]any) bool {
	for k, expected := range bm {
		switch k {
		case "schedule", "name":
			if str(actual[k]) != str(expected) {
				return false
			}
		case "isDisabled":
			if truthyBool(actual["isDisabled"]) != truthyBool(expected) {
				return false
			}
		case "extra_schedules":
			expList := normalizeExtraScheduleStrings(expected)
			actList := normalizeExtraScheduleStrings(actual["extra_schedules"])
			if !sameStringSet(expList, actList) {
				return false
			}
		}
	}
	return true
}

func toIntOrStr(v any) string {
	s := str(v)
	if n := toInt(v); s != "" {
		return fmt.Sprint(n)
	}
	return s
}

func truthyBool(v any) bool {
	s := strings.ToLower(strings.TrimSpace(str(v)))
	return s == "true" || s == "1"
}

func statusActionLabel(cleanPath string) (string, bool) {
	labels := map[string]string{
		"crons/enable": "启用", "crons/disable": "禁用",
		"envs/enable": "启用", "envs/disable": "禁用",
		"crons/pin": "置顶", "crons/unpin": "取消置顶",
		"envs/pin": "置顶", "envs/unpin": "取消置顶",
	}
	v, ok := labels[cleanPath]
	return v, ok
}

// verifyStatusChange 启停操作回读核对目标对象状态确实落库。
func verifyStatusChange(a *Agent, root, cleanPath string, qm, bm map[string]any) string {
	action, _ := statusActionLabel(cleanPath)
	ids := collectTargetIDs(cleanPath, qm, bm)
	wantDisabled := strings.HasSuffix(cleanPath, "/disable")
	mismatch := make([]string, 0)
	verifiedNames := make([]string, 0)
	for _, id := range ids {
		actual := a.ql.lookupByID(root, id)
		if actual == nil {
			mismatch = append(mismatch, "ID "+id+" 回查不到对象")
			continue
		}
		ok := true
		if strings.HasSuffix(cleanPath, "/disable") || strings.HasSuffix(cleanPath, "/enable") {
			if root == "crons" {
				ok = truthyBool(actual["isDisabled"]) == wantDisabled
			} else {
				wantSt := 1
				if !wantDisabled {
					wantSt = 0
				}
				ok = toInt(actual["status"]) == wantSt
			}
		}
		if ok {
			verifiedNames = append(verifiedNames, fmt.Sprintf("「%s」（ID %s）", firstString(actual, "name"), id))
		} else {
			mismatch = append(mismatch, fmt.Sprintf("「%s」（ID %s）", firstString(actual, "name"), id))
		}
	}
	if len(mismatch) > 0 {
		return fmt.Sprintf("接口返回成功，但回查发现 %d 个对象未按预期%s：%s。请登录青龙面板核实。", len(mismatch), action, strings.Join(mismatch, "、"))
	}
	return fmt.Sprintf("已%s %d 个%s并回查确认状态已生效：%s", action, len(ids), resourceDisplayName(root), strings.Join(verifiedNames, "、"))
}

// normalizeExtraScheduleStrings 把 extra_schedules 兼容解析为 cron 表达式字符串列表（去重保序）。
// 支持后端 JSON 字符串、数组元素为 {schedule} 对象或纯字符串表达式。
func normalizeExtraScheduleStrings(v any) []string {
	if v == nil {
		return nil
	}
	if s, ok := v.(string); ok {
		trim := strings.TrimSpace(s)
		if trim == "" {
			return nil
		}
		if strings.HasPrefix(trim, "[") {
			var arr any
			if json.Unmarshal([]byte(trim), &arr) == nil {
				return normalizeExtraScheduleStrings(arr)
			}
		}
		return []string{trim}
	}
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		sch := ""
		switch t := item.(type) {
		case string:
			sch = strings.TrimSpace(t)
		case map[string]any:
			sch = strings.TrimSpace(str(t["schedule"]))
		}
		if sch != "" && !seen[sch] {
			seen[sch] = true
			out = append(out, sch)
		}
	}
	return out
}

// mergeExtraSchedules 计算 PUT crons 时 extra_schedules 的合并结果（防「加一个」把原有附加规则覆盖丢失）。
// 规则：传空数组 [] 明确清空；若传入已包含全部原有规则视为完整替换；否则保留原有并去重追加新增。
func mergeExtraSchedules(origRaw any, incomingRaw any) (mergedJSON []any, mergedList []string, isClear bool) {
	origList := normalizeExtraScheduleStrings(origRaw)
	inList := normalizeExtraScheduleStrings(incomingRaw)
	if len(inList) == 0 {
		return []any{}, []string{}, true
	}
	inSet := make(map[string]bool, len(inList))
	for _, s := range inList {
		inSet[s] = true
	}
	coversAllOrig := true
	for _, s := range origList {
		if !inSet[s] {
			coversAllOrig = false
			break
		}
	}
	if coversAllOrig && len(origList) > 0 {
		mergedList = inList
	} else {
		// 保留原有顺序 + 追加新规则（若原有为空也自然等于 inList）
		seen := map[string]bool{}
		for _, s := range origList {
			if !seen[s] {
				seen[s] = true
				mergedList = append(mergedList, s)
			}
		}
		for _, s := range inList {
			if !seen[s] {
				seen[s] = true
				mergedList = append(mergedList, s)
			}
		}
	}
	mergedJSON = make([]any, 0, len(mergedList))
	for _, sch := range mergedList {
		mergedJSON = append(mergedJSON, map[string]any{"schedule": sch})
	}
	return mergedJSON, mergedList, false
}

func extraScheduleSummaryText(origRaw any, mergedList []string, isClear bool) string {
	origList := normalizeExtraScheduleStrings(origRaw)
	origSet := map[string]bool{}
	for _, s := range origList {
		origSet[s] = true
	}
	added := make([]string, 0)
	for _, s := range mergedList {
		if !origSet[s] {
			added = append(added, s)
		}
	}
	if isClear {
		return fmt.Sprintf("附加定时规则：清空原有 %d 条附加规则", len(origList))
	}
	if len(added) > 0 {
		return fmt.Sprintf("附加定时规则：原有 %d 条 → 调整后共 %d 条；新增 [%s]（原有附加规则已保留）", len(origList), len(mergedList), strings.Join(added, "、"))
	}
	return fmt.Sprintf("附加定时规则：由 %d 条调整为 %d 条（[%s]）", len(origList), len(mergedList), strings.Join(mergedList, "、"))
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	m := map[string]bool{}
	for _, s := range a {
		m[s] = true
	}
	for _, s := range b {
		if !m[s] {
			return false
		}
	}
	return true
}
