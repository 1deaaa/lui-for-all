// Package policy 提供安全等级判定、权限校验与 8 条字段脱敏规则。
// 与 Python 版 app/policy 一一对应；Go 版把两套互相冲突的 ExecutionMatrix
// 统一收敛到 contract.ExecutionMatrix（唯一的运行时权威判定）。
package policy

import (
	"fmt"
	"regexp"
	"strings"

	"lui-for-all/backend/internal/contract"
)

var adminKeywords = []string{
	"admin", "system", "permission", "role", "user", "delete", "remove", "drop", "truncate",
}
var sensitiveKeywords = []string{
	"password", "secret", "token", "key", "credential", "auth", "session", "private", "config",
}

// Classify 复刻 SafetyClassifier.classify 的优先级表（首次命中即返回）。
func Classify(method, path string) contract.SafetyLevel {
	lower := strings.ToLower(path)
	for _, kw := range adminKeywords {
		if strings.Contains(lower, kw) {
			return contract.SafetyCritical
		}
	}
	for _, kw := range sensitiveKeywords {
		if strings.Contains(lower, kw) {
			if method == "GET" || method == "HEAD" {
				return contract.SafetyReadonlySensitive
			}
			// 原版此处是 HARD_WRITE（走审批而非阻断），映射到 5 级契约的 hard_write。
			return contract.SafetyHardWrite
		}
	}
	switch strings.ToUpper(method) {
	case "GET", "HEAD", "OPTIONS":
		return contract.SafetyReadonlySafe
	case "DELETE":
		return contract.SafetyHardWrite
	case "POST", "PUT", "PATCH":
		if strings.Contains(lower, "delete") || strings.Contains(lower, "remove") {
			return contract.SafetyHardWrite
		}
		return contract.SafetySoftWrite
	default:
		return contract.SafetySoftWrite
	}
}

// ClassificationSignals 返回可解释的判定依据，供审计与能力证据使用。
func ClassificationSignals(method, path string) []string {
	lower := strings.ToLower(path)
	out := []string{"method=" + strings.ToUpper(method)}
	for _, kw := range adminKeywords {
		if strings.Contains(lower, kw) {
			out = append(out, "admin_keyword="+kw)
		}
	}
	for _, kw := range sensitiveKeywords {
		if strings.Contains(lower, kw) {
			out = append(out, "sensitive_keyword="+kw)
		}
	}
	return out
}

// CheckPermission 复刻 PermissionChecker.check_permission 的判定与拒绝原因。
func CheckPermission(p contract.Principal, required contract.PermissionLevel) (bool, string) {
	effective := contract.PermissionPublic
	switch {
	case p.IsAdmin():
		effective = contract.PermissionAdmin
	case p.Subject != "" && p.Kind == "user":
		effective = contract.PermissionAuthenticated
	case p.Subject != "":
		effective = contract.PermissionAuthenticated
	}
	if p.HasScope("operator") {
		effective = contract.PermissionOperator
	}
	if contract.RankPermission(effective) < contract.RankPermission(required) {
		switch required {
		case contract.PermissionAuthenticated:
			return false, "需要登录才能执行此操作"
		case contract.PermissionOperator:
			return false, "需要运营权限"
		case contract.PermissionAdmin:
			return false, "需要管理员权限"
		default:
			return false, "权限不足"
		}
	}
	return true, ""
}

// 8 条脱敏规则（与 redaction.py 的 default_redactor 完全一致，仅对字符串值生效）。
type redactionRule struct {
	field   *regexp.Regexp
	value   *regexp.Regexp
	replace string
}

var redactionRules = []redactionRule{
	{regexp.MustCompile(`(?i)password`), regexp.MustCompile(`.*`), "***REDACTED***"},
	{regexp.MustCompile(`(?i)token`), regexp.MustCompile(`.*`), "***REDACTED***"},
	{regexp.MustCompile(`(?i)api_key`), regexp.MustCompile(`.*`), "***REDACTED***"},
	{regexp.MustCompile(`(?i)secret`), regexp.MustCompile(`.*`), "***REDACTED***"},
	{regexp.MustCompile(`(?i)credential`), regexp.MustCompile(`.*`), "***REDACTED***"},
	{regexp.MustCompile(`(?i)email`), regexp.MustCompile(`^(.)[^@]*(@.*)$`), "${1}***${2}"},
	{regexp.MustCompile(`(?i)phone`), regexp.MustCompile(`^(\d{3})\d*(\d{4})$`), "${1}****${2}"},
	{regexp.MustCompile(`(?i)id_card`), regexp.MustCompile(`^(\d{4})\d*(\d{4})$`), "${1}***********${2}"},
}

// RedactField 对单个字段名 + 字符串值应用首条命中规则。
func RedactField(field, value string) string {
	for _, rule := range redactionRules {
		if !rule.field.MatchString(field) {
			continue
		}
		if rule.value.MatchString(value) {
			return rule.value.ReplaceAllString(value, rule.replace)
		}
		return rule.replace
	}
	return value
}

// Redact 递归脱敏 map / slice，非字符串值原样保留（与 Python 版一致）。
func Redact(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			if s, ok := item.(string); ok {
				out[k] = RedactField(k, s)
			} else {
				out[k] = Redact(item)
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = Redact(item)
		}
		return out
	case string:
		return x
	default:
		return v
	}
}

// Verdict 是策略门面的可审计输出。
type Verdict struct {
	RouteID        string
	Action         contract.Action
	Safety         contract.SafetyLevel
	Permission     contract.PermissionLevel
	Reasons        []string
	RedactResponse bool
	ApprovalTTL    int
}

// Evaluate 组合安全分类、权限与唯一执行矩阵。
func Evaluate(p contract.Principal, routeID, method, path string, llmReported string) (Verdict, error) {
	safety := Classify(method, path)
	required := contract.PermissionAuthenticated
	if contract.IsWrite(safety) {
		required = contract.PermissionOperator
	}
	if safety == contract.SafetyCritical {
		required = contract.PermissionAdmin
	}
	allowed, reason := CheckPermission(p, required)
	v := Verdict{
		RouteID: routeID, Safety: safety, Permission: required,
		Reasons:     ClassificationSignals(method, path),
		ApprovalTTL: 300,
	}
	if llmReported != "" && llmReported != string(safety) {
		v.Reasons = append(v.Reasons, "忽略 LLM 自报安全等级: "+llmReported)
	}
	if !allowed {
		v.Action = contract.ActionBlock
		v.Reasons = append(v.Reasons, reason)
		return v, fmt.Errorf("%s", reason)
	}
	v.Action = contract.ActionFor(safety, !contract.IsWrite(safety))
	v.RedactResponse = v.Action == contract.ActionRedact
	return v, nil
}
