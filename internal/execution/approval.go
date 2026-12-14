package execution

import (
	"context"
	"fmt"
	"time"

	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/redact"
	"lui-for-all/backend/internal/store"
)

// ApprovalGate 实现唯一审批协议。所有兼容入口都必须映射回本结构。
type ApprovalGate struct {
	Store *store.Facade
	Clock clock.Clock
	TTL   time.Duration
}

// ApprovalRequirement 是创建审批单的输入。
type ApprovalRequirement struct {
	TaskRunID      string
	StepID         string
	ProjectID      string
	SessionID      string
	RouteID        string
	IdempotencyKey string
	Summary        string
	TraceID        string
}

// ApprovalTicket 是返回给 SSE/UI 的审批提示。
type ApprovalTicket struct {
	ApprovalID string
	BatchID    string
	WriteID    string
}

// ApprovalID 由业务语义确定性生成，跨进程可复用。
func ApprovalID(taskRunID, stepID, idempotencyKey string) string {
	return contract.DeterministicID("approval", taskRunID, stepID, idempotencyKey)
}

// BatchID 汇总同一轮写入的审批项。
func BatchID(taskRunID, stepID string) string {
	return contract.DeterministicID("approval-batch", taskRunID, stepID)
}

// Require 幂等创建审批单，并同步写事件与审计。
func (g *ApprovalGate) Require(ctx context.Context, req ApprovalRequirement) (ApprovalTicket, error) {
	now := g.Clock.Now()
	id := ApprovalID(req.TaskRunID, req.StepID, req.IdempotencyKey)
	ticket := ApprovalTicket{
		ApprovalID: id,
		BatchID:    BatchID(req.TaskRunID, req.StepID),
		WriteID:    req.IdempotencyKey,
	}
	if _, err := g.Store.GetApproval(ctx, id); err == nil {
		return ticket, nil // 重复请求不重复创建
	}
	ttl := g.TTL
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	a := contract.Approval{
		ID:            id,
		BatchID:       ticket.BatchID,
		WriteID:       ticket.WriteID,
		TaskRunID:     req.TaskRunID,
		ProjectID:     req.ProjectID,
		SessionID:     req.SessionID,
		RouteID:       req.RouteID,
		ActionSummary: redact.Shorten(req.Summary, 200),
		Status:        contract.ApprovalPending,
		ExpiresAt:     now.Add(ttl),
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := g.Store.PutApproval(ctx, a); err != nil {
		return ApprovalTicket{}, err
	}
	payload := map[string]any{
		"approval_id": id,
		"batch_id":    ticket.BatchID,
		"write_id":    ticket.WriteID,
		"route_id":    req.RouteID,
		"expires_at":  a.ExpiresAt,
	}
	for _, typ := range []contract.EventType{contract.EventWriteApprovalRequired, contract.EventApprovalPending} {
		_, _ = g.Store.AppendEvent(ctx, contract.TaskEvent{
			DedupKey:   id + ":" + string(typ),
			TaskRunID:  req.TaskRunID,
			ProjectID:  req.ProjectID,
			SessionID:  req.SessionID,
			Type:       typ,
			Payload:    payload,
			TraceID:    req.TraceID,
			OccurredAt: now,
		})
	}
	_ = g.Store.AppendAudit(ctx, store.AuditRecord{
		ID: contract.NewID(), TaskRunID: req.TaskRunID, ProjectID: req.ProjectID,
		Kind: "approval", Payload: redact.Map(payload), TraceID: req.TraceID, CreatedAt: now,
	})
	return ticket, nil
}

// Decide 按状态机处理批准/拒绝/过期/重复提交，并持久化。
func (g *ApprovalGate) Decide(ctx context.Context, d contract.ApprovalDecision) (contract.Approval, error) {
	a, err := g.Store.GetApproval(ctx, d.ApprovalID)
	if err != nil {
		return contract.Approval{}, fmt.Errorf("审批单不存在: %w", err)
	}
	now := g.Clock.Now()
	status, err := a.Apply(d, now)
	if status == contract.ApprovalDuplicate {
		return a, nil
	}
	if err != nil {
		// 过期也是确定性状态变化，必须落库。
		_ = g.Store.UpdateApproval(ctx, a)
		return a, err
	}
	if err := g.Store.UpdateApproval(ctx, a); err != nil {
		return a, err
	}
	_ = g.Store.AppendAudit(ctx, store.AuditRecord{
		ID: contract.NewID(), TaskRunID: a.TaskRunID, ProjectID: a.ProjectID,
		Kind: "approval_decision",
		Payload: map[string]any{
			"approval_id": a.ID, "status": string(a.Status), "decided_by": a.DecidedBy,
		},
		CreatedAt: now,
	})
	return a, nil
}

// MarkResumed 标记已批准的审批被恢复执行。
func (g *ApprovalGate) MarkResumed(ctx context.Context, id string) error {
	a, err := g.Store.GetApproval(ctx, id)
	if err != nil {
		return err
	}
	if a.Status == contract.ApprovalResumed {
		return nil
	}
	if err := a.Resume(g.Clock.Now()); err != nil {
		return err
	}
	return g.Store.UpdateApproval(ctx, a)
}
