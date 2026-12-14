package business

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ImageProtocol 是六条生图协议路径的标识。协议必须由模型配置显式指定，
// 不按域名或模型名推断供应商（大量用户使用中转站、反代、自托管网关）。
type ImageProtocol string

const (
	ProtocolOpenAIImages          ImageProtocol = "openai_images"           // OpenAI 兼容 /images/generations + /images/edits
	ProtocolOpenAIResponsesImage  ImageProtocol = "openai_responses_image"  // Responses API 的 image_generation 工具
	ProtocolOpenAIChatImage       ImageProtocol = "openai_chat_image"       // Chat Completions 内联图片
	ProtocolXAIImages             ImageProtocol = "xai_images"              // xAI /images/generations + aspect_ratio
	ProtocolGeminiInteractions    ImageProtocol = "gemini_interactions"     // Gemini interactions 端点
	ProtocolGeminiGenerateContent ImageProtocol = "gemini_generate_content" // Gemini :generateContent 端点
	ProtocolDefault                             = ProtocolOpenAIImages
)

var protocolAliases = map[string]ImageProtocol{
	"openai": ProtocolOpenAIImages, "openai_images": ProtocolOpenAIImages,
	"openai_compatible": ProtocolOpenAIImages, "images": ProtocolOpenAIImages,
	"images_generations": ProtocolOpenAIImages, "gpt_image": ProtocolOpenAIImages,
	"gpt-image":              ProtocolOpenAIImages,
	"openai_responses":       ProtocolOpenAIResponsesImage,
	"openai_responses_image": ProtocolOpenAIResponsesImage,
	"responses":              ProtocolOpenAIResponsesImage, "responses_image": ProtocolOpenAIResponsesImage,
	"responses_image_generation": ProtocolOpenAIResponsesImage,
	"openai_chat":                ProtocolOpenAIChatImage, "openai_chat_image": ProtocolOpenAIChatImage,
	"openai_chat_completions": ProtocolOpenAIChatImage, "chat_completions": ProtocolOpenAIChatImage,
	"chat_image": ProtocolOpenAIChatImage, "compatible_chat_image": ProtocolOpenAIChatImage,
	"xai": ProtocolXAIImages, "xai_images": ProtocolXAIImages, "grok": ProtocolXAIImages,
	"grok_image": ProtocolXAIImages, "grok_images": ProtocolXAIImages, "grok_imagine": ProtocolXAIImages,
	"gemini": ProtocolGeminiInteractions, "google": ProtocolGeminiInteractions,
	"google_gemini": ProtocolGeminiInteractions, "gemini_interactions": ProtocolGeminiInteractions,
	"google_interactions":     ProtocolGeminiInteractions,
	"gemini_generate_content": ProtocolGeminiGenerateContent,
	"google_generate_content": ProtocolGeminiGenerateContent,
}

// NormalizeImageProtocol 把配置里的协议别名规范化为六条路径之一。
func NormalizeImageProtocol(v string) (ImageProtocol, bool) {
	text := strings.ToLower(strings.TrimSpace(v))
	if text == "" {
		return "", false
	}
	if p, ok := protocolAliases[text]; ok {
		return p, true
	}
	if p := ImageProtocol(text); p == ProtocolOpenAIImages || p == ProtocolOpenAIResponsesImage ||
		p == ProtocolOpenAIChatImage || p == ProtocolXAIImages ||
		p == ProtocolGeminiInteractions || p == ProtocolGeminiGenerateContent {
		return p, true
	}
	return "", false
}

// ImageGenerationError 表示在线生图调用失败，携带 HTTP 状态与紧凑的上游错误。
type ImageGenerationError struct {
	Op     string `json:"op"`
	Status int    `json:"status"`
	Detail string `json:"detail"`
}

func (e *ImageGenerationError) Error() string {
	if e.Status > 0 {
		return fmt.Sprintf("生图失败[%s] HTTP %d: %s", e.Op, e.Status, e.Detail)
	}
	return fmt.Sprintf("生图失败[%s]: %s", e.Op, e.Detail)
}

func imageErr(op, format string, args ...any) error {
	return &ImageGenerationError{Op: op, Detail: fmt.Sprintf(format, args...)}
}

// ImageConfig 单次生图所需的模型/平台配置。
//   - APIKey 仅在内存中使用，绝不写入日志或任何持久化结构。
//   - HTTPClient 可注入（httptest 假上游）；为空时用 Generator 自带客户端。
//   - Extra 为透传给上游的额外参数（内部协议控制字段会被过滤，绝不上行）。
//   - Timeout 为单次 HTTP 调用超时；<=0 时用默认 180s。
type ImageConfig struct {
	BaseURL    string
	APIKey     string
	ModelName  string
	Protocol   ImageProtocol
	Extra      map[string]any
	Timeout    time.Duration
	HTTPClient *http.Client
	ModelID    int64
	PlatformID int64
}

// ImageReference 参考图。Data 为已解码字节；URL 非空且 Data 为空时会先下载再填充。
// MIMEType 与 Filename 为空时按 image/png 处理。
type ImageReference struct {
	Data     []byte
	MIMEType string
	Filename string
	URL      string
}

