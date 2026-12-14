package httpserver_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"lui-for-all/backend/internal/store"
)

// UserLoginPage 用 project_slug + 用户名/密码调用，并读取 project_name、
// project_slug、role_profile_id 写进 localStorage。早期 Go 版只认 project_id
// 且不校验凭据，页面实际登不进去。

func TestUserLoginBySlug(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	var gotBody map[string]any
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/login" || r.Method != http.MethodPost {
			http.Error(w, "bad route", http.StatusNotFound)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":"target-session"}`))
	}))
	defer target.Close()
	h.srv.HTTPClient = target.Client()

	_, err := h.app.EnsureProject(context.Background(), store.Project{
		ID: "p1", Name: "项目一", Slug: "p1", BaseURL: target.URL,
		UserLoginEnabled: true, LoginRouteID: "POST:/login",
		LoginFieldUsername: "user", LoginFieldPassword: "pass",
		DefaultRoleProfileID: "rp-1",
	})
	if err != nil {
		t.Fatal(err)
	}

	status, body := h.do(t, http.MethodPost, "/api/auth/user-login", map[string]any{
		"project_slug": "p1", "username": "alice", "password": "s3cret",
	}, "")
	if status != http.StatusOK {
		t.Fatalf("用户登录失败: %d %s", status, body)
	}
	obj := decodeObject(t, body)
	for _, key := range []string{"token", "project_id", "project_name", "project_slug", "role_profile_id"} {
		if v, ok := obj[key]; !ok || v == "" {
			t.Fatalf("响应缺少 %q: %s", key, body)
		}
	}
	if obj["project_slug"] != "p1" || obj["project_name"] != "项目一" || obj["role_profile_id"] != "rp-1" {
		t.Fatalf("响应字段不正确: %s", body)
	}
	// 凭据确实按项目配置的字段名送到了目标系统，而不是被绕过。
	if gotBody["user"] != "alice" || gotBody["pass"] != "s3cret" {
		t.Fatalf("目标系统未收到配置的凭据字段: %+v", gotBody)
	}
}

func TestUserLoginRejectsBadCredentialsAndMissingProject(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	status, body := h.do(t, http.MethodPost, "/api/auth/user-login", map[string]any{
		"project_slug": "not-exist", "username": "a", "password": "b",
	}, "")
	if status != http.StatusNotFound || !strings.Contains(body, `"detail"`) {
		t.Fatalf("不存在项目应返回带 detail 的 404: %d %s", status, body)
	}
	status, _ = h.do(t, http.MethodPost, "/api/auth/user-login", map[string]any{
		"username": "a", "password": "b",
	}, "")
	if status != http.StatusBadRequest {
		t.Fatalf("缺少 project_slug 应返回 400，实得 %d", status)
	}

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusUnauthorized)
	}))
	defer target.Close()
	h.srv.HTTPClient = target.Client()
	_, err := h.app.EnsureProject(context.Background(), store.Project{
		ID: "p1", Name: "项目一", Slug: "p1", BaseURL: target.URL,
		UserLoginEnabled: true, LoginRouteID: "POST:/login", DefaultRoleProfileID: "rp-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	status, body = h.do(t, http.MethodPost, "/api/auth/user-login", map[string]any{
		"project_slug": "p1", "username": "alice", "password": "wrong",
	}, "")
	if status != http.StatusUnauthorized || !strings.Contains(body, `"detail"`) {
		t.Fatalf("目标系统拒绝凭据时应返回 401: %d %s", status, body)
	}
}

func TestForgotPasswordHintContract(t *testing.T) {
	h := newHarness(t, readOnlyOpenAPI)
	status, body := h.do(t, http.MethodGet, "/api/auth/forgot-password-hint", nil, "")
	if status != http.StatusOK {
		t.Fatalf("提示端点失败: %d %s", status, body)
	}
	obj := decodeObject(t, body)
	if obj["hint"] == nil || obj["file_path"] == nil {
		t.Fatalf("提示响应缺少 hint / file_path: %s", body)
	}
	if !strings.Contains(obj["file_path"].(string), "password.txt") {
		t.Fatalf("file_path 不正确: %s", body)
	}
}
