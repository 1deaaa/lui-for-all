package execution

import (
	"context"
	"fmt"

	"lui-for-all/backend/internal/contract"
)

// PolicyInput 是策略门面的唯一输入。LLM 自报的安全等级只能作为观察字段，
// 绝不能覆盖服务端能力表中的等级。
type PolicyInput struct {
	Principal          contract.Principal
	ProjectID          string
	Capability         contract.Capability
	RouteID            string
	AccessibleRouteIDs map[string]bool
	LLMReportedSafety  string
}

// PolicyVerdict 是策略门面输出，供执行门面与审计共用。
type PolicyVerdict struct {
	Action           contract.Action `json:"action"`
	Reason           string          `json:"reason"`
	RequiresApproval bool            `json:"requires_approval"`
	RedactResponse   bool            `json:"redact_response"`
	IgnoredLLMSafety bool            `json:"ignored_llm_safety"`
}

// PolicyFacade 是唯一的策略门面。所有只读与写入调用都必须经过它。
type PolicyFacade struct{}

// Evaluate 按顺序执行服务端认证、项目边界、权限、可达性与安全等级判定。
func (p *PolicyFacade) Evaluate(ctx context.Context, in PolicyInput) (PolicyVerdict, error) {
	if err := ctx.Err(); err != nil {
		return PolicyVerdict{}, err
	}
	block := func(reason string) (PolicyVerdict, error) {
		return PolicyVerdict{Action: contract.ActionBlock, Reason: reason}, nil
	}
	if in.Principal.Subject == "" {
		return block("缺少服务端认证主体")
	}
	if !in.Principal.HasProjectScope(in.ProjectID) {
		return block("主体越出项目边界")
	}
	principalRank := contract.RankPermission(contract.PermissionAuthenticated)
	if in.Principal.IsAdmin() {
		principalRank = contract.RankPermission(contract.PermissionAdmin)
	} else if in.Principal.HasScope("operator") {
		principalRank = contract.RankPermission(contract.PermissionOperator)
	}
	if principalRank < contract.RankPermission(in.Capability.Permission) {
		return block("权限等级不足")
	}
	// 可达集为空也必须拒绝（fail-closed），修复 Python 版空集合绕过问题。
	if len(in.AccessibleRouteIDs) == 0 || !in.AccessibleRouteIDs[in.RouteID] {
		return block("路由不在当前角色的可达集合内")
	}
	if !contract.ValidSafetyLevel(in.Capability.Safety) {
		return block("能力安全等级非法")
	}
	action := contract.ActionFor(in.Capability.Safety, !contract.IsWrite(in.Capability.Safety))
	verdict := PolicyVerdict{
		Action: action,
		Reason: fmt.Sprintf("服务端能力表判定 safety=%s action=%s", in.Capability.Safety, action),
	}
	if in.LLMReportedSafety != "" && in.LLMReportedSafety != string(in.Capability.Safety) {
		verdict.IgnoredLLMSafety = true
	}
	switch action {
	case contract.ActionBlock:
		verdict.Reason += "；CRITICAL 能力一律阻断"
	case contract.ActionConfirm:
		verdict.RequiresApproval = true
	case contract.ActionRedact:
		verdict.RedactResponse = true
	}
	return verdict, nil
}
