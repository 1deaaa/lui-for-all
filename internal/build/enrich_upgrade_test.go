package build_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lui-for-all/backend/internal/build"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/llm"
)

func fieldIndex(fields []contract.RequestField) map[string]contract.RequestField {
	out := make(map[string]contract.RequestField, len(fields))
	for _, f := range fields {
		out[f.Name] = f
	}
	return out
}

func fieldKeys(idx map[string]contract.RequestField) []string {
	keys := make([]string, 0, len(idx))
	for k := range idx {
		keys = append(keys, k)
	}
	return keys
}

func assertField(t *testing.T, idx map[string]contract.RequestField, name, typ string, required bool) {
	t.Helper()
	f, ok := idx[name]
	if !ok {
		t.Fatalf("缺少请求体字段 %q；实际字段 %v", name, fieldKeys(idx))
	}
	if f.Type != typ {
		t.Fatalf("字段 %q 类型错误：期望 %s，实际 %s（全部字段 %v）", name, typ, f.Type, fieldKeys(idx))
	}
	if f.Required != required {
		t.Fatalf("字段 %q 必填性错误：期望 %v，实际 %v", name, required, f.Required)
	}
}

// TestInferBodyFieldsSixLanguages 覆盖 6 语言专用提取器的真实类型与必填性推断。
func TestInferBodyFieldsSixLanguages(t *testing.T) {
	t.Run("python_fastapi_pydantic", func(t *testing.T) {
		code := `@app.post("/orders")
async def create_order(item: OrderItem, qty: int = 1, note: str = Body(...), user=Depends(current_user)):
    return item.name

class OrderItem(BaseModel):
    name: str
    price: float
    count: int = 0
    tags: list[str] = []
    active: bool = True
    meta: dict = Field(default_factory=dict)
`
		sn := build.RouteSnippet{Language: "python", Method: "POST", Path: "/orders", Code: code}
		idx := fieldIndex(build.InferBodyFieldsDetailed(sn))
		assertField(t, idx, "price", "float", true)
		assertField(t, idx, "count", "int", false)
		assertField(t, idx, "active", "bool", false)
		assertField(t, idx, "tags", "array", false)
		assertField(t, idx, "qty", "int", false)
		assertField(t, idx, "note", "str", true)
		assertField(t, idx, "meta", "object", false)
		if len(build.InferBodyFields(sn)) != len(build.InferBodyFieldsDetailed(sn)) {
			t.Fatal("InferBodyFields 未正确转发到 InferBodyFieldsDetailed")
		}
	})

	t.Run("typescript_javascript", func(t *testing.T) {
		code := `app.post('/orders', (req, res) => {
  const name = req.body.name;
  const { qty, note = 'x', tags = [] } = req.body;
  const schema = z.object({
    price: z.number(),
    active: z.boolean().optional(),
    count: z.number().int(),
    meta: z.object({}),
  });
  const joiSchema = Joi.object({
    email: Joi.string().required(),
    age: Joi.number(),
  });
});
`
		idx := fieldIndex(build.InferBodyFieldsDetailed(build.RouteSnippet{
			Language: "typescript", Method: "POST", Path: "/orders", Code: code,
		}))
		assertField(t, idx, "name", "str", true)
		assertField(t, idx, "qty", "str", true)
		assertField(t, idx, "note", "str", false)
		assertField(t, idx, "tags", "array", false)
		assertField(t, idx, "price", "float", true)
		assertField(t, idx, "active", "bool", false)
		assertField(t, idx, "count", "int", true)
		assertField(t, idx, "meta", "object", true)
		assertField(t, idx, "email", "str", true)
		assertField(t, idx, "age", "float", false)
	})

	t.Run("java_spring", func(t *testing.T) {
		code := `@PostMapping("/orders")
public Order create(@RequestBody CreateOrderDto dto) {
    String name = dto.getName();
    int qty = dto.getQty();
    boolean ok = dto.isActive();
    return new Order(name, qty);
}

class CreateOrderDto {
    private String name;
    private int qty;
    private double price;
    @NotNull
    private String email;
    private List<String> tags;
    private Map<String, Object> meta;
}
`
		idx := fieldIndex(build.InferBodyFieldsDetailed(build.RouteSnippet{
			Language: "java", Method: "POST", Path: "/orders", Code: code,
		}))
		assertField(t, idx, "name", "str", true)
		assertField(t, idx, "qty", "int", true)
		assertField(t, idx, "price", "float", true)
		assertField(t, idx, "email", "str", true)
		assertField(t, idx, "tags", "array", true)
		assertField(t, idx, "meta", "object", true)
		assertField(t, idx, "active", "bool", true)
	})

	t.Run("csharp_aspnet", func(t *testing.T) {
		code := `[HttpPost("/orders")]
public IActionResult Create([FromBody] CreateOrderRequest req) {
    var name = req.Name;
    return Ok(name);
}

public class CreateOrderRequest {
    public string Name { get; set; }
    public int Qty { get; set; }
    public bool Active { get; set; }
    [Required]
    public double Price { get; set; }
    public List<string> Tags { get; set; }
}
`
		idx := fieldIndex(build.InferBodyFieldsDetailed(build.RouteSnippet{
			Language: "csharp", Method: "POST", Path: "/orders", Code: code,
		}))
		assertField(t, idx, "name", "str", true)
		assertField(t, idx, "qty", "int", true)
		assertField(t, idx, "active", "bool", true)
		assertField(t, idx, "price", "float", true)
		assertField(t, idx, "tags", "array", true)
	})

	t.Run("go_gin", func(t *testing.T) {
		code := "func CreateOrder(c *gin.Context) {\n" +
			"    var req CreateOrderRequest\n" +
			"    if err := c.ShouldBindJSON(&req); err != nil { return }\n" +
			"    _ = req.Name\n" +
			"}\n\n" +
			"type CreateOrderRequest struct {\n" +
			"    Name   string         `json:\"name\" binding:\"required\"`\n" +
			"    Qty    int            `json:\"qty\"`\n" +
			"    Price  float64        `json:\"price\"`\n" +
			"    Active bool           `json:\"active\"`\n" +
			"    Tags   []string       `json:\"tags,omitempty\"`\n" +
			"    Meta   map[string]any `json:\"meta\"`\n" +
			"    Skip   string         `json:\"-\"`\n" +
			"}\n"
		idx := fieldIndex(build.InferBodyFieldsDetailed(build.RouteSnippet{
			Language: "go", Method: "POST", Path: "/orders", Code: code,
		}))
		assertField(t, idx, "name", "str", true)
		assertField(t, idx, "qty", "int", true)
		assertField(t, idx, "price", "float", true)
		assertField(t, idx, "active", "bool", true)
		assertField(t, idx, "tags", "array", false)
		assertField(t, idx, "meta", "object", true)
		if _, exists := idx["skip"]; exists {
			t.Fatal(`json:"-" 字段不应出现在请求体字段中`)
		}
	})

	t.Run("django", func(t *testing.T) {
		code := `def order_create(request):
    name = request.data.get("name")
    qty = request.data.get("qty", 0)
    active = request.POST.get("active", False)
    note = request.data["note"]
    token = request.POST["token"]
`
		idx := fieldIndex(build.InferBodyFieldsDetailed(build.RouteSnippet{
			Language: "python", AdapterName: "django_urlconf", Method: "POST", Path: "/orders", Code: code,
		}))
		assertField(t, idx, "name", "str", true)
		assertField(t, idx, "qty", "int", false)
		assertField(t, idx, "active", "bool", false)
		assertField(t, idx, "note", "str", true)
		assertField(t, idx, "token", "str", true)
	})

	t.Run("unlabeled_language_full_coverage", func(t *testing.T) {
		code := `func create(w http.ResponseWriter, r *http.Request) {
            title := req.body.title
            qty := req.body.quantity
            _ = request.data.get("note")
        }`
		idx := fieldIndex(build.InferBodyFieldsDetailed(build.RouteSnippet{
			Method: "POST", Path: "/orders", Code: code,
		}))
		assertField(t, idx, "title", "str", true)
		assertField(t, idx, "quantity", "str", true)
		for _, noise := range []string{"body", "get", "data", "request"} {
			if _, exists := idx[noise]; exists {
				t.Fatalf("语言关键字/访问器 %q 未被黑名单过滤", noise)
			}
		}
	})
}

