// Package mcp 的 5 个工具实现：完整对齐 Python 原版 backend/app/mcp/server.py。
// 覆盖能力目录的批量详情/过滤/轻量模式、参数提示合并、chat 的多语言与
// 前置检查、会话复用与进度通知，以及任务/会话结果的字段级还原。
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"lui-for-all/backend/internal/app"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/store"
)

// ─────────────────────────────────────────
// 参数解析辅助（JSON 数字可能是 int64 / float64 / json.Number）
// ─────────────────────────────────────────

func stringArg(args map[string]any, key string) string {
	v, _ := args[key].(string)
	return strings.TrimSpace(v)
}

func requiredString(args map[string]any, key string) (string, error) {
	v := stringArg(args, key)
	if v == "" {
		return "", fmt.Errorf("缺少必填参数 %q", key)
	}
	return v, nil
}

func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int32:
		return int(n), true
	case int64:
		return int(n), true
	case uint:
		return int(n), true
	case uint32:
		return int(n), true
	case uint64:
		return int(n), true
	case float32:
		if float64(n) != float64(int64(n)) {
			return 0, false
		}
		return int(n), true
	case float64:
		if n != float64(int64(n)) {
			return 0, false
		}
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return int(i), true
	default:
		return 0, false
	}
}

func intArg(args map[string]any, key string, def int) (int, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return def, nil
	}
	n, ok := toInt(v)
	if !ok {
		return 0, fmt.Errorf("参数 %q 必须是整数，实际 %T", key, v)
	}
	return n, nil
}

func boundedIntArg(args map[string]any, key string, def, min, max int) (int, error) {
	n, err := intArg(args, key, def)
	if err != nil {
		return 0, err
	}
	if n < min || n > max {
		return 0, fmt.Errorf("参数 %q 必须在 %d..%d 之间，实际 %d", key, min, max, n)
	}
	return n, nil
}

func boolArg(args map[string]any, key string, def bool) bool {
	v, ok := args[key]
	if !ok || v == nil {
		return def
	}
	b, ok := v.(bool)
	if !ok {
		return def
	}
	return b
}

func stringSliceArg(args map[string]any, key string) ([]string, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return nil, nil
	}
	switch x := v.(type) {
	case []string:
		return x, nil
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("参数 %q 的元素必须是字符串，实际 %T", key, item)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("参数 %q 必须是字符串数组，实际 %T", key, v)
	}
}

// ─────────────────────────────────────────
// 参数提示：对齐 Python 原版的三个辅助函数
// ─────────────────────────────────────────

// buildParameterHintsFromRoute 从一条路由的 parameters 与 request_body_fields
// 提取参数提示。同名参数按 name@location 区分，字段与 Python 版逐项一致。
func buildParameterHintsFromRoute(route contract.RouteInfo) map[string]contract.ParameterHint {
	hints := make(map[string]contract.ParameterHint)
	add := func(name, location, typ string, required bool, def any) {
		if name == "" {
			return
		}
		if location == "" {
			location = "query"
		}
		if typ == "" {
			typ = "str"
		}
		key := name
		if _, exists := hints[key]; exists {
			key = name + "@" + location
		}
		hints[key] = contract.ParameterHint{
			Name:     name,
			Location: location,
			Type:     typ,
			Required: required,
			Default:  def,
		}
	}
	for _, p := range route.Parameters {
		add(p.Name, p.In, p.Type, p.Required, p.Default)
	}
	for _, f := range route.RequestBodyFields {
		add(f.Name, "body", f.Type, f.Required, nil)
	}
	return hints
}

// buildRouteHintsByRouteID 为 route_id 建立参数提示索引。
func buildRouteHintsByRouteID(routes []contract.RouteInfo) map[string]map[string]contract.ParameterHint {
	byRouteID := make(map[string]map[string]contract.ParameterHint, len(routes))
	for _, route := range routes {
		if route.RouteID == "" {
			continue
		}
		byRouteID[route.RouteID] = buildParameterHintsFromRoute(route)
	}
	return byRouteID
}

