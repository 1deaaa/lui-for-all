// Package mcp 实现 Streamable HTTP 的 JSON-RPC 入口、5 个工具与 SSE 通知通道。
// 所有工具都复用同一个 AppService，禁止自建落账或另起审批语义（AGENTS.md 2.4）。
package mcp

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"lui-for-all/backend/internal/app"
	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/contract"
)

// Server 是 MCP 子应用。
type Server struct {
	App   *app.Service
	Token string
	// TokenFn 非空时优先从它取当前 token。管理台通过 /api/settings 改 MCP token
	// 后无需重启即可生效；静态 Token 仍供命令行工具与测试直接构造使用。
	TokenFn func() string
	Clock   clock.Clock
	Logger  *slog.Logger

	// HeartbeatInterval 控制 /mcp/sse 心跳帧间隔；零值使用 15 秒。
	HeartbeatInterval time.Duration
	// LLMAvailability 由生产装配注入，返回内部 AI 链路是否可用与不可用原因；
	// 未注入时按 App 已装配的编排链路判定。
	LLMAvailability func(ctx context.Context) (bool, string)
	// SafetyDefaultActionFn 覆盖全局安全动作的读取来源；未注入时读取
	// WAL 的 global 设置项。
	SafetyDefaultActionFn func(ctx context.Context) (string, error)

	sessions    *sessionRegistry
	sessionOnce sync.Once
}

func (s *Server) currentToken() string {
	if s.TokenFn != nil {
		return s.TokenFn()
	}
	return s.Token
}

// now 统一时间源，保证会话时间戳在测试中使用注入的假时钟。
func (s *Server) now() time.Time {
	if s.Clock != nil {
		return s.Clock.Now()
	}
	return time.Now().UTC()
}

type rpcRequest struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      any            `json:"id"`
	Method  string         `json:"method"`
	Params  map[string]any `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      any       `json:"id"`
	Result  any       `json:"result,omitempty"`
	Error   *rpcError `json:"error,omitempty"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError"`
}

// mcpInstructions 与 Python 原版 FastMCP(name="LUI-for-All", instructions=...)
// 完全一致，initialize 时下发给外部 Agent。
const mcpInstructions = "你正在连接到 LUI-for-All —— 一个自然语言接口层，让你通过对话与已导入的业务系统交互。\n\n" +
	"推荐工作流：\n" +
	"1. 调用 list_projects 获取可用的 project_id（通常只需调用一次）\n" +
	"   - 若返回空列表，提示用户先导入项目，不要重复调用\n" +
	"2. 调用 get_project_capabilities 查看项目能做什么\n" +
	"   - 默认返回轻量列表（capability_id、名称、摘要），帮助快速浏览\n" +
	"   - 需要详细信息时，传入 capability_ids 批量查询（领域、安全等级、意图示例等）\n" +
	"   - 可按 domain / safety_level / keyword 过滤\n" +
	"3. 调用 chat 发送自然语言指令\n" +
	"   - 内部 AI 会自动理解意图、选择接口、执行调用并汇总结果\n" +
	"   - 你无法直接调用底层路由，chat 是唯一的执行通道\n" +
	"4. 多轮对话：将 chat 返回的 session_id 传入下次调用以保持上下文\n" +
	"5. get_task_run_result 可查询历史任务详情，get_session_history 可回看对话记录\n\n" +
	"安全提示：\n" +
	"- safety_level=hard_write 或 critical 的操作在 MCP 模式下可能被跳过，需通过内置聊天界面审批\n" +
	"- 若 chat 返回错误，请检查错误信息中的排查建议并转达给用户"

// stringProperty 构造带描述的 string / null 属性声明。
func stringProperty(desc string) map[string]any {
	return map[string]any{"type": []string{"string", "null"}, "description": desc}
}

// stringArrayProperty 构造字符串数组 / null 属性声明。
func stringArrayProperty(desc string) map[string]any {
	return map[string]any{
		"type":        []string{"array", "null"},
		"items":       map[string]any{"type": "string"},
		"description": desc,
	}
}

