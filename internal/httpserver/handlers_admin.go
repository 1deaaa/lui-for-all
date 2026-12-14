package httpserver

import (
	"net/http"
	"time"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/probe"
)

// roleProfile 对应 role_profiles 表；route_accessibility 存于 Accessibility。
// 对齐 Python models/project.py::RoleProfile + RouteAccessibility：
// probe_password 仅内存持有不落 WAL（防明文持久化），
// 可达性按路由存 {accessible, probe_status_code, probe_method, manually_overridden}。
type roleProfile struct {
	ID              string `json:"id"`
	ProjectID       string `json:"project_id"`
	Name            string `json:"name"`
	Description     string `json:"description"`
	ProbeUsername   string `json:"probe_username"`
	ProbePassword   string `json:"-"`
	ProbeStatus     string `json:"probe_status"`
	ProbeError      string `json:"probe_error"`
	RouteCount      int    `json:"route_count"`
	AccessibleCount int    `json:"accessible_count"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
}

// routeAccessibility 是单条路由的可达性记录。
type routeAccessibility struct {
	Accessible         bool   `json:"accessible"`
	ProbeStatusCode    int    `json:"probe_status_code"`
	ProbeMethod        string `json:"probe_method"`
	ManuallyOverridden bool   `json:"manually_overridden"`
}

type projectProfiles struct {
	Profiles       []roleProfile                            `json:"profiles"`
	DefaultRoleID  string                                   `json:"default_role_id"`
	Accessibility  map[string]map[string]routeAccessibility `json:"accessibility"` // profileID -> routeID -> 记录
	ManualOverride map[string]map[string]bool               `json:"manual_override"`
}

func emptyProfiles(projectID string) projectProfiles {
	return projectProfiles{
		Profiles:       []roleProfile{},
		Accessibility:  map[string]map[string]routeAccessibility{},
		ManualOverride: map[string]map[string]bool{},
	}
}

// 注意：projectProfiles 不含 ProjectID 字段（由 key 编码），此处仅为可读性保留注释。

func profileKey(projectID string) string { return "role_profiles:" + projectID }

func (s *Server) loadProfiles(r *http.Request, projectID string) projectProfiles {
	setting, err := s.App.GetSetting(r.Context(), profileKey(projectID))
	if err != nil {
		return emptyProfiles(projectID)
	}
	raw, err := contract.Marshal(setting.Value)
	if err != nil {
		return emptyProfiles(projectID)
	}
	var out projectProfiles
	// 兼容旧 bool 结构：早期版本 Accessibility 存 map[route]bool，
	// 回放时按 accessible 原样升级为 routeAccessibility。
	var legacy struct {
		Profiles       []roleProfile              `json:"profiles"`
		DefaultRoleID  string                     `json:"default_role_id"`
		Accessibility  map[string]map[string]any  `json:"accessibility"`
		ManualOverride map[string]map[string]bool `json:"manual_override"`
	}
	if err := contract.Unmarshal(raw, &legacy); err != nil {
		return emptyProfiles(projectID)
	}
	out.Profiles = legacy.Profiles
	out.DefaultRoleID = legacy.DefaultRoleID
	out.Accessibility = map[string]map[string]routeAccessibility{}
	for pid, m := range legacy.Accessibility {
		converted := map[string]routeAccessibility{}
		for routeID, v := range m {
			switch x := v.(type) {
			case bool:
				converted[routeID] = routeAccessibility{Accessible: x}
			case map[string]any:
				rec := routeAccessibility{}
				if b, ok := x["accessible"].(bool); ok {
					rec.Accessible = b
				}
				if n, ok := x["probe_status_code"].(float64); ok {
					rec.ProbeStatusCode = int(n)
				}
				if s, ok := x["probe_method"].(string); ok {
					rec.ProbeMethod = s
				}
				if b, ok := x["manually_overridden"].(bool); ok {
					rec.ManuallyOverridden = b
				}
				converted[routeID] = rec
			}
		}
		out.Accessibility[pid] = converted
	}
	out.ManualOverride = legacy.ManualOverride
	if out.Accessibility == nil {
		out.Accessibility = map[string]map[string]routeAccessibility{}
	}
	if out.ManualOverride == nil {
		out.ManualOverride = map[string]map[string]bool{}
	}
	if out.Profiles == nil {
		out.Profiles = []roleProfile{}
	}
	return out
}

func (s *Server) saveProfiles(r *http.Request, projectID string, p projectProfiles) error {
	return s.App.PutSetting(r.Context(), profileKey(projectID), p)
}

func findProfile(p projectProfiles, id string) (roleProfile, int) {
	for i, item := range p.Profiles {
		if item.ID == id {
			return item, i
		}
	}
	return roleProfile{}, -1
}

// roleProfiles 实现角色画像的 7 个端点：CRUD、重新探测、可达性覆盖、默认角色。
func (s *Server) roleProfiles(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		projectID := r.PathValue("id")
		p := s.loadProfiles(r, projectID)
		pid := r.PathValue("pid")
		switch name {
		case "role_profiles_list":
			writeJSON(w, http.StatusOK, map[string]any{
				"profiles": p.Profiles, "default_role_id": p.DefaultRoleID,
				"project_id": projectID, "count": len(p.Profiles),
			})
		case "role_profiles_create":
			var body struct {
				Name          string `json:"name"`
				Description   string `json:"description"`
				ProbeUsername string `json:"probe_username"`
				ProbePassword string `json:"probe_password"`
			}
			if err := decodeBody(r, &body); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
			if body.Name == "" {
				body.Name = "新画像"
			}
			now := s.Clock.Now().Format(time.RFC3339)
			item := roleProfile{
				ID: contract.NewID(), ProjectID: projectID, Name: body.Name,
				Description: body.Description, ProbeUsername: body.ProbeUsername,
				ProbeStatus: "pending", CreatedAt: now, UpdatedAt: now,
			}
			p.Profiles = append(p.Profiles, item)
			if err := s.saveProfiles(r, projectID, p); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			// 凭据不落设置项（避免明文持久化到 WAL）
			writeJSON(w, http.StatusOK, map[string]any{"profile": item})
		case "role_profiles_get":
			item, idx := findProfile(p, pid)
			if idx < 0 {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "画像不存在"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"profile": item, "accessibility": p.Accessibility[pid],
			})
		case "role_profiles_reprobe":
			item, idx := findProfile(p, pid)
			if idx < 0 {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "画像不存在"})
				return
			}
			graph, err := s.App.ActiveGraph(r.Context(), projectID)
			if err != nil {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "尚未发布契约"})
				return
			}
			headers := map[string]string{}
			project, _ := s.App.GetProject(r.Context(), projectID)
			if project.Username != "" && project.LoginRouteID != "" {
				h, err := probe.Login(r.Context(), s.llmHTTPClient(), project.BaseURL,
					project.LoginRouteID, project.LoginFieldUsername, project.LoginFieldPassword,
					project.Username, project.Password)
				if err == nil {
					headers = h
				}
			}
			svc := probe.NewService(s.llmHTTPClient())
			summary, err := svc.Run(r.Context(), projectID, pid, graph.RouteMap.BaseURL, graph.RouteMap.Routes, headers)
			accessible := map[string]routeAccessibility{}
			for _, res := range summary.Results {
				accessible[res.RouteID] = routeAccessibility{
					Accessible: res.Accessible, ProbeStatusCode: res.StatusCode,
					ProbeMethod: res.Method,
				}
			}
			p.Accessibility[pid] = accessible
			item.RouteCount, item.AccessibleCount = summary.RouteCount, summary.AccessibleCount
			item.ProbeStatus, item.ProbeError = "completed", ""
			item.UpdatedAt = s.Clock.Now().Format(time.RFC3339)
			if err != nil {
				item.ProbeStatus, item.ProbeError = "failed", err.Error()
			}
			p.Profiles[idx] = item
			if err := s.saveProfiles(r, projectID, p); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"profile": item, "summary": summary, "status": item.ProbeStatus,
			})
		case "role_profiles_accessibility":
			// 对齐 Python accessible 字段，兼容 Go 早期 allowed 别名。
			var raw map[string]any
			if err := decodeBody(r, &raw); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
			allowed, ok := raw["accessible"].(bool)
			if !ok {
				allowed, ok = raw["allowed"].(bool)
			}
			if !ok {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "缺少 accessible 字段"})
				return
			}
			routeID := r.PathValue("route_id")
			if p.Accessibility[pid] == nil {
				p.Accessibility[pid] = map[string]routeAccessibility{}
			}
			if p.ManualOverride[pid] == nil {
				p.ManualOverride[pid] = map[string]bool{}
			}
			rec := p.Accessibility[pid][routeID]
			rec.Accessible = allowed
			rec.ManuallyOverridden = true
			p.Accessibility[pid][routeID] = rec
			p.ManualOverride[pid][routeID] = true
			if err := s.saveProfiles(r, projectID, p); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"route_id": routeID, "accessible": allowed, "manually_overridden": true,
				// 兼容 Go 早期调用方仍读 allowed。
				"allowed": allowed,
			})
		case "role_profiles_delete":
			_, idx := findProfile(p, pid)
			if idx < 0 {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "画像不存在"})
				return
			}
			p.Profiles = append(p.Profiles[:idx], p.Profiles[idx+1:]...)
			delete(p.Accessibility, pid)
			delete(p.ManualOverride, pid)
			if err := s.saveProfiles(r, projectID, p); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
		case "role_profiles_default":
			var body struct {
				RoleID        string `json:"role_id"`
				RoleProfileID string `json:"role_profile_id"`
			}
			if err := decodeBody(r, &body); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
			// 前端发送 role_profile_id、早期 Go 版发送 role_id，两者都接受；
			// 同时同步到项目实体，使 user-login 的默认画像回退真正生效
			// （此前只写画像里的 DefaultRoleID，项目字段恒空导致回退失效）。
			roleID := body.RoleID
			if roleID == "" {
				roleID = body.RoleProfileID
			}
			p.DefaultRoleID = roleID
			if err := s.saveProfiles(r, projectID, p); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			if project, err := s.App.GetProject(r.Context(), projectID); err == nil {
				project.DefaultRoleProfileID = roleID
				_, _ = s.App.EnsureProject(r.Context(), project)
			}
			writeJSON(w, http.StatusOK, map[string]any{"default_role_id": roleID, "role_profile_id": roleID})
		default:
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "未知画像端点 " + name})
		}
	}
}
