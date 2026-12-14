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

// Generate 执行一次补全，并把 tool_calls 归一化为 schema.Message。
// 图以 Invoke 方式调用模型节点时 Eino 只走 Generate、不会调 Stream，因此
// Generate 内部改走流式客户端并逐片段经 emit 转发为 thought_emitted /
// token_emitted（字段名 token，与 API_REFERENCE/前端一致），聚合结果仍按
// 非流式语义返回给图做工具决策——决策结果不变，只有观测通道实时打开。
// 上游不支持流式时回退到一次非流式请求（仅当流式尚未发出任何片段时，避免重复计费）；
// 仍失败则按服务端规则降级，不让整条请求失败。
func (m *chatModel) Generate(ctx context.Context, in []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	res, emittedAny, err := m.chatStreamAggregated(ctx, in)
	if err != nil {
		if !emittedAny {
			// 流式整体失败且未发出片段：非流式兜底一次，兼容不支持 stream 的网关。
			if fallbackRes, ferr := m.chat(ctx, in); ferr == nil {
				m.emitAggregated(ctx, fallbackRes)
				return toSchemaMessage(fallbackRes), nil
			}
		}
		return m.fallback(ctx, in, err)
	}
	return toSchemaMessage(res), nil
}

// chatStreamAggregated 以流式请求上游、边收边转发片段，最终返回聚合结果。
// emittedAny 表示是否已向前端发出过至少一个片段（决定能否再做非流式兜底）。
func (m *chatModel) chatStreamAggregated(ctx context.Context, in []*schema.Message) (llm.ChatResult, bool, error) {
	req := m.base
	req.Messages = toChatMessages(in)
	if len(m.tools) > 0 {
		specs, err := toolSpecs(m.tools)
		if err != nil {
			return llm.ChatResult{}, false, err
		}
		req.Tools = specs
	}
	emittedAny := false
	res, err := m.client.Stream(ctx, req, func(chunk llm.ReasoningChunk) error {
		if strings.TrimSpace(chunk.Text) == "" {
			return nil
		}
		emittedAny = true
		m.emitChunk(ctx, chunk)
		return nil
	})
	// 部分中转网关会忽略 stream 参数并返回非流式 JSON：此时 consumeStream 读不到
	// 任何 data 片段、聚合结果为空。识别这种情形并按非流式再请求一次完整结果，
	// 否则工具调用会被全部丢弃（此前表现为「问什么都走规则链路」）。
	if err == nil && !emittedAny && res.Content == "" && res.Reasoning == "" && len(res.ToolCalls) == 0 {
		nonStream, nerr := m.client.Chat(ctx, req)
		if nerr == nil && (nonStream.Content != "" || nonStream.Reasoning != "" || len(nonStream.ToolCalls) > 0) {
			m.emitAggregated(ctx, nonStream)
			return nonStream, true, nil
		}
	}
	return res, emittedAny, err
}

// chat 执行一次普通非流式补全（流式兜底专用）。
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

// emitAggregated 把非流式聚合结果的思考/正文各以单帧发出（兜底时保证面板仍有内容）。
func (m *chatModel) emitAggregated(ctx context.Context, res llm.ChatResult) {
	if m.emit == nil {
		return
	}
	if strings.TrimSpace(res.Reasoning) != "" {
		m.emit(ctx, contract.EventThoughtEmitted, map[string]any{"token": res.Reasoning})
	}
	if strings.TrimSpace(res.Content) != "" {
		m.emit(ctx, contract.EventTokenEmitted, map[string]any{"token": res.Content})
	}
}

// emitChunk 把一个流式片段转发为观测事件（思考走 thought_emitted、正文走 token_emitted）。
func (m *chatModel) emitChunk(ctx context.Context, chunk llm.ReasoningChunk) {
	if m.emit == nil || strings.TrimSpace(chunk.Text) == "" {
		return
	}
	if chunk.Kind == llm.ReasoningVisible {
		m.emit(ctx, contract.EventTokenEmitted, map[string]any{"token": chunk.Text})
	} else {
		m.emit(ctx, contract.EventThoughtEmitted, map[string]any{"token": chunk.Text})
	}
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

// Stream 以流式方式产出增量消息；思考/可见文本片段同步经 emit 转发为
// thought_emitted / token_emitted 事件，保证前端流式思考面板实时更新（字段名 token）。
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
			// 与 Generate 共用同一转发：图可能走 Stream 也可能走 Generate，两条路径都实时出帧。
			m.emitChunk(ctx, chunk)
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
