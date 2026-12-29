package main

import (
	"fmt"
	"regexp"
	"strings"
)

// 统一脱敏规则：工具返回给模型、确认摘要、审计日志共用同一套底层函数，
// 避免出现「给模型的打码了、写审计的却漏明文」这类不一致问题。

var secretKeyExact = map[string]bool{
	"value": true, "key": true, "token": true, "cookie": true,
	"password": true, "secret": true, "authorization": true,
	"apikey": true, "api_key": true, "appkey": true, "app_key": true,
	"client_secret": true, "clientsecret": true, "appsecret": true, "app_secret": true,
	"secretkey": true, "secret_key": true, "access_token": true, "refreshtoken": true,
	"refresh_token": true, "pt_key": true, "pt_pin": true, "privatekey": true, "private_key": true,
}

func isSecretField(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	if secretKeyExact[k] {
		return true
	}
	return strings.HasSuffix(k, "_secret") || strings.HasSuffix(k, "_token") ||
		strings.HasSuffix(k, "secret") || strings.HasSuffix(k, "token") ||
		strings.HasSuffix(k, "password") || strings.HasSuffix(k, "passwd")
}

func redactScalar(v any) string {
	return fmt.Sprintf("<redacted len=%d>", len([]rune(str(v))))
}

// redactValue 递归深拷贝并脱敏：敏感字段值替换为 <redacted len=N>，非敏感字段保留明文。
func redactValue(key string, v any) any {
	if key != "" && isSecretField(key) {
		if v == nil {
			return nil
		}
		if s, ok := v.(string); ok && s == "" {
			return "" // 空值无需脱敏，保留结构可读性
		}
		return redactScalar(v)
	}
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = redactValue(k, val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = redactValue("", val)
		}
		return out
	default:
		return v
	}
}

func deepCopyMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	if out, ok := redactShallowCopy(m).(map[string]any); ok {
		return out
	}
	return map[string]any{}
}

func redactShallowCopy(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = redactShallowCopy(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = redactShallowCopy(val)
		}
		return out
	default:
		return v
	}
}

var (
	// JSON 内嵌字符串形式： "value":"..." / "token":"..." 等
	reSecretJSONField = regexp.MustCompile(`(?i)("(?:value|token|cookie|secret|password|authorization|key|client_secret|clientSecret|appSecret|apiKey|pt_key)"\s*:\s*")[^"]*(")`)
	// 查询串/表单形式：client_secret=xxx、token=xxx（到 & 或空白或引号为止）
	reSecretQueryField = regexp.MustCompile(`(?i)((?:client_secret|clientSecret|secret|token|password|api_key|apikey)\s*=\s*)[^&\s"']+`)
	// Cookie 键值对：pt_key=AA...; pt_pin=...
	reCookieKV = regexp.MustCompile(`(?i)(pt_key|pt_pin|ql_session|token)\s*=\s*[^;\s"']+`)
)

// redactText 对任意文本做兜底脱敏：已知 secret 字面量 + 常见 KV 正则。
func redactText(text string, knownSecrets ...string) string {
	if text == "" {
		return ""
	}
	out := text
	for _, sec := range knownSecrets {
		if len(sec) >= 4 {
			out = strings.ReplaceAll(out, sec, "<redacted>")
		}
	}
	out = reSecretJSONField.ReplaceAllString(out, `${1}<redacted>${2}`)
	out = reSecretQueryField.ReplaceAllString(out, `${1}<redacted>`)
	out = reCookieKV.ReplaceAllString(out, `$1=<redacted>`)
	return out
}

var (
	reRedactedLenMark = regexp.MustCompile(`<redacted len=\d+>`)
	reRedactPh        = regexp.MustCompile(`\x00REDMARK\d+\x00`)
)

// redactPreservingMarkers 在完整脱敏的同时，保留已生成的 <redacted len=N> 不被二次覆盖。
func redactPreservingMarkers(s string, knownSecrets ...string) string {
	marks := reRedactedLenMark.FindAllString(s, -1)
	restore := map[string]string{}
	out := s
	for i, m := range marks {
		ph := fmt.Sprintf("\x00REDMARK%d\x00", i)
		if _, exists := restore[ph]; !exists {
			restore[ph] = m
			out = strings.Replace(out, m, ph, 1)
		}
	}
	out = redactText(out, knownSecrets...)
	return reRedactPh.ReplaceAllStringFunc(out, func(ph string) string {
		if orig, ok := restore[ph]; ok {
			return orig
		}
		return ph
	})
}

// truncateRunes 按字符（rune）截断，避免把 UTF-8 汉字从中间切断产生乱码。
func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "…"
}
