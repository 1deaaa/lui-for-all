package llm

import (
	"fmt"
	"sync"
	"testing"

	"github.com/tiktoken-go/tokenizer"
)

// wantTokens 直接用库自身的 Encode 计算期望值，独立于被测的映射逻辑。
func wantTokens(t *testing.T, text string, enc tokenizer.Encoding) int {
	t.Helper()
	c, err := tokenizer.Get(enc)
	if err != nil {
		t.Fatalf("tokenizer.Get(%q) 失败: %v", enc, err)
	}
	ids, _, err := c.Encode(text)
	if err != nil {
		t.Fatalf("Encode(%q) 失败: %v", text, err)
	}
	return len(ids)
}

// 中英文 / emoji / 代码 / 空串必须与库自身 Encode 的真实 token 数一致。
func TestExactTokenizerCountMatchesLibrary(t *testing.T) {
	old := currentTokenizer()
	et := NewExactTokenizer()
	SetTokenizer(et)
	defer SetTokenizer(old)

	cases := []struct {
		name  string
		text  string
		model string
		enc   tokenizer.Encoding
	}{
		{"空串", "", "gpt-4o", tokenizer.O200kBase},
		{"中文", "你好世界，这是一段中文文本。", "qwen-plus", tokenizer.Cl100kBase},
		{"中英混合", "Hello, world! 这是一段中英文混合 also includes ASCII words.", "gpt-4o", tokenizer.O200kBase},
		{"emoji", "🚀🔥💡 emoji 🎉 中文🙂", "gpt-4", tokenizer.Cl100kBase},
		{"代码", "func main() {\n\tfmt.Println(\"hello, 世界\")\n}\n", "gpt-4o", tokenizer.O200kBase},
		{"SQL", "SELECT * FROM users WHERE id = 1;", "claude-3-5-sonnet", tokenizer.Cl100kBase},
		{"o1 推理模型", "证明：对任意实数 x，有 x^2 >= 0。", "o1-preview", tokenizer.O200kBase},
		{"旧补全模型", "The quick brown fox jumps over the lazy dog.", "text-davinci-003", tokenizer.P50kBase},
		{"GPT-2 模型", "The quick brown fox jumps over the lazy dog.", "gpt2", tokenizer.R50kBase},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			want := wantTokens(t, c.text, c.enc)
			if got := et.Count(c.text, c.model); got != want {
				t.Fatalf("Count(%q, %q) = %d，期望 %d", c.text, c.model, got, want)
			}
			if got := EstimateTokens(c.text, c.model); got != want {
				t.Fatalf("EstimateTokens(%q, %q) = %d，期望 %d", c.text, c.model, got, want)
			}
		})
	}
}

// 代码文本与普通文本走同一套 BPE，EstimateTokensCode 不得带任何系数。
func TestEstimateTokensCodeNoCoefficient(t *testing.T) {
	old := currentTokenizer()
	SetTokenizer(NewExactTokenizer())
	defer SetTokenizer(old)

	texts := []string{
		"func main() {\n\tfmt.Println(\"hello\")\n}\n",
		"package llm\n\nimport \"fmt\"\n",
		"SELECT id, name FROM users WHERE created_at > ?;",
		"def f(x):\n    return x * 2\n",
		"const a = 1; // 中文注释 🚀",
		"",
	}
	models := []struct {
		model string
		enc   tokenizer.Encoding
	}{
		{"gpt-4o", tokenizer.O200kBase},
		{"gpt-4", tokenizer.Cl100kBase},
		{"qwen-plus", tokenizer.Cl100kBase},
	}
	for _, m := range models {
		for _, text := range texts {
			want := wantTokens(t, text, m.enc)
			if got := EstimateTokensCode(text, m.model); got != want {
				t.Fatalf("EstimateTokensCode(%q, %q) = %d，期望 %d", text, m.model, got, want)
			}
			if got := EstimateTokens(text, m.model); got != want {
				t.Fatalf("EstimateTokens(%q, %q) = %d，期望 %d", text, m.model, got, want)
			}
			if EstimateTokensCode(text, m.model) != EstimateTokens(text, m.model) {
				t.Fatalf("代码文本与普通文本分词结果必须一致：%q / %q", text, m.model)
			}
		}
	}
}

