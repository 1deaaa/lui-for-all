package execution_test

import (
	"context"
	"testing"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/execution"
)

// 流式/分页采集必须复用同一执行门面：策略、幂等、artifact、事件与审计都不能旁路。
func TestFacadeCollectRunsThroughSameGate(t *testing.T) {
	e := setup(t, contract.SafetyReadonlySafe, contract.PermissionAuthenticated, &execution.FakeTransport{})
	ctx := context.Background()
	calls := 0
	res, err := e.facade.Collect(ctx, e.request(), func(ctx context.Context, baseURL string, headers, cookies map[string]string) (execution.CollectOutcome, error) {
		calls++
		if baseURL != "http://target" {
			t.Fatalf("采集未拿到契约基址: %q", baseURL)
		}
		return execution.CollectOutcome{Status: 200, Collected: map[string]any{"events": 3}, EventsCount: 3}, nil
	})
	if err != nil {
		t.Fatalf("采集失败: %v", err)
	}
	if calls != 1 {
		t.Fatalf("采集回调次数错误: %d", calls)
	}
	if res.Artifact.ArtifactID == "" || res.Artifact.RouteID != "GET:/things" {
		t.Fatalf("采集未产生 artifact: %+v", res.Artifact)
	}
	if res.Response["events_count"] != 3 {
		t.Fatalf("采集结果未落账: %+v", res.Response)
	}
	if e.transport.Calls != 0 {
		t.Fatal("采集不应走普通传输适配器")
	}

	// 同一幂等键重放：不得重复采集。
	calls = 0
	again, err := e.facade.Collect(ctx, e.request(), func(context.Context, string, map[string]string, map[string]string) (execution.CollectOutcome, error) {
		calls++
		return execution.CollectOutcome{}, nil
	})
	if err != nil || !again.FromCache || calls != 0 {
		t.Fatalf("采集幂等失效: %+v calls=%d err=%v", again, calls, err)
	}

	events, _ := e.store.ListEvents(ctx, "run-1", 0)
	found := false
	for _, ev := range events {
		if ev.Type == contract.EventToolCompleted {
			found = true
		}
	}
	if !found {
		t.Fatal("采集事件未落账")
	}
	if audits, _ := e.store.ListAudit(ctx, "run-1"); len(audits) < 2 {
		t.Fatalf("采集审计未落账: %d", len(audits))
	}
}

// 策略拒绝时采集回调绝不能被调用。
func TestFacadeCollectBlockedByPolicy(t *testing.T) {
	e := setup(t, contract.SafetyCritical, contract.PermissionPublic, &execution.FakeTransport{})
	calls := 0
	_, err := e.facade.Collect(context.Background(), e.request(),
		func(context.Context, string, map[string]string, map[string]string) (execution.CollectOutcome, error) {
			calls++
			return execution.CollectOutcome{}, nil
		})
	if err == nil {
		t.Fatal("高危能力必须被策略拒绝")
	}
	if calls != 0 {
		t.Fatal("策略拒绝后仍触发了采集")
	}
}

// 采集失败必须被分类为可审计的失败，而不是静默成功。
func TestFacadeCollectClassifiesFailure(t *testing.T) {
	e := setup(t, contract.SafetyReadonlySafe, contract.PermissionAuthenticated, &execution.FakeTransport{})
	res, err := e.facade.Collect(context.Background(), e.request(),
		func(context.Context, string, map[string]string, map[string]string) (execution.CollectOutcome, error) {
			return execution.CollectOutcome{}, context.DeadlineExceeded
		})
	if err == nil || res.Failure == nil {
		t.Fatalf("采集超时必须分类失败: %+v %v", res, err)
	}
	if res.Artifact.FailureKind == contract.FailureNone {
		t.Fatalf("artifact 未记录失败类型: %+v", res.Artifact)
	}
}
