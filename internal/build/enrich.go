package build

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/jsonx"
	"lui-for-all/backend/internal/llm"
)

// RouteAnalysis 与 Python 版 schemas/capability_analysis.RouteAnalysis 一一对应，
// 并补齐与 Capability 对齐的描述性增强字段。LLM 未给出增强字段时由规则值补全，
// 因此每份分析结果都具有完整结构。
type RouteAnalysis struct {
	RouteID              string `json:"route_id"`
	Summary              string `json:"summary"`
	Domain               string `json:"domain"`
	SafetyLevel          string `json:"safety_level"`
	RequiresConfirmation bool   `json:"requires_confirmation"`
	UsageNote            string `json:"usage_note"`
	ResponseMode         string `json:"response_mode"`

	UserIntentExamples []string                 `json:"user_intent_examples,omitempty"`
	BestModalities     []string                 `json:"best_modalities,omitempty"`
	ParameterHints     []contract.ParameterHint `json:"parameter_hints,omitempty"`
	AIUsageGuidelines  string                   `json:"ai_usage_guidelines,omitempty"`
	SourceCodeAnalysis string                   `json:"source_code_analysis,omitempty"`
	DataSensitivity    string                   `json:"data_sensitivity,omitempty"`
}

// BatchRouteAnalysisResult 是 LLM 的批量分析结果。
type BatchRouteAnalysisResult struct {
	Analyses []RouteAnalysis `json:"analyses"`
}

// AnalysisReport 是一次能力分析的完整结果：Results 含规则基线与成功块的覆盖，
// Failures 逐块记录失败原因，供主代理显式上报，绝不静默丢弃。
type AnalysisReport struct {
	Results  map[string]RouteAnalysis
	Failures []error
}

// HasFailures 报告本次分析是否存在失败的块。
func (r AnalysisReport) HasFailures() bool { return len(r.Failures) > 0 }

// Err 把逐块失败聚合成单个 error；无失败时返回 nil。
func (r AnalysisReport) Err() error { return errors.Join(r.Failures...) }

// ModelResolver 为建图阶段提供 LLM 调用配置（与运行时的 agent.ModelResolver 同构）。
type ModelResolver func(ctx context.Context, usageKey string) (llm.ChatRequest, error)

// CapabilityAnalyzer 复刻 capability_builder：32K 分块、并发 8、严格 JSON + 修复、
// 证据类型 code_scan。置信度口径（名实相符）：LLM 分析成功记 0.85、规则兜底记 0.3，
// 最终值由 buildCapabilities 按来源归一，不再统一打成 0.85。
// 与 Python 版差异：不再把 LLM 原始输出写到工作目录，改为可注入的 RawSink，
// 避免无界文件堆积；同时并发用 Go 1.25 的 sync.WaitGroup.Go。
type CapabilityAnalyzer struct {
	Client      *llm.Client
	Resolver    ModelResolver
	MaxChunk    int
	Concurrency int
	RawSink     func(chunkIndex int, raw string)
	// OnError 逐块上报分析失败；注入后由主代理显式记录，不再静默吞掉。
	OnError func(error)
	// AnalyzeErrors 保存最近一次 Analyze / AnalyzeDetailed 收集到的全部块失败原因。
	AnalyzeErrors []error

	mu sync.Mutex
}

// NewCapabilityAnalyzer 构造分析器。
func NewCapabilityAnalyzer(client *llm.Client, resolver ModelResolver) *CapabilityAnalyzer {
	return &CapabilityAnalyzer{Client: client, Resolver: resolver, MaxChunk: 32000, Concurrency: 8}
}

// Analyze 对全部路由做语义分析，保持原签名与返回约定：结果始终可用，
// 单块失败只影响该块。失败原因通过 AnalyzeErrors 与 OnError 上报；
// 需要完整报告请用 AnalyzeDetailed。
func (a *CapabilityAnalyzer) Analyze(ctx context.Context, routes []contract.RouteInfo, snippets map[string]string, globalContext string) (map[string]RouteAnalysis, error) {
	report, _ := a.AnalyzeDetailed(ctx, routes, snippets, globalContext)
	return report.Results, nil
}

