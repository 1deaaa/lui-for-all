package execution_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/execution"
	"lui-for-all/backend/internal/store"
	"lui-for-all/backend/internal/store/memory"
)

var fixedNow = time.Date(2026, 11, 8, 3, 0, 0, 0, time.UTC)

type env struct {
	facade       *execution.Facade
	store        *store.Facade
	clock        *clock.Fake
	transport    *execution.FakeTransport
	capabilityID string
	routeID      string
}

func setup(t *testing.T, safety contract.SafetyLevel, permission contract.PermissionLevel, transport *execution.FakeTransport) env {
	t.Helper()
	f := store.New(memory.New())
	c := clock.NewFake(fixedNow)
	rv, err := contract.ComputeVersion("route_map", "fp", []string{"GET:/things"}, 0.9, fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	cv, err := contract.ComputeVersion("capability_graph", "fp", []string{"cap1"}, 0.9, fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	artifact := contract.GraphArtifact{
		ProjectID: "p1",
		RouteMap: contract.RouteMap{
			Version: rv, ProjectID: "p1", BaseURL: "http://target", SourceFingerprint: "fp",
			Routes: []contract.RouteInfo{{
				RouteID: "GET:/things", Method: "GET", Path: "/things",
				Parameters: []contract.Parameter{{Name: "q", In: "query", Type: "string", Required: true}},
			}},
			DiscoveredAt: fixedNow,
		},
		CapabilityGraph: contract.CapabilityGraph{
			Version: cv, ProjectID: "p1", RouteMapVersionID: rv.ID, GeneratedAt: fixedNow,
			Capabilities: []contract.Capability{{
				CapabilityID: "cap1", RouteID: "GET:/things",
				Safety: safety, Permission: permission, Confidence: 0.9,
			}},
		},
	}
	if err := artifact.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := f.CommitGraph(context.Background(), artifact, fixedNow); err != nil {
		t.Fatal(err)
	}
	return env{
		facade: execution.NewFacade(f, c, transport), store: f, clock: c,
		transport: transport, capabilityID: "cap1", routeID: "GET:/things",
	}
}

func (e env) request() execution.ExecutionRequest {
	return execution.ExecutionRequest{
		TaskRunID: "run-1", StepID: "step-1", ProjectID: "p1", SessionID: "s1",
		CapabilityID: e.capabilityID, RouteID: e.routeID,
		IdempotencyKey: "idem-1", Params: map[string]any{"q": "abc"},
		Principal:          contract.Principal{Subject: "lui-admin", Kind: "admin", ProjectID: "p1", Scopes: []string{"*"}},
		AccessibleRouteIDs: map[string]bool{"GET:/things": true},
	}
}

func TestFacadeExecutesOnceAndPersistsEvents(t *testing.T) {
	e := setup(t, contract.SafetyReadonlySafe, contract.PermissionAuthenticated,
		&execution.FakeTransport{Response: execution.TransportResponse{
			Status: 200, Body: map[string]any{"ok": true, "password": "secret"},
		}})
	ctx := context.Background()
	first, err := e.facade.Execute(ctx, e.request())
	if err != nil {
		t.Fatalf("首次执行失败: %v", err)
	}
	if first.FromCache || first.HTTPStatus != 200 || e.transport.Calls != 1 {
		t.Fatalf("首次执行结果异常: %+v calls=%d", first, e.transport.Calls)
	}
	if first.Response["password"] != "***REDACTED***" {
		t.Fatalf("响应未脱敏: %+v", first.Response)
	}
	if first.PolicyVerdict.Action != contract.ActionAllow {
		t.Fatalf("策略判定错误: %+v", first.PolicyVerdict)
	}
	second, err := e.facade.Execute(ctx, e.request())
	if err != nil || !second.FromCache {
		t.Fatalf("重复执行必须命中幂等缓存: %+v %v", second, err)
	}
	if e.transport.Calls != 1 {
		t.Fatalf("幂等失效，副作用执行了 %d 次", e.transport.Calls)
	}
	events, err := e.store.ListEvents(ctx, "run-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[contract.EventType]bool{}
	for _, ev := range events {
		seen[ev.Type] = true
		if ev.Seq <= 0 || ev.DedupKey == "" {
			t.Fatalf("事件不满足可排序可去重: %+v", ev)
		}
	}
	if !seen[contract.EventToolStarted] || !seen[contract.EventToolCompleted] {
		t.Fatalf("运行时事件未落账: %+v", seen)
	}
	audits, _ := e.store.ListAudit(ctx, "run-1")
	if len(audits) < 2 {
		t.Fatalf("策略与执行审计未落账: %d", len(audits))
	}
	record, err := e.store.GetIdempotency(ctx, "idem-1")
	if err != nil || record.Status != store.IdempotencyCompleted {
		t.Fatalf("幂等记录未完成: %+v %v", record, err)
	}
}

func TestFacadeBlocksCriticalAndIgnoresLLMSafety(t *testing.T) {
	e := setup(t, contract.SafetyCritical, contract.PermissionAdmin, &execution.FakeTransport{})
	req := e.request()
	req.LLMReportedSafety = "readonly_safe" // 模拟 LLM 自报低风险
	res, err := e.facade.Execute(context.Background(), req)
	if !errors.Is(err, execution.ErrApprovalRequired) || !res.NeedApproval {
		t.Fatalf("CRITICAL 必须进入审批门（对齐 Python 双源头）: %+v %v", res, err)
	}
	if !res.PolicyVerdict.IgnoredLLMSafety {
		t.Fatal("LLM 自报安全等级未被标记忽略")
	}
	if e.transport.Calls != 0 {
		t.Fatal("审批前不得触发传输")
	}
}

func TestFacadeApprovalGateAndIdempotentResume(t *testing.T) {
	e := setup(t, contract.SafetySoftWrite, contract.PermissionOperator, &execution.FakeTransport{
		Response: execution.TransportResponse{Status: 200, Body: map[string]any{"created": true}},
	})
	ctx := context.Background()
	req := e.request()
	req.Principal.Scopes = []string{"operator", "*"}
	first, err := e.facade.Execute(ctx, req)
	if !errors.Is(err, execution.ErrApprovalRequired) || !first.NeedApproval {
		t.Fatalf("写操作必须进入审批门: %+v %v", first, err)
	}
	if e.transport.Calls != 0 {
		t.Fatal("审批前不得执行副作用")
	}
	approvals, err := e.store.ListApprovals(ctx, "run-1")
	if err != nil || len(approvals) != 1 || approvals[0].Status != contract.ApprovalPending {
		t.Fatalf("审批单未持久化: %+v %v", approvals, err)
	}
	decision := contract.ApprovalDecision{
		ApprovalID: first.ApprovalID, WriteID: req.IdempotencyKey,
		ApprovedIDs: []string{req.IdempotencyKey}, Principal: "lui-admin",
	}
	approved, err := e.facade.Approval.Decide(ctx, decision)
	if err != nil || approved.Status != contract.ApprovalApproved {
		t.Fatalf("批准失败: %+v %v", approved, err)
	}
	second, err := e.facade.Execute(ctx, req)
	if err != nil || second.NeedApproval {
		t.Fatalf("批准后执行失败: %+v %v", second, err)
	}
	if e.transport.Calls != 1 {
		t.Fatalf("批准后应恰好执行一次，实际 %d", e.transport.Calls)
	}
	if _, err := e.facade.Approval.Decide(ctx, decision); err != nil {
		t.Fatalf("重复提交应被幂等接受: %v", err)
	}
	third, err := e.facade.Execute(ctx, req)
	if err != nil || !third.FromCache {
		t.Fatalf("重复执行应命中缓存: %+v %v", third, err)
	}
	if e.transport.Calls != 1 {
		t.Fatal("恢复过程重复执行了外部副作用")
	}
}

func TestFacadeRejectsExpiredApproval(t *testing.T) {
	e := setup(t, contract.SafetySoftWrite, contract.PermissionOperator, &execution.FakeTransport{})
	ctx := context.Background()
	first, _ := e.facade.Execute(ctx, e.request())
	e.clock.Advance(10 * time.Minute)
	_, err := e.facade.Approval.Decide(ctx, contract.ApprovalDecision{
		ApprovalID: first.ApprovalID, ApprovedIDs: []string{"idem-1"}, Principal: "admin",
	})
	if err == nil {
		t.Fatal("过期审批必须被拒绝")
	}
	stored, _ := e.store.GetApproval(ctx, first.ApprovalID)
	if stored.Status != contract.ApprovalExpired {
		t.Fatalf("过期状态未落库: %s", stored.Status)
	}
}

func TestFacadeClassifiesFailures(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(e *env, req *execution.ExecutionRequest)
		want    contract.FailureKind
	}{
		{"参数错误", func(e *env, req *execution.ExecutionRequest) { req.Params = map[string]any{} }, contract.FailureParameter},
		{"策略拒绝", func(e *env, req *execution.ExecutionRequest) { req.AccessibleRouteIDs = map[string]bool{} }, contract.FailurePolicyRejected},
		{"能力绑定失败", func(e *env, req *execution.ExecutionRequest) { req.CapabilityID = "unknown" }, contract.FailureParameter},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := setup(t, contract.SafetyReadonlySafe, contract.PermissionAuthenticated, &execution.FakeTransport{})
			req := e.request()
			tc.prepare(&e, &req)
			res, err := e.facade.Execute(context.Background(), req)
			if err == nil || res.Failure == nil || res.Failure.Kind != tc.want {
				t.Fatalf("失败分类错误: %+v %v", res, err)
			}
			if e.transport.Calls != 0 {
				t.Fatal("失败前置校验不得触发传输")
			}
		})
	}
	t.Run("上游非成功", func(t *testing.T) {
		e := setup(t, contract.SafetyReadonlySafe, contract.PermissionAuthenticated,
			&execution.FakeTransport{Response: execution.TransportResponse{Status: 503}})
		res, err := e.facade.Execute(context.Background(), e.request())
		if err == nil || res.Failure == nil || res.Failure.Kind != contract.FailureUpstream {
			t.Fatalf("上游错误分类失败: %+v %v", res, err)
		}
	})
	t.Run("传输超时", func(t *testing.T) {
		e := setup(t, contract.SafetyReadonlySafe, contract.PermissionAuthenticated,
			&execution.FakeTransport{Err: context.DeadlineExceeded})
		res, err := e.facade.Execute(context.Background(), e.request())
		if err == nil || res.Failure == nil || res.Failure.Kind != contract.FailureTimeout {
			t.Fatalf("超时分类失败: %+v %v", res, err)
		}
	})
}

