package llm

import (
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tiktoken-go/tokenizer"
)

// ---------------------------------------------------------------- 编码元数据

// encodingRule 是模型名前缀到 BPE 编码的映射规则。
type encodingRule struct {
	prefix   string
	encoding tokenizer.Encoding
}

// encodingRules 按顺序首条命中生效，更具体的前缀必须排在更宽泛的前缀之前。
// 规则依据 github.com/tiktoken-go/tokenizer v0.10.0 的 ForModel 与
// modelPrefixToEncoding 整理；表外模型统一使用 cl100k_base。
var encodingRules = []encodingRule{
	// o200k_base：GPT-4o、o1/o3/o4 推理系列、GPT-4.1 / GPT-5、ChatGPT-4o。
	{"chatgpt-4o", tokenizer.O200kBase},
	{"gpt-4o", tokenizer.O200kBase},
	{"gpt-4.1", tokenizer.O200kBase},
	{"gpt-5", tokenizer.O200kBase},
	{"o1", tokenizer.O200kBase},
	{"o3", tokenizer.O200kBase},
	{"o4", tokenizer.O200kBase},
	// cl100k_base：GPT-4 / GPT-3.5 全系及其微调版本。
	{"gpt-4", tokenizer.Cl100kBase},
	{"gpt-3.5", tokenizer.Cl100kBase},
	{"gpt-35", tokenizer.Cl100kBase},
	{"ft:gpt-4", tokenizer.Cl100kBase},
	{"ft:gpt-3.5", tokenizer.Cl100kBase},
	{"text-embedding-ada-002", tokenizer.Cl100kBase},
	// p50k_base：旧版补全与代码模型。
	{"text-davinci-003", tokenizer.P50kBase},
	{"text-davinci-002", tokenizer.P50kBase},
	{"code-davinci-002", tokenizer.P50kBase},
	{"code-davinci-001", tokenizer.P50kBase},
	{"code-cushman-002", tokenizer.P50kBase},
	{"code-cushman-001", tokenizer.P50kBase},
	{"davinci-codex", tokenizer.P50kBase},
	{"cushman-codex", tokenizer.P50kBase},
	// r50k_base：GPT-2、初代 GPT-3 及检索 / 相似度模型。
	{"text-davinci-001", tokenizer.R50kBase},
	{"text-curie-001", tokenizer.R50kBase},
	{"text-babbage-001", tokenizer.R50kBase},
	{"text-ada-001", tokenizer.R50kBase},
	{"text-search-", tokenizer.R50kBase},
	{"text-similarity-", tokenizer.R50kBase},
	{"code-search-", tokenizer.R50kBase},
	{"davinci", tokenizer.R50kBase},
	{"curie", tokenizer.R50kBase},
	{"babbage", tokenizer.R50kBase},
	{"ada", tokenizer.R50kBase},
	{"gpt2", tokenizer.R50kBase},
}

// encodingOf 按模型名查出应使用的 BPE 编码；表外模型默认为 cl100k_base。
func encodingOf(model string) tokenizer.Encoding {
	m := strings.ToLower(strings.TrimSpace(model))
	for _, rule := range encodingRules {
		if strings.HasPrefix(m, rule.prefix) {
			return rule.encoding
		}
	}
	return tokenizer.Cl100kBase
}

// EncodingOf 返回模型名对应的 BPE 编码名称（例如 "o200k_base"），
// 供调用方核对模型族与编码的映射。
func EncodingOf(model string) string { return string(encodingOf(model)) }

// 各编码的精确词表容量 n_vocab（最大 token id + 1）。
// 来源：OpenAI tiktoken 官方 encoding 定义（tiktoken_ext/openai_public.py），
// 并与 github.com/tiktoken-go/tokenizer v0.10.0 的 codec/*_base.go 逐一核对：
//
//	cl100k_base → specialTokens 最大 id 100276、内嵌词表最大 rank 100255 → 100277
//	o200k_base  → specialTokens 最大 id 200018、内嵌词表最大 rank 199997 → 200019
//	p50k_base   → 内嵌词表最大 rank 50280                              →  50281
//	r50k_base   → specialTokens 最大 id 50256、内嵌词表最大 rank 50255  →  50257
//
// 库的 Codec 接口未暴露词表大小，因此以该编码的精确常量返回。
const (
	vocabO200kBase  = 200019
	vocabCl100kBase = 100277
	vocabP50kBase   = 50281
	vocabR50kBase   = 50257
)

// vocabSizeOf 返回编码对应的精确词表容量。
func vocabSizeOf(enc tokenizer.Encoding) int {
	switch enc {
	case tokenizer.O200kBase:
		return vocabO200kBase
	case tokenizer.P50kBase:
		return vocabP50kBase
	case tokenizer.R50kBase:
		return vocabR50kBase
	default:
		return vocabCl100kBase
	}
}

// ---------------------------------------------------------------- 精确分词器

const (
	tokenCacheLimit = 4096
	tokenCacheTTL   = 5 * time.Minute
)

