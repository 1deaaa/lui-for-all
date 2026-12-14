package execution

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"strings"
	"time"

	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/observability"
	"lui-for-all/backend/internal/redact"
	"lui-for-all/backend/internal/store"
)

var (
	// ErrApprovalRequired 表示副作用已被策略门面拦下，等待唯一审批协议处理。
	ErrApprovalRequired = errors.New("execution: 需要审批")
	// ErrInProgress 表示同一幂等键正在执行，禁止重复触发外部副作用。
	ErrInProgress = errors.New("execution: 同一幂等键正在执行")
)

// ExecutionRequest 是执行门面的唯一输入。LLM 只能产生这里的候选项，
// 安全等级、权限、审批状态一律由服务端判定。
type ExecutionRequest struct {
	TaskRunID          string
	StepID             string
	ProjectID          string
	SessionID          string
	TraceID            string
	CapabilityID       string
	RouteID            string
	ContractVersionID  string
	Params             map[string]any
	Headers            map[string]string
	Cookies            map[string]string
	IdempotencyKey     string
	Principal          contract.Principal
	AccessibleRouteIDs map[string]bool
	LLMReportedSafety  string
}

// ExecutionResult 是执行门面的唯一输出，包含脱敏结果与可审计 artifact。
type ExecutionResult struct {
	StepID         string
	RouteID        string
	IdempotencyKey string
	ApprovalID     string
	NeedApproval   bool
	FromCache      bool
	HTTPStatus     int
	Response       map[string]any
	Artifact       contract.ExecutionArtifact
	PolicyVerdict  PolicyVerdict
	Failure        *contract.Failure
	Duration       time.Duration
}

// Facade 统一处理身份、契约绑定、参数绑定、权限、策略、审批、超时、取消、
// 重试去重、追踪、脱敏、artifact、运行时事件与审计（AGENTS.md 2.3）。
type Facade struct {
	Store     *store.Facade
	Clock     clock.Clock
	Transport Transport
	Policy    *PolicyFacade
	Approval  *ApprovalGate
	Logger    *slog.Logger
}

// NewFacade 构造执行门面，注入全部依赖，便于契约测试替换传输实现。
func NewFacade(s *store.Facade, c clock.Clock, t Transport) *Facade {
	return &Facade{
		Store: s, Clock: c, Transport: t,
		Policy:   &PolicyFacade{},
		Approval: &ApprovalGate{Store: s, Clock: c, TTL: 5 * time.Minute},
		Logger:   observability.NewLogger(false),
	}
}

