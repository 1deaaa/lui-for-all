package llm_test

import (
	"testing"

	"lui-for-all/backend/internal/llm"
)

// Go 1.24 testing.B.Loop（1.26 起不再阻止内联）：所有基准统一用新写法。
func BenchmarkRepairJSON(b *testing.B) {
	raw := "```json\n{\"a\":1,\"b\":[1,2,3]}\n```"
	for b.Loop() {
		_ = llm.RepairJSON(raw)
	}
}

func BenchmarkEstimateTokens(b *testing.B) {
	text := "这是一段中英文混合文本，用于估算 token 数量；also includes some ASCII words and code: func main() {}."
	for b.Loop() {
		_ = llm.EstimateTokens(text, "qwen-plus")
	}
}

func BenchmarkNormalizeUsage(b *testing.B) {
	payload := map[string]any{
		"input_tokens": 100, "output_tokens": 20,
		"input_tokens_details": map[string]any{"cached_tokens": 30},
	}
	for b.Loop() {
		_ = llm.NormalizeUsagePayload(payload)
	}
}