// cacheEntry 是一条 token 计数缓存，expireAt 用于过期清理。
type cacheEntry struct {
	count    int
	expireAt time.Time
}

// ExactTokenizer 是基于 github.com/tiktoken-go/tokenizer 内嵌 BPE 词表的精确分词器。
// 词表在构建期编译进二进制，运行期无需联网或外部数据文件。
type ExactTokenizer struct {
	codecMu sync.RWMutex
	codecs  map[tokenizer.Encoding]tokenizer.Codec

	cacheMu sync.RWMutex
	cache   map[string]cacheEntry

	warmed      atomic.Bool
	ready       atomic.Int32
	cacheHits   atomic.Int64
	cacheMisses atomic.Int64
}

// NewExactTokenizer 构造一个尚未预热的精确分词器。
func NewExactTokenizer() *ExactTokenizer {
	return &ExactTokenizer{
		codecs: make(map[tokenizer.Encoding]tokenizer.Codec),
		cache:  make(map[string]cacheEntry),
	}
}

// codec 返回该编码已缓存的 Codec；未加载时通过 tokenizer.Get 加载并写入缓存。
func (e *ExactTokenizer) codec(enc tokenizer.Encoding) (tokenizer.Codec, error) {
	e.codecMu.RLock()
	c, ok := e.codecs[enc]
	e.codecMu.RUnlock()
	if ok {
		return c, nil
	}

	c, err := tokenizer.Get(enc)
	if err != nil {
		return nil, err
	}

	e.codecMu.Lock()
	if existing, ok := e.codecs[enc]; ok {
		e.codecMu.Unlock()
		return existing, nil
	}
	e.codecs[enc] = c
	e.codecMu.Unlock()
	return c, nil
}

// cacheKey 以编码名与文本拼出缓存键，不同编码的结果互不混淆。
func cacheKey(enc tokenizer.Encoding, text string) string {
	return string(enc) + "\x00" + text
}

// Count 返回文本在模型对应 BPE 编码下的真实 token 数。
func (e *ExactTokenizer) Count(text, model string) int {
	if text == "" {
		return 0
	}
	enc := encodingOf(model)
	now := time.Now()
	key := cacheKey(enc, text)

	e.cacheMu.RLock()
	ent, hit := e.cache[key]
	e.cacheMu.RUnlock()
	if hit && now.Before(ent.expireAt) {
		e.cacheHits.Add(1)
		return ent.count
	}
	e.cacheMisses.Add(1)

	c, err := e.codec(enc)
	if err != nil {
		// 映射表内的编码均由库内嵌支持；库若返回错误则改用默认编码，
		// 并同步换成默认编码的缓存键，避免写错缓存槽位。
		c, err = e.codec(tokenizer.Cl100kBase)
		if err != nil {
			return 0
		}
		key = cacheKey(tokenizer.Cl100kBase, text)
	}
	ids, _, err := c.Encode(text)
	if err != nil {
		// 库在默认 ErrorModeNone 下仅可能因正则匹配异常返回错误，
		// 此时返回已成功编码出的 token 数，且不写入缓存。
		return len(ids)
	}
	n := len(ids)
	e.store(key, n, now)
	return n
}

// store 写入计数缓存；达到上限时先清过期项，仍满则重建缓存，保证内存有界。
func (e *ExactTokenizer) store(key string, n int, now time.Time) {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	if len(e.cache) >= tokenCacheLimit {
		for k, v := range e.cache {
			if !now.Before(v.expireAt) {
				delete(e.cache, k)
			}
		}
		if len(e.cache) >= tokenCacheLimit {
			clear(e.cache)
		}
	}
	e.cache[key] = cacheEntry{count: n, expireAt: now.Add(tokenCacheTTL)}
}

// VocabSize 返回模型所用 BPE 编码的精确词表容量。
func (e *ExactTokenizer) VocabSize(model string) int {
	return vocabSizeOf(encodingOf(model))
}

// Warmup 预加载给定模型涉及的 BPE 编码并缓存 Codec，返回实际就绪的编码数量。
func (e *ExactTokenizer) Warmup(models []string) int {
	encs := make(map[tokenizer.Encoding]struct{}, len(models)+1)
	for _, m := range models {
		encs[encodingOf(m)] = struct{}{}
	}
	if len(encs) == 0 {
		encs[tokenizer.Cl100kBase] = struct{}{}
	}

	ready := 0
	for enc := range encs {
		if _, err := e.codec(enc); err == nil {
			ready++
		}
	}
	if ready > 0 {
		e.ready.Store(int32(ready))
		e.warmed.Store(true)
	}
	return ready
}

// IsWarmupDone 报告是否已完成预热；未预热时返回 false。
func (e *ExactTokenizer) IsWarmupDone() bool { return e.warmed.Load() }

// ReadyCount 返回最近一次 Warmup 实际就绪的编码数量。
func (e *ExactTokenizer) ReadyCount() int { return int(e.ready.Load()) }