// hintIdentity 用「名称@位置」作为提示去重标识，与 Python 版一致。
func hintIdentity(key string, h contract.ParameterHint) string {
	name := h.Name
	if name == "" {
		name = strings.SplitN(key, "@", 2)[0]
	}
	if h.Location != "" {
		return name + "@" + h.Location
	}
	return name
}

// sortedHintKeys 让合并结果在任意输入顺序下都保持字节稳定。
func sortedHintKeys(m map[string]contract.ParameterHint) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// mergeParameterHints 把 capability 已有参数提示与 backed_by_routes 指向的
// route_map 提示合并：已有字段优先保留，仅补齐缺失的提示项。
func mergeParameterHints(
	capabilityHints []contract.ParameterHint,
	backedByRoutes []string,
	routeHintsByRouteID map[string]map[string]contract.ParameterHint,
) []contract.ParameterHint {
	merged := make([]contract.ParameterHint, 0, len(capabilityHints))
	identities := make(map[string]bool, len(capabilityHints))
	for _, h := range capabilityHints {
		merged = append(merged, h)
		identities[hintIdentity("", h)] = true
	}
	for _, routeID := range backedByRoutes {
		routeHints := routeHintsByRouteID[routeID]
		for _, key := range sortedHintKeys(routeHints) {
			h := routeHints[key]
			identity := hintIdentity(key, h)
			if identities[identity] {
				continue
			}
			merged = append(merged, h)
			identities[identity] = true
		}
	}
	return merged
}

// capabilityView 组装能力详情。字段覆盖 Python 原版批量详情与
// available_capabilities 的全部键，并额外带上合并后的 parameter_hints。
func capabilityView(c contract.Capability, hints []contract.ParameterHint) map[string]any {
	return map[string]any{
		"capability_id":        c.CapabilityID,
		"name":                 c.Name,
		"summary":              c.Summary,
		"description":          c.Description,
		"domain":               c.Domain,
		"safety_level":         string(c.Safety),
		"permission_level":     string(c.Permission),
		"user_intent_examples": c.UserIntentExamples,
		"data_sensitivity":     c.DataSensitivity,
		"ai_usage_guidelines":  c.AIUsageGuidelines,
		"best_modalities":      c.BestModalities,
		"response_mode":        c.ResponseMode,
		"backed_by_routes":     c.BackedByRoutes,
		"parameter_hints":      hints,
	}
}

// ─────────────────────────────────────────
// Tool: list_projects
// ─────────────────────────────────────────

