package llm

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"lui-for-all/backend/internal/jsonx"
)

// ProbedModel 是 GET /models 探测到的一条模型及其 token 上限。
type ProbedModel struct {
	ID               string `json:"id"`
	MaxContextTokens int    `json:"max_context_tokens"`
	MaxOutputTokens  int    `json:"max_output_tokens"`
	OwnedBy          string `json:"owned_by"`
	IsEmbedding      bool   `json:"is_embedding"`
}

// ProbeModels 探测 OpenAI 兼容平台的模型列表（复刻 utils.probe_platform_models）。
// 401 单独报鉴权失败；404 时降级去掉版本段重试一次。
func ProbeModels(ctx context.Context, client *http.Client, baseURL, apiKey string, timeout time.Duration) ([]ProbedModel, error) {
	if client == nil {
		client = &http.Client{}
	}
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	try := func(url string) ([]ProbedModel, int, error) {
		ctx2, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx2, http.MethodGet, url, nil)
		if err != nil {
			return nil, 0, err
		}
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, 0, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, resp.StatusCode, fmt.Errorf("鉴权失败：API Key 无效或权限不足")
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, resp.StatusCode, fmt.Errorf("探测 /models 返回 %d", resp.StatusCode)
		}
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, resp.StatusCode, err
		}
		var decoded struct {
			Data []map[string]any `json:"data"`
		}
		if err := jsonx.UnmarshalLax(raw, &decoded); err != nil {
			return nil, resp.StatusCode, fmt.Errorf("解析 /models 响应失败: %w", err)
		}
		out := make([]ProbedModel, 0, len(decoded.Data))
		for _, item := range decoded.Data {
			id, _ := item["id"].(string)
			if id == "" {
				continue
			}
			owned, _ := item["owned_by"].(string)
			out = append(out, ProbedModel{
				ID:               id,
				OwnedBy:          owned,
				MaxContextTokens: firstIntValue(item, "max_model_context", "context_length", "context_window", "max_context_tokens"),
				MaxOutputTokens:  firstIntValue(item, "max_tokens", "max_completion_tokens", "max_output_tokens"),
				IsEmbedding:      strings.Contains(strings.ToLower(id), "embed"),
			})
		}
		return out, resp.StatusCode, nil
	}
	models, status, err := try(strings.TrimSuffix(baseURL, "/") + "/models")
	if err == nil {
		return models, nil
	}
	if status == http.StatusNotFound {
		fallback := trimVersionSegment(baseURL)
		if fallback != baseURL {
			models, _, err = try(strings.TrimSuffix(fallback, "/") + "/models")
			return models, err
		}
	}
	return nil, err
}

func trimVersionSegment(baseURL string) string {
	i := strings.LastIndex(baseURL, "/v")
	if i < 0 {
		return baseURL
	}
	seg := baseURL[i+2:]
	if seg == "" || (seg[0] >= '0' && seg[0] <= '9') {
		return baseURL[:i]
	}
	return baseURL
}

func firstIntValue(m map[string]any, keys ...string) int {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if n := int64Of(v); n > 0 {
				return int(n)
			}
		}
	}
	return 0
}

// TestResult 是连通性测试的原始返回（GUI 会展示截断后的 JSON）。
type TestResult struct {
	OK        bool            `json:"ok"`
	Status    int             `json:"status"`
	Content   string          `json:"content"`
	RawJSON   string          `json:"raw_json"`
	Model     string          `json:"model"`
	ElapsedMS int64           `json:"elapsed_ms"`
	Usage     NormalizedUsage `json:"usage"`
}

const connectivitySentence = "请只回复 OK 两个字母。"

// TestChat 用固定短句验证 chat/completions 可达（复刻 utils.test_platform_chat）。
func TestChat(ctx context.Context, client *http.Client, baseURL, apiKey, model string) (TestResult, error) {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	payload, err := jsonx.Marshal(map[string]any{
		"model":      model,
		"messages":   []Message{{Role: "user", Content: connectivitySentence}},
		"max_tokens": 10,
		"stream":     false,
	})
	if err != nil {
		return TestResult{}, err
	}
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimSuffix(baseURL, "/")+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return TestResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return TestResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	result := TestResult{Status: resp.StatusCode, Model: model, ElapsedMS: time.Since(start).Milliseconds()}
	var decoded struct {
		Choices []struct {
			Message map[string]any `json:"message"`
		} `json:"choices"`
		Usage any `json:"usage"`
	}
	_ = jsonx.UnmarshalLax(raw, &decoded)
	if len(decoded.Choices) > 0 {
		result.Content, _ = decoded.Choices[0].Message["content"].(string)
	}
	result.Usage = NormalizeUsagePayload(decoded.Usage)
	rawStr := string(raw)
	if len(rawStr) > 800 {
		rawStr = rawStr[:800] + "...(truncated)"
	}
	result.RawJSON = rawStr
	result.OK = resp.StatusCode >= 200 && resp.StatusCode < 300
	if !result.OK {
		return result, fmt.Errorf("连通性测试失败：上游返回 %d", resp.StatusCode)
	}
	return result, nil
}

// EmbeddingTestResult 是 embedding 测试结果。
type EmbeddingTestResult struct {
	OK        bool   `json:"ok"`
	Status    int    `json:"status"`
	Dimension int    `json:"dims"`
	Model     string `json:"model"`
	Detail    string `json:"detail"`
}

