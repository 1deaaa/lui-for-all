package matchbox

import (
	jsonv1 "encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

func jsonv1Marshal(v any) (string, error) {
	b, err := jsonv1.Marshal(v)
	return string(b), err
}

func jsonv1Unmarshal(s string, out any) error {
	return jsonv1.Unmarshal([]byte(s), out)
}

// ConfigSeed 是 matchbox_cfg.yaml 解析出的平台定义（尚未落库、未分配 ID）。
type ConfigSeed struct {
	Name        string
	BaseURL     string
	RechargeURL string
	APIKey      string // 已废弃字段，解析时保留但运行时忽略（与 config.py 一致）
	Models      []ModelSeed
}

// ModelSeed 是一个模型条目。
type ModelSeed struct {
	DisplayName string
	Model       Model
}

// ParseConfigYAML 兼容原版两种写法：模型值为字符串（= model_name）或 dict。
func ParseConfigYAML(data string) ([]ConfigSeed, error) {
	var raw map[string]any
	if err := yaml.Unmarshal([]byte(data), &raw); err != nil {
		return nil, fmt.Errorf("解析 matchbox_cfg.yaml 失败: %w", err)
	}
	names := sortedKeys(raw)
	out := make([]ConfigSeed, 0, len(names))
	for _, name := range names {
		node, ok := raw[name].(map[string]any)
		if !ok {
			continue
		}
		seed := ConfigSeed{
			Name:        name,
			BaseURL:     strOf(node["base_url"]),
			RechargeURL: strOf(node["recharge_url"]),
			APIKey:      strOf(node["api_key"]), // 已废弃，仅解析不落库
		}
		if seed.BaseURL == "" {
			continue
		}
		if models, ok := node["models"].(map[string]any); ok {
			for _, display := range sortedKeys(models) {
				ms, err := parseModelSeed(display, models[display])
				if err != nil {
					return nil, fmt.Errorf("平台 %q 的模型 %q: %w", name, display, err)
				}
				seed.Models = append(seed.Models, ms)
			}
		}
		out = append(out, seed)
	}
	return out, nil
}

func parseModelSeed(display string, v any) (ModelSeed, error) {
	m := Model{
		DisplayName:      display,
		MaxContextTokens: DefaultMaxContextTokens,
		MaxOutputTokens:  DefaultMaxOutputTokens,
		InputModalities:  []string{string(ModalityText)},
		OutputModalities: []string{string(ModalityText)},
	}
	switch x := v.(type) {
	case string:
		m.ModelName = x
	case map[string]any:
		m.ModelName = strOf(x["model_name"])
		if m.ModelName == "" {
			m.ModelName = display
		}
		if t, ok := x["temperature"]; ok && t != nil {
			if f := floatOf(t); f != nil {
				m.Temperature = f // Go 1.26 new(expr) 不适用于这里，保留指针语义
			}
		}
		if v := intOf(x["max_context_tokens"]); v > 0 {
			m.MaxContextTokens = v
		}
		if v := intOf(x["max_output_tokens"]); v > 0 {
			m.MaxOutputTokens = v
		}
		m.IsEmbedding = boolOf(x["is_embedding"])
		m.InputModalities = modalitiesOf(x["input_modalities"], m.InputModalities)
		m.OutputModalities = modalitiesOf(x["output_modalities"], m.OutputModalities)
		if m.IsEmbedding {
			m.OutputModalities = []string{string(ModalityEmbedding)}
		}
		m.ExtraBody = extraBodyOf(x["extra_body"])
		m.InputPricePerMillion = floatVal(x["sys_credit_input_price_per_million"])
		m.CachedInputPricePerMillion = floatVal(x["sys_credit_cached_input_price_per_million"])
		m.OutputPricePerMillion = floatVal(x["sys_credit_output_price_per_million"])
	default:
		return ModelSeed{}, fmt.Errorf("模型条目类型不支持 %T", v)
	}
	if m.ModelName == "" {
		return ModelSeed{}, fmt.Errorf("model_name 为空")
	}
	return ModelSeed{DisplayName: display, Model: m}, nil
}

// ParseKeyYAML 解析 matchbox_key.yaml：键是 base_url，值可为字符串或 {api_key: ...}。
func ParseKeyYAML(data string) (map[string]string, error) {
	out := map[string]string{}
	if strings.TrimSpace(data) == "" {
		return out, nil
	}
	var raw map[string]any
	if err := yaml.Unmarshal([]byte(data), &raw); err != nil {
		return nil, fmt.Errorf("解析 matchbox_key.yaml 失败: %w", err)
	}
	for baseURL, v := range raw {
		switch x := v.(type) {
		case string:
			out[baseURL] = x
		case map[string]any:
			if k := strOf(x["api_key"]); k != "" {
				out[baseURL] = k
			}
		case nil:
		default:
			// 数字等异常值忽略，避免把脏数据当密钥
		}
	}
	return out, nil
}

// ExportConfigYAML 生成可被 Python 版直接读取的 matchbox_cfg.yaml。
func ExportConfigYAML(s Snapshot) string {
	platforms := make([]Platform, 0, len(s.Platforms))
	for _, p := range s.Platforms {
		if !p.Disabled {
			platforms = append(platforms, p)
		}
	}
	sort.SliceStable(platforms, func(i, j int) bool {
		if platforms[i].SortOrder != platforms[j].SortOrder {
			return platforms[i].SortOrder < platforms[j].SortOrder
		}
		return platforms[i].ID < platforms[j].ID
	})
	var b strings.Builder
	b.WriteString("# 由 Go 版 matchbox 导出；可被 Python 版 matchbox_cfg.yaml 直接读取。\n")
	for _, p := range platforms {
		fmt.Fprintf(&b, "%s:\n", yamlQuote(p.Name))
		fmt.Fprintf(&b, "  base_url: %s\n", yamlQuote(p.BaseURL))
		if p.RechargeURL != "" {
			fmt.Fprintf(&b, "  recharge_url: %s\n", yamlQuote(p.RechargeURL))
		}
		b.WriteString("  models:\n")
		models := make([]Model, 0)
		for _, m := range s.Models {
			if m.PlatformID == p.ID && !m.Disabled {
				models = append(models, m)
			}
		}
		sort.SliceStable(models, func(i, j int) bool {
			if models[i].SortOrder != models[j].SortOrder {
				return models[i].SortOrder < models[j].SortOrder
			}
			return models[i].ID < models[j].ID
		})
		for _, m := range models {
			fmt.Fprintf(&b, "    %s:\n", yamlQuote(m.EffectiveDisplayName()))
			fmt.Fprintf(&b, "      model_name: %s\n", yamlQuote(m.ModelName))
			if m.Temperature != nil {
				fmt.Fprintf(&b, "      temperature: %g\n", *m.Temperature)
			}
			fmt.Fprintf(&b, "      max_context_tokens: %d\n", m.MaxContextTokens)
			fmt.Fprintf(&b, "      max_output_tokens: %d\n", m.MaxOutputTokens)
			if m.IsEmbedding {
				b.WriteString("      is_embedding: true\n")
			}
			if m.ExtraBody != "" && m.ExtraBody != "{}" {
				fmt.Fprintf(&b, "      extra_body: %s\n", yamlQuote(m.ExtraBody))
			}
			fmt.Fprintf(&b, "      input_modalities: [%s]\n", yamlList(m.InputModalities))
			fmt.Fprintf(&b, "      output_modalities: [%s]\n", yamlList(m.OutputModalities))
			if m.InputPricePerMillion != 0 || m.OutputPricePerMillion != 0 {
				fmt.Fprintf(&b, "      sys_credit_input_price_per_million: %g\n", m.InputPricePerMillion)
				fmt.Fprintf(&b, "      sys_credit_output_price_per_million: %g\n", m.OutputPricePerMillion)
			}
		}
		if len(models) == 0 {
			b.WriteString("    {}\n")
		}
	}
	return b.String()
}

// ExportKeyYAML 导出以 base_url 为键的密文表（只写密文，绝不写明文）。
func ExportKeyYAML(s Snapshot) string {
	var b strings.Builder
	b.WriteString("# 由 Go 版 matchbox 导出；仅包含加密后的 API Key，请加入 .gitignore。\n")
	lines := make([]string, 0, len(s.Platforms))
	for _, p := range s.Platforms {
		if p.Disabled || p.APIKey == "" {
			continue
		}
		lines = append(lines, fmt.Sprintf("%s:\n  api_key: %s\n", yamlQuote(p.BaseURL), yamlQuote(p.APIKey)))
	}
	sort.Strings(lines)
	for _, l := range lines {
		b.WriteString(l)
	}
	return b.String()
}

// DefaultSeedYAML 是内置默认平台模板，复刻 Python 版 matchbox_cfg.yaml 的平台与模型。
// 首次启动或「从配置文件重置」且文件不存在时使用；API Key 一律为空，需用户自行填写。
func DefaultSeedYAML() string {
	return `# 内置默认平台（无 API Key）
OpenAI:
  base_url: https://api.openai.com/v1
  models:
    gpt-4o:
      model_name: gpt-4o
      max_context_tokens: 128000
      max_output_tokens: 16384
DeepSeek:
  base_url: https://api.deepseek.com/v1
  models:
    deepseek-chat:
      model_name: deepseek-chat
      max_context_tokens: 128000
      max_output_tokens: 8192
    deepseek-reasoner:
      model_name: deepseek-reasoner
      extra_body: '{"reasoning_effort": "high"}'
      max_context_tokens: 128000
      max_output_tokens: 32768
阿里云百炼:
  base_url: https://dashscope.aliyuncs.com/compatible-mode/v1
  models:
    qwen-plus:
      model_name: qwen-plus
      max_context_tokens: 131072
      max_output_tokens: 16384
    通义向量:
      model_name: text-embedding-v4
      is_embedding: true
Google AIStudio:
  base_url: https://generativelanguage.googleapis.com/v1beta/openai
  models:
    gemini-flash:
      model_name: gemini-2.5-flash
      max_context_tokens: 1048576
      max_output_tokens: 65536
`
}

func yamlQuote(s string) string {
	if s == "" {
		return "''"
	}
	needs := strings.ContainsAny(s, ":#{}[],&*!|>'\"%@`\n\r\t") || strings.TrimSpace(s) != s
	if !needs {
		return s
	}
	return strconv.Quote(s)
}

func yamlList(v []string) string {
	parts := make([]string, 0, len(v))
	for _, x := range v {
		parts = append(parts, yamlQuote(x))
	}
	return strings.Join(parts, ", ")
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// extraBodyOf 把 YAML 中的 extra_body（dict 或字符串）规范化为 JSON 文本。
func extraBodyOf(v any) string {
	if v == nil {
		return "{}"
	}
	switch x := v.(type) {
	case string:
		clean, err := ParseExtraBody(x)
		if err != nil {
			return "{}"
		}
		return clean
	case map[string]any:
		clean, err := jsonv1Marshal(x)
		if err != nil {
			return "{}"
		}
		return clean
	default:
		return "{}"
	}
}

func strOf(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func intOf(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		var n int
		_, _ = fmt.Sscanf(x, "%d", &n)
		return n
	default:
		return 0
	}
}

func floatVal(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case string:
		var f float64
		_, _ = fmt.Sscanf(x, "%g", &f)
		return f
	default:
		return 0
	}
}

func floatOf(v any) *float64 {
	switch x := v.(type) {
	case float64:
		return new(x) // Go 1.26: new(expr)
	case int:
		f := float64(x)
		return new(f)
	case string:
		var f float64
		if _, err := fmt.Sscanf(x, "%g", &f); err == nil {
			return new(f)
		}
	}
	return nil
}

func boolOf(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return strings.EqualFold(x, "true") || x == "1"
	default:
		return false
	}
}

