// Package agent 用 CloudWeGo Eino 图实现 Agentic 编排：
// 决策由原生工具调用表达（ChatModel 节点 + ToolsNode），图本身负责
// 有界循环、状态、检查点与中断恢复；服务端不信任 LLM 自报的安全等级，
// 所有外部副作用统一经 execution.Facade（策略 → 审批 → 幂等 → 传输 → 落账）。
//
// 与 Python 原版的差异（均为增强）：
//   - 决策协议从「每轮 JSON」换成原生 tool_calls，动作空间 = 已发布能力；
//   - checkpointer 从 MemorySaver 换成 WAL 检查点，可跨进程恢复；
//   - 写操作批量审批复用唯一审批状态机，write_id 与幂等键同源；
//   - 能力清单、参数绑定、流式采集全部有服务端兜底校验。
package agent

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/llm"
)

// MaxIterations 与原版 nodes_agentic.MAX_ITERATIONS 一致。
const MaxIterations = 10

// Decision 是 LLM 每轮输出的唯一协议（action=call | finish | stream_call）。
type Decision struct {
	Action          string          `json:"action"`
	Reasoning       string          `json:"reasoning"`
	Calls           []Call          `json:"calls"`
	RouteID         string          `json:"route_id"`
	Parameters      map[string]any  `json:"parameters"`
	CollectStrategy CollectStrategy `json:"collect_strategy"`
	FinalAnswer     string          `json:"final_answer"`
}

// Call 是一次接口调用候选。
type Call struct {
	RouteID    string         `json:"route_id"`
	Parameters map[string]any `json:"parameters"`
}

// CollectStrategy 是流式采集策略（4 种模式，对齐原版 collect_strategy）。
type CollectStrategy struct {
	Mode            string `json:"mode"` // time_window | event_count | snapshot | paginate
	DurationSeconds int    `json:"duration_seconds"`
	MaxEvents       int    `json:"max_events"`
	MaxPages        int    `json:"max_pages"`
	MaxItems        int    `json:"max_items"`
	TimeoutSeconds  int    `json:"timeout_seconds"`
}

// Credentials 是目标系统的登录凭据（由 server 持有，绝不发送给 LLM）。
type Credentials struct {
	LoginRouteID         string
	UsernameField        string
	PasswordField        string
	Username             string
	Password             string
	UserTargetToken      string // 终端用户自带 token 优先
	UserTargetCookieName string
}

// AuthToken 是自动登录得到的会话令牌。
type AuthToken struct {
	Token      string
	Mode       string // bearer | cookie
	CookieName string
}

// EmitFunc 把运行时事件交给 app 层持久化后再投影为 SSE。
type EmitFunc func(ctx context.Context, typ contract.EventType, payload map[string]any)

// runMetaKey 是 Run 注入到 context 的私有键，供 EmitFunc 取回落账所需的标识。
type runMetaKey struct{}

// RunMeta 是一次 Loop 运行的落账标识。
type RunMeta struct {
	TaskRunID string
	SessionID string
	ProjectID string
	TraceID   string
}

// RunMetaFrom 从 context 读取当前 Loop 运行的标识。
func RunMetaFrom(ctx context.Context) (RunMeta, bool) {
	m, ok := ctx.Value(runMetaKey{}).(RunMeta)
	return m, ok
}

// ModelResolver 把用途槽位解析成 LLM 请求的基础配置（base_url/key/model）。
type ModelResolver func(ctx context.Context, usageKey string) (llm.ChatRequest, error)

// Input 是 Agentic Loop 的完整输入，全部字段由服务端构造。
type Input struct {
	TaskRunID          string
	SessionID          string
	ProjectID          string
	TraceID            string
	ContractVersionID  string
	CheckpointID       string // 图检查点 ID；空时使用 TaskRunID
	Graph              contract.GraphArtifact
	Principal          contract.Principal
	UserMessage        string
	ChatHistory        []llm.Message
	AccessibleRouteIDs map[string]bool
	ResponseLanguage   string
	Credentials        *Credentials
	DefaultAction      string // allow 时跳过审批（对齐原版 safety_default_action）
	// ApprovalDecisions 是恢复时的唯一审批输入：approval_id → 是否批准。
	// 未出现在表中的审批项按「以审批单落账状态为准」处理。
	ApprovalDecisions map[string]bool
}

// PendingWrite 是等待人工审批的写入项。
type PendingWrite struct {
	WriteID     string         `json:"write_id"`
	BatchID     string         `json:"batch_id"`
	ApprovalID  string         `json:"approval_id"`
	RouteID     string         `json:"route_id"`
	Method      string         `json:"method"`
	Path        string         `json:"path"`
	Parameters  map[string]any `json:"parameters"`
	SafetyLevel string         `json:"safety_level"`
	Reasoning   string         `json:"reasoning"`
	// InterruptID 是 Eino 中断点标识，仅用于恢复，不进入对外契约。
	InterruptID string `json:"-"`
}

