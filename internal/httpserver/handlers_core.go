package httpserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"lui-for-all/backend/internal/app"
	"lui-for-all/backend/internal/build"
	"lui-for-all/backend/internal/config"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/jsonx"
	"lui-for-all/backend/internal/store"
)

// dispatch 把契约中的端点名映射到处理函数，保证路由表与实现一一对应。
func (s *Server) dispatch(name string) http.HandlerFunc {
	switch name {
	case "health":
		return s.health
	case "auth_status":
		return s.authStatus
	case "auth_setup":
		return s.authSetup
	case "auth_login":
		return s.authLogin
	case "auth_demo_login":
		return s.authDemoLogin
	case "auth_forgot_hint":
		return func(w http.ResponseWriter, r *http.Request) {
			// 对齐 Python 常量相对路径 workspace/password.txt，前端 normalizeRelativeFilePath 会过滤绝对路径。
			writeJSON(w, http.StatusOK, map[string]any{
				"hint":      "请前往服务器删除密码文件后重启服务，即可重新设置密码",
				"file_path": "workspace/password.txt",
			})
		}
	case "auth_user_login":
		return s.authUserLogin

	case "projects_list":
		return s.projectsList
	case "projects_import":
		return s.projectsImport
	case "projects_update":
		return s.projectsUpdate
	case "projects_delete":
		return s.projectsDelete
	case "projects_resolve_slug":
		return s.projectsResolveSlug
	case "projects_verify_source_path":
		return s.projectsVerifySourcePath
	case "projects_test_connection":
		return s.projectsTestConnection
	case "projects_fetch_routes":
		return s.projectsFetchRoutes
	case "projects_verify_login":
		return s.projectsVerifyLogin
	case "projects_import_presets":
		return s.projectsImportPresets
	case "projects_discover":
		return s.projectsDiscover
	case "projects_status":
		return s.projectsStatus
	case "projects_route_map":
		return s.projectsRouteMap
	case "projects_capabilities":
		return s.projectsCapabilities
	case "projects_capability_update":
		return s.projectsCapabilityUpdate

	case "role_profiles_list", "role_profiles_create", "role_profiles_get",
		"role_profiles_reprobe", "role_profiles_accessibility",
		"role_profiles_delete", "role_profiles_default":
		return s.roleProfiles(name)

	case "audit_task_runs", "audit_task_run", "audit_task_events",
		"audit_http_executions", "audit_http_execution", "audit_approvals",
		"audit_policy_verdicts", "audit_model_calls":
		return s.audit(name)

	case "approvals_list":
		return s.approvalsList
	case "approvals_get":
		return s.approvalsGet
	case "approvals_approve":
		return s.approvalsDecide(true)
	case "approvals_reject":
		return s.approvalsDecide(false)

	case "settings_get":
		return s.settingsGet
	case "settings_put":
		return s.settingsPut

	case "llm_speed_test":
		return s.llmSpeedTest
	default:
		if strings.HasPrefix(name, "llm_") {
			return s.llmStatus(name)
		}
		if strings.HasPrefix(name, "chat_") || strings.HasPrefix(name, "sessions_") {
			return s.dispatchChat(name)
		}
		return func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusNotImplemented, map[string]any{"error": "端点尚未实现", "name": name})
		}
	}
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "healthy", "name": "LUI-for-All", "version": "0.1.0",
	})
}

func (s *Server) authStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.Auth.Status())
}

func (s *Server) authSetup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password string `json:"password"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.Auth.SetupPassword(body.Password); err != nil {
		switch {
		case errors.Is(err, app.ErrPasswordAlreadySet):
			writeAPIError(w, http.StatusConflict, err.Error())
		case errors.Is(err, app.ErrWeakPassword):
			writeAPIError(w, http.StatusUnprocessableEntity, err.Error())
		default:
			writeAPIError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	token, err := s.Auth.IssueToken("lui-admin", "admin", "", "", "", "*", 0)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": token})
}

func (s *Server) authLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password string `json:"password"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	token, err := s.Auth.Login(body.Password)
	if err != nil {
		if errors.Is(err, app.ErrPasswordNotSet) {
			writeAPIError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeAPIError(w, http.StatusUnauthorized, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": token})
}

func (s *Server) authDemoLogin(w http.ResponseWriter, r *http.Request) {
	if !s.Config.Runtime().DemoMode {
		writeAPIError(w, http.StatusForbidden, "演示模式未开启")
		return
	}
	// 对齐 Python demo_login：要求管理员密码已设置，签发 admin demo token，
	// 不新建演示项目、不签发 user token，否则管理台后续调用全 401。
	if s.Auth.Status()["password_set"] != true {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "密码尚未设置，请先设置密码"})
		return
	}
	token, err := s.Auth.IssueDemoToken()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": token})
}

// writeAPIError 同时给出 Go 版习惯的 error 与 FastAPI 契约里的 detail，
// 前端多处直接读 err.response.data.detail，只给 error 会退化成通用提示。
func writeAPIError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg, "detail": msg})
}