// toolListProjects 返回项目 ID、名称、描述、发现状态与能力数量，
// 并按能力数量降序排列，让外部 Agent 优先看到可直接执行的项目。
func (s *Server) toolListProjects(ctx context.Context) (any, error) {
	projects, err := s.App.ListProjects(ctx)
	if err != nil {
		return nil, fmt.Errorf("列举项目失败: %w", err)
	}
	out := make([]map[string]any, 0, len(projects))
	for _, p := range projects {
		count := 0
		graph, graphErr := s.App.ActiveGraph(ctx, p.ID)
		if graphErr != nil {
			if !errors.Is(graphErr, store.ErrNotFound) {
				return nil, fmt.Errorf("读取项目 %q 能力图谱失败: %w", p.ID, graphErr)
			}
		} else {
			count = len(graph.CapabilityGraph.Capabilities)
		}
		out = append(out, map[string]any{
			"project_id":       p.ID,
			"name":             p.Name,
			"description":      p.Description,
			"base_url":         p.BaseURL,
			"discovery_status": p.DiscoveryStatus,
			"capability_count": count,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		left, _ := out[i]["capability_count"].(int)
		right, _ := out[j]["capability_count"].(int)
		return left > right
	})
	return out, nil
}

// ─────────────────────────────────────────
// Tool: get_project_capabilities
// ─────────────────────────────────────────

// toolGetProjectCapabilities 支持 capability_ids 批量详情、domain /
// safety_level / keyword 过滤、limit 与默认轻量模式。
func (s *Server) toolGetProjectCapabilities(ctx context.Context, args map[string]any) (any, error) {
	projectID, err := requiredString(args, "project_id")
	if err != nil {
		return nil, err
	}
	project, err := s.App.GetProject(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("项目不存在：%s（%v）。请先调用 list_projects 获取有效的 project_id", projectID, err)
	}
	graph, err := s.App.ActiveGraph(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("项目 %q 尚未发布能力图谱: %w", projectID, err)
	}
	caps := graph.CapabilityGraph.Capabilities
	routeHints := buildRouteHintsByRouteID(graph.RouteMap.Routes)

	// 批量详情模式：按传入的 capability_id 返回完整能力描述。
	ids, err := stringSliceArg(args, "capability_ids")
	if err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		idSet := make(map[string]bool, len(ids))
		for _, id := range ids {
			idSet[id] = true
		}
		items := make([]map[string]any, 0, len(ids))
		for _, c := range caps {
			if !idSet[c.CapabilityID] {
				continue
			}
			hints := mergeParameterHints(c.ParameterHints, c.BackedByRoutes, routeHints)
			items = append(items, capabilityView(c, hints))
		}
		return map[string]any{
			"project_id":   project.ID,
			"project_name": project.Name,
			"count":        len(items),
			"capabilities": items,
		}, nil
	}

	// 默认轻量模式：只返回 ID、名称、摘要。
	domain := strings.ToLower(stringArg(args, "domain"))
	safety := strings.ToLower(stringArg(args, "safety_level"))
	keyword := strings.ToLower(stringArg(args, "keyword"))
	limit, err := boundedIntArg(args, "limit", 200, 1, 500)
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, limit)
	for _, c := range caps {
		if domain != "" && strings.ToLower(c.Domain) != domain {
			continue
		}
		if safety != "" && strings.ToLower(string(c.Safety)) != safety {
			continue
		}
		if keyword != "" {
			haystack := strings.ToLower(c.Name + " " + c.Summary + " " + c.CapabilityID)
			if !strings.Contains(haystack, keyword) {
				continue
			}
		}
		items = append(items, map[string]any{
			"capability_id": c.CapabilityID,
			"name":          c.Name,
			"summary":       c.Summary,
		})
		if len(items) >= limit {
			break
		}
	}
	return map[string]any{
		"project_id":   project.ID,
		"project_name": project.Name,
		"count":        len(items),
		"capabilities": items,
	}, nil
}

// ─────────────────────────────────────────
// Tool: get_task_run_result
// ─────────────────────────────────────────

// toolGetTaskRunResult 按 task_run_id 还原任务状态、汇总文本与执行产物。
func (s *Server) toolGetTaskRunResult(ctx context.Context, args map[string]any) (any, error) {
	taskRunID, err := requiredString(args, "task_run_id")
	if err != nil {
		return nil, err
	}
	includeArtifacts := boolArg(args, "include_artifacts", true)
	artifactLimit, err := boundedIntArg(args, "artifact_limit", 100, 1, 500)
	if err != nil {
		return nil, err
	}
	run, err := s.App.GetTaskRun(ctx, taskRunID)
	if err != nil {
		return nil, fmt.Errorf("任务不存在：%s（%v）", taskRunID, err)
	}

	var errorText any
	if run.FailureKind != "" {
		errorText = string(run.FailureKind)
	}
	var completedAt any
	if run.IsTerminal() {
		completedAt = run.UpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	result := map[string]any{
		"task_run_id":  run.ID,
		"session_id":   run.SessionID,
		"project_id":   run.ProjectID,
		"status":       run.Status,
		"user_message": run.Intent,
		"summary_text": run.Summary,
		"error":        errorText,
		// 用落账的真实 trace_id，禁止按 run.ID 派生伪造值（此前伪造的 trace_id
		// 与事件表不一致，审计回放按它查不到任何记录）。
		"trace_id":        run.TraceID,
		"created_at":      run.CreatedAt.UTC().Format(time.RFC3339Nano),
		"updated_at":      run.UpdatedAt.UTC().Format(time.RFC3339Nano),
		"completed_at":    completedAt,
		"ui_blocks_count": len(run.UIBlocks),
	}
	if includeArtifacts {
		artifacts := run.Artifacts
		if len(artifacts) > artifactLimit {
			artifacts = artifacts[:artifactLimit]
		}
		result["execution_artifacts"] = artifacts
	}
	return result, nil
}

// ─────────────────────────────────────────
// Tool: get_session_history
// ─────────────────────────────────────────

// toolGetSessionHistory 返回会话最近 limit 条消息的 role / content / created_at。
func (s *Server) toolGetSessionHistory(ctx context.Context, args map[string]any) (any, error) {
	sessionID, err := requiredString(args, "session_id")
	if err != nil {
		return nil, err
	}
	limit, err := boundedIntArg(args, "limit", 20, 1, 100)
	if err != nil {
		return nil, err
	}
	messages, err := s.App.ListMessages(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("读取会话 %q 消息失败: %w", sessionID, err)
	}
	if len(messages) > limit {
		messages = messages[len(messages)-limit:]
	}
	out := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		out = append(out, map[string]any{
			"role":       m.Role,
			"content":    m.Content,
			"created_at": m.CreatedAt.UTC().Format(time.RFC3339Nano),
		})
	}
	return out, nil
}