// Output 是 Loop 的终态。
type Output struct {
	Status          string                       `json:"status"` // completed | waiting_approval | failed
	FinalAnswer     string                       `json:"final_answer"`
	Summary         string                       `json:"summary"`
	UIBlocks        []contract.UIBlock           `json:"ui_blocks"`
	Artifacts       []contract.ExecutionArtifact `json:"artifacts"`
	PendingWrites   []PendingWrite               `json:"pending_writes"`
	Iterations      int                          `json:"iterations"`
	Decisions       []Decision                   `json:"-"`
	Failure         *contract.Failure            `json:"failure"`
	CollectedEvents []map[string]any             `json:"collected_events"`
	StartedAt       time.Time                    `json:"started_at"`
	CompletedAt     time.Time                    `json:"completed_at"`
}

// BuildCapabilityList 生成注入 system prompt 的能力清单文本。
// 登录类接口一律剔除；用户态不可达路由不进入清单（fail-closed 的第一道）。
func BuildCapabilityList(g contract.GraphArtifact, allowed map[string]bool) string {
	caps := make([]contract.Capability, 0, len(g.CapabilityGraph.Capabilities))
	for _, c := range g.CapabilityGraph.Capabilities {
		if allowed != nil && !allowed[c.RouteID] {
			continue
		}
		if isLoginRoute(c.RouteID) {
			continue
		}
		caps = append(caps, c)
	}
	sort.Slice(caps, func(i, j int) bool { return caps[i].RouteID < caps[j].RouteID })
	var b strings.Builder
	for _, c := range caps {
		mode := ""
		if c.ResponseMode != "" && c.ResponseMode != "instant" {
			mode = " [" + c.ResponseMode + "]"
		}
		fmt.Fprintf(&b, "- %s | %s%s | %s：%s\n", c.RouteID, c.Safety, mode, c.Name, c.Description)
		route, ok := g.RouteMap.Find(c.RouteID)
		if !ok {
			continue
		}
		shown := 0
		for _, p := range route.Parameters {
			if shown >= 12 {
				b.WriteString("    ... 其余参数省略\n")
				break
			}
			req := "可选"
			if p.Required {
				req = "必填"
			}
			fmt.Fprintf(&b, "    参数: %s(%s,%s,%s)\n", p.Name, p.In, req, p.Type)
			shown++
		}
		for _, f := range route.RequestBodyFields {
			if shown >= 12 {
				break
			}
			req := "可选"
			if f.Required {
				req = "必填"
			}
			fmt.Fprintf(&b, "    参数: %s(body,%s,%s)\n", f.Name, req, f.Type)
			shown++
		}
	}
	if b.Len() == 0 {
		return "（当前没有可用能力）"
	}
	return strings.TrimRight(b.String(), "\n")
}

func isLoginRoute(routeID string) bool {
	lower := strings.ToLower(routeID)
	for _, k := range []string{"/login", "/signin", "/auth/token", "/logout", "/session"} {
		if strings.Contains(lower, k) {
			return true
		}
	}
	return false
}

// EffectiveSafety 按 route_id 回查服务端安全等级；LLM 自报值只用于告警，
// 绝不参与判定（原版 _resolve_effective_safety 的强制不变量）。
func EffectiveSafety(g contract.GraphArtifact, routeID, reported string) (contract.SafetyLevel, bool, bool) {
	for _, c := range g.CapabilityGraph.Capabilities {
		if c.RouteID == routeID {
			mismatch := reported != "" && reported != string(c.Safety)
			return c.Safety, mismatch, true
		}
	}
	return contract.SafetyCritical, false, false
}

// WriteFingerprint 生成确定性写入指纹：同一轮、同一路由、同一参数恒得同一 ID，
// 保证审批恢复时不会变化（原版 md5(fingerprint) 的等价实现）。
func WriteFingerprint(taskRunID string, iteration int, call Call) (string, string, error) {
	canonical, err := contract.CanonicalJSON(map[string]any{
		"route_id": call.RouteID, "params": call.Parameters,
	})
	if err != nil {
		return "", "", err
	}
	writeID := contract.DeterministicID("write", taskRunID, fmt.Sprint(iteration), call.RouteID, string(canonical))
	return writeID, writeID, nil
}

// BatchID 由排序后的 write_id 列表合成，保证恢复时 batch_id 稳定。
func BatchID(writeIDs []string) string {
	ids := append([]string(nil), writeIDs...)
	sort.Strings(ids)
	return "batch_" + contract.DeterministicID(append([]string{"batch"}, ids...)...)
}