// AnalyzeDetailed 对全部路由做语义分析并返回完整报告：
// Results 始终覆盖全部路由（规则基线 + 成功块的结果），Failures 逐块收集失败原因，
// 返回的 error 为 Failures 的聚合结果，主代理可显式上报而不丢弃任何成功结果。
func (a *CapabilityAnalyzer) AnalyzeDetailed(ctx context.Context, routes []contract.RouteInfo, snippets map[string]string, globalContext string) (AnalysisReport, error) {
	results := make(map[string]RouteAnalysis, len(routes))
	rules := make(map[string]RouteAnalysis, len(routes))
	for _, r := range routes {
		rule := RuleAnalysis(r)
		rules[r.RouteID] = rule
		results[r.RouteID] = rule
	}
	report := AnalysisReport{Results: results}
	if a.Client == nil || a.Resolver == nil || len(routes) == 0 {
		a.recordFailures(nil)
		return report, nil
	}
	chunks := chunkRoutes(routes, snippets, a.MaxChunk)
	batchResults := make([]BatchRouteAnalysisResult, len(chunks))
	errs := make([]error, len(chunks))
	sem := make(chan struct{}, maxInt(1, a.Concurrency))
	var wg sync.WaitGroup
	for i := range chunks {
		idx := i
		wg.Go(func() { // Go 1.25 sync.WaitGroup.Go
			sem <- struct{}{}
			defer func() { <-sem }()
			batchResults[idx], errs[idx] = a.analyzeChunk(ctx, chunks[idx], globalContext, idx)
		})
	}
	wg.Wait()
	for i := range chunks {
		if errs[i] != nil {
			// 单块失败记录原因，不再静默跳过。
			report.Failures = append(report.Failures,
				fmt.Errorf("能力分析块 %d/%d 失败: %w", i+1, len(chunks), errs[i]))
			continue
		}
		valid := map[string]bool{}
		for _, r := range chunks[i].routes {
			valid[r.RouteID] = true
		}
		for _, analysis := range batchResults[i].Analyses {
			if !valid[analysis.RouteID] {
				continue // 严禁接受 LLM 编造的 route_id
			}
			results[analysis.RouteID] = fillAnalysisDefaults(rules[analysis.RouteID], analysis)
		}
	}
	a.recordFailures(report.Failures)
	return report, report.Err()
}

// recordFailures 把失败原因写入 AnalyzeErrors 并逐个交给 OnError。
func (a *CapabilityAnalyzer) recordFailures(failures []error) {
	a.mu.Lock()
	a.AnalyzeErrors = append([]error(nil), failures...)
	onError := a.OnError
	a.mu.Unlock()
	if onError != nil {
		for _, e := range failures {
			onError(e)
		}
	}
}

type routeChunk struct {
	routes []contract.RouteInfo
	text   string
}

func chunkRoutes(routes []contract.RouteInfo, snippets map[string]string, maxSize int) []routeChunk {
	if maxSize <= 0 {
		maxSize = 32000
	}
	chunks := []routeChunk{}
	cur := routeChunk{}
	flush := func() {
		if len(cur.routes) > 0 {
			chunks = append(chunks, cur)
			cur = routeChunk{}
		}
	}
	for _, r := range routes {
		// 源码片段整体纳入，不再截断到 2000 字；单个超限片段独立成块，
		// 保证完整代码证据进入 LLM 上下文。
		entry := fmt.Sprintf("route_id=%s method=%s path=%s summary=%s\n源码片段:\n%s\n---\n",
			r.RouteID, r.Method, r.Path, r.Summary, snippets[r.RouteID])
		if len(cur.text)+len(entry) > maxSize && len(cur.routes) > 0 {
			flush()
		}
		cur.routes = append(cur.routes, r)
		cur.text += entry
		if len(cur.text) >= maxSize {
			// 当前块已满（或含单个超限片段），立即封块，不与后续片段混装。
			flush()
		}
	}
	flush()
	return chunks
}