// Execute 是不可绕过的执行顺序：计划/绑定 -> 策略 -> 审批 -> 幂等 -> 传输 -> 落账。
func (f *Facade) Execute(ctx context.Context, req ExecutionRequest) (ExecutionResult, error) {
	now := f.Clock.Now()
	res := ExecutionResult{
		StepID: req.StepID, RouteID: req.RouteID, IdempotencyKey: req.IdempotencyKey,
	}
	adm, err := f.admit(ctx, req, &res, now)
	if adm.needApproval {
		res.NeedApproval, res.ApprovalID = true, adm.approvalID
		return res, ErrApprovalRequired
	}
	if err != nil {
		return res, err
	}

	rec, acquired, err := f.Store.Claim(ctx, req.IdempotencyKey, req.TaskRunID, req.StepID, now)
	if err != nil {
		return f.fail(ctx, req, res, contract.NewFailure(contract.FailurePersistence, "占用幂等键失败", err), now)
	}
	if !acquired {
		if rec.Status == store.IdempotencyCompleted {
			res.FromCache = true
			res.Response = rec.Result
			if rec.FailureKind != "" {
				res.Failure = &contract.Failure{Kind: rec.FailureKind, Message: "复用既有执行结果"}
			}
			return res, nil
		}
		return res, ErrInProgress
	}

	f.emit(ctx, req, contract.EventToolStarted, map[string]any{"route_id": req.RouteID}, now)
	transportReq := buildTransportRequest(req, adm.route, adm.verdict, adm.artifact.RouteMap.BaseURL)
	transportResp, transportErr := f.Transport.Do(ctx, transportReq)

	var failure *contract.Failure
	switch {
	case transportErr != nil:
		if typed, ok := transportErr.(*contract.Failure); ok {
			failure = typed
		} else {
			failure = contract.ClassifyContextError(ctx, transportErr)
		}
	case contract.ClassifyUpstreamStatus(transportResp.Status) != nil:
		failure = contract.ClassifyUpstreamStatus(transportResp.Status)
	}
	res.HTTPStatus = transportResp.Status
	res.Response = redact.Map(transportResp.Body)
	res.Duration = f.Clock.Now().Sub(now)
	res.Artifact = contract.ExecutionArtifact{
		ArtifactID:     contract.DeterministicID("artifact", req.TaskRunID, req.StepID, req.IdempotencyKey),
		StepID:         req.StepID,
		RouteID:        req.RouteID,
		CapabilityID:   req.CapabilityID,
		IdempotencyKey: req.IdempotencyKey,
		FailureKind:    failureKind(failure),
		HTTPStatus:     transportResp.Status,
		RequestSummary: redact.Map(req.Params),
		Response:       res.Response,
		DurationMs:     res.Duration.Milliseconds(),
		CreatedAt:      now,
	}
	f.emit(ctx, req, eventForResult(failure), map[string]any{
		"route_id": req.RouteID, "status": transportResp.Status,
		"failure_kind": string(failureKind(failure)),
	}, now)
	f.audit(ctx, req, "http_execution", map[string]any{
		"route_id": req.RouteID, "status": transportResp.Status,
		"failure_kind": string(failureKind(failure)),
	}, now)
	// 401 不进幂等完成：它是可恢复的认证失效，重试必须换凭据重新传输。
	// 若在此 Complete，后续同键重试会直接命中缓存返回 401，形成死锁；
	// 若只是跳过 Complete，记录会永远停在进行中，同键照样被 ErrInProgress 毒化。
	// 因此 401 时显式释放占用，同键下次可真实重传（换凭据后生效）。
	if transportResp.Status == 401 {
		if err := f.Store.ReleaseIdempotency(ctx, req.IdempotencyKey); err != nil {
			return f.fail(ctx, req, res, contract.NewFailure(contract.FailurePersistence, "释放 401 幂等占用失败", err), now)
		}
	} else if err := f.Store.Complete(ctx, req.IdempotencyKey, res.Response, failureKind(failure), f.Clock.Now()); err != nil {
		return f.fail(ctx, req, res, contract.NewFailure(contract.FailurePersistence, "完成幂等记录失败", err), now)
	}
	res.Failure = failure
	if failure != nil {
		return res, failure
	}
	return res, nil
}

// admission 是门面准入阶段的产物：契约绑定、策略判定与审批状态。
type admission struct {
	artifact     contract.GraphArtifact
	route        contract.RouteInfo
	capability   contract.Capability
	verdict      PolicyVerdict
	needApproval bool
	approvalID   string
}