// integerProperty 构造带范围与默认值的整数属性声明。
func integerProperty(desc string, def, min, max int) map[string]any {
	return map[string]any{
		"type": "integer", "description": desc,
		"default": def, "minimum": min, "maximum": max,
	}
}

// booleanProperty 构造带默认值的布尔属性声明。
func booleanProperty(desc string, def bool) map[string]any {
	return map[string]any{"type": "boolean", "description": desc, "default": def}
}

// Tools 返回 5 个工具的完整声明，供 tools/list 与契约测试共用。
// inputSchema 字段与 Python 原版经 FastMCP/Pydantic 生成的模式逐项对齐。
func Tools() []map[string]any {
	return []map[string]any{
		{
			"name": "list_projects",
			"description": "列出所有已导入的项目，返回项目 ID、名称、描述、发现状态和能力数量。" +
				"在调用 chat 前通常只需调用一次此工具获取有效的 project_id。" +
				"若返回空列表，应提示用户先导入项目，不要重复调用本工具。",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
			"annotations": map[string]any{"readOnlyHint": true, "openWorldHint": false},
		},
		{
			"name": "get_project_capabilities",
			"description": "获取指定项目的能力清单。默认返回轻量列表（ID、名称、摘要），" +
				"传入 capability_ids 可批量查询指定能力的详细信息（领域、安全等级、意图示例、参数提示等）。" +
				"可按 domain / safety_level / keyword 过滤，并用 limit 限制条数。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"project_id":     map[string]any{"type": "string", "description": "目标项目 ID"},
					"capability_ids": stringArrayProperty("可选，批量查询指定能力的详细信息，传入 capability_id 列表"),
					"domain":         stringProperty("可选，按业务领域过滤：auth/customer/finance/inventory/content/analytics/operations/system/unknown"),
					"safety_level":   stringProperty("可选，按安全等级过滤：readonly_safe/readonly_sensitive/soft_write/hard_write/critical"),
					"keyword":        stringProperty("可选，按能力名称或功能摘要模糊匹配"),
					"limit":          integerProperty("最多返回条数", 200, 1, 500),
				},
				"required": []string{"project_id"},
			},
			"annotations": map[string]any{"readOnlyHint": true, "openWorldHint": false},
		},
		{
			"name": "get_task_run_result",
			"description": "按 task_run_id 查询任务执行结果与状态。返回任务状态、AI 汇总文本、执行产物等。" +
				"task_run_id 由 chat 工具返回。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_run_id":       map[string]any{"type": "string", "description": "任务 ID（由 chat 工具返回）"},
					"include_artifacts": booleanProperty("是否返回 execution_artifacts", true),
					"artifact_limit":    integerProperty("产物返回上限", 100, 1, 500),
				},
				"required": []string{"task_run_id"},
			},
			"annotations": map[string]any{"readOnlyHint": true, "openWorldHint": false},
		},
		{
			"name":        "get_session_history",
			"description": "获取指定会话的对话历史，用于回看之前的交互记录。session_id 由 chat 工具返回。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"session_id": map[string]any{"type": "string", "description": "会话 ID（由 chat 工具返回）"},
					"limit":      integerProperty("最多返回的消息条数", 20, 1, 100),
				},
				"required": []string{"session_id"},
			},
			"annotations": map[string]any{"readOnlyHint": true},
		},
		{
			"name": "chat",
			"description": "向指定项目发送自然语言消息，由项目内的管理 AI 执行：\n" +
				"1. 理解你的意图\n" +
				"2. 从能力图谱中选择合适的接口\n" +
				"3. 执行一个或多个 HTTP 调用（多轮 ReAct 循环）\n" +
				"4. 汇总结果并以自然语言回复\n\n" +
				"这是唯一的执行通道，你无法直接调用底层路由。\n" +
				"支持多轮对话：传入相同的 session_id 可保持上下文，不传则自动创建新会话。",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"project_id": map[string]any{"type": "string", "description": "目标项目 ID（从 list_projects 获取）"},
					"message":    map[string]any{"type": "string", "description": "自然语言消息，描述你想做的事情"},
					"session_id": stringProperty("可选，已有会话 ID，用于保持多轮对话上下文"),
					"locale":     stringProperty("可选，响应语言（zh-CN/en-US/ja-JP）"),
				},
				"required": []string{"project_id", "message"},
			},
		},
	}
}

