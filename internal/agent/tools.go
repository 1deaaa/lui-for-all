package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
	"github.com/wk8/go-ordered-map/v2"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/execution"
)

// capabilityTool 把一个已发布能力包装成 Eino 工具。
//
// 工具只负责「描述动作 + 发起执行」，真正的身份、权限、策略、审批、幂等、
// 超时、脱敏与落账全部由 execution.Facade 统一处理（AGENTS.md 2.3），
// 因此在工具里看不到任何策略判定逻辑。
type capabilityTool struct {
	runner     *Runner
	capability contract.Capability
	route      contract.RouteInfo
	info       *schema.ToolInfo
}

// Info 返回工具描述。描述文本是模型选择工具的唯一依据，
// 必须同时包含能力语义、安全等级与响应模式。
func (t *capabilityTool) Info(context.Context) (*schema.ToolInfo, error) { return t.info, nil }

// InvokableRun 执行一次能力调用。参数是模型给出的 JSON，不可信，
// 一律经门面重新绑定与校验。
func (t *capabilityTool) InvokableRun(ctx context.Context, argumentsInJSON string, _ ...tool.Option) (string, error) {
	in, ok := inputFrom(ctx)
	if !ok {
		return "", errors.New("缺少运行上下文：工具必须在 Runner 调度下执行")
	}
	params, err := decodeArguments(argumentsInJSON)
	if err != nil {
		return "", err
	}
	return t.runner.invokeCapability(ctx, in, t, params)
}

// decodeArguments 宽松解析模型给出的参数：空串视为无参，
// 非对象类型直接拒绝（模型幻觉常见的错误形态）。
func decodeArguments(raw string) (map[string]any, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return map[string]any{}, nil
	}
	var params map[string]any
	if err := contract.Unmarshal([]byte(trimmed), &params); err != nil {
		return nil, fmt.Errorf("工具参数不是合法 JSON 对象: %w", err)
	}
	if params == nil {
		params = map[string]any{}
	}
	return params, nil
}

// newCapabilityTool 构建工具描述与参数 schema。
func newCapabilityTool(r *Runner, cap contract.Capability, route contract.RouteInfo, name string) (*capabilityTool, error) {
	params, err := paramsSchema(route)
	if err != nil {
		return nil, err
	}
	info := &schema.ToolInfo{
		Name: name, Desc: toolDescription(cap, route), ParamsOneOf: params,
	}
	return &capabilityTool{runner: r, capability: cap, route: route, info: info}, nil
}

// toolDescription 生成工具描述：模型据此判断「该不该调用、会有什么后果」。
func toolDescription(cap contract.Capability, route contract.RouteInfo) string {
	var b strings.Builder
	b.WriteString(cap.Name)
	if cap.Description != "" {
		b.WriteString("：")
		b.WriteString(cap.Description)
	}
	fmt.Fprintf(&b, "\n接口：%s %s", route.Method, route.Path)
	fmt.Fprintf(&b, "\n安全等级：%s；响应模式：%s", cap.Safety, defaultString(cap.ResponseMode, "instant"))
	if contract.IsWrite(cap.Safety) {
		b.WriteString("；副作用：写操作，必须经人工审批")
	} else {
		b.WriteString("；副作用：只读")
	}
	if fields := paramHints(route); fields != "" {
		b.WriteString("\n参数：")
		b.WriteString(fields)
	}
	return b.String()
}

func paramHints(route contract.RouteInfo) string {
	hints := make([]string, 0, len(route.Parameters)+len(route.RequestBodyFields))
	for _, p := range route.Parameters {
		hints = append(hints, fmt.Sprintf("%s(%s,%s)", p.Name, p.In, requiredText(p.Required)))
	}
	for _, f := range route.RequestBodyFields {
		hints = append(hints, fmt.Sprintf("%s(body,%s)", f.Name, requiredText(f.Required)))
	}
	return strings.Join(hints, ", ")
}

func requiredText(required bool) string {
	if required {
		return "必填"
	}
	return "可选"
}

