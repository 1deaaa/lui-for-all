package runtime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/execution"
	"lui-for-all/backend/internal/store"
)

// PlanInput 是候选计划阶段的输入。
type PlanInput struct {
	TaskRun  contract.TaskRun
	Intent   string
	Graph    contract.GraphArtifact
	MaxSteps int
}

// Planner 只产生候选计划，不能执行、不能替代服务端策略判断。
type Planner interface {
	Plan(ctx context.Context, in PlanInput) (contract.TaskPlan, error)
}

// RulePlanner 是确定性的默认计划器：基于意图关键词从服务端能力表挑选候选。
type RulePlanner struct{}

// Plan 生成候选计划；capability_id 与 route_id 必须来自已发布契约。
func (RulePlanner) Plan(ctx context.Context, in PlanInput) (contract.TaskPlan, error) {
	if err := ctx.Err(); err != nil {
		return contract.TaskPlan{}, err
	}
	if err := in.Graph.Validate(); err != nil {
		return contract.TaskPlan{}, err
	}
	limit := in.MaxSteps
	if limit <= 0 {
		limit = 3
	}
	lower := strings.ToLower(in.Intent)
	caps := in.Graph.CapabilityGraph.Capabilities
	selected := []contract.Capability{}
	// 优先只读能力，避免无意图时误触发写操作。
	for _, c := range caps {
		if contract.IsWrite(c.Safety) {
			continue
		}
		if strings.Contains(lower, strings.ToLower(c.Domain)) || strings.Contains(lower, strings.ToLower(c.Name)) {
			selected = append(selected, c)
		}
	}
	if len(selected) == 0 {
		for _, c := range caps {
			if !contract.IsWrite(c.Safety) {
				selected = append(selected, c)
			}
		}
	}
	if len(selected) == 0 && len(caps) > 0 {
		selected = append(selected, caps[0])
	}
	if len(selected) > limit {
		selected = selected[:limit]
	}
	if len(selected) == 0 {
		return contract.TaskPlan{}, fmt.Errorf("契约中没有可用能力")
	}
	steps := make([]contract.TaskStep, 0, len(selected))
	for i, c := range selected {
		steps = append(steps, contract.TaskStep{
			StepID:       contract.DeterministicID("step", in.TaskRun.ID, c.CapabilityID, fmt.Sprint(i)),
			CapabilityID: c.CapabilityID,
			RouteID:      c.RouteID,
			Params:       map[string]any{},
			Reason:       "候选计划：意图与能力域匹配",
		})
	}
	return contract.TaskPlan{
		PlanID:            contract.DeterministicID("plan", in.TaskRun.ID, in.Intent),
		TaskRunID:         in.TaskRun.ID,
		RouteMapVersionID: in.Graph.RouteMap.Version.ID,
		GraphVersionID:    in.Graph.CapabilityGraph.Version.ID,
		Steps:             steps,
		CreatedAt:         in.Graph.RouteMap.DiscoveredAt,
	}, nil
}

// RunInput 是一次业务运行的输入。
type RunInput struct {
	TaskRun            contract.TaskRun
	Intent             string
	Principal          contract.Principal
	Params             map[string]any
	AccessibleRouteIDs map[string]bool
}

// RunOutcome 是管线输出，所有入口共用同一结构。
type RunOutcome struct {
	TaskRun      contract.TaskRun
	NeedApproval bool
	ApprovalID   string
	Failure      *contract.Failure
}

// Orchestrator 是显式状态循环，替代 LangGraph 的内存 checkpoint。
// 顺序：候选计划 -> 能力/参数绑定 -> 执行门面（策略/审批/传输）-> 结果/事件/审计。
type Orchestrator struct {
	Store    *store.Facade
	Clock    clock.Clock
	Exec     *execution.Facade
	Planner  Planner
	Tasks    *TaskRunManager
	MaxSteps int
}

// NewOrchestrator 构造编排器。
func NewOrchestrator(s *store.Facade, c clock.Clock, exec *execution.Facade) *Orchestrator {
	return &Orchestrator{
		Store: s, Clock: c, Exec: exec, Planner: RulePlanner{},
		Tasks: NewTaskRunManager(s, c), MaxSteps: 3,
	}
}

