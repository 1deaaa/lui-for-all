// Package httpserver 是 HTTP/SSE/SSE 兼容入口层，仅是应用服务的薄适配。
package httpserver

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"lui-for-all/backend/internal/agent"
	"lui-for-all/backend/internal/app"
	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/config"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/llm"
	"lui-for-all/backend/internal/matchbox"
	"lui-for-all/backend/internal/mcp"
	"lui-for-all/backend/internal/observability"
	"lui-for-all/backend/internal/webui"
)

// WithLLM 注入 LLM 网关依赖（由 cmd/server 在启动时调用）。
// 返回 Server 自身，便于链式构造。
func (s *Server) WithLLM(mgr *matchbox.Manager, client *llm.Client, httpClient *http.Client, loop *agent.Runner) *Server {
	s.Matchbox, s.LLMClient, s.HTTPClient, s.AgentLoop = mgr, client, httpClient, loop
	return s
}

// Route 是对外契约中的一条端点，可导出供 CI 与 API_REFERENCE.md 比对。
type Route struct {
	Method  string `json:"method"`
	Pattern string `json:"pattern"`
	Name    string `json:"name"`
	Auth    string `json:"auth"`
}

// Routes 返回全部 90 条端点（87 条业务 + 11 条 legacy sessions + 2 条 SPA 路由 + 3 条文档端点）。
// 任何增删改都必须同步更新 API_REFERENCE.md（AGENTS.md 1.2）。
func Routes() []Route {
	out := []Route{}
	add := func(method, pattern, name, auth string) {
		out = append(out, Route{Method: method, Pattern: pattern, Name: name, Auth: auth})
	}
	add("GET", "/health", "health", "none")
	// API_REFERENCE §8.6 明列的三条免认证文档端点，与 /health 同属白名单。
	add("GET", "/docs", "api_docs", "none")
	add("GET", "/redoc", "api_redoc", "none")
	add("GET", "/openapi.json", "api_openapi_json", "none")

	add("GET", "/api/auth/status", "auth_status", "none")
	add("POST", "/api/auth/setup", "auth_setup", "none")
	add("POST", "/api/auth/login", "auth_login", "none")
	add("POST", "/api/auth/demo-login", "auth_demo_login", "none")
	add("GET", "/api/auth/forgot-password-hint", "auth_forgot_hint", "none")
	add("POST", "/api/auth/user-login", "auth_user_login", "none")

	add("GET", "/api/projects", "projects_list", "any")
	add("POST", "/api/projects/import", "projects_import", "admin")
	add("PATCH", "/api/projects/{id}", "projects_update", "admin")
	add("DELETE", "/api/projects/{id}", "projects_delete", "admin")
	add("GET", "/api/projects/resolve-slug/{slug}", "projects_resolve_slug", "none")
	add("POST", "/api/projects/verify-source-path", "projects_verify_source_path", "admin")
	add("POST", "/api/projects/test-connection", "projects_test_connection", "admin")
	add("POST", "/api/projects/fetch-routes", "projects_fetch_routes", "admin")
	add("POST", "/api/projects/verify-login", "projects_verify_login", "admin")
	add("GET", "/api/projects/import-presets", "projects_import_presets", "admin")
	add("POST", "/api/projects/{id}/discover", "projects_discover", "admin")
	add("GET", "/api/projects/{id}/status", "projects_status", "any")
	add("GET", "/api/projects/{id}/route-map", "projects_route_map", "any")
	add("GET", "/api/projects/{id}/capabilities", "projects_capabilities", "any")
	add("PATCH", "/api/projects/{id}/capabilities/{cap_id}", "projects_capability_update", "admin")

	add("GET", "/api/projects/{id}/role-profiles", "role_profiles_list", "admin")
	add("POST", "/api/projects/{id}/role-profiles", "role_profiles_create", "admin")
	add("GET", "/api/projects/{id}/role-profiles/{pid}", "role_profiles_get", "admin")
	add("POST", "/api/projects/{id}/role-profiles/{pid}/reprobe", "role_profiles_reprobe", "admin")
	add("PATCH", "/api/projects/{id}/role-profiles/{pid}/accessibility/{route_id...}", "role_profiles_accessibility", "admin")
	add("DELETE", "/api/projects/{id}/role-profiles/{pid}", "role_profiles_delete", "admin")
	add("PUT", "/api/projects/{id}/default-role", "role_profiles_default", "admin")

	add("GET", "/api/audit/task-runs", "audit_task_runs", "admin")
	add("GET", "/api/audit/task-runs/{id}", "audit_task_run", "admin")
	add("GET", "/api/audit/task-runs/{id}/events", "audit_task_events", "admin")
	add("GET", "/api/audit/http-executions", "audit_http_executions", "admin")
	add("GET", "/api/audit/http-executions/{request_id}", "audit_http_execution", "admin")
	add("GET", "/api/audit/approvals", "audit_approvals", "admin")
	add("GET", "/api/audit/policy-verdicts", "audit_policy_verdicts", "admin")
	add("GET", "/api/audit/model-calls", "audit_model_calls", "admin")

	add("GET", "/api/approvals", "approvals_list", "admin")
	add("GET", "/api/approvals/{id}", "approvals_get", "admin")
	add("POST", "/api/approvals/{id}/approve", "approvals_approve", "admin")
	add("POST", "/api/approvals/{id}/reject", "approvals_reject", "admin")

	add("GET", "/api/settings", "settings_get", "admin")
	add("PUT", "/api/settings", "settings_put", "admin")

	llm := []struct{ method, path, name string }{
		{"GET", "/api/llm-status/main", "llm_main_get"},
		{"PUT", "/api/llm-status/main", "llm_main_put"},
		{"GET", "/api/llm-status/usage/{key}", "llm_usage_get"},
		{"PUT", "/api/llm-status/usage/{key}", "llm_usage_put"},
		{"GET", "/api/llm-status/usage", "llm_usage_list"},
		{"GET", "/api/llm-status/manager", "llm_manager"},
		{"POST", "/api/llm-status/manager/main-selection", "llm_manager_main_selection"},
		{"POST", "/api/llm-status/manager/usage-selection", "llm_manager_usage_selection"},
		{"POST", "/api/llm-status/manager/platforms", "llm_platform_create"},
		{"PUT", "/api/llm-status/manager/platforms/{id}", "llm_platform_update"},
		{"DELETE", "/api/llm-status/manager/platforms/{id}", "llm_platform_delete"},
		{"POST", "/api/llm-status/manager/platforms/{id}/models", "llm_model_create"},
		{"PUT", "/api/llm-status/manager/models/{id}", "llm_model_update"},
		{"DELETE", "/api/llm-status/manager/models/{id}", "llm_model_delete"},
		{"POST", "/api/llm-status/manager/platforms/{id}/probe-and-sync", "llm_platform_probe_sync"},
		{"POST", "/api/llm-status/probe", "llm_probe"},
		{"POST", "/api/llm-status/test", "llm_test"},
		{"POST", "/api/llm-status/speed-test", "llm_speed_test"},
		{"GET", "/api/llm-status/llm-key-status", "llm_key_status"},
		{"POST", "/api/llm-status/set-llm-key", "llm_set_key"},
	}
	for _, r := range llm {
		add(r.method, r.path, r.name, "admin")
	}

	add("POST", "/api/chat/stream", "chat_stream", "any")
	add("POST", "/api/chat/resume", "chat_resume", "any")
	add("POST", "/api/chat/task-runs/{id}/stop", "chat_stop", "any")
	add("GET", "/api/chat/projects/{id}/sessions", "chat_project_sessions", "any")
	add("GET", "/api/chat/sessions/{id}", "chat_session", "any")
	add("GET", "/api/chat/sessions/{id}/messages", "chat_session_messages", "any")
	add("GET", "/api/chat/sessions/{id}/messages/{mid}", "chat_message", "any")
	add("GET", "/api/chat/task-runs/{id}", "chat_task_run", "any")
	add("GET", "/api/chat/task-runs/{id}/events", "chat_task_events", "any")
	add("GET", "/api/chat/task-runs/{id}/approvals", "chat_task_approvals", "any")
	add("GET", "/api/chat/task-runs/{id}/http-executions", "chat_task_http", "any")

	add("POST", "/api/sessions", "sessions_create", "any")
	add("GET", "/api/sessions", "sessions_list", "any")
	add("POST", "/api/sessions/{id}/messages", "sessions_send_message", "any")
	add("GET", "/api/sessions/{id}/events/stream", "sessions_events_stream", "any")
	add("GET", "/api/sessions/{id}/messages", "sessions_messages", "any")
	add("GET", "/api/sessions/{id}", "sessions_get", "any")
	add("PATCH", "/api/sessions/{id}", "sessions_update", "admin")
	add("DELETE", "/api/sessions/{id}", "sessions_delete", "admin")
	add("POST", "/api/sessions/{id}/task-runs/{tid}/stop", "sessions_stop", "any")
	add("POST", "/api/sessions/{id}/approvals/{aid}", "sessions_approval", "any")
	add("POST", "/api/sessions/{id}/write-approvals/{wid}", "sessions_write_approval", "any")

	add("GET", "/", "spa_root", "none")
	add("GET", "/{full_path...}", "spa_fallback", "none")
	return out
}