// admit 执行「身份 → 契约绑定 → 参数绑定 → 策略 → 审批」五步。
// Execute 与 Collect 共用同一准入逻辑：任何传输适配器都不能绕开策略门面
// （AGENTS.md 2.3）。失败时会把失败结果写回 res 并返回对应失败值。
func (f *Facade) admit(ctx context.Context, req ExecutionRequest, res *ExecutionResult, now time.Time) (admission, error) {
	if req.IdempotencyKey == "" || req.TaskRunID == "" || req.CapabilityID == "" {
		return admission{}, f.reject(ctx, req, res, contract.NewFailure(contract.FailureParameter, "执行请求缺少幂等键/任务/能力", nil), now)
	}
	if req.Principal.Subject == "" {
		return admission{}, f.reject(ctx, req, res, contract.NewFailure(contract.FailurePolicyRejected, "缺少服务端认证主体", nil), now)
	}
	artifact, err := f.loadContract(ctx, req)
	if err != nil {
		return admission{}, f.reject(ctx, req, res, contract.NewFailure(contract.FailureParameter, "无法加载指定版本契约", err), now)
	}
	capability, ok := artifact.CapabilityGraph.Find(req.CapabilityID)
	if !ok || capability.RouteID != req.RouteID {
		return admission{}, f.reject(ctx, req, res, contract.NewFailure(contract.FailureParameter, "能力未绑定指定版本 RouteMap", nil), now)
	}
	route, ok := artifact.RouteMap.Find(req.RouteID)
	if !ok {
		return admission{}, f.reject(ctx, req, res, contract.NewFailure(contract.FailureParameter, "路由不存在于指定版本契约", nil), now)
	}
	if err := bindParams(route, req.Params); err != nil {
		return admission{}, f.reject(ctx, req, res, contract.NewFailure(contract.FailureParameter, err.Error(), err), now)
	}
	verdict, err := f.Policy.Evaluate(ctx, PolicyInput{
		Principal:          req.Principal,
		ProjectID:          req.ProjectID,
		Capability:         capability,
		RouteID:            req.RouteID,
		AccessibleRouteIDs: req.AccessibleRouteIDs,
		LLMReportedSafety:  req.LLMReportedSafety,
	})
	if err != nil {
		return admission{}, f.reject(ctx, req, res, contract.NewFailure(contract.FailurePolicyRejected, "策略门面不可用", err), now)
	}
	res.PolicyVerdict = verdict
	f.audit(ctx, req, "policy", map[string]any{
		"action": verdict.Action, "reason": verdict.Reason,
		"ignored_llm_safety": verdict.IgnoredLLMSafety,
		"route_id":           req.RouteID,
	}, now)
	if verdict.Action == contract.ActionBlock {
		return admission{}, f.reject(ctx, req, res, contract.NewFailure(contract.FailurePolicyRejected, verdict.Reason, nil), now)
	}

	adm := admission{artifact: artifact, route: route, capability: capability, verdict: verdict}
	if !verdict.RequiresApproval {
		return adm, nil
	}
	approvalID := ApprovalID(req.TaskRunID, req.StepID, req.IdempotencyKey)
	if a, err := f.Store.GetApproval(ctx, approvalID); err == nil &&
		(a.Status == contract.ApprovalApproved || a.Status == contract.ApprovalResumed) {
		if err := f.Approval.MarkResumed(ctx, approvalID); err != nil {
			return admission{}, f.reject(ctx, req, res, contract.NewFailure(contract.FailurePersistence, "标记审批恢复失败", err), now)
		}
		return adm, nil
	}
	ticket, err := f.Approval.Require(ctx, ApprovalRequirement{
		TaskRunID: req.TaskRunID, StepID: req.StepID,
		ProjectID: req.ProjectID, SessionID: req.SessionID,
		RouteID: req.RouteID, IdempotencyKey: req.IdempotencyKey,
		Summary: fmt.Sprintf("%s %s", route.Method, route.Path),
		TraceID: req.TraceID,
	})
	if err != nil {
		return admission{}, f.reject(ctx, req, res, contract.NewFailure(contract.FailurePersistence, "创建审批单失败", err), now)
	}
	adm.needApproval, adm.approvalID = true, ticket.ApprovalID
	return adm, nil
}

// reject 把失败结果写回调用方持有的 res 指针，避免每处重复赋值。
func (f *Facade) reject(ctx context.Context, req ExecutionRequest, res *ExecutionResult,
	failure *contract.Failure, now time.Time) error {
	out, err := f.fail(ctx, req, *res, failure, now)
	*res = out
	return err
}

