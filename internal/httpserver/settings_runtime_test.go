package httpserver_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 这一组用例对应真实故障：前端在设置页切换"演示模式"时，用 Promise.all 并发提交
// PUT /api/settings 与 PUT /api/llm-status/main。任何一路 400 都会让整个保存失败，
// 而用户只会看到"切换演示模式返回 400"。

func decodeObject(t *testing.T, body string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("响应不是 JSON 对象: %v (%s)", err, body)
	}
	return out
}

func TestSettingsContractMatchesFrontend(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	status, body := h.do(t, http.MethodGet, "/api/settings", nil, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("GET /api/settings = %d %s", status, body)
	}
	obj := decodeObject(t, body)
	for _, key := range []string{"mcp_api_token", "safety_default_action", "demo_mode"} {
		if _, ok := obj[key]; !ok {
			t.Fatalf("响应缺少契约字段 %q: %s", key, body)
		}
	}
	// 前端直接读 res.data.demo_mode；若后端吐出 {key,value,...} 包装就会全部失效。
	if _, wrapped := obj["value"]; wrapped {
		t.Fatalf("响应不应是 store.Setting 包装: %s", body)
	}

	status, body = h.do(t, http.MethodGet, "/api/auth/status", nil, "")
	if status != http.StatusOK {
		t.Fatalf("GET /api/auth/status = %d %s", status, body)
	}
	if _, ok := decodeObject(t, body)["password_set"]; !ok {
		t.Fatalf("认证状态缺少 password_set（前端据此触发演示自动登录）: %s", body)
	}
}

func TestDemoModeTakesEffectWithoutRestart(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)

	// 对齐 Python demo_login：要求管理员密码已设置，先设强密码再开演示模式。
	status, body := h.do(t, http.MethodPost, "/api/auth/setup", map[string]any{"password": "Pass1234"}, "")
	if status != http.StatusOK {
		t.Fatalf("设置管理密码失败: %d %s", status, body)
	}
	status, body = h.do(t, http.MethodPut, "/api/settings", map[string]any{
		"safety_default_action": "confirm", "mcp_api_token": "", "demo_mode": true,
	}, h.adminTok)
	if status != http.StatusOK || !strings.Contains(body, `"demo_mode":true`) {
		t.Fatalf("开启演示模式失败: %d %s", status, body)
	}

	// 三个观察点：设置读回、认证状态、演示登录本身，都必须同进程立即生效。
	_, body = h.do(t, http.MethodGet, "/api/settings", nil, h.adminTok)
	if v, _ := decodeObject(t, body)["demo_mode"].(bool); !v {
		t.Fatalf("设置未读回演示模式: %s", body)
	}
	_, body = h.do(t, http.MethodGet, "/api/auth/status", nil, "")
	if v, _ := decodeObject(t, body)["demo_mode"].(bool); !v {
		t.Fatalf("认证状态未反映演示模式: %s", body)
	}
	status, body = h.do(t, http.MethodPost, "/api/auth/demo-login", nil, "")
	if status != http.StatusOK || !strings.Contains(body, `"token"`) {
		t.Fatalf("演示登录在切换后仍不可用: %d %s", status, body)
	}

	// 写回 .env，保证重启后仍生效（原版 save_runtime_settings 的行为）。
	raw, err := os.ReadFile(filepath.Join(h.cfg.WorkspaceDir, ".env"))
	if err != nil {
		t.Fatalf("读取 .env 失败: %v", err)
	}
	if !strings.Contains(string(raw), "LUI_DEMO_MODE=true") {
		t.Fatalf(".env 未持久化演示模式: %s", raw)
	}

	status, _ = h.do(t, http.MethodPut, "/api/settings", map[string]any{"demo_mode": false}, h.adminTok)
	if status != http.StatusOK {
		t.Fatalf("关闭演示模式失败: %d", status)
	}
	status, _ = h.do(t, http.MethodPost, "/api/auth/demo-login", nil, "")
	if status != http.StatusForbidden {
		t.Fatalf("关闭后演示登录应被拒绝，实得 %d", status)
	}
}

// TestSettingsPageParallelSave 复刻前端 saveSettings 的两个并发请求：
// 用户没配 LLM 时 llm_model_id 为空，不能让主模型端点用 400 拖垮设置保存。
func TestSettingsPageParallelSave(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	type result struct {
		status int
		body   string
	}
	ch := make(chan result, 2)
	go func() {
		st, b := h.do(t, http.MethodPut, "/api/settings", map[string]any{
			"safety_default_action": "confirm", "mcp_api_token": "", "demo_mode": true,
		}, h.adminTok)
		ch <- result{st, b}
	}()
	go func() {
		st, b := h.do(t, http.MethodPut, "/api/llm-status/main", map[string]any{
			"llm_api_base": "", "llm_api_key": "", "llm_model_id": "", "llm_extra_body": "",
		}, h.adminTok)
		ch <- result{st, b}
	}()
	for range 2 {
		r := <-ch
		if r.status != http.StatusOK {
			t.Fatalf("设置页并发保存出现失败请求: %d %s", r.status, r.body)
		}
	}
}

func TestSettingsPutValidatesTypesNotValues(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	cases := []struct {
		name   string
		patch  map[string]any
		status int
	}{
		{"空主模型不影响设置", map[string]any{"safety_default_action": "block"}, http.StatusOK},
		{"布尔型 demo_mode", map[string]any{"demo_mode": true}, http.StatusOK},
		{"demo_mode 类型错误", map[string]any{"demo_mode": "yes"}, http.StatusBadRequest},
		{"mcp token 类型错误", map[string]any{"mcp_api_token": 1}, http.StatusBadRequest},
		{"非法审批动作", map[string]any{"safety_default_action": "bypass"}, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, body := h.do(t, http.MethodPut, "/api/settings", tc.patch, h.adminTok)
			if st != tc.status {
				t.Fatalf("期望 %d，实得 %d %s", tc.status, st, body)
			}
		})
	}
	// 通用 KV 键仍可保存并回读（早期 Go 版已有用法，不能回归）。
	st, body := h.do(t, http.MethodPut, "/api/settings", map[string]any{"ui_theme": "light"}, h.adminTok)
	if st != http.StatusOK {
		t.Fatalf("通用设置写入失败: %d %s", st, body)
	}
	_, body = h.do(t, http.MethodGet, "/api/settings", nil, h.adminTok)
	if !strings.Contains(body, "ui_theme") {
		t.Fatalf("通用设置未回读: %s", body)
	}
}
