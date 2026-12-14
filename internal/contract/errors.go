package contract

import (
	"context"
	"errors"
	"fmt"
	"net"
)

// FailureKind 是执行失败的 8 类互斥原因。
// 禁止用一个通用 success/failure 布尔值覆盖这些状态（AGENTS.md 2.3）。
type FailureKind string

const (
	FailureNone             FailureKind = ""
	FailureParameter        FailureKind = "parameter_error"
	FailurePolicyRejected   FailureKind = "policy_rejected"
	FailureApprovalRejected FailureKind = "approval_rejected"
	FailureTransport        FailureKind = "transport_failure"
	FailureUpstream         FailureKind = "upstream_non_success"
	FailureTimeout          FailureKind = "timeout"
	FailureCancelled        FailureKind = "cancelled"
	FailurePersistence      FailureKind = "persistence_failure"
)

// Failure 携带可分类、可判定重试、可审计的失败信息。
type Failure struct {
	Kind       FailureKind `json:"kind"`
	Message    string      `json:"message"`
	StatusCode int         `json:"status_code"`
	Retryable  bool        `json:"retryable"`
	Cause      error       `json:"-"`
}

func (f *Failure) Error() string {
	if f == nil {
		return ""
	}
	if f.Cause != nil {
		return fmt.Sprintf("%s: %s: %v", f.Kind, f.Message, f.Cause)
	}
	return fmt.Sprintf("%s: %s", f.Kind, f.Message)
}

func (f *Failure) Unwrap() error {
	if f == nil {
		return nil
	}
	return f.Cause
}

// NewFailure 构造一个失败；kind 必须落在 8 类白名单内。
func NewFailure(kind FailureKind, message string, cause error) *Failure {
	return &Failure{Kind: kind, Message: message, Cause: cause}
}

// IsValidKind 校验失败类型是否合法。
func IsValidKind(k FailureKind) bool {
	switch k {
	case FailureParameter, FailurePolicyRejected, FailureApprovalRejected,
		FailureTransport, FailureUpstream, FailureTimeout, FailureCancelled, FailurePersistence:
		return true
	default:
		return false
	}
}

// ClassifyContextError 把上下文取消/超时映射到对应失败类型。
func ClassifyContextError(ctx context.Context, err error) *Failure {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
		return NewFailure(FailureCancelled, "执行被取消", err)
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		return NewFailure(FailureTimeout, "执行超时", err)
	default:
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return NewFailure(FailureTimeout, "网络超时", err)
		}
		return NewFailure(FailureTransport, "传输失败", err)
	}
}

// ClassifyUpstreamStatus 把上游非成功响应单独归类。
func ClassifyUpstreamStatus(status int) *Failure {
	if status >= 200 && status < 300 {
		return nil
	}
	return &Failure{
		Kind:       FailureUpstream,
		Message:    fmt.Sprintf("上游返回非成功状态 %d", status),
		StatusCode: status,
		Retryable:  status >= 500 || status == 429,
	}
}
