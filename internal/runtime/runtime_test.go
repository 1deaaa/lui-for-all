package runtime_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/execution"
	luiruntime "lui-for-all/backend/internal/runtime"
	"lui-for-all/backend/internal/store"
	"lui-for-all/backend/internal/store/memory"
)

var fixed = time.Date(2026, 11, 8, 4, 0, 0, 0, time.UTC)

type harness struct {
	store     *store.Facade
	clock     *clock.Fake
	exec      *execution.Facade
	orch      *luiruntime.Orchestrator
	tasks     *luiruntime.TaskRunManager
	transport *execution.FakeTransport
}

func newHarness(t *testing.T, safety contract.SafetyLevel) *harness {
	t.Helper()
	f := store.New(memory.New())
	c := clock.NewFake(fixed)
	transport := &execution.FakeTransport{Response: execution.TransportResponse{
		Status: 200, Body: map[string]any{"ok": true},
	}}
	rv, _ := contract.ComputeVersion("route_map", "fp", "routes", 0.9, fixed)
	cv, _ := contract.ComputeVersion("capability_graph", "fp", "caps", 0.9, fixed)
	artifact := contract.GraphArtifact{
		ProjectID: "p1",
		RouteMap: contract.RouteMap{
			Version: rv, ProjectID: "p1", BaseURL: "http://target", SourceFingerprint: "fp",
			Routes:       []contract.RouteInfo{{RouteID: "GET:/items", Method: "GET", Path: "/items"}},
			DiscoveredAt: fixed,
		},
		CapabilityGraph: contract.CapabilityGraph{
			Version: cv, ProjectID: "p1", RouteMapVersionID: rv.ID, GeneratedAt: fixed,
			Capabilities: []contract.Capability{{
				CapabilityID: "cap1", RouteID: "GET:/items", Safety: safety,
				Permission: contract.PermissionAuthenticated,
			}},
		},
	}
	if err := artifact.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := f.CommitGraph(context.Background(), artifact, fixed); err != nil {
		t.Fatal(err)
	}
	exec := execution.NewFacade(f, c, transport)
	return &harness{
		store: f, clock: c, exec: exec, transport: transport,
		orch:  luiruntime.NewOrchestrator(f, c, exec),
		tasks: luiruntime.NewTaskRunManager(f, c),
	}
}

func (h *harness) input(run contract.TaskRun) luiruntime.RunInput {
	return luiruntime.RunInput{
		TaskRun: run, Intent: "读取 items",
		Principal:          contract.Principal{Subject: "lui-admin", Kind: "admin", ProjectID: "p1", Scopes: []string{"*"}},
		AccessibleRouteIDs: map[string]bool{"GET:/items": true},
	}
}

func TestTaskRunManagerTransitionsAndRecovery(t *testing.T) {
	h := newHarness(t, contract.SafetyReadonlySafe)
	ctx := context.Background()
	run, err := h.tasks.Create(ctx, "p1", "s1", "用户意图")
	if err != nil {
		t.Fatal(err)
	}
	events, _ := h.store.ListEvents(ctx, run.ID, 0)
	if len(events) != 2 {
		t.Fatalf("创建任务应写入 2 条初始事件，实际 %d", len(events))
	}
	if err := h.tasks.Transition(ctx, &run, contract.TaskRunning, "开始"); err != nil {
		t.Fatal(err)
	}
	if err := h.tasks.Transition(ctx, &run, contract.TaskPending, "非法回退"); err == nil {
		t.Fatal("非法状态转换必须被拒绝")
	}
	state, stored, err := h.tasks.Recover(ctx, run.ID)
	if err != nil || state != contract.RecoveryInProgress || stored.Status != contract.TaskRunning {
		t.Fatalf("恢复状态错误: %s %+v %v", state, stored, err)
	}
	if err := h.tasks.Transition(ctx, &run, contract.TaskCompleted, "完成"); err != nil {
		t.Fatal(err)
	}
	state, _, _ = h.tasks.Recover(ctx, run.ID)
	if state != contract.RecoveryCompleted {
		t.Fatalf("终态应判定 completed，实际 %s", state)
	}
	run.Status = contract.TaskResultUnknown
	_ = h.tasks.Save(ctx, run)
	state, _, _ = h.tasks.Recover(ctx, run.ID)
	if state != contract.RecoveryUnknown {
		t.Fatalf("结果未知态判定错误: %s", state)
	}
}

func TestSSEWriterFrameAndReplay(t *testing.T) {
	h := newHarness(t, contract.SafetyReadonlySafe)
	ctx := context.Background()
	run, _ := h.tasks.Create(ctx, "p1", "s1", "intent")
	_, _ = h.tasks.Emit(ctx, run, contract.EventTaskProgress, map[string]any{"note": "x"}, "dedup-progress")
	rec := httptest.NewRecorder()
	writer, err := luiruntime.NewSSEWriter(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Replay(ctx, h.store, run.ID, "0"); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "event: task_started") || !strings.Contains(body, "id: 1") || !strings.Contains(body, "data: {") {
		t.Fatalf("SSE 帧格式错误: %q", body)
	}
	if !strings.Contains(body, "event: task_progress") {
		t.Fatal("重放缺少后续事件")
	}
	rec2 := httptest.NewRecorder()
	writer2, _ := luiruntime.NewSSEWriter(rec2)
	if err := writer2.Replay(ctx, h.store, run.ID, "2"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rec2.Body.String(), "event: task_started") {
		t.Fatal("Last-Event-ID 未生效，重复推送了历史事件")
	}
	if !strings.Contains(rec2.Body.String(), "event: task_progress") {
		t.Fatal("Last-Event-ID 之后的新事件未推送")
	}
	if err := writer2.WriteFrame(contract.SSEFrame{Event: "unknown_event", Data: map[string]any{}}); err == nil {
		t.Fatal("非法事件类型必须被拒绝")
	}
}