// 模型族到编码的映射必须与要求一致，且词表容量精确。
func TestEncodingMapping(t *testing.T) {
	cases := []struct {
		model string
		want  tokenizer.Encoding
		vocab int
	}{
		{"gpt-4o", tokenizer.O200kBase, vocabO200kBase},
		{"gpt-4o-2024-11-20", tokenizer.O200kBase, vocabO200kBase},
		{"chatgpt-4o-latest", tokenizer.O200kBase, vocabO200kBase},
		{"o1-preview", tokenizer.O200kBase, vocabO200kBase},
		{"o3-mini", tokenizer.O200kBase, vocabO200kBase},
		{"o4-mini", tokenizer.O200kBase, vocabO200kBase},
		{"gpt-4-turbo", tokenizer.Cl100kBase, vocabCl100kBase},
		{"gpt-3.5-turbo", tokenizer.Cl100kBase, vocabCl100kBase},
		{"text-embedding-ada-002", tokenizer.Cl100kBase, vocabCl100kBase},
		{"qwen-plus", tokenizer.Cl100kBase, vocabCl100kBase},
		{"claude-3-5-sonnet", tokenizer.Cl100kBase, vocabCl100kBase},
		{"deepseek-chat", tokenizer.Cl100kBase, vocabCl100kBase},
		{"unknown-model", tokenizer.Cl100kBase, vocabCl100kBase},
		{"text-davinci-003", tokenizer.P50kBase, vocabP50kBase},
		{"code-davinci-002", tokenizer.P50kBase, vocabP50kBase},
		{"davinci", tokenizer.R50kBase, vocabR50kBase},
		{"text-search-ada-doc-001", tokenizer.R50kBase, vocabR50kBase},
		{"gpt2", tokenizer.R50kBase, vocabR50kBase},
	}
	et := NewExactTokenizer()
	for _, c := range cases {
		if got := encodingOf(c.model); got != c.want {
			t.Errorf("encodingOf(%q) = %q，期望 %q", c.model, got, c.want)
		}
		if got := EncodingOf(c.model); got != string(c.want) {
			t.Errorf("EncodingOf(%q) = %q，期望 %q", c.model, got, c.want)
		}
		if got := et.VocabSize(c.model); got != c.vocab {
			t.Errorf("VocabSize(%q) = %d，期望 %d", c.model, got, c.vocab)
		}
	}
}

// FamilyOf 由模型元数据表驱动，行为与既有规则一致。
func TestFamilyOfFromMetadataTable(t *testing.T) {
	cases := []struct {
		model string
		want  ModelFamily
	}{
		{"gpt-4o", FamilyOpenAI},
		{"o1-preview", FamilyOpenAI},
		{"openai-custom", FamilyOpenAI},
		{"claude-3-5-sonnet", FamilyClaude},
		{"grok-2", FamilyGrok},
		{"qwen-plus", FamilyQwen},
		{"kimi", FamilyKimi},
		{"glm-4", FamilyGLM},
		{"deepseek-chat", FamilyDeepSeek},
		{"gemini-1.5-pro", FamilyGemini},
		{"gemma-2", FamilyGemma},
		{"minimax", FamilyMiniMax},
		{"mimo-vl", FamilyMimo},
		{"totally-unknown", FamilyUnknown},
	}
	for _, c := range cases {
		if got := FamilyOf(c.model); got != c.want {
			t.Errorf("FamilyOf(%q) = %q，期望 %q", c.model, got, c.want)
		}
	}
}

// Warmup 前后 IsWarmupDone 必须如实变化，且返回实际就绪的编码数量。
func TestWarmupState(t *testing.T) {
	et := NewExactTokenizer()
	if et.IsWarmupDone() {
		t.Fatal("新建分词器未预热，IsWarmupDone 应为 false")
	}
	if n := et.ReadyCount(); n != 0 {
		t.Fatalf("未预热时 ReadyCount 应为 0，得到 %d", n)
	}

	// 覆盖 4 个不同编码：o200k / cl100k / p50k / r50k。
	models := []string{"gpt-4o", "o3-mini", "gpt-4", "qwen-plus", "text-davinci-003", "davinci"}
	got := et.Warmup(models)
	if got != 4 {
		t.Fatalf("Warmup 实际就绪编码数应为 4，得到 %d", got)
	}
	if !et.IsWarmupDone() {
		t.Fatal("Warmup 成功后 IsWarmupDone 应为 true")
	}
	if n := et.ReadyCount(); n != got {
		t.Fatalf("ReadyCount = %d，期望 %d", n, got)
	}
	// 重复预热应幂等，已缓存的编码仍计入就绪数量。
	if n := et.Warmup(models); n != 4 {
		t.Fatalf("重复 Warmup 就绪数应为 4，得到 %d", n)
	}
}

// 包级 IsWarmupDone 在注入未预热的精确分词器后应返回 false，预热后返回 true。
func TestPackageLevelWarmupDone(t *testing.T) {
	old := currentTokenizer()
	defer SetTokenizer(old)
	SetTokenizer(NewExactTokenizer())

	if IsWarmupDone() {
		t.Fatal("注入未预热的精确分词器后，包级 IsWarmupDone 应为 false")
	}
	if n := WarmupTokenizers([]string{"gpt-4o", "gpt-4"}); n != 2 {
		t.Fatalf("WarmupTokenizers 就绪数应为 2，得到 %d", n)
	}
	if !IsWarmupDone() {
		t.Fatal("WarmupTokenizers 成功后包级 IsWarmupDone 应为 true")
	}
}

