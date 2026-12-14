package httpserver_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestReadOnlyManagementEndpointsReturnJSON(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	cases := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/projects"},
		{http.MethodGet, "/api/projects/p1/status"},
		{http.MethodGet, "/api/projects/p1/route-map"},
		{http.MethodGet, "/api/projects/p1/capabilities"},
		{http.MethodGet, "/api/projects/import-presets"},
		{http.MethodGet, "/api/projects/p1/role-profiles"},
		{http.MethodGet, "/api/audit/task-runs"},
		{http.MethodGet, "/api/audit/http-executions"},
		{http.MethodGet, "/api/audit/approvals"},
		{http.MethodGet, "/api/audit/policy-verdicts"},
		{http.MethodGet, "/api/audit/model-calls"},
		{http.MethodGet, "/api/approvals"},
		{http.MethodGet, "/api/settings"},
		{http.MethodGet, "/api/llm-status/main"},
		{http.MethodGet, "/api/llm-status/usage"},
		{http.MethodGet, "/api/llm-status/manager"},
		{http.MethodGet, "/api/llm-status/llm-key-status"},
		{http.MethodGet, "/api/chat/projects/p1/sessions"},
		{http.MethodGet, "/api/sessions"},
		{http.MethodGet, "/api/audit/task-runs/missing/events"},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			status, body := h.do(t, tc.method, tc.path, nil, h.adminTok)
			if status != http.StatusOK {
				t.Fatalf("返回 %d: %s", status, body)
			}
			if !strings.HasPrefix(strings.TrimSpace(body), "{") {
				t.Fatalf("响应不是 JSON 对象: %s", body)
			}
		})
	}
}

func TestProjectCRUDAndTrailingSlashCompatibility(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	status, body := h.do(t, http.MethodGet, "/api/projects/", nil, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("尾斜杠兼容失败: %d %s", status, body)
	}
	status, body = h.do(t, http.MethodPost, "/api/projects/import", map[string]any{
		"name": "新项目", "slug": "new-p", "base_url": "http://other",
		"source_path": t.TempDir(), "user_login_enabled": true,
	}, h.adminTok)
	if status != http.StatusCreated {
		t.Fatalf("创建项目失败: %d %s", status, body)
	}
	status, body = h.do(t, http.MethodGet, "/api/projects/resolve-slug/new-p", nil, "")
	if status != http.StatusOK || !strings.Contains(body, "新项目") {
		t.Fatalf("slug 解析失败: %d %s", status, body)
	}
	status, body = h.do(t, http.MethodDelete, "/api/projects/p1", nil, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("删除项目失败: %d %s", status, body)
	}
	status, _ = h.do(t, http.MethodGet, "/api/projects/p1/status", nil, h.adminTok)
	if status != http.StatusNotFound {
		t.Fatalf("删除后项目仍存在: %d", status)
	}
}

func TestSettingsPutPersistsAndRejectsAllow(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	status, body := h.do(t, http.MethodPut, "/api/settings",
		map[string]any{"ui_theme": "light", "page_size": 20}, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("设置写入失败: %d %s", status, body)
	}
	status, body = h.do(t, http.MethodGet, "/api/settings", nil, h.adminTok)
	if status != http.StatusOK || !strings.Contains(body, "ui_theme") {
		t.Fatalf("设置未回读: %d %s", status, body)
	}
	status, _ = h.do(t, http.MethodPut, "/api/settings",
		map[string]any{"safety_default_action": "allow"}, h.adminTok)
	if status != http.StatusBadRequest {
		t.Fatal("全局 allow 开关必须拒绝")
	}
}

func TestSessionsCRUDAndSSEStream(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	status, body := h.do(t, http.MethodPost, "/api/sessions",
		map[string]any{"project_id": "p1", "title": "会话"}, h.adminTok)
	if status != http.StatusCreated {
		t.Fatalf("创建会话失败: %d %s", status, body)
	}
	id := extractJSONString(t, body, "session_id")
	status, body = h.do(t, http.MethodPatch, "/api/sessions/"+id,
		map[string]any{"title": "改名"}, h.adminTok)
	if status != http.StatusOK || !strings.Contains(body, "改名") {
		t.Fatalf("更新会话失败: %d %s", status, body)
	}
	status, body = h.do(t, http.MethodPost, "/api/sessions/"+id+"/messages",
		map[string]any{"content": "ping"}, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("发送消息失败: %d %s", status, body)
	}
	status, body = h.do(t, http.MethodGet, "/api/sessions/"+id+"/events/stream?once=1", nil, h.adminTok)
	if status != http.StatusOK || !strings.Contains(body, "event: task_completed") {
		t.Fatalf("SSE 事件流异常: %d %s", status, body)
	}
	status, body = h.do(t, http.MethodGet, "/api/sessions/"+id, nil, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("读取会话失败: %d %s", status, body)
	}
	status, body = h.do(t, http.MethodDelete, "/api/sessions/"+id, nil, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("删除会话失败: %d %s", status, body)
	}
	status, _ = h.do(t, http.MethodGet, "/api/sessions/"+id, nil, h.adminTok)
	if status != http.StatusNotFound {
		t.Fatalf("删除后会话仍存在: %d", status)
	}
}

