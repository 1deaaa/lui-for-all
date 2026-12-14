package audit_test

import (
	"context"
	"testing"

	"lui-for-all/backend/internal/audit"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/store"
	"lui-for-all/backend/internal/store/memory"
)

func TestThreeAuditKindsAreRedactedAndQueryable(t *testing.T) {
	f := store.New(memory.New())
	svc := audit.NewService(f)
	ctx := context.Background()
	if err := svc.PolicyVerdict(ctx, "run1", "p1", "tr1", "GET:/x", "cap1",
		contract.ActionAllow, contract.SafetyReadonlySafe, contract.PermissionAuthenticated,
		[]string{"method=GET"}, map[string]any{"password": "raw"}); err != nil {
		t.Fatal(err)
	}
	if err := svc.HTTPExecution(ctx, "run1", "p1", "tr1", "req1", "cap1", "GET",
		"http://target/items?token=abc", map[string]string{"Authorization": "Bearer secret-value"},
		map[string]any{"api_key": "sk-1"}, map[string]any{"email": "a@b.com"},
		200, 12, 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := svc.ModelCall(ctx, "run1", "p1", "tr1", "openai", "gpt-4o", "summary",
		42, map[string]any{"total_tokens": 100}, true, ""); err != nil {
		t.Fatal(err)
	}
	all, err := svc.List(ctx, "run1", "")
	if err != nil || len(all) != 3 {
		t.Fatalf("审计记录数错误: %d %v", len(all), err)
	}
	for _, record := range all {
		raw, _ := contract.MarshalString(record.Payload)
		if containsAny(raw, "secret-value", "sk-1", `"password":"raw"`) {
			t.Fatalf("审计记录含明文凭据: %s", raw)
		}
	}
	policies, err := svc.List(ctx, "run1", "policy")
	if err != nil || len(policies) != 1 || policies[0].Kind != "policy" {
		t.Fatalf("按类型查询失败: %d %v", len(policies), err)
	}
	httpRecords, _ := svc.List(ctx, "run1", "http_execution")
	if len(httpRecords) != 1 {
		t.Fatal("HTTP 执行审计缺失")
	}
	headers := httpRecords[0].Payload["headers_redacted"]
	if headers == nil {
		t.Fatal("请求头审计缺失")
	}
	if svc.Store == nil {
		t.Fatal("存储未注入")
	}
}

func containsAny(s string, parts ...string) bool {
	for _, p := range parts {
		if len(p) > 0 && stringContains(s, p) {
			return true
		}
	}
	return false
}

func stringContains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