func modalitiesOf(v any, fallback []string) []string {
	switch x := v.(type) {
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s := strOf(item); s != "" {
				out = append(out, s)
			}
		}
		if len(out) > 0 {
			return normalizeModalities(out)
		}
	case string:
		for _, s := range strings.FieldsFunc(x, func(r rune) bool { return r == ',' || r == ' ' }) {
			if s != "" {
				return normalizeModalities([]string{s})
			}
		}
	}
	return fallback
}

func normalizeModalities(in []string) []string {
	seen := map[Modality]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		m := Modality(strings.ToLower(strings.TrimSpace(s)))
		if m != ModalityText && m != ModalityImage && m != ModalityEmbedding {
			continue
		}
		if !seen[m] {
			seen[m] = true
			out = append(out, string(m))
		}
	}
	if len(out) == 0 {
		out = []string{string(ModalityText)}
	}
	return out
}

// ParseExtraBody 复刻 utils.parse_extra_body 的宽松解析：
// 支持 Python 风格注释、True/False/None、赋值前缀、自动补 {}。
func ParseExtraBody(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "{}", nil
	}
	// 去掉 # 与 // 行注释（不进入字符串内部）
	var b strings.Builder
	inStr := false
	for line := range strings.Lines(s) {
		line = strings.TrimRight(line, "\r\n")
		cut := len(line)
		for i, r := range line {
			if r == '"' || r == '\'' {
				inStr = !inStr
			}
			if !inStr && r == '#' {
				cut = i
				break
			}
			if !inStr && r == '/' && i+1 < len(line) && line[i+1] == '/' {
				cut = i
				break
			}
		}
		part := strings.TrimSpace(line[:cut])
		if part != "" {
			b.WriteString(part)
			b.WriteByte('\n')
		}
	}
	s = strings.TrimSpace(b.String())
	// 允许 `extra_body = {...}` 这类赋值前缀
	if i := strings.IndexByte(s, '='); i >= 0 && !strings.Contains(s[:i], "{") {
		s = strings.TrimSpace(s[i+1:])
	}
	s = strings.ReplaceAll(s, "True", "true")
	s = strings.ReplaceAll(s, "False", "false")
	s = strings.ReplaceAll(s, "None", "null")
	// 单引号键/值转双引号（仅处理简单情形）
	s = strings.ReplaceAll(s, "'", "\"")
	if !strings.HasPrefix(s, "{") {
		s = "{" + s + "}"
	}
	var probe map[string]any
	if err := yaml.Unmarshal([]byte(s), &probe); err == nil {
		clean, err := jsonv1Marshal(probe)
		return clean, err
	}
	var probe2 map[string]any
	if err := jsonv1Unmarshal(s, &probe2); err != nil {
		return "", fmt.Errorf("extra_body 不是合法 JSON/YAML 对象: %w", err)
	}
	clean, err := jsonv1Marshal(probe2)
	return clean, err
}