type principalKey struct{}

// Server 聚合所有入口依赖。
// LLM 相关依赖通过 WithLLM 注入，构造签名保持不变，避免破坏既有契约测试。
type Server struct {
	App        *app.Service
	Auth       *app.AuthService
	Config     *config.Config
	MCP        *mcp.Server
	Clock      clock.Clock
	Logger     *slog.Logger
	Matchbox   *matchbox.Manager
	LLMClient  *llm.Client
	HTTPClient *http.Client
	AgentLoop  *agent.Runner

	uiOnce sync.Once
	ui     *webui.UI
}

// NewServer 构造 HTTP 服务。
func NewServer(a *app.Service, auth *app.AuthService, cfg *config.Config, mcpServer *mcp.Server, c clock.Clock) *Server {
	return &Server{
		App: a, Auth: auth, Config: cfg, MCP: mcpServer,
		Clock: c, Logger: observability.NewLogger(cfg.Debug),
	}
}

// Handler 构建路由器与中间件链。
func (s *Server) Handler() http.Handler {
	// 业务端点（用户/点数/兑换码/发放/生图）必须在路由构建时初始化一次，
	// 否则 BusinessRoutes() 50 条清单永远无 handler 接入、业务服务恒未初始化。
	s.InitBusiness()
	if err := ValidateBusinessRoutes(); err != nil {
		s.Logger.Error("业务路由接线校验失败", "error", err)
	}
	mux := http.NewServeMux()
	for _, route := range Routes() {
		if route.Name == "spa_root" || route.Name == "spa_fallback" ||
			route.Name == "projects_resolve_slug" || isDocumentRoute(route.Name) {
			// resolve-slug 与 {id} 子路径在 Go 1.27 ServeMux 中互相冲突，
			// 因此由中间件按前缀直接分发，不改变对外契约路径。
			// 三条文档端点由下方按精确模式显式接线，避免与通配前端路由混淆。
			continue
		}
		handler := s.dispatch(route.Name)
		pattern := route.Method + " " + route.Pattern
		mux.HandleFunc(pattern, handler)
		// 仅为列表型端点兼容尾斜杠形式；给中间层端点加子树别名会与 {id} 模式冲突。
		if trailingSlashAliases[route.Pattern] {
			mux.HandleFunc(pattern+"/", handler)
		}
	}
	// 业务端点：全部需 admin 令牌，由中间件统一保证（/api/business 不在公开前缀）。
	for _, br := range BusinessRoutes() {
		handler := BusinessHandlers()[br.Name]
		if handler == nil {
			continue
		}
		mux.HandleFunc(br.Method+" "+br.Pattern, handler)
	}
	mux.Handle("/mcp/", s.MCP)
	mux.Handle("/mcp", s.MCP)
	// 三条免认证文档端点按 Routes() 声明的精确模式接入视图与规范生成器。
	mux.HandleFunc("GET /docs", s.serveDocs)
	mux.HandleFunc("GET /redoc", s.serveRedoc)
	mux.HandleFunc("GET /openapi.json", s.serveOpenAPIJSON)
	// 静态资源与前端路由全部交给 webui：产物已编入二进制，外置目录仅作覆盖。
	mux.HandleFunc("/", s.handleSPA)
	return s.middleware(mux)
}

