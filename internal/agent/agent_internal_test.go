package agent

import (
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/execution"
	"lui-for-all/backend/internal/llm"
)

func TestToolNameAndUniqueness(t *testing.T) {
	cases := map[string]string{
		"GET:/items/{id}":       "get_items_id",
		"POST:/api/v1/users":    "post_api_v1_users",
		"DELETE:/a-b.c":         "delete_a_b_c",
		"GET:/":                 "get",
		"PATCH:/users/{uid}/x":  "patch_users_uid_x",
		"GET:/very/deep/path/x": "get_very_deep_path_x",
	}
	for routeID, want := range cases {
		if got := toolName(routeID); got != want {
			t.Fatalf("工具名转换错误: %s → %s（期望 %s）", routeID, got, want)
		}
	}
	used := map[string]bool{}
	first := uniqueToolName("get_items", used)
	second := uniqueToolName("get_items", used)
	if first == second {
		t.Fatal("同名工具必须去重")
	}
	if !strings.HasPrefix(second, "get_items_") {
		t.Fatalf("去重工具名格式异常: %s", second)
	}
}

func TestParamsSchemaAndArgumentDecoding(t *testing.T) {
	route := contract.RouteInfo{
		RouteID: "GET:/items", Method: "GET", Path: "/items",
		Parameters: []contract.Parameter{
			{Name: "page", In: "query", Type: "integer", Required: true},
			{Name: "q", In: "query", Type: "string"},
		},
		RequestBodyFields: []contract.RequestField{
			{Name: "title", Type: "string", Required: true},
			{Name: "page", Type: "integer"}, // 与 query 同名，必须被去重
		},
	}
	params, err := paramsSchema(route)
	if err != nil {
		t.Fatal(err)
	}
	js, err := params.ToJSONSchema()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"page", "q", "title"} {
		if _, ok := js.Properties.Get(name); !ok {
			t.Fatalf("参数 schema 缺少 %s", name)
		}
	}
	if js.Properties.Len() != 3 {
		t.Fatalf("同名参数未去重: %d", js.Properties.Len())
	}
	if len(js.Required) != 2 {
		t.Fatalf("必填列表错误: %+v", js.Required)
	}
	if page, ok := js.Properties.Get("page"); !ok || page.Type != "integer" {
		t.Fatal("类型映射错误")
	}
	if got := jsonType("bool"); got != "boolean" {
		t.Fatalf("布尔类型映射错误: %s", got)
	}

	if args, err := decodeArguments(""); err != nil || len(args) != 0 {
		t.Fatalf("空参数应解析为空表: %+v %v", args, err)
	}
	if args, err := decodeArguments("null"); err != nil || len(args) != 0 {
		t.Fatalf("null 应解析为空表: %+v %v", args, err)
	}
	if _, err := decodeArguments("[1,2]"); err == nil {
		t.Fatal("数组参数应被拒绝")
	}
	if args, err := decodeArguments(`{"a":1}`); err != nil || args["a"] == nil {
		t.Fatalf("正常参数解析失败: %+v %v", args, err)
	}

	empty, err := paramsSchema(contract.RouteInfo{})
	if err != nil || empty != nil {
		t.Fatal("无参数路由不应生成 schema")
	}
}

func TestObservationTruncation(t *testing.T) {
	route := contract.RouteInfo{RouteID: "GET:/items", Method: "GET", Path: "/items"}
	big := make([]any, 0, 4000)
	for i := range 4000 {
		big = append(big, map[string]any{"n": i, "text": "x"})
	}
	raw := observationJSON(observationOf(executionResultForTest(map[string]any{"items": big}), route))
	if len(raw) > 9*1024 {
		t.Fatalf("观测结果未截断: %d", len(raw))
	}
	if !strings.Contains(raw, "截断") {
		t.Fatalf("截断标记缺失: %s", raw)
	}
	small := observationJSON(observationOf(executionResultForTest(map[string]any{"ok": true}), route))
	if !strings.Contains(small, `"ok":true`) {
		t.Fatalf("小响应应保留原始体: %s", small)
	}
}

