package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/execution"
	"lui-for-all/backend/internal/llm"
	"lui-for-all/backend/internal/store"
)

// 图节点名。Eino 图是唯一的编排实现，节点名同时用于事件与调试。
const (
	nodeStart    = "seed"
	nodeDirector = "director"
	nodeRulePlan = "rule_plan"
	nodeGate     = "gate"
	nodeTools    = "tools"
	nodeObserve  = "observe"
	nodePickLast = "pick_last"
	nodeFinalize = "finalize"
)

// Runner 用 Eino 图编排完整的 Agentic Loop：
//
//	start → 分支(有可用模型?) → director(ChatModel) / rule_plan(确定性降级)
//	      → 分支(有工具调用?) → gate → tools(ToolsNode) → observe → 回到 director
//	                          ↘ finalize(摘要 + UI Block) → END
//
// 关键机制全部来自 Eino 范式：ChatModel 节点、ToolsNode、GraphBranch 构成循环、
// 本地状态（WithGenLocalState）、检查点（WithCheckPointStore）、
// 中断/恢复（StatefulInterrupt + BatchResumeWithData）与回调（callbacks.Handler）。
// 编排层只产生候选调用；身份、权限、策略、审批、幂等与落账一律由 execution.Facade 决定。
type Runner struct {
	Client        *llm.Client
	Exec          *execution.Facade
	Store         *store.Facade
	Resolver      ModelResolver
	Collector     *StreamCollector
	TokenManager  *TokenManager
	Emit          EmitFunc
	MaxIterations int
	Now           func() time.Time

	cp  *checkPointStore
	seq atomic.Int64
}

// NewRunner 构造 Runner；缺失 LLM 依赖时自动走确定性规则链路（离线可用）。
func NewRunner(client *llm.Client, exec *execution.Facade, repo *store.Facade,
	resolver ModelResolver, emit EmitFunc) *Runner {
	if client == nil {
		client = llm.NewClient()
	}
	return &Runner{
		Client: client, Exec: exec, Store: repo, Resolver: resolver,
		Collector: NewStreamCollector(nil), TokenManager: NewTokenManager(nil),
		Emit: emit, MaxIterations: MaxIterations,
		Now: func() time.Time { return time.Now().UTC() },
		cp:  newCheckPointStore(repo),
	}
}

// runAcc 是本次运行的响应投影累加器。业务事实仍落在 TaskRun/TaskEvent/审计，
// 这里只负责聚合「本次调用要返回什么」，避免每个节点各自修改 Output。
type runAcc struct {
	mu         sync.Mutex
	artifacts  []contract.ExecutionArtifact
	collected  []map[string]any
	pending    []PendingWrite
	decisions  []Decision
	iterations int
	uiBlocks   []contract.UIBlock
	final      string
}

func (a *runAcc) addArtifact(v contract.ExecutionArtifact) {
	if v.ArtifactID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	// 同一 artifact 可能在工具执行与收尾汇总时各出现一次，按 ID 去重，
	// 保证对外返回的是「真实调用次数」而不是投影次数。
	for _, existing := range a.artifacts {
		if existing.ArtifactID == v.ArtifactID {
			return
		}
	}
	a.artifacts = append(a.artifacts, v)
}

func (a *runAcc) addCollected(v map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.collected = append(a.collected, v)
}

func (a *runAcc) setPending(v []PendingWrite) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pending = v
}

func (a *runAcc) setIterations(n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.iterations = n
}

func (a *runAcc) setFinal(summary string, blocks []contract.UIBlock, decisions []Decision, iterations int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.final, a.uiBlocks, a.decisions, a.iterations = summary, blocks, decisions, iterations
}

type accKey struct{}

func withAcc(ctx context.Context, acc *runAcc) context.Context {
	return context.WithValue(ctx, accKey{}, acc)
}

func accFrom(ctx context.Context) *runAcc {
	acc, _ := ctx.Value(accKey{}).(*runAcc)
	return acc
}

// Run 执行一次完整运行；遇到需要人工审批的写操作时挂起并返回 waiting_approval。
func (r *Runner) Run(ctx context.Context, in Input) (Output, error) {
	return r.execute(ctx, in, false)
}

// Resume 从持久化检查点继续被中断的运行。审批结论通过 in.ApprovalDecisions 传入，
// 不重复调用 LLM，也不会重复执行已完成的副作用。
func (r *Runner) Resume(ctx context.Context, in Input) (Output, error) {
	return r.execute(ctx, in, true)
}