func (a *CapabilityAnalyzer) analyzeChunk(ctx context.Context, chunk routeChunk, globalContext string, idx int) (BatchRouteAnalysisResult, error) {
	base, err := a.Resolver(ctx, llm.DirectorUsageKey)
	if err != nil {
		return BatchRouteAnalysisResult{}, err
	}
	prompt := strings.NewReplacer(
		"{total}", fmt.Sprint(len(chunk.routes)),
		"{code_chunk}", chunk.text,
		"{global_context}", globalContext,
	).Replace(llm.CapabilityInferPrompt)
	req := base
	req.Messages = []llm.Message{
		{Role: "system", Content: "你是代码语义分析助手，只输出严格 JSON。"},
		{Role: "user", Content: prompt},
	}
	req.ResponseFormat = "json_object"
	req.UserID = "-1"
	req.AgentName = "capability_builder"
	req.ContextKey = fmt.Sprintf("chunk_%d", idx)
	res, err := a.Client.Chat(ctx, req)
	if a.RawSink != nil {
		a.RawSink(idx, res.Content)
	}
	if err != nil {
		return BatchRouteAnalysisResult{}, err
	}
	var parsed BatchRouteAnalysisResult
	repaired := llm.RepairJSON(res.Content)
	if err := jsonx.UnmarshalLax([]byte(repaired), &parsed); err != nil {
		return BatchRouteAnalysisResult{}, fmt.Errorf("解析能力分析结果失败: %w", err)
	}
	return parsed, nil
}

// fillAnalysisDefaults 用规则值补齐 LLM 未给出的描述性增强字段，
// 保证每份 RouteAnalysis 结构完整；核心字段一律保留 LLM 结果。
func fillAnalysisDefaults(rule, ai RouteAnalysis) RouteAnalysis {
	if ai.Summary == "" {
		ai.Summary = rule.Summary
	}
	if len(ai.UserIntentExamples) == 0 {
		ai.UserIntentExamples = rule.UserIntentExamples
	}
	if len(ai.BestModalities) == 0 {
		ai.BestModalities = rule.BestModalities
	}
	if len(ai.ParameterHints) == 0 {
		ai.ParameterHints = rule.ParameterHints
	}
	if ai.AIUsageGuidelines == "" {
		ai.AIUsageGuidelines = rule.AIUsageGuidelines
	}
	if ai.SourceCodeAnalysis == "" {
		ai.SourceCodeAnalysis = rule.SourceCodeAnalysis
	}
	if ai.DataSensitivity == "" {
		ai.DataSensitivity = rule.DataSensitivity
	}
	return ai
}

// ParameterHintsOf 把路由参数与请求体字段展开成与原版
// capability_builder._extract_parameter_hints 对齐的参数提示列表。
func ParameterHintsOf(r contract.RouteInfo) []contract.ParameterHint {
	hints := make([]contract.ParameterHint, 0, len(r.Parameters)+len(r.RequestBodyFields))
	seen := map[string]bool{}
	for _, p := range r.Parameters {
		key := p.Name
		if seen[key] {
			key = p.Name + "@" + p.In
		}
		seen[key] = true
		hints = append(hints, contract.ParameterHint{
			Name:        p.Name,
			Location:    p.In,
			Type:        p.Type,
			Required:    p.Required,
			Description: "OpenAPI/语法推断的参数: " + p.Name,
			Default:     p.Default,
		})
	}
	for _, f := range r.RequestBodyFields {
		key := f.Name
		if seen[key] {
			key = f.Name + "@body"
		}
		seen[key] = true
		hints = append(hints, contract.ParameterHint{
			Name:        f.Name,
			Location:    "body",
			Type:        f.Type,
			Required:    f.Required,
			Description: "语法推断的请求体字段: " + f.Name,
		})
	}
	return hints
}

// modalitiesForSafety 复刻原版 _MODALITY_BY_SAFETY 的安全等级到 UI 组件映射。
func modalitiesForSafety(safety string) []string {
	switch safety {
	case "readonly_safe":
		return []string{"data_table", "text_block"}
	case "readonly_sensitive":
		return []string{"text_block"}
	case "soft_write":
		return []string{"confirm_panel", "text_block"}
	case "hard_write":
		return []string{"confirm_panel"}
	case "critical":
		return []string{"text_block"}
	default:
		return []string{"text_block"}
	}
}

func dataSensitivityFor(safety string) string {
	switch safety {
	case "readonly_safe":
		return "low"
	case "critical":
		return "high"
	default:
		return "medium"
	}
}

