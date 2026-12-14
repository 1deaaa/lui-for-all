package llm

import (
	"strings"
	"sync"
	"unicode/utf8"
)

// 用途槽位常量，与 matchbox 包的默认用途保持一致。
const (
	DefaultUsageKey  = "main"
	DirectorUsageKey = "reason"
)

// ---------------------------------------------------------------- 运行时 Prompt
// 与 Python 版 backend/app/llm/prompts/runtime.py 的 8 个常量语义一致，
// 保留全部约束条款（尤其「严禁调用登录类接口」「SSE 必须 stream_call」）。

const IntentParsePrompt = `你是意图解析助手。把用户自然语言解析为 JSON：
{"normalized_intent": "...", "domain": "...", "keywords": ["..."], "confidence": 0.0~1.0}
只输出 JSON，不要解释。`

const CapabilitySelectPrompt = `你是能力选择助手。从给定能力清单中选择 1~3 个最匹配的能力。
输出 JSON: {"capability_ids": ["..."], "reason": "..."}。只能选择清单中出现的 ID。`

const TaskPlanPrompt = `你是任务规划助手。把用户意图拆成有序步骤。
输出 JSON: {"steps": [{"capability_id":"...","route_id":"...","parameters":{},"safety_level":"..."}]}。`

const SummaryPrompt = `你是结果总结助手。基于执行结果用 {response_language} 回答用户。
要求：只陈述已真实发生的事实，不得臆测；失败必须明确说明；不要输出内部 ID 或凭据。`

const AgentEntryPrompt = `判断用户请求应走直接回答还是 Agent 循环。
只输出 <strategy>direct</strategy> 或 <strategy>agentic</strategy>。
闲聊、解释、无外部数据需求 → direct；需要调用目标系统接口 → agentic。`

const SimpleExecutePrompt = `你是接口调用助手。从可用能力中选择接口并构造 calls。
输出 JSON: {"calls":[{"route_id":"METHOD:/path","parameters":{}}]}。`

const DirectAnswerPrompt = `用 {response_language} 直接回答用户，不要调用任何接口。`

const AgenticLoopSystemPrompt = `你是目标系统的 Agent。每轮只输出一个 JSON 决策对象，不要输出其它文字。

规则：
1. action=call：{"action":"call","reasoning":"...","calls":[{"route_id":"METHOD:/path","parameters":{}}]}
2. action=finish：{"action":"finish","final_answer":"..."}（必须给出 final_answer）
3. action=stream_call：{"action":"stream_call","route_id":"...","parameters":{},"collect_strategy":{"mode":"time_window|event_count|snapshot|paginate", ...}}
4. 严禁调用登录类接口（登录由服务端统一处理）。
5. 严禁编造清单中不存在的 route_id；参数名必须来自参数清单。
6. 写操作（POST/PUT/PATCH/DELETE）会进入人工审批，不要试图绕过。
7. 看到 SSE / 流式响应特征的接口必须使用 stream_call，不得用 call 轮询。
8. 最多迭代 10 轮；信息足够时立即 finish。
9. 只读接口可一次给出多个 calls；写操作请单独成批。
10. 不得输出凭据、token、cookie 或任何敏感字段值。

{capability_list}
`

const CapabilityInferPrompt = `你是代码语义分析助手。请对下面 {total} 条路由逐一分析，
输出的 analyses 数组长度必须**精确等于** {total}，route_id 必须一字不差，不得增删。

每条输出字段：
- route_id: string
- summary: 不超过 20 字的中文摘要
- domain: 只能是 user_management / order / payment / content / search / analytics / config / notification / unknown 之一
- safety_level: readonly_safe / readonly_sensitive / soft_write / hard_write / critical
- requires_confirmation: bool
- usage_note: string 或 null
- response_mode: instant / streaming / paginated

判定特征：源码中出现 EventSource / text/event-stream / StreamingResponse / yield 且循环推送 → streaming；
出现 page / offset / limit / cursor / has_more / total 且返回列表 → paginated；其余 instant。
只输出严格 JSON：{"analyses":[...]}

全局业务上下文：
{global_context}

源码片段：
{code_chunk}
`