func defaultString(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

// paramsSchema 把契约里的参数与请求体字段转换为 JSON Schema。
// 只暴露服务端已知字段，模型无法通过额外属性绕过参数绑定。
func paramsSchema(route contract.RouteInfo) (*schema.ParamsOneOf, error) {
	props := orderedmap.New[string, *jsonschema.Schema]()
	required := make([]string, 0)
	for _, p := range route.Parameters {
		if p.Name == "" {
			continue
		}
		props.Set(p.Name, &jsonschema.Schema{
			Type:        jsonType(p.Type),
			Description: fmt.Sprintf("%s 参数", p.In),
		})
		if p.Required {
			required = append(required, p.Name)
		}
	}
	for _, f := range route.RequestBodyFields {
		if f.Name == "" {
			continue
		}
		if _, exists := props.Get(f.Name); exists {
			continue
		}
		props.Set(f.Name, &jsonschema.Schema{
			Type:        jsonType(f.Type),
			Description: "请求体字段",
		})
		if f.Required {
			required = append(required, f.Name)
		}
	}
	if props.Len() == 0 {
		return nil, nil
	}
	js := &jsonschema.Schema{
		Type:       "object",
		Properties: props,
		Required:   required,
	}
	return schema.NewParamsOneOfByJSONSchema(js), nil
}

func jsonType(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "integer", "int", "int32", "int64", "long":
		return "integer"
	case "number", "float", "double", "decimal":
		return "number"
	case "boolean", "bool":
		return "boolean"
	case "array", "list":
		return "array"
	case "object", "map", "dict":
		return "object"
	default:
		return "string"
	}
}

// toolName 把 route_id 转换为符合函数调用命名约束的工具名。
// route_id 仍保存在工具内部，模型永远看不到也不影响标识稳定性。
func toolName(routeID string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(routeID) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	name := strings.Trim(b.String(), "_")
	for strings.Contains(name, "__") {
		name = strings.ReplaceAll(name, "__", "_")
	}
	if name == "" {
		name = "capability"
	}
	if len(name) > 56 {
		name = strings.Trim(name[:56], "_")
	}
	return name
}

// uniqueToolName 处理命名冲突：同名工具追加稳定短哈希，保证同一契约内唯一。
func uniqueToolName(base string, used map[string]bool) string {
	if !used[base] {
		used[base] = true
		return base
	}
	for i := 0; ; i++ {
		candidate := fmt.Sprintf("%s_%s", base, contract.DeterministicID("tool", base, fmt.Sprint(i))[:8])
		if !used[candidate] {
			used[candidate] = true
			return candidate
		}
	}
}

