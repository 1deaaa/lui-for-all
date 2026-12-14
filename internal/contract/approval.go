package contract

import (
	"fmt"
	"slices"
	"time"
)

// ApprovalStatus 是唯一审批协议的状态集合。
// 兼容入口必须映射回本状态机，禁止另起一套无法映射的字段名或恢复方式（AGENTS.md 2.5）。
type ApprovalStatus string

const (
	ApprovalPending   ApprovalStatus = "pending"
	ApprovalApproved  ApprovalStatus = "approved"
	ApprovalRejected  ApprovalStatus = "rejected"
	ApprovalExpired   ApprovalStatus = "expired"
	ApprovalRevoked   ApprovalStatus = "revoked"
	ApprovalResumed   ApprovalStatus = "resumed"
	ApprovalDuplicate ApprovalStatus = "duplicate"
)

// Approval 是审批单；ID 与 WriteID 由业务语义确定性生成，可跨进程复用。
type Approval struct {
	ID            string         `json:"id"`
	BatchID       string         `json:"batch_id"`
	WriteID       string         `json:"write_id"`
	TaskRunID     string         `json:"task_run_id"`
	ProjectID     string         `json:"project_id"`
	SessionID     string         `json:"session_id"`
	RouteID       string         `json:"route_id"`
	ActionSummary string         `json:"action_summary"` // 必须脱敏
	Status        ApprovalStatus `json:"status"`
	DecidedBy     string         `json:"decided_by"`
	ExpiresAt     time.Time      `json:"expires_at"`
	CreatedAt     time.Time      `json:"created_at"`
	UpdatedAt     time.Time      `json:"updated_at"`
}

// ApprovalDecision 是唯一的恢复/审批输入结构。
type ApprovalDecision struct {
	ApprovalID  string   `json:"approval_id"`
	BatchID     string   `json:"batch_id"`
	WriteID     string   `json:"write_id"`
	ApprovedIDs []string `json:"approved_ids"`
	Principal   string   `json:"principal"`
	Reason      string   `json:"reason"`
}

// Approved 判断决策是否批准了该写入项。
func (d ApprovalDecision) Approved(writeID string) bool {
	return slices.Contains(d.ApprovedIDs, writeID)
}

// Apply 按状态机处理一次决策；过期、撤销、重复提交都有明确语义。
func (a *Approval) Apply(d ApprovalDecision, now time.Time) (ApprovalStatus, error) {
	if a.ID != d.ApprovalID {
		return a.Status, fmt.Errorf("审批单编号不匹配")
	}
	if !a.ExpiresAt.IsZero() && now.After(a.ExpiresAt) && a.Status == ApprovalPending {
		a.Status = ApprovalExpired
		a.UpdatedAt = now
		return ApprovalExpired, fmt.Errorf("审批单已过期")
	}
	switch a.Status {
	case ApprovalPending:
		if d.Approved(a.WriteID) {
			a.Status = ApprovalApproved
		} else {
			a.Status = ApprovalRejected
		}
		a.DecidedBy = d.Principal
		a.UpdatedAt = now
		return a.Status, nil
	case ApprovalApproved, ApprovalRejected, ApprovalResumed:
		if d.Approved(a.WriteID) == (a.Status == ApprovalApproved || a.Status == ApprovalResumed) {
			return ApprovalDuplicate, nil
		}
		return a.Status, fmt.Errorf("审批单已有相反决定，不可重复提交")
	default:
		return a.Status, fmt.Errorf("审批单当前状态 %q 不接受决策", a.Status)
	}
}

// Revoke 撤销已批准但尚未执行的审批。
func (a *Approval) Revoke(now time.Time) error {
	if a.Status != ApprovalApproved {
		return fmt.Errorf("只有已批准的审批可以撤销")
	}
	a.Status = ApprovalRevoked
	a.UpdatedAt = now
	return nil
}

// Resume 标记审批已被恢复执行；重复恢复返回 duplicate 语义由调用方去重表处理。
func (a *Approval) Resume(now time.Time) error {
	if a.Status != ApprovalApproved && a.Status != ApprovalResumed {
		return fmt.Errorf("只有已批准的审批可以恢复")
	}
	a.Status = ApprovalResumed
	a.UpdatedAt = now
	return nil
}
