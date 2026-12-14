// Package redact 提供日志、事件、模型调用记录与执行 artifact 共用的唯一脱敏通道。
package redact

import (
	"regexp"
	"strings"
)

const masked = "***REDACTED***"

var sensitiveKey = regexp.MustCompile(`(?i)(password|passwd|secret|token|api[_-]?key|credential|authorization|cookie|set-cookie|access[_-]?key|private[_-]?key|session[_-]?id|email|phone|id[_-]?card)`)

var bearerValue = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._\-+/=]{8,}`)

// eventSafeKeys 是 SSE 事件载荷里必须透传的非凭据字段（仅对事件脱敏生效）：
//   - token：token_emitted/thought_emitted 的文本分片（API_REFERENCE §4），不是凭据；
//   - session_id/task_run_id：事件信封的路由标识（前端据此定位消息并去重），
//     值是服务端生成的 ID 而非会话凭据。
// 注意：目标系统响应/请求体里的 token 是凭据，仍须经通用 Map 脱敏（见 execution），
// 因此豁免只放在 MapEvent 一条路径上，IsSensitiveKey/Any/Map 保持严格策略不变。
var eventSafeKeys = map[string]bool{
	"token":       true,
	"session_id":  true,
	"task_run_id": true,
}

// IsSensitiveKey 判断键名是否属于敏感字段，供设置与日志输出使用（严格策略：
// token 一律视为敏感，事件载荷请改用 MapEvent）。
func IsSensitiveKey(key string) bool {
	return sensitiveKey.MatchString(strings.ToLower(strings.TrimSpace(key)))
}

// isSensitiveKeyForEvent 按事件载荷策略判定：eventSafeKeys 透传，其余仍脱敏。
func isSensitiveKeyForEvent(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if eventSafeKeys[lower] {
		return false
	}
	return sensitiveKey.MatchString(lower)
}

// Any 递归脱敏任意值（严格策略）：覆盖 map、slice 中的 dict、字符串值，且不修改原始对象。
// token 等凭据键一律脱敏；事件载荷请用 MapEvent（AnyEvent）。
func Any(v any) any {
	return anyWith(v, false)
}

// AnyEvent 与 Any 相同，但透传事件信封/流式字段（token、session_id、task_run_id）。
func AnyEvent(v any) any {
	return anyWith(v, true)
}

func anyWith(v any, event bool) any {
	sensitive := IsSensitiveKey
	if event {
		sensitive = isSensitiveKeyForEvent
	}
	switch x := v.(type) {
	case nil:
		return nil
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			if sensitive(k) {
				out[k] = masked
				continue
			}
			out[k] = anyWith(item, event)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = anyWith(item, event)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(x))
		for k, item := range x {
			if sensitive(k) {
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

// Map 是 Any 的 map 便捷封装（严格策略：目标系统响应/审计等）。
func Map(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return Any(m).(map[string]any)
}

// MapEvent 是事件载荷专用脱敏：透传 token 文本分片与 session_id/task_run_id
// 信封标识，其余凭据（access_token/api_key/嵌套密码等）仍脱敏。
// 所有 SSE TaskEvent 落账必须走本函数，不得用 Map（会把正文/思考整段误杀为脱敏标记）。
func MapEvent(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return AnyEvent(m).(map[string]any)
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