func usageGuidelineFor(r contract.RouteInfo, safety string) string {
	if safety == "readonly_safe" || safety == "readonly_sensitive" {
		return "只读操作，可直接返回结果，无需人工确认。"
	}
	return fmt.Sprintf("%s %s 属于写操作，执行前须由服务端策略判定并按需人工确认。", r.Method, r.Path)
}

// RuleAnalysis 是原版 capability_builder 的规则分析表，并填充完整的增强字段，
// 让无 LLM 参与时每份 RouteAnalysis 也具备完整结构。
func RuleAnalysis(r contract.RouteInfo) RouteAnalysis {
	safety := "readonly_safe"
	switch strings.ToUpper(r.Method) {
	case "GET", "HEAD", "OPTIONS":
		safety = "readonly_safe"
	case "POST", "PUT", "PATCH":
		safety = "soft_write"
	case "DELETE":
		safety = "hard_write"
	}
	lower := strings.ToLower(r.Path)
	if strings.Contains(lower, "delete") || strings.Contains(lower, "remove") {
		if safety == "soft_write" {
			safety = "hard_write"
		}
	}
	for _, kw := range []string{"admin", "system", "permission", "role", "user"} {
		if strings.Contains(lower, kw) {
			safety = "critical"
			break
		}
	}
	for _, kw := range []string{"password", "secret", "token", "key", "credential", "auth", "session", "private", "config"} {
		if strings.Contains(lower, kw) {
			if strings.ToUpper(r.Method) == "GET" || strings.ToUpper(r.Method) == "HEAD" {
				safety = "readonly_sensitive"
			} else {
				safety = "hard_write"
			}
			break
		}
	}
	mode := "instant"
	if r.ResponseIsStreaming {
		mode = "streaming"
	} else if isPaginated(r) {
		mode = "paginated"
	}
	summary := summaryOf(r)
	return RouteAnalysis{
		RouteID:              r.RouteID,
		Summary:              summary,
		Domain:               DomainOf(r.Path),
		SafetyLevel:          safety,
		RequiresConfirmation: safety != "readonly_safe" && safety != "readonly_sensitive",
		UsageNote:            "",
		ResponseMode:         mode,
		UserIntentExamples:   []string{summary},
		BestModalities:       modalitiesForSafety(safety),
		ParameterHints:       ParameterHintsOf(r),
		AIUsageGuidelines:    usageGuidelineFor(r, safety),
		SourceCodeAnalysis:   "规则分析：按 HTTP 方法与路径特征推断，未运行源码语义分析",
		DataSensitivity:      dataSensitivityFor(safety),
	}
}

func isPaginated(r contract.RouteInfo) bool {
	for _, p := range r.Parameters {
		switch strings.ToLower(p.Name) {
		case "page", "limit", "offset", "cursor", "page_size":
			return true
		}
	}
	return false
}

func summaryOf(r contract.RouteInfo) string {
	if r.Summary != "" {
		return truncate(r.Summary, 20)
	}
	return truncate(r.Method+" "+r.Path, 20)
}

// DomainOf 与 Python 版 domain 枚举的 9 个值一致。
func DomainOf(path string) string {
	lower := strings.ToLower(path)
	table := []struct {
		keys   []string
		domain string
	}{
		{[]string{"user", "account", "profile", "role", "permission"}, "user_management"},
		{[]string{"order", "cart", "checkout"}, "order"},
		{[]string{"pay", "invoice", "refund", "billing"}, "payment"},
		{[]string{"content", "article", "post", "comment", "file", "upload"}, "content"},
		{[]string{"search", "query", "suggest"}, "search"},
		{[]string{"stat", "report", "metric", "analytics"}, "analytics"},
		{[]string{"config", "setting", "preference"}, "config"},
		{[]string{"notice", "notification", "message", "mail"}, "notification"},
	}
	for _, rule := range table {
		for _, k := range rule.keys {
			if strings.Contains(lower, k) {
				return rule.domain
			}
		}
	}
	return "unknown"
}

// truncate 按 rune 边界做字节截断，供摘要等场景使用。
// 直接按字节切会把中文切成半个字符，encoding/json/v2 会拒绝这种非法 UTF-8，
// 导致整份契约版本计算失败。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
