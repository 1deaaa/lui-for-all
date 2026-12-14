package llm

// NormalizedUsage 归一化各家 OpenAI 兼容上游的 usage 字段。
// 与 Python 版 usage_compat.NormalizedUsage 一一对应。
type NormalizedUsage struct {
	PromptTokens          int64  `json:"prompt_tokens"`
	CompletionTokens      int64  `json:"completion_tokens"`
	TotalTokens           int64  `json:"total_tokens"`
	CachedPromptTokens    int64  `json:"cached_prompt_tokens"`
	CacheMissPromptTokens int64  `json:"cache_miss_prompt_tokens"`
	UsageSource           string `json:"usage_source"`
	CacheSource           string `json:"cache_source"`
}

// CacheHitRate 返回缓存命中率（0~1）。
func (u NormalizedUsage) CacheHitRate() float64 {
	if u.PromptTokens <= 0 {
		return 0
	}
	return float64(u.CachedPromptTokens) / float64(u.PromptTokens)
}

// ToMap 生成可写审计/事件的键值。
func (u NormalizedUsage) ToMap() map[string]any {
	return map[string]any{
		"prompt_tokens":            u.PromptTokens,
		"completion_tokens":        u.CompletionTokens,
		"total_tokens":             u.TotalTokens,
		"cached_prompt_tokens":     u.CachedPromptTokens,
		"cache_miss_prompt_tokens": u.CacheMissPromptTokens,
		"usage_source":             u.UsageSource,
		"cache_source":             u.CacheSource,
		"cache_hit_rate":           u.CacheHitRate(),
	}
}

// UsageRecord 是一次 LLM 调用的计量结果，由上层转成持久化用量日志。
type UsageRecord struct {
	UserID           string
	Model            string
	UsageKey         string
	AgentName        string
	ContextKey       string
	QuotaScope       string
	PromptTokens     int64
	CompletionTokens int64
	TotalTokens      int64
	CachedTokens     int64
	CacheMissTokens  int64
	Source           string
	CacheSource      string
	Success          bool
	LatencyMS        int64
	ParseError       string
}

var promptTokenKeys = []string{
	"prompt_tokens", "input_tokens", "promptTokens", "inputTokens",
	"prompt_token_count", "input_token_count",
}
var completionTokenKeys = []string{
	"completion_tokens", "output_tokens", "completionTokens", "outputTokens",
	"completion_token_count", "output_token_count", "generated_tokens",
}
var totalTokenKeys = []string{"total_tokens", "totalTokens", "total_token_count"}
var cachedTokenKeys = []string{
	"prompt_cache_hit_tokens", "cache_read_input_tokens", "cached_tokens",
	"cache_creation_input_tokens", "promptCacheHitTokens", "cachedTokens",
}

// NormalizeUsagePayload 从任意上游 usage 结构中提取并归一化 token 计数。
func NormalizeUsagePayload(v any) NormalizedUsage {
	m, ok := asStringMap(v)
	if !ok {
		return NormalizedUsage{UsageSource: "estimated"}
	}
	u := NormalizedUsage{UsageSource: "upstream"}
	u.PromptTokens = firstInt64(m, promptTokenKeys...)
	u.CompletionTokens = firstInt64(m, completionTokenKeys...)
	u.TotalTokens = firstInt64(m, totalTokenKeys...)
	if u.TotalTokens == 0 {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	// 兼容嵌套：prompt_tokens_details.cached_tokens
	if nested, ok := asStringMap(m["prompt_tokens_details"]); ok {
		u.CachedPromptTokens = firstInt64(nested, "cached_tokens", "cache_read_tokens", "audio_tokens")
		if u.CachedPromptTokens > 0 {
			u.CacheSource = "prompt_tokens_details"
		}
	}
	if u.CachedPromptTokens == 0 {
		if nested, ok := asStringMap(m["input_tokens_details"]); ok {
			u.CachedPromptTokens = firstInt64(nested, "cached_tokens", "cache_read_tokens")
			if u.CachedPromptTokens > 0 {
				u.CacheSource = "input_tokens_details"
			}
		}
	}
	if u.CachedPromptTokens == 0 {
		u.CachedPromptTokens = firstInt64(m, cachedTokenKeys...)
		if u.CachedPromptTokens > 0 {
			u.CacheSource = "top_level"
		}
	}
	if u.CacheSource == "" && u.CachedPromptTokens == 0 {
		u.CacheSource = ""
	}
	if u.PromptTokens > 0 && u.CachedPromptTokens > 0 {
		u.CacheMissPromptTokens = max(u.PromptTokens-u.CachedPromptTokens, 0)
	}
	if u.PromptTokens == 0 && u.CompletionTokens == 0 {
		u.UsageSource = "estimated"
	}
	return u
}

// MergeUsage 在流式尾部拿到真实 usage 时，用它替换估算值；部分字段缺失时做混合。
func MergeUsage(estimated, upstream NormalizedUsage) NormalizedUsage {
	if upstream.UsageSource != "upstream" {
		return estimated
	}
	merged := upstream
	if merged.PromptTokens == 0 {
		merged.PromptTokens = estimated.PromptTokens
		merged.UsageSource = "mixed"
	}
	if merged.CompletionTokens == 0 {
		merged.CompletionTokens = estimated.CompletionTokens
		merged.UsageSource = "mixed"
	}
	if merged.TotalTokens == 0 {
		merged.TotalTokens = merged.PromptTokens + merged.CompletionTokens
	}
	if merged.CachedPromptTokens == 0 && estimated.CachedPromptTokens > 0 {
		merged.CachedPromptTokens = estimated.CachedPromptTokens
		merged.CacheSource = estimated.CacheSource
	}
	return merged
}

func asStringMap(v any) (map[string]any, bool) {
	switch x := v.(type) {
	case map[string]any:
		return x, true
	case map[string]string:
		out := make(map[string]any, len(x))
		for k, s := range x {
			out[k] = s
		}
		return out, true
	default:
		return nil, false
	}
}

func firstInt64(m map[string]any, keys ...string) int64 {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if n := int64Of(v); n > 0 {
				return n
			}
		}
	}
	return 0
}

func int64Of(v any) int64 {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case int64:
		return x
	case float64:
		return int64(x)
	case float32:
		return int64(x)
	case string:
		var n int64
		for _, r := range x {
			if r < '0' || r > '9' {
				return 0
			}
			n = n*10 + int64(r-'0')
		}
		return n
	default:
		return 0
	}
}
