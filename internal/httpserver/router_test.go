package httpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lui-for-all/backend/internal/app"
	"lui-for-all/backend/internal/build"
	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/config"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/execution"
	"lui-for-all/backend/internal/httpserver"
	"lui-for-all/backend/internal/llm"
	"lui-for-all/backend/internal/matchbox"
	"lui-for-all/backend/internal/mcp"
	"lui-for-all/backend/internal/store"
	"lui-for-all/backend/internal/store/memory"
)

const readOnlyOpenAPI = `{
 "openapi":"3.0.0","info":{"title":"HTTP 测试","version":"1"},
 "paths":{"/items":{"get":{"operationId":"listItems","responses":{"200":{"description":"ok"}}}}}
}`

const writeOnlyOpenAPI = `{
 "openapi":"3.0.0","info":{"title":"HTTP 写入测试","version":"1"},
 "paths":{"/items":{"post":{"operationId":"createItem","responses":{"201":{"description":"ok"}}}}}
}`

type harness struct {
	ts        *httptest.Server
	cfg       *config.Config
	srv       *httpserver.Server
	app       *app.Service
	store     *store.Facade
	transport *execution.FakeTransport
	mgr       *matchbox.Manager
	adminTok  string
	userTok   string
}

// fakeLLMTransport 模拟 OpenAI 兼容上游：/models、/chat/completions（含 SSE）、
// /embeddings。让端点测试走真实的探测/测速代码路径，而不是常量占位。
type fakeLLMTransport struct{}

func (fakeLLMTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	path := req.URL.Path
	body := `{}`
	contentType := "application/json"
	switch {
	case strings.HasSuffix(path, "/models"):
		body = `{"data":[{"id":"fake-model","max_model_context":8192,"max_output_tokens":2048}]}`
	case strings.HasSuffix(path, "/embeddings"):
		body = `{"data":[{"embedding":[0.1,0.2,0.3,0.4]}]}`
	case strings.HasSuffix(path, "/chat/completions"):
		raw, _ := io.ReadAll(req.Body)
		if bytes.Contains(raw, []byte(`"stream":true`)) {
			contentType = "text/event-stream"
			body = "data: {\"choices\":[{\"delta\":{\"content\":\"你好\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{\"content\":\"，世界\"}},\"finish_reason\":\"stop\"],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2}}\n\n" +
				"data: [DONE]\n\n"
		} else {
			body = `{"model":"fake-model","choices":[{"message":{"content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`
		}
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{contentType}},
		Request:    req,
	}, nil
}