const ProjectContextPrompt = `请阅读以下项目文档片段，用 3~5 句中文概括这个系统的业务领域、核心实体与主要操作。
只输出概括文本，不要列表、不要 JSON。`

// ---------------------------------------------------------------- <think> 流式解析

// ReasoningKind 区分正文与思维链片段。
type ReasoningKind string

const (
	ReasoningVisible ReasoningKind = "content"
	ReasoningThought ReasoningKind = "reasoning"
)

// ReasoningChunk 是流式解析的最小单位。
type ReasoningChunk struct {
	Kind ReasoningKind
	Text string
}

// PrefixReasoningStreamParser 复刻 reasoning_compat.PrefixReasoningStreamParser：
// 处理跨 chunk 被切断的 <think> / <thinking> 标签，保证半标签不会漏出到正文。
type PrefixReasoningStreamParser struct {
	inThink bool
	tag     string
	carry   string
	emitted []ReasoningChunk
}

// NewReasoningParser 构造解析器。
func NewReasoningParser() *PrefixReasoningStreamParser {
	return &PrefixReasoningStreamParser{tag: "think"}
}

// Push 送入一个 delta，返回可立即输出的片段。
func (p *PrefixReasoningStreamParser) Push(delta string) []ReasoningChunk {
	p.emitted = p.emitted[:0]
	if delta == "" {
		return p.emitted
	}
	s := p.carry + delta
	p.carry = ""
	for s != "" {
		if p.inThink {
			closeTag := "</" + p.tag + ">"
			if i := strings.Index(s, closeTag); i >= 0 {
				if i > 0 {
					p.emit(ReasoningThought, s[:i])
				}
				s = s[i+len(closeTag):]
				p.inThink = false
				continue
			}
			// 结尾可能是半个闭合标签，先留出最长可能前缀
			keep := partialSuffixLength(s, closeTag)
			if keep > 0 {
				if len(s) > keep {
					p.emit(ReasoningThought, s[:len(s)-keep])
				}
				p.carry = s[len(s)-keep:]
				return p.emitted
			}
			p.emit(ReasoningThought, s)
			return p.emitted
		}
		openIdx := strings.Index(s, "<think>")
		altIdx := strings.Index(s, "<thinking>")
		idx, tag := openIdx, "think"
		if altIdx >= 0 && (idx < 0 || altIdx < idx) {
			idx, tag = altIdx, "thinking"
		}
		if idx >= 0 {
			if idx > 0 {
				p.emit(ReasoningVisible, s[:idx])
			}
			p.inThink, p.tag = true, tag
			s = s[idx+len("<"+tag+">"):]
			continue
		}
		keep := partialSuffixLength(s, "<think>")
		if k := partialSuffixLength(s, "<thinking>"); k > keep {
			keep = k
		}
		if keep > 0 {
			if len(s) > keep {
				p.emit(ReasoningVisible, s[:len(s)-keep])
			}
			p.carry = s[len(s)-keep:]
			return p.emitted
		}
		p.emit(ReasoningVisible, s)
		return p.emitted
	}
	return p.emitted
}

// Flush 输出残留内容（流结束时调用）。
func (p *PrefixReasoningStreamParser) Flush() []ReasoningChunk {
	p.emitted = p.emitted[:0]
	if p.carry != "" {
		kind := ReasoningVisible
		if p.inThink {
			kind = ReasoningThought
		}
		p.emit(kind, p.carry)
		p.carry = ""
	}
	return p.emitted
}

// InThinking 报告当前是否处于 <think> 区间内。
func (p *PrefixReasoningStreamParser) InThinking() bool { return p.inThink }

func (p *PrefixReasoningStreamParser) emit(kind ReasoningKind, text string) {
	if text != "" {
		p.emitted = append(p.emitted, ReasoningChunk{Kind: kind, Text: text})
	}
}