// CollectOutcome 是长连接采集的协议层结果（不含脱敏、审计与事件）。
type CollectOutcome struct {
	Status      int
	Collected   map[string]any
	EventsCount int
	Failure     *contract.Failure
}

// Collect 让 SSE / 分页这类长连接能力复用同一执行门面：
// 身份 → 契约 → 策略 → 审批 → 幂等 → 采集 → 脱敏 → artifact → 事件 → 审计。
// 采集函数只负责协议细节，不得自行判定权限或落账。
func (f *Facade) Collect(ctx context.Context, req ExecutionRequest,
	collect func(ctx context.Context, baseURL string, headers, cookies map[string]string) (CollectOutcome, error),
) (ExecutionResult, error) {
	now := f.Clock.Now()
	res := ExecutionResult{StepID: req.StepID, RouteID: req.RouteID, IdempotencyKey: req.IdempotencyKey}
	adm, err := f.admit(ctx, req, &res, now)
	if adm.needApproval {
		res.NeedApproval, res.ApprovalID = true, adm.approvalID
		return res, ErrApprovalRequired
	}
	if err != nil {
		return res, err
	}
	rec, acquired, err := f.Store.Claim(ctx, req.IdempotencyKey, req.TaskRunID, req.StepID, now)
	if err != nil {
		return f.fail(ctx, req, res, contract.NewFailure(contract.FailurePersistence, "占用幂等键失败", err), now)
	}
	if !acquired {
		if rec.Status == store.IdempotencyCompleted {
			res.FromCache = true
			res.Response = rec.Result
			return res, nil
		}
		return res, ErrInProgress
	}

	f.emit(ctx, req, contract.EventToolStarted, map[string]any{
		"route_id": req.RouteID, "mode": "collect",
	}, now)
	outcome, collectErr := collect(ctx, adm.artifact.RouteMap.BaseURL, req.Headers, req.Cookies)

	var failure *contract.Failure
	switch {
	case collectErr != nil:
		failure = contract.ClassifyContextError(ctx, collectErr)
	case outcome.Failure != nil:
		failure = outcome.Failure
	}
	status := outcome.Status
	if status == 0 {
		status = 200
	}
	payload := map[string]any{
		"collected": outcome.Collected, "events_count": outcome.EventsCount,
	}
	res.HTTPStatus = status
	res.Response = redact.Map(payload)
	res.Duration = f.Clock.Now().Sub(now)
	res.Artifact = contract.ExecutionArtifact{
		ArtifactID:     contract.DeterministicID("artifact", req.TaskRunID, req.StepID, req.IdempotencyKey),
		StepID:         req.StepID,
		RouteID:        req.RouteID,
		CapabilityID:   req.CapabilityID,
		IdempotencyKey: req.IdempotencyKey,
		FailureKind:    failureKind(failure),
		HTTPStatus:     status,
		RequestSummary: redact.Map(req.Params),
		Response:       res.Response,
		DurationMs:     res.Duration.Milliseconds(),
		CreatedAt:      now,
	}
	f.emit(ctx, req, eventForResult(failure), map[string]any{
		"route_id": req.RouteID, "status": status,
		"events_count": outcome.EventsCount,
		"failure_kind": string(failureKind(failure)),
	}, now)
	f.audit(ctx, req, "stream_collect", map[string]any{
		"route_id": req.RouteID, "status": status,
		"events_count": outcome.EventsCount,
		"failure_kind": string(failureKind(failure)),
	}, now)
	if status == 401 {
		// 与 Execute 一致：401 是可恢复的认证失效，采集结果不可复用，
		// 释放占用而非 Complete，避免同键重试恒命中旧 401 或恒 ErrInProgress。
		if err := f.Store.ReleaseIdempotency(ctx, req.IdempotencyKey); err != nil {
			return f.fail(ctx, req, res, contract.NewFailure(contract.FailurePersistence, "释放 401 幂等占用失败", err), now)
		}
	} else if err := f.Store.Complete(ctx, req.IdempotencyKey, res.Response, failureKind(failure), f.Clock.Now()); err != nil {
		return f.fail(ctx, req, res, contract.NewFailure(contract.FailurePersistence, "完成幂等记录失败", err), now)
	}
	res.Failure = failure
	if failure != nil {
		return res, failure
	}
	return res, nil
}