// authUserLogin 对应 API_REFERENCE §1.3.6：按 project_slug 找项目，用项目配置的
// 登录接口到目标系统校验凭据，匹配角色画像后签发 User JWT。
// 早期 Go 版只按 project_id 直接签发 token（既不校验密码也不返回
// project_name / project_slug / role_profile_id），前端 UserLoginPage 实际用不上。
func (s *Server) authUserLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ProjectSlug string `json:"project_slug"`
		ProjectID   string `json:"project_id"` // 兼容 Go 版早期调用方
		Username    string `json:"username"`
		Password    string `json:"password"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.ProjectSlug == "" && body.ProjectID == "" {
		writeAPIError(w, http.StatusBadRequest, "project_slug 必填")
		return
	}
	projects, err := s.App.ListProjects(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	found := false
	var project store.Project
	for _, p := range projects {
		if (body.ProjectSlug != "" && p.Slug == body.ProjectSlug) ||
			(body.ProjectSlug == "" && body.ProjectID != "" && p.ID == body.ProjectID) {
			project, found = p, true
			break
		}
	}
	if !found {
		writeAPIError(w, http.StatusNotFound, "项目不存在")
		return
	}
	if !project.UserLoginEnabled {
		writeAPIError(w, http.StatusForbidden, "该项目未开放用户登录")
		return
	}
	method, pathPart, ok := strings.Cut(project.LoginRouteID, ":")
	if !ok || strings.TrimSpace(pathPart) == "" {
		writeAPIError(w, http.StatusBadRequest, "项目未配置登录接口或格式错误（应为 METHOD:/path）")
		return
	}
	method = strings.ToUpper(strings.TrimSpace(method))
	if method == "" {
		method = http.MethodPost
	}
	userField, passField := project.LoginFieldUsername, project.LoginFieldPassword
	if userField == "" {
		userField = "username"
	}
	if passField == "" {
		passField = "password"
	}
	payload, err := jsonx.Marshal(map[string]any{userField: body.Username, passField: body.Password})
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	target := strings.TrimSuffix(project.BaseURL, "/") + "/" + strings.TrimPrefix(strings.TrimSpace(pathPart), "/")
	req, err := http.NewRequestWithContext(r.Context(), method, target, bytes.NewReader(payload))
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "登录地址非法: "+err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	client := s.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "目标系统连接失败: "+err.Error())
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		writeAPIError(w, http.StatusUnauthorized, "用户名或密码错误")
		return
	}
	// 对齐 Python AuthSessionService：登录成功必须捕获目标系统 token，
	// 捕获不到返回 500；成功则按 project:username 缓存供后续执行注入。
	targetToken, authMode, cookieName := captureTargetToken(resp)
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if targetToken == "" && authMode == "" && cookieName == "" {
		writeAPIError(w, http.StatusInternalServerError, "登录成功但未获取到目标系统 token")
		return
	}

	// 匹配角色画像：先按探测用户名精确匹配且已完成探测，再退到项目默认画像。
	roleID := ""
	profiles := s.loadProfiles(r, project.ID)
	for _, p := range profiles.Profiles {
		if p.ProbeUsername == body.Username && p.ProbeStatus == "completed" {
			roleID = p.ID
			break
		}
	}
	if roleID == "" {
		roleID = project.DefaultRoleProfileID
	}
	if roleID == "" {
		roleID = profiles.DefaultRoleID
	}
	if roleID == "" {
		writeAPIError(w, http.StatusForbidden, "该项目尚未配置用户角色画像，请联系管理员先创建角色画像并完成权限探测")
		return
	}
	token, err := s.Auth.IssueUserToken(project.ID, project.Slug, roleID, body.Username, 0)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.cacheUserTargetToken(project.ID, body.Username, targetToken, authMode, cookieName)
	writeJSON(w, http.StatusOK, map[string]any{
		"token": token, "project_id": project.ID, "project_name": project.Name,
		"project_slug": project.Slug, "role_profile_id": roleID,
	})
}

// captureTargetToken 从登录响应中捕获目标系统 token（JSON 字段 / Authorization 头 / Cookie）。
// 与 Python AuthSessionService.capture_token + capture_from_cookies 对齐。
func captureTargetToken(resp *http.Response) (token, mode, cookieName string) {
	if h := resp.Header.Get("Authorization"); h != "" {
		token, mode = strings.TrimSpace(strings.TrimPrefix(h, "Bearer ")), "bearer"
		_ = token
		token = strings.TrimSpace(h)
		if strings.HasPrefix(strings.ToLower(token), "bearer ") {
			token = strings.TrimSpace(token[7:])
		}
		mode = "bearer"
	}
	for _, c := range resp.Cookies() {
		if c.Name != "" {
			cookieName = c.Name
			if mode == "" {
				mode = "cookie"
			}
			if token == "" {
				token = c.Value
			}
		}
	}
	ct := resp.Header.Get("Content-Type")
	if strings.Contains(ct, "application/json") {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err == nil && len(raw) > 0 {
			var obj map[string]any
			if err := jsonx.UnmarshalLax(raw, &obj); err == nil {
				for _, key := range []string{"token", "access_token", "accessToken", "jwt", "session_token"} {
					if v, ok := obj[key].(string); ok && v != "" {
						token, mode = v, "bearer"
						break
					}
				}
				if token == "" {
					if data, ok := obj["data"].(map[string]any); ok {
						for _, key := range []string{"token", "access_token", "accessToken"} {
							if v, ok := data[key].(string); ok && v != "" {
								token, mode = v, "bearer"
								break
							}
						}
					}
				}
			}
			// body 已读完时 PutBack 供调用方 Discard 兼容（LimitReader 已耗尽）。
		}
	}
	return token, mode, cookieName
}

func (s *Server) cacheUserTargetToken(projectID, username, token, mode, cookieName string) {
	if s.App == nil || s.App.Store == nil || username == "" {
		return
	}
	_ = s.App.Store.PutSetting(context.Background(), store.Setting{
		Key: "user_token:" + projectID + ":" + username,
		Value: map[string]any{
			"token": token, "auth_mode": mode, "cookie_name": cookieName,
		},
		UpdatedAt: time.Now(),
	})
}

// projectView 是项目列表/详情的对外投影：剔除 password 等敏感字段，
// 并补齐 API_REFERENCE §2.3.1 的 discovery_progress/discovery_message。
// 内部 store.Project 仍保留完整字段供执行链路使用，但任何 HTTP 响应
// 都不得再原样吐出凭据。
func projectView(p store.Project) map[string]any {
	progress := 0
	message := ""
	if p.Metadata != nil {
		if v, ok := p.Metadata["discovery_progress"].(float64); ok {
			progress = int(v)
		} else if v, ok := p.Metadata["discovery_progress"].(int); ok {
			progress = v
		}
		if v, ok := p.Metadata["discovery_message"].(string); ok {
			message = v
		}
	}
	if p.DiscoveryStatus == "completed" && progress == 0 {
		progress, message = 100, "映射完成"
	}
	var discoveryError any
	if p.DiscoveryError != "" {
		discoveryError = p.DiscoveryError
	}
	return map[string]any{
		"id": p.ID, "name": p.Name, "slug": p.Slug, "description": p.Description,
		"base_url": p.BaseURL, "openapi_url": p.OpenAPIURL, "source_path": p.SourcePath,
		"username": p.Username, "login_route_id": p.LoginRouteID,
		"login_field_username": p.LoginFieldUsername, "login_field_password": p.LoginFieldPassword,
		"discovery_status": p.DiscoveryStatus, "discovery_progress": progress,
		"discovery_message": message, "discovery_error": discoveryError,
		"model_version":               nilIfEmpty(p.ModelVersion),
		"user_login_enabled":          p.UserLoginEnabled,
		"default_role_profile_id":     nilIfEmpty(p.DefaultRoleProfileID),
		"route_map_version_id":        p.RouteMapVersionID,
		"capability_graph_version_id": p.CapabilityGraphVersionID,
		"metadata":                    p.Metadata,
		"created_at":                  p.CreatedAt.Format("2006-01-02T15:04:05"),
		"updated_at":                  p.UpdatedAt.Format("2006-01-02T15:04:05"),
	}
}

func nilIfEmpty(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func (s *Server) projectsList(w http.ResponseWriter, r *http.Request) {
	projects, err := s.App.ListProjects(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	views := make([]map[string]any, 0, len(projects))
	for _, p := range projects {
		views = append(views, projectView(p))
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": views, "total": len(views)})
}

var reservedSlugs = map[string]bool{
	"api": true, "docs": true, "redoc": true, "openapi.json": true,
	"health": true, "mcp": true, "assets": true, "login": true,
}

var slugNonWord = regexp.MustCompile(`[^a-z0-9-]`)
var slugSpaces = regexp.MustCompile(`[\s-]+`)

func generateSlug(name string) string {
	slug := strings.ToLower(strings.TrimSpace(name))
	slug = slugSpaces.ReplaceAllString(slug, "-")
	slug = slugNonWord.ReplaceAllString(slug, "")
	slug = strings.Trim(slug, "-")
	if len(slug) > 48 {
		slug = slug[:48]
	}
	if slug == "" {
		return "project"
	}
	return slug
}

func (s *Server) projectsImport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name               string `json:"name"`
		BaseURL            string `json:"base_url"`
		OpenAPIURL         string `json:"openapi_url"`
		Description        string `json:"description"`
		Slug               string `json:"slug"`
		Username           string `json:"username"`
		Password           string `json:"password"`
		LoginRouteID       string `json:"login_route_id"`
		LoginFieldUsername string `json:"login_field_username"`
		LoginFieldPassword string `json:"login_field_password"`
		SourcePath         string `json:"source_path"`
		UserLoginEnabled   bool   `json:"user_login_enabled"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if body.Name == "" || body.BaseURL == "" || body.SourcePath == "" {
		writeAPIError(w, http.StatusBadRequest, "name、base_url、source_path 为必填项")
		return
	}
	// 对齐 Python import_project：先校验源码可达且为目录，不可达 400。
	info, err := os.Stat(body.SourcePath)
	if err != nil || !info.IsDir() {
		writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("源码路径不可达或不是目录: %s", body.SourcePath))
		return
	}
	slug := body.Slug
	if slug == "" {
		slug = generateSlug(body.Name)
	}
	if reservedSlugs[slug] {
		slug += "-project"
	}
	projects, err := s.App.ListProjects(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	slugTaken := false
	for _, p := range projects {
		if p.Slug == slug {
			slugTaken = true
			break
		}
	}
	p := store.Project{
		Name: body.Name, Slug: slug, BaseURL: strings.TrimSuffix(body.BaseURL, "/"),
		OpenAPIURL: body.OpenAPIURL, Description: body.Description,
		Username: body.Username, Password: body.Password,
		LoginRouteID:       body.LoginRouteID,
		LoginFieldUsername: body.LoginFieldUsername, LoginFieldPassword: body.LoginFieldPassword,
		SourcePath: body.SourcePath, DiscoveryStatus: "pending", UserLoginEnabled: body.UserLoginEnabled,
		Metadata: map[string]any{"discovery_progress": 0, "discovery_message": "等待开始项目建图"},
	}
	if p.LoginFieldUsername == "" {
		p.LoginFieldUsername = "username"
	}
	if p.LoginFieldPassword == "" {
		p.LoginFieldPassword = "password"
	}
	if slugTaken {
		// 唯一化：追加短随机后缀，避免与既有项目 slug 冲突（对齐 Python 以 project_id 前缀去重）。
		p.Slug = slug + "-" + contract.NewID()[:8]
	}
	created, err := s.App.EnsureProject(r.Context(), p)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"project_id": created.ID, "name": created.Name, "status": "pending",
	})
}