func (r *Runner) execute(ctx context.Context, in Input, resume bool) (Output, error) {
	out := Output{Status: "completed", StartedAt: r.now(), Artifacts: []contract.ExecutionArtifact{}}
	defer func() { out.CompletedAt = r.now() }()
	if in.TaskRunID == "" || in.TraceID == "" {
		out.Status = "failed"
		out.Failure = contract.NewFailure(contract.FailureParameter, "缺少 task_run_id/trace_id", nil)
		return out, out.Failure
	}
	ctx = context.WithValue(ctx, runMetaKey{}, RunMeta{
		TaskRunID: in.TaskRunID, SessionID: in.SessionID,
		ProjectID: in.ProjectID, TraceID: in.TraceID,
	})
	ctx = withInput(ctx, in)
	acc := &runAcc{}
	ctx = withAcc(ctx, acc)

	checkpointID := in.CheckpointID
	if checkpointID == "" {
		checkpointID = in.TaskRunID
	}
	base, usable := r.prepareModel(ctx, in)
	if resume {
		// 没有检查点就没有可恢复的图状态：直接拒绝，避免把「恢复」退化成
		// 一次全新的执行而重复产生外部副作用。
		if _, ok, err := r.cp.Get(ctx, checkpointID); err != nil || !ok {
			out.Status = "failed"
			out.Failure = contract.NewFailure(contract.FailurePersistence, "没有可恢复的检查点，禁止重放执行", err)
			return out, out.Failure
		}
	}
	runnable, err := r.compile(ctx, in, base, usable)
	if err != nil {
		out.Status, out.Failure = "failed", contract.NewFailure(contract.FailurePersistence, "编排图构建失败", err)
		return out, out.Failure
	}
	if resume {
		ctx = compose.BatchResumeWithData(ctx, r.resumeData(ctx, in))
	}
	final, err := runnable.Invoke(ctx, r.seedHistory(in),
		compose.WithCheckPointID(checkpointID),
		compose.WithCallbacks(r.callbackHandler()),
	)
	if err != nil {
		if info, ok := compose.ExtractInterruptInfo(err); ok {
			return r.onInterrupt(ctx, in, info, acc, out)
		}
		kind := contract.FailureTransport
		if failure, ok := errors.AsType[*contract.Failure](err); ok {
			kind = failure.Kind
		}
		out.Status = "failed"
		out.Failure = contract.NewFailure(kind, "编排执行失败", err)
		out.Artifacts, out.Iterations = acc.artifacts, acc.iterations
		return out, out.Failure
	}
	if final != nil && acc.final == "" {
		acc.setFinal(final.Content, nil, nil, acc.iterations)
	}
	out.FinalAnswer, out.Summary = acc.final, acc.final
	out.UIBlocks = acc.uiBlocks
	out.Artifacts = acc.artifacts
	out.CollectedEvents = acc.collected
	out.Decisions = acc.decisions
	out.Iterations = acc.iterations
	// 进入终态后清理检查点与中断映射：恢复语义只对未完成任务有效。
	r.cleanUp(ctx, in.TaskRunID, checkpointID)
	return out, nil
}

// onInterrupt 把 Eino 中断信息映射为统一 PendingWrites，并持久化恢复映射。
func (r *Runner) onInterrupt(ctx context.Context, in Input, info *compose.InterruptInfo,
	acc *runAcc, out Output) (Output, error) {
	pending := make([]PendingWrite, 0, len(info.InterruptContexts))
	mapping := map[string]string{}
	for _, ic := range info.InterruptContexts {
		ai, ok := asApprovalInfo(ic.Info)
		if !ok {
			continue
		}
		pending = append(pending, PendingWrite{
			WriteID: ai.WriteID, ApprovalID: ai.ApprovalID, RouteID: ai.RouteID,
			Method: ai.Method, Path: ai.Path, Parameters: ai.Parameters,
			SafetyLevel: ai.SafetyLevel, InterruptID: ic.ID,
		})
		mapping[ic.ID] = ai.ApprovalID
	}
	writeIDs := make([]string, 0, len(pending))
	for _, p := range pending {
		writeIDs = append(writeIDs, p.WriteID)
	}
	batch := BatchID(writeIDs)
	items := make([]PendingWrite, len(pending))
	copy(items, pending)
	for i := range items {
		items[i].BatchID = batch
	}
	for i := range pending {
		pending[i].BatchID = batch
	}
	for i := range pending {
		r.emit(ctx, contract.EventWriteApprovalRequired, map[string]any{
			"batch_id": pending[i].BatchID, "write_id": pending[i].WriteID,
			"route_id": pending[i].RouteID, "method": pending[i].Method,
			"path": pending[i].Path, "parameters": pending[i].Parameters,
			"safety_level": pending[i].SafetyLevel,
			"items":        items, "session_id": in.SessionID, "task_run_id": in.TaskRunID,
		})
	}
	r.emit(ctx, contract.EventApprovalPending, map[string]any{
		"session_id": in.SessionID, "task_run_id": in.TaskRunID, "batch_id": batch,
	})
	if len(mapping) > 0 {
		if err := r.cp.saveInterruptMap(ctx, in.TaskRunID, mapping); err != nil {
			out.Status, out.Failure = "failed", contract.NewFailure(contract.FailurePersistence, "保存中断映射失败", err)
			return out, out.Failure
		}
	}
	acc.setPending(pending)
	out.Status, out.PendingWrites = "waiting_approval", pending
	out.Artifacts, out.Iterations = acc.artifacts, acc.iterations
	return out, nil
}