// invokeCapability 是工具执行的唯一入口：先做服务端可达性与能力校验，
// 再交给执行门面，最后把真实结果作为 observation 返回给模型。
func (r *Runner) invokeCapability(ctx context.Context, in Input, t *capabilityTool, params map[string]any) (string, error) {
	iteration := 0
	if err := compose.ProcessState(ctx, func(_ context.Context, s *runState) error {
		iteration = s.Iteration
		return nil
	}); err != nil {
		return "", err
	}
	routeID := t.route.RouteID
	route, ok := in.Graph.RouteMap.Find(routeID)
	if !ok {
		return "", fmt.Errorf("路由 %q 不在已发布契约中", routeID)
	}
	if in.AccessibleRouteIDs != nil && !in.AccessibleRouteIDs[routeID] {
		return "", fmt.Errorf("路由 %q 不在当前用户可达集（fail-closed）", routeID)
	}
	safety, mismatch, found := EffectiveSafety(in.Graph, routeID, "")
	if !found {
		return "", fmt.Errorf("路由 %q 未绑定能力，拒绝执行", routeID)
	}
	if mismatch {
		r.emit(ctx, contract.EventTaskProgress, map[string]any{
			"phase": "safety_mismatch", "route_id": routeID,
		})
	}

	_, stepID, err := WriteFingerprint(in.TaskRunID, iteration, Call{RouteID: routeID, Parameters: params})
	if err != nil {
		return "", err
	}
	canonical, err := contract.CanonicalJSON(params)
	if err != nil {
		return "", err
	}
	idemKey := contract.DeterministicID("idem", in.TaskRunID, stepID, routeID, string(canonical))
	approvalID := execution.ApprovalID(in.TaskRunID, stepID, idemKey)

	// 审批被拒绝：不再调用门面，直接把拒绝结果反馈给模型（幂等、不重放副作用）。
	if approved, decided := in.ApprovalDecisions[approvalID]; decided && !approved {
		return observationJSON(map[string]any{
			"route_id": routeID, "method": route.Method, "path": route.Path,
			"ok": false, "failure_kind": string(contract.FailurePolicyRejected),
			"detail": "用户拒绝了该写操作，禁止重试同一调用",
		}), nil
	}

	headers, cookies, err := r.authHeaders(ctx, in)
	if err != nil {
		r.emit(ctx, contract.EventTaskProgress, map[string]any{
			"phase": "auth", "ok": false, "detail": err.Error(),
		})
	}

	req := execution.ExecutionRequest{
		TaskRunID: in.TaskRunID, StepID: stepID, ProjectID: in.ProjectID,
		SessionID: in.SessionID, TraceID: in.TraceID,
		CapabilityID: t.capability.CapabilityID, RouteID: routeID,
		ContractVersionID: in.ContractVersionID,
		Params:            params, Headers: headers, Cookies: cookies,
		IdempotencyKey: idemKey,
		Principal:      in.Principal, AccessibleRouteIDs: in.AccessibleRouteIDs,
		LLMReportedSafety: string(safety),
	}

	var res execution.ExecutionResult
	if isStreamingCapability(t.capability, route) {
		res, err = r.collectStream(ctx, in, req, route, t.capability)
	} else {
		res, err = r.Exec.Execute(ctx, req)
	}

	if errors.Is(err, execution.ErrApprovalRequired) || res.NeedApproval {
		pending := PendingWrite{
			// WriteID 与审批单的 write_id 使用同一个身份（幂等键），
			// 保证审批人回传的 write_id 与执行门面判定的完全一致。
			WriteID: idemKey, ApprovalID: res.ApprovalID, RouteID: routeID,
			Method: route.Method, Path: route.Path, Parameters: params,
			SafetyLevel: string(safety),
		}
		if err := r.recordPending(ctx, pending); err != nil {
			return "", err
		}
		// 唯一审批门：挂起整张图并保存检查点，恢复时从同一断点继续。
		return "", compose.StatefulInterrupt(ctx, approvalInfo{
			ApprovalID: res.ApprovalID, WriteID: idemKey, RouteID: routeID,
			Method: route.Method, Path: route.Path, Parameters: params,
			SafetyLevel: string(safety),
		}, nil)
	}
	if err != nil && res.Failure == nil {
		return "", err
	}

	// 401：失效缓存、按项目重登、用同一幂等键重试一次（复刻原版行为）。
	if res.HTTPStatus == http.StatusUnauthorized && in.Credentials != nil {
		r.TokenManager.Invalidate(in.ProjectID)
		if h2, c2, aerr := r.authHeaders(ctx, in); aerr == nil {
			req.Headers, req.Cookies = h2, c2
			if retry, rerr := r.Exec.Execute(ctx, req); rerr == nil || retry.Failure != nil {
				res = retry
			}
		}
	}

	if err := r.recordArtifact(ctx, res); err != nil {
		return "", err
	}
	return observationJSON(observationOf(res, route)), nil
}

// recordPending 把待审批写入记录到图状态，供中断返回时汇总成 PendingWrites。
func (r *Runner) recordPending(ctx context.Context, p PendingWrite) error {
	return compose.ProcessState(ctx, func(_ context.Context, s *runState) error {
		list := s.pending()
		list = append(list, p)
		s.setPending(list)
		return nil
	})
}

// recordArtifact 把执行 artifact 与流式采集结果写回图状态。
func (r *Runner) recordArtifact(ctx context.Context, res execution.ExecutionResult) error {
	if acc := accFrom(ctx); acc != nil {
		acc.addArtifact(res.Artifact)
	}
	return compose.ProcessState(ctx, func(_ context.Context, s *runState) error {
		if res.Artifact.ArtifactID != "" {
			s.addArtifact(res.Artifact)
		}
		if payload, ok := res.Response["collected"]; ok {
			s.addCollected(map[string]any{"route_id": res.RouteID, "result": payload})
			if acc := accFrom(ctx); acc != nil {
				acc.addCollected(map[string]any{"route_id": res.RouteID, "result": payload})
			}
		}
		return nil
	})
}