func (s *Server) projectsUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, err := s.App.GetProject(r.Context(), id)
	if err != nil {
		writeAPIError(w, http.StatusNotFound, "项目不存在")
		return
	}
	var patch struct {
		Name                 *string `json:"name"`
		Description          *string `json:"description"`
		Slug                 *string `json:"slug"`
		BaseURL              *string `json:"base_url"`
		UserLoginEnabled     *bool   `json:"user_login_enabled"`
		DefaultRoleProfileID *string `json:"default_role_profile_id"`
	}
	if err := decodeBody(r, &patch); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	if patch.Name != nil {
		p.Name = *patch.Name
	}
	if patch.Description != nil {
		p.Description = *patch.Description
	}
	if patch.Slug != nil {
		if reservedSlugs[*patch.Slug] {
			writeAPIError(w, http.StatusBadRequest, "slug 不能使用保留名称")
			return
		}
		projects, err := s.App.ListProjects(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		for _, other := range projects {
			if other.Slug == *patch.Slug && other.ID != id {
				writeAPIError(w, http.StatusConflict, "slug 已被其他项目使用")
				return
			}
		}
		p.Slug = *patch.Slug
	}
	if patch.BaseURL != nil {
		p.BaseURL = strings.TrimSuffix(*patch.BaseURL, "/")
	}
	if patch.UserLoginEnabled != nil {
		p.UserLoginEnabled = *patch.UserLoginEnabled
	}
	if patch.DefaultRoleProfileID != nil {
		p.DefaultRoleProfileID = *patch.DefaultRoleProfileID
	}
	if _, err := s.App.EnsureProject(r.Context(), p); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"project_id": id, "status": "updated"})
}

