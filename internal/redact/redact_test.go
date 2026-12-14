package redact_test

import (
	"strings"
	"testing"

	"lui-for-all/backend/internal/redact"
)

func TestAnyRedactsNestedMapsAndLists(t *testing.T) {
	in := map[string]any{
		"username": "alice",
		"password": "secret",
		"nested": map[string]any{
			"api_key": "abc",
			"items": []any{
				// access_token 是凭据须脱敏；token 字段本身是流式分片（见 TestStreamTokenFieldIsNotRedacted）。
				map[string]any{"access_token": "t1", "name": "ok"},
			},
		},
	}
	out := redact.Map(in)
	if out["password"] != "***REDACTED***" || out["username"] != "alice" {
		t.Fatalf("顶层脱敏失败: %+v", out)
	}
	nested := out["nested"].(map[string]any)
	if nested["api_key"] != "***REDACTED***" {
		t.Fatal("嵌套 map 未脱敏")
	}
	item := nested["items"].([]any)[0].(map[string]any)
	if item["access_token"] != "***REDACTED***" || item["name"] != "ok" {
		t.Fatal("list 内的 dict 未脱敏")
	}
	if in["password"] != "secret" {
		t.Fatal("原始对象被修改")
	}
}

func TestHeadersAndString(t *testing.T) {
	h := redact.Headers(map[string]string{
		"Authorization": "Bearer abcdef123456",
		"Set-Cookie":    "sid=x",
		"X-Api-Key":     "k",
		"Content-Type":  "application/json",
	})
	if h["Authorization"] != "***REDACTED***" || h["Set-Cookie"] != "***REDACTED***" || h["X-Api-Key"] != "***REDACTED***" {
		t.Fatalf("请求头脱敏失败: %+v", h)
	}
	if h["Content-Type"] != "application/json" {
		t.Fatal("普通头被误脱敏")
	}
	if got := redact.String("Authorization: Bearer abcdef1234567890"); strings.Contains(got, "abcdef") {
		t.Fatalf("字符串中的凭据未脱敏: %s", got)
	}
}

// 回归：脱敏分两条策略——
//   事件载荷（MapEvent）：token 文本分片与 session_id/task_run_id 信封标识必须透传，
//     否则正文/思考满屏 ***REDACTED***、回放帧消息定位错位；
//   通用载荷（Map/IsSensitiveKey，目标系统响应等）：token 一律视为凭据脱敏，
//     access_token/api_key 等同样脱敏。两条策略不得混用。
func TestStreamTokenFieldIsNotRedacted(t *testing.T) {
	// 严格策略：IsSensitiveKey 对 token 仍判定敏感（目标系统响应里的 token 是凭据）。
	if !redact.IsSensitiveKey("token") {
		t.Fatal("严格策略下 token 应判为敏感键（目标系统响应凭据）")
	}
	for _, key := range []string{"access_token", "api_token", "refresh_token"} {
		if !redact.IsSensitiveKey(key) {
			t.Errorf("凭据键 %q 未被识别为敏感", key)
		}
	}
	in := map[string]any{
		"token":        "正在计算…",
		"session_id":   "sess-123",
		"task_run_id":  "run-456",
		"access_token": "jwt-secret-value",
		"nested":       map[string]any{"token": "思考分片", "api_key": "sk-live"},
	}
	// 事件策略：分片与信封透传，凭据仍脱敏。
	ev := redact.MapEvent(in)
	if ev["token"] != "正在计算…" {
		t.Fatalf("事件策略下顶层 token 分片被误脱敏: %v", ev["token"])
	}
	if ev["session_id"] != "sess-123" || ev["task_run_id"] != "run-456" {
		t.Fatalf("事件策略下信封标识被误脱敏: %v %v", ev["session_id"], ev["task_run_id"])
	}
	if ev["access_token"] == "jwt-secret-value" {
		t.Fatal("事件策略下 access_token 凭据未脱敏")
	}
	nestedEv := ev["nested"].(map[string]any)
	if nestedEv["token"] != "思考分片" {
		t.Fatalf("事件策略下嵌套 token 分片被误脱敏: %v", nestedEv["token"])
	}
	if nestedEv["api_key"] == "sk-live" {
		t.Fatal("事件策略下嵌套 api_key 未脱敏")
	}
	// 严格策略：同结构经 Map 必须脱敏 token（执行门面响应脱敏依赖此行为）。
	strict := redact.Map(in)
	if strict["token"] != "***REDACTED***" {
		t.Fatalf("严格策略下 token 未脱敏: %v", strict["token"])
	}
	if strict["access_token"] != "***REDACTED***" {
		t.Fatalf("严格策略下 access_token 未脱敏: %v", strict["access_token"])
	}
}

func TestIsSensitiveKeyAndShorten(t *testing.T) {
	for _, key := range []string{"password", "api_key", "Authorization", "set-cookie", "credential"} {
		if !redact.IsSensitiveKey(key) {
			t.Errorf("敏感键未识别: %s", key)
		}
	}
	if redact.IsSensitiveKey("username") {
		t.Fatal("普通键被误判")
	}
	long := strings.Repeat("x", 300)
	if got := redact.Shorten(long, 20); len([]rune(got)) > 25 {
		t.Fatalf("摘要未截断: %d", len([]rune(got)))
	}
}
