package app_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"lui-for-all/backend/internal/agent"
	"lui-for-all/backend/internal/app"
	"lui-for-all/backend/internal/build"
	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/execution"
	luiruntime "lui-for-all/backend/internal/runtime"
	"lui-for-all/backend/internal/store"
	"lui-for-all/backend/internal/store/memory"
	"lui-for-all/backend/internal/store/wal"
)

const readOnlyOpenAPI = `{
 "openapi":"3.0.0","info":{"title":"只读系统","version":"1"},
 "paths":{"/items":{"get":{"operationId":"listItems","responses":{"200":{"description":"ok"}}}}}
}`

const writeOnlyOpenAPI = `{
 "openapi":"3.0.0","info":{"title":"写入系统","version":"1"},
 "paths":{"/items":{"post":{"operationId":"createItem","responses":{"201":{"description":"created"}}}}}
}`

var fixedTime = time.Date(2026, 11, 8, 5, 0, 0, 0, time.UTC)

type appHarness struct {
	svc       *app.Service
	facade    *store.Facade
	transport *execution.FakeTransport
}

func newApp(t *testing.T, f *store.Facade, openapi string) *appHarness {
	t.Helper()
	c := clock.NewFake(fixedTime)
	transport := &execution.FakeTransport{Response: execution.TransportResponse{
		Status: 200, Body: map[string]any{"items": []any{}},
	}}
	svc := app.NewService(f, c, transport)
	ctx := context.Background()
	if _, err := svc.EnsureProject(ctx, store.Project{
		ID: "p1", Name: "项目一", Slug: "p1", BaseURL: "http://target",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Discover(ctx, build.DiscoverRequest{
		ProjectID: "p1", BaseURL: "http://target", OpenAPI: []byte(openapi),
	}); err != nil {
		t.Fatalf("建图失败: %v", err)
	}
	return &appHarness{svc: svc, facade: f, transport: transport}
}

func (h *appHarness) start(ctx context.Context, intent string) (contract.TaskRun, error) {
	outcome, err := h.svc.StartTask(ctx, app.StartRequest{
		ProjectID: "p1", SessionID: "s1", Intent: intent,
		Principal: contract.Principal{Subject: "lui-admin", Kind: "admin", ProjectID: "p1", Scopes: []string{"*"}},
	})
	return outcome.TaskRun, err
}

func TestEndToEndReadOnlyTask(t *testing.T) {
	h := newApp(t, store.New(memory.New()), readOnlyOpenAPI)
	ctx := context.Background()
	session, err := h.svc.CreateSession(ctx, "p1", "会话一")
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := h.svc.StartTask(ctx, app.StartRequest{
		ProjectID: "p1", SessionID: session.ID, Intent: "列出 items",
		Principal: contract.Principal{Subject: "lui-admin", Kind: "admin", ProjectID: "p1", Scopes: []string{"*"}},
	})
	if err != nil {
		t.Fatalf("端到端执行失败: %v", err)
	}
	if outcome.TaskRun.Status != contract.TaskCompleted {
		t.Fatalf("任务状态错误: %s", outcome.TaskRun.Status)
	}
	if len(outcome.TaskRun.Artifacts) == 0 || len(outcome.TaskRun.UIBlocks) == 0 {
		t.Fatal("artifact 或 UI Block 未汇总")
	}
	events, _ := h.svc.TaskEvents(ctx, outcome.TaskRun.ID, 0)
	if len(events) < 6 {
		t.Fatalf("运行时事件落账不足: %d", len(events))
	}
	audits, _ := h.svc.TaskAudit(ctx, outcome.TaskRun.ID)
	if len(audits) < 3 {
		t.Fatalf("审计记录不足: %d", len(audits))
	}
	messages, _ := h.svc.ListMessages(ctx, session.ID)
	if len(messages) != 2 || messages[0].Role != "user" || messages[1].Role != "assistant" {
		t.Fatalf("消息落账错误: %+v", messages)
	}
	graph, err := h.svc.ActiveGraph(ctx, "p1")
	if err != nil || len(graph.RouteMap.Routes) != 1 {
		t.Fatal("契约完整回读失败")
	}
}

func TestEndToEndApprovalResumeDoesNotDuplicateSideEffect(t *testing.T) {
	h := newApp(t, store.New(memory.New()), writeOnlyOpenAPI)
	ctx := context.Background()
	outcome, err := h.svc.StartTask(ctx, app.StartRequest{
		ProjectID: "p1", SessionID: "s1", Intent: "创建 item",
		Principal: contract.Principal{Subject: "lui-admin", Kind: "admin", ProjectID: "p1", Scopes: []string{"*"}},
	})
	if err != nil {
		t.Fatalf("写操作应停在审批门而非报错: %v", err)
	}
	if !outcome.NeedApproval || outcome.TaskRun.Status != contract.TaskWaitingApproval {
		t.Fatalf("未进入审批状态: %+v", outcome.TaskRun)
	}
	approvals, _ := h.svc.TaskApprovals(ctx, outcome.TaskRun.ID)
	if len(approvals) != 1 {
		t.Fatalf("审批单数量错误: %d", len(approvals))
	}
	a := approvals[0]
	approval, resumed, err := h.svc.DecideApproval(ctx, contract.ApprovalDecision{
		ApprovalID: a.ID, BatchID: a.BatchID, WriteID: a.WriteID,
		ApprovedIDs: []string{a.WriteID}, Principal: "lui-admin",
	})
	if err != nil {
		t.Fatalf("审批恢复失败: %v", err)
	}
	if approval.Status != contract.ApprovalResumed && approval.Status != contract.ApprovalApproved {
		t.Fatalf("审批状态异常: %s", approval.Status)
	}
	if resumed.TaskRun.Status != contract.TaskCompleted {
		t.Fatalf("恢复后任务未完成: %s", resumed.TaskRun.Status)
	}
	if h.transport.Calls != 1 {
		t.Fatalf("副作用执行了 %d 次，幂等失效", h.transport.Calls)
	}
	// 再次恢复同一任务不得重复执行。
	if _, _, err := h.svc.DecideApproval(ctx, contract.ApprovalDecision{
		ApprovalID: a.ID, ApprovedIDs: []string{a.WriteID}, Principal: "lui-admin",
	}); err != nil {
		t.Fatalf("重复提交应被幂等接受: %v", err)
	}
	if h.transport.Calls != 1 {
		t.Fatal("重复审批导致副作用重放")
	}
}

func TestStartTaskEnforcesProjectBoundary(t *testing.T) {
	h := newApp(t, store.New(memory.New()), readOnlyOpenAPI)
	_, err := h.svc.StartTask(context.Background(), app.StartRequest{
		ProjectID: "p1", Intent: "x",
		Principal: contract.Principal{Subject: "u", Kind: "user", ProjectID: "other"},
	})
	if err == nil {
		t.Fatal("跨项目主体必须被拒绝")
	}
}

func TestStopTaskAndRecovery(t *testing.T) {
	h := newApp(t, store.New(memory.New()), readOnlyOpenAPI)
	ctx := context.Background()
	run, err := h.start(ctx, "列出 items")
	if err != nil {
		t.Fatal(err)
	}
	// 对齐 Python stop_task_run：终态停止返回原状态 + stream_cancelled=false，不报错。
	stopped, err := h.svc.StopTask(ctx, run.ID)
	if err != nil || stopped.Status != contract.TaskCompleted {
		t.Fatalf("终态停止应返回原状态: %+v %v", stopped, err)
	}
	// 构造一个运行中任务并取消。
	pending, err := h.svc.Tasks.Create(ctx, "p1", "s1", "pending")
	if err != nil {
		t.Fatal(err)
	}
	cancelled, err := h.svc.StopTask(ctx, pending.ID)
	if err != nil || cancelled.Status != contract.TaskCancelled {
		t.Fatalf("取消任务失败: %+v %v", cancelled, err)
	}
	state, _, err := h.svc.Tasks.Recover(ctx, pending.ID)
	if err != nil || state != contract.RecoveryCompleted {
		t.Fatalf("取消后恢复状态错误: %s %v", state, err)
	}
}

func TestWALRestartKeepsAllBusinessState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.wal")
	engine, err := wal.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	h := newApp(t, store.New(engine), readOnlyOpenAPI)
	ctx := context.Background()
	run, err := h.start(ctx, "列出 items")
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := wal.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	f := store.New(reopened)
	restored := app.NewService(f, clock.NewFake(fixedTime), &execution.FakeTransport{})
	stored, err := restored.GetTaskRun(ctx, run.ID)
	if err != nil || stored.Status != contract.TaskCompleted {
		t.Fatalf("重启后任务状态丢失: %+v %v", stored, err)
	}
	events, _ := restored.TaskEvents(ctx, run.ID, 0)
	if len(events) < 6 {
		t.Fatalf("重启后事件丢失: %d", len(events))
	}
	if _, err := restored.ActiveGraph(ctx, "p1"); err != nil {
		t.Fatalf("重启后契约丢失: %v", err)
	}
	if _, err := f.GetIdempotency(ctx, run.Artifacts[0].IdempotencyKey); err != nil {
		t.Fatalf("重启后幂等记录丢失: %v", err)
	}
	// 四态恢复：已完成任务不得重放。
	if _, err := restored.Orchestrator.Run(ctx, runtimeRunInput(stored)); err != nil {
		t.Fatalf("重启后误判状态: %v", err)
	}
}

func runtimeRunInput(run contract.TaskRun) luiruntime.RunInput {
	return luiruntime.RunInput{
		TaskRun: run, Intent: run.Intent,
		Principal:          contract.Principal{Subject: "lui-admin", Kind: "admin", ProjectID: run.ProjectID, Scopes: []string{"*"}},
		AccessibleRouteIDs: map[string]bool{"GET:/items": true},
	}
}

// fakeAgent 记录调用次数，用于确认审批恢复走编排层而不是回退到确定性管线。
type fakeAgent struct {
	runCalls    int
	resumeCalls int
	out         agent.Output
}

func (f *fakeAgent) Run(context.Context, agent.Input) (agent.Output, error) {
	f.runCalls++
	return f.out, nil
}

func (f *fakeAgent) Resume(context.Context, agent.Input) (agent.Output, error) {
	f.resumeCalls++
	return f.out, nil
}

func TestDecideApprovalRoutesToEinoResume(t *testing.T) {
	h := newApp(t, store.New(memory.New()), writeOnlyOpenAPI)
	ctx := context.Background()
	outcome, err := h.svc.StartTask(ctx, app.StartRequest{
		ProjectID: "p1", SessionID: "s1", Intent: "创建 item",
		Principal: contract.Principal{Subject: "lui-admin", Kind: "admin", ProjectID: "p1", Scopes: []string{"*"}},
	})
	if err != nil || !outcome.NeedApproval {
		t.Fatalf("未进入审批: %v %+v", err, outcome)
	}
	approvals, _ := h.svc.TaskApprovals(ctx, outcome.TaskRun.ID)
	if len(approvals) == 0 {
		t.Fatal("缺少审批单")
	}
	a := approvals[0]
	fake := &fakeAgent{out: agent.Output{
		Status: "completed", FinalAnswer: "审批后完成",
		Artifacts: []contract.ExecutionArtifact{{ArtifactID: "a1", RouteID: a.RouteID}},
	}}
	h.svc.Agent = fake
	if _, resumed, err := h.svc.DecideApproval(ctx, contract.ApprovalDecision{
		ApprovalID: a.ID, BatchID: a.BatchID, WriteID: a.WriteID,
		ApprovedIDs: []string{a.WriteID}, Principal: "lui-admin",
	}); err != nil {
		t.Fatalf("审批恢复失败: %v", err)
	} else if resumed.TaskRun.Status != contract.TaskCompleted {
		t.Fatalf("恢复后任务未完成: %s", resumed.TaskRun.Status)
	}
	if fake.resumeCalls != 1 || fake.runCalls != 0 {
		t.Fatalf("审批恢复未走编排层: resume=%d run=%d", fake.resumeCalls, fake.runCalls)
	}
	run, _ := h.svc.GetTaskRun(ctx, outcome.TaskRun.ID)
	if run.Summary != "审批后完成" || len(run.Artifacts) != 1 {
		t.Fatalf("编排结果未回写业务记录: %+v", run)
	}
}