// Run 执行完整管线；任何入口恢复任务都先做四态判断，禁止重复执行写入。
func (o *Orchestrator) Run(ctx context.Context, in RunInput) (RunOutcome, error) {
	run := in.TaskRun
	outcome := RunOutcome{TaskRun: run}
	switch run.Recover() {
	case contract.RecoveryCompleted:
		return outcome, nil
	case contract.RecoveryUnknown:
		return outcome, fmt.Errorf("任务结果未知，禁止自动重放外部副作用")
	}
	graph, err := o.Store.ActiveGraph(ctx, run.ProjectID)
	if err != nil {
		return outcome, fmt.Errorf("加载已发布契约失败: %w", err)
	}
	plan, err := o.Planner.Plan(ctx, PlanInput{
		TaskRun: run, Intent: in.Intent, Graph: graph, MaxSteps: o.MaxSteps,
	})
	if err != nil {
		return outcome, err
	}
	run.Plan = plan
	run.RouteMapVersionID = graph.RouteMap.Version.ID
	run.CapabilityVersionID = graph.CapabilityGraph.Version.ID
	run.CheckpointID = plan.PlanID
	if err := o.Tasks.Transition(ctx, &run, contract.TaskRunning, "开始执行候选计划"); err != nil {
		return outcome, err
	}
	_, _ = o.Tasks.Emit(ctx, run, contract.EventNodeCompleted, map[string]any{
		"node": "plan", "steps": len(plan.Steps),
	}, EventDedupKey(run.ID, "plan", plan.PlanID))
	_ = o.Store.AppendAudit(ctx, store.AuditRecord{
		ID: contract.NewID(), TaskRunID: run.ID, ProjectID: run.ProjectID,
		Kind: "plan", Payload: map[string]any{"plan_id": plan.PlanID, "steps": len(plan.Steps)},
		CreatedAt: o.Clock.Now(),
	})

	for _, step := range plan.Steps {
		if err := ctx.Err(); err != nil {
			return o.terminate(ctx, run, outcome, contract.NewFailure(contract.FailureCancelled, "执行被取消", err))
		}
		params := mergeParams(step.Params, in.Params)
		hash, err := contract.ContentHash(params)
		if err != nil {
			return o.terminate(ctx, run, outcome, contract.NewFailure(contract.FailureParameter, "参数哈希失败", err))
		}
		key := contract.DeterministicID("idempotency", run.ID, step.StepID, step.CapabilityID, hash)
		req := execution.ExecutionRequest{
			TaskRunID:          run.ID,
			StepID:             step.StepID,
			ProjectID:          run.ProjectID,
			SessionID:          run.SessionID,
			TraceID:            "",
			CapabilityID:       step.CapabilityID,
			RouteID:            step.RouteID,
			ContractVersionID:  graph.RouteMap.Version.ID,
			Params:             params,
			IdempotencyKey:     key,
			Principal:          in.Principal,
			AccessibleRouteIDs: in.AccessibleRouteIDs,
		}
		result, err := o.Exec.Execute(ctx, req)
		if result.Artifact.ArtifactID != "" {
			run.Artifacts = append(run.Artifacts, result.Artifact)
		}
		if errors.Is(err, execution.ErrApprovalRequired) {
			if err := o.Tasks.Transition(ctx, &run, contract.TaskWaitingApproval, "等待审批"); err != nil {
				return outcome, err
			}
			outcome.TaskRun = run
			outcome.NeedApproval = true
			outcome.ApprovalID = result.ApprovalID
			return outcome, nil
		}
		if errors.Is(err, execution.ErrInProgress) {
			return outcome, fmt.Errorf("同一幂等键正在执行，禁止重复副作用")
		}
		if err != nil {
			var failure *contract.Failure
			if !errors.As(err, &failure) {
				failure = contract.NewFailure(contract.FailureTransport, "执行失败", err)
			}
			return o.terminate(ctx, run, outcome, failure)
		}
	}

	summary := fmt.Sprintf("已执行 %d 个候选步骤", len(plan.Steps))
	block := contract.UIBlock{
		ID:    contract.DeterministicID("ui", run.ID, "summary"),
		Type:  contract.BlockText,
		Title: "执行结果",
		Props: map[string]any{"format": "markdown"},
		Data:  map[string]any{"content": summary},
	}
	raw, err := contract.Marshal(block)
	if err != nil {
		return o.terminate(ctx, run, outcome, contract.NewFailure(contract.FailurePersistence, "UI Block 编码失败", err))
	}
	validated, err := contract.ParseUIBlock(raw) // 输出侧强制白名单校验
	if err != nil {
		return o.terminate(ctx, run, outcome, contract.NewFailure(contract.FailurePolicyRejected, "UI Block 白名单校验失败", err))
	}
	run.UIBlocks = []contract.UIBlock{validated}
	run.Summary = summary
	run.CheckpointID = ""
	completedAt := o.Tasks.Clock.Now()
	run.CompletedAt = &completedAt
	if err := o.Tasks.Transition(ctx, &run, contract.TaskCompleted, "执行完成"); err != nil {
		return outcome, err
	}
	_, _ = o.Tasks.Emit(ctx, run, contract.EventUIBlockEmitted, map[string]any{
		"session_id": run.SessionID, "task_run_id": run.ID,
		"block_index": 0, "block_type": string(block.Type),
		"block_data": contract.SerializeBlock(block), "id": block.ID,
	}, EventDedupKey(run.ID, "ui_blocks"))
	_, _ = o.Tasks.Emit(ctx, run, contract.EventTaskCompleted, map[string]any{"summary": summary}, EventDedupKey(run.ID, "completed"))
	outcome.TaskRun = run
	return outcome, nil
}

func (o *Orchestrator) terminate(ctx context.Context, run contract.TaskRun, outcome RunOutcome, failure *contract.Failure) (RunOutcome, error) {
	switch failure.Kind {
	case contract.FailureTransport, contract.FailureUpstream, contract.FailureTimeout, contract.FailurePersistence:
		_ = o.Tasks.Transition(ctx, &run, contract.TaskResultUnknown, string(failure.Kind))
	default:
		_ = o.Tasks.Transition(ctx, &run, contract.TaskFailed, string(failure.Kind))
	}
	run.FailureKind = failure.Kind
	run.Error = failure.Message
	completedAt := o.Tasks.Clock.Now()
	run.CompletedAt = &completedAt
	_ = o.Tasks.Save(ctx, run)
	_, _ = o.Tasks.Emit(ctx, run, contract.EventError, map[string]any{
		"failure_kind": string(failure.Kind), "message": failure.Message,
	}, EventDedupKey(run.ID, "error", string(failure.Kind)))
	outcome.TaskRun = run
	outcome.Failure = failure
	return outcome, failure
}

func mergeParams(base, extra map[string]any) map[string]any {
	out := map[string]any{}
	maps.Copy(out, base)
	maps.Copy(out, extra)
	return out
}
