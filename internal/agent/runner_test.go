package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"lui-for-all/backend/internal/agent"
	"lui-for-all/backend/internal/build"
	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/execution"
	"lui-for-all/backend/internal/llm"
	"lui-for-all/backend/internal/store"
	"lui-for-all/backend/internal/store/memory"
)

const sampleOpenAPI = `{
 "openapi":"3.0.0","info":{"title":"Eino 编排测试","version":"1"},
 "paths":{
  "/items":{"get":{"operationId":"listItems","summary":"列出条目","responses":{"200":{"description":"ok"}}},
           "post":{"operationId":"createItem","summary":"创建条目","responses":{"201":{"description":"created"}}}},
  "/users":{"get":{"operationId":"listUsers","summary":"列出用户","responses":{"200":{"description":"ok"}}},
            "post":{"operationId":"createUser","summary":"创建用户","responses":{"201":{"description":"created"}}}}
 }
}`

const readOnlyOpenAPI = `{
 "openapi":"3.0.0","info":{"title":"Eino 编排测试","version":"1"},
 "paths":{
  "/items":{"get":{"operationId":"listItems","summary":"列出条目","responses":{"200":{"description":"ok"}}}},
  "/users":{"get":{"operationId":"listUsers","summary":"列出用户","responses":{"200":{"description":"ok"}}}}
 }
}`

func makeGraph(t *testing.T, openapi string) contract.GraphArtifact {
	t.Helper()
	now := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	m, err := build.IngestOpenAPI([]byte(openapi), "p1", "http://target", "fp-1", now)
	if err != nil {
		t.Fatal(err)
	}
	return contract.GraphArtifact{
		ProjectID: "p1",
		RouteMap:  m,
		CapabilityGraph: contract.CapabilityGraph{
			ProjectID: "p1", RouteMapVersionID: m.Version.ID,
			Capabilities: []contract.Capability{
				{CapabilityID: "cap-list", RouteID: "GET:/items", Name: "列出条目", Description: "列出全部条目", Safety: contract.SafetyReadonlySafe, ResponseMode: "instant"},
				{CapabilityID: "cap-users", RouteID: "GET:/users", Name: "列出用户", Description: "列出用户", Safety: contract.SafetyReadonlySensitive, ResponseMode: "instant"},
			},
		},
	}
}

func TestCapabilityListSafetyAndFingerprints(t *testing.T) {
	g := makeGraph(t, readOnlyOpenAPI)
	allowed := map[string]bool{"GET:/items": true, "POST:/login": true}
	list := agent.BuildCapabilityList(g, allowed)
	if !strings.Contains(list, "GET:/items") || strings.Contains(list, "GET:/users") {
		t.Fatalf("可达集过滤失败: %s", list)
	}
	if strings.Contains(list, "/login") {
		t.Fatal("登录类接口必须从能力清单剔除")
	}
	// LLM 自报 readonly_safe 与服务端 readonly_sensitive 不一致时应被告警，
	// 但裁定结果必须以服务端为准（不信任 LLM）。
	safety, mismatch, found := agent.EffectiveSafety(g, "GET:/users", "readonly_safe")
	if !found || !mismatch || safety != contract.SafetyReadonlySensitive {
		t.Fatalf("服务端安全裁定失败: %s mismatch=%v found=%v", safety, mismatch, found)
	}
	if _, _, found := agent.EffectiveSafety(g, "GET:/missing", ""); found {
		t.Fatal("不存在的路由不应有安全等级")
	}
	call := agent.Call{RouteID: "GET:/items", Parameters: map[string]any{"a": 1}}
	writeID1, step1, err := agent.WriteFingerprint("run1", 2, call)
	if err != nil {
		t.Fatal(err)
	}
	writeID2, step2, _ := agent.WriteFingerprint("run1", 2, call)
	if writeID1 != writeID2 || step1 != step2 {
		t.Fatal("写入指纹必须确定性")
	}
	if agent.BatchID([]string{"b", "a"}) != agent.BatchID([]string{"a", "b"}) {
		t.Fatal("batch_id 必须与顺序无关")
	}
}

