package build_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lui-for-all/backend/internal/build"
	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/store"
	"lui-for-all/backend/internal/store/memory"
)

const sampleOpenAPI = `{
  "openapi": "3.0.0",
  "info": {"title": "示例系统", "version": "1.0.0"},
  "paths": {
    "/users/{id}": {
      "get": {
        "operationId": "getUser",
        "summary": "读取用户",
        "parameters": [{"$ref": "#/components/parameters/IdPath"}],
        "responses": {"200": {"description": "ok", "content": {"application/json": {"schema": {"$ref": "#/components/schemas/User"}}}}}
      },
      "post": {
        "operationId": "createUser",
        "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/CreateUser"}}}},
        "responses": {"201": {"description": "created"}}
      }
    }
  },
  "components": {
    "parameters": {"IdPath": {"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}},
    "schemas": {
      "User": {"type": "object", "properties": {"id": {"type": "string"}}},
      "CreateUser": {"type": "object", "required": ["name"], "properties": {"name": {"type": "string"}}}
    }
  }
}`

func newService(t *testing.T) (*build.Service, *store.Facade, *clock.Fake) {
	t.Helper()
	f := store.New(memory.New())
	c := clock.NewFake(time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC))
	return build.NewService(f, c), f, c
}

func readFixture(t *testing.T, name string) build.SourceFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return build.SourceFile{Path: name, Content: string(raw)}
}

func TestDefaultRegistryCoversSixFrameworks(t *testing.T) {
	names := build.DefaultRegistry().Names()
	if len(names) != 6 {
		t.Fatalf("应有 6 个适配器，实际 %d: %v", len(names), names)
	}
	joined := strings.Join(names, ",")
	for _, want := range []string{"django_urlconf", "python_decorator", "nodejs_typescript", "java_spring", "aspnet_core", "go_web"} {
		if !strings.Contains(joined, want) {
			t.Errorf("缺少适配器 %s", want)
		}
	}
}

func TestSevenFrameworkSamplesAreDiscovered(t *testing.T) {
	cases := []struct {
		file   string
		wantID string
	}{
		{"fastapi_app.py", "GET:/users"},
		{"django_urls.py", "GET:/orders"},
		{"express_app.ts", "GET:/products"},
		{"spring_controller.java", "GET:/products"},
		{"aspnet_controller.cs", "GET:/orders"},
		{"go_routes.go", "GET:/ping"},
		{"flask_app.py", "GET:/health"},
	}
	registry := build.DefaultRegistry()
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			file := readFixture(t, tc.file)
			adapter, ok := registry.Select(context.Background(), file)
			if !ok {
				t.Fatalf("没有适配器能处理 %s", tc.file)
			}
			snippets, err := adapter.Extract(context.Background(), []build.SourceFile{file})
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, s := range snippets {
				if s.RouteID() == tc.wantID {
					found = true
				}
				if s.StartLine <= 0 || s.Code == "" || s.Evidence["rule"] == "" {
					t.Fatalf("语法定位证据不完整: %+v", s)
				}
			}
			if !found {
				t.Fatalf("未发现路由 %s，实际: %+v", tc.wantID, snippets)
			}
		})
	}
}

func TestExtractorHandlesMixedFrameworkProject(t *testing.T) {
	files := []build.SourceFile{}
	for _, name := range []string{"fastapi_app.py", "django_urls.py", "express_app.ts", "spring_controller.java", "aspnet_controller.cs", "go_routes.go", "flask_app.py"} {
		files = append(files, readFixture(t, name))
	}
	extractor := &build.Extractor{Registry: build.DefaultRegistry()}
	snippets, err := extractor.Extract(context.Background(), build.SourceRef{Root: "testdata", Files: files})
	if err != nil {
		t.Fatal(err)
	}
	if len(snippets) < 12 {
		t.Fatalf("混合框架项目发现路由过少: %d", len(snippets))
	}
	seen := map[string]bool{}
	for _, s := range snippets {
		if s.AdapterName == "" || s.Language == "" {
			t.Fatalf("片段缺少定位信息: %+v", s)
		}
		seen[s.AdapterName] = true
	}
	if len(seen) < 5 {
		t.Fatalf("按文件选择适配器未生效，仅命中 %d 类", len(seen))
	}
}

type fakeCandidate struct {
	domain string
	safety contract.SafetyLevel
}

func (f fakeCandidate) Candidate(ctx context.Context, s build.RouteSnippet) (build.SemanticEvidence, error) {
	return build.SemanticEvidence{
		Domain: f.domain, Safety: f.safety, Confidence: 0.99,
		Refs: []contract.EvidenceRef{{Type: "llm_candidate", Source: "fake", Confidence: 0.9}},
	}, nil
}