func newHarness(t *testing.T, openapi string) *harness {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{
		AppName: "LUI-for-All", JWTSecret: "test-secret",
		WorkspaceDir: dir, FrontendDistDir: filepath.Join(dir, "dist"),
		BackendForTestDir:    filepath.Join(dir, "fixtures"),
		SampleFastAPIBaseURL: "http://sample-fastapi:8010",
		SampleNodeBaseURL:    "http://sample-node:8020",
		Port:                 "6689", SafetyDefaultAction: "confirm",
		DBPath: filepath.Join(dir, "lui.db"), CheckpointDBPath: filepath.Join(dir, "checkpoints.db"),
	}
	f := store.New(memory.New())
	c := clock.NewFake(time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC))
	transport := &execution.FakeTransport{Response: execution.TransportResponse{
		Status: 200, Body: map[string]any{"items": []any{}},
	}}
	a := app.NewService(f, c, transport)
	auth := &app.AuthService{Config: cfg, Store: f, Clock: c}
	mcpSrv := &mcp.Server{App: a, Token: "mcp-token", Clock: c}
	httpSrv := httpserver.NewServer(a, auth, cfg, mcpSrv, c)
	mgr, err := matchbox.New(matchbox.Options{
		Store:     matchbox.NewInMemoryStore(nil),
		MasterKey: "test-master-key-12345",
		Now:       c.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.InitializeDefaults(); err != nil {
		t.Fatal(err)
	}
	httpSrv.WithLLM(mgr, llm.NewClient(), &http.Client{Transport: fakeLLMTransport{}}, nil)
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)
	h := &harness{ts: ts, cfg: cfg, srv: httpSrv, app: a, store: f, transport: transport, mgr: mgr}
	ctx := context.Background()
	if _, err := a.EnsureProject(ctx, store.Project{ID: "p1", Name: "项目一", Slug: "p1", BaseURL: "http://target"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Discover(ctx, build.DiscoverRequest{ProjectID: "p1", BaseURL: "http://target", OpenAPI: []byte(openapi)}); err != nil {
		t.Fatal(err)
	}
	h.adminTok, err = auth.IssueToken("lui-admin", "admin", "", "", "", "*", 0)
	if err != nil {
		t.Fatal(err)
	}
	h.userTok, err = auth.IssueToken("lui-user", "user", "p1", "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *harness) do(t *testing.T, method, path string, body any, token string) (int, string) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.ts.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func TestRoutesContractCovers87Endpoints(t *testing.T) {
	routes := httpserver.Routes()
	if len(routes) != 90 {
		t.Fatalf("端点总数应为 90（87 业务 + 3 文档），实际 %d", len(routes))
	}
	seen := map[string]bool{}
	legacy := 0
	for _, r := range routes {
		key := r.Method + " " + r.Pattern
		if seen[key] {
			t.Fatalf("重复路由 %s", key)
		}
		seen[key] = true
		if strings.HasPrefix(r.Pattern, "/api/sessions") {
			legacy++
		}
		if r.Method == "" || r.Name == "" || r.Auth == "" {
			t.Fatalf("路由元数据缺失: %+v", r)
		}
	}
	if legacy != 11 {
		t.Fatalf("legacy sessions 端点应为 11 个，实际 %d", legacy)
	}
	if !seen["GET /health"] || !seen["POST /api/chat/stream"] || !seen["GET /{full_path...}"] {
		t.Fatal("关键契约路由缺失")
	}
}

func TestHealthResponseIsLiteral(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	status, body := h.do(t, http.MethodGet, "/health", nil, "")
	if status != http.StatusOK {
		t.Fatalf("/health 返回 %d", status)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	if out["status"] != "healthy" || out["name"] != "LUI-for-All" || out["version"] != "0.1.0" {
		t.Fatalf("/health 契约被改动: %s", body)
	}
}

func TestAuthFlowAndWhitelist(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	status, body := h.do(t, http.MethodGet, "/api/auth/status", nil, "")
	if status != http.StatusOK || !strings.Contains(body, `"initialized":false`) {
		t.Fatalf("认证状态端点异常: %d %s", status, body)
	}
	status, body = h.do(t, http.MethodPost, "/api/auth/setup", map[string]any{"password": "Pass1234"}, "")
	if status != http.StatusOK || !strings.Contains(body, "token") {
		t.Fatalf("初始化失败: %d %s", status, body)
	}
	status, _ = h.do(t, http.MethodPost, "/api/auth/login", map[string]any{"password": "wrong"}, "")
	if status != http.StatusUnauthorized {
		t.Fatalf("错误密码应 401，实际 %d", status)
	}
	status, _ = h.do(t, http.MethodGet, "/api/projects", nil, "")
	if status != http.StatusUnauthorized {
		t.Fatalf("无令牌访问管理端点应 401，实际 %d", status)
	}
	status, _ = h.do(t, http.MethodGet, "/api/projects", nil, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("管理员令牌访问失败: %d", status)
	}
	status, _ = h.do(t, http.MethodPatch, "/api/projects/p1", map[string]any{"name": "改名"}, h.userTok)
	if status != http.StatusForbidden {
		t.Fatalf("User JWT 不得执行写操作，实际 %d", status)
	}
	status, _ = h.do(t, http.MethodPatch, "/api/projects/p1", map[string]any{"name": "改名"}, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("管理员写操作失败: %d", status)
	}
}

func TestChatStreamSSEAndLastEventIDReplay(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	status, body := h.do(t, http.MethodPost, "/api/chat/stream",
		map[string]any{"project_id": "p1", "message": "列出 items"}, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("SSE 端点返回 %d: %s", status, body)
	}
	for _, want := range []string{"event: task_started", "event: tool_completed", "event: task_completed", "id: ", "data: "} {
		if !strings.Contains(body, want) {
			t.Errorf("SSE 流缺少 %q，实际: %s", want, body)
		}
	}
	status, list := h.do(t, http.MethodGet, "/api/audit/task-runs", nil, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("任务列表失败: %d", status)
	}
	var payload struct {
		TaskRuns []contract.TaskRun `json:"task_runs"`
	}
	if err := json.Unmarshal([]byte(list), &payload); err != nil || len(payload.TaskRuns) == 0 {
		t.Fatalf("任务未落库: %v %s", err, list)
	}
	id := payload.TaskRuns[0].ID
	_, all := h.do(t, http.MethodGet, "/api/chat/task-runs/"+id+"/events", nil, h.adminTok)
	req, _ := http.NewRequest(http.MethodGet, h.ts.URL+"/api/chat/task-runs/"+id+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+h.adminTok)
	req.Header.Set("Last-Event-ID", "3")
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	filtered, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if len(filtered) >= len(all) {
		t.Fatalf("Last-Event-ID 未过滤历史事件: all=%d filtered=%d", len(all), len(filtered))
	}
}

func TestSPAReservedSegmentsAndSettingsGuard(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	status, _ := h.do(t, http.MethodGet, "/api/unknown-endpoint", nil, h.adminTok)
	if status != http.StatusNotFound {
		t.Fatalf("保留段 /api 应返回 404，实际 %d", status)
	}
	// 前端产物已编入二进制，根路径必须直接返回入口 HTML，而不是健康检查 JSON。
	status, body := h.do(t, http.MethodGet, "/", nil, "")
	if status != http.StatusOK || !strings.Contains(body, `<div id="app">`) {
		t.Fatalf("SPA 回退异常: %d %s", status, body)
	}
	status, _ = h.do(t, http.MethodPut, "/api/settings",
		map[string]any{"safety_default_action": "allow"}, h.adminTok)
	if status != http.StatusBadRequest {
		t.Fatalf("禁止整体跳过审批的设置必须被拒绝，实际 %d", status)
	}
}

func TestLegacySessionsAndApprovalCompatibility(t *testing.T) {
	h := newHarness(t, writeOnlyOpenAPI)
	status, body := h.do(t, http.MethodPost, "/api/sessions",
		map[string]any{"project_id": "p1", "title": "兼容会话"}, h.adminTok)
	if status != http.StatusCreated {
		t.Fatalf("legacy 会话创建失败: %d %s", status, body)
	}
	var created struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatal(err)
	}
	status, body = h.do(t, http.MethodPost, "/api/sessions/"+created.SessionID+"/messages",
		map[string]any{"content": "创建 item"}, h.adminTok)
	if status != http.StatusOK || !strings.Contains(body, `"need_approval":true`) {
		t.Fatalf("legacy 发送消息应停在审批门: %d %s", status, body)
	}
	var sent struct {
		TaskRunID    string `json:"task_run_id"`
		ApprovalID   string `json:"approval_id"`
		NeedApproval bool   `json:"need_approval"`
	}
	if err := json.Unmarshal([]byte(body), &sent); err != nil {
		t.Fatal(err)
	}
	status, body = h.do(t, http.MethodPost, "/api/approvals/"+sent.ApprovalID+"/approve", map[string]any{}, h.adminTok)
	if status != http.StatusOK || !strings.Contains(body, `"status":"completed"`) {
		t.Fatalf("兼容审批入口未走统一状态机: %d %s", status, body)
	}
	if h.transport.Calls != 1 {
		t.Fatalf("审批恢复导致副作用重复执行 %d 次", h.transport.Calls)
	}
	status, _ = h.do(t, http.MethodGet, "/api/sessions/"+created.SessionID+"/messages", nil, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("legacy 消息列表失败: %d", status)
	}
}

func TestMCPMountRequiresToken(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	status, body := h.do(t, http.MethodPost, "/mcp/", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{},
	}, "")
	if status != http.StatusOK || !strings.Contains(body, "MCP token") {
		t.Fatalf("未授权 MCP 调用必须被拒绝: %d %s", status, body)
	}
	status, body = h.do(t, http.MethodPost, "/mcp/", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": map[string]any{},
	}, "not-a-token")
	if status != http.StatusOK || !strings.Contains(body, "error") {
		t.Fatalf("无效 MCP token 未拒绝: %d %s", status, body)
	}
}