func TestGenerateUIBlocksRespectsWhitelist(t *testing.T) {
	artifacts := []contract.ExecutionArtifact{
		{ArtifactID: "a1", RouteID: "GET:/items", HTTPStatus: 200, DurationMs: 12, CreatedAt: time.Now()},
	}
	blocks := agent.GenerateUIBlocks("执行完成", artifacts, nil, time.Now())
	if len(blocks) < 5 {
		t.Fatalf("UI Block 数量不足: %d", len(blocks))
	}
	for _, b := range blocks {
		if err := contract.ValidateUIBlock(b); err != nil {
			t.Fatalf("生成的块未通过白名单校验: %v", err)
		}
	}
	if !strings.Contains(agent.BuildFactsText(artifacts, nil), "GET:/items") {
		t.Fatal("事实文本缺少路由")
	}
	if got := agent.RuleSummary("查询", artifacts, nil); !strings.Contains(got, "1 次接口调用") {
		t.Fatalf("规则摘要错误: %s", got)
	}
	malicious := agent.GenerateUIBlocks("<script>alert(1)</script>", nil, nil, time.Now())
	for _, b := range malicious {
		if err := contract.ValidateUIBlock(b); err != nil {
			t.Fatalf("含恶意文本的块必须被校验拦截: %v", err)
		}
	}
}

// 回归：UI Block 对外形状必须与前端组件一致（block_type + 顶层字段），
// 此前发 {type, props, data} 导致前端全部落入「暂不支持此 UI Block」。
func TestGenerateUIBlocksFlatSerializationMatchesFrontend(t *testing.T) {
	artifacts := []contract.ExecutionArtifact{
		{ArtifactID: "a1", RouteID: "GET:/items", HTTPStatus: 200, DurationMs: 12, CreatedAt: time.Now()},
	}
	blocks := agent.GenerateUIBlocks("执行完成", artifacts, nil, time.Now())
	byType := map[contract.BlockType]contract.UIBlock{}
	for _, b := range blocks {
		byType[b.Type] = b
	}
	check := func(bt contract.BlockType, wantKeys ...string) {
		b, ok := byType[bt]
		if !ok {
			t.Fatalf("缺少块类型 %s", bt)
		}
		view, ok := contract.SerializeBlock(b).(map[string]any)
		if !ok {
			t.Fatalf("块 %s 序列化不是对象", bt)
		}
		if view["block_type"] != string(bt) {
			t.Fatalf("块 %s 的 block_type 错误: %v", bt, view["block_type"])
		}
		if _, nested := view["data"]; nested && bt != contract.BlockA2UI {
			// a2ui 允许保留 data/generated_at；其余块不得再嵌套 data。
			if bt != contract.BlockText {
				t.Fatalf("块 %s 不应再嵌套 data，实际键: %v", bt, view)
			}
		}
		for _, k := range wantKeys {
			if _, ok := view[k]; !ok {
				t.Fatalf("块 %s 缺少前端期望的顶层字段 %q，实际: %v", bt, k, view)
			}
		}
		// 往返：Marshal 后 Unmarshal 应还原类型与 Data。
		raw, err := contract.Marshal(b)
		if err != nil {
			t.Fatalf("块 %s 序列化失败: %v", bt, err)
		}
		var back contract.UIBlock
		if err := contract.Unmarshal(raw, &back); err != nil {
			t.Fatalf("块 %s 反序列化失败: %v", bt, err)
		}
		if back.Type != bt {
			t.Fatalf("块 %s 往返后类型丢失: %q", bt, back.Type)
		}
		if err := contract.ValidateUIBlock(back); err != nil {
			t.Fatalf("块 %s 往返后校验失败: %v", bt, err)
		}
	}
	check(contract.BlockText, "content", "format")
	check(contract.BlockMetric, "metrics")
	check(contract.BlockTable, "columns", "rows", "total", "page", "page_size")
	check(contract.BlockTimeline, "events")
	check(contract.BlockA2UI, "components", "version", "surface_id")
	// data_table columns 必须是对象数组（含 key/label），此前发字符串数组前端无法渲染列头。
	table := byType[contract.BlockTable]
	view := contract.SerializeBlock(table).(map[string]any)
	cols, _ := view["columns"].([]any)
	if len(cols) == 0 {
		t.Fatal("data_table columns 为空")
	}
	first, ok := cols[0].(map[string]any)
	if !ok || first["key"] == nil || first["label"] == nil {
		t.Fatalf("data_table columns 形状错误（应为 {key,label} 对象数组）: %v", cols[0])
	}
}