// trailingSlashAliases 只收录不会产生子树冲突的列表端点。
var trailingSlashAliases = map[string]bool{
	"/api/projects":         true,
	"/api/sessions":         true,
	"/api/approvals":        true,
	"/api/audit/task-runs":  true,
	"/api/llm-status/usage": true,
}

var publicPrefixes = []string{
	"/api/auth/", "/api/projects/resolve-slug/",
	"/docs", "/redoc", "/openapi.json",
}

func isPublic(path string) bool {
	if !strings.HasPrefix(path, "/api/") {
		return true
	}
	for _, prefix := range publicPrefixes {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// isUserAllowedPath 复刻 Python 版 _USER_JWT_ALLOWED_PREFIXES + _is_user_allowed_project_path。
// 终端用户允许：/api/chat/* 与 /api/sessions/* 全方法（项目边界由各 handler 的
// HasProjectScope 二次校验），以及自己项目下的只读契约查询
// （GET /api/projects/{ownID}/status|route-map|capabilities）。
// 其余 /api/projects/* 管理操作、/api/audit/*、/api/approvals/*、/api/settings、
// /api/llm-status/*、画像探测等一律仅限管理员，保证 fail-closed。
func isUserAllowedPath(path string, p contract.Principal) bool {
	if strings.HasPrefix(path, "/api/chat/") || strings.HasPrefix(path, "/api/chat") {
		return true
	}
	if strings.HasPrefix(path, "/api/sessions") {
		return true
	}
	if strings.HasPrefix(path, "/api/projects/") {
		rest := strings.TrimPrefix(path, "/api/projects/")
		seg := rest
		if idx := strings.Index(rest, "/"); idx >= 0 {
			seg = rest[:idx]
		}
		if seg == "" || seg != p.ProjectID {
			return false
		}
		suffix := ""
		if len(rest) > len(seg) {
			suffix = strings.TrimPrefix(rest[len(seg):], "/")
		}
		switch suffix {
		case "status", "route-map", "capabilities":
			return true
		default:
			return false
		}
	}
	return false
}

func (s *Server) middleware(next http.Handler) http.Handler {
	return observability.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := observability.WithTrace(r.Context(), r.Header.Get("X-Trace-ID"))
		r = r.WithContext(ctx)
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Mcp-Session-Id, Last-Event-ID")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		defer func() {
			if recovered := recover(); recovered != nil {
				s.Logger.Error("处理请求时发生 panic", "error", recovered, "path", r.URL.Path)
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "内部错误"})
			}
		}()
		if strings.HasPrefix(r.URL.Path, "/api/projects/resolve-slug/") {
			s.projectsResolveSlug(w, r)
			return
		}
		if !isPublic(r.URL.Path) {
			token := bearerOrQuery(r)
			if token == "" {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "缺少认证令牌"})
				return
			}
			principal, err := s.Auth.VerifyToken(token)
			if err != nil {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "认证令牌无效"})
				return
			}
			// User JWT 允许访问聊天与会话主链路（对齐 Python 版 _USER_JWT_ALLOWED_PREFIXES）。
			// /api/projects/* 仍仅限管理员（收紧 Python 版越权面，router_test 锁定）。
			if !principal.IsAdmin() && !isUserAllowedPath(r.URL.Path, principal) {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "终端用户令牌不允许访问该端点"})
				return
			}
			ctx = context.WithValue(r.Context(), principalKey{}, principal)
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	}))
}

