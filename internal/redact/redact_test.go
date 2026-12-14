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
				map[string]any{"token": "t1", "name": "ok"},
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
	if item["token"] != "***REDACTED***" || item["name"] != "ok" {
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