func TestCollectorSSEAndPagination(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") != "" || r.URL.Query().Get("page") != "" {
			_, _ = fmt.Fprint(w, `{"items":[{"n":3}],"has_more":false}`)
			return
		}
		if r.URL.Path == "/events" {
			w.Header().Set("Content-Type", "text/event-stream")
			for i := range 6 {
				_, _ = fmt.Fprintf(w, "data: {\"n\":%d}\n\n", i)
			}
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		_, _ = fmt.Fprint(w, `{"items":[{"n":1},{"n":2}],"next_cursor":"c2","has_more":true}`)
	}))
	defer srv.Close()
	c := agent.NewStreamCollector(srv.Client())
	sse, err := c.Collect(context.Background(), srv.URL+"/events", nil,
		agent.CollectStrategy{Mode: "event_count", MaxEvents: 4}, nil)
	if err != nil || sse.EventsCount != 4 {
		t.Fatalf("SSE 采集失败: %+v %v", sse, err)
	}
	if sse.Summary == nil || sse.SampleRatio <= 0 {
		t.Fatal("SSE 摘要/采样率缺失")
	}
	paged, err := c.Collect(context.Background(), srv.URL+"/list", nil,
		agent.CollectStrategy{Mode: "paginate", MaxPages: 5, MaxItems: 10}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if paged.Pages < 2 || paged.Items < 3 {
		t.Fatalf("分页采集未翻页: %+v", paged)
	}
	if _, err := c.Collect(context.Background(), srv.URL+"/events", nil, agent.CollectStrategy{Mode: "unknown"}, nil); err == nil {
		t.Fatal("未知采集模式应报错")
	}
}

func TestTokenManagerLoginAndHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			_, _ = fmt.Fprint(w, `{"data":{"access_token":"jwt-abc"}}`)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	tm := agent.NewTokenManager(srv.Client())
	token, err := tm.Token(context.Background(), "p1", &agent.Credentials{
		LoginRouteID: "POST:/login", Username: "u", Password: "p",
	}, srv.URL)
	if err != nil || token.Token != "jwt-abc" {
		t.Fatalf("自动登录失败: %+v %v", token, err)
	}
	again, err := tm.Token(context.Background(), "p1", &agent.Credentials{
		LoginRouteID: "POST:/login", Username: "u", Password: "p",
	}, srv.URL)
	if err != nil || again.Token != token.Token {
		t.Fatal("令牌缓存未生效")
	}
	tm.Invalidate("p1")
	headers, cookies := agent.AuthHeaders(token)
	if len(cookies) != 0 || headers["Authorization"] != "Bearer jwt-abc" || headers["X-API-Key"] != "jwt-abc" {
		t.Fatalf("Bearer 头注入不完整: %+v", headers)
	}
	cookieToken := agent.AuthToken{Token: "sess", Mode: "cookie", CookieName: "sessionid"}
	h2, c2 := agent.AuthHeaders(cookieToken)
	if len(h2) != 0 || c2["sessionid"] != "sess" {
		t.Fatalf("Cookie 模式错误: %+v %+v", h2, c2)
	}
	userToken, err := tm.Token(context.Background(), "p1", &agent.Credentials{UserTargetToken: "user-jwt"}, srv.URL)
	if err != nil || userToken.Token != "user-jwt" {
		t.Fatal("终端用户自带 token 应优先")
	}
}

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("upstream unavailable")
}

// 未配置有效 Key / LLM 上游报错时必须降级到规则链路，而不是让请求失败。
func TestRunnerDegradesWithoutLLMOrOnUpstreamFailure(t *testing.T) {
	f := store.New(memory.New())
	c := clock.NewFake(time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC))
	transport := &execution.FakeTransport{Response: execution.TransportResponse{Status: 200, Body: map[string]any{"items": []any{}}}}
	if err := f.PutProject(context.Background(), store.Project{ID: "p1", Name: "P", Slug: "p", BaseURL: "http://target"}); err != nil {
		t.Fatal(err)
	}
	graph, err := build.NewService(f, c).Discover(context.Background(), build.DiscoverRequest{
		ProjectID: "p1", BaseURL: "http://target", OpenAPI: []byte(sampleOpenAPI),
	})
	if err != nil {
		t.Fatal(err)
	}
	client := llm.NewClient()
	// 有 BaseURL/Model 但无 APIKey：必须直接降级，绝不外呼。
	resolver := func(context.Context, string) (llm.ChatRequest, error) {
		return llm.ChatRequest{BaseURL: "http://127.0.0.1:1/v1", Model: "m"}, nil
	}
	runner := agent.NewRunner(client, execution.NewFacade(f, c, transport), f, resolver, nil)
	in := agent.Input{
		TaskRunID: "run-degrade", SessionID: "s1", ProjectID: "p1", TraceID: "tr-degrade",
		Graph: graph, UserMessage: "列出条目",
		Principal:          contract.Principal{Subject: "lui-admin", Kind: "admin"},
		AccessibleRouteIDs: map[string]bool{"GET:/items": true, "GET:/users": true},
	}
	out, err := runner.Run(context.Background(), in)
	if err != nil || out.Status != "completed" || out.FinalAnswer == "" {
		t.Fatalf("无 Key 降级失败: %+v %v", out, err)
	}

	// 有 Key 但上游 5xx/401：同样降级而不是失败。
	client2 := llm.NewClient()
	client2.HTTP = &http.Client{Transport: failingTransport{}}
	client2.MaxRetries = 0
	resolver2 := func(context.Context, string) (llm.ChatRequest, error) {
		return llm.ChatRequest{BaseURL: "http://127.0.0.1:1/v1", APIKey: "k", Model: "m"}, nil
	}
	runner2 := agent.NewRunner(client2, execution.NewFacade(f, c, transport), f, resolver2, nil)
	in.TaskRunID, in.TraceID = "run-degrade-2", "tr-degrade-2"
	out2, err := runner2.Run(context.Background(), in)
	if err != nil || out2.Status != "completed" {
		t.Fatalf("上游失败降级失败: %+v %v", out2, err)
	}
}

