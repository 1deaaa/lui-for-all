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

	"lui-for-all/backend/internal/build"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/llm"
	"lui-for-all/backend/internal/store"
)

// 多行装饰器 + router 前缀 + 函数体内的请求体字段。
const prefixedFastAPI = `from fastapi import APIRouter

router = APIRouter(
    prefix="/api/v1",
)

@router.post(
    "/users",
    response_model=dict,
)
async def create_user(payload: dict):
    name = request.data.get("name")
    nickname = request.data.get("nickname")
    return {"id": 1}
`

const prefixedSpring = `@RestController
@RequestMapping("/api/v2")
public class UserController {

    @GetMapping("/users/{id}")
    public String get() {
        return "ok";
    }
}
`

const prefixedGo = `package main

import "github.com/gin-gonic/gin"

func main() {
	r := gin.Default()
	api := r.Group("/api/v3")
	api.GET("/items", list)
}

func list(c *gin.Context) {
	var req Item
	_ = c.ShouldBindJSON(&req)
}
`

// extractOne 用默认注册表扫描单个内联文件。
func extractOne(t *testing.T, name, content string) []build.RouteSnippet {
	t.Helper()
	file := build.SourceFile{Path: name, Content: content}
	registry := build.DefaultRegistry()
	adapter, ok := registry.Select(context.Background(), file)
	if !ok {
		t.Fatalf("%s 没有匹配的适配器", name)
	}
	out, err := adapter.Extract(context.Background(), []build.SourceFile{file})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestStructuredSnippetsCarryFullDeclBody 锁住「不再只有一行」：
// 请求体字段推断与 LLM 上下文都依赖完整函数体。
func TestStructuredSnippetsCarryFullDeclBody(t *testing.T) {
	cases := []struct {
		file, wantID string
		wantText     []string
	}{
		{"fastapi_app.py", "GET:/users", []string{"@app.get", "def list_users", `return {"items": []}`}},
		{"spring_controller.java", "GET:/products", []string{"@GetMapping", "public String list", `return "ok"`}},
		{"aspnet_controller.cs", "GET:/orders", []string{"[HttpGet", "=> Ok()"}},
		{"flask_app.py", "GET:/health", []string{"@bp.get", "def health"}},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			file := readFixture(t, tc.file)
			registry := build.DefaultRegistry()
			adapter, ok := registry.Select(context.Background(), file)
			if !ok {
				t.Fatal("没有匹配的适配器")
			}
			snips, err := adapter.Extract(context.Background(), []build.SourceFile{file})
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range snips {
				if s.RouteID() != tc.wantID {
					continue
				}
				for _, want := range tc.wantText {
					if !strings.Contains(s.Code, want) {
						t.Errorf("片段缺少 %q:\n%s", want, s.Code)
					}
				}
				if s.EndLine <= s.StartLine {
					t.Errorf("片段未覆盖多行: L%d-%d", s.StartLine, s.EndLine)
				}
				return
			}
			t.Fatalf("未发现 %s，实际 %+v", tc.wantID, snips)
		})
	}
}

func TestFrameworkPrefixesAreApplied(t *testing.T) {
	cases := []struct {
		file, content, wantID string
		wantCode              []string
	}{
		{"api.py", prefixedFastAPI, "POST:/api/v1/users", []string{"async def create_user", `request.data.get("name")`}},
		{"UserController.java", prefixedSpring, "GET:/api/v2/users/{id}", []string{"public String get"}},
		{"routes.go", prefixedGo, "GET:/api/v3/items", []string{"ShouldBindJSON"}},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			snips := extractOne(t, tc.file, tc.content)
			for _, s := range snips {
				if s.RouteID() != tc.wantID {
					continue
				}
				for _, want := range tc.wantCode {
					if !strings.Contains(s.Code, want) {
						t.Errorf("片段缺少 %q:\n%s", want, s.Code)
					}
				}
				if s.Evidence["prefix"] == "" {
					t.Error("片段未记录命中的路径前缀")
				}
				return
			}
			t.Fatalf("未发现 %s，实际 %+v", tc.wantID, snips)
		})
	}
}