func (s *Server) projectsDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.App.DeleteProject(r.Context(), r.PathValue("id")); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) projectsResolveSlug(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	if slug == "" {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		slug = parts[len(parts)-1]
	}
	projects, err := s.App.ListProjects(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	for _, p := range projects {
		if p.Slug == slug {
			// 公开端点：仅回显登录页初始化所需的三字段，绝不吐整实体（含凭据）。
			if !p.UserLoginEnabled {
				writeAPIError(w, http.StatusForbidden, "该项目未开放用户登录")
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"project_id": p.ID, "name": p.Name, "slug": p.Slug,
			})
			return
		}
	}
	writeAPIError(w, http.StatusNotFound, "项目不存在")
}

// projectsVerifySourcePath 对应 API_REFERENCE §2.3.6。
// 请求体接受契约字段 source_path 与早期 Go 版字段 path；响应完整给出原版
// 11 个诊断字段，并在容器环境给出 docker volumes 卷挂载提示。
func (s *Server) projectsVerifySourcePath(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SourcePath string `json:"source_path"`
		Path       string `json:"path"` // 兼容早期 Go 版调用方
	}
	if err := decodeBody(r, &body); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	sourcePath := body.SourcePath
	if sourcePath == "" {
		sourcePath = body.Path
	}
	inContainer := runningInContainer()
	result := map[string]any{
		"source_path":          sourcePath,
		"accessible":           false,
		"is_directory":         false,
		"readable":             false,
		"framework_detected":   nil,
		"adapter_name":         nil,
		"available_adapters":   build.DefaultRegistry().Names(),
		"file_count":           0,
		"sample_files":         []string{},
		"running_in_container": inContainer,
		"hint":                 nil,
	}
	if sourcePath == "" {
		result["hint"] = "请求体必须提供 source_path（同时接受 path 兼容字段）"
		writeJSON(w, http.StatusOK, result)
		return
	}
	info, err := os.Stat(sourcePath)
	if err != nil {
		result["hint"] = sourcePathHint(inContainer, sourcePath)
		writeJSON(w, http.StatusOK, result)
		return
	}
	if !info.IsDir() {
		result["hint"] = fmt.Sprintf("路径 %s 不是目录，请提供项目根目录路径。", sourcePath)
		writeJSON(w, http.StatusOK, result)
		return
	}
	result["is_directory"] = true
	entries, err := os.ReadDir(sourcePath)
	if err != nil {
		result["hint"] = fmt.Sprintf("路径 %s 存在但无读取权限或读取失败：%v；请检查目录权限或容器运行用户的访问控制。", sourcePath, err)
		writeJSON(w, http.StatusOK, result)
		return
	}
	result["readable"] = true
	result["accessible"] = true
	result["file_count"] = len(entries)
	samples := make([]string, 0, 20)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		samples = append(samples, entry.Name())
	}
	sort.Strings(samples)
	if len(samples) > 20 {
		samples = samples[:20]
	}
	result["sample_files"] = samples

	framework, detectErr := detectSourceFramework(r.Context(), sourcePath)
	if detectErr != nil {
		result["hint"] = fmt.Sprintf("框架检测未完成：%v；已返回路径与文件诊断信息。", detectErr)
		writeJSON(w, http.StatusOK, result)
		return
	}
	if framework != "" {
		result["framework_detected"] = framework
		result["adapter_name"] = framework
	} else {
		// 无适配器命中时附加项目自述文件扫描清单，帮助判断路径是否指向项目根目录。
		docsFound, docsMissing := build.ScanProjectDocs(sourcePath)
		result["hint"] = fmt.Sprintf(
			"未检测到匹配的框架适配器，源码精准提取将不可用，建图时将使用规则推断模式。如需精准提取，请确认项目使用了已支持的框架（%s）。项目自述文件命中：%s；未命中：%s",
			joinDocNames(result["available_adapters"].([]string)),
			joinDocNames(docsFound), joinDocNames(docsMissing))
	}
	writeJSON(w, http.StatusOK, result)
}

// sourcePathHint 生成路径不可达时的诊断文本；容器内明确给出卷挂载方式。
func sourcePathHint(inContainer bool, sourcePath string) string {
	if !inContainer {
		return fmt.Sprintf("路径 %s 不存在，请检查路径是否正确。", sourcePath)
	}
	return fmt.Sprintf(
		"路径 %s 在当前容器内不可达。若目标项目源码位于宿主机或其他容器，请在 docker-compose.yml 中通过 volumes 将源码目录挂载到本容器，例如：- /path/on/host/my-project:/app/projects/my-project，然后 source_path 填写容器内挂载路径 /app/projects/my-project。",
		sourcePath)
}

// runningInContainer 与 Python 原版一致地识别 /.dockerenv 和 CONTAINER=1，
// 并补充 Kubernetes 与 cgroup 证据，覆盖更多容器运行时。
func runningInContainer() bool {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	if os.Getenv("CONTAINER") == "1" || os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		return true
	}
	if raw, err := os.ReadFile("/proc/1/cgroup"); err == nil {
		lower := strings.ToLower(string(raw))
		if strings.Contains(lower, "docker") || strings.Contains(lower, "kubepods") || strings.Contains(lower, "containerd") {
			return true
		}
	}
	return false
}

// detectSourceFramework 用默认适配器注册表逐文件匹配，返回命中文件最多的适配器名。
func detectSourceFramework(ctx context.Context, sourcePath string) (string, error) {
	ref, err := build.ReadSource(sourcePath, 200, 64*1024)
	if err != nil {
		return "", err
	}
	registry := build.DefaultRegistry()
	counts := map[string]int{}
	for _, file := range ref.Files {
		if adapter, ok := registry.Select(ctx, file); ok {
			counts[adapter.Name()]++
		}
	}
	best, bestCount := "", 0
	for name, count := range counts {
		if count > bestCount {
			best, bestCount = name, count
		}
	}
	return best, nil
}

func joinDocNames(names []string) string {
	if len(names) == 0 {
		return "（无）"
	}
	return strings.Join(names, "、")
}

