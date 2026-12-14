package build

import (
	"context"
	"fmt"
	"strings"

	"lui-for-all/backend/internal/contract"
)

// SemanticEvidence 是语义解释层的产物，只作为建图证据，不能替代服务端策略判定。
type SemanticEvidence struct {
	Domain     string
	Safety     contract.SafetyLevel
	Confidence float64
	Refs       []contract.EvidenceRef
}

// SemanticProvider 把语法片段解释为语义证据。实现不得按适配器名称做框架分支。
type SemanticProvider interface {
	Interpret(ctx context.Context, s RouteSnippet) (SemanticEvidence, error)
}

// CandidateProvider 是可选的 LLM 候选提供者。它只能给出候选摘要/领域/安全等级，
// 最终安全等级一律由服务端规则表覆盖（AGENTS.md 2.3）。
type CandidateProvider interface {
	Candidate(ctx context.Context, s RouteSnippet) (SemanticEvidence, error)
}

// RuleSemanticProvider 是默认语义提供者：按标准化后的 HTTP 方法与路径特征判定。
type RuleSemanticProvider struct{}

var sensitivePathWords = []string{"user", "account", "credential", "secret", "token", "password", "admin", "private", "profile"}
var dangerousPathWords = []string{"delete", "purge", "reset", "destroy", "batch", "bulk", "force", "admin", "revoke"}

// Interpret 只用 Method / Path / Evidence 这些标准化字段，不读取 AdapterName。
func (RuleSemanticProvider) Interpret(ctx context.Context, s RouteSnippet) (SemanticEvidence, error) {
	if err := ctx.Err(); err != nil {
		return SemanticEvidence{}, err
	}
	method := strings.ToUpper(s.Method)
	lower := strings.ToLower(s.Path)
	confidence := 0.9
	safety := contract.SafetyReadonlySafe
	switch method {
	case "GET", "HEAD", "OPTIONS":
		for _, word := range sensitivePathWords {
			if strings.Contains(lower, word) {
				safety = contract.SafetyReadonlySensitive
				confidence = 0.6
				break
			}
		}
	case "POST", "PUT", "PATCH", "DELETE":
		safety = contract.SafetySoftWrite
		for _, word := range dangerousPathWords {
			if strings.Contains(lower, word) {
				safety = contract.SafetyCritical
				confidence = 0.6
				break
			}
		}
	default:
		return SemanticEvidence{}, fmt.Errorf("不支持的 HTTP 方法 %q", s.Method)
	}
	source := s.FilePath
	if s.StartLine > 0 {
		source = fmt.Sprintf("%s:%d-%d", s.FilePath, s.StartLine, s.EndLine)
	}
	return SemanticEvidence{
		Domain:     domainOf(lower),
		Safety:     safety,
		Confidence: confidence,
		Refs: []contract.EvidenceRef{{
			Type: "syntax_location", Source: source, Confidence: confidence,
		}},
	}, nil
}

func domainOf(path string) string {
	parts := strings.SplitSeq(strings.Trim(path, "/"), "/")
	for p := range parts {
		if p != "" && !strings.HasPrefix(p, "{") && !strings.Contains(p, ":") {
			return p
		}
	}
	return "general"
}

// CompositeProvider 合并规则与 LLM 候选：候选只提供 Domain，
// Safety 与 Confidence 由服务端规则表决定，杜绝 LLM 自报安全等级。
type CompositeProvider struct {
	Rule      SemanticProvider
	Candidate CandidateProvider
	// OnError 上报规则阶段或候选阶段的失败，供主代理显式记录，不再静默吞掉。
	OnError func(error)
}

// Interpret 实现 SemanticProvider。
func (p CompositeProvider) Interpret(ctx context.Context, s RouteSnippet) (SemanticEvidence, error) {
	base, err := p.Rule.Interpret(ctx, s)
	if err != nil {
		p.reportError(fmt.Errorf("规则语义判定失败 [%s]: %w", s.RouteID(), err))
		return SemanticEvidence{}, err
	}
	if p.Candidate == nil {
		return base, nil
	}
	candidate, err := p.Candidate.Candidate(ctx, s)
	if err != nil {
		// 候选失败不改变服务端判定结果，但错误必须通过 OnError 显式上报。
		p.reportError(fmt.Errorf("LLM 候选判定失败 [%s]: %w", s.RouteID(), err))
		return base, nil
	}
	if candidate.Domain != "" {
		base.Domain = candidate.Domain
	}
	base.Refs = append(base.Refs, candidate.Refs...)
	return base, nil
}

func (p CompositeProvider) reportError(err error) {
	if p.OnError != nil {
		p.OnError(err)
	}
}