func TestMessageConversionKeepsToolProtocol(t *testing.T) {
	msgs := toChatMessages([]*schema.Message{
		{Role: schema.System, Content: "sys"},
		{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
			{ID: "c1", Type: "function", Function: schema.FunctionCall{Name: "get_items", Arguments: `{"a":1}`}},
		}},
		{Role: schema.Tool, ToolCallID: "c1", Content: `{"ok":true}`},
	})
	if len(msgs) != 3 {
		t.Fatalf("消息数量错误: %d", len(msgs))
	}
	if len(msgs[1].ToolCalls) != 1 {
		t.Fatal("assistant 工具调用丢失")
	}
	fn, _ := msgs[1].ToolCalls[0]["function"].(map[string]any)
	if fn["name"] != "get_items" || fn["arguments"] != `{"a":1}` {
		t.Fatalf("工具调用字段错误: %+v", fn)
	}
	if msgs[2].ToolCallID != "c1" {
		t.Fatal("tool_call_id 丢失")
	}

	back := toSchemaMessage(llm.ChatResult{
		Content: "done",
		ToolCalls: []map[string]any{{
			"id": "c1", "type": "function",
			"function": map[string]any{"name": "get_items", "arguments": `{"a":1}`},
		}},
	})
	if back.Role != schema.Assistant || back.Content != "done" || len(back.ToolCalls) != 1 {
		t.Fatalf("上游结果解析错误: %+v", back)
	}
	if back.ToolCalls[0].Function.Name != "get_items" {
		t.Fatal("工具调用名解析错误")
	}
	// 缺 name 的伪调用必须被丢弃，避免向工具节点注入脏调用。
	dirty := toSchemaMessage(llm.ChatResult{ToolCalls: []map[string]any{{"id": "x"}}})
	if len(dirty.ToolCalls) != 0 {
		t.Fatal("非法工具调用应被过滤")
	}
}

func TestRuleDecisionPicksReadonlyCapability(t *testing.T) {
	graph := contract.GraphArtifact{
		CapabilityGraph: contract.CapabilityGraph{Capabilities: []contract.Capability{
			{CapabilityID: "c1", RouteID: "POST:/items", Name: "创建条目", Safety: contract.SafetySoftWrite},
			{CapabilityID: "c2", RouteID: "GET:/items", Name: "列出条目", Description: "列出全部条目", Safety: contract.SafetyReadonlySafe},
			{CapabilityID: "c3", RouteID: "GET:/users", Name: "列出用户", Safety: contract.SafetyReadonlySensitive},
			{CapabilityID: "c4", RouteID: "POST:/login", Name: "登录", Safety: contract.SafetyReadonlySafe},
		}},
	}
	in := Input{Graph: graph, UserMessage: "请列出条目", AccessibleRouteIDs: map[string]bool{
		"POST:/items": true, "GET:/items": true, "GET:/users": true, "POST:/login": true,
	}}
	d := ruleDecision(in)
	if d.Action != "call" || len(d.Calls) != 1 || d.Calls[0].RouteID != "GET:/items" {
		t.Fatalf("规则降级选择错误: %+v", d)
	}
	// 不可达集内没有只读能力时给出明确终态，而不是硬调写接口。
	blocked := Input{Graph: graph, UserMessage: "随便", AccessibleRouteIDs: map[string]bool{"POST:/items": true}}
	if d := ruleDecision(blocked); d.Action != "finish" || d.FinalAnswer == "" {
		t.Fatalf("无可达只读能力时应结束: %+v", d)
	}
	empty := Input{UserMessage: "x"}
	if d := ruleDecision(empty); d.Action != "finish" {
		t.Fatalf("空契约应结束: %+v", d)
	}
}