// TestProjectDocsScanAndContext 覆盖 6 类文档扫描、确定性摘要 + 明确 error，
// 以及 LLM 可用时的全局上下文生成。
func TestProjectDocsScanAndContext(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# 订单中台\n提供订单创建、查询与履约能力。"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"order-service","version":"1.0.0"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	found, missing := build.ScanProjectDocs(dir)
	if len(found) != 2 || !containsString(found, "README.md") || !containsString(found, "package.json") {
		t.Fatalf("命中清单错误: found=%v missing=%v", found, missing)
	}
	if !containsString(missing, "README.txt") || !containsString(missing, "requirements.txt") ||
		!containsString(missing, "pom.xml") || !containsString(missing, "pyproject.toml") {
		t.Fatalf("缺失清单未显式登记: %v", missing)
	}

	// LLM 不可用：确定性摘要由文档原文组成，且必须返回明确 error。
	got, err := build.GenerateProjectContextFromSource(context.Background(), nil, nil, dir)
	if err == nil {
		t.Fatal("LLM 不可用时必须返回明确 error")
	}
	if got == "" {
		t.Fatal("绝不静默返回空串")
	}
	if !strings.Contains(got, "订单中台") || !strings.Contains(got, "order-service") {
		t.Fatalf("确定性摘要未包含文档原文: %q", got)
	}
	if !strings.Contains(got, "【项目文档扫描清单】") || !strings.Contains(got, "未命中") {
		t.Fatalf("返回值未注明扫描清单: %q", got)
	}

	// 路径不存在：同样带明确 error 与非空返回。
	missingPath := filepath.Join(dir, "not-exist")
	gotMissing, errMissing := build.GenerateProjectContextFromSource(context.Background(), nil, nil, missingPath)
	if errMissing == nil || gotMissing == "" {
		t.Fatalf("无效源码路径必须返回明确 error 与非空摘要: %q %v", gotMissing, errMissing)
	}

	// LLM 可用：生成带前缀的全局业务上下文，并显式带扫描清单。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := `{"choices":[{"message":{"content":"电商交易后台，核心能力是订单管理。"}}]}`
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	client := llm.NewClient()
	client.HTTP = srv.Client()
	resolver := func(context.Context, string) (llm.ChatRequest, error) {
		return llm.ChatRequest{BaseURL: srv.URL + "/v1", Model: "m"}, nil
	}
	aiCtx, aiErr := build.GenerateProjectContextFromSource(context.Background(), client, resolver, dir)
	if aiErr != nil {
		t.Fatalf("LLM 可用时不应返回错误: %v", aiErr)
	}
	if !strings.Contains(aiCtx, "【AI 提取的全局业务上下文】") || !strings.Contains(aiCtx, "电商交易后台") {
		t.Fatalf("AI 上下文内容错误: %q", aiCtx)
	}
	if !strings.Contains(aiCtx, "【项目文档扫描清单】") {
		t.Fatalf("AI 上下文未注明扫描清单: %q", aiCtx)
	}

	// 兼容入口：直接传 string 源码路径也能走扫描逻辑，便于主代理接线。
	compatCtx, compatErr := build.GenerateProjectContext(context.Background(), client, resolver, dir)
	if compatErr != nil || !strings.Contains(compatCtx, "【AI 提取的全局业务上下文】") {
		t.Fatalf("GenerateProjectContext(string) 派发失败: %q %v", compatCtx, compatErr)
	}
	if legacyCtx, legacyErr := build.GenerateProjectContext(context.Background(), client, resolver, []string{"订单系统"}); legacyErr != nil || !strings.Contains(legacyCtx, "【AI 提取的全局业务上下文】") {
		t.Fatalf("GenerateProjectContext([]string) 兼容失败: %q %v", legacyCtx, legacyErr)
	}
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// TestAnalyzeDetailedFailureReporting 覆盖单块失败不再静默：
// AnalysisReport.Failures、聚合 error、AnalyzeErrors、OnError 全部可用，
// 且 Results 仍保留完整规则基线。
func TestAnalyzeDetailedFailureReporting(t *testing.T) {
	routes := []contract.RouteInfo{
		{RouteID: "GET:/items", Method: "GET", Path: "/items", Parameters: []contract.Parameter{{Name: "page", In: "query", Type: "int"}}},
		{RouteID: "POST:/items", Method: "POST", Path: "/items"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"这不是合法 JSON"}}]}`))
	}))
	defer srv.Close()
	client := llm.NewClient()
	client.HTTP = srv.Client()
	resolver := func(context.Context, string) (llm.ChatRequest, error) {
		return llm.ChatRequest{BaseURL: srv.URL + "/v1", Model: "m"}, nil
	}
	analyzer := build.NewCapabilityAnalyzer(client, resolver)
	reported := []error{}
	analyzer.OnError = func(e error) { reported = append(reported, e) }

	report, err := analyzer.AnalyzeDetailed(context.Background(), routes,
		map[string]string{"GET:/items": "源码 A", "POST:/items": "源码 B"}, "全局业务上下文")
	if err == nil {
		t.Fatal("聚合 error 必须反映块失败")
	}
	if !report.HasFailures() || len(report.Failures) == 0 {
		t.Fatal("AnalysisReport.Failures 未收集单块失败")
	}
	if len(analyzer.AnalyzeErrors) != len(report.Failures) {
		t.Fatalf("AnalyzeErrors 未同步: %d vs %d", len(analyzer.AnalyzeErrors), len(report.Failures))
	}
	if len(reported) == 0 {
		t.Fatal("OnError 未上报块失败")
	}
	if len(report.Results) != len(routes) {
		t.Fatalf("失败块不得丢弃其余路由结果: %d", len(report.Results))
	}
	read := report.Results["GET:/items"]
	if read.SafetyLevel != "readonly_safe" || read.ResponseMode != "paginated" {
		t.Fatalf("规则基线丢失: %+v", read)
	}
	if len(read.BestModalities) == 0 || read.DataSensitivity == "" ||
		len(read.UserIntentExamples) == 0 || read.AIUsageGuidelines == "" || read.SourceCodeAnalysis == "" ||
		len(read.ParameterHints) == 0 {
		t.Fatalf("规则基线的增强字段不完整: %+v", read)
	}

	// 旧签名 Analyze 保持返回约定：结果始终可用，失败仍经 AnalyzeErrors 上报。
	legacy, legacyErr := analyzer.Analyze(context.Background(), routes, nil, "")
	if legacyErr != nil || len(legacy) != len(routes) {
		t.Fatalf("Analyze 兼容性被破坏: %d %v", len(legacy), legacyErr)
	}
	if len(analyzer.AnalyzeErrors) == 0 {
		t.Fatal("Analyze 未把块失败记录到 AnalyzeErrors")
	}
}

// TestCapabilityEnhancedFieldsJSON 覆盖 7 个新字段的 json tag、往返一致性、
// 旧 JSON 的零值兼容（WAL 回放）与 Validate 同步。
func TestCapabilityEnhancedFieldsJSON(t *testing.T) {
	capability := contract.Capability{
		CapabilityID:       "cap1",
		RouteID:            "GET:/x",
		Name:               "查询订单",
		Description:        "执行查询",
		Domain:             "order",
		Safety:             contract.SafetyReadonlySafe,
		Permission:         contract.PermissionAuthenticated,
		ResponseMode:       "instant",
		Summary:            "查询订单",
		UserIntentExamples: []string{"查一下我的订单", "订单列表"},
		BestModalities:     []string{"data_table", "text_block"},
		ParameterHints: []contract.ParameterHint{{
			Name: "page", Location: "query", Type: "int", Required: true,
			Description: "页码", Default: 1, Example: 2,
		}},
		AIUsageGuidelines:  "只读操作，无需确认",
		SourceCodeAnalysis: "AI 源码逻辑分析摘要",
		DataSensitivity:    "low",
	}
	data, err := json.Marshal(capability)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"summary", "user_intent_examples", "best_modalities", "parameter_hints",
		"ai_usage_guidelines", "source_code_analysis", "data_sensitivity",
	} {
		if _, ok := raw[key]; !ok {
			t.Fatalf("json tag %q 与原版不一致，序列化结果: %s", key, data)
		}
	}
	var decoded contract.Capability
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Summary != capability.Summary ||
		len(decoded.UserIntentExamples) != 2 || decoded.UserIntentExamples[0] != "查一下我的订单" ||
		len(decoded.BestModalities) != 2 || decoded.BestModalities[1] != "text_block" ||
		decoded.AIUsageGuidelines != capability.AIUsageGuidelines ||
		decoded.SourceCodeAnalysis != capability.SourceCodeAnalysis ||
		decoded.DataSensitivity != capability.DataSensitivity {
		t.Fatalf("新字段往返丢失: %+v", decoded)
	}
	if len(decoded.ParameterHints) != 1 {
		t.Fatalf("ParameterHints 往返丢失: %+v", decoded.ParameterHints)
	}
	hint := decoded.ParameterHints[0]
	if hint.Name != "page" || hint.Location != "query" || hint.Type != "int" || !hint.Required ||
		hint.Description != "页码" || hint.Default != float64(1) || hint.Example != float64(2) {
		t.Fatalf("ParameterHint 往返丢失: %+v", hint)
	}

	// 历史契约（不含新字段）回放后重新序列化，不得凭空多出新字段。
	legacyJSON := `{"capability_id":"cap1","route_id":"GET:/x","name":"x","description":"","domain":"order","safety":"readonly_safe","permission":"authenticated","requires_confirmation":false,"response_mode":"instant","evidence_refs":null,"confidence":0,"backed_by_routes":null,"policy_metadata":null}`
	var legacy contract.Capability
	if err := json.Unmarshal([]byte(legacyJSON), &legacy); err != nil {
		t.Fatal(err)
	}
	legacyData, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"summary", "user_intent_examples", "best_modalities", "parameter_hints",
		"ai_usage_guidelines", "source_code_analysis", "data_sensitivity",
	} {
		if strings.Contains(string(legacyData), `"`+key+`"`) {
			t.Fatalf("旧契约回放被新字段污染: %s", legacyData)
		}
	}

	// Validate 同步：零值合法、已知值合法、非法枚举被拒绝。
	if err := capability.Validate(); err != nil {
		t.Fatalf("合法增强字段被拒绝: %v", err)
	}
	if err := legacy.Validate(); err != nil {
		t.Fatalf("零值增强字段必须合法: %v", err)
	}
	capability.DataSensitivity = "bogus"
	if err := capability.Validate(); err == nil {
		t.Fatal("非法 data_sensitivity 未被拒绝")
	}

	version, err := contract.ComputeVersion("capability_graph", "fp", struct{}{}, 0.8, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	validCap := contract.Capability{CapabilityID: "cap1", RouteID: "GET:/x", Safety: contract.SafetyReadonlySafe, DataSensitivity: "high"}
	graph := contract.CapabilityGraph{
		Version: version, ProjectID: "p1", RouteMapVersionID: "rm1", GeneratedAt: time.Now(),
		Capabilities: []contract.Capability{validCap},
	}
	if err := graph.Validate(); err != nil {
		t.Fatalf("CapabilityGraph.Validate 未同步新字段校验: %v", err)
	}
	graph.Capabilities[0].DataSensitivity = "bogus"
	if err := graph.Validate(); err == nil {
		t.Fatal("CapabilityGraph.Validate 未拒绝非法增强字段")
	}
}
