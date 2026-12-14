// Package app 是单一应用服务：HTTP、Chat、MCP 与 SSE 入口必须共用这里，
// 禁止各自实现一套图调用后的落账与事件语义（AGENTS.md 2.4）。
package app

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"lui-for-all/backend/internal/agent"
	"lui-for-all/backend/internal/build"
	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/execution"
	"lui-for-all/backend/internal/llm"
	"lui-for-all/backend/internal/observability"
	"lui-for-all/backend/internal/redact"
	luiruntime "lui-for-all/backend/internal/runtime"
	"lui-for-all/backend/internal/store"
)

// CompletionProvider 是可选的 LLM 补全接口；LLM 只能产生候选文本，
// 不能替代服务端策略、审批或落账判断。
type CompletionProvider interface {
	Complete(ctx context.Context, prompt string) (string, error)
}

// AgentRunner 是完整 Agentic 编排的抽象（Eino 图实现）。注入后所有入口
// （HTTP/SSE/MCP）自动切换到 LLM 驱动的多轮工具调用链路；未注入时保留
// 确定性规则编排器，保证离线环境与既有契约测试可用。
type AgentRunner interface {
	Run(ctx context.Context, in agent.Input) (agent.Output, error)
	Resume(ctx context.Context, in agent.Input) (agent.Output, error)
}

// Service 是所有入口共用的应用服务。
type Service struct {
	Store        *store.Facade
	Clock        clock.Clock
	Build        *build.Service
	Exec         *execution.Facade
	Orchestrator *luiruntime.Orchestrator
	Tasks        *luiruntime.TaskRunManager
	Logger       *slog.Logger
	Completion   CompletionProvider
	Agent        AgentRunner
}

// NewService 构造应用服务并装配全部依赖。
func NewService(s *store.Facade, c clock.Clock, transport execution.Transport) *Service {
	exec := execution.NewFacade(s, c, transport)
	return &Service{
		Store:        s,
		Clock:        c,
		Build:        build.NewService(s, c),
		Exec:         exec,
		Orchestrator: luiruntime.NewOrchestrator(s, c, exec),
		Tasks:        luiruntime.NewTaskRunManager(s, c),
		Logger:       observability.NewLogger(false),
	}
}

