// Package probe 实现角色画像的权限探测（原版 services/probe_service.py）。
// 逐路由发请求，按状态码判定可达性；5xx 重试一次；不确定按不可达（fail-closed）。
package probe

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/jsonx"
)

// Result 是单条路由的探测结果。
type Result struct {
	RouteID     string `json:"route_id"`
	Method      string `json:"method"`
	Path        string `json:"path"`
	StatusCode  int    `json:"status_code"`
	Accessible  bool   `json:"accessible"`
	ManuallySet bool   `json:"manually_overridden"`
	ProbeStatus string `json:"probe_status"` // completed | failed | stale
}

// Summary 是一次探测的汇总。
type Summary struct {
	ProjectID       string   `json:"project_id"`
	RoleProfileID   string   `json:"role_profile_id"`
	RouteCount      int      `json:"route_count"`
	AccessibleCount int      `json:"accessible_count"`
	Status          string   `json:"status"` // completed | failed
	Error           string   `json:"error"`
	Results         []Result `json:"results"`
}

// Service 是权限探测器。
type Service struct {
	HTTP     *http.Client
	Interval time.Duration
	Timeout  time.Duration
}

// NewService 构造探测器（0.2s 间隔 / 10s 超时，与 Python 版一致）。
func NewService(client *http.Client) *Service {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &Service{HTTP: client, Interval: 200 * time.Millisecond, Timeout: 10 * time.Second}
}

var accessibleCodes = map[int]bool{200: true, 201: true, 206: true, 400: true, 404: true, 405: true, 409: true, 422: true}
var deniedCodes = map[int]bool{401: true, 403: true}

// Run 对全部路由执行探测。headers 由调用方注入登录态（Bearer 或 Cookie）。
func (s *Service) Run(ctx context.Context, projectID, roleProfileID, baseURL string, routes []contract.RouteInfo, headers map[string]string) (Summary, error) {
	out := Summary{ProjectID: projectID, RoleProfileID: roleProfileID, Status: "completed", Results: []Result{}}
	for _, route := range routes {
		select {
		case <-ctx.Done():
			out.Status, out.Error = "failed", ctx.Err().Error()
			return out, ctx.Err()
		default:
		}
		path := concretePath(route.Path)
		target := strings.TrimSuffix(baseURL, "/") + path
		var body io.Reader
		method := strings.ToUpper(route.Method)
		if method == "POST" || method == "PUT" || method == "PATCH" {
			body = strings.NewReader(`{}`)
		}
		req, err := http.NewRequestWithContext(ctx, method, target, body)
		if err != nil {
			out.Results = append(out.Results, Result{RouteID: route.RouteID, Method: method, Path: path, ProbeStatus: "failed"})
			continue
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		status := s.doWithRetry(req)
		result := Result{RouteID: route.RouteID, Method: method, Path: path, StatusCode: status, ProbeStatus: "completed"}
		switch {
		case deniedCodes[status]:
			result.Accessible = false
		case accessibleCodes[status]:
			result.Accessible = true
		case status >= 500:
			result.Accessible = false // 不确定按不可达（安全优先）
			result.ProbeStatus = "stale"
		default:
			result.Accessible = false
		}
		out.Results = append(out.Results, result)
		if result.Accessible {
			out.AccessibleCount++
		}
		if s.Interval > 0 {
			select {
			case <-ctx.Done():
				out.Status, out.Error = "failed", ctx.Err().Error()
				return out, ctx.Err()
			case <-time.After(s.Interval):
			}
		}
	}
	out.RouteCount = len(out.Results)
	return out, nil
}

func (s *Service) doWithRetry(req *http.Request) int {
	for attempt := range 2 {
		resp, err := s.HTTP.Do(req)
		if err != nil {
			return 0
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		_ = resp.Body.Close()
		if resp.StatusCode >= 500 && attempt == 0 {
			// 仅 5xx 重试一次；请求体需要可重放
			if req.GetBody != nil {
				if fresh, err := req.GetBody(); err == nil {
					req.Body = fresh
				}
			}
			continue
		}
		return resp.StatusCode
	}
	return 0
}

func concretePath(path string) string {
	segments := strings.Split(path, "/")
	for i, part := range segments {
		if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
			segments[i] = "0"
		}
	}
	return strings.Join(segments, "/")
}

// Login 用项目登录配置换取 Bearer / Cookie 头，供探测前调用。
func Login(ctx context.Context, client *http.Client, baseURL, loginRouteID, userField, passField, username, password string) (map[string]string, error) {
	method, path := http.MethodPost, loginRouteID
	if before, after, ok := strings.Cut(loginRouteID, ":"); ok {
		method, path = strings.ToUpper(before), after
	}
	if path == "" {
		return nil, fmt.Errorf("缺少登录路由")
	}
	if userField == "" {
		userField = "username"
	}
	if passField == "" {
		passField = "password"
	}
	raw, _ := jsonx.Marshal(map[string]any{userField: username, passField: password})
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(baseURL, "/")+path, strings.NewReader(string(raw)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("探测登录返回 %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	var decoded map[string]any
	_ = jsonx.UnmarshalLax(body, &decoded)
	if token := findNestedToken(decoded, 0); token != "" {
		return map[string]string{"Authorization": "Bearer " + token}, nil
	}
	for _, c := range resp.Cookies() {
		return map[string]string{"Cookie": c.Name + "=" + c.Value}, nil
	}
	return map[string]string{}, nil
}

// findNestedToken 兼容 data.access_token 等一层嵌套与常见别名。
func findNestedToken(m map[string]any, depth int) string {
	if depth > 2 || m == nil {
		return ""
	}
	for _, key := range []string{
		"access_token", "token", "jwt", "accessToken", "session_token",
		"auth_token", "id_token", "api_key",
	} {
		if v, ok := m[key].(string); ok && v != "" {
			return strings.TrimPrefix(v, "Bearer ")
		}
	}
	for _, v := range m {
		if nested, ok := v.(map[string]any); ok {
			if t := findNestedToken(nested, depth+1); t != "" {
				return t
			}
		}
	}
	return ""
}