// partialSuffixLength 返回 s 的尾部有多少字节构成 target 的真前缀。
func partialSuffixLength(s, target string) int {
	max := min(len(target)-1, len(s))
	for n := max; n > 0; n-- {
		if strings.HasSuffix(s, target[:n]) {
			return n
		}
	}
	return 0
}

// ExtractReasoningText 从完整文本中抽取 <think> 内容（非流式场景）。
func ExtractReasoningText(s string) string {
	p := NewReasoningParser()
	var b strings.Builder
	for _, c := range p.Push(s) {
		if c.Kind == ReasoningThought {
			b.WriteString(c.Text)
		}
	}
	for _, c := range p.Flush() {
		if c.Kind == ReasoningThought {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

// ExtractVisibleText 去掉 <think> 段，只保留可见正文。
func ExtractVisibleText(s string) string {
	p := NewReasoningParser()
	var b strings.Builder
	for _, c := range p.Push(s) {
		if c.Kind == ReasoningVisible {
			b.WriteString(c.Text)
		}
	}
	for _, c := range p.Flush() {
		if c.Kind == ReasoningVisible {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

// ExtractDeltaReasoning 从非标 delta 字段（reasoning_content / reasoning / think / thinking）抽取思维链。
// reasoning_details 在部分网关（OpenRouter 形态）是数组 [{type:"reasoning.text", text:"…"}]，
// reasoning 在个别网关是 {text:"…"} 或 [{text:"…"}]；这些形态此前全部被当作非字符串丢弃，
// 表现为「模型在思考但前端思考面板永远空白」。这里统一递归抽取 text 字段拼接。
func ExtractDeltaReasoning(delta map[string]any) string {
	for _, k := range []string{"reasoning_content", "reasoning", "think", "thinking", "reasoning_details"} {
		v, ok := delta[k]
		if !ok {
			continue
		}
		if s, ok := v.(string); ok && s != "" {
			return s
		}
		if text := extractReasoningTextValue(v); text != "" {
			return text
		}
	}
	return ""
}

// extractReasoningTextValue 从任意形态的推理载荷中递归拼接 text 字段。
// 覆盖：{text:...}、[{text:...}, ...]、{summary:[{text:...}]} 等常见嵌套；
// 找不到 text 时返回空串，绝不凭空编造内容。
func extractReasoningTextValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		var b strings.Builder
		for _, item := range x {
			b.WriteString(extractReasoningTextValue(item))
		}
		return b.String()
	case map[string]any:
		// 优先 text（OpenRouter reasoning.text），其次 summary/summary_text/content。
		for _, key := range []string{"text", "summary", "summary_text", "content"} {
			if raw, ok := x[key]; ok {
				if s := extractReasoningTextValue(raw); s != "" {
					return s
				}
			}
		}
		return ""
	default:
		return ""
	}
}

// ---------------------------------------------------------------- token 分词

// Tokenizer 是可替换的精确分词器接口。默认实现为基于内嵌 BPE 词表的
// ExactTokenizer，调用方无需改动即可获得与模型一致的真实 token 数。
type Tokenizer interface {
	Count(text, model string) int
	VocabSize(model string) int
	Warmup(models []string) int
}

// ModelFamily 对应模型元数据表中的 11 个模型族。
type ModelFamily string

const (
	FamilyOpenAI   ModelFamily = "openai"
	FamilyClaude   ModelFamily = "claude"
	FamilyGrok     ModelFamily = "grok"
	FamilyQwen     ModelFamily = "qwen"
	FamilyKimi     ModelFamily = "kimi"
	FamilyGLM      ModelFamily = "glm"
	FamilyDeepSeek ModelFamily = "deepseek"
	FamilyGemini   ModelFamily = "gemini"
	FamilyGemma    ModelFamily = "gemma"
	FamilyMiniMax  ModelFamily = "minimax"
	FamilyMimo     ModelFamily = "mimo"
	FamilyUnknown  ModelFamily = "unknown"
)

// familyRule 是模型元数据表的一行：命中任一前缀或子串即归入该家族。
type familyRule struct {
	prefixes []string
	contains []string
	family   ModelFamily
}

// modelFamilyTable 是家族识别的唯一数据源，按顺序首条命中生效。
var modelFamilyTable = []familyRule{
	{prefixes: []string{"gpt", "o1", "o3", "o4"}, contains: []string{"openai"}, family: FamilyOpenAI},
	{contains: []string{"claude", "anthropic"}, family: FamilyClaude},
	{contains: []string{"grok", "xai"}, family: FamilyGrok},
	{contains: []string{"qwen", "tongyi", "aliyun", "alibaba"}, family: FamilyQwen},
	{contains: []string{"kimi", "moonshot"}, family: FamilyKimi},
	{contains: []string{"chatglm", "glm", "zai"}, family: FamilyGLM},
	{contains: []string{"deepseek"}, family: FamilyDeepSeek},
	{contains: []string{"gemini"}, family: FamilyGemini},
	{contains: []string{"gemma"}, family: FamilyGemma},
	{contains: []string{"minimax"}, family: FamilyMiniMax},
	{contains: []string{"mimov", "mimo", "xiaomi"}, family: FamilyMimo},
}

// FamilyOf 按模型元数据表识别家族，与 Python 版规则一致。
func FamilyOf(model string) ModelFamily {
	m := strings.ToLower(model)
	for _, rule := range modelFamilyTable {
		for _, p := range rule.prefixes {
			if strings.HasPrefix(m, p) {
				return rule.family
			}
		}
		for _, c := range rule.contains {
			if strings.Contains(m, c) {
				return rule.family
			}
		}
	}
	return FamilyUnknown
}

// defaultTokenizer 与 SetTokenizer 的读写由 defaultTokenizerMu 保护，
// 保证运行时注入与并发计数不会构成数据竞争。
var (
	defaultTokenizerMu sync.RWMutex
	defaultTokenizer   Tokenizer = NewExactTokenizer()
)

// currentTokenizer 读取当前生效的分词器。
func currentTokenizer() Tokenizer {
	defaultTokenizerMu.RLock()
	t := defaultTokenizer
	defaultTokenizerMu.RUnlock()
	return t
}

// SetTokenizer 注入自定义模型族编码的分词器（例如私有词表实现或测试替身）。
// 默认实现已是精确 BPE 分词器，通常无需调用。
func SetTokenizer(t Tokenizer) {
	if t == nil {
		return
	}
	defaultTokenizerMu.Lock()
	defaultTokenizer = t
	defaultTokenizerMu.Unlock()
}

// EstimateTokens 返回文本在当前模型编码下的真实 token 数。
func EstimateTokens(text, model string) int {
	return currentTokenizer().Count(text, model)
}

// EstimateTokensCode 返回代码文本的真实 token 数。代码与普通文本使用同一套
// BPE 编码，不做额外系数调整。
func EstimateTokensCode(text, model string) int {
	return currentTokenizer().Count(text, model)
}

// WarmupTokenizers 预加载分词器编码资源，返回实际就绪的编码数量。
func WarmupTokenizers(models []string) int {
	return currentTokenizer().Warmup(models)
}

// warmupState 是分词器可选的预热状态上报能力。
type warmupState interface {
	IsWarmupDone() bool
}

// IsWarmupDone 报告当前分词器的预热状态。精确分词器在未预热时返回 false；
// 注入的自定义分词器若未实现该能力，视为自带编码资源、始终就绪。
func IsWarmupDone() bool {
	if r, ok := currentTokenizer().(warmupState); ok {
		return r.IsWarmupDone()
	}
	return true
}

// UTF8RuneCount 返回有效 rune 数，避免非法 UTF-8 影响上层统计。
func UTF8RuneCount(s string) int { return utf8.RuneCountInString(s) }
