// 覆盖 MCP 通道全面升级后的能力：工具声明、会话语义、SSE 通知通道、
// 能力目录各模式、参数提示合并、chat 前置检查与结果字段。
package mcp_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/mcp"
	"lui-for-all/backend/internal/store"
)

// rpcWithSession 发起一次携带可选 Mcp-Session-Id 的 JSON-RPC 调用，
// 同时返回响应头，供会话生成/复用/校验断言。
func rpcWithSession(t *testing.T, url, token, sessionID, method string, params map[string]any) (map[string]any, http.Header) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": method, "params": params,
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("关闭响应体失败: %v", err)
		}
	}()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("响应不是 JSON: %s", body)
	}
	return out, resp.Header
}

func callToolWithSession(t *testing.T, url, token, sessionID, name string, args map[string]any) (map[string]any, http.Header) {
	t.Helper()
	return rpcWithSession(t, url, token, sessionID, "tools/call", map[string]any{
		"name": name, "arguments": args,
	})
}

// toolPayload 解出 tools/call 结果中 text 内容段承载的业务数据。
func toolPayload(t *testing.T, out map[string]any) any {
	t.Helper()
	if out["error"] != nil {
		t.Fatalf("工具调用失败: %+v", out["error"])
	}
	result, ok := out["result"].(map[string]any)
	if !ok {
		t.Fatalf("工具结果结构异常: %+v", out)
	}
	content, ok := result["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("工具结果缺少 content: %+v", result)
	}
	text, ok := content[0].(map[string]any)["text"].(string)
	if !ok {
		t.Fatalf("工具结果缺少文本: %+v", content[0])
	}
	var payload any
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		t.Fatalf("工具结果不是 JSON: %v: %s", err, text)
	}
	return payload
}

func toolError(out map[string]any) string {
	if out["error"] == nil {
		return ""
	}
	errObj, _ := out["error"].(map[string]any)
	msg, _ := errObj["message"].(string)
	return msg
}

// TestMCPToolsSchemaAndInstructions 验证 5 个工具声明按 Python 原版补全。
func TestMCPToolsSchemaAndInstructions(t *testing.T) {
	srv, _, _ := newMCP(t)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	init, _ := rpcWithSession(t, ts.URL+"/mcp/", "mcp-token", "", "initialize", map[string]any{})
	result, _ := init["result"].(map[string]any)
	if text, _ := result["instructions"].(string); !strings.Contains(text, "get_project_capabilities") {
		t.Fatalf("initialize 未下发 instructions: %+v", result)
	}

	list, _ := rpcWithSession(t, ts.URL+"/mcp/", "mcp-token", "", "tools/list", map[string]any{})
	listResult, _ := list["result"].(map[string]any)
	tools, _ := listResult["tools"].([]any)
	if len(tools) != 5 {
		t.Fatalf("tools/list 应返回 5 个工具，实际 %d", len(tools))
	}
	wantProps := map[string][]string{
		"get_project_capabilities": {"project_id", "capability_ids", "domain", "safety_level", "keyword", "limit"},
		"get_task_run_result":      {"task_run_id", "include_artifacts", "artifact_limit"},
		"get_session_history":      {"session_id", "limit"},
		"chat":                     {"project_id", "message", "session_id", "locale"},
	}
	for _, item := range tools {
		tool, _ := item.(map[string]any)
		name, _ := tool["name"].(string)
		desc, _ := tool["description"].(string)
		if desc == "" {
			t.Fatalf("工具 %q 缺少 description", name)
		}
		schema, _ := tool["inputSchema"].(map[string]any)
		props, _ := schema["properties"].(map[string]any)
		for _, key := range wantProps[name] {
			if _, ok := props[key]; !ok {
				t.Fatalf("工具 %q 的 inputSchema 缺少 %q", name, key)
			}
		}
		if name == "get_project_capabilities" || name == "get_task_run_result" {
			annotations, _ := tool["annotations"].(map[string]any)
			if annotations["readOnlyHint"] != true {
				t.Fatalf("只读工具 %q 缺少 readOnlyHint", name)
			}
		}
	}
}