func TestRunnerRuleFallbackAndRunMeta(t *testing.T) {
	f := store.New(memory.New())
	c := clock.NewFake(time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC))
	transport := &execution.FakeTransport{Response: execution.TransportResponse{Status: 200, Body: map[string]any{"items": []any{}}}}
	exec := execution.NewFacade(f, c, transport)
	if err := f.PutProject(context.Background(), store.Project{ID: "p1", Name: "P", Slug: "p", BaseURL: "http://target"}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var emitted []contract.EventType
	metaOK := false
	runner := agent.NewRunner(nil, exec, f, nil, func(ctx context.Context, typ contract.EventType, _ map[string]any) {
		mu.Lock()
		defer mu.Unlock()
		emitted = append(emitted, typ)
		if _, ok := agent.RunMetaFrom(ctx); ok {
			metaOK = true
		}
	})
	graph, err := build.NewService(f, c).Discover(context.Background(), build.DiscoverRequest{
		ProjectID: "p1", BaseURL: "http://target", OpenAPI: []byte(sampleOpenAPI),
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := runner.Run(context.Background(), agent.Input{
		TaskRunID: "run-1", SessionID: "s1", ProjectID: "p1", TraceID: "tr-1",
		Graph: graph, UserMessage: "列出条目",
		Principal:          contract.Principal{Subject: "lui-admin", Kind: "admin"},
		AccessibleRouteIDs: map[string]bool{"GET:/items": true, "GET:/users": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != "completed" || out.FinalAnswer == "" {
		t.Fatalf("规则降级链路未完成: %+v", out)
	}
	if len(out.UIBlocks) == 0 {
		t.Fatal("缺少 UI Block")
	}
	if !metaOK {
		t.Fatal("EmitFunc 未能从 context 读取落账标识")
	}
	mu.Lock()
	foundIteration := false
	for _, typ := range emitted {
		if typ == contract.EventAgenticIteration {
			foundIteration = true
		}
	}
	mu.Unlock()
	if !foundIteration {
		t.Fatal("缺少 agentic_iteration 事件")
	}
	if out.Iterations > agent.MaxIterations {
		t.Fatal("迭代次数超出上限")
	}
	if len(out.Artifacts) == 0 {
		t.Fatal("规则链路应产生执行 artifact")
	}
}

// fakeLLM 是按顺序返回固定响应的 OpenAI 兼容服务，用于验证工具调用往返。
type fakeLLM struct {
	mu        sync.Mutex
	responses []string
	calls     int
	bodies    []map[string]any
}

func newFakeLLM(t *testing.T, responses ...string) (*fakeLLM, *httptest.Server) {
	t.Helper()
	fake := &fakeLLM{responses: responses}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		fake.mu.Lock()
		fake.bodies = append(fake.bodies, body)
		idx := fake.calls
		fake.calls++
		fake.mu.Unlock()
		if idx >= len(fake.responses) {
			idx = len(fake.responses) - 1
		}
		// 适配流式优先的模型适配层：请求带 stream=true 时返回 SSE 分片帧，
		// 把同一条非流式响应拆成 delta 帧（content/tool_calls/reasoning_content），
		// 使聚合结果与非流式完全一致；非流式请求仍返回原 JSON。
		if body["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, toStreamFrames(fake.responses[idx]))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, fake.responses[idx])
	}))
	t.Cleanup(srv.Close)
	return fake, srv
}

// toStreamFrames 把一条非流式 chat/completions 响应拆成 SSE delta 帧。
// 工具调用按 OpenAI 流式协议分片（首片带 id/name，后续只带 arguments 增量），
// 内容响应额外混入一段 reasoning_content 以便验证思考转发。
func toStreamFrames(nonStream string) string {
	var decoded struct {
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage map[string]any `json:"usage"`
	}
	if err := json.Unmarshal([]byte(nonStream), &decoded); err != nil || len(decoded.Choices) == 0 {
		return "data: [DONE]\n\n"
	}
	choice := decoded.Choices[0]
	var b strings.Builder
	frame := func(delta map[string]any) {
		payload := map[string]any{"choices": []any{map[string]any{"delta": delta}}}
		if decoded.Model != "" {
			payload["model"] = decoded.Model
		}
		raw, _ := json.Marshal(payload)
		b.WriteString("data: ")
		b.Write(raw)
		b.WriteString("\n\n")
	}
	// 思考分片：独立 delta，验证 thought_emitted 转发（字段 token）。
	frame(map[string]any{"reasoning_content": "正在分析请求…"})
	if len(choice.Message.ToolCalls) > 0 {
		for i, tc := range choice.Message.ToolCalls {
			args := tc.Function.Arguments
			if args == "" {
				args = "{}"
			}
			half := len(args) / 2
			frame(map[string]any{"tool_calls": []any{map[string]any{
				"index": i, "id": tc.ID, "type": tc.Type,
				"function": map[string]any{"name": tc.Function.Name, "arguments": args[:half]},
			}}})
			frame(map[string]any{"tool_calls": []any{map[string]any{
				"index": i,
				"function": map[string]any{"arguments": args[half:]},
			}}})
		}
	} else if choice.Message.Content != "" {
		frame(map[string]any{"content": choice.Message.Content})
	}
	if decoded.Usage != nil {
		payload := map[string]any{
			"choices": []any{map[string]any{"finish_reason": choice.FinishReason, "delta": map[string]any{}}},
			"usage":   decoded.Usage,
		}
		if decoded.Model != "" {
			payload["model"] = decoded.Model
		}
		raw, _ := json.Marshal(payload)
		b.WriteString("data: ")
		b.Write(raw)
		b.WriteString("\n\n")
	}
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

func (f *fakeLLM) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeLLM) firstBody() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.bodies) == 0 {
		return nil
	}
	return f.bodies[0]
}

func toolCallResponse(name, args string) string {
	return fmt.Sprintf(`{"model":"fake","choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":%q,"arguments":%q}}]}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`, name, args)
}

func contentResponse(text string) string {
	return fmt.Sprintf(`{"model":"fake","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%q}}],"usage":{"prompt_tokens":8,"completion_tokens":4,"total_tokens":12}}`, text)
}

func newHarness(t *testing.T) (*store.Facade, clock.Clock, *execution.FakeTransport, contract.GraphArtifact) {
	t.Helper()
	f := store.New(memory.New())
	c := clock.NewFake(time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC))
	transport := &execution.FakeTransport{Response: execution.TransportResponse{Status: 200, Body: map[string]any{"items": []any{"a"}}}}
	if err := f.PutProject(context.Background(), store.Project{ID: "p1", Name: "P", Slug: "p", BaseURL: "http://target"}); err != nil {
		t.Fatal(err)
	}
	graph, err := build.NewService(f, c).Discover(context.Background(), build.DiscoverRequest{
		ProjectID: "p1", BaseURL: "http://target", OpenAPI: []byte(sampleOpenAPI),
	})
	if err != nil {
		t.Fatal(err)
	}
	return f, c, transport, graph
}

