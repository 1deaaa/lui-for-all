package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/llm"
)

// Summarize 用 LLM 生成面向终端用户的结果总结；不可用时降级为规则摘要。
// 提示词强约束「只陈述已真实发生的事实」，且注入语言要求。
func Summarize(ctx context.Context, client *llm.Client, base llm.ChatRequest, userMessage, language string, artifacts []contract.ExecutionArtifact, collected []map[string]any) (string, error) {
	facts := BuildFactsText(artifacts, collected)
	rule := RuleSummary(userMessage, artifacts, collected)
	if client == nil || base.BaseURL == "" {
		return rule, nil
	}
	prompt := strings.ReplaceAll(llm.SummaryPrompt, "{response_language}", languageOrDefault(language))
	req := base
	req.Messages = []llm.Message{
		{Role: "system", Content: prompt},
		{Role: "user", Content: fmt.Sprintf("用户问题：%s\n\n已真实发生的执行结果：\n%s\n\n请用 %s 回答。", userMessage, facts, languageOrDefault(language))},
	}
	req.Stream = false
	res, err := client.Chat(ctx, req)
	if err != nil || strings.TrimSpace(res.Content) == "" {
		return rule, nil
	}
	return strings.TrimSpace(res.Content), nil
}

func languageOrDefault(s string) string {
	if strings.TrimSpace(s) == "" {
		return "简体中文"
	}
	return s
}

// BuildFactsText 把执行产物压缩成可注入 LLM 的事实文本（已脱敏）。
func BuildFactsText(artifacts []contract.ExecutionArtifact, collected []map[string]any) string {
	var b strings.Builder
	if len(artifacts) == 0 && len(collected) == 0 {
		return "（没有调用任何外部接口）"
	}
	for _, a := range artifacts {
		status := "成功"
		if a.FailureKind != "" {
			status = "失败(" + string(a.FailureKind) + ")"
		}
		fmt.Fprintf(&b, "- %s HTTP %d %s，耗时 %dms\n", a.RouteID, a.HTTPStatus, status, a.DurationMs)
		if a.Response != nil {
			raw, _ := contract.Marshal(a.Response)
			if len(raw) > 1200 {
				raw = append(raw[:1200], []byte("...(截断)")...)
			}
			fmt.Fprintf(&b, "  响应：%s\n", raw)
		}
	}
	for _, item := range collected {
		raw, _ := contract.Marshal(item)
		if len(raw) > 800 {
			raw = append(raw[:800], []byte("...(截断)")...)
		}
		fmt.Fprintf(&b, "- 流式采集：%s\n", raw)
	}
	return b.String()
}

// RuleSummary 是无 LLM 时的确定性降级摘要，绝不含未发生的动作。
func RuleSummary(userMessage string, artifacts []contract.ExecutionArtifact, collected []map[string]any) string {
	if len(artifacts) == 0 && len(collected) == 0 {
		return "已完成。本次没有调用任何外部接口。"
	}
	success, failed := 0, 0
	for _, a := range artifacts {
		if a.FailureKind == "" {
			success++
		} else {
			failed++
		}
	}
	return fmt.Sprintf("针对「%s」，共执行 %d 次接口调用（成功 %d，失败 %d），并采集 %d 组流式结果。详情见下方结构化展示。",
		strings.TrimSpace(userMessage), len(artifacts), success, failed, len(collected))
}

