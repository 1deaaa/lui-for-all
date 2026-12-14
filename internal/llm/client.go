package llm

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"lui-for-all/backend/internal/jsonx"
)

// Message 是 chat/completions 的一条消息。
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	// 以下字段仅用于原生工具调用协议（OpenAI function calling）。
	// 普通对话消息保持零值，序列化时省略，不影响既有调用方。
	Name       string           `json:"name,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	ToolCalls  []map[string]any `json:"tool_calls,omitempty"`
}

// ToolCall 是归一化后的工具调用（上游可能用不同嵌套结构返回）。
type ToolCall struct {
	ID        string
	Name      string
	Arguments string
}

// ParseToolCalls 把上游原始 tool_calls 归一化为强类型列表。
// 上游不属于可信输入：任何字段缺失都只做降级，不 panic。
func ParseToolCalls(raw []map[string]any) []ToolCall {
	out := make([]ToolCall, 0, len(raw))
	for _, item := range raw {
		call := ToolCall{}
		call.ID, _ = item["id"].(string)
		if fn, ok := item["function"].(map[string]any); ok {
			call.Name, _ = fn["name"].(string)
			switch args := fn["arguments"].(type) {
			case string:
				call.Arguments = args
			case nil:
			default:
				if raw, err := jsonx.Marshal(args); err == nil {
					call.Arguments = string(raw)
				}
			}
		}
		if call.Name == "" {
			continue
		}
		if call.Arguments == "" {
			call.Arguments = "{}"
		}
		out = append(out, call)
	}
	return out
}

// ChatRequest 是一次 LLM 调用的完整输入。所有字段都可由 matchbox 配置解析得到。
type ChatRequest struct {
	BaseURL            string
	APIKey             string
	Model              string
	Messages           []Message
	Temperature        *float64
	MaxTokens          int
	ResponseFormat     string // "" | "json_object" | "json_schema"
	Tools              []map[string]any
	ExtraBody          map[string]any
	Stream             bool
	IncludeStreamUsage bool
	UserAgent          string
	// 计量上下文（不进入上游请求）
	UserID     string
	UsageKey   string
	AgentName  string
	ContextKey string
	QuotaScope string
	MaxRetries int
}

// ChatResult 是一次调用的结果；Usage 恒为归一化后的值。
type ChatResult struct {
	Content      string           `json:"content"`
	Reasoning    string           `json:"reasoning"`
	Model        string           `json:"model"`
	Usage        NormalizedUsage  `json:"usage"`
	LatencyMS    int64            `json:"latency_ms"`
	FirstTokenMS int64            `json:"first_token_ms"`
	ToolCalls    []map[string]any `json:"tool_calls"`
	FinishReason string           `json:"finish_reason"`
	ParseError   string           `json:"parse_error"`
}

// HTTPError 保留上游状态码与脱敏后的响应片段，供重试判定与错误分类。
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("LLM 上游返回 %d: %s", e.Status, e.Body)
}

// IsRetryable 判定是否值得重试（429 / 5xx / 网络类）。
func (e *HTTPError) IsRetryable() bool {
	return e.Status == http.StatusTooManyRequests || e.Status >= 500 || e.Status == 408
}

// Client 是完整的 OpenAI 兼容客户端：重试、流式、reasoning、用量归一化、
// 工具 schema 规范化、SDK 兼容头与计量回调。
// 与 Python 版相比：显式实现重试（原版依赖 LangChain SDK 内置 max_retries=2）、
// 复用 http.Client 连接池（原版每次新建 httpx.AsyncClient）。
type Client struct {
	HTTP       *http.Client
	OnUsage    func(context.Context, UsageRecord)
	Now        func() time.Time
	MaxRetries int
}

// NewClient 构造默认客户端（超时 120s、最多重试 2 次）。
func NewClient() *Client {
	return &Client{
		HTTP:       &http.Client{Timeout: 120 * time.Second},
		Now:        func() time.Time { return time.Now().UTC() },
		MaxRetries: 2,
	}
}

// Structured 是 Go 1.27 泛型方法：把 LLM 输出容错解析为调用方指定的类型。
// 泛型方法不能用于满足接口，因此 Provider 接口保持非泛型。
func (c *Client) Structured[T any](ctx context.Context, req ChatRequest) (T, ChatResult, error) {
	var out T
	req.ResponseFormat = "json_object"
	res, err := c.Chat(ctx, req)
	if err != nil {
		return out, res, err
	}
	repaired := RepairJSON(res.Content)
	if err := jsonx.UnmarshalLax([]byte(repaired), &out); err != nil {
		res.ParseError = err.Error()
		return out, res, fmt.Errorf("结构化输出解析失败: %w", err)
	}
	return out, res, nil
}

// Chat 执行非流式补全；失败同样会触发计量回调（success=false）。
func (c *Client) Chat(ctx context.Context, req ChatRequest) (ChatResult, error) {
	req.Stream = false
	return c.run(ctx, req, nil)
}

// Stream 执行流式补全，每个可见/思维片段都经 onChunk 回调；结束时返回完整结果。
func (c *Client) Stream(ctx context.Context, req ChatRequest, onChunk func(ReasoningChunk) error) (ChatResult, error) {
	req.Stream = true
	req.IncludeStreamUsage = true
	return c.run(ctx, req, onChunk)
}

func (c *Client) run(ctx context.Context, req ChatRequest, onChunk func(ReasoningChunk) error) (ChatResult, error) {
	start := c.now()
	res := ChatResult{Model: req.Model}
	if req.BaseURL == "" || req.Model == "" {
		return res, fmt.Errorf("LLM 调用缺少 base_url 或 model")
	}
	promptText := messagesText(req.Messages)
	estimated := NormalizedUsage{
		PromptTokens: int64(EstimateTokens(promptText, req.Model)),
		UsageSource:  "estimated",
	}
	retries := req.MaxRetries
	if retries == 0 {
		retries = c.MaxRetries
	}
	payload, err := c.buildPayload(req)
	if err != nil {
		return res, err
	}
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		if attempt > 0 {
			delay := backoff(attempt)
			select {
			case <-ctx.Done():
				lastErr = ctx.Err()
				return res, c.finish(ctx, req, res, estimated, start, lastErr)
			case <-time.After(delay):
			}
		}
		httpReq, err := c.newRequest(ctx, req, payload)
		if err != nil {
			return res, err
		}
		resp, err := c.http().Do(httpReq)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			herr := &HTTPError{Status: resp.StatusCode, Body: redactUpstreamBody(string(body))}
			lastErr = herr
			if he, ok := errors.AsType[*HTTPError](herr); ok && he.IsRetryable() { // Go 1.26 errors.AsType
				continue
			}
			break
		}
		var callErr error
		if req.Stream {
			res, callErr = c.consumeStream(resp, req, onChunk, &res, start)
		} else {
			res, callErr = c.consumeJSON(resp, req, &res, start)
		}
		if callErr != nil {
			lastErr = callErr
			continue
		}
		if res.Usage.PromptTokens == 0 {
			res.Usage.PromptTokens = estimated.PromptTokens
			if res.Usage.UsageSource == "upstream" {
				res.Usage.UsageSource = "mixed"
			} else {
				res.Usage.UsageSource = "estimated"
			}
		}
		if res.Usage.CompletionTokens == 0 && res.Content != "" {
			res.Usage.CompletionTokens = int64(EstimateTokens(res.Content+res.Reasoning, req.Model))
			if res.Usage.UsageSource == "upstream" {
				res.Usage.UsageSource = "mixed"
			}
		}
		if res.Usage.TotalTokens == 0 {
			res.Usage.TotalTokens = res.Usage.PromptTokens + res.Usage.CompletionTokens
		}
		res.LatencyMS = time.Since(start).Milliseconds()
		return res, c.finish(ctx, req, res, res.Usage, start, nil)
	}
	res.LatencyMS = time.Since(start).Milliseconds()
	return res, c.finish(ctx, req, res, estimated, start, lastErr)
}

func (c *Client) finish(ctx context.Context, req ChatRequest, res ChatResult, usage NormalizedUsage, start time.Time, cause error) error {
	if c.OnUsage != nil {
		rec := UsageRecord{
			UserID: req.UserID, Model: req.Model, UsageKey: req.UsageKey,
			AgentName: req.AgentName, ContextKey: req.ContextKey, QuotaScope: req.QuotaScope,
			PromptTokens: usage.PromptTokens, CompletionTokens: usage.CompletionTokens,
			TotalTokens: usage.TotalTokens, CachedTokens: usage.CachedPromptTokens,
			CacheMissTokens: usage.CacheMissPromptTokens,
			Source:          usage.UsageSource, CacheSource: usage.CacheSource,
			Success: cause == nil, LatencyMS: time.Since(start).Milliseconds(),
		}
		if cause != nil {
			rec.ParseError = cause.Error()
		}
		if res.ParseError != "" {
			rec.ParseError = res.ParseError
		}
		c.OnUsage(ctx, rec)
	}
	if cause != nil {
		return cause
	}
	return nil
}

func (c *Client) buildPayload(req ChatRequest) ([]byte, error) {
	body := map[string]any{
		"model":    req.Model,
		"messages": req.Messages,
		"stream":   req.Stream,
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.MaxTokens > 0 {
		body["max_tokens"] = req.MaxTokens
	}
	if req.ResponseFormat != "" {
		body["response_format"] = map[string]any{"type": req.ResponseFormat}
	}
	if len(req.Tools) > 0 {
		body["tools"] = NormalizeToolSchemas(req.Tools)
	}
	if req.Stream && req.IncludeStreamUsage {
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	for k, v := range req.ExtraBody {
		if _, reserved := body[k]; reserved {
			continue // 保留字段不可被 extra_body 覆盖
		}
		body[k] = v
	}
	return jsonx.Marshal(body)
}

func (c *Client) newRequest(ctx context.Context, req ChatRequest, payload []byte) (*http.Request, error) {
	endpoint := strings.TrimSuffix(req.BaseURL, "/") + "/chat/completions"
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json")
	if req.APIKey != "" {
		r.Header.Set("Authorization", "Bearer "+req.APIKey)
	}
	for k, v := range SDKCompatHeaders(req.UserAgent) {
		r.Header.Set(k, v)
	}
	return r, nil
}

// SDKCompatHeaders 复刻 gateway.build_sdk_compat_headers 的开关语义。
func SDKCompatHeaders(override string) map[string]string {
	ua := "LUI-Go/1.27"
	if override != "" {
		ua = override
	}
	return map[string]string{"User-Agent": ua, "X-LUI-Gateway": "go-1.27"}
}

func (c *Client) consumeJSON(resp *http.Response, req ChatRequest, out *ChatResult, start time.Time) (ChatResult, error) {
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body) // Go 1.26 io.ReadAll 约 2× 优化
	if err != nil {
		return *out, err
	}
	var decoded struct {
		Model   string `json:"model"`
		Usage   any    `json:"usage"`
		Choices []struct {
			FinishReason string         `json:"finish_reason"`
			Message      map[string]any `json:"message"`
		} `json:"choices"`
	}
	// LLM 上游不属于可信输入：走 jsonx 的"v2 快路径 + v1 兜底"，
	// 既不因为严格性丢掉整段响应，也不放弃 v2 的解码性能。
	if err := jsonx.UnmarshalLax(raw, &decoded); err != nil {
		return *out, fmt.Errorf("解析 LLM 响应失败: %w", err)
	}
	if decoded.Model != "" {
		out.Model = decoded.Model
	}
	out.Usage = NormalizeUsagePayload(decoded.Usage)
	if len(decoded.Choices) == 0 {
		out.Usage.UsageSource = "estimated"
		return *out, nil
	}
	choice := decoded.Choices[0]
	out.FinishReason = choice.FinishReason
	content, _ := choice.Message["content"].(string)
	reasoning := ExtractDeltaReasoning(choice.Message)
	out.Reasoning = reasoning + ExtractReasoningText(content)
	out.Content = ExtractVisibleText(content)
	if arr, ok := choice.Message["tool_calls"].([]any); ok {
		for _, v := range arr {
			if m, ok := v.(map[string]any); ok {
				out.ToolCalls = append(out.ToolCalls, m)
			}
		}
	}
	return *out, nil
}

func (c *Client) consumeStream(resp *http.Response, req ChatRequest, onChunk func(ReasoningChunk) error, out *ChatResult, start time.Time) (ChatResult, error) {
	defer func() { _ = resp.Body.Close() }()
	parser := NewReasoningParser()
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
	var contentBuf, reasoningBuf strings.Builder
	firstTokenSet := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var frame map[string]any
		if err := jsonx.UnmarshalLax([]byte(data), &frame); err != nil {
			continue
		}
		if u, ok := frame["usage"]; ok && u != nil {
			upstream := NormalizeUsagePayload(u)
			out.Usage = MergeUsage(out.Usage, upstream)
		}
		choices, _ := frame["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		choice, _ := choices[0].(map[string]any)
		if choice == nil {
			continue
		}
		if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
			out.FinishReason = fr
		}
		delta, _ := choice["delta"].(map[string]any)
		if delta == nil {
			continue
		}
		content, _ := delta["content"].(string)
		thought := ExtractDeltaReasoning(delta)
		if !firstTokenSet && (content != "" || thought != "") {
			firstTokenSet = true
			out.FirstTokenMS = time.Since(start).Milliseconds()
		}
		for _, piece := range parser.Push(content) {
			if piece.Kind == ReasoningThought {
				reasoningBuf.WriteString(piece.Text)
			} else {
				contentBuf.WriteString(piece.Text)
			}
			if onChunk != nil {
				if err := onChunk(piece); err != nil {
					return *out, err
				}
			}
		}
		for _, piece := range parser.Push(thought) {
			// 非标 reasoning 字段直接进思维链，不再过 <think> 解析
			reasoningBuf.WriteString(piece.Text)
			if onChunk != nil {
				if err := onChunk(ReasoningChunk{Kind: ReasoningThought, Text: piece.Text}); err != nil {
					return *out, err
				}
			}
		}
		if calls, ok := delta["tool_calls"].([]any); ok {
			for _, v := range calls {
				if m, ok := v.(map[string]any); ok {
					mergeStreamToolCall(&out.ToolCalls, m)
				}
			}
		}
	}
	for _, piece := range parser.Flush() {
		if piece.Kind == ReasoningThought {
			reasoningBuf.WriteString(piece.Text)
		} else {
			contentBuf.WriteString(piece.Text)
		}
		if onChunk != nil {
			if err := onChunk(piece); err != nil {
				return *out, err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return *out, err
	}
	out.Content = contentBuf.String()
	out.Reasoning = reasoningBuf.String()
	if out.Usage.UsageSource == "" {
		out.Usage.UsageSource = "estimated"
	}
	if out.Usage.CompletionTokens == 0 {
		out.Usage.CompletionTokens = int64(EstimateTokens(out.Content+out.Reasoning, req.Model))
	}
	if out.Usage.TotalTokens == 0 {
		out.Usage.TotalTokens = out.Usage.PromptTokens + out.Usage.CompletionTokens
	}
	return *out, nil
}

// mergeStreamToolCall 把流式 delta 中的一个 tool_calls 分片合并进聚合列表。
// OpenAI 兼容流式协议：后续分片不带 id/type、arguments 为增量字符串，必须按
// index 拼接；无 index 时用分片在当前帧内的位置兜底。此前逐片 append 会把
// 一次完整调用拆成多个残缺条目，ParseToolCalls 只能取到第一个残片的参数，
// 工具调用全部失败并被误判为模型故障而走规则降级（表现为答非所问）。
func mergeStreamToolCall(calls *[]map[string]any, frag map[string]any) {
	idx := streamToolCallIndex(frag)
	// 确保聚合切片长度覆盖 idx。
	for len(*calls) <= idx {
		*calls = append(*calls, nil)
	}
	cur := (*calls)[idx]
	if cur == nil {
		// 首片：深拷贝为聚合条目（arguments 先存字符串增量，后续再拼接）。
		norm := map[string]any{}
		if id, ok := frag["id"].(string); ok && id != "" {
			norm["id"] = id
		}
		if typ, ok := frag["type"].(string); ok && typ != "" {
			norm["type"] = typ
		}
		if fn, ok := frag["function"].(map[string]any); ok {
			nfn := map[string]any{}
			if name, ok := fn["name"].(string); ok && name != "" {
				nfn["name"] = name
			}
			if args, ok := fn["arguments"].(string); ok {
				nfn["arguments"] = args
			}
			norm["function"] = nfn
		}
		(*calls)[idx] = norm
		return
	}
	// 续片：id/type/name 仅在非空时覆盖，arguments 拼接（字符串增量协议）。
	if id, ok := frag["id"].(string); ok && id != "" {
		cur["id"] = id
	}
	if typ, ok := frag["type"].(string); ok && typ != "" {
		cur["type"] = typ
	}
	fn, _ := frag["function"].(map[string]any)
	if fn == nil {
		return
	}
	cfn, _ := cur["function"].(map[string]any)
	if cfn == nil {
		cfn = map[string]any{}
		cur["function"] = cfn
	}
	if name, ok := fn["name"].(string); ok && name != "" {
		cfn["name"] = name
	}
	if args, ok := fn["arguments"].(string); ok && args != "" {
		prev, _ := cfn["arguments"].(string)
		cfn["arguments"] = prev + args
	}
}

// streamToolCallIndex 从分片读取 index；缺失或非法时返回 -1 由调用方兜底为当前末尾。
func streamToolCallIndex(frag map[string]any) int {
	switch v := frag["index"].(type) {
	case float64:
		if v >= 0 {
			return int(v)
		}
	case int:
		if v >= 0 {
			return v
		}
	case int64:
		if v >= 0 {
			return int(v)
		}
	}
	// 无 index 的上游：一律归入 0 号槽（单工具流式是绝对主流；多工具且无 index
	// 时按出现顺序无法区分，宁可合并到首槽也不丢调用——ParseToolCalls 会再兜底）。
	return 0
}

// RepairJSON 复刻 client._try_repair_json 的四级修复：
// 剥离代码块 → 直接解析 → 从后往前按 } / ] 截断 → 截取首个对象/数组。
func RepairJSON(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	var probe any
	if jsonx.Valid([]byte(s)) && jsonx.UnmarshalLax([]byte(s), &probe) == nil {
		return s
	}
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] != '}' && s[i] != ']' {
			continue
		}
		candidate := s[:i+1]
		if jsonx.Valid([]byte(candidate)) {
			return candidate
		}
	}
	start := strings.IndexAny(s, "{[")
	end := strings.LastIndexAny(s, "}]")
	if start >= 0 && end > start {
		candidate := s[start : end+1]
		if jsonx.Valid([]byte(candidate)) {
			return candidate
		}
		return candidate // 交给调用方报错，保留现场
	}
	return s
}

// NormalizeToolSchemas 递归为 object schema 补 required: []，
// 兼容对工具定义要求严格的提供商（复刻 gateway.normalize_openai_tool_schemas）。
func NormalizeToolSchemas(tools []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		copyTool := deepCopyMap(tool)
		normalizeSchemaNode(copyTool)
		out = append(out, copyTool)
	}
	return out
}

func normalizeSchemaNode(node map[string]any) {
	if typ, _ := node["type"].(string); typ == "object" {
		if _, ok := node["required"]; !ok {
			node["required"] = []any{}
		}
	}
	for _, key := range []string{"function", "parameters", "schema"} {
		if child, ok := node[key].(map[string]any); ok {
			normalizeSchemaNode(child)
		}
	}
	if props, ok := node["properties"].(map[string]any); ok {
		for _, v := range props {
			if child, ok := v.(map[string]any); ok {
				normalizeSchemaNode(child)
			}
		}
	}
	if items, ok := node["items"].(map[string]any); ok {
		normalizeSchemaNode(items)
	}
}

func deepCopyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		switch x := v.(type) {
		case map[string]any:
			out[k] = deepCopyMap(x)
		case []any:
			out[k] = append([]any(nil), x...)
		default:
			out[k] = v
		}
	}
	return out
}

func messagesText(messages []Message) string {
	var b strings.Builder
	for _, m := range messages {
		b.WriteString(m.Role)
		b.WriteByte(':')
		b.WriteString(m.Content)
		b.WriteByte('\n')
	}
	return b.String()
}

func redactUpstreamBody(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 512 {
		s = s[:512] + "..."
	}
	for _, k := range []string{"api_key", "authorization", "token", "secret", "password"} {
		idx := strings.Index(strings.ToLower(s), k)
		if idx >= 0 {
			return "[upstream error body redacted]"
		}
	}
	return s
}

func backoff(attempt int) time.Duration {
	base := 200 * time.Millisecond
	for i := 1; i < attempt; i++ {
		base *= 2
	}
	jitter := time.Duration(randv2Jitter(int64(base / 4)))
	return base + jitter
}

// randv2Jitter 用 math/rand/v2 生成非负抖动；v2 无全局 Seed（1.24 起 Seed 失效）。
func randv2Jitter(n int64) int64 {
	if n <= 0 {
		return 0
	}
	return rand.Int64N(n) // math/rand/v2 顶层泛型函数
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 120 * time.Second}
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now().UTC()
}