// 模型通过原生工具调用驱动执行：工具经统一门面产生 artifact，事件与终态齐全。
func TestRunnerToolCallingExecutesThroughFacade(t *testing.T) {
	f, c, transport, graph := newHarness(t)
	fake, srv := newFakeLLM(t,
		toolCallResponse("get_items", "{}"),
		contentResponse("已完成：条目已列出。"),
	)
	resolver := func(context.Context, string) (llm.ChatRequest, error) {
		return llm.ChatRequest{BaseURL: srv.URL, APIKey: "k", Model: "fake"}, nil
	}
	var mu sync.Mutex
	events := []contract.EventType{}
	runner := agent.NewRunner(llm.NewClient(), execution.NewFacade(f, c, transport), f, resolver,
		func(_ context.Context, typ contract.EventType, _ map[string]any) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, typ)
		})
	out, err := runner.Run(context.Background(), agent.Input{
		TaskRunID: "run-tool", SessionID: "s1", ProjectID: "p1", TraceID: "tr-tool",
		Graph: graph, UserMessage: "列出条目",
		Principal:          contract.Principal{Subject: "lui-admin", Kind: "admin"},
		AccessibleRouteIDs: map[string]bool{"GET:/items": true, "GET:/users": true},
		ResponseLanguage:   "简体中文",
	})
	if err != nil {
		t.Fatalf("编排失败: %v", err)
	}
	if out.Status != "completed" {
		t.Fatalf("终态错误: %+v", out)
	}
	if !strings.Contains(out.FinalAnswer, "已完成：条目已列出。") {
		t.Fatalf("模型最终答案未进入结果: %s", out.FinalAnswer)
	}
	if transport.Calls == 0 {
		t.Fatal("工具未经过执行门面调用目标系统")
	}
	if len(out.Artifacts) != 1 {
		t.Fatalf("一次调用应只产生一个 artifact（去重失败）: %+v", out.Artifacts)
	}
	if out.Iterations != 1 {
		t.Fatalf("迭代次数错误: %d", out.Iterations)
	}
	body := fake.firstBody()
	if body == nil || body["messages"] == nil {
		t.Fatal("模型请求体缺少 messages")
	}
	if _, ok := body["tools"]; !ok {
		t.Fatal("模型请求体缺少 tools：原生工具调用未启用")
	}
	if tools, ok := body["tools"].([]any); !ok || len(tools) < 2 {
		t.Fatalf("工具集未按可达能力注册: %+v", body["tools"])
	}
	mu.Lock()
	hasIteration, hasUI, hasThought := false, false, false
	for _, typ := range events {
		switch typ {
		case contract.EventAgenticIteration:
			hasIteration = true
		case contract.EventUIBlockEmitted:
			hasUI = true
		case contract.EventThoughtEmitted:
			hasThought = true
		}
	}
	mu.Unlock()
	if !hasIteration || !hasUI {
		t.Fatalf("事件序列不完整 iteration=%v ui=%v", hasIteration, hasUI)
	}
	// 回归（思考流）：Generate 内部走流式时，reasoning_content 分片必须逐片转发为
	// thought_emitted。此前图用 Invoke 只调 Generate、转发写在 Stream 里永不触发，
	// 且 gate 整段回放用 text 字段前端读不到，思考面板恒为空白。
	if !hasThought {
		t.Fatalf("缺少 thought_emitted 事件（流式思考未转发）: %v", events)
	}
}