func TestAsApprovalInfoAndInterruptMap(t *testing.T) {
	info := approvalInfo{ApprovalID: "a1", WriteID: "w1", RouteID: "POST:/items"}
	if got, ok := asApprovalInfo(info); !ok || got.ApprovalID != "a1" {
		t.Fatal("值类型审批信息解析失败")
	}
	if got, ok := asApprovalInfo(&info); !ok || got.WriteID != "w1" {
		t.Fatal("指针类型审批信息解析失败")
	}
	if _, ok := asApprovalInfo(nil); ok {
		t.Fatal("nil 不应解析成功")
	}
	raw, err := encodeInterruptMap(map[string]string{"i1": "a1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := decodeInterruptMap(raw); got["i1"] != "a1" {
		t.Fatalf("中断映射往返失败: %+v", got)
	}
	if len(decodeInterruptMap(nil)) != 0 {
		t.Fatal("空数据应返回空表")
	}
}

func TestStateJSONProjectionRoundTrip(t *testing.T) {
	s := newRunState()
	s.addArtifact(contract.ExecutionArtifact{ArtifactID: "a1", RouteID: "GET:/items"})
	s.addCollected(map[string]any{"route_id": "GET:/items", "result": map[string]any{"n": 1}})
	s.setPending([]PendingWrite{{WriteID: "w1", ApprovalID: "ap1"}})
	s.addDecision(Decision{Action: "call", Calls: []Call{{RouteID: "GET:/items"}}})
	s.Iteration = 3
	s.LLMUsable = true
	if len(s.artifacts()) != 1 || s.artifacts()[0].ArtifactID != "a1" {
		t.Fatal("artifact 投影失败")
	}
	if len(s.collected()) != 1 || len(s.pending()) != 1 {
		t.Fatal("采集/审批投影失败")
	}
	if len(s.decisions()) != 1 || s.decisions()[0].Action != "call" {
		t.Fatal("决策投影失败")
	}
	// 损坏的 JSON 必须降级为空切片，不能 panic。
	broken := &runState{ArtifactsJSON: []byte("{")}
	if len(broken.artifacts()) != 0 {
		t.Fatal("损坏的检查点字段应降级为空")
	}
}

func TestCapabilityHintSummarizesDomains(t *testing.T) {
	graph := contract.GraphArtifact{CapabilityGraph: contract.CapabilityGraph{Capabilities: []contract.Capability{
		{RouteID: "GET:/a", Domain: "content", Safety: contract.SafetyReadonlySafe},
		{RouteID: "POST:/b", Domain: "order", Safety: contract.SafetySoftWrite},
		{RouteID: "POST:/login", Domain: "auth", Safety: contract.SafetyReadonlySafe},
	}}}
	hint := capabilityHint(graph, nil)
	if !strings.Contains(hint, "2 个可用能力") {
		t.Fatalf("能力统计错误: %s", hint)
	}
	if strings.Contains(hint, "auth") {
		t.Fatalf("登录类能力不应计入: %s", hint)
	}
	if !strings.Contains(hint, "content(1)") || !strings.Contains(hint, "order(1)") {
		t.Fatalf("领域分布错误: %s", hint)
	}
	if empty := capabilityHint(contract.GraphArtifact{}, nil); !strings.Contains(empty, "尚未发布") {
		t.Fatalf("空契约提示错误: %s", empty)
	}
}

func TestSeedHistoryFiltersUnsupportedRoles(t *testing.T) {
	r := NewRunner(nil, nil, nil, nil, nil)
	hist := r.seedHistory(Input{
		UserMessage: "当前问题",
		ChatHistory: []llm.Message{
			{Role: "system", Content: "越权的系统消息"},
			{Role: "user", Content: "历史提问"},
			{Role: "assistant", Content: "历史回答"},
			{Role: "user", Content: "   "},
			{Role: "tool", Content: "工具输出"},
		},
	})
	// 系统提示 + 2 条合法历史 + 当前用户消息；伪造的 system/tool/空白消息被剔除。
	if len(hist) != 4 {
		t.Fatalf("历史过滤错误: %d", len(hist))
	}
	if hist[0].Role != schema.System || !strings.Contains(hist[0].Content, "只能通过调用已注册的工具") {
		t.Fatalf("系统提示未注入: %+v", hist[0])
	}
	if hist[len(hist)-1].Content != "当前问题" {
		t.Fatal("当前用户消息未追加")
	}
	for _, m := range hist[1:] {
		if strings.Contains(m.Content, "越权") || m.Content == "工具输出" {
			t.Fatalf("非法角色混入历史: %+v", m)
		}
	}
}

func TestRunnerMaxIterationsDefault(t *testing.T) {
	r := NewRunner(nil, nil, nil, nil, nil)
	if r.maxIterations() != MaxIterations {
		t.Fatalf("默认迭代上限错误: %d", r.maxIterations())
	}
	r.MaxIterations = 3
	if r.maxIterations() != 3 {
		t.Fatal("自定义迭代上限未生效")
	}
}

// executionResultForTest 构造最小可用的执行结果，避免测试重复样板。
func executionResultForTest(body map[string]any) execution.ExecutionResult {
	return execution.ExecutionResult{Response: body, HTTPStatus: 200, RouteID: "GET:/items"}
}