// ─────────────────────────────────────────
// Tool: chat 前置检查与多语言
// ─────────────────────────────────────────

// resolveResponseLanguage 把 locale 标准化为内部 locale 与提示词语言名。
func resolveResponseLanguage(locale string) (string, string) {
	normalized := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(locale), "_", "-"))
	if strings.HasPrefix(normalized, "en") {
		return "en-US", "English"
	}
	if strings.HasPrefix(normalized, "ja") {
		return "ja-JP", "日本語"
	}
	return "zh-CN", "简体中文"
}

// localized 按响应 locale 选择通知文本，覆盖 zh-CN / en-US / ja-JP。
func localized(locale, zh, en, ja string) string {
	switch locale {
	case "en-US":
		return en
	case "ja-JP":
		return ja
	default:
		return zh
	}
}

// precheckLLM 对齐 Python 原版的「内部 AI 可用性」预检：
// 生产装配可用 LLMAvailability 注入主模型选择结论；未注入时按已装配的
// 编排链路判定，Agentic Runner、CompletionProvider、确定性编排器任一
// 就绪即视为可用，三者皆缺才明确拒绝并给出排查建议。
func (s *Server) precheckLLM(ctx context.Context) error {
	if s.LLMAvailability != nil {
		ok, reason := s.LLMAvailability(ctx)
		if !ok {
			return fmt.Errorf("内部 AI 不可用：%s。排查建议：1) 前往 LUI-for-All 前台「模型设置」配置至少一个 LLM 平台和模型；2) 确认 API Base URL 与 API Key 正确；3) 使用「测试连接」验证连通性后重试", reason)
		}
		return nil
	}
	if s.App == nil {
		return fmt.Errorf("内部 AI 不可用：应用服务未装配")
	}
	if s.App.Agent != nil || s.App.Completion != nil || s.App.Orchestrator != nil {
		return nil
	}
	return fmt.Errorf("内部 AI 不可用：未装配任何编排链路。排查建议：前往 LUI-for-All 前台「模型设置」检查模型配置是否完整")
}

// safetyDefaultAction 读取全局安全动作；WAL 未写入设置项时按系统默认
// confirm 处理，与 config.Config 的默认值一致。
func (s *Server) safetyDefaultAction(ctx context.Context) (string, error) {
	if s.SafetyDefaultActionFn != nil {
		return s.SafetyDefaultActionFn(ctx)
	}
	if s.App == nil || s.App.Store == nil {
		return "", fmt.Errorf("应用服务未装配")
	}
	setting, err := s.App.Store.GetSetting(ctx, "global")
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "confirm", nil
		}
		return "", err
	}
	if m, ok := setting.Value.(map[string]any); ok {
		if v, ok := m["safety_default_action"].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v), nil
		}
	}
	return "confirm", nil
}