func (s *Server) projectsTestConnection(w http.ResponseWriter, r *http.Request) {
	var body struct {
		BaseURL string `json:"base_url"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if body.BaseURL == "" {
		body.BaseURL = s.Config.SampleFastAPIBaseURL
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(strings.TrimSuffix(body.BaseURL, "/") + "/health")
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"reachable": false, "error": err.Error()})
		return
	}
	defer func() { _ = resp.Body.Close() }()
	writeJSON(w, http.StatusOK, map[string]any{"reachable": resp.StatusCode >= 200 && resp.StatusCode < 300, "status": resp.StatusCode})
}

func (s *Server) projectsFetchRoutes(w http.ResponseWriter, r *http.Request) {
	var body struct {
		BaseURL string `json:"base_url"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if body.BaseURL == "" {
		body.BaseURL = s.Config.SampleFastAPIBaseURL
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(strings.TrimSuffix(body.BaseURL, "/") + "/openapi.json")
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"fetched": false, "error": err.Error()})
		return
	}
	defer func() { _ = resp.Body.Close() }()
	raw := make([]byte, 0)
	buf := make([]byte, 4096)
	for {
		n, e := resp.Body.Read(buf)
		raw = append(raw, buf[:n]...)
		if e != nil {
			break
		}
	}
	m, err := build.IngestOpenAPI(raw, "probe", body.BaseURL, contract.Fingerprint("probe", string(raw)), s.Clock.Now())
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"fetched": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"fetched": true, "routes": len(m.Routes), "route_ids": m.RouteIDs()})
}

func (s *Server) projectsVerifyLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		BaseURL            string `json:"base_url"`
		LoginRouteID       string `json:"login_route_id"`
		Username           string `json:"username"`
		Password           string `json:"password"`
		BodyFieldUsername  string `json:"body_field_username"`
		BodyFieldPassword  string `json:"body_field_password"`
		LoginFieldUsername string `json:"login_field_username"`
		LoginFieldPassword string `json:"login_field_password"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.BaseURL == "" || body.LoginRouteID == "" {
		writeAPIError(w, http.StatusBadRequest, "base_url 与 login_route_id 必填")
		return
	}
	userField := body.BodyFieldUsername
	if userField == "" {
		userField = body.LoginFieldUsername
	}
	if userField == "" {
		userField = "username"
	}
	passField := body.BodyFieldPassword
	if passField == "" {
		passField = body.LoginFieldPassword
	}
	if passField == "" {
		passField = "password"
	}
	method, pathPart, ok := strings.Cut(body.LoginRouteID, ":")
	if !ok || strings.TrimSpace(pathPart) == "" {
		writeAPIError(w, http.StatusBadRequest, "login_route_id 格式应为 METHOD:/path")
		return
	}
	method = strings.ToUpper(strings.TrimSpace(method))
	if method == "" {
		method = http.MethodPost
	}
	payload, err := jsonx.Marshal(map[string]any{userField: body.Username, passField: body.Password})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	target := strings.TrimSuffix(body.BaseURL, "/") + "/" + strings.TrimPrefix(strings.TrimSpace(pathPart), "/")
	req, err := http.NewRequestWithContext(r.Context(), method, target, bytes.NewReader(payload))
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "登录地址非法: "+err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	client := s.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "请求失败: "+err.Error())
		return
	}
	defer func() { _ = resp.Body.Close() }()
	token, mode, cookieName := captureTargetToken(resp)
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if token != "" || mode != "" || cookieName != "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"success": true, "status_code": resp.StatusCode, "message": "登录成功，token 已捕获",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": false, "status_code": resp.StatusCode,
		"message": fmt.Sprintf("登录接口返回 HTTP %d，未能从响应中捕获 token", resp.StatusCode),
	})
}

func (s *Server) projectsImportPresets(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"presets": []map[string]any{
		{"name": "FastAPI 样例", "slug": "sample-fastapi", "base_url": s.Config.SampleFastAPIBaseURL, "source_path": s.Config.BackendForTestDir + "/fastapi_sample"},
		{"name": "Node 样例", "slug": "sample-node", "base_url": s.Config.SampleNodeBaseURL, "source_path": s.Config.BackendForTestDir + "/node_sample"},
		{"name": "Django 样例", "slug": "sample-django", "base_url": s.Config.SampleFastAPIBaseURL, "source_path": s.Config.BackendForTestDir + "/django_sample"},
	}})
}

func (s *Server) projectsDiscover(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		BaseURL    string `json:"base_url"`
		SourcePath string `json:"source_path"`
		OpenAPI    string `json:"openapi"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	RegisterProgress(id, 10, "扫描源码")
	p, err := s.App.GetProject(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "项目不存在"})
		return
	}
	RegisterProgress(id, 30, "语法解析")
	if body.BaseURL == "" {
		body.BaseURL = p.BaseURL
	}
	if body.SourcePath == "" {
		body.SourcePath = p.SourcePath
	}
	RegisterProgress(id, 60, "语义分析")
	artifact, err := s.App.Discover(r.Context(), build.DiscoverRequest{
		ProjectID: id, BaseURL: body.BaseURL, SourcePath: body.SourcePath,
		OpenAPI: []byte(body.OpenAPI),
	})
	if err != nil {
		RegisterProgress(id, 0, "发现失败："+err.Error())
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	RegisterProgress(id, 90, "发布契约")
	RegisterProgress(id, 100, "映射完成")
	writeJSON(w, http.StatusOK, map[string]any{
		"project_id":        id,
		"route_map_version": artifact.RouteMap.Version.ID,
		"graph_version":     artifact.CapabilityGraph.Version.ID,
		"routes":            len(artifact.RouteMap.Routes),
		"capabilities":      len(artifact.CapabilityGraph.Capabilities),
		"aliases":           artifact.RouteMap.Aliases,
		"status":            "completed",
		"progress":          100,
		"progress_message":  "映射完成",
		"message":           "映射完成",
	})
}