// TestEmbedding 验证 /embeddings 返回非空、非零维、非全零向量。
func TestEmbedding(ctx context.Context, client *http.Client, baseURL, apiKey, model string) (EmbeddingTestResult, error) {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	payload, _ := jsonx.Marshal(map[string]any{"model": model, "input": "embedding connectivity test"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimSuffix(baseURL, "/")+"/embeddings", bytes.NewReader(payload))
	if err != nil {
		return EmbeddingTestResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return EmbeddingTestResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	res := EmbeddingTestResult{Status: resp.StatusCode, Model: model}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return res, fmt.Errorf("embedding 测试失败：上游返回 %d", resp.StatusCode)
	}
	var decoded struct {
		Data []struct {
			Embedding []any `json:"embedding"`
		} `json:"data"`
	}
	if err := jsonx.UnmarshalLax(raw, &decoded); err != nil {
		return res, fmt.Errorf("解析 embedding 响应失败: %w", err)
	}
	if len(decoded.Data) == 0 || len(decoded.Data[0].Embedding) == 0 {
		res.Detail = "返回空向量"
		return res, fmt.Errorf("embedding 返回空向量")
	}
	allZero := true
	for _, v := range decoded.Data[0].Embedding {
		if f, ok := v.(float64); ok && f != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		res.Detail = "向量全为零"
		return res, fmt.Errorf("embedding 向量全为零")
	}
	res.Dimension = len(decoded.Data[0].Embedding)
	res.OK = true
	res.Detail = "OK"
	return res, nil
}

// SpeedSample 是流式测速的实时进度（对应 speed-test SSE 的 update 帧）。
type SpeedSample struct {
	Phase           string  `json:"phase"` // start | update | final
	ElapsedMS       int64   `json:"elapsed_ms"`
	FirstTokenMS    int64   `json:"first_token_ms"`
	ContentTokens   int64   `json:"content_tokens"`
	ReasoningTokens int64   `json:"reasoning_tokens"`
	TotalTokens     int64   `json:"total_tokens"`
	TokensPerSecond float64 `json:"tokens_per_second"`
	WindowSeconds   int     `json:"window_seconds"`
	Done            bool    `json:"done"`
}

// SpeedTest 消费 SSE 流做 5 秒窗口测速，逐秒回调进度，最终返回平均速度。
// 区分 reasoning_content 与 content 两类 token（复刻 utils.stream_speed_test）。
func SpeedTest(ctx context.Context, client *http.Client, baseURL, apiKey, model string, onSample func(SpeedSample)) (SpeedSample, error) {
	if client == nil {
		client = &http.Client{Timeout: 90 * time.Second}
	}
	payload, _ := jsonx.Marshal(map[string]any{
		"model":          model,
		"messages":       []Message{{Role: "user", Content: "请用约 200 字介绍你自己，并持续输出直到我停止。"}},
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
	})
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimSuffix(baseURL, "/")+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return SpeedSample{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return SpeedSample{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return SpeedSample{}, fmt.Errorf("测速失败：上游返回 %d %s", resp.StatusCode, string(body))
	}
	start := time.Now()
	const window = 5 * time.Second
	deadline := start.Add(window)
	var result SpeedSample
	result.WindowSeconds = 5
	var contentTokens, reasoningTokens int64
	parser := NewReasoningParser()
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
	lastEmit := start
	emit := func(phase string) {
		elapsed := max(time.Since(start),
			// 保证首字延迟与速率不为 0（本地 mock/极快上游）
			time.Millisecond)
		result = SpeedSample{
			Phase: phase, ElapsedMS: elapsed.Milliseconds(), FirstTokenMS: result.FirstTokenMS,
			ContentTokens: contentTokens, ReasoningTokens: reasoningTokens,
			TotalTokens: contentTokens + reasoningTokens, WindowSeconds: 5,
			Done: phase == "final",
		}
		if secs := elapsed.Seconds(); secs > 0 {
			result.TokensPerSecond = float64(result.TotalTokens) / secs
		}
		if onSample != nil {
			onSample(result)
		}
	}
	emit("start")
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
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
		choices, _ := frame["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		choice, _ := choices[0].(map[string]any)
		delta, _ := choice["delta"].(map[string]any)
		if delta == nil {
			continue
		}
		content, _ := delta["content"].(string)
		thought := ExtractDeltaReasoning(delta)
		if result.FirstTokenMS == 0 && (content != "" || thought != "") {
			ftl := time.Since(start).Milliseconds()
			if ftl <= 0 {
				ftl = 1
			}
			result.FirstTokenMS = ftl
		}
		for _, piece := range parser.Push(content) {
			if piece.Kind == ReasoningThought {
				reasoningTokens += int64(EstimateTokens(piece.Text, model))
			} else {
				contentTokens += int64(EstimateTokens(piece.Text, model))
			}
		}
		if thought != "" {
			reasoningTokens += int64(EstimateTokens(thought, model))
		}
		now := time.Now()
		if now.Sub(lastEmit) >= time.Second {
			lastEmit = now
			emit("update")
		}
		if now.After(deadline) {
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return result, err
	}
	emit("final")
	return result, nil
}