func (f *Facade) loadContract(ctx context.Context, req ExecutionRequest) (contract.GraphArtifact, error) {
	if req.ContractVersionID != "" {
		return f.Store.GraphVersion(ctx, req.ProjectID, req.ContractVersionID)
	}
	return f.Store.ActiveGraph(ctx, req.ProjectID)
}

func (f *Facade) fail(ctx context.Context, req ExecutionRequest, res ExecutionResult, failure *contract.Failure, now time.Time) (ExecutionResult, error) {
	res.Failure = failure
	f.emit(ctx, req, contract.EventError, map[string]any{
		"failure_kind": string(failure.Kind), "message": failure.Message,
	}, now)
	f.audit(ctx, req, "execution_failure", map[string]any{
		"failure_kind": string(failure.Kind), "message": failure.Message,
	}, now)
	return res, failure
}

func (f *Facade) emit(ctx context.Context, req ExecutionRequest, typ contract.EventType, payload map[string]any, now time.Time) {
	traceID := req.TraceID
	if traceID == "" {
		traceID = observability.TraceFrom(ctx)
	}
	_, err := f.Store.AppendEvent(ctx, contract.TaskEvent{
		DedupKey:     fmt.Sprintf("%s:%s:%s:%s", req.TaskRunID, req.StepID, req.IdempotencyKey, typ),
		TaskRunID:    req.TaskRunID,
		ProjectID:    req.ProjectID,
		SessionID:    req.SessionID,
		Type:         typ,
		Payload:      redact.MapEvent(payload),
		ActorType:    "system",
		ActorID:      "",
		EvidenceRefs: []any{},
		TraceID:      traceID,
		OccurredAt:   now,
	})
	if err != nil && f.Logger != nil {
		f.Logger.Warn("运行时事件落账失败", "error", err, "type", typ)
	}
}

func (f *Facade) audit(ctx context.Context, req ExecutionRequest, kind string, payload map[string]any, now time.Time) {
	// 对齐 Python 审计表：payload 必须带 session_id，供审计回放按会话过滤。
	if payload == nil {
		payload = map[string]any{}
	}
	if _, ok := payload["session_id"]; !ok {
		payload["session_id"] = req.SessionID
	}
	_ = f.Store.AppendAudit(ctx, store.AuditRecord{
		ID: contract.NewID(), TaskRunID: req.TaskRunID, ProjectID: req.ProjectID,
		Kind: kind, Payload: redact.Map(payload), TraceID: req.TraceID, CreatedAt: now,
	})
}

func eventForResult(failure *contract.Failure) contract.EventType {
	if failure != nil {
		return contract.EventError
	}
	return contract.EventToolCompleted
}

func failureKind(failure *contract.Failure) contract.FailureKind {
	if failure == nil {
		return contract.FailureNone
	}
	return failure.Kind
}

func bindParams(route contract.RouteInfo, params map[string]any) error {
	if params == nil {
		params = map[string]any{}
	}
	for _, p := range route.Parameters {
		if p.Required && !hasParam(params, p.Name) {
			return fmt.Errorf("缺少必填参数 %q", p.Name)
		}
	}
	for _, f := range route.RequestBodyFields {
		if f.Required && !hasParam(params, f.Name) {
			return fmt.Errorf("缺少必填请求体字段 %q", f.Name)
		}
	}
	for _, segment := range pathParams(route.Path) {
		if !hasParam(params, segment) {
			return fmt.Errorf("缺少路径参数 %q", segment)
		}
	}
	for k, v := range params {
		if s, ok := v.(string); ok && strings.Contains(strings.ToLower(s), "<script") {
			return fmt.Errorf("参数 %q 含非法内容", k)
		}
	}
	return nil
}