// precheckSafety 是 MCP 全自动通道的前置阻断，对齐 Python 原版对
// safety_default_action 的检查，并遵循 AGENTS.md 2.3/2.5：
// 策略矩阵是唯一判定来源，任何试图整体跳过审批的 allow 配置一律拒绝；
// block 与未知取值同样 fail-closed；confirm 保持审批协议继续执行。
func (s *Server) precheckSafety(ctx context.Context) error {
	action, err := s.safetyDefaultAction(ctx)
	if err != nil {
		return fmt.Errorf("MCP 调用拒绝：无法读取全局安全动作（%v）。排查建议：前往前台「系统设置」确认安全配置", err)
	}
	switch action {
	case "confirm", "":
		return nil
	case "allow":
		return fmt.Errorf("MCP 调用拒绝：safety_default_action=allow 试图整体跳过审批。警告：MCP 取代了人类视觉审计环节，策略矩阵是唯一判定来源，禁止以运行时开关开放全自动通道。排查建议：前往前台「系统设置」把「默认动作」保持为「人工审批」或「直接拒绝」")
	case "block":
		return fmt.Errorf("MCP 调用拒绝：当前系统默认动作为 block，所有 MCP 调用被前置阻断。排查建议：前往前台「系统设置」调整「默认动作」后重试")
	default:
		return fmt.Errorf("MCP 调用拒绝：未知的 safety_default_action=%q，按最严格策略阻断。排查建议：前往前台「系统设置」重新保存安全配置", action)
	}
}

// checkDiscoveryStatus 对齐 Python 原版的项目发现状态检查：只有 completed
// 项目允许执行，其余状态给出对应的排查建议。
func checkDiscoveryStatus(p store.Project) error {
	if p.DiscoveryStatus == "completed" {
		return nil
	}
	hint := map[string]string{
		"pending":     "项目尚未开始建图，请在前台触发项目发现流程。",
		"in_progress": "项目正在建图中，请稍后重试。",
		"running":     "项目正在建图中，请稍后重试。",
		"failed":      "项目建图失败，请在前台重新触发发现流程。",
	}[p.DiscoveryStatus]
	if hint == "" {
		hint = fmt.Sprintf("项目状态异常（%s），请联系管理员。", p.DiscoveryStatus)
	}
	if p.DiscoveryStatus == "failed" && p.DiscoveryError != "" {
		hint = fmt.Sprintf("项目建图失败（%s），请在前台重新触发发现流程。", p.DiscoveryError)
	}
	return fmt.Errorf("项目「%s」尚未完成能力建图（当前状态：%s），无法执行任务。%s", p.Name, p.DiscoveryStatus, hint)
}

// truncateRunes 按 rune 截断文本并补省略号，避免按字节切断多字节字符。
func truncateRunes(text string, max int) string {
	runes := []rune(text)
	if len(runes) <= max {
		return text
	}
	return string(runes[:max]) + "..."
}