// TestMCPSessionLifecycle 验证 Mcp-Session-Id 的生成、复用与校验。
func TestMCPSessionLifecycle(t *testing.T) {
	srv, _, _ := newMCP(t)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	first, headers := rpcWithSession(t, ts.URL+"/mcp/", "mcp-token", "", "initialize", map[string]any{})
	if first["error"] != nil {
		t.Fatalf("initialize 失败: %+v", first)
	}
	sessionID := headers.Get("Mcp-Session-Id")
	if sessionID == "" {
		t.Fatal("initialize 必须生成 Mcp-Session-Id")
	}

	reused, reusedHeaders := rpcWithSession(t, ts.URL+"/mcp/", "mcp-token", sessionID, "tools/list", map[string]any{})
	if reused["error"] != nil {
		t.Fatalf("复用有效会话失败: %+v", reused)
	}
	if got := reusedHeaders.Get("Mcp-Session-Id"); got != sessionID {
		t.Fatalf("复用会话应返回同一 ID，期望 %q 实际 %q", sessionID, got)
	}

	forged, _ := rpcWithSession(t, ts.URL+"/mcp/", "mcp-token", "forged-session-id", "tools/list", map[string]any{})
	if !strings.Contains(toolError(forged), "无效或已过期") {
		t.Fatalf("伪造会话必须被明确拒绝，实际: %+v", forged)
	}

	second, secondHeaders := rpcWithSession(t, ts.URL+"/mcp/", "mcp-token", "", "initialize", map[string]any{})
	if second["error"] != nil {
		t.Fatalf("第二次 initialize 失败: %+v", second)
	}
	if secondHeaders.Get("Mcp-Session-Id") == sessionID {
		t.Fatal("每次新建会话必须生成不同的 Mcp-Session-Id")
	}
}

// TestMCPSSENotifications 验证 /mcp/sse 是真正的通知通道：
// ready 帧、心跳帧与 chat 执行期间推送的 progress 事件。
func TestMCPSSENotifications(t *testing.T) {
	srv, _, _ := newMCP(t)
	srv.HeartbeatInterval = 25 * time.Millisecond
	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/mcp/sse", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer mcp-token")
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("关闭 SSE 响应体失败: %v", err)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE 通道返回 %d", resp.StatusCode)
	}
	sessionID := resp.Header.Get("Mcp-Session-Id")
	if sessionID == "" {
		t.Fatal("SSE 通道必须返回 Mcp-Session-Id")
	}

	var mu sync.Mutex
	stream := strings.Builder{}
	go func() {
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			mu.Lock()
			stream.WriteString(scanner.Text())
			stream.WriteByte('\n')
			mu.Unlock()
		}
	}()
	read := func() string {
		mu.Lock()
		defer mu.Unlock()
		return stream.String()
	}
	waitFor := func(sub string) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(read(), sub) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("SSE 流未出现 %q，实际:\n%s", sub, read())
	}

	waitFor("event: ready")
	waitFor("event: heartbeat")

	chat, _ := callToolWithSession(t, ts.URL+"/mcp/", "mcp-token", sessionID, "chat", map[string]any{
		"project_id": "p1", "message": "列出 items",
	})
	if chat["error"] != nil {
		t.Fatalf("同会话 chat 失败: %+v", chat)
	}
	waitFor("event: progress")
	waitFor(`"progress":100`)

	// 未鉴权的 SSE 探测必须被拒绝，避免开放无主通道。
	unauth, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/mcp/sse", nil)
	if err != nil {
		t.Fatal(err)
	}
	unauthResp, err := http.DefaultClient.Do(unauth)
	if err != nil {
		t.Fatal(err)
	}
	if err := unauthResp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("未鉴权 SSE 应返回 401，实际 %d", unauthResp.StatusCode)
	}
}

