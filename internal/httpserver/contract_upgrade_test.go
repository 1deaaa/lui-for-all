package httpserver_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lui-for-all/backend/internal/httpserver"
	"lui-for-all/backend/internal/store"
)

// openAPIPathForTest 把 ServeMux 的 {name...} 转成 OpenAPI 的 {name}，
// 与生产端 openAPIPath 的规则保持一致，用于核对文档覆盖度。
func openAPIPathForTest(pattern string) string {
	var b strings.Builder
	for i := 0; i < len(pattern); {
		if pattern[i] == '{' {
			if end := strings.IndexByte(pattern[i:], '}'); end >= 0 {
				b.WriteString("{" + strings.TrimSuffix(pattern[i+1:i+end], "...") + "}")
				i += end + 1
				continue
			}
		}
		b.WriteByte(pattern[i])
		i++
	}
	return b.String()
}

// TestDocumentRoutesAndOpenAPISpec 验证 §8.6 的三条免认证文档端点可用，
// 且 /openapi.json 由 Routes() 动态生成并覆盖每条路由的参数与响应骨架。
func TestDocumentRoutesAndOpenAPISpec(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	for _, target := range []string{"/docs", "/redoc"} {
		status, body := h.do(t, http.MethodGet, target, nil, "")
		if status != http.StatusOK {
			t.Fatalf("%s 返回 %d: %s", target, status, body)
		}
		if !strings.Contains(body, "<html") {
			t.Fatalf("%s 不是可浏览的 HTML 页面", target)
		}
		if !strings.Contains(body, "/openapi.json") {
			t.Fatalf("%s 未加载 /openapi.json", target)
		}
	}

	status, body := h.do(t, http.MethodGet, "/openapi.json", nil, "")
	if status != http.StatusOK {
		t.Fatalf("/openapi.json 返回 %d: %s", status, body)
	}
	var spec map[string]any
	if err := json.Unmarshal([]byte(body), &spec); err != nil {
		t.Fatalf("/openapi.json 不是合法 JSON: %v", err)
	}
	if spec["openapi"] != "3.1.0" {
		t.Fatalf("OpenAPI 版本应为 3.1.0，实际 %v", spec["openapi"])
	}
	paths, ok := spec["paths"].(map[string]any)
	if !ok {
		t.Fatal("OpenAPI 缺少 paths")
	}
	for _, route := range httpserver.Routes() {
		if route.Name == "spa_root" || route.Name == "spa_fallback" {
			continue
		}
		path := openAPIPathForTest(route.Pattern)
		ops, ok := paths[path].(map[string]any)
		if !ok {
			t.Errorf("OpenAPI 缺少路径 %s", path)
			continue
		}
		if _, ok := ops[strings.ToLower(route.Method)]; !ok {
			t.Errorf("OpenAPI 缺少 %s %s", route.Method, path)
		}
	}
	healthOps, ok := paths["/health"].(map[string]any)
	if !ok {
		t.Fatal("OpenAPI 缺少 /health")
	}
	health, ok := healthOps["get"].(map[string]any)
	if !ok {
		t.Fatal("OpenAPI 缺少 GET /health")
	}
	if _, ok := health["parameters"].([]any); !ok {
		t.Fatal("GET /health 缺少参数骨架")
	}
	if _, ok := health["responses"].(map[string]any); !ok {
		t.Fatal("GET /health 缺少响应骨架")
	}
}

// TestVerifySourcePathReturns11Fields 验证 §2.3.6 的 11 个诊断字段、
// source_path / path 双字段兼容、框架检测与不可达路径提示。
func TestVerifySourcePathReturns11Fields(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	dir := t.TempDir()
	files := map[string]string{
		"main.py":          "from fastapi import FastAPI\napp = FastAPI()\n\n@app.get(\"/items\")\ndef list_items():\n    return []\n",
		"README.md":        "# 示例项目\n",
		"requirements.txt": "fastapi\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fields := []string{
		"source_path", "accessible", "is_directory", "readable", "framework_detected",
		"adapter_name", "available_adapters", "file_count", "sample_files",
		"running_in_container", "hint",
	}
	check := func(payload any) map[string]any {
		t.Helper()
		status, body := h.do(t, http.MethodPost, "/api/projects/verify-source-path", payload, h.adminTok)
		if status != http.StatusOK {
			t.Fatalf("返回 %d: %s", status, body)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatal(err)
		}
		for _, key := range fields {
			if _, ok := out[key]; !ok {
				t.Errorf("响应缺少契约字段 %s: %s", key, body)
			}
		}
		return out
	}

	out := check(map[string]any{"source_path": dir})
	if out["source_path"] != dir {
		t.Fatalf("source_path 回显错误: %v", out["source_path"])
	}
	if out["accessible"] != true || out["is_directory"] != true || out["readable"] != true {
		t.Fatalf("路径诊断错误: %v", out)
	}
	adapters, ok := out["available_adapters"].([]any)
	if !ok || len(adapters) < 6 {
		t.Fatalf("available_adapters 应至少含 6 个适配器: %v", out["available_adapters"])
	}
	if count, _ := out["file_count"].(float64); count < 3 {
		t.Fatalf("file_count 错误: %v", out["file_count"])
	}
	if samples, _ := out["sample_files"].([]any); len(samples) == 0 {
		t.Fatalf("sample_files 为空: %v", out)
	}
	if out["framework_detected"] == nil || out["framework_detected"] == "" {
		t.Fatalf("未检测到框架适配器: %v", out)
	}
	if out["adapter_name"] != out["framework_detected"] {
		t.Fatalf("adapter_name 与 framework_detected 不一致: %v", out)
	}
	if _, ok := out["running_in_container"].(bool); !ok {
		t.Fatalf("running_in_container 不是布尔值: %v", out)
	}

	legacy := check(map[string]any{"path": dir})
	if legacy["source_path"] != dir {
		t.Fatalf("path 兼容字段未生效: %v", legacy)
	}

	missing := check(map[string]any{"source_path": filepath.Join(dir, "no-such-dir")})
	if missing["accessible"] != false {
		t.Fatalf("不存在的路径不应可访问: %v", missing)
	}
	if hint, _ := missing["hint"].(string); hint == "" {
		t.Fatalf("不可达路径缺少诊断提示: %v", missing)
	}
}