// EnsureProject 创建或更新项目实体。
func (s *Service) EnsureProject(ctx context.Context, p store.Project) (store.Project, error) {
	now := s.Clock.Now()
	if p.ID == "" {
		p.ID = contract.NewID()
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	p.UpdatedAt = now
	if p.DiscoveryStatus == "" {
		p.DiscoveryStatus = "pending"
	}
	if err := s.Store.PutProject(ctx, p); err != nil {
		return store.Project{}, err
	}
	return p, nil
}

// ListProjects / GetProject / DeleteProject 是项目读取与删除入口。
func (s *Service) ListProjects(ctx context.Context) ([]store.Project, error) {
	return s.Store.ListProjects(ctx)
}
func (s *Service) GetProject(ctx context.Context, id string) (store.Project, error) {
	return s.Store.GetProject(ctx, id)
}
func (s *Service) DeleteProject(ctx context.Context, id string) error {
	return s.Store.DeleteProject(ctx, id)
}

// Discover 触发建图并发布版本化契约。
func (s *Service) Discover(ctx context.Context, req build.DiscoverRequest) (contract.GraphArtifact, error) {
	if _, err := s.Store.GetProject(ctx, req.ProjectID); err != nil {
		return contract.GraphArtifact{}, fmt.Errorf("项目不存在: %w", err)
	}
	p, _ := s.Store.GetProject(ctx, req.ProjectID)
	p.DiscoveryStatus = "running"
	if err := s.Store.PutProject(ctx, p); err != nil {
		return contract.GraphArtifact{}, err
	}
	// 项目实体已配置 OpenAPI 地址时透传给建图层自动拉取，避免调用方漏传。
	if req.OpenAPIURL == "" && p.OpenAPIURL != "" {
		req.OpenAPIURL = p.OpenAPIURL
	}
	if req.SourcePath == "" && p.SourcePath != "" {
		req.SourcePath = p.SourcePath
	}
	if req.BaseURL == "" && p.BaseURL != "" {
		req.BaseURL = p.BaseURL
	}
	artifact, err := s.Build.Discover(ctx, req)
	if err != nil {
		p.DiscoveryStatus = "failed"
		_ = s.Store.PutProject(ctx, p)
		return contract.GraphArtifact{}, err
	}
	return artifact, nil
}

// ActiveGraph 完整回读已发布契约。
func (s *Service) ActiveGraph(ctx context.Context, projectID string) (contract.GraphArtifact, error) {
	return s.Build.GetActiveGraph(ctx, projectID)
}

// CreateSession / ListSessions / GetSession / DeleteSession / ListMessages 会话入口。
func (s *Service) CreateSession(ctx context.Context, projectID, title string) (store.Session, error) {
	now := s.Clock.Now()
	session := store.Session{
		ID: contract.NewID(), ProjectID: projectID, Title: title,
		Status: "active", ThreadID: "thread_" + contract.NewID(),
		Context:   map[string]any{},
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.Store.PutSession(ctx, session); err != nil {
		return store.Session{}, err
	}
	return session, nil
}
func (s *Service) ListSessions(ctx context.Context, projectID string) ([]store.Session, error) {
	return s.Store.ListSessions(ctx, projectID)
}
func (s *Service) GetSession(ctx context.Context, id string) (store.Session, error) {
	return s.Store.GetSession(ctx, id)
}
func (s *Service) DeleteSession(ctx context.Context, id string) error {
	return s.Store.DeleteSession(ctx, id)
}
func (s *Service) ListMessages(ctx context.Context, sessionID string) ([]store.Message, error) {
	return s.Store.ListMessages(ctx, sessionID)
}

// StartRequest 是一次用户意图的输入。
type StartRequest struct {
	ProjectID          string
	SessionID          string
	Intent             string
	Principal          contract.Principal
	Params             map[string]any
	AccessibleRouteIDs map[string]bool
	// OnTaskCreated 在 TaskRun 落账后立即回调，供 SSE 在同步执行期间
	// 增量推送已落账事件；nil 时不影响既有调用方。
	OnTaskCreated func(taskRunID string)
}

// StartTask 是所有入口启动任务的唯一方法。
func (s *Service) StartTask(ctx context.Context, req StartRequest) (luiruntime.RunOutcome, error) {
	if req.ProjectID == "" || req.Intent == "" {
		return luiruntime.RunOutcome{}, fmt.Errorf("缺少项目或用户意图")
	}
	if !req.Principal.HasProjectScope(req.ProjectID) {
		return luiruntime.RunOutcome{}, fmt.Errorf("主体越出项目边界")
	}
	run, err := s.Tasks.CreateWithPrincipal(ctx, req.ProjectID, req.SessionID, req.Intent, req.Principal)
	if err != nil {
		return luiruntime.RunOutcome{}, err
	}
	if req.OnTaskCreated != nil {
		req.OnTaskCreated(run.ID)
	}
	_ = s.Store.PutMessage(ctx, store.Message{
		ID: contract.NewID(), SessionID: req.SessionID, Role: "user",
		Content: req.Intent, TaskRunID: run.ID, Metadata: map[string]any{},
		CreatedAt: s.Clock.Now(),
	})
	accessible := req.AccessibleRouteIDs
	if req.Principal.Kind == "user" && accessible == nil {
		// 终端用户必须按角色画像注入可达集；这是服务端服务端判定，
		// 不能依赖 HTTP 层记得传参，否则生产链路恒走 fail-closed 而无人发现。
		if routes, found := s.RoleAccessibleRouteIDs(ctx, req.ProjectID, req.Principal.RoleProfileID); found {
			accessible = routes
		}
	}
	if len(accessible) == 0 {
		// H1 修复：空可达集必须 fail-closed，直接拒绝而不是自动填全路由。
		// 上层调用方（HTTP/MCP）必须显式传入画像可达集；只有管理端直调才允许为空。
		if req.Principal.IsAdmin() && req.AccessibleRouteIDs == nil {
			graph, err := s.Store.ActiveGraph(ctx, req.ProjectID)
			if err != nil {
				return luiruntime.RunOutcome{}, fmt.Errorf("项目尚未发布契约: %w", err)
			}
			accessible = map[string]bool{}
			for _, r := range graph.RouteMap.Routes {
				accessible[r.RouteID] = true
			}
		} else {
			return luiruntime.RunOutcome{}, fmt.Errorf("缺少角色可达集，拒绝执行（fail-closed）")
		}
	}
	if s.Agent != nil {
		outcome, err := s.runAgentic(ctx, req, run, accessible)
		s.writeAssistantMessage(ctx, req.SessionID, run.ID, outcome)
		return outcome, err
	}
	outcome, err := s.Orchestrator.Run(ctx, luiruntime.RunInput{
		TaskRun: run, Intent: req.Intent, Principal: req.Principal,
		Params: req.Params, AccessibleRouteIDs: accessible,
	})
	s.writeAssistantMessage(ctx, req.SessionID, run.ID, outcome)
	return outcome, err
}

// runAgentic 把统一入口桥接到 Agentic Loop，并把它的终态映射回
// 所有入口共用的 RunOutcome（不引入第二套落账语义）。
func (s *Service) runAgentic(ctx context.Context, req StartRequest, run contract.TaskRun, accessible map[string]bool) (luiruntime.RunOutcome, error) {
	graph, err := s.Store.ActiveGraph(ctx, req.ProjectID)
	if err != nil {
		return luiruntime.RunOutcome{TaskRun: run}, fmt.Errorf("项目尚未发布契约: %w", err)
	}
	if err := s.Tasks.Transition(ctx, &run, contract.TaskRunning, "agentic loop 启动"); err != nil {
		return luiruntime.RunOutcome{TaskRun: run}, err
	}
	project, _ := s.Store.GetProject(ctx, req.ProjectID)
	in := agent.Input{
		TaskRunID: run.ID, SessionID: req.SessionID, ProjectID: req.ProjectID,
		TraceID:           contract.DeterministicID("trace", run.ID),
		ContractVersionID: graph.RouteMap.Version.ID,
		Graph:             graph, Principal: req.Principal,
		UserMessage: req.Intent, ChatHistory: s.agentHistory(ctx, req.SessionID),
		AccessibleRouteIDs: accessible,
		ResponseLanguage:   "简体中文",
		DefaultAction:      s.agentDefaultAction(),
	}
	if project.Username != "" && project.LoginRouteID != "" {
		in.Credentials = &agent.Credentials{
			LoginRouteID: project.LoginRouteID, Username: project.Username,
			Password:      project.Password,
			UsernameField: project.LoginFieldUsername,
			PasswordField: project.LoginFieldPassword,
		}
	}
	if req.Principal.Kind == "user" {
		// 终端用户优先用其登录时捕获的目标 token；无缓存时 TokenManager
		// 会按项目凭据回退，但 user-token 存在时绝不串用管理员会话。
		username := req.Principal.Username
		if username == "" {
			username = req.Principal.Subject
		}
		if token, mode, cookieName, ok := s.userTargetCredentials(ctx, req.ProjectID, username); ok {
			if in.Credentials == nil {
				in.Credentials = &agent.Credentials{}
			}
			in.Credentials.UserTargetToken = token
			if mode == "cookie" || cookieName != "" {
				in.Credentials.UserTargetCookieName = cookieName
			}
		}
	}
	out, err := s.Agent.Run(ctx, in)
	s.applyAgentOutput(&run, out)
	outcome := luiruntime.RunOutcome{TaskRun: run, Failure: out.Failure}
	switch out.Status {
	case "waiting_approval":
		_ = s.Tasks.Transition(ctx, &run, contract.TaskWaitingApproval, "批量写入待审批")
		outcome.NeedApproval = true
		if len(out.PendingWrites) > 0 {
			outcome.ApprovalID = out.PendingWrites[0].ApprovalID
		}
	case "failed":
		_ = s.Tasks.Transition(ctx, &run, contract.TaskFailed, "agentic loop 失败")
		if out.Failure != nil {
			run.FailureKind = out.Failure.Kind
		}
	default:
		_ = s.Tasks.Transition(ctx, &run, contract.TaskCompleted, "agentic loop 完成")
	}
	outcome.TaskRun = run
	_ = s.Tasks.Save(ctx, run)
	return outcome, err
}

// resumeAgentic 从 Eino 检查点恢复被中断的图：审批结论一次性传入，
// 已批准的写入由执行门面按同一幂等键继续，已拒绝的写入直接反馈给模型。
func (s *Service) resumeAgentic(ctx context.Context, approval contract.Approval, run contract.TaskRun) (luiruntime.RunOutcome, error) {
	graph, err := s.Store.ActiveGraph(ctx, run.ProjectID)
	if err != nil {
		return luiruntime.RunOutcome{TaskRun: run}, fmt.Errorf("项目尚未发布契约: %w", err)
	}
	project, _ := s.Store.GetProject(ctx, run.ProjectID)
	// H1 修复：恢复时不重建全路由可达集——沿用检查点/任务创建时的画像约束，
	// 这里先按「任务已有审批单的路由」收敛；主体不提权为 admin，
	// 权限仍由执行门面按画像可达集判定。
	accessible := map[string]bool{}
	decisions := map[string]bool{}
	approvals, _ := s.Store.ListApprovals(ctx, run.ID)
	for _, a := range approvals {
		accessible[a.RouteID] = true
		switch a.Status {
		case contract.ApprovalApproved, contract.ApprovalResumed:
			decisions[a.ID] = true
		case contract.ApprovalRejected, contract.ApprovalExpired:
			decisions[a.ID] = false
		}
	}
	in := agent.Input{
		TaskRunID: run.ID, SessionID: run.SessionID, ProjectID: run.ProjectID,
		TraceID:           contract.DeterministicID("trace", run.ID),
		ContractVersionID: graph.RouteMap.Version.ID,
		Graph:             graph,
		Principal: contract.Principal{
			Subject:   firstNonEmpty(run.PrincipalSubject, approval.DecidedBy),
			Kind:      firstNonEmpty(run.PrincipalKind, "user"),
			ProjectID: run.ProjectID,
		},
		UserMessage: run.Intent, ChatHistory: s.agentHistory(ctx, run.SessionID),
		AccessibleRouteIDs: accessible,
		ResponseLanguage:   "简体中文",
		ApprovalDecisions:  decisions,
	}
	if project.Username != "" && project.LoginRouteID != "" {
		in.Credentials = &agent.Credentials{
			LoginRouteID: project.LoginRouteID, Username: project.Username,
			Password:      project.Password,
			UsernameField: project.LoginFieldUsername,
			PasswordField: project.LoginFieldPassword,
		}
	}
	if firstNonEmpty(run.PrincipalKind, "user") == "user" {
		username := run.PrincipalSubject
		if token, mode, cookieName, ok := s.userTargetCredentials(ctx, run.ProjectID, username); ok {
			if in.Credentials == nil {
				in.Credentials = &agent.Credentials{}
			}
			in.Credentials.UserTargetToken = token
			if mode == "cookie" || cookieName != "" {
				in.Credentials.UserTargetCookieName = cookieName
			}
		}
	}
	out, err := s.Agent.Resume(ctx, in)
	s.applyAgentOutput(&run, out)
	outcome := luiruntime.RunOutcome{TaskRun: run, Failure: out.Failure}
	switch out.Status {
	case "waiting_approval":
		_ = s.Tasks.Transition(ctx, &run, contract.TaskWaitingApproval, "仍有写入待审批")
		outcome.NeedApproval = true
		if len(out.PendingWrites) > 0 {
			outcome.ApprovalID = out.PendingWrites[0].ApprovalID
		}
	case "failed":
		_ = s.Tasks.Transition(ctx, &run, contract.TaskFailed, "审批恢复后执行失败")
		if out.Failure != nil {
			run.FailureKind = out.Failure.Kind
		}
	default:
		_ = s.Tasks.Transition(ctx, &run, contract.TaskCompleted, "审批恢复完成")
	}
	outcome.TaskRun = run
	_ = s.Tasks.Save(ctx, run)
	return outcome, err
}

// firstNonEmpty 返回首个非空字符串，用于恢复时沿用任务原始主体。
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// agentHistory 构造会话历史；审批占位消息不进入模型上下文，避免污染判断。
func (s *Service) agentHistory(ctx context.Context, sessionID string) []llm.Message {
	messages, _ := s.Store.ListMessages(ctx, sessionID)
	history := make([]llm.Message, 0, len(messages))
	for _, m := range messages {
		if m.ID == "" || m.Content == "" {
			continue
		}
		if v, ok := m.Metadata["need_approval"].(bool); ok && v {
			continue
		}
		history = append(history, llm.Message{Role: m.Role, Content: m.Content})
	}
	return history
}

// applyAgentOutput 把编排结果写回业务运行记录（单一映射，所有入口共用）。
// 必须传指针：调用方持有的 TaskRun 才是随后落库与返回的那一份。
func (s *Service) applyAgentOutput(run *contract.TaskRun, out agent.Output) {
	run.Summary = out.FinalAnswer
	run.UIBlocks = out.UIBlocks
	run.Artifacts = out.Artifacts
}

func (s *Service) agentDefaultAction() string {
	setting, err := s.Store.GetSetting(context.Background(), "global")
	if err != nil {
		return "confirm"
	}
	if m, ok := setting.Value.(map[string]any); ok {
		if v, ok := m["safety_default_action"].(string); ok && v != "" {
			return v
		}
	}
	return "confirm"
}

func (s *Service) writeAssistantMessage(ctx context.Context, sessionID, taskRunID string, outcome luiruntime.RunOutcome) {
	content := outcome.TaskRun.Summary
	if outcome.NeedApproval {
		content = "该操作需要审批，请在审批面板确认。"
	}
	if content == "" && outcome.Failure != nil {
		content = "执行失败：" + string(outcome.Failure.Kind)
	}
	if content == "" {
		return
	}
	metadata := map[string]any{
		"need_approval": outcome.NeedApproval,
	}
	// 思考内容落账恢复：从已持久化的 thought_emitted 事件按序聚合 token 片段，
	// 写入 metadata.thought。前端 loadSession/fetchMessages 据此恢复思考面板，
	// 否则刷新或切换会话后思考内容永久消失（此前只写 need_approval）。
	if thought := s.collectThought(ctx, taskRunID); thought != "" {
		metadata["thought"] = thought
	}
	_ = s.Store.PutMessage(ctx, store.Message{
		ID: contract.NewID(), SessionID: sessionID, Role: "assistant",
		Content: content, TaskRunID: taskRunID,
		Metadata:  metadata,
		CreatedAt: s.Clock.Now(),
	})
}

// collectThought 按事件顺序聚合本轮任务的思考片段（token 字段优先，兼容历史 text 字段）。
// 只读已落账事件，不额外产生新的事件或副作用；读不到时返回空串（思考面板不显示即不回退）。
// 历史上被脱敏误杀落账的纯 ***REDACTED*** 残片直接丢弃，避免旧脏数据再拼进思考面板。
func (s *Service) collectThought(ctx context.Context, taskRunID string) string {
	if s.Store == nil || taskRunID == "" {
		return ""
	}
	events, err := s.Store.ListEvents(ctx, taskRunID, 0)
	if err != nil {
		return ""
	}
	var b strings.Builder
	for _, e := range events {
		if e.Type != contract.EventThoughtEmitted {
			continue
		}
		token, _ := e.Payload["token"].(string)
		if token == "" {
			token, _ = e.Payload["text"].(string)
		}
		if token == "***REDACTED***" {
			continue
		}
		b.WriteString(token)
	}
	return b.String()
}

// DecideApproval 处理唯一审批协议并在批准后从持久化状态恢复任务。
func (s *Service) DecideApproval(ctx context.Context, d contract.ApprovalDecision) (contract.Approval, luiruntime.RunOutcome, error) {
	approval, err := s.Exec.Approval.Decide(ctx, d)
	if err != nil {
		return approval, luiruntime.RunOutcome{}, err
	}
	if approval.Status != contract.ApprovalApproved && approval.Status != contract.ApprovalResumed {
		return approval, luiruntime.RunOutcome{}, nil
	}
	run, err := s.Store.GetTaskRun(ctx, approval.TaskRunID)
	if err != nil {
		return approval, luiruntime.RunOutcome{}, err
	}
	// 重复提交或任务已终态：直接返回既有结果，禁止重放外部副作用。
	if run.IsTerminal() {
		return approval, luiruntime.RunOutcome{TaskRun: run}, nil
	}
	if !run.CanResume() && run.Status != contract.TaskWaitingApproval {
		return approval, luiruntime.RunOutcome{}, fmt.Errorf("任务当前状态 %q 不接受审批恢复", run.Status)
	}
	// 编排层（Eino 图）优先从检查点恢复：不重复调用 LLM，也不重复副作用。
	if s.Agent != nil {
		outcome, err := s.resumeAgentic(ctx, approval, run)
		return approval, outcome, err
	}
	// H1 修复：确定性路径同样不重建全路由、不提权，按审批单路由收敛。
	accessible := map[string]bool{approval.RouteID: true}
	outcome, err := s.Orchestrator.Run(ctx, luiruntime.RunInput{
		TaskRun: run, Intent: run.Intent,
		Principal: contract.Principal{
			Subject:   firstNonEmpty(run.PrincipalSubject, approval.DecidedBy),
			Kind:      firstNonEmpty(run.PrincipalKind, "user"),
			ProjectID: run.ProjectID,
		},
		AccessibleRouteIDs: accessible,
	})
	return approval, outcome, err
}

// GetTaskRun / ListTaskRuns / TaskEvents / TaskApprovals / TaskAudit 查询入口。
func (s *Service) GetTaskRun(ctx context.Context, id string) (contract.TaskRun, error) {
	return s.Store.GetTaskRun(ctx, id)
}
func (s *Service) ListTaskRuns(ctx context.Context, projectID string) ([]contract.TaskRun, error) {
	return s.Store.ListTaskRuns(ctx, projectID)
}
func (s *Service) TaskEvents(ctx context.Context, taskRunID string, afterSeq int64) ([]contract.TaskEvent, error) {
	return s.Store.ListEvents(ctx, taskRunID, afterSeq)
}
func (s *Service) TaskApprovals(ctx context.Context, taskRunID string) ([]contract.Approval, error) {
	return s.Store.ListApprovals(ctx, taskRunID)
}
func (s *Service) TaskAudit(ctx context.Context, taskRunID string) ([]store.AuditRecord, error) {
	return s.Store.ListAudit(ctx, taskRunID)
}

// StopTask 取消未进入终态的任务。
// 对齐 Python stop_task_run：终态返回原状态 + stream_cancelled=false，不报错。
func (s *Service) StopTask(ctx context.Context, taskRunID string) (contract.TaskRun, error) {
	run, err := s.Store.GetTaskRun(ctx, taskRunID)
	if err != nil {
		return contract.TaskRun{}, err
	}
	if run.IsTerminal() {
		return run, nil
	}
	if err := s.Tasks.Transition(ctx, &run, contract.TaskCancelled, "用户停止"); err != nil {
		return run, err
	}
	return run, nil
}

// StopTaskCancelled 报告本次停止是否真的发生了取消（终态为 false）。
func (s *Service) StopTaskCancelled(run contract.TaskRun) bool {
	return run.Status == contract.TaskCancelled
}

// RoleAccessibleRouteIDs 按角色画像返回可达路由集合。
// 画像持久化在 setting `role_profiles:{projectID}`，结构与 httpserver 的
// projectProfiles 一致：Accessibility 为 profileID -> routeID -> 记录，
// 既支持当前结构化记录，也兼容早期 bool 形态。manager 显式传入 nil 表示
// 「未注入」（管理员全量）；返回非 nil 空映射表示画像存在但无任何可达路由
// （fail-closed 的合法空集），调用方不得再回退到全量。
func (s *Service) RoleAccessibleRouteIDs(ctx context.Context, projectID, profileID string) (map[string]bool, bool) {
	if profileID == "" {
		return nil, false
	}
	setting, err := s.Store.GetSetting(ctx, "role_profiles:"+projectID)
	if err != nil {
		return nil, false
	}
	raw, err := contract.Marshal(setting.Value)
	if err != nil {
		return nil, false
	}
	var stored struct {
		Accessibility map[string]map[string]any `json:"accessibility"`
	}
	if err := contract.Unmarshal(raw, &stored); err != nil {
		return nil, false
	}
	routes, ok := stored.Accessibility[profileID]
	if !ok {
		return map[string]bool{}, true
	}
	out := make(map[string]bool, len(routes))
	for routeID, v := range routes {
		switch x := v.(type) {
		case bool:
			if x {
				out[routeID] = true
			}
		case map[string]any:
			if b, ok := x["accessible"].(bool); ok && b {
				out[routeID] = true
			}
		}
	}
	return out, true
}

// userTargetCredentials 读取登录时按 project:username 缓存的目标系统 token。
// 只读设置项，不回退到项目管理员凭据，保证终端用户身份不串用。
func (s *Service) userTargetCredentials(ctx context.Context, projectID, username string) (token, mode, cookieName string, ok bool) {
	if projectID == "" || username == "" {
		return "", "", "", false
	}
	setting, err := s.Store.GetSetting(ctx, "user_token:"+projectID+":"+username)
	if err != nil {
		return "", "", "", false
	}
	m, ok := setting.Value.(map[string]any)
	if !ok {
		return "", "", "", false
	}
	token, _ = m["token"].(string)
	mode, _ = m["auth_mode"].(string)
	cookieName, _ = m["cookie_name"].(string)
	return token, mode, cookieName, token != "" || mode != "" || cookieName != ""
}

// PutSetting / GetSetting 设置入口；写入前对敏感值做脱敏展示。
func (s *Service) PutSetting(ctx context.Context, key string, value any) error {
	return s.Store.PutSetting(ctx, store.Setting{
		Key: key, Value: value, UpdatedAt: s.Clock.Now(),
	})
}
func (s *Service) GetSetting(ctx context.Context, key string) (store.Setting, error) {
	setting, err := s.Store.GetSetting(ctx, key)
	if err != nil {
		return store.Setting{}, err
	}
	if str, ok := setting.Value.(string); ok && redact.IsSensitiveKey(key) {
		setting.Value = redact.String(str)
	}
	return setting, nil
}
