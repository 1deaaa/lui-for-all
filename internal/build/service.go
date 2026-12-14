package build

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/store"
)

// Service 编排一次建图：输入证据 -> RouteMap -> CapabilityGraph -> 单事务发布。
type Service struct {
	Store     *store.Facade
	Clock     clock.Clock
	Extractor *Extractor
	Semantic  SemanticProvider
	// Analyzer 可选：注入后走 32K 分块 + LLM 能力分析；未注入时用规则分析。
	// 无论是否注入，安全等级始终由服务端规则表唯一决定（AGENTS.md 2.3）。
	Analyzer *CapabilityAnalyzer
	// HTTPClient 可选：未注入 OpenAPI 字节但配置了 OpenAPIURL 时自动拉取；
	// 为 nil 时用带超时的默认客户端。建图自动拉取缺失曾是已确认的降级项。
	HTTPClient *http.Client
	// ContextGenerator 可选：注入后生成项目全局上下文并写入每条能力的
	// SourceCodeAnalysis；未注入或失败时回退到文档扫描提供的确定性摘要，
	// 错误通过 OnContextError 显式上报，绝不静默丢弃。
	ContextGenerator func(ctx context.Context, sourcePath string) (string, error)
	OnContextError   func(error)
}

// DiscoverRequest 是一次建图的输入。
type DiscoverRequest struct {
	ProjectID  string
	BaseURL    string
	SourcePath string
	OpenAPI    []byte
	// OpenAPIURL 未给出 OpenAPI 字节时自动拉取的文档地址；
	// 为空时按 BaseURL + /openapi.json 推导（agent 运行时同源惯例）。
	OpenAPIURL string
}

// NewService 构造默认建图服务：6 个语法适配器 + 服务端规则语义提供者。
func NewService(f *store.Facade, c clock.Clock) *Service {
	return &Service{
		Store:     f,
		Clock:     c,
		Extractor: &Extractor{Registry: DefaultRegistry()},
		Semantic:  RuleSemanticProvider{},
	}
}