func TestOrchestratorCompletesWithValidatedUIBlocks(t *testing.T) {
	h := newHarness(t, contract.SafetyReadonlySafe)
	ctx := context.Background()
	run, err := h.tasks.Create(ctx, "p1", "s1", "读取 items")
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := h.orch.Run(ctx, h.input(run))
	if err != nil {
		t.Fatalf("管线执行失败: %v", err)
	}
	if outcome.TaskRun.Status != contract.TaskCompleted || outcome.NeedApproval {
		t.Fatalf("任务未正常完成: %+v", outcome.TaskRun)
	}
	if len(outcome.TaskRun.UIBlocks) != 1 {
		t.Fatal("输出侧未生成 UI Block")
	}
	raw, _ := contract.Marshal(outcome.TaskRun.UIBlocks[0])
	if _, err := contract.ParseUIBlock(raw); err != nil {
		t.Fatalf("输出侧 UI Block 未通过白名单校验: %v", err)
	}
	if outcome.TaskRun.Plan.PlanID == "" || outcome.TaskRun.RouteMapVersionID == "" {
		t.Fatal("候选计划未绑定版本化契约")
	}
	if len(outcome.TaskRun.Artifacts) != 1 {
		t.Fatalf("执行 artifact 未汇总: %d", len(outcome.TaskRun.Artifacts))
	}
	events, _ := h.store.ListEvents(ctx, run.ID, 0)
	if len(events) < 5 {
		t.Fatalf("运行时事件落账不足: %d", len(events))
	}
	if h.transport.Calls != 1 {
		t.Fatalf("副作用执行次数错误: %d", h.transport.Calls)
	}
}

func TestOrchestratorNeverReplaysCompletedOrUnknown(t *testing.T) {
	h := newHarness(t, contract.SafetyReadonlySafe)
	ctx := context.Background()
	run, _ := h.tasks.Create(ctx, "p1", "s1", "intent")
	outcome, err := h.orch.Run(ctx, h.input(run))
	if err != nil {
		t.Fatal(err)
	}
	before := h.transport.Calls
	if _, err := h.orch.Run(ctx, h.input(outcome.TaskRun)); err != nil {
		t.Fatal(err)
	}
	if h.transport.Calls != before {
		t.Fatal("已完成任务被重复执行")
	}
	unknown := outcome.TaskRun
	unknown.Status = contract.TaskResultUnknown
	if _, err := h.orch.Run(ctx, h.input(unknown)); err == nil {
		t.Fatal("结果未知态必须禁止自动重放")
	}
}

func TestOrchestratorApprovalFlowIsIdempotent(t *testing.T) {
	h := newHarness(t, contract.SafetySoftWrite)
	ctx := context.Background()
	run, _ := h.tasks.Create(ctx, "p1", "s1", "写入 items")
	first, err := h.orch.Run(ctx, h.input(run))
	if err != nil {
		t.Fatal(err)
	}
	if !first.NeedApproval || first.TaskRun.Status != contract.TaskWaitingApproval {
		t.Fatalf("写操作应停在审批门: %+v", first.TaskRun)
	}
	approvals, _ := h.store.ListApprovals(ctx, run.ID)
	if len(approvals) != 1 {
		t.Fatalf("审批单数量错误: %d", len(approvals))
	}
	decision := contract.ApprovalDecision{
		ApprovalID: approvals[0].ID, WriteID: approvals[0].WriteID,
		ApprovedIDs: []string{approvals[0].WriteID}, Principal: "lui-admin",
	}
	if _, err := h.exec.Approval.Decide(ctx, decision); err != nil {
		t.Fatal(err)
	}
	second, err := h.orch.Run(ctx, h.input(first.TaskRun))
	if err != nil {
		t.Fatalf("审批恢复失败: %v", err)
	}
	if second.TaskRun.Status != contract.TaskCompleted {
		t.Fatalf("恢复后未进入终态: %s", second.TaskRun.Status)
	}
	if h.transport.Calls != 1 {
		t.Fatalf("恢复过程重复执行副作用 %d 次", h.transport.Calls)
	}
}

func TestEventDedupKeyIsStable(t *testing.T) {
	a := luiruntime.EventDedupKey("run", "type", "x")
	b := luiruntime.EventDedupKey("run", "type", "x")
	c := luiruntime.EventDedupKey("run", "type", "y")
	if a != b || a == c {
		t.Fatal("事件去重键不稳定")
	}
	if luiruntime.EventTypeName(contract.EventTaskCompleted) != "task_completed" {
		t.Fatal("事件类型映射错误")
	}
	if luiruntime.EventTypeName("bogus") != "error" {
		t.Fatal("非法事件类型未降级为 error")
	}
}