// projectsStatus 对应 API_REFERENCE §2.3.12：progress / progress_message 由
// 可注入的进度注册表提供，其余字段与项目持久化状态和已发布契约保持一致。
func (s *Server) projectsStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, err := s.App.GetProject(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "项目不存在"})
		return
	}
	progress, message, tracked := ProgressOf(id)
	if !tracked {
		// 没有阶段上报时由项目持久化状态给出确定值，保证首次查询也有完整进度。
		switch p.DiscoveryStatus {
		case "completed":
			progress, message = 100, "映射完成"
		case "failed":
			progress, message = 0, "发现失败："+p.DiscoveryError
		default:
			progress, message = 0, "等待开始发现"
		}
	}
	routeCount, capabilityCount := 0, 0
	graph, graphErr := s.App.ActiveGraph(r.Context(), id)
	if graphErr == nil {
		// 尚未发布契约时 graphErr 非空，两个计数保持 0，状态端点仍返回完整诊断。
		routeCount = len(graph.RouteMap.Routes)
		capabilityCount = len(graph.CapabilityGraph.Capabilities)
	}
	var errorValue any
	if p.DiscoveryError != "" {
		errorValue = p.DiscoveryError
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project_id":       id,
		"name":             p.Name,
		"slug":             p.Slug,
		"base_url":         p.BaseURL,
		"status":           p.DiscoveryStatus,
		"progress":         progress,
		"progress_message": message,
		"route_count":      routeCount,
		"capability_count": capabilityCount,
		"error":            errorValue,
		// 兼容 Go 版早期调用方仍读的三个键。
		"discovery_status":         p.DiscoveryStatus,
		"route_map_version":        p.RouteMapVersionID,
		"capability_graph_version": p.CapabilityGraphVersionID,
	})
}

func (s *Server) projectsRouteMap(w http.ResponseWriter, r *http.Request) {
	graph, err := s.App.ActiveGraph(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "尚未发布契约"})
		return
	}
	writeJSON(w, http.StatusOK, graph.RouteMap)
}

// frontPermission / storePermission 转换前端与契约的权限取值。
// 前端下拉框用 "none"，Go 契约里同一档叫 "anonymous"；不转换会导致
// 选择"无权限"后回显成空值。
func frontPermission(level string) string {
	if level == "" || level == "anonymous" {
		return "none"
	}
	return level
}

func storePermission(level string) string {
	if level == "none" {
		return "anonymous"
	}
	return level
}

// capabilityView 按 API_REFERENCE §3 的字段名投影能力，同时保留 Go 版原有键，
// 让前端 RouteMapDrawer 读的 permission_level 与后端内部的 permission 都存在。
func capabilityView(c contract.Capability) map[string]any {
	return map[string]any{
		"capability_id": c.CapabilityID, "route_id": c.RouteID,
		"name": c.Name, "description": c.Description, "domain": c.Domain,
		"safety_level": string(c.Safety), "permission_level": frontPermission(string(c.Permission)),
		"requires_confirmation": c.RequiresConfirmation, "response_mode": c.ResponseMode,
		"evidence_refs": c.EvidenceRefs, "confidence": c.Confidence,
		"backed_by_routes": c.BackedByRoutes, "policy_metadata": c.PolicyMetadata,
		// 兼容字段：执行层与早期 Go 版调用方仍读这两个名字。
		"safety": string(c.Safety), "permission": string(c.Permission),
	}
}

func (s *Server) projectsCapabilities(w http.ResponseWriter, r *http.Request) {
	graph, err := s.App.ActiveGraph(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "尚未发布契约"})
		return
	}
	views := make([]map[string]any, 0, len(graph.CapabilityGraph.Capabilities))
	for _, c := range graph.CapabilityGraph.Capabilities {
		views = append(views, capabilityView(c))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":        graph.CapabilityGraph.Version,
		"capabilities":   views,
		"domain_summary": graph.CapabilityGraph.DomainSummary,
	})
}

// projectsCapabilityUpdate 对应原版 PATCH /{project_id}/capabilities/{capability_id}。
// 已发布契约仍不可变（AGENTS.md 2.2），权限修改以运行时覆盖层落在 WAL 里，
// 由 store.Facade.ActiveGraph 在每次读取时叠加，HTTP/执行/MCP 三条入口同时生效。
func (s *Server) projectsCapabilityUpdate(w http.ResponseWriter, r *http.Request) {
	var patch struct {
		PermissionLevel *string `json:"permission_level"`
	}
	if err := decodeBody(r, &patch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "detail": err.Error()})
		return
	}
	projectID, capabilityID := r.PathValue("id"), r.PathValue("cap_id")
	graph, err := s.App.ActiveGraph(r.Context(), projectID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "尚未发布契约", "detail": "尚未发布契约"})
		return
	}
	if _, ok := graph.CapabilityGraph.Find(capabilityID); !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "能力不存在", "detail": "能力不存在"})
		return
	}
	if patch.PermissionLevel != nil {
		level := strings.TrimSpace(*patch.PermissionLevel)
		if level == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "permission_level 不能为空", "detail": "permission_level 不能为空"})
			return
		}
		if err := s.App.Store.SetCapabilityPermission(r.Context(), projectID, capabilityID, storePermission(level)); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "detail": err.Error()})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"capability_id": capabilityID, "status": "updated"})
}

// roleProfiles 的完整实现见 handlers_admin.go（真实 CRUD + 权限探测 + 可达性覆盖）。

// auditQuery 是 API_REFERENCE §4.2 的公共过滤参数。
type auditQuery struct {
	projectID string
	sessionID string
	status    string
	keyword   string
	taskRunID string
	action    string
	limit     int
	offset    int
}

// parseAuditQuery 解析并校验过滤参数；非法分页值返回 400 而不是静默忽略。
func parseAuditQuery(r *http.Request) (auditQuery, error) {
	q := r.URL.Query()
	parsed := auditQuery{
		projectID: q.Get("project_id"),
		sessionID: q.Get("session_id"),
		status:    strings.TrimSpace(q.Get("status")),
		keyword:   strings.ToLower(strings.TrimSpace(q.Get("keyword"))),
		taskRunID: q.Get("task_run_id"),
		action:    strings.TrimSpace(q.Get("action")),
		limit:     50,
		offset:    0,
	}
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return parsed, fmt.Errorf("limit 必须是非负整数")
		}
		if n > 100 {
			n = 100
		}
		if n > 0 {
			parsed.limit = n
		}
	}
	if raw := q.Get("offset"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return parsed, fmt.Errorf("offset 必须是非负整数")
		}
		parsed.offset = n
	}
	return parsed, nil
}

// paginateAudit 返回过滤后的分页切片与过滤后的总数（total 先于分页计算）。
func paginateAudit[T any](items []T, q auditQuery) ([]T, int) {
	total := len(items)
	if q.offset >= total {
		return []T{}, total
	}
	end := q.offset + q.limit
	if end > total {
		end = total
	}
	return items[q.offset:end], total
}

