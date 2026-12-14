// Package llm 提供可替换的 LLM Provider 与运行时计费/密钥子集。
// 本包只产出候选文本，不参与服务端策略、审批或落账判断。
package llm

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"lui-for-all/backend/internal/contract"
)

// Provider 是所有 LLM 调用的统一接口。
type Provider interface {
	Complete(ctx context.Context, prompt string) (string, error)
	Structured(ctx context.Context, prompt string, out any) error
}

// Completion 是结构化调用结果。
type Completion struct {
	Content          string `json:"content"`
	Model            string `json:"model"`
	PromptTokens     int    `json:"prompt_tokens"`
	CompletionTokens int    `json:"completion_tokens"`
}

// FakeProvider 是确定性的测试实现。
type FakeProvider struct {
	Reply string
	Err   error
	Calls int
}

// Complete 返回预设候选文本。
func (f *FakeProvider) Complete(ctx context.Context, prompt string) (string, error) {
	f.Calls++
	if f.Err != nil {
		return "", f.Err
	}
	return f.Reply, nil
}

// Structured 把预设文本按容错规则解析到目标结构。
func (f *FakeProvider) Structured(ctx context.Context, prompt string, out any) error {
	content, err := f.Complete(ctx, prompt)
	if err != nil {
		return err
	}
	return contract.LenientUnmarshal([]byte(content), out)
}

// OpenAICompatibleProvider 直接调用 OpenAI 兼容的 chat/completions 协议，
// 不引入 LangChain 抽象，便于后续替换上游网关。
type OpenAICompatibleProvider struct {
	BaseURL string
	APIKey  string
	Model   string
	Client  *http.Client
}

// NewOpenAICompatibleProvider 构造 Provider。
func NewOpenAICompatibleProvider(baseURL, apiKey, model string) *OpenAICompatibleProvider {
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	return &OpenAICompatibleProvider{
		BaseURL: strings.TrimSuffix(baseURL, "/"),
		APIKey:  apiKey,
		Model:   model,
		Client:  &http.Client{Timeout: 120 * time.Second},
	}
}

// Complete 发起一次非流式补全；凭据只放在请求头，绝不写入日志或 artifact。
func (p *OpenAICompatibleProvider) Complete(ctx context.Context, prompt string) (string, error) {
	body, err := contract.Marshal(map[string]any{
		"model": p.Model,
		"messages": []map[string]string{
			{"role": "user", "content": prompt},
		},
		"stream": false,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		p.BaseURL+"/chat/completions", strings.NewReader(string(body)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.APIKey)
	}
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 120 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("LLM 上游返回 %d", resp.StatusCode)
	}
	var decoded struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := decodeJSON(resp.Body, &decoded); err != nil {
		return "", err
	}
	if len(decoded.Choices) == 0 {
		return "", fmt.Errorf("LLM 上游没有返回候选内容")
	}
	return decoded.Choices[0].Message.Content, nil
}

// Structured 请求 JSON 模式并用容错解析处理 LLM 输出。
func (p *OpenAICompatibleProvider) Structured(ctx context.Context, prompt string, out any) error {
	content, err := p.Complete(ctx, prompt)
	if err != nil {
		return err
	}
	return contract.LenientUnmarshal([]byte(content), out)
}
