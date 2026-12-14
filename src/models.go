package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

// LLMModelOption 模型服务返回的单个可选模型。
//
// ID 即调用 Chat / Responses / Messages 时 model 参数要填的值；
// Owner 是服务商附带的归属或展示名（如 Anthropic 的 display_name），
// 只用于选择弹窗的副标题，不参与请求。
type LLMModelOption struct {
	ID    string `json:"id"`
	Owner string `json:"owner,omitempty"`
}

// fetchLLMModels 按协议拉取服务端模型列表（与 App 端 lib/agent/agent_llm_options.dart 同源）：
//   - OpenAI Chat / Responses 兼容端点：GET {base}/models
//     （Base URL 没带 /v1 时再兜底试一次 {base}/v1/models）
//   - Anthropic Messages：GET {base}/v1/models（limit=1000，按 after_id 翻页）
func fetchLLMModels(baseURL, apiKey, protocol string) ([]LLMModelOption, error) {
	base := normalizeModelBase(baseURL)
	if base == "" {
		return nil, fmt.Errorf("Base URL 不能为空")
	}
	client := &http.Client{Timeout: 30 * time.Second}
	var (
		models []LLMModelOption
		err    error
	)
	if normalizeProtocol(protocol) == ProtoAnthropic {
		models, err = fetchAnthropicModels(client, base, apiKey)
	} else {
		models, err = fetchOpenAIModels(client, base, apiKey)
	}
	if err != nil {
		return nil, err
	}
	return dedupeSortModels(models), nil
}

// normalizeModelBase 补全协议头并去掉结尾斜杠；云端服务默认 https。
func normalizeModelBase(raw string) string {
	base := strings.TrimSpace(raw)
	if base == "" {
		return ""
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "https://" + base
	}
	return strings.TrimRight(base, "/")
}

func fetchOpenAIModels(client *http.Client, base, apiKey string) ([]LLMModelOption, error) {
	// 有的用户填 https://host（不带 /v1），有的填 https://host/v1，两种都试。
	candidates := []string{base + "/models"}
	if !strings.HasSuffix(base, "/v1") {
		candidates = append(candidates, base+"/v1/models")
	}
	var lastErr error
	for _, endpoint := range candidates {
		resp, err := getJSON(client, endpoint, map[string]string{
			"Authorization": "Bearer " + apiKey,
		})
		if err != nil {
			lastErr = err
			// 仅路径猜测失败时换下一个候选；鉴权/限流/服务端错误直接抛给用户。
			if code := httpStatusOf(err); code == 400 || code == 404 || code == 405 {
				continue
			}
			return nil, err
		}
		return parseModels(resp)
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, nil
}

func fetchAnthropicModels(client *http.Client, base, apiKey string) ([]LLMModelOption, error) {
	root := base
	if !strings.HasSuffix(root, "/v1") {
		root += "/v1"
	}
	var models []LLMModelOption
	afterID := ""
	// 每页 1000 条，最多翻 5 页，足够覆盖任何服务商的模型量。
	for page := 0; page < 5; page++ {
		endpoint := root + "/models?limit=1000"
		if afterID != "" {
			endpoint += "&after_id=" + afterID
		}
		data, err := getJSON(client, endpoint, map[string]string{
			"x-api-key":         apiKey,
			"anthropic-version": "2023-06-01",
		})
		if err != nil {
			return nil, err
		}
		pageModels, err := parseModels(data)
		if err != nil {
			return nil, err
		}
		models = append(models, pageModels...)
		var meta struct {
			HasMore bool   `json:"has_more"`
			LastID  string `json:"last_id"`
		}
		_ = json.Unmarshal(data, &meta)
		if !meta.HasMore || meta.LastID == "" {
			break
		}
		afterID = meta.LastID
	}
	return models, nil
}

// httpStatusError 保留状态码，供「路径猜错才换候选」判断使用。
type httpStatusError struct {
	code int
	msg  string
}

func (e *httpStatusError) Error() string { return e.msg }

func httpStatusOf(err error) int {
	if se, ok := err.(*httpStatusError); ok {
		return se.code
	}
	return 0
}

func getJSON(client *http.Client, endpoint string, headers map[string]string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		// 空 Key 不发送认证头：本地 Ollama / LM Studio 不校验，但个别网关会拒绝空 Bearer。
		if strings.HasSuffix(k, "api-key") && strings.TrimSpace(v) == "" {
			continue
		}
		if k == "Authorization" && strings.TrimSpace(strings.TrimPrefix(v, "Bearer ")) == "" {
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &httpStatusError{
			code: resp.StatusCode,
			msg:  fmt.Sprintf("HTTP %d：%s", resp.StatusCode, apiErrorMessage(data)),
		}
	}
	return data, nil
}

// parseModels 兼容 OpenAI（data:[]）、Anthropic（data:[]）、Ollama（models:[]）
// 以及少数中转站直接返回数组或嵌套 data.models 的形态。
func parseModels(data []byte) ([]LLMModelOption, error) {
	var root any
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("模型列表格式异常：%v", err)
	}
	list := extractModelList(root)
	out := make([]LLMModelOption, 0, len(list))
	for _, raw := range list {
		id, owner := "", ""
		switch item := raw.(type) {
		case string:
			id = strings.TrimSpace(item)
		case map[string]any:
			id = strings.TrimSpace(firstString(item, "id", "model", "name", "slug"))
			owner = strings.TrimSpace(firstString(item, "display_name", "owned_by", "owner", "publisher"))
		}
		if id == "" {
			continue
		}
		out = append(out, LLMModelOption{ID: id, Owner: owner})
	}
	return out, nil
}

func extractModelList(root any) []any {
	if list, ok := root.([]any); ok {
		return list
	}
	obj, ok := root.(map[string]any)
	if !ok {
		return nil
	}
	for _, key := range []string{"data", "models", "result", "items"} {
		switch value := obj[key].(type) {
		case []any:
			return value
		case map[string]any:
			if list, ok := value["models"].([]any); ok {
				return list
			}
		}
	}
	return nil
}

// dedupeSortModels 去重 + 忽略大小写排序，弹窗列表顺序稳定。
func dedupeSortModels(models []LLMModelOption) []LLMModelOption {
	seen := make(map[string]struct{}, len(models))
	out := make([]LLMModelOption, 0, len(models))
	for _, m := range models {
		if _, ok := seen[m.ID]; ok {
			continue
		}
		seen[m.ID] = struct{}{}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].ID) < strings.ToLower(out[j].ID)
	})
	return out
}

// runListModels 是 -list-models 子命令的实现：API Key 从 stdin 读，
// 结果以单行 JSON 输出，KSU WebUI 用 ksu.exec 直接消费。
func runListModels(baseURL, protocol string) int {
	// Android 没有 resolv.conf，CLI 也要用同一套公共 DNS 兜底。
	initResolver("")
	key, _ := io.ReadAll(io.LimitReader(os.Stdin, 8<<10))
	models, err := fetchLLMModels(baseURL, strings.TrimSpace(string(key)), protocol)
	payload := map[string]any{"ok": err == nil}
	if err != nil {
		payload["error"] = err.Error()
	} else {
		payload["models"] = models
	}
	out, _ := json.Marshal(payload)
	fmt.Println(string(out))
	if err != nil {
		return 1
	}
	return 0
}
