package contract

import (
	"fmt"
	"time"
)

// ParameterHint 描述一个参数的调用提示，字段与 Python 原版
// capability_builder._extract_parameter_hints 输出逐项对齐。
// Default / Example 用 any 承载任意标量或集合字面量，零值（nil）时序列化省略。
type ParameterHint struct {
	Name        string `json:"name,omitempty"`
	Location    string `json:"location,omitempty"`
	Type        string `json:"type,omitempty"`
	Required    bool   `json:"required,omitempty"`
	Description string `json:"description,omitempty"`
	Default     any    `json:"default,omitempty"`
	Example     any    `json:"example,omitempty"`
}

// Capability 是执行阶段可绑定的能力。capability_id 必须是稳定合成键，
// 禁止直接使用 OpenAPI operationId 等可变字段（AGENTS.md 2.2）。
// 末尾 7 个字段是建图阶段产出的描述性增强信息，json tag 与 Python 原版
// app/schemas/capability.py 一致；全部使用 omitempty，零值时序列化完全省略，
// 因此既有的 87 端点 JSON 字节与 WAL 回放不受影响。
type Capability struct {
	CapabilityID         string          `json:"capability_id"`
	RouteID              string          `json:"route_id"`
	Name                 string          `json:"name"`
	Description          string          `json:"description"`
	Domain               string          `json:"domain"`
	Safety               SafetyLevel     `json:"safety"`
	Permission           PermissionLevel `json:"permission"`
	RequiresConfirmation bool            `json:"requires_confirmation"`
	ResponseMode         string          `json:"response_mode"`
	EvidenceRefs         []EvidenceRef   `json:"evidence_refs"`
	Confidence           float64         `json:"confidence"`
	BackedByRoutes       []string        `json:"backed_by_routes"`
	PolicyMetadata       map[string]any  `json:"policy_metadata"`
	Summary              string          `json:"summary,omitempty"`
	UserIntentExamples   []string        `json:"user_intent_examples,omitempty"`
	BestModalities       []string        `json:"best_modalities,omitempty"`
	ParameterHints       []ParameterHint `json:"parameter_hints,omitempty"`
	AIUsageGuidelines    string          `json:"ai_usage_guidelines,omitempty"`
	SourceCodeAnalysis   string          `json:"source_code_analysis,omitempty"`
	DataSensitivity      string          `json:"data_sensitivity,omitempty"`
}

// Validate 校验新增的描述性增强字段。所有增强字段都是可选项：
// 零值一律合法，只有明显非法的枚举取值才会被拒绝，避免任何历史契约
// 在回放时因为缺少新字段而失败。
func (c Capability) Validate() error {
	switch c.DataSensitivity {
	case "", "low", "medium", "high":
	default:
		return fmt.Errorf("Capability %q 的 data_sensitivity 取值非法: %q", c.CapabilityID, c.DataSensitivity)
	}
	return nil
}

// StableCapabilityID 由来源指纹与 route_id 合成稳定标识。
func StableCapabilityID(sourceFingerprint, routeID string) string {
	return "cap_" + DeterministicID("capability", sourceFingerprint, routeID)
}

// CapabilityGraph 是能力图谱的版本化产物。
type CapabilityGraph struct {
	Version           VersionInfo    `json:"version"`
	ProjectID         string         `json:"project_id"`
	RouteMapVersionID string         `json:"route_map_version_id"`
	Capabilities      []Capability   `json:"capabilities"`
	DomainSummary     string         `json:"domain_summary"`
	GeneratedAt       time.Time      `json:"generated_at"`
	BuildStatus       BuildStatus    `json:"build_status"`
	Confidence        float64        `json:"confidence"`
	EvidenceRefs      []EvidenceRef  `json:"evidence_refs"`
	PolicyMetadata    map[string]any `json:"policy_metadata"`
}

// Validate 校验能力图谱完整性。
func (g *CapabilityGraph) Validate() error {
	if err := g.Version.Validate(); err != nil {
		return err
	}
	if g.ProjectID == "" || g.RouteMapVersionID == "" || g.GeneratedAt.IsZero() {
		return fmt.Errorf("CapabilityGraph 缺少项目/绑定版本/生成时间")
	}
	seen := make(map[string]bool, len(g.Capabilities))
	for _, c := range g.Capabilities {
		if c.CapabilityID == "" || c.RouteID == "" || !ValidSafetyLevel(c.Safety) {
			return fmt.Errorf("CapabilityGraph 含非法能力 %+v", c)
		}
		// 新增的描述性增强字段一并纳入校验；零值合法，不改变既有判定结论。
		if err := c.Validate(); err != nil {
			return err
		}
		if seen[c.CapabilityID] {
			return fmt.Errorf("CapabilityGraph 含重复 capability_id %q", c.CapabilityID)
		}
		seen[c.CapabilityID] = true
	}
	return nil
}

// Find 按 capability_id 查找能力。
func (g *CapabilityGraph) Find(id string) (Capability, bool) {
	for _, c := range g.Capabilities {
		if c.CapabilityID == id {
			return c, true
		}
	}
	return Capability{}, false
}