func TestSemanticSeparationAndLLMSafetyIsIgnored(t *testing.T) {
	ctx := context.Background()
	provider := build.RuleSemanticProvider{}
	a := build.RouteSnippet{AdapterName: "python_decorator", Method: "GET", Path: "/public", FilePath: "a.py"}
	b := build.RouteSnippet{AdapterName: "go_web", Method: "GET", Path: "/public", FilePath: "b.go"}
	ea, err := provider.Interpret(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	eb, err := provider.Interpret(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if ea.Safety != eb.Safety || ea.Domain != eb.Domain {
		t.Fatal("语义解释不得按适配器名称分支")
	}
	composite := build.CompositeProvider{Rule: provider, Candidate: fakeCandidate{domain: "billing", safety: contract.SafetyCritical}}
	merged, err := composite.Interpret(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if merged.Safety != contract.SafetyReadonlySafe {
		t.Fatalf("LLM 自报安全等级必须被忽略，实际 %s", merged.Safety)
	}
	if merged.Domain != "billing" {
		t.Fatalf("LLM 候选领域未采纳: %s", merged.Domain)
	}
	if len(merged.Refs) != 2 {
		t.Fatal("候选证据未合并")
	}
	critical, _ := provider.Interpret(ctx, build.RouteSnippet{Method: "DELETE", Path: "/admin/purge"})
	if critical.Safety != contract.SafetyCritical {
		t.Fatalf("危险写操作应判定 CRITICAL，实际 %s", critical.Safety)
	}
}

func TestIngestOpenAPIPreservesFullContract(t *testing.T) {
	m, err := build.IngestOpenAPI([]byte(sampleOpenAPI), "p1", "http://api", "fp-1", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("契约不合法: %v", err)
	}
	if len(m.Routes) != 2 {
		t.Fatalf("应发现 2 个路由，实际 %d", len(m.Routes))
	}
	get, ok := m.Find("GET:/users/{id}")
	if !ok {
		t.Fatal("GET 路由缺失")
	}
	if len(get.Parameters) != 1 || get.Parameters[0].Name != "id" || get.Parameters[0].In != "path" || !get.Parameters[0].Required {
		t.Fatalf("$ref 参数解析失败: %+v", get.Parameters)
	}
	if len(get.Responses) != 1 || get.Responses[0].StatusCode != 200 || get.Responses[0].Schema["type"] != "object" {
		t.Fatalf("响应规格丢失: %+v", get.Responses)
	}
	post, _ := m.Find("POST:/users/{id}")
	if len(post.RequestBodyFields) != 1 || post.RequestBodyFields[0].Name != "name" || !post.RequestBodyFields[0].Required {
		t.Fatalf("请求体字段丢失: %+v", post.RequestBodyFields)
	}
	if m.Version.Confidence != 0.95 || len(m.EvidenceRefs) == 0 {
		t.Fatal("置信度或证据引用缺失")
	}
	again, _ := build.IngestOpenAPI([]byte(sampleOpenAPI), "p1", "http://api", "fp-1", time.Now().Add(time.Hour))
	if again.Version.Hash != m.Version.Hash {
		t.Fatal("同一来源重建后内容哈希必须稳定")
	}
	if again.Version.ID == m.Version.ID {
		t.Fatal("版本 ID 必须全局唯一")
	}
}

func TestDiscoverPublishesStableVersionAndRecordsAliases(t *testing.T) {
	svc, f, c := newService(t)
	ctx := context.Background()
	err := f.PutProject(ctx, store.Project{ID: "p1", Name: "P", Slug: "p"})
	if err != nil {
		t.Fatal(err)
	}
	req := build.DiscoverRequest{ProjectID: "p1", BaseURL: "http://api", OpenAPI: []byte(sampleOpenAPI)}
	first, err := svc.Discover(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	c.Advance(time.Minute)
	second, err := svc.Discover(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if first.RouteMap.Version.Hash != second.RouteMap.Version.Hash {
		t.Fatal("重建同一来源必须得到相同内容哈希")
	}
	if first.RouteMap.Version.ID == second.RouteMap.Version.ID {
		t.Fatal("版本 ID 不可复用")
	}
	active, err := svc.GetActiveGraph(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	if active.RouteMap.Version.ID != second.RouteMap.Version.ID || !active.Active {
		t.Fatal("active 未切换到新版本")
	}
	if len(active.RouteMap.Routes[0].Parameters) != 1 {
		t.Fatal("完整回读丢失参数")
	}
	// 把 GET 改成 PUT（路径不变）应产生显式的身份迁移关系。
	changed := strings.Replace(sampleOpenAPI, `"get": {`, `"put": {`, 1)
	third, err := svc.Discover(ctx, build.DiscoverRequest{ProjectID: "p1", BaseURL: "http://api", OpenAPI: []byte(changed)})
	if err != nil {
		t.Fatal(err)
	}
	if len(third.RouteMap.Aliases) == 0 {
		t.Fatal("路由身份变化未生成别名/失效关系")
	}
	foundMigration := false
	for _, a := range third.RouteMap.Aliases {
		if a.Reason == "route_identity_migration" && a.ToID != "" {
			foundMigration = true
		}
	}
	if !foundMigration {
		t.Fatalf("未生成同路径的迁移别名: %+v", third.RouteMap.Aliases)
	}
}

func TestDiscoverFromASTBuildsCapabilities(t *testing.T) {
	svc, f, _ := newService(t)
	ctx := context.Background()
	_ = f.PutProject(ctx, store.Project{ID: "p1", Name: "P", Slug: "p"})
	artifact, err := svc.Discover(ctx, build.DiscoverRequest{
		ProjectID: "p1", BaseURL: "http://api", SourcePath: "testdata",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(artifact.RouteMap.Routes) < 10 {
		t.Fatalf("AST 发现路由过少: %d", len(artifact.RouteMap.Routes))
	}
	if len(artifact.CapabilityGraph.Capabilities) != len(artifact.RouteMap.Routes) {
		t.Fatal("能力数量与路由数量不一致")
	}
	for _, cap := range artifact.CapabilityGraph.Capabilities {
		if !strings.HasPrefix(cap.CapabilityID, "cap_") {
			t.Fatalf("capability_id 必须是稳定合成键: %s", cap.CapabilityID)
		}
		if len(cap.EvidenceRefs) == 0 || cap.Confidence <= 0 {
			t.Fatalf("能力证据或置信度缺失: %+v", cap)
		}
	}
	if artifact.CapabilityGraph.RouteMapVersionID != artifact.RouteMap.Version.ID {
		t.Fatal("能力图谱未绑定本次 RouteMap 版本")
	}
}
