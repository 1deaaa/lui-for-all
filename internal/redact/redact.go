// Package redact 提供日志、事件、模型调用记录与执行 artifact 共用的唯一脱敏通道。
package redact

import (
	"regexp"
	"strings"
)

const masked = "***REDACTED***"

var sensitiveKey = regexp.MustCompile(`(?i)(password|passwd|secret|token|api[_-]?key|credential|authorization|cookie|set-cookie|access[_-]?key|private[_-]?key|session[_-]?id|email|phone|id[_-]?card)`)

var bearerValue = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._\-+/=]{8,}`)

// IsSensitiveKey 判断键名是否属于敏感字段，供设置与日志输出使用。
func IsSensitiveKey(key string) bool {
	return sensitiveKey.MatchString(strings.ToLower(key))
}

// Any 递归脱敏任意值：覆盖 map、slice 中的 dict、字符串值，且不修改原始对象。
func Any(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			if sensitiveKey.MatchString(k) {
				out[k] = masked
				continue
			}
			out[k] = Any(item)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = Any(item)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(x))
		for k, item := range x {
			if sensitiveKey.MatchString(k) {
				out[k] = masked
			} else {
				out[k] = String(item)
			}
		}
		return out
	case string:
		return String(x)
	default:
		return v
	}
}

// Map 是 Any 的 map 便捷封装。
func Map(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return Any(m).(map[string]any)
}

// String 脱敏字符串中的 Bearer/Basic 凭据。
func String(s string) string {
	return bearerValue.ReplaceAllString(s, "$1 "+masked)
}

// Headers 脱敏请求/响应头，额外覆盖所有 X-* 自定义凭据头。
func Headers(h map[string]string) map[string]string {
	out := make(map[string]string, len(h))
	for k, v := range h {
		lower := strings.ToLower(k)
		if sensitiveKey.MatchString(lower) || (strings.HasPrefix(lower, "x-") && strings.Contains(lower, "key")) {
			out[k] = masked
			continue
		}
		out[k] = String(v)
	}
	return out
}

// Shorten 把长文本截断为摘要，避免把完整请求体写入日志或审批单。
func Shorten(s string, limit int) string {
	s = String(s)
	if limit <= 0 || len(s) <= limit {
		return s
	}
	return s[:limit] + "…"
}