// 写操作必须触发 Eino 中断挂起；审批后由新 Runner 从检查点恢复且只执行一次。
func TestRunnerApprovalInterruptAndCrossInstanceResume(t *testing.T) {
	f, c, transport, graph := newHarness(t)
	fake, srv := newFakeLLM(t,
		toolCallResponse("post_items", "{}"),
		contentResponse("已完成：条目已创建。"),
	)
	resolver := func(context.Context, string) (llm.ChatRequest, error) {
		return llm.ChatRequest{BaseURL: srv.URL, APIKey: "k", Model: "fake"}, nil
	}
	exec := execution.NewFacade(f, c, transport)
	runner := agent.NewRunner(llm.NewClient(), exec, f, resolver, nil)
	in := agent.Input{
		TaskRunID: "run-write", SessionID: "s1", ProjectID: "p1", TraceID: "tr-write",
		Graph: graph, UserMessage: "创建一个条目",
		Principal:          contract.Principal{Subject: "lui-admin", Kind: "admin"},
		AccessibleRouteIDs: map[string]bool{"GET:/items": true, "POST:/items": true},
		ResponseLanguage:   "简体中文",
	}
	out, err := runner.Run(context.Background(), in)
	if err != nil {
		t.Fatalf("中断路径不应返回错误: %v", err)
	}
	if out.Status != "waiting_approval" || len(out.PendingWrites) == 0 {
		t.Fatalf("应挂起等待审批: %+v", out)
	}
	if transport.Calls != 0 {
		t.Fatal("未审批前不得产生外部副作用")
	}
	pending := out.PendingWrites[0]
	if pending.ApprovalID == "" || pending.BatchID == "" || pending.RouteID != "POST:/items" {
		t.Fatalf("审批项字段缺失: %+v", pending)
	}

	// 模拟进程重启：全新的 Runner 实例，仅依赖已持久化的检查点与审批单。
	runner2 := agent.NewRunner(llm.NewClient(), execution.NewFacade(f, c, transport), f, resolver, nil)
	if _, err := exec.Approval.Decide(context.Background(), contract.ApprovalDecision{
		ApprovalID: pending.ApprovalID, BatchID: pending.BatchID,
		ApprovedIDs: []string{pending.WriteID}, Principal: "admin",
	}); err != nil {
		t.Fatalf("审批失败: %v", err)
	}
	in.ApprovalDecisions = map[string]bool{pending.ApprovalID: true}
	resumed, err := runner2.Resume(context.Background(), in)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if resumed.Status != "completed" {
		t.Fatalf("恢复后未完成: %+v", resumed)
	}
	if transport.Calls != 1 {
		t.Fatalf("写操作必须恰好执行一次，实际 %d", transport.Calls)
	}
	if len(resumed.Artifacts) == 0 {
		t.Fatal("恢复后应保留执行 artifact")
	}
	// 恢复路径不得重放被中断的那一轮决策：全程只应
	// 1 次决策（中断前）+ 1 次恢复后的续决策 + 1 次最终摘要 = 3 次。
	if fake.count() != 3 {
		t.Fatalf("模型调用次数异常（疑似重复决策）: %d", fake.count())
	}
}

