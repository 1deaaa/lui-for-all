package build_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"lui-for-all/backend/internal/build"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/llm"
)

const richOpenAPI = `{
 "openapi":"3.1.0",
 "info":{"title":"富特性 API","version":"2.3.4"},
 "components":{
  "parameters":{"Page":{"name":"page","in":"query","schema":{"type":"integer"}}},
  "schemas":{
   "Base":{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]},
   "CreateReq":{"allOf":[{"$ref":"#/components/schemas/Base"},{"type":"object","properties":{"count":{"type":"integer"}},"required":["count"]}]},
   "Item":{"type":"object","properties":{"id":{"type":"string"}}}
  }
 },
 "paths":{
  "/items/{id}":{
   "parameters":[{"$ref":"#/components/parameters/Page"}],
   "get":{
    "operationId":"getItem","deprecated":true,
    "security":[{"bearerAuth":["read"]}],
    "parameters":[{"name":"id","in":"path","required":true,"schema":{"type":"string"}},{"name":"page","in":"query","schema":{"type":"integer","default":5}}],
    "responses":{"200":{"description":"ok","content":{"application/json":{"schema":{"$ref":"#/components/schemas/Item"}}}},"400":{"description":"sse","content":{"text/event-stream":{"schema":{"type":"string"}}}}}
   },
   "post":{
    "summary":"创建条目",
    "requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/CreateReq"}}}},
    "responses":{"201":{"description":"created"}}
   }
  }
 }
}`

func TestIngestOpenAPIFullFidelity(t *testing.T) {
	now := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	m, err := build.IngestOpenAPI([]byte(richOpenAPI), "p1", "http://target", "fp-rich", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Routes) != 2 {
		t.Fatalf("路由数错误: %d", len(m.Routes))
	}
	if m.PolicyMetadata["spec_version"] != "2.3.4" || m.PolicyMetadata["spec_flavor"] != "openapi-3.x" {
		t.Fatalf("spec 版本元数据缺失: %+v", m.PolicyMetadata)
	}
	var getRoute, postRoute contract.RouteInfo
	for _, r := range m.Routes {
		switch r.Method {
		case "GET":
			getRoute = r
		case "POST":
			postRoute = r
		}
	}
	if !getRoute.Deprecated {
		t.Fatal("deprecated 标志未透传")
	}
	if len(getRoute.Security) != 1 || getRoute.Security[0]["bearerAuth"] == nil {
		t.Fatalf("security 未透传: %+v", getRoute.Security)
	}
	if !getRoute.ResponseIsStreaming {
		t.Fatal("SSE 响应未识别")
	}
	params := map[string]contract.Parameter{}
	for _, p := range getRoute.Parameters {
		params[p.Name] = p
	}
	if len(params) != 2 || params["page"].Default != float64(5) {
		t.Fatalf("path_item/operation 参数合并与局部覆盖失败: %+v", params)
	}
	if !params["id"].Required {
		t.Fatal("path 参数必须强制 required")
	}
	if postRoute.RequestBodyRef != "CreateReq" {
		t.Fatalf("请求体 schema_ref 缺失: %q", postRoute.RequestBodyRef)
	}
	fields := map[string]bool{}
	for _, f := range postRoute.RequestBodyFields {
		fields[f.Name] = f.Required
	}
	if !fields["name"] || !fields["count"] {
		t.Fatalf("allOf 组合 schema 未展开: %+v", fields)
	}
	foundSchemaRef := false
	for _, resp := range getRoute.Responses {
		if resp.SchemaRef == "Item" {
			foundSchemaRef = true
		}
	}
	if !foundSchemaRef {
		t.Fatal("响应 schema_ref 未提取")
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("契约校验失败: %v", err)
	}
}

