package llm_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"lui-for-all/backend/internal/llm"
)

func chatServer(t *testing.T, failFirst bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if failFirst && n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"temporary"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/models"):
			_, _ = w.Write([]byte(`{"data":[{"id":"m-1","max_model_context":8192,"max_output_tokens":2048}]}`))
		case strings.HasSuffix(r.URL.Path, "/embeddings"):
			_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1,0.2,0.3]}]}`))
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			raw, _ := io.ReadAll(r.Body)
			body := string(raw)
			if strings.Contains(body, `"stream":true`) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"你\"}}]}\n\n"+
					"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"思考中\"}}]}\n\n"+
					"data: {\"choices\":[{\"delta\":{\"content\":\"好\"}}],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":3,\"cached_tokens\":4}}\n\n"+
					"data: [DONE]\n\n")
				return
			}
			_, _ = w.Write([]byte(`{"model":"m-1","choices":[{"message":{"content":"{\"ok\":true}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestChatRetryUsageAndStructuredGenericMethod(t *testing.T) {
	srv, calls := chatServer(t, true)
	client := llm.NewClient()
	client.HTTP = srv.Client()
	var usage llm.UsageRecord
	client.OnUsage = func(_ context.Context, rec llm.UsageRecord) { usage = rec }
	base := llm.ChatRequest{
		BaseURL: srv.URL + "/v1", APIKey: "k", Model: "m-1",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
		UserID:   "u1", UsageKey: "main",
	}
	res, err := client.Chat(context.Background(), base)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("5xx 应重试一次，实际调用 %d 次", calls.Load())
	}
	if res.Content != `{"ok":true}` || res.Usage.PromptTokens != 10 || res.Usage.UsageSource != "upstream" {
		t.Fatalf("结果/用量错误: %+v", res)
	}
	if !usage.Success || usage.TotalTokens != 15 || usage.UserID != "u1" {
		t.Fatalf("计量回调错误: %+v", usage)
	}
	type answer struct {
		OK bool `json:"ok"`
	}
	parsed, _, err := client.Structured[answer](context.Background(), base) // Go 1.27 泛型方法
	if err != nil || !parsed.OK {
		t.Fatalf("泛型方法结构化解码失败: %+v %v", parsed, err)
	}
}

// 回归：reasoning_details 数组形态（OpenRouter）与嵌套 {text} 形态必须能抽出思考文本，
// 此前只认字符串字段导致这些网关的思考分片被全部丢弃、前端思考面板空白。
func TestExtractDeltaReasoningCompositeForms(t *testing.T) {
	cases := []struct {
		name  string
		delta map[string]any
		want  string
	}{
		{"数组 reasoning_details", map[string]any{"reasoning_details": []any{map[string]any{"type": "reasoning.text", "text": "在想"}}}, "在想"},
		{"嵌套 reasoning 对象", map[string]any{"reasoning": map[string]any{"text": "推理中"}}, "推理中"},
		{"多段拼接", map[string]any{"reasoning_details": []any{map[string]any{"text": "甲"}, map[string]any{"text": "乙"}}}, "甲乙"},
		{"空载荷不编造", map[string]any{"reasoning_details": []any{map[string]any{"type": "reasoning.encrypted", "data": "x"}}}, ""},
	}
	for _, c := range cases {
		if got := llm.ExtractDeltaReasoning(c.delta); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

func TestStreamReasoningUsageAndOnUsageFailure(t *testing.T) {
	srv, _ := chatServer(t, false)
	client := llm.NewClient()
	client.HTTP = srv.Client()
	base := llm.ChatRequest{BaseURL: srv.URL + "/v1", Model: "m-1", Messages: []llm.Message{{Role: "user", Content: "hi"}}}
	var chunks []llm.ReasoningChunk
	res, err := client.Stream(context.Background(), base, func(c llm.ReasoningChunk) error {
		chunks = append(chunks, c)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Content != "你好" {
		t.Fatalf("流式正文错误: %q", res.Content)
	}
	if !strings.Contains(res.Reasoning, "思考中") {
		t.Fatalf("流式思维链缺失: %q", res.Reasoning)
	}
	if res.Usage.PromptTokens != 9 || res.Usage.CachedPromptTokens != 4 {
		t.Fatalf("流式 usage 归一化错误: %+v", res.Usage)
	}
	if len(chunks) < 3 {
		t.Fatalf("流式片段过少: %d", len(chunks))
	}
	var failure llm.UsageRecord
	client.OnUsage = func(_ context.Context, rec llm.UsageRecord) { failure = rec }
	bad := base
	bad.BaseURL, bad.Model = "http://127.0.0.1:1/v1", "m-1"
	client.MaxRetries = 0
	if _, err := client.Chat(context.Background(), bad); err == nil {
		t.Fatal("不可达上游应报错")
	}
	if failure.Success {
		t.Fatal("失败调用不应记为成功")
	}
}

// 回归：流式工具调用的 arguments 是分片增量，必须按 index 聚合拼接；
// 此前逐片 append 成多个残缺条目、且流式丢弃 delta.id，导致 ParseToolCalls
// 把残缺 JSON 当参数、工具调用全部失败，最终答非所问（规则降级兜底）。
func TestStreamToolCallsAggregation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		frames := []string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_items","arguments":""}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"q\":"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"x\"}"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_2","type":"function","function":{"name":"get_users","arguments":"{}"}}]}}]}`,
			`data: {"choices":[{"finish_reason":"tool_calls","delta":{}}]}`,
			`data: [DONE]`,
		}
		for _, f := range frames {
			_, _ = io.WriteString(w, f+"\n\n")
		}
	}))
	defer srv.Close()
	client := llm.NewClient()
	client.HTTP = srv.Client()
	base := llm.ChatRequest{BaseURL: srv.URL + "/v1", Model: "m-1", Messages: []llm.Message{{Role: "user", Content: "查一下"}}}
	res, err := client.Stream(context.Background(), base, func(llm.ReasoningChunk) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	calls := llm.ParseToolCalls(res.ToolCalls)
	if len(calls) != 2 {
		t.Fatalf("流式工具调用应聚合为 2 个，实际 %d: %+v", len(calls), res.ToolCalls)
	}
	if calls[0].Name != "get_items" || calls[0].Arguments != `{"q":"x"}` {
		t.Fatalf("首个工具调用聚合错误: %+v", calls[0])
	}
	if calls[1].Name != "get_users" || calls[1].Arguments != "{}" {
		t.Fatalf("第二个工具调用聚合错误: %+v", calls[1])
	}
}

func TestRepairJSONAndReasoningParserAcrossChunks(t *testing.T) {
	for _, raw := range []string{
		"```json\n{\"a\":1}\n```",
		"前缀 {\"a\":1} 后缀",
		`{"a":1,"b":2}}}垃圾`,
	} {
		clean := llm.RepairJSON(raw)
		if !strings.HasPrefix(clean, "{") {
			t.Fatalf("修复结果异常: %q -> %q", raw, clean)
		}
	}
	p := llm.NewReasoningParser()
	var visible, thought strings.Builder
	for _, delta := range []string{"前", "<thi", "nk>秘密", "</thi", "nk>后"} {
		for _, c := range p.Push(delta) {
			if c.Kind == llm.ReasoningThought {
				thought.WriteString(c.Text)
			} else {
				visible.WriteString(c.Text)
			}
		}
	}
	for _, c := range p.Flush() {
		if c.Kind == llm.ReasoningThought {
			thought.WriteString(c.Text)
		} else {
			visible.WriteString(c.Text)
		}
	}
	if visible.String() != "前后" || thought.String() != "秘密" {
		t.Fatalf("跨 chunk 半标签解析失败: visible=%q thought=%q", visible.String(), thought.String())
	}
	if got := llm.ExtractVisibleText("A<think>B</think>C"); got != "AC" {
		t.Fatalf("可见文本提取失败: %q", got)
	}
}

func TestUsageNormalizationAliasesAndTokenEstimator(t *testing.T) {
	u := llm.NormalizeUsagePayload(map[string]any{
		"input_tokens": 100, "output_tokens": 20,
		"input_tokens_details": map[string]any{"cached_tokens": 30},
	})
	if u.PromptTokens != 100 || u.CompletionTokens != 20 || u.CachedPromptTokens != 30 || u.TotalTokens != 120 {
		t.Fatalf("别名归一化错误: %+v", u)
	}
	if u.CacheHitRate() < 0.29 || u.CacheHitRate() > 0.31 {
		t.Fatalf("缓存命中率错误: %f", u.CacheHitRate())
	}
	if llm.NormalizeUsagePayload(nil).UsageSource != "estimated" {
		t.Fatal("缺失 usage 应标记 estimated")
	}
	if llm.FamilyOf("qwen-plus") != llm.FamilyQwen || llm.FamilyOf("gpt-4o") != llm.FamilyOpenAI || llm.FamilyOf("unknown") != llm.FamilyUnknown {
		t.Fatal("模型族识别错误")
	}
	if llm.EstimateTokens("你好世界", "qwen-plus") <= 0 || llm.EstimateTokensCode("func main(){}", "gpt-4o") <= 0 {
		t.Fatal("token 估算应返回正数")
	}
	tools := llm.NormalizeToolSchemas([]map[string]any{
		{"type": "function", "function": map[string]any{"name": "x", "parameters": map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string"}}}}},
	})
	params := tools[0]["function"].(map[string]any)["parameters"].(map[string]any)
	if _, ok := params["required"]; !ok {
		t.Fatal("object schema 未补 required: []")
	}
}

func TestProbeTestEmbeddingAndSpeedTest(t *testing.T) {
	srv, _ := chatServer(t, false)
	client := srv.Client()
	models, err := llm.ProbeModels(context.Background(), client, srv.URL+"/v1", "k", 2*time.Second)
	if err != nil || len(models) != 1 || models[0].MaxContextTokens != 8192 {
		t.Fatalf("模型探测失败: %+v %v", models, err)
	}
	chat, err := llm.TestChat(context.Background(), client, srv.URL+"/v1", "k", "m-1")
	if err != nil || !chat.OK || strings.TrimSpace(chat.Content) == "" || chat.Usage.TotalTokens != 15 {
		t.Fatalf("连通性测试失败: %+v %v", chat, err)
	}
	emb, err := llm.TestEmbedding(context.Background(), client, srv.URL+"/v1", "k", "text-embedding-3")
	if err != nil || emb.Dimension != 3 {
		t.Fatalf("Embedding 测试失败: %+v %v", emb, err)
	}
	var samples []llm.SpeedSample
	final, err := llm.SpeedTest(context.Background(), client, srv.URL+"/v1", "k", "m-1", func(s llm.SpeedSample) {
		samples = append(samples, s)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) < 2 || final.TotalTokens <= 0 || final.FirstTokenMS <= 0 {
		t.Fatalf("流式测速结果异常: %+v samples=%d", final, len(samples))
	}
}

func TestFernetLegacyAndSecretResolution(t *testing.T) {
	v := llm.NewKeyVault("master-key-12345")
	enc, err := v.EncryptLegacy("sk-abc")
	if err != nil {
		t.Fatal(err)
	}
	if !llm.IsEncrypted(enc) {
		t.Fatal("ENC: 前缀缺失")
	}
	res := v.ResolveSecret(enc)
	if res.Status != llm.SecretSuccess || res.Value != "sk-abc" {
		t.Fatalf("密文解析失败: %+v", res)
	}
	if got := v.ResolveSecret("plain").Value; got != "plain" {
		t.Fatalf("明文透传失败: %q", got)
	}
	t.Setenv("TEST_LLM_API_KEY", "from-env")
	if got := v.ResolveSecret("{TEST_LLM_API_KEY}"); got.Status != llm.SecretEnvRef || got.Value != "from-env" {
		t.Fatalf("环境变量占位符解析失败: %+v", got)
	}
	if got := v.ResolveSecret("{NOT_SET_XYZ}"); got.Status != llm.SecretMissingKey {
		t.Fatalf("缺失环境变量应报 missing_key: %+v", got)
	}
	if _, err := llm.NewKeyVault("wrong").Decrypt(enc); err == nil {
		t.Fatal("错误主密钥必须解密失败")
	}
	if v.MasterKeyHint() == "" || !v.HasActiveKey() {
		t.Fatal("主密钥指纹/状态异常")
	}
}
