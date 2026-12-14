package agent

import (
	"context"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/llm"
)

// chatModel 是 Eino 的 ToolCallingChatModel 实现，把上游 OpenAI 兼容客户端
// 接入图：模型只负责产生候选调用，安全等级与审批一律由服务端裁定。
type chatModel struct {
	client *llm.Client
	base   llm.ChatRequest
	tools  []*schema.ToolInfo

	emit      EmitFunc
	onFailure func(ctx context.Context, in []*schema.Message) (*schema.Message, error)
}

// Generate 执行一次非流式补全，并把 tool_calls 归一化为 schema.Message。
// 上游不可用（401/429/5xx/网络）时按服务端规则降级，不让整条用户请求失败。
func (m *chatModel) Generate(ctx context.Context, in []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	res, err := m.chat(ctx, in)
	if err != nil {
		return m.fallback(ctx, in, err)
	}
	return toSchemaMessage(res), nil
}

func (m *chatModel) chat(ctx context.Context, in []*schema.Message) (llm.ChatResult, error) {
	req := m.base
	req.Messages = toChatMessages(in)
	if len(m.tools) > 0 {
		specs, err := toolSpecs(m.tools)
		if err != nil {
			return llm.ChatResult{}, err
		}
		req.Tools = specs
	}
	return m.client.Chat(ctx, req)
}

// fallback 把模型故障转成确定性规则决策，保证离线与配额耗尽场景可用。
func (m *chatModel) fallback(ctx context.Context, in []*schema.Message, cause error) (*schema.Message, error) {
	if m.onFailure == nil {
		return nil, cause
	}
	if m.emit != nil {
		m.emit(ctx, contract.EventTaskProgress, map[string]any{
			"phase": "llm_fallback", "ok": false,
		})
	}
	return m.onFailure(ctx, in)
}

// Stream 以流式方式产出增量消息，最后追加一条带 tool_calls 的完整消息。
// Eino 的 StreamReader 由框架负责关闭，发送端必须在返回前 Close。
func (m *chatModel) Stream(ctx context.Context, in []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	req := m.base
	req.Messages = toChatMessages(in)
	if len(m.tools) > 0 {
		specs, err := toolSpecs(m.tools)
		if err != nil {
			return nil, err
		}
		req.Tools = specs
	}
	sr, sw := schema.Pipe[*schema.Message](16)
	go func() {
		defer sw.Close()
		res, err := m.client.Stream(ctx, req, func(chunk llm.ReasoningChunk) error {
			if strings.TrimSpace(chunk.Text) == "" {
				return nil
			}
			msg := &schema.Message{Role: schema.Assistant}
			if chunk.Kind == llm.ReasoningVisible {
				msg.Content = chunk.Text
			} else {
				msg.ReasoningContent = chunk.Text
			}
			if sw.Send(msg, nil) {
				return fmt.Errorf("流式消费端已关闭")
			}
			return nil
		})
		if err != nil {
			fallback, ferr := m.fallback(ctx, in, err)
			if ferr != nil {
				sw.Send(nil, ferr)
				return
			}
			sw.Send(fallback, nil)
			return
		}
		final := toSchemaMessage(res)
		if final.Content != "" || len(final.ToolCalls) > 0 {
			sw.Send(final, nil)
		}
	}()
	return sr, nil
}

// WithTools 返回带工具集的新实例（不可变派生，避免并发共享被覆盖）。
func (m *chatModel) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	clone := *m
	clone.tools = tools
	return &clone, nil
}

// toChatMessages 把 Eino 消息转换为上游请求消息，完整保留工具调用协议。
func toChatMessages(in []*schema.Message) []llm.Message {
	out := make([]llm.Message, 0, len(in))
	for _, msg := range in {
		if msg == nil {
			continue
		}
		m := llm.Message{
			Role:       string(msg.Role),
			Content:    msg.Content,
			Name:       msg.Name,
			ToolCallID: msg.ToolCallID,
		}
		for _, call := range msg.ToolCalls {
			m.ToolCalls = append(m.ToolCalls, map[string]any{
				"id":   call.ID,
				"type": "function",
				"function": map[string]any{
					"name":      call.Function.Name,
					"arguments": call.Function.Arguments,
				},
			})
		}
		out = append(out, m)
	}
	return out
}

// toSchemaMessage 把上游结果转换为 Eino 消息。
func toSchemaMessage(res llm.ChatResult) *schema.Message {
	msg := &schema.Message{
		Role:             schema.Assistant,
		Content:          res.Content,
		ReasoningContent: res.Reasoning,
	}
	for _, call := range llm.ParseToolCalls(res.ToolCalls) {
		msg.ToolCalls = append(msg.ToolCalls, schema.ToolCall{
			ID:   call.ID,
			Type: "function",
			Function: schema.FunctionCall{
				Name:      call.Name,
				Arguments: call.Arguments,
			},
		})
	}
	return msg
}

// toolSpecs 把 Eino 工具描述转换为 OpenAI function calling schema。
func toolSpecs(tools []*schema.ToolInfo) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		if t == nil || t.Name == "" {
			continue
		}
		fn := map[string]any{"name": t.Name, "description": t.Desc}
		if t.ParamsOneOf != nil {
			js, err := t.ToJSONSchema()
			if err != nil {
				return nil, fmt.Errorf("生成工具 %s 的 JSON Schema 失败: %w", t.Name, err)
			}
			if js != nil {
				var params map[string]any
				if raw, err := contract.Marshal(js); err == nil {
					_ = contract.Unmarshal(raw, &params)
				}
				if len(params) > 0 {
					fn["parameters"] = params
				}
			}
		}
		out = append(out, map[string]any{"type": "function", "function": fn})
	}
	return out, nil
}