func TestRoleProfileAndLLMWriteEndpoints(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	// 端点现在执行真实业务逻辑，因此先创建真实的平台与模型，再用其 ID 做后续操作。
	status, body := h.do(t, http.MethodPost, "/api/llm-status/manager/platforms", map[string]any{
		"name": "测试平台", "base_url": "https://api.example.com/v1",
	}, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("创建平台失败: %d %s", status, body)
	}
	pid := jsonNumberField(t, body, "platform", "id")
	status, body = h.do(t, http.MethodPost, "/api/llm-status/manager/platforms/"+pid+"/models", map[string]any{
		"model_name": "test-model", "display_name": "测试模型",
	}, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("创建模型失败: %d %s", status, body)
	}
	mid := jsonNumberField(t, body, "model", "id")
	// 角色画像同样使用真实创建的 ID。
	status, body = h.do(t, http.MethodPost, "/api/projects/p1/role-profiles", map[string]any{
		"name": "运营", "description": "只读运营画像",
	}, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("创建画像失败: %d %s", status, body)
	}
	rid := jsonStringField(t, body, "profile", "id")
	cases := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPut, "/api/projects/p1/default-role", map[string]any{"role_id": rid}},
		{http.MethodPost, "/api/projects/p1/role-profiles/" + rid + "/reprobe", map[string]any{}},
		{http.MethodPatch, "/api/projects/p1/role-profiles/" + rid + "/accessibility/GET:/items", map[string]any{"allowed": true}},
		{http.MethodDelete, "/api/projects/p1/role-profiles/" + rid, nil},
		{http.MethodPut, "/api/llm-status/main", map[string]any{"model": "test-model", "llm_api_base": "https://api.example.com/v1"}},
		{http.MethodPost, "/api/llm-status/probe", map[string]any{"base_url": "https://api.example.com/v1"}},
		{http.MethodPost, "/api/llm-status/test", map[string]any{"base_url": "https://api.example.com/v1", "model_id": "test-model"}},
		{http.MethodPost, "/api/llm-status/set-llm-key", map[string]any{"key": "new-master-key-12345", "allow_clear_unrecoverable": true}},
		{http.MethodPut, "/api/llm-status/manager/platforms/" + pid, map[string]any{"name": "改名平台"}},
		{http.MethodDelete, "/api/llm-status/manager/models/" + mid, nil},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			status, body := h.do(t, tc.method, tc.path, tc.body, h.adminTok)
			if status != http.StatusOK {
				t.Fatalf("返回 %d: %s", status, body)
			}
		})
	}
	status, body = h.do(t, http.MethodPost, "/api/llm-status/speed-test", map[string]any{
		"base_url": "https://api.example.com/v1", "model_id": "test-model",
	}, h.adminTok)
	if status != http.StatusOK || !strings.Contains(body, `"type":"first_token"`) || !strings.Contains(body, `"type":"final"`) {
		t.Fatalf("speed-test SSE 帧不符合契约: %d %s", status, body)
	}
}

// jsonNumberField 从 {"<outer>":{"id":N,...}} 形式的响应里取数字 ID 的字符串形式。
func jsonNumberField(t *testing.T, body, outer, field string) string {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatalf("解析响应失败: %v %s", err, body)
	}
	nested, ok := decoded[outer].(map[string]any)
	if !ok {
		t.Fatalf("响应缺少 %s: %s", outer, body)
	}
	return fmt.Sprintf("%.0f", nested[field])
}

func jsonStringField(t *testing.T, body, outer, field string) string {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatalf("解析响应失败: %v %s", err, body)
	}
	nested, ok := decoded[outer].(map[string]any)
	if !ok {
		t.Fatalf("响应缺少 %s: %s", outer, body)
	}
	s, _ := nested[field].(string)
	if s == "" {
		t.Fatalf("响应缺少 %s.%s: %s", outer, field, body)
	}
	return s
}

func TestMCPWithValidTokenAndChatCompatibility(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	status, body := h.do(t, http.MethodPost, "/mcp/", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{},
	}, "mcp-token")
	if status != http.StatusOK || !strings.Contains(body, "serverInfo") {
		t.Fatalf("MCP 握手失败: %d %s", status, body)
	}
	status, body = h.do(t, http.MethodPost, "/api/chat/stream",
		map[string]any{"project_id": "p1", "message": "ping"}, h.adminTok)
	if status != http.StatusOK || !strings.Contains(body, "event: task_completed") {
		t.Fatalf("Chat SSE 失败: %d %s", status, body)
	}
	status, body = h.do(t, http.MethodGet, "/api/audit/task-runs", nil, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("任务查询失败: %d %s", status, body)
	}
	id := extractJSONString(t, body, "id")
	status, body = h.do(t, http.MethodGet, "/api/chat/task-runs/"+id+"/events", nil, h.adminTok)
	if status != http.StatusOK || !strings.Contains(body, `"event_type"`) {
		t.Fatalf("Chat 事件查询失败: %d %s", status, body)
	}
	status, _ = h.do(t, http.MethodPost, "/api/chat/task-runs/"+id+"/stop", map[string]any{}, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("终态停止应返回原状态 200，实际 %d", status)
	}
}

func extractJSONString(t *testing.T, body, key string) string {
	t.Helper()
	needle := `"` + key + `":"`
	start := strings.Index(body, needle)
	if start < 0 {
		t.Fatalf("响应中缺少 %s: %s", key, body)
	}
	rest := body[start+len(needle):]
	end := strings.Index(rest, `"`)
	if end < 0 {
		t.Fatalf("字段 %s 格式异常: %s", key, body)
	}
	return rest[:end]
}