// ImageRequest 统一生图请求。
//   - Size 形如 "1536x1024"；为空时用 1536x1024。
//   - References 为已解码参考图；RawReferences 为字符串形式参考图，
//     支持 data:image/...;base64,... 数据 URI 与 http(s) URL（自动下载）。
type ImageRequest struct {
	Prompt        string
	Size          string
	References    []ImageReference
	RawReferences []string
}

// ImageResult 统一返回结构。
//   - Image 为原始图片字节（仅 Go 侧访问，不序列化）。
//   - Base64 为图片字节的标准 base64，便于 JSON/HTTP 传输。
//   - Provider 为实际使用的协议名；AspectRatio 由尺寸映射得到。
type ImageResult struct {
	Image         []byte `json:"-"`
	Base64        string `json:"base64"`
	MIMEType      string `json:"mime_type"`
	Provider      string `json:"provider"`
	ModelName     string `json:"model_name"`
	ModelID       int64  `json:"model_id"`
	PlatformID    int64  `json:"platform_id"`
	RevisedPrompt string `json:"revised_prompt"`
	AspectRatio   string `json:"aspect_ratio"`
	Size          string `json:"size"`
}

// Generator 执行真实 HTTP 生图调用。
type Generator struct {
	client *http.Client
}

// NewGenerator 构造生成器；client 为空时用默认 180s 超时的 http.Client。
func NewGenerator(client *http.Client) *Generator {
	if client == nil {
		client = &http.Client{Timeout: 180 * time.Second}
	}
	return &Generator{client: client}
}

var sizeRe = regexp.MustCompile(`^(\d{2,5})x(\d{2,5})$`)
var dataURIImageRe = regexp.MustCompile(`data:(image/[a-zA-Z0-9.+-]+);base64,([A-Za-z0-9+/=\r\n]+)`)
var markdownImageRe = regexp.MustCompile(`!\[[^\]]*\]\((https?://[^)\s]+)\)`)

func cleanPrompt(p string) (string, error) {
	text := strings.TrimSpace(p)
	if text == "" {
		return "", imageErr("提示词", "生图提示词不能为空")
	}
	if len([]rune(text)) > 8000 {
		return "", imageErr("提示词", "生图提示词过长，请压缩到 8000 字以内")
	}
	return text, nil
}

func normalizeSize(s string) (string, error) {
	text := strings.ToLower(strings.TrimSpace(s))
	if text == "" {
		return "1536x1024", nil
	}
	if !sizeRe.MatchString(text) {
		return "", imageErr("尺寸", "图片尺寸格式必须类似 1536x1024")
	}
	return text, nil
}

// buildEndpoint 基于已规范化的 base_url 拼接端点路径。
func buildEndpoint(base, path string) string {
	return strings.TrimRight(base, "/") + path
}

func buildGeminiRootAndVersion(base string) (string, string, error) {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", "", imageErr("Gemini 地址", "base_url 无效：%q", base)
	}
	version := "v1beta"
	for _, seg := range strings.Split(strings.Trim(u.Path, "/"), "/") {
		if seg == "v1" || seg == "v1beta" {
			version = seg
			break
		}
	}
	return u.Scheme + "://" + u.Host, version, nil
}

func geminiInteractionsEndpoint(base string) (string, error) {
	root, ver, err := buildGeminiRootAndVersion(base)
	if err != nil {
		return "", err
	}
	return root + "/" + ver + "/interactions", nil
}

func geminiGenerateContentEndpoint(base, model string) (string, error) {
	root, ver, err := buildGeminiRootAndVersion(base)
	if err != nil {
		return "", err
	}
	return root + "/" + ver + "/models/" + url.PathEscape(model) + ":generateContent", nil
}

func absInt(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// sizeToAspectRatio 把 WxH 映射到最接近的标准宽高比。
// 全程整数：候选比 a/b 与真实比 w/h 的差为 |w*b-h*a|/(h*b)，
// 比较两候选时公共因子 h 抵消，只需比较 |w*b1-h*a1|*b2 与 |w*b2-h*a2|*b1。
func sizeToAspectRatio(size string) string {
	m := sizeRe.FindStringSubmatch(strings.ToLower(strings.TrimSpace(size)))
	if m == nil {
		return "16:9"
	}
	w, e1 := strconv.ParseInt(m[1], 10, 64)
	h, e2 := strconv.ParseInt(m[2], 10, 64)
	if e1 != nil || e2 != nil || w <= 0 || h <= 0 {
		return "16:9"
	}
	candidates := []struct {
		label string
		a, b  int64
	}{
		{"1:1", 1, 1}, {"4:3", 4, 3}, {"3:2", 3, 2}, {"16:9", 16, 9},
		{"2:3", 2, 3}, {"3:4", 3, 4}, {"9:16", 9, 16},
	}
	best := candidates[0].label
	bestNum := absInt(w*candidates[0].b - h*candidates[0].a)
	bestDen := candidates[0].b
	for _, c := range candidates[1:] {
		num := absInt(w*c.b - h*c.a)
		if num*bestDen < bestNum*c.b {
			best, bestNum, bestDen = c.label, num, c.b
		}
	}
	return best
}

// ---------------------------------------------------------------- 参考图 / 图片结果编解码

func referenceMIME(ref ImageReference) string {
	if ref.MIMEType != "" {
		return ref.MIMEType
	}
	return "image/png"
}

func referenceToDataURI(ref ImageReference) string {
	mime := referenceMIME(ref)
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(ref.Data)
}

func stripWhitespace(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, s)
}

