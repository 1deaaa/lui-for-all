package httpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"lui-for-all/backend/internal/httpserver"
)

// 全量端点巡检门禁：Routes() 声明的每一条端点都必须参与，
// 绝不允许出现「没实现」「崩了」「路由没注册」这三类硬故障。
// 端点新增时若忘了在 dispatch 里接实现，这里会立刻失败。
var placeholder = regexp.MustCompile(`\{[^}]+\}`)

// sseEndpoints 是长连接端点：用短超时验证已接线，避免巡检无限等待。
var sseEndpoints = map[string]bool{
	"sessions_events_stream": true,
	"chat_stream":            true,
	"chat_resume":            true,
}

// isDocRouteName 判定新增的三条文档端点，用于单独统计原 87 条契约端点。
func isDocRouteName(name string) bool {
	switch name {
	case "api_docs", "api_redoc", "api_openapi_json":
		return true
	default:
		return false
	}
}

const sweepAdminPassword = "Sweep1234"

func TestEveryDeclaredEndpointIsWiredAndDoesNotCrash(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	denied := map[int]string{
		http.StatusNotImplemented:      "端点未实现（dispatch 未接实现）",
		http.StatusInternalServerError: "服务端错误",
		http.StatusUnauthorized:        "admin 令牌被拒",
		http.StatusMethodNotAllowed:    "方法与路由模式不匹配",
		http.StatusTemporaryRedirect:   "被 ServeMux 重定向",
		http.StatusPermanentRedirect:   "被 ServeMux 重定向",
	}

	// 先完成管理密码初始化，让 auth_login 能用正确密码通过验证。
	status, body := h.do(t, http.MethodPost, "/api/auth/setup",
		map[string]any{"password": sweepAdminPassword}, "")
	if status != http.StatusOK {
		t.Fatalf("初始化管理密码失败: %d %s", status, body)
	}

	routes := httpserver.Routes()
	checked := 0
	legacyChecked := 0
	for _, route := range routes {
		path := placeholder.ReplaceAllString(route.Pattern, "1")
		var payload any
		switch route.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch:
			payload = map[string]any{}
		}
		// 认证端点统一使用正确密码，避免空载荷把刚初始化的密码覆盖掉，
		// 也保证 auth_login 走的是成功分支而不是 401。
		switch route.Name {
		case "auth_setup", "auth_login":
			payload = map[string]any{"password": sweepAdminPassword}
		}

		var gotStatus int
		var response string
		var requestErr error
		if sseEndpoints[route.Name] {
			gotStatus, response, requestErr = sweepDo(t, h, route.Method, path, payload, h.adminTok, 500*time.Millisecond)
		} else {
			gotStatus, response = h.do(t, route.Method, path, payload, h.adminTok)
		}
		if requestErr != nil {
			// 短超时说明长连接已建立并持续推送事件，端点已接线；
			// 连接被拒、DNS 失败等其它错误才是故障。
			if !isTimeoutError(requestErr) {
				t.Errorf("%s %s (%s) 请求失败：%v", route.Method, route.Pattern, route.Name, requestErr)
			}
		} else if reason, bad := denied[gotStatus]; bad {
			t.Errorf("%s %s (%s) 返回 %d：%s；响应 %s",
				route.Method, route.Pattern, route.Name, gotStatus, reason,
				strings.TrimSpace(response)[:min(160, len(strings.TrimSpace(response)))])
		}
		checked++
		if !isDocRouteName(route.Name) {
			legacyChecked++
		}
	}
	if checked != len(routes) {
		t.Fatalf("巡检只覆盖 %d / %d 条端点", checked, len(routes))
	}
	// 原 87 条契约端点（含 2 条 SPA 路由）必须一条不落，文档端点是新增项。
	if legacyChecked != 87 {
		t.Fatalf("原 87 条契约端点未全部覆盖，实际 %d", legacyChecked)
	}
	t.Logf("端点巡检完成：%d 条（原契约 87 条 + 文档端点 %d 条），无 501 / 500 / 401 / 405 / 重定向",
		checked, checked-legacyChecked)
}

// sweepDo 发一次带硬超时的请求，供长连接端点巡检使用。
func sweepDo(t *testing.T, h *harness, method, path string, payload any, token string, timeout time.Duration) (int, string, error) {
	t.Helper()
	var reader io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, h.ts.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return resp.StatusCode, string(raw), readErr
	}
	return resp.StatusCode, string(raw), nil
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "deadline") || strings.Contains(msg, "timeout")
}