// TestDiscoveryProgressLinkedToStatus 验证进度注册表与 /status 联动，
// 以及 projectsDiscover 上报完成后能读到 100 与完成消息。
func TestDiscoveryProgressLinkedToStatus(t *testing.T) {
	httpserver.SetProgressTracker(httpserver.NewProgressTracker())
	h := newHarness(t, readOnlyOpenAPI)

	readStatus := func() map[string]any {
		t.Helper()
		status, body := h.do(t, http.MethodGet, "/api/projects/p1/status", nil, h.adminTok)
		if status != http.StatusOK {
			t.Fatalf("status 返回 %d: %s", status, body)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	snapshot := readStatus()
	for _, key := range []string{
		"progress", "progress_message", "status", "project_id", "name", "slug",
		"base_url", "route_count", "capability_count", "error",
	} {
		if _, ok := snapshot[key]; !ok {
			t.Fatalf("status 缺少契约字段 %s: %v", key, snapshot)
		}
	}

	httpserver.RegisterProgress("p1", 42, "语义分析进行中")
	snapshot = readStatus()
	if snapshot["progress"] != float64(42) {
		t.Fatalf("progress 未联动进度注册表: %v", snapshot["progress"])
	}
	if snapshot["progress_message"] != "语义分析进行中" {
		t.Fatalf("progress_message 未联动进度注册表: %v", snapshot["progress_message"])
	}

	status, body := h.do(t, http.MethodPost, "/api/projects/p1/discover",
		map[string]any{"openapi": readOnlyOpenAPI}, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("discover 返回 %d: %s", status, body)
	}
	snapshot = readStatus()
	if snapshot["progress"] != float64(100) {
		t.Fatalf("发现完成后 progress 应为 100: %v", snapshot)
	}
	if snapshot["progress_message"] != "映射完成" {
		t.Fatalf("发现完成后 progress_message 错误: %v", snapshot)
	}

	tracker := httpserver.NewProgressTracker()
	tracker.Register("p2", 77, "发布契约")
	if step, message, ok := tracker.Snapshot("p2"); !ok || step != 77 || message != "发布契约" {
		t.Fatalf("ProgressTracker 读写失败: %d %s %v", step, message, ok)
	}
}

// TestAuditRecordFiltersAndTotal 验证 §4.2 的四类审计端点过滤参数真实生效，
// 且 total 取过滤后、分页前的数量。
func TestAuditRecordFiltersAndTotal(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	ctx := context.Background()
	records := []store.AuditRecord{
		{ID: "r1", TaskRunID: "run1", ProjectID: "p1", Kind: "http_execution",
			Payload: map[string]any{"request_id": "req1", "url_redacted": "/api/users", "status_code": 200}, CreatedAt: time.Now()},
		{ID: "r2", TaskRunID: "run2", ProjectID: "p2", Kind: "http_execution",
			Payload: map[string]any{"request_id": "req2", "url_redacted": "/api/orders", "status_code": 500}, CreatedAt: time.Now()},
		{ID: "r3", TaskRunID: "run1", ProjectID: "p1", Kind: "policy",
			Payload: map[string]any{"action": "confirm", "route_id": "POST:/api/orders"}, CreatedAt: time.Now()},
		{ID: "r4", TaskRunID: "run1", ProjectID: "p1", Kind: "model_call",
			Payload: map[string]any{"provider": "openai", "model_name": "gpt-4o"}, CreatedAt: time.Now()},
	}
	for _, rec := range records {
		if err := h.store.AppendAudit(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		path   string
		key    string
		total  float64
		maxLen int
	}{
		{"/api/audit/http-executions", "executions", 2, -1},
		{"/api/audit/http-executions?project_id=p1", "executions", 1, -1},
		{"/api/audit/http-executions?project_id=nope", "executions", 0, -1},
		{"/api/audit/http-executions?task_run_id=run2", "executions", 1, -1},
		{"/api/audit/http-executions?keyword=orders", "executions", 1, -1},
		{"/api/audit/http-executions?keyword=nomatch", "executions", 0, -1},
		{"/api/audit/http-executions?status=500", "executions", 1, -1},
		{"/api/audit/http-executions?limit=1", "executions", 2, 1},
		{"/api/audit/http-executions?limit=1&offset=1", "executions", 2, 1},
		{"/api/audit/http-executions?offset=99", "executions", 2, 0},
		{"/api/audit/policy-verdicts", "verdicts", 1, -1},
		{"/api/audit/policy-verdicts?action=confirm", "verdicts", 1, -1},
		{"/api/audit/policy-verdicts?action=block", "verdicts", 0, -1},
		{"/api/audit/model-calls", "model_calls", 1, -1},
		{"/api/audit/model-calls?project_id=p2", "model_calls", 0, -1},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			status, body := h.do(t, http.MethodGet, tc.path, nil, h.adminTok)
			if status != http.StatusOK {
				t.Fatalf("返回 %d: %s", status, body)
			}
			var out map[string]any
			if err := json.Unmarshal([]byte(body), &out); err != nil {
				t.Fatal(err)
			}
			if out["total"] != tc.total {
				t.Fatalf("total 期望 %v 实际 %v: %s", tc.total, out["total"], body)
			}
			list, ok := out[tc.key].([]any)
			if !ok {
				t.Fatalf("响应缺少 %s: %s", tc.key, body)
			}
			if tc.maxLen >= 0 && len(list) != tc.maxLen {
				t.Fatalf("%s 长度期望 %d 实际 %d: %s", tc.key, tc.maxLen, len(list), body)
			}
		})
	}

	for _, bad := range []string{"?limit=abc", "?offset=-1"} {
		status, body := h.do(t, http.MethodGet, "/api/audit/http-executions"+bad, nil, h.adminTok)
		if status != http.StatusBadRequest {
			t.Fatalf("%s 应返回 400，实际 %d: %s", bad, status, body)
		}
	}

	status, body := h.do(t, http.MethodGet, "/api/audit/http-executions", nil, h.adminTok)
	if status != http.StatusOK || !strings.Contains(body, `"http_executions"`) {
		t.Fatalf("兼容响应键 http_executions 缺失: %d %s", status, body)
	}
	status, body = h.do(t, http.MethodGet, "/api/audit/http-executions/req1", nil, h.adminTok)
	if status != http.StatusOK || !strings.Contains(body, `"req1"`) {
		t.Fatalf("详情端点未按 request_id 定位: %d %s", status, body)
	}
}

// TestAuditTaskRunFilters 验证 task_runs 的 project_id / status / keyword /
// limit 过滤与 total，数据来自真实对话流产生的任务运行记录。
func TestAuditTaskRunFilters(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	status, body := h.do(t, http.MethodPost, "/api/chat/stream",
		map[string]any{"project_id": "p1", "message": "ping"}, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("chat/stream 返回 %d: %s", status, body)
	}

	cases := []struct {
		path    string
		atLeast float64
		empty   bool
		maxLen  int
	}{
		{"/api/audit/task-runs", 1, false, -1},
		{"/api/audit/task-runs?project_id=p1", 1, false, -1},
		{"/api/audit/task-runs?project_id=nope", 0, true, -1},
		{"/api/audit/task-runs?status=zzz-no-such-status", 0, true, -1},
		{"/api/audit/task-runs?keyword=zzz-no-match", 0, true, -1},
		{"/api/audit/task-runs?limit=1", 1, false, 1},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			status, body := h.do(t, http.MethodGet, tc.path, nil, h.adminTok)
			if status != http.StatusOK {
				t.Fatalf("返回 %d: %s", status, body)
			}
			var out map[string]any
			if err := json.Unmarshal([]byte(body), &out); err != nil {
				t.Fatal(err)
			}
			total, ok := out["total"].(float64)
			if !ok {
				t.Fatalf("缺少 total: %s", body)
			}
			if tc.empty && total != 0 {
				t.Fatalf("应过滤为空: %s", body)
			}
			if !tc.empty && total < tc.atLeast {
				t.Fatalf("total 过小: %s", body)
			}
			list, ok := out["task_runs"].([]any)
			if !ok {
				t.Fatalf("缺少 task_runs: %s", body)
			}
			if tc.maxLen >= 0 && len(list) != tc.maxLen {
				t.Fatalf("task_runs 长度期望 %d 实际 %d: %s", tc.maxLen, len(list), body)
			}
		})
	}
}