func bearerOrQuery(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return r.URL.Query().Get("token")
}

func principalFrom(r *http.Request) contract.Principal {
	if p, ok := r.Context().Value(principalKey{}).(contract.Principal); ok {
		return p
	}
	return contract.Principal{}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, err := contract.Marshal(v)
	if err != nil {
		http.Error(w, "序列化响应失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func decodeBody(r *http.Request, out any) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
	if err != nil {
		return err
	}
	if len(b) == 0 {
		return nil
	}
	return contract.Unmarshal(b, out)
}

// handleSPA 提供静态资源与前端路由回退，同时保留段不被前端吞掉。
func (s *Server) handleSPA(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	// 文档端点与前端共用同一棵路由树：精确命中时直接交给对应视图，
	// 保留段只拦下 /docs/* 这类未知子路径，避免前端 HTML 顶替接口响应。
	switch p {
	case "/docs":
		s.serveDocs(w, r)
		return
	case "/redoc":
		s.serveRedoc(w, r)
		return
	case "/openapi.json":
		s.serveOpenAPIJSON(w, r)
		return
	}
	for _, reserved := range []string{"api", "docs", "redoc", "openapi.json", "health", "mcp"} {
		if p == "/"+reserved || strings.HasPrefix(p, "/"+reserved+"/") {
			http.NotFound(w, r)
			return
		}
	}
	ui := s.webUI()
	if ui == nil {
		// 内嵌产物理应始终可用；走到这里说明构建被裁剪或外置目录被清空，
		// 返回结构化提示而不是白屏。
		writeJSON(w, http.StatusOK, map[string]any{
			"name": s.Config.AppName, "status": "healthy", "spa": "前端产物不可用",
		})
		return
	}
	ui.ServeHTTP(w, r)
}

// webUI 惰性加载前端产物视图：LUI_FRONTEND_DIST 指向可用目录时优先外置，
// 否则使用编入二进制的那份。只解析一次，进程内共享同一份内存产物。
func (s *Server) webUI() *webui.UI {
	s.uiOnce.Do(func() {
		s.ui = webui.Open(s.Config.FrontendDistDir)
		if s.ui == nil {
			s.Logger.Warn("前端产物不可用：内嵌资源缺失且外置目录无效")
			return
		}
		files, bytes := s.ui.Stats()
		s.Logger.Info("前端资源已就绪", "source", s.ui.Source(), "files", files, "mb", float64(bytes)/(1<<20))
	})
	return s.ui
}