// payloadString 读取审计 Payload 里的字符串或数值字段，用于结构化过滤。
func payloadString(payload map[string]any, key string) string {
	if payload == nil {
		return ""
	}
	value, ok := payload[key]
	if !ok || value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	return fmt.Sprint(value)
}

// auditRecordText 汇总审计记录的可检索文本，供 keyword 做模糊匹配。
func auditRecordText(rec store.AuditRecord) string {
	parts := []string{rec.ID, rec.TaskRunID, rec.ProjectID, rec.Kind, rec.TraceID}
	if raw, err := contract.MarshalString(rec.Payload); err == nil {
		parts = append(parts, raw)
	} else {
		parts = append(parts, fmt.Sprint(rec.Payload))
	}
	return strings.ToLower(strings.Join(parts, " "))
}

// auditRecordMatches 按 §4.2 的过滤参数对单条审计记录做真实匹配。
func auditRecordMatches(rec store.AuditRecord, q auditQuery) bool {
	if q.projectID != "" && rec.ProjectID != q.projectID {
		return false
	}
	if q.taskRunID != "" && rec.TaskRunID != q.taskRunID {
		return false
	}
	if q.sessionID != "" && payloadString(rec.Payload, "session_id") != q.sessionID {
		return false
	}
	if q.status != "" {
		status := payloadString(rec.Payload, "status")
		if status == "" {
			status = payloadString(rec.Payload, "status_code")
		}
		if !strings.EqualFold(status, q.status) {
			return false
		}
	}
	if q.action != "" && !strings.EqualFold(payloadString(rec.Payload, "action"), q.action) {
		return false
	}
	if q.keyword != "" && !strings.Contains(auditRecordText(rec), q.keyword) {
		return false
	}
	return true
}

// taskRunMatches 按 §4.2.1 的过滤参数对任务运行记录做真实匹配。
func taskRunMatches(run contract.TaskRun, q auditQuery) bool {
	if q.sessionID != "" && run.SessionID != q.sessionID {
		return false
	}
	if q.status != "" && !strings.EqualFold(string(run.Status), q.status) {
		return false
	}
	if q.keyword == "" {
		return true
	}
	fields := []string{
		run.ID, run.ProjectID, run.SessionID, string(run.Status),
		run.Intent, run.NormalizedIntent, run.Summary, run.ThreadID, run.CheckpointID,
	}
	for _, field := range fields {
		if strings.Contains(strings.ToLower(field), q.keyword) {
			return true
		}
	}
	return false
}

// auditObjectToMap 把审批单等强类型记录转成通用对象，按同一套过滤规则处理。
func auditObjectToMap(value any) (map[string]any, error) {
	raw, err := contract.Marshal(value)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := contract.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func objectMatches(object map[string]any, q auditQuery) bool {
	if q.projectID != "" && payloadString(object, "project_id") != q.projectID {
		return false
	}
	if q.sessionID != "" && payloadString(object, "session_id") != q.sessionID {
		return false
	}
	if q.status != "" && !strings.EqualFold(payloadString(object, "status"), q.status) {
		return false
	}
	if q.action != "" && !strings.EqualFold(payloadString(object, "action"), q.action) {
		return false
	}
	if q.taskRunID != "" && payloadString(object, "task_run_id") != q.taskRunID {
		return false
	}
	if q.keyword != "" {
		raw, err := contract.MarshalString(object)
		if err != nil {
			return false
		}
		if !strings.Contains(strings.ToLower(raw), q.keyword) {
			return false
		}
	}
	return true
}

func (s *Server) auditTaskRuns(w http.ResponseWriter, r *http.Request) {
	q, err := parseAuditQuery(r)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	runs, err := s.App.ListTaskRuns(r.Context(), q.projectID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	filtered := make([]contract.TaskRun, 0, len(runs))
	for _, run := range runs {
		if taskRunMatches(run, q) {
			filtered = append(filtered, run)
		}
	}
	page, total := paginateAudit(filtered, q)
	writeJSON(w, http.StatusOK, map[string]any{"task_runs": page, "total": total})
}

// auditRecords 按 Kind 分类后做真实过滤与分页。key 是 §4.2 的响应键，
// legacyKey 是早期 Go 版调用方仍读的键，两者同时给出。
func (s *Server) auditRecords(w http.ResponseWriter, r *http.Request, kind, key, legacyKey string) {
	q, err := parseAuditQuery(r)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	records, err := s.App.TaskAudit(r.Context(), q.taskRunID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	filtered := make([]store.AuditRecord, 0, len(records))
	for _, rec := range records {
		if rec.Kind != kind {
			continue
		}
		if auditRecordMatches(rec, q) {
			filtered = append(filtered, rec)
		}
	}
	page, total := paginateAudit(filtered, q)
	response := map[string]any{key: page, "total": total}
	if legacyKey != "" {
		response[legacyKey] = page
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) auditHTTPExecution(w http.ResponseWriter, r *http.Request) {
	requestID := r.PathValue("request_id")
	records, err := s.App.TaskAudit(r.Context(), "")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	for _, rec := range records {
		if rec.Kind != "http_execution" {
			continue
		}
		if rec.ID == requestID || payloadString(rec.Payload, "request_id") == requestID {
			writeJSON(w, http.StatusOK, rec)
			return
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]any{"error": "HTTP 执行记录不存在"})
}

func (s *Server) auditApprovals(w http.ResponseWriter, r *http.Request) {
	q, err := parseAuditQuery(r)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	approvals, err := s.App.TaskApprovals(r.Context(), q.taskRunID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	filtered := make([]map[string]any, 0, len(approvals))
	for _, approval := range approvals {
		object, err := auditObjectToMap(approval)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if objectMatches(object, q) {
			filtered = append(filtered, object)
		}
	}
	page, total := paginateAudit(filtered, q)
	writeJSON(w, http.StatusOK, map[string]any{"approvals": page, "total": total})
}

// audit 按 API_REFERENCE §4.2 分发八条审计端点，列表端点全部支持过滤与 total。
func (s *Server) audit(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		switch name {
		case "audit_task_runs":
			s.auditTaskRuns(w, r)
		case "audit_task_run":
			run, err := s.App.GetTaskRun(ctx, r.PathValue("id"))
			if err != nil {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "任务不存在"})
				return
			}
			writeJSON(w, http.StatusOK, run)
		case "audit_task_events":
			events, err := s.App.TaskEvents(ctx, r.PathValue("id"), 0)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"events": events, "total": len(events)})
		case "audit_http_executions":
			s.auditRecords(w, r, "http_execution", "executions", "http_executions")
		case "audit_http_execution":
			s.auditHTTPExecution(w, r)
		case "audit_approvals":
			s.auditApprovals(w, r)
		case "audit_policy_verdicts":
			s.auditRecords(w, r, "policy", "verdicts", "records")
		case "audit_model_calls":
			s.auditRecords(w, r, "model_call", "model_calls", "records")
		default:
			writeJSON(w, http.StatusNotImplemented, map[string]any{"error": "审计端点未接线", "name": name})
		}
	}
}

