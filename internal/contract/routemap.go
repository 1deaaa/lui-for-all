package contract

import (
	"fmt"
	"sort"
	"time"
)

// Parameter 描述路由参数，完整保存以避免回读时只恢复摘要字段（AGENTS.md 2.2）。
// 对齐 Python openapi_ingestor：保留 description / example。
type Parameter struct {
	Name        string `json:"name"`
	In          string `json:"in"` // path | query | header | cookie | body
	Type        string `json:"type"`
	Required    bool   `json:"required"`
	Default     any    `json:"default"`
	Description string `json:"description,omitempty"`
	Example     any    `json:"example,omitempty"`
}

// RequestField 描述请求体字段。
type RequestField struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Required    bool   `json:"required"`
	Description string `json:"description,omitempty"`
	Example     any    `json:"example,omitempty"`
}

// ResponseSpec 描述响应规格。
type ResponseSpec struct {
	StatusCode  int            `json:"status_code"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"schema"`
	SchemaRef   string         `json:"schema_ref"`
	IsStreaming bool           `json:"is_streaming"`
}

// RouteInfo 是建图阶段发现的单个路由。
type RouteInfo struct {
	RouteID             string                `json:"route_id"`
	Method              string                `json:"method"`
	Path                string                `json:"path"`
	OperationID         string                `json:"operation_id"` // 仅作显示名，禁止充当长期身份
	Summary             string                `json:"summary"`
	Description         string                `json:"description"`
	Parameters          []Parameter           `json:"parameters"`
	RequestBodyFields   []RequestField        `json:"request_body_fields"`
	RequestBodyRef      string                `json:"request_body_ref"`
	Responses           []ResponseSpec        `json:"responses"`
	ResponseIsStreaming bool                  `json:"response_is_streaming"`
	Deprecated          bool                  `json:"deprecated"`
	Security            []map[string][]string `json:"security"`
	Tags                []string              `json:"tags"`
	EvidenceRefs        []EvidenceRef         `json:"evidence_refs"`
}

// RouteMap 是建图阶段产出、执行阶段消费的版本化契约。
type RouteMap struct {
	Version           VersionInfo    `json:"version"`
	ProjectID         string         `json:"project_id"`
	BaseURL           string         `json:"base_url"`
	Source            string         `json:"source"` // "openapi" | "ast"
	SourceFingerprint string         `json:"source_fingerprint"`
	Routes            []RouteInfo    `json:"routes"`
	Schemas           map[string]any `json:"schemas"`
	EvidenceRefs      []EvidenceRef  `json:"evidence_refs"`
	Aliases           []AliasRecord  `json:"aliases"`
	DiscoveredAt      time.Time      `json:"discovered_at"`
	BuildStatus       BuildStatus    `json:"build_status"`
	Confidence        float64        `json:"confidence"`
	PolicyMetadata    map[string]any `json:"policy_metadata"`
}

// Validate 校验契约完整性，执行阶段只接受通过校验的版本。
func (m *RouteMap) Validate() error {
	if err := m.Version.Validate(); err != nil {
		return err
	}
	if m.ProjectID == "" || m.SourceFingerprint == "" || m.DiscoveredAt.IsZero() {
		return fmt.Errorf("RouteMap 缺少项目/来源指纹/发现时间")
	}
	seen := make(map[string]bool, len(m.Routes))
	for _, r := range m.Routes {
		if r.RouteID == "" || r.Method == "" || r.Path == "" {
			return fmt.Errorf("RouteMap 含非法路由 %+v", r)
		}
		if seen[r.RouteID] {
			return fmt.Errorf("RouteMap 含重复 route_id %q", r.RouteID)
		}
		seen[r.RouteID] = true
	}
	return nil
}

// Find 按 route_id 查找路由，能力绑定必须走这里而不是信任 LLM 给出的路径。
func (m *RouteMap) Find(routeID string) (RouteInfo, bool) {
	for _, r := range m.Routes {
		if r.RouteID == routeID {
			return r, true
		}
	}
	return RouteInfo{}, false
}

// RouteIDs 返回排序后的全部 route_id，便于契约比对与测试。
func (m *RouteMap) RouteIDs() []string {
	ids := make([]string, 0, len(m.Routes))
	for _, r := range m.Routes {
		ids = append(ids, r.RouteID)
	}
	sort.Strings(ids)
	return ids
}

// DiffRouteIDs 计算两个版本之间的新增与消失路由，用于生成别名/失效关系。
func DiffRouteIDs(old, next *RouteMap) (added, removed []string) {
	oldSet := map[string]bool{}
	for _, id := range old.RouteIDs() {
		oldSet[id] = true
	}
	nextSet := map[string]bool{}
	for _, id := range next.RouteIDs() {
		nextSet[id] = true
	}
	for id := range nextSet {
		if !oldSet[id] {
			added = append(added, id)
		}
	}
	for id := range oldSet {
		if !nextSet[id] {
			removed = append(removed, id)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	return added, removed
}