// decodeDataURI 解析 data:image/...;base64,XXXX。
func decodeDataURI(s string) ([]byte, string, error) {
	comma := strings.IndexByte(s, ',')
	if comma < 0 || !strings.HasPrefix(s, "data:") {
		return nil, "", imageErr("参考图", "data-URI 格式非法")
	}
	header := s[:comma]
	payload := s[comma+1:]
	mime := "image/png"
	rest := strings.TrimPrefix(header, "data:")
	if semi := strings.IndexByte(rest, ';'); semi >= 0 {
		if rest[:semi] != "" {
			mime = rest[:semi]
		}
	} else if rest != "" {
		mime = rest
	}
	data, err := base64.StdEncoding.DecodeString(stripWhitespace(payload))
	if err != nil {
		return nil, "", imageErr("参考图", "base64 解码失败: %v", err)
	}
	return data, mime, nil
}

// decodeB64Image 解码图片结果：兼容纯 base64 与带 data: 前缀的 base64。
func decodeB64Image(s, defaultMIME string) ([]byte, string, error) {
	text := strings.TrimSpace(s)
	if text == "" {
		return nil, "", imageErr("图片结果", "图片结果为空")
	}
	if strings.HasPrefix(text, "data:") {
		return decodeDataURI(text)
	}
	data, err := base64.StdEncoding.DecodeString(stripWhitespace(text))
	if err != nil {
		return nil, "", imageErr("图片结果", "base64 解码失败: %v", err)
	}
	if defaultMIME == "" {
		defaultMIME = "image/png"
	}
	return data, defaultMIME, nil
}

func mimeExtension(mime string) string {
	switch strings.ToLower(strings.Split(mime, ";")[0]) {
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	default:
		return ".png"
	}
}

// downloadImage 下载 http(s) 图片，返回字节与 MIME。
func (g *Generator) downloadImage(ctx context.Context, client *http.Client, rawURL string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", imageErr("下载图片", "非法 URL: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", imageErr("下载图片", "请求失败: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", &ImageGenerationError{Op: "下载图片", Status: resp.StatusCode, Detail: "下载图片结果失败"}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, "", imageErr("下载图片", "读取失败: %v", err)
	}
	mime := strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	if mime == "" {
		mime = "image/png"
	}
	return data, mime, nil
}

// prepareReferences 解析 RawReferences 并下载带 URL 的引用，产出统一的已解码参考图列表。
func (g *Generator) prepareReferences(ctx context.Context, client *http.Client, req ImageRequest) ([]ImageReference, error) {
	out := make([]ImageReference, 0, len(req.References)+len(req.RawReferences))
	for _, ref := range req.References {
		if len(ref.Data) == 0 && ref.URL != "" {
			data, mime, err := g.downloadImage(ctx, client, ref.URL)
			if err != nil {
				return nil, err
			}
			ref.Data, ref.MIMEType = data, mime
		}
		if len(ref.Data) == 0 {
			return nil, imageErr("参考图", "参考图数据为空")
		}
		out = append(out, ref)
	}
	for _, raw := range req.RawReferences {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		switch {
		case strings.HasPrefix(raw, "data:"):
			data, mime, err := decodeDataURI(raw)
			if err != nil {
				return nil, err
			}
			out = append(out, ImageReference{Data: data, MIMEType: mime, Filename: "reference" + mimeExtension(mime)})
		case strings.HasPrefix(raw, "http://"), strings.HasPrefix(raw, "https://"):
			data, mime, err := g.downloadImage(ctx, client, raw)
			if err != nil {
				return nil, err
			}
			out = append(out, ImageReference{Data: data, MIMEType: mime, Filename: "reference" + mimeExtension(mime)})
		default:
			return nil, imageErr("参考图", "仅支持 data-URI 或 http(s) URL: %q", raw)
		}
	}
	return out, nil
}

// ---------------------------------------------------------------- HTTP 基础

func (g *Generator) pickClient(cfg ImageConfig) *http.Client {
	if cfg.HTTPClient != nil {
		return cfg.HTTPClient
	}
	return g.client
}

func compactError(raw []byte) string {
	var data any
	if err := json.Unmarshal(raw, &data); err == nil {
		if m, ok := data.(map[string]any); ok {
			if e, ok := m["error"].(map[string]any); ok {
				if msg, ok := e["message"].(string); ok && msg != "" {
					return msg
				}
				if code, ok := e["code"].(string); ok && code != "" {
					return code
				}
			}
			if e, ok := m["error"].(string); ok && e != "" {
				return e
			}
			if msg, ok := m["message"].(string); ok && msg != "" {
				return msg
			}
		}
	}
	text := strings.TrimSpace(string(raw))
	if len(text) > 500 {
		text = text[:500]
	}
	return text
}

