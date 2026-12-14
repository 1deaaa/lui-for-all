package policy_test

import (
	"strings"
	"testing"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/policy"
)

func TestSafetyClassifierTable(t *testing.T) {
	cases := []struct {
		method, path string
		want         contract.SafetyLevel
	}{
		{"GET", "/api/items", contract.SafetyReadonlySafe},
		{"POST", "/api/items", contract.SafetySoftWrite},
		{"DELETE", "/api/items", contract.SafetyHardWrite},
		{"GET", "/api/admin/roles", contract.SafetyCritical},
		{"GET", "/api/vault/password", contract.SafetyReadonlySensitive},
		{"POST", "/api/auth/token", contract.SafetyHardWrite},
	}
	for _, tc := range cases {
		if got := policy.Classify(tc.method, tc.path); got != tc.want {
			t.Errorf("Classify(%s %s) = %s, want %s", tc.method, tc.path, got, tc.want)
		}
	}
	if signals := policy.ClassificationSignals("GET", "/api/admin/secret"); len(signals) < 2 {
		t.Fatal("分类应返回可解释信号")
	}
}

func TestEightRedactionRules(t *testing.T) {
	cases := []struct {
		field, value, want string
	}{
		{"password", "hunter2", "***REDACTED***"},
		{"access_token", "abc", "***REDACTED***"},
		{"api_key", "sk-x", "***REDACTED***"},
		{"client_secret", "s", "***REDACTED***"},
		{"credential", "c", "***REDACTED***"},
		{"email", "alice@example.com", "a***@example.com"},
		{"phone", "13800138000", "138****8000"},
		{"id_card", "110101199001011234", "1101***********1234"},
	}
	for _, tc := range cases {
		if got := policy.RedactField(tc.field, tc.value); got != tc.want {
			t.Errorf("RedactField(%q,%q) = %q, want %q", tc.field, tc.value, got, tc.want)
		}
	}
	if got := policy.RedactField("nickname", "keep-me"); got != "keep-me" {
		t.Fatalf("非敏感字段不应脱敏: %q", got)
	}
	nested := map[string]any{
		"password": "secret",
		"user":     map[string]any{"api_key": "sk-1", "email": "bob@x.com"},
		"items":    []any{map[string]any{"token": "t"}},
		"count":    3,
	}
	clean := policy.Redact(nested).(map[string]any)
	if clean["password"] != "***REDACTED***" || clean["count"] != 3 {
		t.Fatalf("递归脱敏失败: %+v", clean)
	}
	user := clean["user"].(map[string]any)
	if user["api_key"] != "***REDACTED***" || !strings.Contains(user["email"].(string), "***") {
		t.Fatalf("嵌套脱敏失败: %+v", user)
	}
	items := clean["items"].([]any)
	if items[0].(map[string]any)["token"] != "***REDACTED***" {
		t.Fatal("数组内脱敏失败")
	}
	if nested["password"] != "secret" {
		t.Fatal("脱敏不得修改原对象")
	}
}

func TestPermissionAndEvaluate(t *testing.T) {
	admin := contract.Principal{Subject: "lui-admin", Kind: "admin"}
	user := contract.Principal{Subject: "u", Kind: "user", Scopes: []string{}}
	if ok, _ := policy.CheckPermission(admin, contract.PermissionAdmin); !ok {
		t.Fatal("管理员应具备 admin 权限")
	}
	if ok, reason := policy.CheckPermission(user, contract.PermissionAdmin); ok || reason == "" {
		t.Fatal("普通用户不应具备 admin 权限且需给出原因")
	}
	v, err := policy.Evaluate(admin, "GET:/items", "GET", "/api/items", "critical")
	if err != nil || v.Action != contract.ActionAllow {
		t.Fatalf("只读能力应放行: %+v %v", v, err)
	}
	ignored := false
	for _, reason := range v.Reasons {
		if strings.Contains(reason, "忽略 LLM 自报") {
			ignored = true
		}
	}
	if !ignored {
		t.Fatal("LLM 自报安全等级应被记录为忽略")
	}
	v2, err := policy.Evaluate(admin, "POST:/x", "POST", "/api/items", "")
	if err != nil || v2.Action != contract.ActionConfirm {
		t.Fatalf("写操作应进入审批: %+v %v", v2, err)
	}
	if _, err := policy.Evaluate(user, "GET:/admin", "GET", "/api/admin/roles", ""); err == nil {
		t.Fatal("普通用户访问 critical 能力应被阻断")
	}
}