func hasParam(params map[string]any, name string) bool {
	if _, ok := params[name]; ok {
		return true
	}
	// 允许 `name@location` 显式指定位置的参数键
	prefix := name + "@"
	for k := range params {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	return false
}

func pathParams(path string) []string {
	out := []string{}
	parts := strings.SplitSeq(path, "/")
	for part := range parts {
		if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
			out = append(out, strings.TrimSuffix(strings.TrimPrefix(part, "{"), "}"))
		}
	}
	return out
}

// buildTransportRequest 复刻 Python 版 _resolve_param_hint 的绑定规则：
//   - 支持 name@location 显式键；
//   - 同名参数冲突时按方法选位置优先级：写方法 body>query>header>cookie>path，
//     读方法 query>path>header>cookie>body；
//   - 无 hint 的参数按方法默认（POST/PUT/PATCH → body，其余 → query）；
//   - path/query/body/header/cookie 五处全覆盖，鉴权头与 Cookie 由调用方注入。
func buildTransportRequest(req ExecutionRequest, route contract.RouteInfo, verdict PolicyVerdict, baseURL string) TransportRequest {
	query := map[string]any{}
	body := map[string]any{}
	headers := map[string]string{}
	cookies := map[string]string{}
	maps.Copy(headers, req.Headers)
	maps.Copy(cookies, req.Cookies)
	path := route.Path
	writeMethod := isWriteMethod(route.Method)
	priority := readLocationPriority
	if writeMethod {
		priority = writeLocationPriority
	}
	hints := make(map[string]string, len(route.Parameters))
	for _, p := range route.Parameters {
		cur, exists := hints[p.Name]
		if !exists || locationRank(p.In, priority) < locationRank(cur, priority) {
			hints[p.Name] = p.In
		}
	}
	pathSet := map[string]bool{}
	for _, name := range pathParams(route.Path) {
		pathSet[name] = true
	}
	for key, value := range req.Params {
		name, explicitLoc, hasExplicit := strings.Cut(key, "@")
		if hasExplicit {
			if _, ok := pathSet[name]; ok {
				// 路径参数永远进入 path，忽略错误的 location 提示
			} else {
				hints[name] = explicitLoc
			}
		}
		if pathSet[name] {
			path = strings.ReplaceAll(path, "{"+name+"}", url.PathEscape(fmt.Sprint(value)))
			continue
		}
		location := hints[name]
		if location == "" {
			if writeMethod {
				location = "body"
			} else {
				location = "query"
			}
		}
		switch location {
		case "body":
			body[name] = value
		case "path":
			path = strings.ReplaceAll(path, "{"+name+"}", url.PathEscape(fmt.Sprint(value)))
		case "header":
			headers[name] = fmt.Sprint(value)
		case "cookie":
			cookies[name] = fmt.Sprint(value)
		default:
			query[name] = value
		}
	}
	return TransportRequest{
		Method:         route.Method,
		URL:            strings.TrimSuffix(baseURL, "/") + path,
		Query:          query,
		Body:           body,
		Headers:        headers,
		Cookies:        cookies,
		IdempotencyKey: req.IdempotencyKey,
		TraceID:        req.TraceID,
		RedactResponse: verdict.RedactResponse,
	}
}

var writeLocationPriority = []string{"body", "query", "header", "cookie", "path"}
var readLocationPriority = []string{"query", "path", "header", "cookie", "body"}

func locationRank(loc string, priority []string) int {
	for i, p := range priority {
		if p == loc {
			return i
		}
	}
	return len(priority) + 1
}

func isWriteMethod(method string) bool {
	switch strings.ToUpper(method) {
	case "POST", "PUT", "PATCH":
		return true
	default:
		return false
	}
}
