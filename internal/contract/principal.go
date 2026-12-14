package contract

// Principal 是服务端认证与项目边界校验的结果。
// 前端、MCP 客户端或 LLM 传入的「已批准」「角色」字段只能作为候选，
// 不得直接构成本结构（AGENTS.md 2.5）。
type Principal struct {
	Subject       string   `json:"sub"`
	Kind          string   `json:"kind"` // "admin" | "user"
	ProjectID     string   `json:"project_id"`
	ProjectSlug   string   `json:"project_slug"`
	SessionID     string   `json:"session_id"`
	RoleID        string   `json:"role_id"`
	RoleProfileID string   `json:"role_profile_id"`
	Username      string   `json:"username"`
	Scopes        []string `json:"scopes"`
}

// IsAdmin 判断是否为管理端主体。
func (p Principal) IsAdmin() bool {
	return p.Kind == "admin"
}

// HasProjectScope 校验项目边界。
func (p Principal) HasProjectScope(projectID string) bool {
	if p.IsAdmin() {
		return true
	}
	return projectID != "" && p.ProjectID == projectID
}

// HasScope 判断是否具备指定作用域。
func (p Principal) HasScope(scope string) bool {
	for _, s := range p.Scopes {
		if s == scope || s == "*" {
			return true
		}
	}
	return false
}
