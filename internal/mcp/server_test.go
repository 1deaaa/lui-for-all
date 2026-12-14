package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"lui-for-all/backend/internal/app"
	"lui-for-all/backend/internal/build"
	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/execution"
	"lui-for-all/backend/internal/mcp"
	"lui-for-all/backend/internal/store"
	"lui-for-all/backend/internal/store/memory"
)

const openapi = `{
 "openapi":"3.0.0","info":{"title":"MCP 测试","version":"1"},
 "paths":{"/items":{"get":{"operationId":"listItems","responses":{"200":{"description":"ok"}}}}}
}`

func newMCP(t *testing.T) (*mcp.Server, *app.Service, *store.Facade) {
	t.Helper()
	f := store.New(memory.New())
	c := clock.NewFake(time.Date(2026, 11, 8, 7, 0, 0, 0, time.UTC))
	a := app.NewService(f, c, &execution.FakeTransport{Response: execution.TransportResponse{Status: 200}})
	ctx := context.Background()
	if _, err := a.EnsureProject(ctx, store.Project{ID: "p1", Name: "P", Slug: "p1", BaseURL: "http://target"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Discover(ctx, build.DiscoverRequest{ProjectID: "p1", BaseURL: "http://target", OpenAPI: []byte(openapi)}); err != nil {
		t.Fatal(err)
	}
	return &mcp.Server{App: a, Token: "mcp-token", Clock: c}, a, f
}

func rpc(t *testing.T, url, token, method string, params map[string]any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": method, "params": params,
	})
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("响应不是 JSON: %s", body)
	}
	return out
}

func TestMCPHandshakeAndTools(t *testing.T) {
	srv, _, _ := newMCP(t)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	init := rpc(t, ts.URL+"/mcp/", "mcp-token", "initialize", map[string]any{})
	result, _ := init["result"].(map[string]any)
	if result["serverInfo"] == nil || init["error"] != nil {
		t.Fatalf("initialize 失败: %+v", init)
	}
	list := rpc(t, ts.URL+"/mcp/", "mcp-token", "tools/list", map[string]any{})
	result, _ = list["result"].(map[string]any)
	tools, _ := result["tools"].([]any)
	if len(tools) != 5 {
		t.Fatalf("tools/list 应返回 5 个工具，实际 %d", len(tools))
	}
	if len(mcp.Tools()) != 5 {
		t.Fatal("工具声明数量不一致")
	}
	called := rpc(t, ts.URL+"/mcp/", "mcp-token", "tools/call", map[string]any{
		"name": "list_projects", "arguments": map[string]any{},
	})
	if called["error"] != nil || called["result"] == nil {
		t.Fatalf("tools/call 失败: %+v", called)
	}
	unauthorized := rpc(t, ts.URL+"/mcp/", "wrong", "tools/list", map[string]any{})
	if unauthorized["error"] == nil {
		t.Fatal("无效 token 必须被拒绝")
	}
}

func TestMCPChatReusesSingleAppService(t *testing.T) {
	srv, _, f := newMCP(t)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	result := rpc(t, ts.URL+"/mcp/", "mcp-token", "tools/call", map[string]any{
		"name": "chat",
		"arguments": map[string]any{
			"project_id": "p1", "session_id": "s1", "message": "列出 items",
		},
	})
	if result["error"] != nil {
		t.Fatalf("MCP chat 失败: %+v", result)
	}
	raw, _ := json.Marshal(result["result"])
	if !strings.Contains(string(raw), "task_run_id") {
		t.Fatalf("MCP chat 未返回任务编号: %s", raw)
	}
	runs, err := f.ListTaskRuns(context.Background(), "p1")
	if err != nil || len(runs) != 1 {
		t.Fatalf("MCP 入口未复用 AppService 落账: %d %v", len(runs), err)
	}
	if runs[0].Status != contract.TaskCompleted {
		t.Fatalf("MCP 任务状态异常: %s", runs[0].Status)
	}
	events, _ := f.ListEvents(context.Background(), runs[0].ID, 0)
	if len(events) < 5 {
		t.Fatalf("MCP 入口事件未落账: %d", len(events))
	}
}