// fetchOpenAPIDocument 按地址拉取 OpenAPI 文档；失败返回 error 供 Discover 回退 AST。
func (s *Service) fetchOpenAPIDocument(ctx context.Context, url string) ([]byte, error) {
	client := s.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("拉取 OpenAPI 文档返回 %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
}

// Discover 生成并发布一份新的版本化契约。
func (s *Service) Discover(ctx context.Context, req DiscoverRequest) (contract.GraphArtifact, error) {
	if req.ProjectID == "" {
		return contract.GraphArtifact{}, fmt.Errorf("缺少 project_id")
	}
	now := s.Clock.Now()
	var routeMap contract.RouteMap
	var evidence map[string]SemanticEvidence
	// snippetByID 是喂给能力分析器的源码上下文（route_id -> 完整声明块）。
	snippetByID := map[string]string{}

	// 未给出字节文档但配置了地址（或可从 BaseURL 推导）时自动拉取；
	// 拉取失败时回退到 AST 建图（与 Python 原版 OpenAPI 优先、失败回退一致），
	// 且必须同时具备源码，否则显式报错，绝不静默产出空契约。
	if len(req.OpenAPI) == 0 && req.SourcePath != "" {
		openAPIURL := strings.TrimSpace(req.OpenAPIURL)
		if openAPIURL == "" && req.BaseURL != "" {
			openAPIURL = strings.TrimSuffix(req.BaseURL, "/") + "/openapi.json"
		}
		if openAPIURL != "" {
			if raw, err := s.fetchOpenAPIDocument(ctx, openAPIURL); err == nil && len(raw) > 0 {
				req.OpenAPI = raw
			}
		}
	}

	if len(req.OpenAPI) > 0 {
		fingerprint := contract.Fingerprint("openapi", req.ProjectID, req.BaseURL, string(req.OpenAPI))
		var err error
		routeMap, err = IngestOpenAPI(req.OpenAPI, req.ProjectID, req.BaseURL, fingerprint, now)
		if err != nil {
			return contract.GraphArtifact{}, err
		}
		evidence = s.openAPIEvidence(&routeMap)
		// 原版 capability_builder 的做法：有 OpenAPI 也有源码时，用 OpenAPI 定
		// 契约结构，再用源码片段补请求体字段与代码证据。此前 Go 版 if/else 二选一，
		// 有 OpenAPI 就完全不读源码，等于丢掉了整条代码证据链。
		if req.SourcePath != "" {
			snippetByID = s.attachSourceEvidence(ctx, &routeMap, req.SourcePath, now)
		}
	} else {
		if req.SourcePath == "" {
			return contract.GraphArtifact{}, fmt.Errorf("必须提供 OpenAPI 或源码路径")
		}
		src, err := ReadSource(req.SourcePath, 500, 512*1024)
		if err != nil {
			return contract.GraphArtifact{}, err
		}
		fingerprint := fingerprintOfSource(req, src)
		var err2 error
		routeMap, evidence, snippetByID, err2 = s.fromAST(ctx, req, src, fingerprint, now)
		if err2 != nil {
			return contract.GraphArtifact{}, err2
		}
	}

	// 与当前发布版本比对，显式记录身份迁移/别名/失效关系，禁止静默生成新身份。
	if old, err := s.Store.ActiveGraph(ctx, req.ProjectID); err == nil {
		routeMap.Aliases = buildAliases(&old.RouteMap, &routeMap, now)
	}

	analyses := s.analyze(ctx, &routeMap, snippetByID)
	// 项目上下文接线：注入生成器时把全局概述写入每条能力的 SourceCodeAnalysis
	// （与原版 generate_project_context 的全局上下文注入等价）；生成失败时
	// 上报错误并保留规则分析原文，绝不静默丢弃。
	if s.ContextGenerator != nil && req.SourcePath != "" {
		if projectContext, err := s.ContextGenerator(ctx, req.SourcePath); err != nil {
			if s.OnContextError != nil {
				s.OnContextError(err)
			}
		} else if strings.TrimSpace(projectContext) != "" {
			for routeID, a := range analyses {
				if strings.TrimSpace(a.SourceCodeAnalysis) == "" {
					a.SourceCodeAnalysis = projectContext
				} else {
					a.SourceCodeAnalysis = projectContext + "\n" + a.SourceCodeAnalysis
				}
				analyses[routeID] = a
			}
		}
	}
	graph, err := s.buildCapabilities(routeMap, evidence, analyses, now)
	if err != nil {
		return contract.GraphArtifact{}, err
	}
	artifact := contract.GraphArtifact{
		ProjectID:       req.ProjectID,
		RouteMap:        routeMap,
		CapabilityGraph: graph,
	}
	if err := artifact.Validate(); err != nil {
		return contract.GraphArtifact{}, err
	}
	if err := s.Store.CommitGraph(ctx, artifact, now); err != nil {
		return contract.GraphArtifact{}, fmt.Errorf("图产物事务提交失败: %w", err)
	}
	// 项目版本字段是第二个事务，写入顺序固定为先契约后项目状态。
	if p, err := s.Store.GetProject(ctx, req.ProjectID); err == nil {
		p.RouteMapVersionID = routeMap.Version.ID
		p.CapabilityGraphVersionID = graph.Version.ID
		p.DiscoveryStatus = "completed"
		p.UpdatedAt = now
		if err := s.Store.PutProject(ctx, p); err != nil {
			return contract.GraphArtifact{}, fmt.Errorf("更新项目版本字段失败: %w", err)
		}
	}
	return artifact, nil
}

// GetActiveGraph 完整回读当前发布的契约，包含参数、响应与策略元数据。
func (s *Service) GetActiveGraph(ctx context.Context, projectID string) (contract.GraphArtifact, error) {
	return s.Store.ActiveGraph(ctx, projectID)
}

func (s *Service) openAPIEvidence(m *contract.RouteMap) map[string]SemanticEvidence {
	out := map[string]SemanticEvidence{}
	for _, r := range m.Routes {
		provider := RuleSemanticProvider{}
		ev, err := provider.Interpret(context.Background(), RouteSnippet{
			Method: r.Method, Path: r.Path, FilePath: "openapi",
		})
		if err != nil {
			continue
		}
		out[r.RouteID] = ev
	}
	return out
}

func (s *Service) fromAST(ctx context.Context, req DiscoverRequest, src SourceRef, fingerprint string, now time.Time) (contract.RouteMap, map[string]SemanticEvidence, map[string]string, error) {
	snippets, err := s.Extractor.Extract(ctx, src)
	if err != nil {
		return contract.RouteMap{}, nil, nil, err
	}
	if len(snippets) == 0 {
		return contract.RouteMap{}, nil, nil, fmt.Errorf("源码中没有发现任何路由")
	}
	routes := []contract.RouteInfo{}
	evidence := map[string]SemanticEvidence{}
	snippetByID := map[string]string{}
	seen := map[string]bool{}
	refs := []contract.EvidenceRef{}
	for _, sn := range snippets {
		if err := ctx.Err(); err != nil {
			return contract.RouteMap{}, nil, nil, err
		}
		ev, err := s.Semantic.Interpret(ctx, sn)
		if err != nil {
			continue
		}
		id := sn.RouteID()
		if seen[id] {
			continue
		}
		seen[id] = true
		// 语法片段现在包含完整声明块，因此请求体字段与路径参数都能从代码推断，
		// 不再是恒为空数组；同时把源码交给能力分析器做 32K 分块语义分析。
		refsForRoute := append([]contract.EvidenceRef{}, ev.Refs...)
		refsForRoute = append(refsForRoute, contract.EvidenceRef{
			Type: "code_scan", Source: fmt.Sprintf("%s:%d-%d", sn.FilePath, sn.StartLine, sn.EndLine),
			Confidence: 0.6,
		})
		routes = append(routes, contract.RouteInfo{
			RouteID:           id,
			Method:            strings.ToUpper(sn.Method),
			Path:              sn.Path,
			Summary:           sn.AdapterName + " 发现的路由",
			Parameters:        pathParameters(sn.Path),
			RequestBodyFields: InferBodyFields(sn),
			Responses:         []contract.ResponseSpec{},
			Tags:              []string{sn.Language},
			EvidenceRefs:      refsForRoute,
		})
		snippetByID[id] = sn.Code
		evidence[id] = ev
		refs = append(refs, ev.Refs...)
	}
	sort.Slice(routes, func(i, j int) bool { return routes[i].RouteID < routes[j].RouteID })
	confidence := averageConfidence(evidence)
	payload := struct {
		BaseURL string               `json:"base_url"`
		Source  string               `json:"source"`
		Routes  []contract.RouteInfo `json:"routes"`
	}{req.BaseURL, "ast", routes}
	version, err := contract.ComputeVersion("route_map", fingerprint, payload, confidence, now)
	if err != nil {
		return contract.RouteMap{}, nil, nil, err
	}
	m := contract.RouteMap{
		Version:           version,
		ProjectID:         req.ProjectID,
		BaseURL:           req.BaseURL,
		Source:            "ast",
		SourceFingerprint: fingerprint,
		Routes:            routes,
		Schemas:           map[string]any{},
		EvidenceRefs:      refs,
		DiscoveredAt:      now.UTC(),
		BuildStatus:       contract.BuildBuilding,
		Confidence:        confidence,
		PolicyMetadata:    map[string]any{"execution_matrix": "唯一服务端实现", "source": "ast"},
	}
	if err := m.Validate(); err != nil {
		return contract.RouteMap{}, nil, nil, err
	}
	return m, evidence, snippetByID, nil
}

func fingerprintOfSource(req DiscoverRequest, src SourceRef) string {
	parts := []string{"ast", req.ProjectID, req.BaseURL, src.Root}
	for _, f := range src.Files {
		parts = append(parts, f.Path, f.Content)
	}
	return contract.Fingerprint(parts...)
}

func buildAliases(old, next *contract.RouteMap, at time.Time) []contract.AliasRecord {
	added, removed := contract.DiffRouteIDs(old, next)
	pathOf := func(id string) string {
		parts := strings.SplitN(id, ":", 2)
		if len(parts) == 2 {
			return parts[1]
		}
		return id
	}
	out := []contract.AliasRecord{}
	for _, r := range removed {
		to := ""
		reason := "invalidated"
		for _, a := range added {
			if pathOf(a) == pathOf(r) {
				to = a
				reason = "route_identity_migration"
				break
			}
		}
		out = append(out, contract.AliasRecord{
			FromID: r, ToID: to, Reason: reason, CreatedAt: at.UTC(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FromID < out[j].FromID })
	return out
}

func (s *Service) buildCapabilities(m contract.RouteMap, evidence map[string]SemanticEvidence, analyses map[string]RouteAnalysis, now time.Time) (contract.CapabilityGraph, error) {
	caps := make([]contract.Capability, 0, len(m.Routes))
	for _, r := range m.Routes {
		ev, ok := evidence[r.RouteID]
		if !ok {
			ev = SemanticEvidence{Domain: "general", Safety: contract.SafetyReadonlySafe, Confidence: 0.5, Refs: r.EvidenceRefs}
		}
		permission := contract.PermissionAuthenticated
		// 对齐 Python capability_builder 权限映射：
		// CRITICAL → ADMIN，SOFT/HARD_WRITE → OPERATOR，其余 AUTHENTICATED。
		switch ev.Safety {
		case contract.SafetyCritical:
			permission = contract.PermissionAdmin
		case contract.SafetySoftWrite, contract.SafetyHardWrite:
			permission = contract.PermissionOperator
		}
		refs := append([]contract.EvidenceRef{}, r.EvidenceRefs...)
		refs = append(refs, ev.Refs...)
		// 语义分析只提供「描述性」字段。Safety / Permission / RequiresConfirmation
		// 一律由服务端规则表决定，绝不采用 LLM 自报的 safety_level（AGENTS.md 2.3）。
		analysis, hasAnalysis := analyses[r.RouteID]
		domain := ev.Domain
		if analysis.Domain != "" {
			domain = analysis.Domain
		}
		description := r.Description
		if description == "" {
			description = analysis.UsageNote
		}
		if description == "" {
			description = analysis.Summary
		}
		mode := analysis.ResponseMode
		if mode == "" {
			mode = "json"
		}
		meta := map[string]any{
			"route_map_version": m.Version.ID,
			"execution_matrix":  "唯一服务端实现",
		}
		if analysis.Summary != "" {
			meta["semantic_summary"] = analysis.Summary
		}
		// 增强字段落契约（此前只写 PolicyMetadata，Capability 的 7 个增强字段恒空）：
		// 安全/权限/确认仍由服务端规则决定，以下均为描述性字段，不参与策略判定。
		capability := contract.Capability{
			CapabilityID:         contract.StableCapabilityID(m.SourceFingerprint, r.RouteID),
			RouteID:              r.RouteID,
			Name:                 r.Method + " " + r.Path,
			Description:          description,
			Domain:               domain,
			Safety:               ev.Safety,
			Permission:           permission,
			RequiresConfirmation: contract.IsWrite(ev.Safety),
			ResponseMode:         mode,
			EvidenceRefs:         refs,
			Confidence:           ev.Confidence,
			BackedByRoutes:       []string{r.RouteID},
			PolicyMetadata:       meta,
		}
		if hasAnalysis {
			capability.Summary = analysis.Summary
			capability.UserIntentExamples = analysis.UserIntentExamples
			capability.BestModalities = analysis.BestModalities
			capability.ParameterHints = analysis.ParameterHints
			capability.AIUsageGuidelines = analysis.AIUsageGuidelines
			capability.SourceCodeAnalysis = analysis.SourceCodeAnalysis
			capability.DataSensitivity = analysis.DataSensitivity
			// 置信度按来源归一：LLM 分析成功 0.85、规则兜底 0.3（与原版口径一致），
			// 与语法证据置信度取更高者，保证「名实相符」而非恒定 0.85。
			capability.Confidence = maxFloat(ev.Confidence, analysisConfidence(analysis, ev))
		}
		caps = append(caps, capability)
	}
	sort.Slice(caps, func(i, j int) bool { return caps[i].CapabilityID < caps[j].CapabilityID })
	payload := struct {
		Caps []contract.Capability `json:"capabilities"`
	}{caps}
	version, err := contract.ComputeVersion("capability_graph", m.SourceFingerprint, payload, averageConfidence(evidence), now)
	if err != nil {
		return contract.CapabilityGraph{}, err
	}
	g := contract.CapabilityGraph{
		Version:           version,
		ProjectID:         m.ProjectID,
		RouteMapVersionID: m.Version.ID,
		Capabilities:      caps,
		DomainSummary:     fmt.Sprintf("共发现 %d 项能力", len(caps)),
		GeneratedAt:       now.UTC(),
		BuildStatus:       contract.BuildBuilding,
		Confidence:        averageConfidence(evidence),
		EvidenceRefs:      m.EvidenceRefs,
		PolicyMetadata:    map[string]any{"route_map_version": m.Version.ID},
	}
	if err := g.Validate(); err != nil {
		return contract.CapabilityGraph{}, err
	}
	return g, nil
}

// pathParameters 把归一化路径里的 {id} 还原成必填 path 参数。
func pathParameters(p string) []contract.Parameter {
	out := []contract.Parameter{}
	for seg := range strings.SplitSeq(strings.Trim(p, "/"), "/") {
		if len(seg) > 2 && strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			name := strings.TrimSuffix(strings.TrimPrefix(seg, "{"), "}")
			out = append(out, contract.Parameter{Name: name, In: "path", Type: "str", Required: true})
		}
	}
	return out
}

// analyze 走 32K 分块的能力分析；LLM 不可用或未注入时逐条回落到规则分析。
// 单块失败不影响其余块，分析器内部已保证这一点。
func (s *Service) analyze(ctx context.Context, m *contract.RouteMap, snippets map[string]string) map[string]RouteAnalysis {
	if s.Analyzer != nil {
		// 能力分析只是描述性增强，不能让慢上游把建图挂住。超时后分析器内部
		// 逐块回落规则表，契约照常发布。
		analyzeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if out, err := s.Analyzer.Analyze(analyzeCtx, m.Routes, snippets, ""); err == nil {
			return out
		}
	}
	out := make(map[string]RouteAnalysis, len(m.Routes))
	for _, r := range m.Routes {
		out[r.RouteID] = RuleAnalysis(r)
	}
	return out
}

// attachSourceEvidence 复刻 capability_builder / semantic_ingestor 的
// 「OpenAPI 定结构 + 源码补证据」：按 path_matches 把每条契约路由对上源码声明块，
// 补请求体字段与 code_scan 证据，并把代码片段留给能力分析器。
// 源码读不到或没有匹配时静默跳过——OpenAPI 建图绝不因源码缺失而失败。
func (s *Service) attachSourceEvidence(ctx context.Context, m *contract.RouteMap, sourcePath string, now time.Time) map[string]string {
	src, err := ReadSource(sourcePath, 500, 512*1024)
	if err != nil {
		return nil
	}
	snippets, err := s.Extractor.Extract(ctx, src)
	if err != nil || len(snippets) == 0 {
		return nil
	}
	byID := map[string]string{}
	changed := false
	for i := range m.Routes {
		r := &m.Routes[i]
		var best *RouteSnippet
		for j := range snippets {
			sn := &snippets[j]
			if !strings.EqualFold(sn.Method, r.Method) || !pathMatches(sn.Path, r.Path) {
				continue
			}
			if best == nil || len(sn.Code) > len(best.Code) {
				best = sn
			}
		}
		if best == nil {
			continue
		}
		byID[r.RouteID] = best.Code
		existing := map[string]bool{}
		for _, f := range r.RequestBodyFields {
			existing[f.Name] = true
		}
		for _, f := range InferBodyFields(*best) {
			if !existing[f.Name] {
				r.RequestBodyFields = append(r.RequestBodyFields, f)
				existing[f.Name] = true
			}
		}
		r.EvidenceRefs = append(r.EvidenceRefs, contract.EvidenceRef{
			Type:       "code_scan",
			Source:     fmt.Sprintf("%s:%d-%d", best.FilePath, best.StartLine, best.EndLine),
			Confidence: 0.6,
		})
		changed = true
	}
	if changed {
		// Routes 内容变了，版本 hash 必须由新内容重算，否则同一 hash 会对应
		// 两份不同契约（违反「版本由内容决定」的不变量）。
		payload := struct {
			BaseURL string               `json:"base_url"`
			Routes  []contract.RouteInfo `json:"routes"`
			Schemas map[string]any       `json:"schemas"`
		}{m.BaseURL, m.Routes, m.Schemas}
		if v, err := contract.ComputeVersion("route_map", m.SourceFingerprint, payload, 0.95, now); err == nil {
			m.Version = v
		}
	}
	return byID
}

// analysisConfidence 按分析来源给出置信度：LLM 给出实质语义时 0.85，
// 仅规则兜底时 0.3；SourceCodeAnalysis 为规则占位文案时不算 LLM 命中。
func analysisConfidence(a RouteAnalysis, ev SemanticEvidence) float64 {
	if strings.TrimSpace(a.Summary) != "" && !strings.Contains(a.SourceCodeAnalysis, "规则分析") {
		return 0.85
	}
	if len(ev.Refs) == 0 {
		return 0.3
	}
	return 0.3
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func averageConfidence(evidence map[string]SemanticEvidence) float64 {
	if len(evidence) == 0 {
		return 0.5
	}
	var total float64
	for _, ev := range evidence {
		total += ev.Confidence
	}
	return total / float64(len(evidence))
}
