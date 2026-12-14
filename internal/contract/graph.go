package contract

import "time"

// GraphArtifact 是一次建图事务产出的完整版本化契约。
// RouteMap 与 CapabilityGraph 必须一起保存、一起发布，不允许只落摘要字段。
type GraphArtifact struct {
	ProjectID       string          `json:"project_id"`
	RouteMap        RouteMap        `json:"route_map"`
	CapabilityGraph CapabilityGraph `json:"capability_graph"`
	PublishedAt     time.Time       `json:"published_at"`
	Active          bool            `json:"active"`
}

// Validate 校验同一次事务中两份契约的版本绑定与完整性。
func (a *GraphArtifact) Validate() error {
	if a.ProjectID == "" {
		return ErrInvalidGraph("缺少 project_id")
	}
	if err := a.RouteMap.Validate(); err != nil {
		return err
	}
	if err := a.CapabilityGraph.Validate(); err != nil {
		return err
	}
	if a.RouteMap.ProjectID != a.ProjectID || a.CapabilityGraph.ProjectID != a.ProjectID {
		return ErrInvalidGraph("契约与项目边界不一致")
	}
	if a.CapabilityGraph.RouteMapVersionID != a.RouteMap.Version.ID {
		return ErrInvalidGraph("能力图谱未绑定本次 RouteMap 版本")
	}
	for _, c := range a.CapabilityGraph.Capabilities {
		if _, ok := a.RouteMap.Find(c.RouteID); !ok {
			return ErrInvalidGraph("能力引用了不存在的 route_id: " + c.RouteID)
		}
	}
	return nil
}

// ErrInvalidGraph 构造契约校验错误。
func ErrInvalidGraph(msg string) error {
	return &GraphError{Message: msg}
}

// GraphError 表示契约不合法，执行阶段必须拒绝绑定。
type GraphError struct{ Message string }

// Error 实现 error 接口。
func (e *GraphError) Error() string { return "非法图契约: " + e.Message }