// resumeData 计算每个中断点的恢复数据：已批准 → 继续执行，其余 → 拒绝并反馈给模型。
func (r *Runner) resumeData(ctx context.Context, in Input) map[string]any {
	mapping := r.cp.loadInterruptMap(ctx, in.TaskRunID)
	data := make(map[string]any, len(mapping))
	for interruptID, approvalID := range mapping {
		approved, decided := in.ApprovalDecisions[approvalID]
		if !decided {
			approved = true // 未显式给出结论时以审批单落账状态为准（门面会二次校验）
		}
		data[interruptID] = &approvalDecision{Approved: approved}
	}
	return data
}

func (r *Runner) cleanUp(ctx context.Context, taskRunID, checkpointID string) {
	_ = r.cp.Delete(ctx, checkpointID)
	r.cp.dropInterruptMap(ctx, taskRunID)
}

// resolve 解析用途槽位：编排专用槽位未配置时退回主槽位，
// 避免「只配了 main 却静默降级到规则链路」这种不可见的功能缩水。
func (r *Runner) resolve(ctx context.Context, keys ...string) (llm.ChatRequest, bool) {
	if r.Client == nil || r.Resolver == nil {
		return llm.ChatRequest{}, false
	}
	for _, key := range keys {
		base, err := r.Resolver(ctx, key)
		if err == nil && base.BaseURL != "" && base.APIKey != "" && base.Model != "" {
			return base, true
		}
	}
	return llm.ChatRequest{}, false
}

// prepareModel 解析用途槽位；未配置可用模型时返回 usable=false，走确定性规则链路。
func (r *Runner) prepareModel(ctx context.Context, in Input) (llm.ChatRequest, bool) {
	base, ok := r.resolve(ctx, llm.DirectorUsageKey, llm.DefaultUsageKey)
	if !ok {
		return llm.ChatRequest{}, false
	}
	base.UserID = in.Principal.Subject
	base.AgentName = "agentic_loop"
	base.ContextKey = in.TaskRunID
	return base, true
}

// seedHistory 构造图输入：系统提示（工具范式）+ 会话历史 + 当前用户消息。
func (r *Runner) seedHistory(in Input) []*schema.Message {
	out := make([]*schema.Message, 0, len(in.ChatHistory)+2)
	out = append(out, &schema.Message{
		Role:    schema.System,
		Content: fmt.Sprintf(toolCallingSystemPrompt, r.maxIterations(), capabilityHint(in.Graph, in.AccessibleRouteIDs)),
	})
	for _, m := range in.ChatHistory {
		role := schema.RoleType(m.Role)
		if role != schema.User && role != schema.Assistant {
			continue
		}
		if strings.TrimSpace(m.Content) == "" {
			continue
		}
		out = append(out, &schema.Message{Role: role, Content: m.Content})
	}
	out = append(out, &schema.Message{Role: schema.User, Content: in.UserMessage})
	return out
}

func (r *Runner) maxIterations() int {
	if r.MaxIterations > 0 {
		return r.MaxIterations
	}
	return MaxIterations
}