// 缓存命中：相同文本重复计数应命中缓存，且结果与库 Encode 一致。
func TestCountCacheHit(t *testing.T) {
	et := NewExactTokenizer()
	text := "缓存命中验证：cache hit 🚀 中文 mixed ASCII"
	model := "gpt-4o"
	want := wantTokens(t, text, tokenizer.O200kBase)

	first := et.Count(text, model)
	if first != want {
		t.Fatalf("首次 Count = %d，期望 %d", first, want)
	}
	hitsBefore := et.cacheHits.Load()
	missBefore := et.cacheMisses.Load()

	second := et.Count(text, model)
	if second != want || second != first {
		t.Fatalf("命中缓存后 Count = %d，期望 %d", second, want)
	}
	if got := et.cacheHits.Load(); got != hitsBefore+1 {
		t.Fatalf("缓存命中次数应增加 1，得到 hits %d -> %d", hitsBefore, got)
	}
	if got := et.cacheMisses.Load(); got != missBefore {
		t.Fatalf("命中不应增加 miss 次数，得到 %d -> %d", missBefore, got)
	}

	// 不同编码必须落在不同的缓存槽位。
	if got := et.Count(text, "gpt-4"); got != wantTokens(t, text, tokenizer.Cl100kBase) {
		t.Fatalf("cl100k_base 计数 = %d，期望与库 Encode 一致", got)
	}
}

// 缓存容量必须有界。
func TestCacheBounded(t *testing.T) {
	et := NewExactTokenizer()
	for i := 0; i < tokenCacheLimit+128; i++ {
		_ = et.Count(fmt.Sprintf("文本-%d-abc中文", i), "gpt-4")
	}
	et.cacheMu.RLock()
	n := len(et.cache)
	et.cacheMu.RUnlock()
	if n > tokenCacheLimit {
		t.Fatalf("缓存条目 %d 超过上限 %d", n, tokenCacheLimit)
	}
}

// SetTokenizer 保留为测试替身的注入点，且不强制替身实现预热状态上报。
type stubTokenizer struct{ n int }

func (s stubTokenizer) Count(text, model string) int { return s.n }
func (s stubTokenizer) VocabSize(model string) int   { return 42 }
func (s stubTokenizer) Warmup(models []string) int   { return len(models) }

func TestSetTokenizerStub(t *testing.T) {
	old := currentTokenizer()
	defer SetTokenizer(old)
	SetTokenizer(stubTokenizer{n: 7})

	if got := EstimateTokens("任意文本", "gpt-4o"); got != 7 {
		t.Fatalf("注入替身后 EstimateTokens = %d，期望 7", got)
	}
	if got := EstimateTokensCode("任意文本", "gpt-4o"); got != 7 {
		t.Fatalf("注入替身后 EstimateTokensCode = %d，期望 7", got)
	}
	if n := WarmupTokenizers([]string{"gpt-4o", "gpt-4"}); n != 2 {
		t.Fatalf("注入替身后 WarmupTokenizers = %d，期望 2", n)
	}
	if !IsWarmupDone() {
		t.Fatal("未实现预热状态上报的自定义分词器应视为始终就绪")
	}
}

// ExactTokenizer 的计数、预热、词表查询在并发下必须无数据竞争。
func TestConcurrentCountAndWarmup(t *testing.T) {
	et := NewExactTokenizer()
	models := []string{"gpt-4o", "gpt-4", "qwen-plus", "o3-mini", "text-davinci-003", "davinci", "gpt-3.5-turbo"}
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			m := models[i%len(models)]
			text := fmt.Sprintf("并发文本 %d 🚀 func main() { return %d } 中文", i, i)
			_ = et.Count(text, m)
			_ = et.VocabSize(m)
			_ = et.IsWarmupDone()
			_ = et.ReadyCount()
			if i%5 == 0 {
				_ = et.Warmup(models)
			}
		}(i)
	}
	wg.Wait()

	// 并发结束后计数仍与库 Encode 一致。
	text := "并发结束后的校验文本 ✅"
	if got, want := et.Count(text, "gpt-4o"), wantTokens(t, text, tokenizer.O200kBase); got != want {
		t.Fatalf("并发后 Count = %d，期望 %d", got, want)
	}
}

// 包级注入与包级计数并发时同样无数据竞争。
func TestPackageLevelConcurrentSetAndCount(t *testing.T) {
	old := currentTokenizer()
	defer SetTokenizer(old)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			SetTokenizer(NewExactTokenizer())
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			_ = EstimateTokens("并发计数文本", "gpt-4o")
			_ = EstimateTokensCode("func main(){}", "gpt-4")
			_ = IsWarmupDone()
			_ = WarmupTokenizers([]string{"gpt-4o", "gpt-4"})
		}
	}()
	wg.Wait()
}
