// Package audit 统一三类审计落账（策略判定 / HTTP 执行 / 模型调用）。
// 与 Python 版 AuditService 一致：写入前必须脱敏，禁止保存凭据原文。
// Go 版由本服务负责 commit（原版依赖调用方统一提交，容易漏账）。
package audit

import (
	"context"
	"fmt"
	"time"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/policy"
	"lui-for-all/backend/internal/redact"
	"lui-for-all/backend/internal/store"
)

// Service 是审计落账的唯一入口。
type Service struct {
	Store *store.Facade
	Now   func() time.Time
}

// NewService 构造审计服务。
func NewService(s *store.Facade) *Service {
	return &Service{Store: s, Now: func() time.Time { return time.Now().UTC() }}
}

// PolicyVerdict 记录一次策略判定。
func (s *Service) PolicyVerdict(ctx context.Context, taskRunID, projectID, traceID, routeID, capabilityID string,
	action contract.Action, safety contract.SafetyLevel, permission contract.PermissionLevel, reasons []string, evidence map[string]any) error {
	return s.append(ctx, taskRunID, projectID, traceID, "policy", map[string]any{
		"route_id": routeID, "capability_id": capabilityID,
		"action": string(action), "safety_level": string(safety),
		"permission_level": string(permission), "reasons": reasons,
		"evidence": redact.Map(evidence),
	})
}

// HTTPExecution 记录一次外部 HTTP 调用；请求头/请求体/响应体全部脱敏。
func (s *Service) HTTPExecution(ctx context.Context, taskRunID, projectID, traceID, requestID, capabilityID, method, url string,
	headers map[string]string, body, response map[string]any, status, durationMS, retryCount int, failure string) error {
	return s.append(ctx, taskRunID, projectID, traceID, "http_execution", map[string]any{
		"request_id": requestID, "capability_id": capabilityID,
		"method": method, "url_redacted": redact.String(url),
		"headers_redacted":       redact.Headers(headers),
		"request_body_redacted":  redact.Map(body),
		"response_body_redacted": redact.Map(response),
		"status_code":            status, "duration_ms": durationMS,
		"retry_count": retryCount, "error": failure,
	})
}

// ModelCall 记录一次 LLM 调用（含 token 用量与解析结果）。
func (s *Service) ModelCall(ctx context.Context, taskRunID, projectID, traceID, provider, model, promptTemplate string,
	latencyMS int64, usage map[string]any, parseOK bool, parseError string) error {
	return s.append(ctx, taskRunID, projectID, traceID, "model_call", map[string]any{
		"provider": provider, "model_name": model,
		"prompt_template_name": promptTemplate, "latency_ms": latencyMS,
		"token_usage": usage, "parse_success": parseOK, "parse_error": parseError,
	})
}

func (s *Service) append(ctx context.Context, taskRunID, projectID, traceID, kind string, payload map[string]any) error {
	if s.Store == nil {
		return fmt.Errorf("审计存储未注入")
	}
	cleaned, ok := policy.Redact(payload).(map[string]any)
	if !ok {
		cleaned = payload
	}
	return s.Store.AppendAudit(ctx, store.AuditRecord{
		ID: contract.NewID(), TaskRunID: taskRunID, ProjectID: projectID,
		Kind: kind, Payload: cleaned,
		TraceID: traceID, CreatedAt: s.Now(),
	})
}

// List 按任务与类型查询审计记录。
func (s *Service) List(ctx context.Context, taskRunID, kind string) ([]store.AuditRecord, error) {
	all, err := s.Store.ListAudit(ctx, taskRunID)
	if err != nil {
		return nil, err
	}
	if kind == "" {
		return all, nil
	}
	out := make([]store.AuditRecord, 0, len(all))
	for _, a := range all {
		if a.Kind == kind {
			out = append(out, a)
		}
	}
	return out, nil
}