// doPost 发起一次 JSON POST，返回响应体；非 2xx 时返回紧凑错误。
func (g *Generator) doPost(ctx context.Context, client *http.Client, endpoint string, headers map[string]string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, imageErr("构造请求", "%v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, imageErr("调用生图接口", "%v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, imageErr("读取响应", "%v", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &ImageGenerationError{Op: "生图接口返回错误", Status: resp.StatusCode, Detail: compactError(raw)}
	}
	return raw, nil
}

// doPostMultipart 发起一次 multipart/form-data POST（OpenAI 图生图 edits 用）。
func (g *Generator) doPostMultipart(ctx context.Context, client *http.Client, endpoint, auth string, fields map[string]string, refs []ImageReference) ([]byte, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			return nil, imageErr("构造 multipart", "%v", err)
		}
	}
	for i, ref := range refs {
		name := ref.Filename
		if name == "" {
			name = fmt.Sprintf("reference-%d.png", i+1)
		}
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="image[]"; filename="%s"`, name))
		h.Set("Content-Type", referenceMIME(ref))
		part, err := w.CreatePart(h)
		if err != nil {
			return nil, imageErr("构造 multipart", "%v", err)
		}
		if _, err := part.Write(ref.Data); err != nil {
			return nil, imageErr("构造 multipart", "%v", err)
		}
	}
	if err := w.Close(); err != nil {
		return nil, imageErr("构造 multipart", "%v", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &buf)
	if err != nil {
		return nil, imageErr("构造请求", "%v", err)
	}
	req.Header.Set("Authorization", "Bearer "+auth)
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := client.Do(req)
	if err != nil {
		return nil, imageErr("调用生图接口", "%v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, imageErr("读取响应", "%v", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &ImageGenerationError{Op: "生图接口返回错误", Status: resp.StatusCode, Detail: compactError(raw)}
	}
	return raw, nil
}

func parseJSON(raw []byte) (any, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, imageErr("解析响应", "生图接口返回的不是 JSON: %v", err)
	}
	return v, nil
}

func asMap(v any) (map[string]any, bool) { m, ok := v.(map[string]any); return m, ok }
func asSlice(v any) ([]any, bool)        { s, ok := v.([]any); return s, ok }
func asString(v any) (string, bool)      { s, ok := v.(string); return s, ok }

// allowedExtra 过滤内部控制字段后，把透传参数合并进 payload（不覆盖已设置的控制字段）。
func allowedExtra(payload, extra map[string]any, blocked map[string]bool, controlled map[string]bool) {
	for k, v := range extra {
		if blocked[k] || controlled[k] {
			continue
		}
		payload[k] = v
	}
}

var blockedCommon = map[string]bool{
	"adapter": true, "provider": true, "timeout": true, "image_generation": true,
	"endpoint": true, "chat_endpoint": true, "responses_endpoint": true,
	"generation_endpoint": true, "edit_endpoint": true, "reference_mode": true,
	"mime_type": true,
}

// ---------------------------------------------------------------- 响应图片提取

type foundImage struct {
	data string
	mime string
}

// collectInlineImages 递归收集 Gemini / Chat 内联图片（inline_data / output_image / type=image）。
func collectInlineImages(v any) []foundImage {
	out := []foundImage{}
	switch x := v.(type) {
	case map[string]any:
		for _, key := range []string{"output_image", "outputImage", "inline_data", "inlineData"} {
			if child, ok := x[key].(map[string]any); ok {
				if data, ok := asString(child["data"]); ok && strings.TrimSpace(data) != "" {
					mime, _ := asString(child["mime_type"])
					if mime == "" {
						mime, _ = asString(child["mimeType"])
					}
					if mime == "" {
						mime = "image/png"
					}
					out = append(out, foundImage{data: data, mime: mime})
				}
			}
		}
		if t, ok := asString(x["type"]); ok && t == "image" {
			if data, ok := asString(x["data"]); ok && strings.TrimSpace(data) != "" {
				mime, _ := asString(x["mime_type"])
				if mime == "" {
					mime, _ = asString(x["mimeType"])
				}
				if mime == "" {
					mime = "image/png"
				}
				out = append(out, foundImage{data: data, mime: mime})
			}
		}
		for _, child := range x {
			out = append(out, collectInlineImages(child)...)
		}
	case []any:
		for _, item := range x {
			out = append(out, collectInlineImages(item)...)
		}
	}
	return out
}

// collectDataURIImages 递归收集字符串里的 data:image/...;base64,... 图片。
func collectDataURIImages(v any) []foundImage {
	out := []foundImage{}
	switch x := v.(type) {
	case string:
		for _, m := range dataURIImageRe.FindAllStringSubmatch(x, -1) {
			out = append(out, foundImage{data: m[2], mime: m[1]})
		}
	case map[string]any:
		if b64, ok := asString(x["b64_json"]); ok && strings.TrimSpace(b64) != "" {
			mime, _ := asString(x["mime_type"])
			if mime == "" {
				mime, _ = asString(x["mimeType"])
			}
			if mime == "" {
				mime = "image/png"
			}
			out = append(out, foundImage{data: b64, mime: mime})
		}
		for _, child := range x {
			out = append(out, collectDataURIImages(child)...)
		}
	case []any:
		for _, item := range x {
			out = append(out, collectDataURIImages(item)...)
		}
	}
	return out
}

// collectImageURLs 递归收集 markdown 图片链接与 image_url / url 字段。
func collectImageURLs(v any) []string {
	out := []string{}
	switch x := v.(type) {
	case string:
		for _, m := range markdownImageRe.FindAllStringSubmatch(x, -1) {
			out = append(out, m[1])
		}
	case map[string]any:
		for _, key := range []string{"image_url", "imageUrl"} {
			switch child := x[key].(type) {
			case map[string]any:
				if u, ok := asString(child["url"]); ok && strings.HasPrefix(u, "http") {
					out = append(out, u)
				}
			case string:
				if strings.HasPrefix(child, "http") {
					out = append(out, child)
				}
			}
		}
		if u, ok := asString(x["url"]); ok && strings.HasPrefix(u, "http") {
			out = append(out, u)
		}
		for _, child := range x {
			out = append(out, collectImageURLs(child)...)
		}
	case []any:
		for _, item := range x {
			out = append(out, collectImageURLs(item)...)
		}
	}
	return out
}

// parseOpenAIImageResponse 解析 {data:[{b64_json|url, revised_prompt}]}。
func (g *Generator) parseOpenAIImageResponse(ctx context.Context, client *http.Client, v any) ([]byte, string, string, error) {
	m, ok := asMap(v)
	if !ok {
		return nil, "", "", imageErr("解析响应", "生图接口返回格式无法识别")
	}
	items, ok := asSlice(m["data"])
	if !ok || len(items) == 0 {
		return nil, "", "", imageErr("解析响应", "生图接口没有返回图片数据")
	}
	first, ok := asMap(items[0])
	if !ok {
		return nil, "", "", imageErr("解析响应", "生图接口返回格式无法识别")
	}
	revised, _ := asString(first["revised_prompt"])
	if b64, ok := asString(first["b64_json"]); ok && strings.TrimSpace(b64) != "" {
		img, mime, err := decodeB64Image(b64, "image/png")
		return img, mime, revised, err
	}
	if u, ok := asString(first["url"]); ok && strings.TrimSpace(u) != "" {
		img, mime, err := g.downloadImage(ctx, client, u)
		return img, mime, revised, err
	}
	return nil, "", "", imageErr("解析响应", "生图接口没有返回 b64_json 或 url")
}

// parseResponsesImageResponse 解析 {output:[{type:image_generation_call,result}]}。
func parseResponsesImageResponse(v any, outputMIME string) ([]byte, string, string, error) {
	m, ok := asMap(v)
	if !ok {
		return nil, "", "", imageErr("解析响应", "Responses 生图接口返回格式无法识别")
	}
	items, ok := asSlice(m["output"])
	if !ok {
		return nil, "", "", imageErr("解析响应", "Responses 生图接口没有返回 output")
	}
	for _, item := range items {
		im, ok := asMap(item)
		if !ok {
			continue
		}
		if t, _ := asString(im["type"]); t != "image_generation_call" {
			continue
		}
		result, ok := asString(im["result"])
		if !ok || strings.TrimSpace(result) == "" {
			continue
		}
		img, mime, err := decodeB64Image(result, outputMIME)
		revised, _ := asString(im["revised_prompt"])
		return img, mime, revised, err
	}
	return nil, "", "", imageErr("解析响应", "Responses 生图接口没有返回 image_generation_call 图片结果")
}

// parseChatImageResponse 解析 {choices:[{message:{...}}]}，兼容内联图片与图片 URL。
func (g *Generator) parseChatImageResponse(ctx context.Context, client *http.Client, v any) ([]byte, string, string, error) {
	m, ok := asMap(v)
	if !ok {
		return nil, "", "", imageErr("解析响应", "Chat 生图接口返回格式无法识别")
	}
	choices, ok := asSlice(m["choices"])
	if !ok || len(choices) == 0 {
		return nil, "", "", imageErr("解析响应", "Chat 生图接口没有返回 choices")
	}
	c0, ok := asMap(choices[0])
	if !ok {
		return nil, "", "", imageErr("解析响应", "Chat 生图接口返回格式无法识别")
	}
	message, ok := asMap(c0["message"])
	if !ok {
		return nil, "", "", imageErr("解析响应", "Chat 生图接口返回格式无法识别")
	}
	revised, _ := asString(message["revised_prompt"])
	if imgs := collectDataURIImages(message); len(imgs) > 0 {
		img, mime, err := decodeB64Image(imgs[0].data, imgs[0].mime)
		return img, mime, revised, err
	}
	if imgs := collectInlineImages(message); len(imgs) > 0 {
		img, mime, err := decodeB64Image(imgs[0].data, imgs[0].mime)
		return img, mime, revised, err
	}
	if urls := collectImageURLs(message); len(urls) > 0 {
		img, mime, err := g.downloadImage(ctx, client, urls[0])
		return img, mime, revised, err
	}
	return nil, "", "", imageErr("解析响应", "Chat 生图接口没有返回可解析的图片")
}

// ---------------------------------------------------------------- 六条协议路径

// generateOpenAIImages：OpenAI 兼容 /images/generations（有参考图时 /images/edits multipart）。
func (g *Generator) generateOpenAIImages(ctx context.Context, client *http.Client, cfg ImageConfig, req ImageRequest, refs []ImageReference) ([]byte, string, string, error) {
	extra := cfg.Extra
	jsonHeaders := map[string]string{
		"Authorization": "Bearer " + cfg.APIKey,
		"Content-Type":  "application/json",
	}
	controlled := map[string]bool{"model": true, "prompt": true, "size": true, "n": true}
	var raw []byte
	var err error
	if len(refs) > 0 {
		endpoint := endpointFromExtra(extra, "edit_endpoint", buildEndpoint(cfg.BaseURL, "/images/edits"))
		fields := map[string]string{"model": cfg.ModelName, "prompt": req.Prompt, "size": req.Size}
		for k, v := range extra {
			if blockedCommon[k] || controlled[k] {
				continue
			}
			fields[k] = fmt.Sprint(v)
		}
		raw, err = g.doPostMultipart(ctx, client, endpoint, cfg.APIKey, fields, refs)
	} else {
		endpoint := endpointFromExtra(extra, "generation_endpoint", buildEndpoint(cfg.BaseURL, "/images/generations"))
		payload := map[string]any{"model": cfg.ModelName, "prompt": req.Prompt, "size": req.Size, "n": 1}
		allowedExtra(payload, extra, blockedCommon, controlled)
		var body []byte
		body, err = json.Marshal(payload)
		if err != nil {
			return nil, "", "", imageErr("构造请求", "%v", err)
		}
		raw, err = g.doPost(ctx, client, endpoint, jsonHeaders, body)
	}
	if err != nil {
		return nil, "", "", err
	}
	v, err := parseJSON(raw)
	if err != nil {
		return nil, "", "", err
	}
	return g.parseOpenAIImageResponse(ctx, client, v)
}

func endpointFromExtra(extra map[string]any, key, fallback string) string {
	if v, ok := asString(extra[key]); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}

var responsesToolFields = []string{
	"action", "background", "input_fidelity", "input_image_mask", "moderation",
	"output_compression", "output_format", "partial_images", "quality", "size",
}

// generateOpenAIResponsesImage：Responses API 的 image_generation 工具。
func (g *Generator) generateOpenAIResponsesImage(ctx context.Context, client *http.Client, cfg ImageConfig, req ImageRequest, refs []ImageReference) ([]byte, string, string, error) {
	extra := cfg.Extra
	endpoint := endpointFromExtra(extra, "responses_endpoint", "")
	if endpoint == "" {
		endpoint = endpointFromExtra(extra, "endpoint", buildEndpoint(cfg.BaseURL, "/responses"))
	}
	content := []any{map[string]any{"type": "input_text", "text": req.Prompt}}
	for _, ref := range refs {
		content = append(content, map[string]any{"type": "input_image", "image_url": referenceToDataURI(ref)})
	}
	action := "generate"
	if len(refs) > 0 {
		action = "edit"
	}
	tool := map[string]any{"type": "image_generation", "action": action, "size": req.Size}
	for _, key := range responsesToolFields {
		if v, ok := extra[key]; ok {
			tool[key] = v
		}
	}
	payload := map[string]any{
		"model":  cfg.ModelName,
		"input":  []any{map[string]any{"role": "user", "content": content}},
		"tools":  []any{tool},
		"stream": false,
	}
	blocked := map[string]bool{}
	for k, v := range blockedCommon {
		blocked[k] = v
	}
	blocked["responses_endpoint"] = true
	blocked["model"] = true
	blocked["input"] = true
	blocked["tools"] = true
	blocked["stream"] = true
	for _, k := range responsesToolFields {
		blocked[k] = true
	}
	allowedExtra(payload, extra, blocked, nil)
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, "", "", imageErr("构造请求", "%v", err)
	}
	raw, err := g.doPost(ctx, client, endpoint, map[string]string{
		"Authorization": "Bearer " + cfg.APIKey, "Content-Type": "application/json",
	}, body)
	if err != nil {
		return nil, "", "", err
	}
	v, err := parseJSON(raw)
	if err != nil {
		return nil, "", "", err
	}
	outputMIME := "image/png"
	switch of, _ := asString(tool["output_format"]); strings.ToLower(of) {
	case "jpeg", "jpg":
		outputMIME = "image/jpeg"
	case "webp":
		outputMIME = "image/webp"
	}
	return parseResponsesImageResponse(v, outputMIME)
}

// chatImagePrompt 在 Chat 协议里追加尺寸与内联图片要求。
func chatImagePrompt(req ImageRequest) string {
	return fmt.Sprintf("%s\n\n请生成一张适合 %s 的图片。如果接口支持内联图片结果，请直接返回图片，不要只返回文字说明。", req.Prompt, req.Size)
}

// generateOpenAIChatImage：Chat Completions 内联图片。
func (g *Generator) generateOpenAIChatImage(ctx context.Context, client *http.Client, cfg ImageConfig, req ImageRequest, refs []ImageReference) ([]byte, string, string, error) {
	extra := cfg.Extra
	endpoint := endpointFromExtra(extra, "chat_endpoint", "")
	if endpoint == "" {
		endpoint = endpointFromExtra(extra, "endpoint", buildEndpoint(cfg.BaseURL, "/chat/completions"))
	}
	var content any
	if len(refs) > 0 {
		parts := []any{map[string]any{"type": "text", "text": chatImagePrompt(req)}}
		for _, ref := range refs {
			parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": referenceToDataURI(ref)}})
		}
		content = parts
	} else {
		content = chatImagePrompt(req)
	}
	payload := map[string]any{
		"model":    cfg.ModelName,
		"messages": []any{map[string]any{"role": "user", "content": content}},
		"stream":   false,
	}
	blocked := map[string]bool{}
	for k, v := range blockedCommon {
		blocked[k] = v
	}
	for _, k := range []string{"chat_endpoint", "model", "messages", "prompt", "stream"} {
		blocked[k] = true
	}
	allowedExtra(payload, extra, blocked, nil)
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, "", "", imageErr("构造请求", "%v", err)
	}
	raw, err := g.doPost(ctx, client, endpoint, map[string]string{
		"Authorization": "Bearer " + cfg.APIKey, "Content-Type": "application/json",
	}, body)
	if err != nil {
		return nil, "", "", err
	}
	v, err := parseJSON(raw)
	if err != nil {
		return nil, "", "", err
	}
	return g.parseChatImageResponse(ctx, client, v)
}

// generateXAIImages：xAI /images/generations，尺寸映射为 aspect_ratio。
func (g *Generator) generateXAIImages(ctx context.Context, client *http.Client, cfg ImageConfig, req ImageRequest, refs []ImageReference) ([]byte, string, string, error) {
	extra := cfg.Extra
	aspect := sizeToAspectRatio(req.Size)
	if v, ok := asString(extra["aspect_ratio"]); ok && v != "" {
		aspect = v
	}
	payload := map[string]any{"model": cfg.ModelName, "prompt": req.Prompt, "aspect_ratio": aspect}
	blocked := map[string]bool{}
	for k, v := range blockedCommon {
		blocked[k] = v
	}
	blocked["model"] = true
	blocked["prompt"] = true
	blocked["aspect_ratio"] = true
	allowedExtra(payload, extra, blocked, nil)

	var endpoint string
	if len(refs) > 0 {
		if len(refs) > 3 {
			return nil, "", "", imageErr("参考图", "xAI Grok 图片编辑最多支持 3 张参考图")
		}
		endpoint = endpointFromExtra(extra, "edit_endpoint", buildEndpoint(cfg.BaseURL, "/images/edits"))
		imgs := make([]any, 0, len(refs))
		for _, ref := range refs {
			imgs = append(imgs, map[string]any{"type": "image_url", "url": referenceToDataURI(ref)})
		}
		if len(imgs) == 1 {
			payload["image"] = imgs[0]
		} else {
			payload["images"] = imgs
		}
	} else {
		endpoint = endpointFromExtra(extra, "generation_endpoint", buildEndpoint(cfg.BaseURL, "/images/generations"))
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, "", "", imageErr("构造请求", "%v", err)
	}
	raw, err := g.doPost(ctx, client, endpoint, map[string]string{
		"Authorization": "Bearer " + cfg.APIKey, "Content-Type": "application/json",
	}, body)
	if err != nil {
		return nil, "", "", err
	}
	v, err := parseJSON(raw)
	if err != nil {
		return nil, "", "", err
	}
	return g.parseOpenAIImageResponse(ctx, client, v)
}

// generateGeminiInteractions：Gemini interactions 端点 + x-goog-api-key。
func (g *Generator) generateGeminiInteractions(ctx context.Context, client *http.Client, cfg ImageConfig, req ImageRequest, refs []ImageReference) ([]byte, string, string, error) {
	extra := cfg.Extra
	endpoint, err := geminiInteractionsEndpoint(cfg.BaseURL)
	if err != nil {
		return nil, "", "", err
	}
	inputs := []any{map[string]any{"type": "text", "text": req.Prompt}}
	for _, ref := range refs {
		inputs = append(inputs, map[string]any{
			"type": "image", "mime_type": referenceMIME(ref),
			"data": base64.StdEncoding.EncodeToString(ref.Data),
		})
	}
	respMIME := "image/png"
	if v, ok := asString(extra["mime_type"]); ok && v != "" {
		respMIME = v
	}
	respFormat := map[string]any{
		"type": "image", "mime_type": respMIME, "aspect_ratio": sizeToAspectRatio(req.Size),
	}
	if ar, ok := asString(extra["aspect_ratio"]); ok && ar != "" {
		respFormat["aspect_ratio"] = ar
	}
	if rf, ok := extra["response_format"].(map[string]any); ok {
		for k, v := range rf {
			respFormat[k] = v
		}
	}
	payload := map[string]any{"model": cfg.ModelName, "input": inputs, "response_format": respFormat}
	for _, key := range []string{"generation_config", "tools", "previous_interaction_id"} {
		if v, ok := extra[key]; ok {
			payload[key] = v
		}
	}
	if ep, ok := extra["payload"].(map[string]any); ok {
		for k, v := range ep {
			payload[k] = v
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, "", "", imageErr("构造请求", "%v", err)
	}
	raw, err := g.doPost(ctx, client, endpoint, map[string]string{
		"x-goog-api-key": cfg.APIKey, "Content-Type": "application/json",
	}, body)
	if err != nil {
		return nil, "", "", err
	}
	v, err := parseJSON(raw)
	if err != nil {
		return nil, "", "", err
	}
	images := collectInlineImages(v)
	if len(images) == 0 {
		return nil, "", "", imageErr("解析响应", "Gemini 生图接口没有返回图片")
	}
	img, mime, err := decodeB64Image(images[0].data, images[0].mime)
	return img, mime, "", err
}

// generateGeminiGenerateContent：Gemini :generateContent 端点 + x-goog-api-key。
func (g *Generator) generateGeminiGenerateContent(ctx context.Context, client *http.Client, cfg ImageConfig, req ImageRequest, refs []ImageReference) ([]byte, string, string, error) {
	extra := cfg.Extra
	endpoint, err := geminiGenerateContentEndpoint(cfg.BaseURL, cfg.ModelName)
	if err != nil {
		return nil, "", "", err
	}
	parts := []any{map[string]any{"text": req.Prompt}}
	for _, ref := range refs {
		parts = append(parts, map[string]any{"inline_data": map[string]any{
			"mime_type": referenceMIME(ref),
			"data":      base64.StdEncoding.EncodeToString(ref.Data),
		}})
	}
	genCfg := map[string]any{"responseModalities": []any{"TEXT", "IMAGE"}}
	if gc, ok := extra["generationConfig"].(map[string]any); ok {
		for k, v := range gc {
			genCfg[k] = v
		}
	}
	payload := map[string]any{
		"contents":         []any{map[string]any{"role": "user", "parts": parts}},
		"generationConfig": genCfg,
	}
	if ep, ok := extra["payload"].(map[string]any); ok {
		for k, v := range ep {
			payload[k] = v
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, "", "", imageErr("构造请求", "%v", err)
	}
	raw, err := g.doPost(ctx, client, endpoint, map[string]string{
		"x-goog-api-key": cfg.APIKey, "Content-Type": "application/json",
	}, body)
	if err != nil {
		return nil, "", "", err
	}
	v, err := parseJSON(raw)
	if err != nil {
		return nil, "", "", err
	}
	images := collectInlineImages(v)
	if len(images) == 0 {
		return nil, "", "", imageErr("解析响应", "Gemini 生图接口没有返回图片")
	}
	img, mime, err := decodeB64Image(images[0].data, images[0].mime)
	return img, mime, "", err
}

// Generate 执行真实 HTTP 生图调用，按 cfg.Protocol 分派到六条协议路径之一，
// 返回统一结构。参考图支持 data-URI 与 URL 下载，尺寸统一映射为 aspect_ratio。
func (g *Generator) Generate(ctx context.Context, cfg ImageConfig, req ImageRequest) (ImageResult, error) {
	prompt, err := cleanPrompt(req.Prompt)
	if err != nil {
		return ImageResult{}, err
	}
	req.Prompt = prompt
	size, err := normalizeSize(req.Size)
	if err != nil {
		return ImageResult{}, err
	}
	req.Size = size
	if cfg.ModelName == "" {
		return ImageResult{}, imageErr("配置", "model_name 不能为空")
	}
	protocol := cfg.Protocol
	if protocol == "" {
		protocol = ProtocolDefault
	}
	client := g.pickClient(cfg)
	refs, err := g.prepareReferences(ctx, client, req)
	if err != nil {
		return ImageResult{}, err
	}
	extra := cfg.Extra
	if extra == nil {
		extra = map[string]any{}
		cfg.Extra = extra
	}

	var img []byte
	var mime, revised string
	switch protocol {
	case ProtocolOpenAIImages:
		img, mime, revised, err = g.generateOpenAIImages(ctx, client, cfg, req, refs)
	case ProtocolOpenAIResponsesImage:
		img, mime, revised, err = g.generateOpenAIResponsesImage(ctx, client, cfg, req, refs)
	case ProtocolOpenAIChatImage:
		img, mime, revised, err = g.generateOpenAIChatImage(ctx, client, cfg, req, refs)
	case ProtocolXAIImages:
		img, mime, revised, err = g.generateXAIImages(ctx, client, cfg, req, refs)
	case ProtocolGeminiInteractions:
		img, mime, revised, err = g.generateGeminiInteractions(ctx, client, cfg, req, refs)
	case ProtocolGeminiGenerateContent:
		img, mime, revised, err = g.generateGeminiGenerateContent(ctx, client, cfg, req, refs)
	default:
		return ImageResult{}, imageErr("协议", "未识别的生图协议 %q", protocol)
	}
	if err != nil {
		return ImageResult{}, err
	}
	aspect := sizeToAspectRatio(size)
	if ar, ok := asString(extra["aspect_ratio"]); ok && ar != "" {
		aspect = ar
	}
	return ImageResult{
		Image: img, Base64: base64.StdEncoding.EncodeToString(img),
		MIMEType: mime, Provider: string(protocol),
		ModelName: cfg.ModelName, ModelID: cfg.ModelID, PlatformID: cfg.PlatformID,
		RevisedPrompt: revised, AspectRatio: aspect, Size: size,
	}, nil
}