// TestMCPCapabilitiesModes 验证批量详情、过滤、limit、轻量模式与参数提示合并。
func TestMCPCapabilitiesModes(t *testing.T) {
	srv, _, f := newMCP(t)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctx := context.Background()
	graph, err := f.ActiveGraph(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	if len(graph.RouteMap.Routes) == 0 || len(graph.CapabilityGraph.Capabilities) == 0 {
		t.Fatal("测试项目缺少路由或能力")
	}
	route := graph.RouteMap.Routes[0]
	route.Parameters = []contract.Parameter{
		{Name: "q", In: "query", Type: "string", Required: true},
		{Name: "q", In: "header", Type: "string", Required: false},
	}
	route.RequestBodyFields = []contract.RequestField{{Name: "payload", Type: "object", Required: true}}
	graph.RouteMap.Routes[0] = route
	cap0 := graph.CapabilityGraph.Capabilities[0]
	cap0.ParameterHints = nil
	cap0.BackedByRoutes = []string{route.RouteID}
	graph.CapabilityGraph.Capabilities[0] = cap0
	if err := f.CommitGraph(ctx, graph, time.Now()); err != nil {
		t.Fatalf("提交带参数的测试契约失败: %v", err)
	}
	capID := cap0.CapabilityID

	// 默认轻量模式：每条只有 3 个字段。
	lightOut, _ := callToolWithSession(t, ts.URL+"/mcp/", "mcp-token", "", "get_project_capabilities", map[string]any{
		"project_id": "p1",
	})
	light := toolPayload(t, lightOut).(map[string]any)
	items, _ := light["capabilities"].([]any)
	if len(items) == 0 {
		t.Fatalf("轻量模式未返回能力: %+v", light)
	}
	first, _ := items[0].(map[string]any)
	if len(first) != 3 || first["capability_id"] == nil || first["name"] == nil || first["summary"] == nil {
		t.Fatalf("轻量模式字段不符合契约: %+v", first)
	}

	// keyword / domain / safety_level / limit 过滤。
	filtered, _ := callToolWithSession(t, ts.URL+"/mcp/", "mcp-token", "", "get_project_capabilities", map[string]any{
		"project_id": "p1", "keyword": "不存在的关键词", "limit": 1,
	})
	if count, _ := toolPayload(t, filtered).(map[string]any)["count"].(float64); count != 0 {
		t.Fatalf("keyword 过滤应返回 0 条，实际 %v", count)
	}
	limited, _ := callToolWithSession(t, ts.URL+"/mcp/", "mcp-token", "", "get_project_capabilities", map[string]any{
		"project_id": "p1", "limit": 1,
	})
	if count, _ := toolPayload(t, limited).(map[string]any)["count"].(float64); count != 1 {
		t.Fatalf("limit=1 应只返回 1 条，实际 %v", count)
	}

	// 参数错误必须明确拒绝。
	badLimit, _ := callToolWithSession(t, ts.URL+"/mcp/", "mcp-token", "", "get_project_capabilities", map[string]any{
		"project_id": "p1", "limit": 0,
	})
	if !strings.Contains(toolError(badLimit), "limit") {
		t.Fatalf("非法 limit 未被拒绝: %+v", badLimit)
	}
	missing, _ := callToolWithSession(t, ts.URL+"/mcp/", "mcp-token", "", "get_project_capabilities", map[string]any{})
	if !strings.Contains(toolError(missing), "project_id") {
		t.Fatalf("缺少 project_id 未被拒绝: %+v", missing)
	}

	// 批量详情模式：完整字段 + 从 route_map 合并出的参数提示。
	detailOut, _ := callToolWithSession(t, ts.URL+"/mcp/", "mcp-token", "", "get_project_capabilities", map[string]any{
		"project_id": "p1", "capability_ids": []string{capID},
	})
	detail := toolPayload(t, detailOut).(map[string]any)
	details, _ := detail["capabilities"].([]any)
	if len(details) != 1 {
		t.Fatalf("批量详情应只返回 1 条，实际 %d", len(details))
	}
	full, _ := details[0].(map[string]any)
	for _, key := range []string{"domain", "safety_level", "permission_level", "user_intent_examples", "data_sensitivity", "ai_usage_guidelines", "parameter_hints"} {
		if _, ok := full[key]; !ok {
			t.Fatalf("批量详情缺少字段 %q", key)
		}
	}
	hints, _ := full["parameter_hints"].([]any)
	if len(hints) != 3 {
		t.Fatalf("参数提示合并应补齐 3 条（q@query / q@header / payload@body），实际 %d: %+v", len(hints), hints)
	}
	hasBody := false
	for _, h := range hints {
		if m, _ := h.(map[string]any); m["location"] == "body" {
			hasBody = true
		}
	}
	if !hasBody {
		t.Fatalf("参数提示合并未包含请求体字段: %+v", hints)
	}

	// list_projects 返回 Python 原版字段并按能力数排序。
	projectsOut, _ := callToolWithSession(t, ts.URL+"/mcp/", "mcp-token", "", "list_projects", map[string]any{})
	projects, _ := toolPayload(t, projectsOut).([]any)
	if len(projects) == 0 {
		t.Fatal("list_projects 返回空")
	}
	p0, _ := projects[0].(map[string]any)
	for _, key := range []string{"project_id", "name", "description", "base_url", "discovery_status", "capability_count"} {
		if _, ok := p0[key]; !ok {
			t.Fatalf("list_projects 缺少字段 %q", key)
		}
	}
}

// TestMCPChatPrechecksAndResult 验证 locale、安全前置阻断、发现状态检查、
// 会话复用与 chat 结果字段。
func TestMCPChatPrechecksAndResult(t *testing.T) {
	srv, a, f := newMCP(t)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	ctx := context.Background()

	chat := func(args map[string]any) map[string]any {
		out, _ := callToolWithSession(t, ts.URL+"/mcp/", "mcp-token", "", "chat", args)
		return out
	}

	// 默认语言与会话复用。
	first := chat(map[string]any{"project_id": "p1", "session_id": "s1", "message": "列出 items"})
	if first["error"] != nil {
		t.Fatalf("默认 chat 失败: %+v", first)
	}
	data := toolPayload(t, first).(map[string]any)
	if data["response_locale"] != "zh-CN" || data["response_language"] != "简体中文" {
		t.Fatalf("默认语言解析异常: %+v", data)
	}
	if data["session_id"] != "s1" {
		t.Fatalf("会话复用应返回传入的 session_id，实际 %v", data["session_id"])
	}
	if _, ok := data["available_capabilities"].([]any); !ok {
		t.Fatalf("chat 未返回合并后的能力清单: %+v", data)
	}
	if _, ok := data["progress"].([]any); !ok {
		t.Fatalf("chat 未返回进度轨迹: %+v", data)
	}
	second := chat(map[string]any{"project_id": "p1", "session_id": "s1", "message": "再查一次"})
	if second["error"] != nil {
		t.Fatalf("多轮对话复用会话失败: %+v", second)
	}

	// locale 多语言。
	ja := chat(map[string]any{"project_id": "p1", "message": "列出 items", "locale": "ja_JP"})
	if ja["error"] != nil {
		t.Fatalf("ja-JP chat 失败: %+v", ja)
	}
	jaData := toolPayload(t, ja).(map[string]any)
	if jaData["response_locale"] != "ja-JP" || jaData["response_language"] != "日本語" {
		t.Fatalf("ja-JP 语言解析异常: %+v", jaData)
	}
	en := chat(map[string]any{"project_id": "p1", "message": "list items", "locale": "en-US"})
	if en["error"] != nil {
		t.Fatalf("en-US chat 失败: %+v", en)
	}
	enData := toolPayload(t, en).(map[string]any)
	if enData["response_locale"] != "en-US" || enData["response_language"] != "English" {
		t.Fatalf("en-US 语言解析异常: %+v", enData)
	}

	// safety_default_action 前置阻断。
	putAction := func(action string) {
		t.Helper()
		if err := f.PutSetting(ctx, store.Setting{
			Key: "global", Value: map[string]any{"safety_default_action": action}, UpdatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	putAction("allow")
	allow := chat(map[string]any{"project_id": "p1", "message": "列出 items"})
	if !strings.Contains(toolError(allow), "整体跳过审批") {
		t.Fatalf("allow 配置必须被前置阻断: %+v", allow)
	}
	putAction("block")
	block := chat(map[string]any{"project_id": "p1", "message": "列出 items"})
	if !strings.Contains(toolError(block), "block") {
		t.Fatalf("block 配置必须被前置阻断: %+v", block)
	}
	putAction("confirm")

	// 项目发现状态检查。
	project, err := f.GetProject(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	project.DiscoveryStatus = "pending"
	if err := f.PutProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	pending := chat(map[string]any{"project_id": "p1", "message": "列出 items"})
	if !strings.Contains(toolError(pending), "尚未完成能力建图") {
		t.Fatalf("未完成建图必须被阻断: %+v", pending)
	}
	project.DiscoveryStatus = "completed"
	if _, err := a.EnsureProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	restored := chat(map[string]any{"project_id": "p1", "message": "列出 items"})
	if restored["error"] != nil {
		t.Fatalf("恢复 completed 后 chat 应成功: %+v", restored)
	}
}

// TestMCPTaskAndSessionResults 验证任务结果与会话历史的参数与字段。
func TestMCPTaskAndSessionResults(t *testing.T) {
	srv, _, _ := newMCP(t)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	chatOut, _ := callToolWithSession(t, ts.URL+"/mcp/", "mcp-token", "", "chat", map[string]any{
		"project_id": "p1", "session_id": "s1", "message": "列出 items",
	})
	if chatOut["error"] != nil {
		t.Fatalf("chat 失败: %+v", chatOut)
	}
	chatData := toolPayload(t, chatOut).(map[string]any)
	taskRunID, _ := chatData["task_run_id"].(string)
	sessionID, _ := chatData["session_id"].(string)
	if taskRunID == "" || sessionID == "" {
		t.Fatalf("chat 未返回任务或会话编号: %+v", chatData)
	}

	taskOut, _ := callToolWithSession(t, ts.URL+"/mcp/", "mcp-token", "", "get_task_run_result", map[string]any{
		"task_run_id": taskRunID,
	})
	task := toolPayload(t, taskOut).(map[string]any)
	for _, key := range []string{"task_run_id", "session_id", "project_id", "status", "user_message", "summary_text", "trace_id", "created_at", "updated_at", "ui_blocks_count", "execution_artifacts"} {
		if _, ok := task[key]; !ok {
			t.Fatalf("get_task_run_result 缺少字段 %q", key)
		}
	}
	noArtifacts, _ := callToolWithSession(t, ts.URL+"/mcp/", "mcp-token", "", "get_task_run_result", map[string]any{
		"task_run_id": taskRunID, "include_artifacts": false,
	})
	if _, ok := toolPayload(t, noArtifacts).(map[string]any)["execution_artifacts"]; ok {
		t.Fatal("include_artifacts=false 不应返回 execution_artifacts")
	}
	badTask, _ := callToolWithSession(t, ts.URL+"/mcp/", "mcp-token", "", "get_task_run_result", map[string]any{
		"task_run_id": taskRunID, "artifact_limit": 501,
	})
	if toolError(badTask) == "" {
		t.Fatal("非法 artifact_limit 必须被拒绝")
	}

	historyOut, _ := callToolWithSession(t, ts.URL+"/mcp/", "mcp-token", "", "get_session_history", map[string]any{
		"session_id": sessionID, "limit": 1,
	})
	history, _ := toolPayload(t, historyOut).([]any)
	if len(history) != 1 {
		t.Fatalf("limit=1 应只返回 1 条消息，实际 %d", len(history))
	}
	msg, _ := history[0].(map[string]any)
	for _, key := range []string{"role", "content", "created_at"} {
		if _, ok := msg[key]; !ok {
			t.Fatalf("会话消息缺少字段 %q", key)
		}
	}
	badHistory, _ := callToolWithSession(t, ts.URL+"/mcp/", "mcp-token", "", "get_session_history", map[string]any{
		"session_id": sessionID, "limit": 0,
	})
	if toolError(badHistory) == "" {
		t.Fatal("非法 limit 必须被拒绝")
	}
}

// TestToolsDeclarationStable 保证工具数量与名称契约不被后续改动破坏。
func TestToolsDeclarationStable(t *testing.T) {
	tools := mcp.Tools()
	if len(tools) != 5 {
		t.Fatalf("工具数量应为 5，实际 %d", len(tools))
	}
	want := map[string]bool{
		"list_projects": true, "get_project_capabilities": true,
		"get_task_run_result": true, "get_session_history": true, "chat": true,
	}
	for _, tool := range tools {
		name, _ := tool["name"].(string)
		if !want[name] {
			t.Fatalf("出现未知工具 %q", name)
		}
		delete(want, name)
	}
	if len(want) != 0 {
		t.Fatalf("缺少工具: %+v", want)
	}
}