func (s *Server) approvalsList(w http.ResponseWriter, r *http.Request) {
	approvals, err := s.App.TaskApprovals(r.Context(), r.URL.Query().Get("task_run_id"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"approvals": approvals})
}

func (s *Server) approvalsGet(w http.ResponseWriter, r *http.Request) {
	a, err := s.App.Store.GetApproval(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "审批单不存在"})
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (s *Server) approvalsDecide(approve bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		a, err := s.App.Store.GetApproval(r.Context(), id)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "审批单不存在"})
			return
		}
		decision := contract.ApprovalDecision{
			ApprovalID: id, BatchID: a.BatchID, WriteID: a.WriteID,
			Principal: principalFrom(r).Subject,
		}
		if approve {
			decision.ApprovedIDs = []string{a.WriteID}
		}
		updated, outcome, err := s.App.DecideApproval(r.Context(), decision)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"approval": updated, "task_run_id": outcome.TaskRun.ID,
			"status": outcome.TaskRun.Status,
		})
	}
}

// settingsSnapshot 组装 /api/settings 的响应（API_REFERENCE §6.3）。
//
// 对外契约是扁平三字段：mcp_api_token / safety_default_action / demo_mode。
// Go 版早期误把 WAL 里的 store.Setting 原样吐出（{key,value,updated_at}），
// 前端读不到这三个键，表现为设置页永远显示未开启、切换也不生效。
// 同时保留 WAL 里的其它键（早期版本把它当通用 KV 用过），但契约三字段
// 一律以运行时设置为准，避免旧值把刚保存的结果覆盖回去。
func (s *Server) settingsSnapshot(ctx context.Context) map[string]any {
	rt := s.Config.Runtime()
	action := rt.SafetyDefaultAction
	if action == "" {
		action = "confirm"
	}
	out := map[string]any{
		"mcp_api_token":         rt.MCPAPIToken,
		"safety_default_action": action,
		"demo_mode":             rt.DemoMode,
	}
	if setting, err := s.App.GetSetting(ctx, "global"); err == nil {
		if m, ok := setting.Value.(map[string]any); ok {
			for k, v := range m {
				if _, reserved := out[k]; !reserved {
					out[k] = v
				}
			}
		}
	}
	return out
}

func (s *Server) settingsGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.settingsSnapshot(r.Context()))
}

func (s *Server) settingsPut(w http.ResponseWriter, r *http.Request) {
	var patch map[string]any
	if err := decodeBody(r, &patch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if patch == nil {
		patch = map[string]any{}
	}
	next := s.Config.Runtime()
	if v, ok := patch["mcp_api_token"]; ok && v != nil {
		str, ok := v.(string)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "mcp_api_token 必须是字符串"})
			return
		}
		next.MCPAPIToken = str
	}
	if v, ok := patch["safety_default_action"]; ok && v != nil {
		str, ok := v.(string)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "safety_default_action 必须是字符串"})
			return
		}
		action := strings.TrimSpace(str)
		if action == "" {
			action = "confirm"
		}
		// 唯一刻意保留的 400：AGENTS.md 2.3/2.5 禁止任何运行时开关整体跳过审批，
		// 策略矩阵是唯一判定来源。其余取值必须可用，不能拿校验当借口拒绝设置保存。
		if action == "allow" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "禁止整体跳过审批，策略矩阵是唯一判定来源"})
			return
		}
		if action != "confirm" && action != "block" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "safety_default_action 只支持 confirm 或 block"})
			return
		}
		next.SafetyDefaultAction = action
	}
	if v, ok := patch["demo_mode"]; ok && v != nil {
		flag, ok := v.(bool)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "demo_mode 必须是布尔值"})
			return
		}
		next.DemoMode = flag
	}

	// 合并历史 KV 与本次 patch，契约三字段以规范化后的运行时值为准。
	merged := map[string]any{}
	if setting, err := s.App.GetSetting(r.Context(), "global"); err == nil {
		if m, ok := setting.Value.(map[string]any); ok {
			maps.Copy(merged, m)
		}
	}
	maps.Copy(merged, patch)
	merged["mcp_api_token"] = next.MCPAPIToken
	merged["safety_default_action"] = next.SafetyDefaultAction
	merged["demo_mode"] = next.DemoMode

	// 与 Python 版 save_runtime_settings 对齐：写回 .env（重启仍生效）、
	// 原子替换运行时设置（当前进程立即生效），再落 WAL 保留审计轨迹。
	envPath := filepath.Join(s.Config.WorkspaceDir, ".env")
	if err := config.SetEnvFileKeys(envPath, map[string]string{
		"LUI_MCP_API_TOKEN":         next.MCPAPIToken,
		"LUI_SAFETY_DEFAULT_ACTION": next.SafetyDefaultAction,
		"LUI_DEMO_MODE":             strconv.FormatBool(next.DemoMode),
	}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "写入 .env 失败: " + err.Error()})
		return
	}
	if err := s.App.PutSetting(r.Context(), "global", merged); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	s.Config.ApplyRuntime(next)
	writeJSON(w, http.StatusOK, s.settingsSnapshot(r.Context()))
}

// llmStatus / llmSpeedTest 的完整实现见 handlers_llm.go。
// 拆分的目的是把 20 个管理端点的业务逻辑与入口分发解耦。