// ServeHTTP 处理 GET /mcp/sse 与 POST JSON-RPC；未配置 token 时拒绝所有调用。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sse") {
		s.serveSSE(w, r)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "仅支持 POST", http.StatusMethodNotAllowed)
		return
	}
	token := s.currentToken()
	if token == "" {
		writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: nil, Error: &rpcError{Code: -32001, Message: "MCP token 未配置"}})
		return
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.EqualFold(auth, "Bearer "+token) {
		writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: nil, Error: &rpcError{Code: -32001, Message: "MCP token 无效"}})
		return
	}
	var req rpcRequest
	if err := decode(r, &req); err != nil {
		writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: nil, Error: &rpcError{Code: -32700, Message: "JSON 解析失败: " + err.Error()}})
		return
	}
	if req.ID == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	// Mcp-Session-Id：生成、校验、复用；伪造或过期会话明确拒绝。
	sess, err := s.resolveSession(r)
	if err != nil {
		writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32000, Message: err.Error()}})
		return
	}
	w.Header().Set("Mcp-Session-Id", sess.ID)
	result, err := s.dispatch(r.Context(), sess.ID, req)
	if err != nil {
		writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32603, Message: err.Error()}})
		return
	}
	writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result})
}

func (s *Server) dispatch(ctx context.Context, sessionID string, req rpcRequest) (any, error) {
	switch req.Method {
	case "initialize":
		return map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities": map[string]any{
				"tools":   map[string]any{"listChanged": false},
				"logging": map[string]any{},
			},
			"serverInfo":   map[string]any{"name": "lui-for-all-go", "version": "1.0.0"},
			"instructions": mcpInstructions,
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": Tools()}, nil
	case "tools/call":
		name, _ := req.Params["name"].(string)
		args, _ := req.Params["arguments"].(map[string]any)
		if args == nil {
			args = map[string]any{}
		}
		return s.callTool(ctx, sessionID, name, args)
	default:
		return nil, fmt.Errorf("未知方法 %q", req.Method)
	}
}

func (s *Server) callTool(ctx context.Context, sessionID, name string, args map[string]any) (toolResult, error) {
	var data any
	var err error
	switch name {
	case "list_projects":
		data, err = s.toolListProjects(ctx)
	case "get_project_capabilities":
		data, err = s.toolGetProjectCapabilities(ctx, args)
	case "get_task_run_result":
		data, err = s.toolGetTaskRunResult(ctx, args)
	case "get_session_history":
		data, err = s.toolGetSessionHistory(ctx, args)
	case "chat":
		data, err = s.toolChat(ctx, sessionID, args)
	default:
		return toolResult{}, fmt.Errorf("未知工具 %q", name)
	}
	if err != nil {
		return toolResult{}, err
	}
	text, err := contract.MarshalString(data)
	if err != nil {
		return toolResult{}, fmt.Errorf("序列化工具 %q 结果失败: %w", name, err)
	}
	return toolResult{Content: []toolContent{{Type: "text", Text: text}}, IsError: false}, nil
}

func decode(r *http.Request, out any) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
	if err != nil {
		return err
	}
	return contract.Unmarshal(b, out)
}

func writeRPC(w http.ResponseWriter, resp rpcResponse) {
	raw, err := contract.Marshal(resp)
	if err != nil {
		http.Error(w, "序列化响应失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(raw); err != nil {
		slog.Default().Warn("MCP 响应写入失败", "error", err)
	}
}