// 审批被拒绝时不得执行副作用，且要把拒绝结果反馈给模型后正常收尾。
func TestRunnerRejectedApprovalSkipsSideEffect(t *testing.T) {
	f, c, transport, graph := newHarness(t)
	_, srv := newFakeLLM(t,
		toolCallResponse("post_items", "{}"),
		contentResponse("已取消创建。"),
	)
	resolver := func(context.Context, string) (llm.ChatRequest, error) {
		return llm.ChatRequest{BaseURL: srv.URL, APIKey: "k", Model: "fake"}, nil
	}
	exec := execution.NewFacade(f, c, transport)
	runner := agent.NewRunner(llm.NewClient(), exec, f, resolver, nil)
	in := agent.Input{
		TaskRunID: "run-reject", SessionID: "s1", ProjectID: "p1", TraceID: "tr-reject",
		Graph: graph, UserMessage: "创建一个条目",
		Principal:          contract.Principal{Subject: "lui-admin", Kind: "admin"},
		AccessibleRouteIDs: map[string]bool{"GET:/items": true, "POST:/items": true},
	}
	out, err := runner.Run(context.Background(), in)
	if err != nil {
		t.Fatalf("中断路径不应返回错误: %v", err)
	}
	if len(out.PendingWrites) == 0 {
		t.Fatalf("缺少审批项: %+v", out)
	}
	pending := out.PendingWrites[0]
	if _, err := exec.Approval.Decide(context.Background(), contract.ApprovalDecision{
		ApprovalID: pending.ApprovalID, BatchID: pending.BatchID,
		Principal: "admin", Reason: "风险过高",
	}); err != nil {
		t.Fatalf("拒绝审批失败: %v", err)
	}
	in.ApprovalDecisions = map[string]bool{pending.ApprovalID: false}
	resumed, err := runner.Resume(context.Background(), in)
	if err != nil {
		t.Fatalf("拒绝后恢复失败: %v", err)
	}
	if resumed.Status != "completed" {
		t.Fatalf("拒绝后应正常收尾: %+v", resumed)
	}
	if transport.Calls != 0 {
		t.Fatal("审批被拒绝时禁止执行外部副作用")
	}
}

func toolCallsResponse(calls ...string) string {
	items := make([]string, 0, len(calls))
	for i, name := range calls {
		items = append(items, fmt.Sprintf(`{"id":"call_%d","type":"function","function":{"name":%q,"arguments":"{}"}}`, i+1, name))
	}
	return fmt.Sprintf(`{"model":"fake","choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"","tool_calls":[%s]}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`, strings.Join(items, ","))
}

// 一轮内多个写操作必须汇总成同一批次挂起，审批后逐个执行且各执行一次。
func TestRunnerBatchApprovalExecutesEachWriteOnce(t *testing.T) {
	f, c, transport, graph := newHarness(t)
	_, srv := newFakeLLM(t,
		toolCallsResponse("post_items", "post_users"),
		contentResponse("已完成：两个资源都已创建。"),
	)
	resolver := func(context.Context, string) (llm.ChatRequest, error) {
		return llm.ChatRequest{BaseURL: srv.URL, APIKey: "k", Model: "fake"}, nil
	}
	exec := execution.NewFacade(f, c, transport)
	runner := agent.NewRunner(llm.NewClient(), exec, f, resolver, nil)
	in := agent.Input{
		TaskRunID: "run-batch", SessionID: "s1", ProjectID: "p1", TraceID: "tr-batch",
		Graph: graph, UserMessage: "同时创建条目和用户",
		Principal:          contract.Principal{Subject: "lui-admin", Kind: "admin"},
		AccessibleRouteIDs: map[string]bool{"POST:/items": true, "POST:/users": true},
	}
	out, err := runner.Run(context.Background(), in)
	if err != nil {
		t.Fatalf("批量中断失败: %v", err)
	}
	if len(out.PendingWrites) != 2 {
		t.Fatalf("应产生两个待审批写入: %+v", out.PendingWrites)
	}
	if out.PendingWrites[0].BatchID != out.PendingWrites[1].BatchID {
		t.Fatal("同一轮的写入必须共享 batch_id")
	}
	if transport.Calls != 0 {
		t.Fatal("审批前不得执行任何写入")
	}
	decisions := map[string]bool{}
	for _, p := range out.PendingWrites {
		if _, err := exec.Approval.Decide(context.Background(), contract.ApprovalDecision{
			ApprovalID: p.ApprovalID, BatchID: p.BatchID,
			ApprovedIDs: []string{p.WriteID}, Principal: "admin",
		}); err != nil {
			t.Fatalf("批量审批失败: %v", err)
		}
		decisions[p.ApprovalID] = true
	}
	in.ApprovalDecisions = decisions
	resumed, err := runner.Resume(context.Background(), in)
	if err != nil {
		t.Fatalf("批量恢复失败: %v", err)
	}
	if resumed.Status != "completed" {
		t.Fatalf("批量恢复未完成: %+v", resumed)
	}
	if transport.Calls != 2 {
		t.Fatalf("两个写操作应各执行一次，实际 %d", transport.Calls)
	}
	// 已完成的检查点必须清理：同一任务不允许再次恢复出重复副作用。
	if _, err := runner.Resume(context.Background(), in); err == nil {
		t.Fatal("终态任务不应再接受恢复")
	}
}