func TestRuleAnalysisAndDomainAndBodyInference(t *testing.T) {
	read := contract.RouteInfo{RouteID: "GET:/items", Method: "GET", Path: "/items", Parameters: []contract.Parameter{{Name: "page"}}}
	if a := build.RuleAnalysis(read); a.SafetyLevel != "readonly_safe" || a.ResponseMode != "paginated" {
		t.Fatalf("只读/分页规则错误: %+v", a)
	}
	stream := contract.RouteInfo{RouteID: "GET:/events", Method: "GET", Path: "/events", ResponseIsStreaming: true}
	if a := build.RuleAnalysis(stream); a.ResponseMode != "streaming" {
		t.Fatalf("流式规则错误: %+v", a)
	}
	write := contract.RouteInfo{RouteID: "DELETE:/admin/users", Method: "DELETE", Path: "/admin/users"}
	if a := build.RuleAnalysis(write); a.SafetyLevel != "critical" || !a.RequiresConfirmation {
		t.Fatalf("管理类删除规则错误: %+v", a)
	}
	if build.DomainOf("/api/orders/list") != "order" || build.DomainOf("/api/unknown") != "unknown" {
		t.Fatal("领域识别错误")
	}
	snippet := build.RouteSnippet{
		Method: "POST", Path: "/orders",
		Code: `func create(w http.ResponseWriter, r *http.Request) {
			title := req.body.title
			qty := req.body.quantity
			_ = request.data.get("note")
		}`,
	}
	fields := build.InferBodyFields(snippet)
	names := map[string]bool{}
	for _, f := range fields {
		names[f.Name] = true
	}
	if !names["title"] || !names["quantity"] {
		t.Fatalf("跨语言请求体字段推断失败: %+v", fields)
	}
}

func TestCapabilityAnalyzerRuleFallbackAndLLMOverride(t *testing.T) {
	routes := []contract.RouteInfo{
		{RouteID: "GET:/items", Method: "GET", Path: "/items", Summary: "列出条目"},
		{RouteID: "POST:/items", Method: "POST", Path: "/items", Summary: "创建条目"},
	}
	analyzer := build.NewCapabilityAnalyzer(nil, nil)
	fallback, err := analyzer.Analyze(context.Background(), routes, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(fallback) != 2 || fallback["GET:/items"].SafetyLevel != "readonly_safe" {
		t.Fatalf("规则兜底失败: %+v", fallback)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		analyses := `{"analyses":[
		  {"route_id":"GET:/items","summary":"查询清单","domain":"content","safety_level":"readonly_sensitive","requires_confirmation":false,"usage_note":"x","response_mode":"paginated"},
		  {"route_id":"FAKE:/invented","summary":"编造","domain":"unknown","safety_level":"readonly_safe","requires_confirmation":false,"usage_note":"","response_mode":"instant"}
		]}`
		payload, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": analyses}}},
		})
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	client := llm.NewClient()
	client.HTTP = srv.Client()
	resolver := func(context.Context, string) (llm.ChatRequest, error) {
		return llm.ChatRequest{BaseURL: srv.URL + "/v1", Model: "m"}, nil
	}
	analyzer = build.NewCapabilityAnalyzer(client, resolver)
	var rawChunks int
	analyzer.RawSink = func(int, string) { rawChunks++ }
	result, err := analyzer.Analyze(context.Background(), routes, nil, "全局上下文")
	if err != nil {
		t.Fatal(err)
	}
	if result["GET:/items"].ResponseMode != "paginated" || result["GET:/items"].Summary != "查询清单" {
		t.Fatalf("LLM 分析未覆盖规则结果: %+v", result["GET:/items"])
	}
	if _, exists := result["FAKE:/invented"]; exists {
		t.Fatal("严禁接受 LLM 编造的 route_id")
	}
	if result["POST:/items"].SafetyLevel == "" {
		t.Fatal("未被 LLM 覆盖的路由应保留规则兜底")
	}
	if rawChunks == 0 {
		t.Fatal("原始输出回调未触发")
	}
	if ctx, err := build.GenerateProjectContext(context.Background(), client, resolver, nil); err != nil || ctx != "" {
		t.Fatalf("无文档时不应生成上下文: %q %v", ctx, err)
	}
	contextText, err := build.GenerateProjectContext(context.Background(), client, resolver, []string{"订单系统", strings.Repeat("x", 20)})
	if err != nil || !strings.Contains(contextText, "【AI 提取的全局业务上下文】") {
		t.Fatalf("全局上下文生成失败: %q %v", contextText, err)
	}
}