// capabilityHint 生成业务上下文摘要。动作空间已由工具 schema 完整表达，
// 这里只给模型「系统规模与领域」感知，避免重复塞入上百条路由描述。
func capabilityHint(g contract.GraphArtifact, allowed map[string]bool) string {
	domains := map[string]int{}
	writes, reads, total := 0, 0, 0
	for _, c := range g.CapabilityGraph.Capabilities {
		if allowed != nil && !allowed[c.RouteID] {
			continue
		}
		if isLoginRoute(c.RouteID) {
			continue
		}
		total++
		domains[defaultString(c.Domain, "unknown")]++
		if contract.IsWrite(c.Safety) {
			writes++
		} else {
			reads++
		}
	}
	if total == 0 {
		return "（当前项目尚未发布可用能力）"
	}
	names := make([]string, 0, len(domains))
	for d := range domains {
		names = append(names, d)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, d := range names {
		parts = append(parts, fmt.Sprintf("%s(%d)", d, domains[d]))
	}
	return fmt.Sprintf("系统共 %d 个可用能力（只读 %d / 写入 %d），领域分布：%s",
		total, reads, writes, strings.Join(parts, "、"))
}

// compile 构建并编译 Eino 图。每次运行按当前契约与可达集重新构建，
// 保证工具集与已发布版本严格一致（不允许跨版本复用工具）。
func (r *Runner) compile(ctx context.Context, in Input, base llm.ChatRequest, usable bool) (compose.Runnable[[]*schema.Message, *schema.Message], error) {
	gc := &graphCtx{runner: r, names: map[string]string{}, routes: map[string]contract.RouteInfo{}}
	tools, err := gc.buildTools(in)
	if err != nil {
		return nil, err
	}
	hasTools := len(tools) > 0

	graph := compose.NewGraph[[]*schema.Message, *schema.Message](
		compose.WithGenLocalState(func(context.Context) *runState {
			s := newRunState()
			s.LLMUsable = usable
			return s
		}),
	)
	if err := graph.AddLambdaNode(nodeStart, compose.InvokableLambda(gc.start)); err != nil {
		return nil, err
	}
	if err := graph.AddLambdaNode(nodeFinalize, compose.InvokableLambda(gc.finalize)); err != nil {
		return nil, err
	}
	if err := graph.AddLambdaNode(nodeRulePlan, compose.InvokableLambda(gc.rulePlan)); err != nil {
		return nil, err
	}
	if hasTools {
		if err := graph.AddLambdaNode(nodeGate, compose.InvokableLambda(gc.gate)); err != nil {
			return nil, err
		}
		if err := graph.AddLambdaNode(nodeObserve, compose.InvokableLambda(gc.observe)); err != nil {
			return nil, err
		}
		if err := graph.AddLambdaNode(nodePickLast, compose.InvokableLambda(pickLast)); err != nil {
			return nil, err
		}
		node, err := compose.NewToolNode(ctx, &compose.ToolsNodeConfig{
			Tools: tools,
			UnknownToolsHandler: func(_ context.Context, name, _ string) (string, error) {
				return fmt.Sprintf(`{"ok":false,"detail":"未知能力 %q：只能调用工具清单中的能力"}`, name), nil
			},
		})
		if err != nil {
			return nil, err
		}
		if err := graph.AddToolsNode(nodeTools, node); err != nil {
			return nil, err
		}
	}
	if usable {
		model, err := gc.model(base)
		if err != nil {
			return nil, err
		}
		if err := graph.AddChatModelNode(nodeDirector, model); err != nil {
			return nil, err
		}
	}

	if err := graph.AddEdge(compose.START, nodeStart); err != nil {
		return nil, err
	}
	// 分支一：有可用模型走 ChatModel 节点，否则走确定性规则降级。
	planEnds := map[string]bool{nodeRulePlan: true}
	if usable {
		planEnds[nodeDirector] = true
	}
	if err := graph.AddBranch(nodeStart, compose.NewGraphBranch(gc.planBranch(usable), planEnds)); err != nil {
		return nil, err
	}
	// 分支二：有工具调用 → 审批/执行；否则直接收尾。
	routeEnds := map[string]bool{nodeFinalize: true}
	if hasTools {
		routeEnds[nodeGate] = true
	}
	if usable {
		if err := graph.AddBranch(nodeDirector, compose.NewGraphBranch(gc.routeBranch(hasTools), routeEnds)); err != nil {
			return nil, err
		}
	}
	if err := graph.AddBranch(nodeRulePlan, compose.NewGraphBranch(gc.routeBranch(hasTools), routeEnds)); err != nil {
		return nil, err
	}
	if hasTools {
		if err := graph.AddEdge(nodeGate, nodeTools); err != nil {
			return nil, err
		}
		if err := graph.AddEdge(nodeTools, nodeObserve); err != nil {
			return nil, err
		}
		loopEnds := map[string]bool{nodePickLast: true}
		if usable {
			loopEnds[nodeDirector] = true
		}
		if err := graph.AddBranch(nodeObserve, compose.NewGraphBranch(gc.loopBranch(usable), loopEnds)); err != nil {
			return nil, err
		}
		if err := graph.AddEdge(nodePickLast, nodeFinalize); err != nil {
			return nil, err
		}
	}
	if err := graph.AddEdge(nodeFinalize, compose.END); err != nil {
		return nil, err
	}
	return graph.Compile(ctx,
		compose.WithGraphName("lui-agentic"),
		compose.WithMaxRunSteps(r.maxIterations()*6+16),
		compose.WithCheckPointStore(r.cp),
	)
}

// graphCtx 承载一次图构建所需的工具映射与依赖。
type graphCtx struct {
	runner *Runner
	tools  []tool.BaseTool
	names  map[string]string // route_id → 工具名
	routes map[string]contract.RouteInfo
}

func (g *graphCtx) model(base llm.ChatRequest) (*chatModel, error) {
	infos := make([]*schema.ToolInfo, 0, len(g.tools))
	for _, t := range g.tools {
		info, err := t.Info(context.Background())
		if err != nil {
			return nil, err
		}
		infos = append(infos, info)
	}
	return &chatModel{
		client: g.runner.Client, base: base, tools: infos,
		emit:      g.runner.emit,
		onFailure: g.onModelFailure,
	}, nil
}

// onModelFailure 是模型不可用时的确定性降级：由模型适配层返回规则决策，
// 保证离线、配额耗尽、上游 5xx 等场景仍能完成只读任务（与原版行为一致）。
func (g *graphCtx) onModelFailure(ctx context.Context, hist []*schema.Message) (*schema.Message, error) {
	_ = compose.ProcessState(ctx, func(_ context.Context, s *runState) error {
		s.LLMUsable = false
		return nil
	})
	in, ok := inputFrom(ctx)
	if !ok {
		return &schema.Message{Role: schema.Assistant, Content: "已根据可用信息完成处理。"}, nil
	}
	for _, m := range hist {
		if m.Role == schema.Tool {
			return &schema.Message{Role: schema.Assistant, Content: "已根据可用信息完成处理。"}, nil
		}
	}
	decision := ruleDecision(in)
	if len(decision.Calls) == 0 {
		return &schema.Message{Role: schema.Assistant, Content: decision.FinalAnswer}, nil
	}
	msg := &schema.Message{Role: schema.Assistant, Content: decision.Reasoning}
	for i, call := range decision.Calls {
		name, ok := g.names[call.RouteID]
		if !ok {
			continue
		}
		args := "{}"
		if raw, err := contract.Marshal(call.Parameters); err == nil {
			args = string(raw)
		}
		msg.ToolCalls = append(msg.ToolCalls, schema.ToolCall{
			ID: fmt.Sprintf("fallback_%d", i), Type: "function",
			Function: schema.FunctionCall{Name: name, Arguments: args},
		})
	}
	if len(msg.ToolCalls) == 0 {
		return &schema.Message{Role: schema.Assistant, Content: decision.FinalAnswer}, nil
	}
	return msg, nil
}

// buildTools 依据已发布契约构造工具集；登录类与不可达路由一律不注册（fail-closed）。
func (g *graphCtx) buildTools(in Input) ([]tool.BaseTool, error) {
	used := map[string]bool{}
	caps := make([]contract.Capability, 0, len(in.Graph.CapabilityGraph.Capabilities))
	for _, c := range in.Graph.CapabilityGraph.Capabilities {
		if in.AccessibleRouteIDs != nil && !in.AccessibleRouteIDs[c.RouteID] {
			continue
		}
		if isLoginRoute(c.RouteID) {
			continue
		}
		route, ok := in.Graph.RouteMap.Find(c.RouteID)
		if !ok {
			continue
		}
		caps = append(caps, c)
		g.routes[c.RouteID] = route
	}
	sort.Slice(caps, func(i, j int) bool { return caps[i].RouteID < caps[j].RouteID })
	tools := make([]tool.BaseTool, 0, len(caps))
	for _, c := range caps {
		route := g.routes[c.RouteID]
		name := uniqueToolName(toolName(c.RouteID), used)
		ct, err := newCapabilityTool(g.runner, c, route, name)
		if err != nil {
			return nil, err
		}
		g.names[c.RouteID] = name
		tools = append(tools, ct)
	}
	g.tools = tools
	return tools, nil
}

func (g *graphCtx) routeOf(name string) string {
	for routeID, toolName := range g.names {
		if toolName == name {
			return routeID
		}
	}
	return ""
}

// ---------------------------------------------------------------- 分支条件

func (g *graphCtx) planBranch(usable bool) compose.GraphBranchCondition[[]*schema.Message] {
	return func(context.Context, []*schema.Message) (string, error) {
		if usable {
			return nodeDirector, nil
		}
		return nodeRulePlan, nil
	}
}

func (g *graphCtx) routeBranch(hasTools bool) compose.GraphBranchCondition[*schema.Message] {
	return func(ctx context.Context, msg *schema.Message) (string, error) {
		if !hasTools || msg == nil || len(msg.ToolCalls) == 0 {
			return nodeFinalize, nil
		}
		maxed := false
		if err := compose.ProcessState(ctx, func(_ context.Context, s *runState) error {
			maxed = s.Iteration >= g.runner.maxIterations()
			return nil
		}); err != nil {
			return "", err
		}
		if maxed {
			return nodeFinalize, nil
		}
		return nodeGate, nil
	}
}

func (g *graphCtx) loopBranch(usable bool) compose.GraphBranchCondition[[]*schema.Message] {
	return func(ctx context.Context, _ []*schema.Message) (string, error) {
		canLoop := usable
		maxed := false
		if err := compose.ProcessState(ctx, func(_ context.Context, s *runState) error {
			canLoop = canLoop && s.LLMUsable
			maxed = s.Iteration >= g.runner.maxIterations()
			return nil
		}); err != nil {
			return "", err
		}
		if !canLoop || maxed {
			return nodePickLast, nil
		}
		return nodeDirector, nil
	}
}

// ---------------------------------------------------------------- 节点实现

// start 把图输入写入本地状态，作为唯一的历史来源。
func (g *graphCtx) start(ctx context.Context, hist []*schema.Message) ([]*schema.Message, error) {
	if err := compose.ProcessState(ctx, func(_ context.Context, s *runState) error {
		s.History = hist
		return nil
	}); err != nil {
		return nil, err
	}
	return hist, nil
}

// gate 记录本轮决策与迭代计数，并发出可观测事件。
func (g *graphCtx) gate(ctx context.Context, msg *schema.Message) (*schema.Message, error) {
	iteration := 0
	decision := Decision{Action: "call", Reasoning: msg.ReasoningContent}
	for _, call := range msg.ToolCalls {
		routeID := g.routeOf(call.Function.Name)
		params := map[string]any{}
		if strings.TrimSpace(call.Function.Arguments) != "" {
			_ = contract.Unmarshal([]byte(call.Function.Arguments), &params)
		}
		decision.Calls = append(decision.Calls, Call{RouteID: routeID, Parameters: params})
	}
	if err := compose.ProcessState(ctx, func(_ context.Context, s *runState) error {
		s.Iteration++
		iteration = s.Iteration
		s.History = append(s.History, msg)
		s.addDecision(decision)
		return nil
	}); err != nil {
		return nil, err
	}
	if acc := accFrom(ctx); acc != nil {
		acc.setIterations(iteration)
	}
	g.runner.emit(ctx, contract.EventAgenticIteration, map[string]any{
		"iteration": iteration, "action": "call", "calls": len(msg.ToolCalls),
	})
	// 思考内容已在模型 Stream 层逐片段实时发出（token 字段）；此处不再整段回放，
	// 避免同一段思考被重复拼接两遍。字段名与 API_REFERENCE 一致：token。
	if strings.TrimSpace(msg.ReasoningContent) != "" && len(msg.ToolCalls) == 0 {
		// 无工具调用的直答轮次若上游未走流式（Generate 路径），用聚合后的单帧回退，
		// 保证思考面板仍有内容；流式路径已逐片发出则跳过避免重复。
		g.runner.emit(ctx, contract.EventThoughtEmitted, map[string]any{
			"token": truncate(msg.ReasoningContent, 500),
		})
	}
	return msg, nil
}

// observe 把工具结果追加进历史，并返回完整历史给下一轮。
func (g *graphCtx) observe(ctx context.Context, results []*schema.Message) ([]*schema.Message, error) {
	var hist []*schema.Message
	if err := compose.ProcessState(ctx, func(_ context.Context, s *runState) error {
		s.History = append(s.History, results...)
		hist = s.History
		return nil
	}); err != nil {
		return nil, err
	}
	return hist, nil
}

// pickLast 取历史最后一条消息，用于「不再继续工具调用」时进入收尾。
func pickLast(_ context.Context, hist []*schema.Message) (*schema.Message, error) {
	if len(hist) == 0 {
		return &schema.Message{Role: schema.Assistant}, nil
	}
	return hist[len(hist)-1], nil
}

// rulePlan 是无可用模型时的确定性降级：挑一个只读能力执行一次后收尾。
func (g *graphCtx) rulePlan(ctx context.Context, hist []*schema.Message) (*schema.Message, error) {
	in, ok := inputFrom(ctx)
	if !ok {
		return nil, errors.New("缺少运行上下文")
	}
	for _, m := range hist {
		if m.Role == schema.Tool {
			return &schema.Message{Role: schema.Assistant, Content: "已根据可用信息完成处理。"}, nil
		}
	}
	decision := ruleDecision(in)
	if len(decision.Calls) == 0 {
		return &schema.Message{Role: schema.Assistant, Content: decision.FinalAnswer}, nil
	}
	msg := &schema.Message{Role: schema.Assistant, Content: decision.Reasoning}
	for i, call := range decision.Calls {
		name, ok := g.names[call.RouteID]
		if !ok {
			continue
		}
		args := "{}"
		if raw, err := contract.Marshal(call.Parameters); err == nil {
			args = string(raw)
		}
		msg.ToolCalls = append(msg.ToolCalls, schema.ToolCall{
			ID: fmt.Sprintf("rule_%d", i), Type: "function",
			Function: schema.FunctionCall{Name: name, Arguments: args},
		})
	}
	if len(msg.ToolCalls) == 0 {
		return &schema.Message{Role: schema.Assistant, Content: decision.FinalAnswer}, nil
	}
	return msg, nil
}

// finalize 生成最终答复与 UI Block：摘要优先用 LLM，失败时退回确定性规则摘要。
func (g *graphCtx) finalize(ctx context.Context, msg *schema.Message) (*schema.Message, error) {
	in, _ := inputFrom(ctx)
	var (
		artifacts []contract.ExecutionArtifact
		collected []map[string]any
		pending   []PendingWrite
		decisions []Decision
		iteration int
		llmUsable bool
	)
	if err := compose.ProcessState(ctx, func(_ context.Context, s *runState) error {
		artifacts, collected, pending = s.artifacts(), s.collected(), s.pending()
		decisions, iteration, llmUsable = s.decisions(), s.Iteration, s.LLMUsable
		return nil
	}); err != nil {
		return nil, err
	}
	base := llm.ChatRequest{}
	if llmUsable {
		if resolved, ok := g.runner.resolve(ctx, llm.DirectorUsageKey, llm.DefaultUsageKey); ok {
			base = resolved
		}
	}
	modelText := ""
	if msg != nil && msg.Role == schema.Assistant {
		modelText = strings.TrimSpace(msg.Content)
	}
	summary, _ := Summarize(ctx, g.runner.Client, base, in.UserMessage, in.ResponseLanguage, artifacts, collected)
	summary = strings.TrimSpace(summary)
	// 最终答复只保留一份：优先模型直答（已完整回答用户的问题时不要再拼一份由事实
	// 生成的摘要，否则会出现「同一句话重复两遍、第二段答的是别的问题」的观感）。
	// 仅当有真实工具执行（artifacts 非空）且模型直答未提及执行结果时，才以摘要收尾；
	// 无工具执行的闲聊/直答场景直接用模型原文，不再二次生成。
	if modelText != "" {
		if len(artifacts) > 0 && !strings.Contains(modelText, summary) && summary != "" && summary != modelText {
			// 模型已给出最终答复时以模型原文为准；摘要只用于模型无答复时的回退。
			summary = modelText
		} else {
			summary = modelText
		}
	}
	if summary == "" {
		summary = RuleSummary(in.UserMessage, artifacts, collected)
	}
	blocks := GenerateUIBlocks(summary, artifacts, pending, g.runner.now())
	for idx, b := range blocks {
		// block_data 必须是前端扁平形状 {block_type, id, title, ...顶层字段}；
		// 直接传 UIBlock 结构体值会走其 MarshalJSON（已实现扁平化）固化同样的形状，
		// 这里显式序列化为 map 以免事件落账时再次嵌套。
		g.runner.emit(ctx, contract.EventUIBlockEmitted, map[string]any{
			"session_id": in.SessionID, "task_run_id": in.TaskRunID,
			"block_index": idx, "block_type": string(b.Type), "block_data": contract.SerializeBlock(b), "id": b.ID,
		})
	}
	g.runner.emit(ctx, contract.EventTaskProgress, map[string]any{
		"session_id": in.SessionID, "task_run_id": in.TaskRunID,
		"node_name": "finalize", "phase": "done", "progress": 1.0,
	})
	// 不再在此整段重发 token: summary——流式路径下正文已逐片发出（model.go emitChunk），
	// 此处再发整段会让前端把同一句正文拼接两遍。非流式兜底路径已在 emitAggregated
	// 发出单帧；直答/规则路径无流式分片时由 task_completed.summary 回填正文即可。
	g.runner.emit(ctx, contract.EventTaskCompleted, map[string]any{
		"session_id": in.SessionID, "task_run_id": in.TaskRunID, "summary": summary,
	})

	decisions = append(decisions, Decision{Action: "finish", FinalAnswer: summary})
	if err := compose.ProcessState(ctx, func(_ context.Context, s *runState) error {
		s.FinalText = summary
		s.setUIBlocks(blocks)
		s.addDecision(Decision{Action: "finish"})
		return nil
	}); err != nil {
		return nil, err
	}
	if acc := accFrom(ctx); acc != nil {
		for _, a := range artifacts {
			acc.addArtifact(a)
		}
		for _, c := range collected {
			acc.addCollected(c)
		}
		acc.setFinal(summary, blocks, decisions, iteration)
	}
	return &schema.Message{Role: schema.Assistant, Content: summary}, nil
}

// ruleDecision 是无 LLM 时的确定性降级：从能力清单里挑一个只读能力执行一次。
// 复用原实现的评分规则，保证离线行为与历史版本一致。
func ruleDecision(in Input) Decision {
	keywords := strings.Fields(strings.ToLower(in.UserMessage))
	bestID, bestScore := "", 0
	for _, c := range in.Graph.CapabilityGraph.Capabilities {
		if in.AccessibleRouteIDs != nil && !in.AccessibleRouteIDs[c.RouteID] {
			continue
		}
		if isLoginRoute(c.RouteID) || contract.IsWrite(c.Safety) {
			continue
		}
		score := 0
		text := strings.ToLower(c.RouteID + " " + c.Name + " " + c.Description)
		for _, k := range keywords {
			if len(k) > 1 && strings.Contains(text, k) {
				score++
			}
		}
		if score > bestScore {
			bestID, bestScore = c.RouteID, score
		}
	}
	if bestID == "" {
		for _, c := range in.Graph.CapabilityGraph.Capabilities {
			if in.AccessibleRouteIDs != nil && !in.AccessibleRouteIDs[c.RouteID] {
				continue
			}
			if !isLoginRoute(c.RouteID) && !contract.IsWrite(c.Safety) {
				bestID = c.RouteID
				break
			}
		}
	}
	if bestID == "" {
		return Decision{Action: "finish", FinalAnswer: "当前没有可用的只读能力，请先完成项目发现。"}
	}
	return Decision{Action: "call", Reasoning: "规则降级：选择最匹配的只读能力",
		Calls: []Call{{RouteID: bestID, Parameters: map[string]any{}}}}
}

// ---------------------------------------------------------------- 事件与工具函数

func (r *Runner) emit(ctx context.Context, typ contract.EventType, payload map[string]any) {
	if r.Emit == nil {
		return
	}
	seq := r.seq.Add(1)
	enriched := make(map[string]any, len(payload)+1)
	maps.Copy(enriched, payload)
	enriched["_emit_seq"] = seq
	r.Emit(ctx, typ, enriched)
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now().UTC()
}

// asApprovalInfo 兼容值/指针两种承载方式。
func asApprovalInfo(v any) (approvalInfo, bool) {
	switch typed := v.(type) {
	case approvalInfo:
		return typed, true
	case *approvalInfo:
		if typed != nil {
			return *typed, true
		}
	}
	return approvalInfo{}, false
}

func encodeInterruptMap(mapping map[string]string) ([]byte, error) {
	if len(mapping) == 0 {
		return nil, nil
	}
	return contract.Marshal(mapping)
}

func decodeInterruptMap(raw []byte) map[string]string {
	out := map[string]string{}
	if len(raw) == 0 {
		return out
	}
	_ = contract.Unmarshal(raw, &out)
	return out
}