// 流式/分页能力必须经统一门面的 Collect 通路：不碰普通传输适配器，
// 但同样产生 artifact、事件与审计。
func TestRunnerPaginatedCapabilityUsesCollectPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"items":[{"n":1},{"n":2}],"has_more":false}`)
	}))
	defer srv.Close()

	f := store.New(memory.New())
	c := clock.NewFake(time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC))
	if err := f.PutProject(context.Background(), store.Project{ID: "p1", Name: "P", Slug: "p", BaseURL: srv.URL}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	rv, err := contract.ComputeVersion("route_map", "fp-stream", []string{"GET:/events"}, 0.9, now)
	if err != nil {
		t.Fatal(err)
	}
	cv, err := contract.ComputeVersion("capability_graph", "fp-stream", []string{"cap-events"}, 0.9, now)
	if err != nil {
		t.Fatal(err)
	}
	artifact := contract.GraphArtifact{
		ProjectID: "p1",
		RouteMap: contract.RouteMap{
			Version: rv, ProjectID: "p1", BaseURL: srv.URL, SourceFingerprint: "fp-stream",
			Routes:       []contract.RouteInfo{{RouteID: "GET:/events", Method: "GET", Path: "/events"}},
			DiscoveredAt: now,
		},
		CapabilityGraph: contract.CapabilityGraph{
			Version: cv, ProjectID: "p1", RouteMapVersionID: rv.ID, GeneratedAt: now,
			Capabilities: []contract.Capability{{
				CapabilityID: "cap-events", RouteID: "GET:/events", Name: "拉取事件流",
				Safety: contract.SafetyReadonlySafe, Permission: contract.PermissionAuthenticated,
				ResponseMode: "paginated", Confidence: 0.9,
			}},
		},
	}
	if err := f.CommitGraph(context.Background(), artifact, now); err != nil {
		t.Fatal(err)
	}
	_, srvLLM := newFakeLLM(t,
		toolCallResponse("get_events", "{}"),
		contentResponse("已采集事件。"),
	)
	resolver := func(context.Context, string) (llm.ChatRequest, error) {
		return llm.ChatRequest{BaseURL: srvLLM.URL, APIKey: "k", Model: "fake"}, nil
	}
	transport := &execution.FakeTransport{}
	runner := agent.NewRunner(llm.NewClient(), execution.NewFacade(f, c, transport), f, resolver, nil)
	out, err := runner.Run(context.Background(), agent.Input{
		TaskRunID: "run-stream", SessionID: "s1", ProjectID: "p1", TraceID: "tr-stream",
		Graph: artifact, UserMessage: "拉取事件",
		Principal:          contract.Principal{Subject: "lui-admin", Kind: "admin", Scopes: []string{"*"}},
		AccessibleRouteIDs: map[string]bool{"GET:/events": true},
	})
	if err != nil {
		t.Fatalf("分页能力执行失败: %v", err)
	}
	if out.Status != "completed" {
		t.Fatalf("终态错误: %+v", out)
	}
	if transport.CallCount() != 0 {
		t.Fatal("分页能力不应走普通传输适配器")
	}
	if len(out.CollectedEvents) == 0 {
		t.Fatalf("缺少采集结果: %+v", out)
	}
	if len(out.Artifacts) == 0 || out.Artifacts[0].RouteID != "GET:/events" {
		t.Fatalf("采集未产生 artifact: %+v", out.Artifacts)
	}
}