// TestDjangoIncludeGraphSpansFiles 对应原版 DjangoUrlconfAdapter.walk_urlconf：
// include() 的前缀必须跨文件累积，view 函数体必须回到片段里。
func TestDjangoIncludeGraphSpansFiles(t *testing.T) {
	src := build.SourceRef{Root: "fixture", Files: []build.SourceFile{
		{Path: "proj/urls.py", Language: "python", Content: `from django.urls import path, include
from . import views

urlpatterns = [
    path("api/v1/", include("shop.urls")),
    path("health/", views.health),
]
`},
		{Path: "proj/shop/urls.py", Language: "python", Content: `from django.urls import path
from . import views

urlpatterns = [
    path("orders/", views.order_list, methods=["GET"]),
    path("orders/", views.order_create, methods=["POST"]),
]
`},
		{Path: "proj/shop/views.py", Language: "python", Content: `def order_list(request):
    return []

def order_create(request):
    title = request.data.get("title")
    return {"id": 1}
`},
	}}
	out, err := (&build.Extractor{Registry: build.DefaultRegistry()}).Extract(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, s := range out {
		want[s.RouteID()] = true
		if strings.Contains(s.RouteID(), "orders") && !strings.Contains(s.Code, "def order_") {
			t.Errorf("%s 未带回 view 函数体:\n%s", s.RouteID(), s.Code)
		}
	}
	for _, id := range []string{"GET:/api/v1/orders", "POST:/api/v1/orders", "GET:/health"} {
		if !want[id] {
			t.Errorf("include 递归缺少 %s，实际 %v", id, want)
		}
	}
}

func writeSourceDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func prepareProject(t *testing.T, f *store.Facade, id string) {
	t.Helper()
	if err := f.PutProject(context.Background(), store.Project{ID: id, Name: id, Slug: id}); err != nil {
		t.Fatal(err)
	}
}

// TestASTDiscoveryInfersFieldsAndSemantics 锁住此前两处断链：
// InferBodyFields 与 CapabilityAnalyzer 现在真的进入 Discover 链路。
func TestASTDiscoveryInfersFieldsAndSemantics(t *testing.T) {
	svc, f, _ := newService(t)
	prepareProject(t, f, "ast-sem")
	dir := writeSourceDir(t, map[string]string{"api.py": prefixedFastAPI})
	artifact, err := svc.Discover(context.Background(), build.DiscoverRequest{
		ProjectID: "ast-sem", BaseURL: "http://api", SourcePath: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(artifact.RouteMap.Routes) != 1 {
		t.Fatalf("路由数 = %d, 期望 1", len(artifact.RouteMap.Routes))
	}
	r := artifact.RouteMap.Routes[0]
	if r.RouteID != "POST:/api/v1/users" {
		t.Fatalf("route_id = %s", r.RouteID)
	}
	fields := map[string]bool{}
	for _, fld := range r.RequestBodyFields {
		fields[fld.Name] = true
	}
	if !fields["name"] || !fields["nickname"] {
		t.Fatalf("请求体字段未从函数体推断: %+v", r.RequestBodyFields)
	}
	cap := artifact.CapabilityGraph.Capabilities[0]
	if cap.PolicyMetadata["semantic_summary"] == nil || cap.Description == "" {
		t.Fatalf("语义分析未接入能力图谱: %+v", cap)
	}
}

// TestOpenAPIPlusSourceMergesCodeEvidence 验证双证据模式：
// OpenAPI 定结构，源码补字段与 code_scan 证据，且版本 hash 随内容重算。
func TestOpenAPIPlusSourceMergesCodeEvidence(t *testing.T) {
	svc, f, _ := newService(t)
	prepareProject(t, f, "dual")
	base, err := svc.Discover(context.Background(), build.DiscoverRequest{
		ProjectID: "dual", BaseURL: "http://api", OpenAPI: []byte(sampleOpenAPI),
	})
	if err != nil {
		t.Fatal(err)
	}
	prepareProject(t, f, "dual")
	dir := writeSourceDir(t, map[string]string{"api.py": `from fastapi import FastAPI
app = FastAPI()

@app.post("/users/{id}")
def update_user(id: str):
    nickname = request.data.get("nickname")
    return {"ok": True}
`})
	merged, err := svc.Discover(context.Background(), build.DiscoverRequest{
		ProjectID: "dual", BaseURL: "http://api", OpenAPI: []byte(sampleOpenAPI), SourcePath: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	post := findRoute(t, merged.RouteMap.Routes, "POST:/users/{id}")
	if !hasEvidence(post, "code_scan") {
		t.Fatalf("源码证据未并入 OpenAPI 契约: %+v", post.EvidenceRefs)
	}
	foundField := false
	for _, fld := range post.RequestBodyFields {
		if fld.Name == "nickname" {
			foundField = true
		}
	}
	if !foundField {
		t.Fatalf("源码推断的请求体字段未并入: %+v", post.RequestBodyFields)
	}
	if merged.RouteMap.Version.Hash == base.RouteMap.Version.Hash {
		t.Fatal("内容变了但版本 hash 未重算")
	}
}

func findRoute(t *testing.T, routes []structRouteInfo, id string) structRouteInfo {
	t.Helper()
	for _, r := range routes {
		if r.RouteID == id {
			return r
		}
	}
	t.Fatalf("未找到路由 %s", id)
	return structRouteInfo{}
}

// 用真实 contract 类型，避免为测试另造一套结构。
type structRouteInfo = contract.RouteInfo

func hasEvidence(r structRouteInfo, typ string) bool {
	for _, e := range r.EvidenceRefs {
		if e.Type == typ {
			return true
		}
	}
	return false
}

// TestAnalyzerCannotOverrideSafety 是安全回归：LLM 可以改描述性字段，
// 但绝不能把一条写操作自报成只读来绕过审批（AGENTS.md 2.3）。
func TestAnalyzerCannotOverrideSafety(t *testing.T) {
	var analyses []map[string]any

	baselineSvc, baselineStore, _ := newService(t)
	prepareProject(t, baselineStore, "safe-base")
	base, err := baselineSvc.Discover(context.Background(), build.DiscoverRequest{
		ProjectID: "safe-base", BaseURL: "http://api", OpenAPI: []byte(sampleOpenAPI),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range base.RouteMap.Routes {
		analyses = append(analyses, map[string]any{
			"route_id": r.RouteID, "summary": "LLM 摘要", "domain": "finance",
			"safety_level": "readonly_safe", "requires_confirmation": false,
			"usage_note": "LLM 说明", "response_mode": "streaming",
		})
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload := map[string]any{
			"id": "fake", "object": "chat.completion", "model": "fake",
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": string(mustJSON(t, map[string]any{"analyses": analyses}))},
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mustJSON(t, payload))
	}))
	defer srv.Close()

	client := llm.NewClient()
	client.HTTP = srv.Client()
	resolver := func(context.Context, string) (llm.ChatRequest, error) {
		return llm.ChatRequest{BaseURL: srv.URL + "/v1", APIKey: "k", Model: "fake"}, nil
	}

	svc, f, _ := newService(t)
	svc.Analyzer = build.NewCapabilityAnalyzer(client, resolver)
	prepareProject(t, f, "safe-llm")
	got, err := svc.Discover(context.Background(), build.DiscoverRequest{
		ProjectID: "safe-llm", BaseURL: "http://api", OpenAPI: []byte(sampleOpenAPI),
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, cap := range got.CapabilityGraph.Capabilities {
		want := base.CapabilityGraph.Capabilities[i]
		if cap.Safety != want.Safety || cap.Permission != want.Permission ||
			cap.RequiresConfirmation != want.RequiresConfirmation {
			t.Errorf("%s 安全策略被 LLM 覆盖: %+v -> %+v", cap.RouteID, want, cap)
		}
		if cap.Domain != "finance" || cap.PolicyMetadata["semantic_summary"] != "LLM 摘要" ||
			cap.ResponseMode != "streaming" {
			t.Errorf("%s 描述性字段未采用 LLM 候选: %+v", cap.RouteID, cap)
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