func TestPolicyFacadeFailsClosedOnEmptyAccessibleSet(t *testing.T) {
	p := &execution.PolicyFacade{}
	verdict, err := p.Evaluate(context.Background(), execution.PolicyInput{
		Principal:  contract.Principal{Subject: "u", Kind: "user", ProjectID: "p1"},
		ProjectID:  "p1",
		Capability: contract.Capability{Safety: contract.SafetyReadonlySafe, Permission: contract.PermissionAuthenticated},
		RouteID:    "GET:/x",
	})
	if err != nil {
		t.Fatal(err)
	}
	if verdict.Action != contract.ActionBlock {
		t.Fatal("空可达集必须拒绝，不得绕过策略")
	}
}

func TestHTTPTransportInjectsIdempotencyAndRedacts(t *testing.T) {
	var gotHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		w.Header().Set("Set-Cookie", "sid=secret")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"token":"abc","ok":true}`))
	}))
	defer srv.Close()
	transport := execution.NewHTTPTransport(5 * time.Second)
	resp, err := transport.Do(context.Background(), execution.TransportRequest{
		Method: "GET", URL: srv.URL + "/things", IdempotencyKey: "idem-42",
		TraceID: "trace-1", RedactResponse: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != 200 || resp.Body["token"] != "***REDACTED***" {
		t.Fatalf("响应脱敏失败: %+v", resp)
	}
	if gotHeaders.Get("Idempotency-Key") != "idem-42" || gotHeaders.Get("X-Request-ID") != "idem-42" {
		t.Fatalf("幂等键未注入传输层: %+v", gotHeaders)
	}
	if gotHeaders.Get("X-Trace-ID") != "trace-1" {
		t.Fatal("追踪标识未注入")
	}
	if resp.Headers["Set-Cookie"] != "***REDACTED***" {
		t.Fatalf("响应头未脱敏: %+v", resp.Headers)
	}
}