// observationOf 构造回灌给模型的观测结果：只暴露必要的执行事实，
// 响应体按上限截断，避免把大响应塞进上下文。
func observationOf(res execution.ExecutionResult, route contract.RouteInfo) map[string]any {
	obs := map[string]any{
		"route_id":    res.RouteID,
		"method":      route.Method,
		"path":        route.Path,
		"ok":          res.Failure == nil,
		"http_status": res.HTTPStatus,
		"from_cache":  res.FromCache,
		"artifact_id": res.Artifact.ArtifactID,
		"duration_ms": res.Duration.Milliseconds(),
		"observed":    res.Response,
	}
	if res.Failure != nil {
		obs["failure_kind"] = string(res.Failure.Kind)
		obs["detail"] = res.Failure.Message
	}
	return obs
}

// observationJSON 序列化观测结果，超过上限时截断 observed 字段。
func observationJSON(obs map[string]any) string {
	raw, err := contract.Marshal(obs)
	if err != nil {
		return `{"ok":false,"detail":"观测结果编码失败"}`
	}
	const limit = 8 * 1024
	if len(raw) <= limit {
		return string(raw)
	}
	trimmed := map[string]any{}
	maps.Copy(trimmed, obs)
	trimmed["observed"] = "(响应过大已截断，完整内容见执行 artifact)"
	trimmed["truncated_bytes"] = len(raw)
	raw, err = contract.Marshal(trimmed)
	if err != nil {
		return `{"ok":false,"detail":"观测结果编码失败"}`
	}
	return string(raw)
}

// isStreamingCapability 判断该能力是否必须走流式/分页采集。
func isStreamingCapability(cap contract.Capability, route contract.RouteInfo) bool {
	if route.ResponseIsStreaming {
		return true
	}
	switch strings.ToLower(cap.ResponseMode) {
	case "streaming", "stream", "sse", "paginated":
		return true
	default:
		return false
	}
}

// collectStrategyFor 依据响应模式给出确定性的采集策略。
func collectStrategyFor(cap contract.Capability) CollectStrategy {
	switch strings.ToLower(cap.ResponseMode) {
	case "paginated":
		return CollectStrategy{Mode: "paginate", MaxPages: 5, MaxItems: 100, TimeoutSeconds: 30}
	case "streaming", "stream", "sse":
		return CollectStrategy{Mode: "time_window", DurationSeconds: 5, MaxEvents: 200, TimeoutSeconds: 30}
	default:
		return CollectStrategy{Mode: "snapshot", TimeoutSeconds: 30}
	}
}

// collectStream 通过统一执行门面完成流式/分页采集：
// 门面负责身份、策略、审批、幂等、脱敏、artifact、事件与审计，工具只提供传输回调。
func (r *Runner) collectStream(ctx context.Context, in Input, req execution.ExecutionRequest, route contract.RouteInfo, cap contract.Capability) (execution.ExecutionResult, error) {
	strategy := collectStrategyFor(cap)
	return r.Exec.Collect(ctx, req, func(ctx context.Context, target string, headers, cookies map[string]string) (execution.CollectOutcome, error) {
		path := route.Path
		for k, v := range req.Params {
			path = strings.ReplaceAll(path, "{"+k+"}", url.PathEscape(fmt.Sprint(v)))
		}
		res, err := r.Collector.Collect(ctx, strings.TrimSuffix(target, "/")+path, headers, strategy, req.Params)
		if err != nil {
			return execution.CollectOutcome{}, err
		}
		return execution.CollectOutcome{
			Status:      http.StatusOK,
			Collected:   res.Summary,
			EventsCount: res.EventsCount,
		}, nil
	})
}

// approvalInfo 是中断时暴露给上层的审批上下文（不持久化凭据）。
type approvalInfo struct {
	ApprovalID  string         `json:"approval_id"`
	WriteID     string         `json:"write_id"`
	RouteID     string         `json:"route_id"`
	Method      string         `json:"method"`
	Path        string         `json:"path"`
	Parameters  map[string]any `json:"parameters"`
	SafetyLevel string         `json:"safety_level"`
}

// approvalDecision 是恢复时回传给被中断工具的决定。
type approvalDecision struct {
	Approved bool `json:"approved"`
}