// GenerateUIBlocks 由真实执行结果生成白名单内的 UI Block。
// 所有输出块都先经 contract.ValidateUIBlock 校验，非法块直接丢弃（不会输出任意 HTML）。
func GenerateUIBlocks(summary string, artifacts []contract.ExecutionArtifact, pending []PendingWrite, now time.Time) []contract.UIBlock {
	out := make([]contract.UIBlock, 0, 6)
	add := func(b contract.UIBlock) {
		if err := contract.ValidateUIBlock(b); err == nil {
			out = append(out, b)
		}
	}
	add(contract.UIBlock{
		ID: "summary_text", Type: contract.BlockText, Title: "结果说明",
		Props: map[string]any{"format": "markdown"},
		Data:  map[string]any{"content": summary},
	})
	success, failed := 0, 0
	for _, a := range artifacts {
		if a.FailureKind == "" {
			success++
		} else {
			failed++
		}
	}
	add(contract.UIBlock{
		ID: "exec_metrics", Type: contract.BlockMetric, Title: "执行概览",
		Props: map[string]any{},
		Data: map[string]any{"metrics": []any{
			map[string]any{"label": "接口调用", "value": len(artifacts)},
			map[string]any{"label": "成功", "value": success},
			map[string]any{"label": "失败", "value": failed},
		}},
	})
	if len(artifacts) > 0 {
		rows := make([]any, 0, len(artifacts))
		for _, a := range artifacts {
			rows = append(rows, map[string]any{
				"route_id": a.RouteID, "status": a.HTTPStatus,
				"failure_kind": string(a.FailureKind), "duration_ms": a.DurationMs,
			})
		}
		columns := []any{
			map[string]any{"key": "route_id", "label": "接口"},
			map[string]any{"key": "status", "label": "HTTP 状态"},
			map[string]any{"key": "failure_kind", "label": "失败类型"},
			map[string]any{"key": "duration_ms", "label": "耗时(ms)"},
		}
		add(contract.UIBlock{
			ID: "exec_table", Type: contract.BlockTable, Title: "调用明细",
			Props: map[string]any{},
			Data: map[string]any{
				"columns":   columns,
				"rows":      rows,
				"total":     len(rows),
				"page":      1,
				"page_size": 10,
			},
		})
		events := make([]any, 0, len(artifacts))
		for _, a := range artifacts {
			status := "completed"
			if a.FailureKind != "" {
				status = "failed"
			}
			events = append(events, map[string]any{
				"timestamp":   a.CreatedAt.Format(time.RFC3339),
				"title":       a.RouteID,
				"description": fmt.Sprintf("HTTP %d，耗时 %dms", a.HTTPStatus, a.DurationMs),
				"status":      status,
			})
		}
		add(contract.UIBlock{
			ID: "exec_timeline", Type: contract.BlockTimeline, Title: "执行时间线",
			Props: map[string]any{}, Data: map[string]any{"events": events},
		})
	}
	if len(pending) > 0 {
		items := make([]any, 0, len(pending))
		for _, p := range pending {
			items = append(items, map[string]any{
				"write_id": p.WriteID, "route_id": p.RouteID,
				"method": p.Method, "path": p.Path, "safety_level": p.SafetyLevel,
				"parameters": p.Parameters, "reasoning": p.Reasoning,
			})
		}
		add(contract.UIBlock{
			ID: "approval_confirm", Type: contract.BlockConfirm, Title: "等待审批",
			Props: map[string]any{"message": "以下写操作需要人工确认"},
			Data:  map[string]any{"items": items, "description": "以下写操作需要人工确认"},
		})
	}
	// 受控 A2UI：只使用 6 类白名单组件，属性也必须在白名单内。
	add(contract.UIBlock{
		ID: "a2ui_summary", Type: contract.BlockA2UI, Title: "结构化摘要",
		Props: map[string]any{"version": "0.1", "surface_id": "main"},
		Components: []contract.A2UIComponent{
			{ID: "c1", Type: "heading", Props: map[string]any{"text": "执行结果", "level": 2}},
			{ID: "c2", Type: "text", Props: map[string]any{"text": truncate(summary, 300)}},
			{ID: "c3", Type: "metric", Props: map[string]any{"label": "调用次数", "value": len(artifacts)}},
			{ID: "c4", Type: "status", Props: map[string]any{"status": statusOf(failed > 0), "label": "执行状态"}},
		},
		Data: map[string]any{"generated_at": now.Format(time.RFC3339)},
	})
	return out
}

func statusOf(failed bool) string {
	if failed {
		return "warning"
	}
	return "ok"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
