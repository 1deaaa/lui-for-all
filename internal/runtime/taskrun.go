// Package runtime 承载 TaskRun 状态机、可排序事件与 SSE 投影。
// 本包内不保存任何承担正确性的进程内状态，重启后一律从持久化状态恢复。
package runtime

import (
	"context"
	"fmt"
	"strings"

	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/observability"
	"lui-for-all/backend/internal/redact"
	"lui-for-all/backend/internal/store"
)

// TaskRunManager 管理 TaskRun 生命周期与事件落账。
type TaskRunManager struct {
	Store *store.Facade
	Clock clock.Clock
}

// NewTaskRunManager 构造状态机。
func NewTaskRunManager(s *store.Facade, c clock.Clock) *TaskRunManager {
	return &TaskRunManager{Store: s, Clock: c}
}

var legalTransitions = map[contract.TaskStatus]map[contract.TaskStatus]bool{
	contract.TaskPending: {
		contract.TaskRunning: true, contract.TaskCancelled: true,
		contract.TaskFailed: true, contract.TaskResultUnknown: true,
	},
	contract.TaskRunning: {
		contract.TaskWaitingApproval: true, contract.TaskWaitingParams: true,
		contract.TaskCompleted: true, contract.TaskFailed: true,
		contract.TaskCancelled: true, contract.TaskResultUnknown: true,
	},
	contract.TaskWaitingApproval: {
		contract.TaskRunning: true, contract.TaskCompleted: true,
		contract.TaskFailed: true, contract.TaskCancelled: true,
		contract.TaskResultUnknown: true,
	},
	contract.TaskWaitingParams: {
		contract.TaskRunning: true, contract.TaskCancelled: true, contract.TaskFailed: true,
	},
	contract.TaskResultUnknown: {
		contract.TaskCompleted: true, contract.TaskFailed: true, contract.TaskCancelled: true,
	},
}

// Create 创建业务运行记录并写入初始事件。
func (m *TaskRunManager) Create(ctx context.Context, projectID, sessionID, intent string) (contract.TaskRun, error) {
	return m.CreateWithPrincipal(ctx, projectID, sessionID, intent, contract.Principal{})
}

// CreateWithPrincipal 在创建时固化任务发起主体，供审批恢复时沿用原始身份。
func (m *TaskRunManager) CreateWithPrincipal(ctx context.Context, projectID, sessionID, intent string, p contract.Principal) (contract.TaskRun, error) {
	now := m.Clock.Now()
	run := contract.TaskRun{
		ID:               contract.NewID(),
		ProjectID:        projectID,
		SessionID:        sessionID,
		Status:           contract.TaskPending,
		Intent:           intent,
		UserMessage:      intent,
		ThreadID:         contract.NewID(),
		TraceID:          observability.TraceFrom(ctx),
		PrincipalSubject: p.Subject,
		PrincipalKind:    p.Kind,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := m.Store.CreateTaskRun(ctx, run); err != nil {
		return contract.TaskRun{}, err
	}
	_, _ = m.Emit(ctx, run, contract.EventSessionStarted, map[string]any{"session_id": sessionID}, EventDedupKey(run.ID, "session_started"))
	_, _ = m.Emit(ctx, run, contract.EventTaskStarted, map[string]any{"intent": redact.Shorten(intent, 200)}, EventDedupKey(run.ID, "task_started"))
	return run, nil
}

// Transition 校验并执行状态转换，同步写事件与审计，禁止跳态。
func (m *TaskRunManager) Transition(ctx context.Context, run *contract.TaskRun, to contract.TaskStatus, note string) error {
	if run == nil {
		return fmt.Errorf("TaskRun 不能为空")
	}
	if !legalTransitions[run.Status][to] && run.Status != to {
		return fmt.Errorf("非法状态转换 %s -> %s", run.Status, to)
	}
	now := m.Clock.Now()
	from := run.Status
	run.Status = to
	run.UpdatedAt = now
	if err := m.Store.UpdateTaskRun(ctx, *run); err != nil {
		return err
	}
	_, _ = m.Emit(ctx, *run, contract.EventTaskProgress, map[string]any{
		"from": string(from), "to": string(to), "note": note,
	}, EventDedupKey(run.ID, "transition", string(from), string(to), note))
	_ = m.Store.AppendAudit(ctx, store.AuditRecord{
		ID: contract.NewID(), TaskRunID: run.ID, ProjectID: run.ProjectID,
		Kind: "state", Payload: map[string]any{"from": string(from), "to": string(to)},
		TraceID: observability.TraceFrom(ctx), CreatedAt: now,
	})
	return nil
}

// Save 持久化运行记录的其它字段（计划、artifact、UI Block、摘要）。
func (m *TaskRunManager) Save(ctx context.Context, run contract.TaskRun) error {
	run.UpdatedAt = m.Clock.Now()
	return m.Store.UpdateTaskRun(ctx, run)
}

// Recover 依据持久化状态返回四态判断，任何入口恢复任务都必须经过这里。
func (m *TaskRunManager) Recover(ctx context.Context, id string) (contract.RecoveryState, contract.TaskRun, error) {
	run, err := m.Store.GetTaskRun(ctx, id)
	if err != nil {
		return contract.RecoveryUnknown, contract.TaskRun{}, err
	}
	return run.Recover(), run, nil
}

// EventDedupKey 生成可跨进程复用的事件去重键。
func EventDedupKey(parts ...string) string {
	return contract.DeterministicID(append([]string{"event"}, parts...)...)
}

// Emit 持久化一条事件后再由传输层投影为 SSE；禁止只推 SSE 不落账。
func (m *TaskRunManager) Emit(ctx context.Context, run contract.TaskRun, typ contract.EventType, payload map[string]any, dedupKey string) (contract.TaskEvent, error) {
	if dedupKey == "" {
		dedupKey = EventDedupKey(run.ID, string(typ), fmt.Sprint(m.Clock.Now().UnixNano()))
	}
	return m.Store.AppendEvent(ctx, contract.TaskEvent{
		DedupKey:   dedupKey,
		TaskRunID:  run.ID,
		ProjectID:  run.ProjectID,
		SessionID:  run.SessionID,
		Type:       typ,
		// 事件载荷走 MapEvent：透传 token 文本分片与 session_id/task_run_id 信封，
		// 否则正文/思考会被整体脱敏为 ***REDACTED***（Map 是给目标系统响应的严格策略）。
		Payload:    redact.MapEvent(payload),
		TraceID:    observability.TraceFrom(ctx),
		OccurredAt: m.Clock.Now(),
	})
}

// EventTypeName 用于把持久化事件映射为 SSE 帧名，保持单一事件类型集合。
func EventTypeName(t contract.EventType) string {
	if !contract.ValidEventType(t) {
		return strings.ToLower(string(contract.EventError))
	}
	return string(t)
}