// resolveChatSession 实现会话复用：传入的 session_id 属于本项目时直接复用；
// 不属于本项目时明确拒绝；传入但尚未存在时以该 ID 建立会话，保持多轮
// 上下文连续；未传入时创建新会话。
func (s *Server) resolveChatSession(ctx context.Context, projectID, requestedID, title string) (string, error) {
	if requestedID != "" {
		existing, err := s.App.GetSession(ctx, requestedID)
		if err == nil {
			if existing.ProjectID != projectID {
				return "", fmt.Errorf("会话 %s 不存在或不属于项目 %s", requestedID, projectID)
			}
			return requestedID, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return "", fmt.Errorf("读取会话 %s 失败: %w", requestedID, err)
		}
		now := s.now()
		if err := s.App.Store.PutSession(ctx, store.Session{
			ID: requestedID, ProjectID: projectID, Title: truncateRunes(title, 20),
			Status: "active", CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return "", fmt.Errorf("创建会话 %s 失败: %w", requestedID, err)
		}
		return requestedID, nil
	}
	session, err := s.App.CreateSession(ctx, projectID, truncateRunes(title, 20))
	if err != nil {
		return "", fmt.Errorf("创建会话失败: %w", err)
	}
	return session.ID, nil
}

// ─────────────────────────────────────────
// Tool: chat（核心工具）
// ─────────────────────────────────────────

// eventProgress 把持久化事件类型映射到进度百分比，对齐 Python 原版
// node_progress_map 与流式 task_progress 上报。
var eventProgress = map[contract.EventType]int{
	contract.EventSessionStarted:        12,
	contract.EventTaskStarted:           15,
	contract.EventTaskProgress:          60,
	contract.EventNodeCompleted:         70,
	contract.EventToolStarted:           65,
	contract.EventToolCompleted:         80,
	contract.EventTokenEmitted:          55,
	contract.EventThoughtEmitted:        50,
	contract.EventAgenticIteration:      60,
	contract.EventWriteApprovalRequired: 85,
	contract.EventApprovalPending:       85,
	contract.EventUIBlockEmitted:        90,
	contract.EventTaskCompleted:         95,
	contract.EventError:                 95,
}

// emitTaskEvents 把一次任务落账的全部事件投影为 SSE 进度通知，并返回
// 从 tool_completed 事件提取的调用记录。trace 用指针回写，保证 chat 返回的
// 进度轨迹与 SSE 推送的进度事件完全一致。
func (s *Server) emitTaskEvents(ctx context.Context, sessionID, taskRunID, locale string, trace *[]map[string]any) ([]map[string]any, error) {
	events, err := s.App.TaskEvents(ctx, taskRunID, 0)
	if err != nil {
		return nil, fmt.Errorf("读取任务 %q 执行事件失败: %w", taskRunID, err)
	}
	toolCalls := make([]map[string]any, 0)
	for _, ev := range events {
		pct := eventProgress[ev.Type]
		if ev.Type == contract.EventTaskProgress {
			if raw, ok := ev.Payload["progress"]; ok {
				if n, ok := toInt(raw); ok {
					pct = n
				} else if f, ok := raw.(float64); ok {
					pct = int(f * 100)
				}
			}
		}
		if pct == 0 {
			pct = 60
		}
		message := localized(locale,
			fmt.Sprintf("执行事件：%s（序号 %d）", ev.Type, ev.Seq),
			fmt.Sprintf("Execution event: %s (seq %d)", ev.Type, ev.Seq),
			fmt.Sprintf("実行イベント：%s（番号 %d）", ev.Type, ev.Seq))
		s.emitProgress(sessionID, pct, 100, message)
		*trace = append(*trace, map[string]any{"progress": pct, "total": 100, "message": message, "seq": ev.Seq})
		if ev.Type == contract.EventToolCompleted {
			entry := map[string]any{"route_id": ev.Payload["route_id"]}
			if code, ok := ev.Payload["status_code"]; ok {
				entry["status_code"] = code
			}
			if code, ok := ev.Payload["http_status"]; ok {
				entry["status_code"] = code
			}
			toolCalls = append(toolCalls, entry)
		}
	}
	return toolCalls, nil
}

// toolChat 是唯一的执行通道：前置检查 → 会话复用 → 能力清单与参数提示
// 合并 → 统一 StartTask → 进度通知 → 结构化结果，完整对齐 Python 原版。
func (s *Server) toolChat(ctx context.Context, sessionID string, args map[string]any) (any, error) {
	projectID, err := requiredString(args, "project_id")
	if err != nil {
		return nil, err
	}
	message, err := requiredString(args, "message")
	if err != nil {
		return nil, err
	}

	// 前置检查：LLM 可用性与全局安全动作。
	if err := s.precheckLLM(ctx); err != nil {
		return nil, err
	}
	if err := s.precheckSafety(ctx); err != nil {
		return nil, err
	}
	responseLocale, responseLanguage := resolveResponseLanguage(stringArg(args, "locale"))

	progressTrace := make([]map[string]any, 0, 16)
	report := func(progress int, text string) {
		s.emitProgress(sessionID, progress, 100, text)
		progressTrace = append(progressTrace, map[string]any{
			"progress": progress, "total": 100, "message": text,
		})
	}

	report(0, localized(responseLocale, "开始处理 MCP 任务", "Starting MCP task", "MCP タスクを開始します"))
	short := truncateRunes(message, 60)
	s.emitLog(sessionID, "info", localized(responseLocale,
		"📨 收到任务："+short,
		"📨 Task received: "+short,
		"📨 タスクを受信："+short))

	// 项目与发现状态检查。
	project, err := s.App.GetProject(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("项目不存在：%s。请先调用 list_projects 获取有效的 project_id（%v）", projectID, err)
	}
	if err := checkDiscoveryStatus(project); err != nil {
		return nil, err
	}
	graph, err := s.App.ActiveGraph(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("项目「%s」尚未发布能力图谱，无法执行任务: %w", project.Name, err)
	}

	// 会话复用与能力清单构建（含参数提示合并）。
	resolvedSessionID, err := s.resolveChatSession(ctx, projectID, stringArg(args, "session_id"), message)
	if err != nil {
		return nil, err
	}
	routeHints := buildRouteHintsByRouteID(graph.RouteMap.Routes)
	available := make([]map[string]any, 0, len(graph.CapabilityGraph.Capabilities))
	hintCount := 0
	for _, c := range graph.CapabilityGraph.Capabilities {
		hints := mergeParameterHints(c.ParameterHints, c.BackedByRoutes, routeHints)
		hintCount += len(hints)
		available = append(available, capabilityView(c, hints))
	}
	report(10, localized(responseLocale,
		fmt.Sprintf("📋 项目「%s」已加载，共 %d 个能力，合并参数提示 %d 条，开始执行…", project.Name, len(available), hintCount),
		fmt.Sprintf("📋 Project %q loaded: %d capabilities, %d parameter hints merged, starting…", project.Name, len(available), hintCount),
		fmt.Sprintf("📋 プロジェクト「%s」を読み込みました：能力 %d 件、パラメータヒント %d 件、実行開始…", project.Name, len(available), hintCount)))

	// 统一执行入口：主体由服务端构造，绝不接受客户端传入的审批或角色字段。
	outcome, err := s.App.StartTask(ctx, app.StartRequest{
		ProjectID: projectID,
		SessionID: resolvedSessionID,
		Intent:    message,
		Principal: contract.Principal{
			Subject: "mcp-client", Kind: "admin", ProjectID: projectID, Scopes: []string{"*"},
		},
	})
	if err != nil && !outcome.NeedApproval {
		return nil, fmt.Errorf("任务执行失败：%w", err)
	}

	report(15, localized(responseLocale, "执行链路已启动", "Execution pipeline started", "実行パイプラインを開始しました"))
	toolCalls, err := s.emitTaskEvents(ctx, sessionID, outcome.TaskRun.ID, responseLocale, &progressTrace)
	if err != nil {
		return nil, err
	}
	report(97, localized(responseLocale, "结果已持久化", "Result persisted", "結果を永続化しました"))
	report(100, localized(responseLocale, "✅ 任务完成", "✅ Task completed", "✅ タスク完了"))

	result := map[string]any{
		"session_id":             resolvedSessionID,
		"task_run_id":            outcome.TaskRun.ID,
		"status":                 outcome.TaskRun.Status,
		"need_approval":          outcome.NeedApproval,
		"summary":                outcome.TaskRun.Summary,
		"response_locale":        responseLocale,
		"response_language":      responseLanguage,
		"ui_blocks":              contract.SerializeBlocks(outcome.TaskRun.UIBlocks),
		"tool_calls":             toolCalls,
		"available_capabilities": available,
		"progress":               progressTrace,
	}
	if outcome.NeedApproval {
		result["approval_id"] = outcome.ApprovalID
		result["note"] = localized(responseLocale,
			"部分写入操作需要人工审批，MCP 模式下无法交互审批，已按安全策略保持待审批状态。如需执行写入，请通过内置聊天界面完成审批流程。",
			"Some write operations require human approval. Interactive approval is unavailable in MCP mode; the task is kept pending. Complete approval through the built-in chat UI.",
			"一部の書き込み操作には手動承認が必要です。MCP モードでは対話承認ができないため、タスクは承認待ちです。組み込みチャット画面で承認を完了してください。")
	}
	return result, nil
}
