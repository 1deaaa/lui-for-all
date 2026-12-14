// Package execution 是执行阶段的唯一门面：所有外部副作用都必须经过这里。
// 顺序固定为 计划 -> 绑定 -> 策略 -> 审批 -> 传输 -> 结果/事件/审计。
package execution

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/redact"
)

// TransportRequest 是传输层唯一输入，不含任何策略或编排字段。
type TransportRequest struct {
	Method         string
	URL            string
	Headers        map[string]string
	Body           map[string]any
	Query          map[string]any
	Cookies        map[string]string
	IdempotencyKey string
	TraceID        string
	RedactResponse bool
}

// TransportResponse 是传输层唯一输出。
type TransportResponse struct {
	Status  int
	Body    map[string]any
	Headers map[string]string
	Raw     []byte
}

// Transport 只负责协议握手、编码解码与传输错误映射。
// HTTP、SSE、TCP、本地函数都必须实现同一个接口，不得复制编排或落账逻辑。
type Transport interface {
	Do(ctx context.Context, req TransportRequest) (TransportResponse, error)
}

// HTTPTransport 是默认 HTTP 传输适配器。
type HTTPTransport struct {
	Client  *http.Client
	Timeout time.Duration
}

// NewHTTPTransport 构造带超时的 HTTP 适配器。
func NewHTTPTransport(timeout time.Duration) *HTTPTransport {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &HTTPTransport{Client: &http.Client{Timeout: timeout}, Timeout: timeout}
}

// Do 执行一次 HTTP 调用，注入可复用幂等键与追踪标识，并对响应做统一脱敏。
func (t *HTTPTransport) Do(ctx context.Context, req TransportRequest) (TransportResponse, error) {
	client := t.Client
	if client == nil {
		client = &http.Client{Timeout: t.Timeout}
	}
	target := req.URL
	if len(req.Query) > 0 {
		q := url.Values{}
		for k, v := range req.Query {
			q.Set(k, fmt.Sprint(v))
		}
		if strings.Contains(target, "?") {
			target += "&" + q.Encode()
		} else {
			target += "?" + q.Encode()
		}
	}
	var bodyReader *strings.Reader
	if len(req.Body) > 0 {
		raw, err := contract.Marshal(req.Body)
		if err != nil {
			return TransportResponse{}, contract.NewFailure(contract.FailureParameter, "请求体编码失败", err)
		}
		bodyReader = strings.NewReader(string(raw))
	} else {
		bodyReader = strings.NewReader("")
	}
	httpReq, err := http.NewRequestWithContext(ctx, req.Method, target, bodyReader)
	if err != nil {
		return TransportResponse{}, contract.NewFailure(contract.FailureParameter, "构造请求失败", err)
	}
	if len(req.Body) > 0 {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	for k, v := range req.Headers {
		httpReq.Header.Set(k, v)
	}
	// Cookie 模式：拼接为单个 Cookie 头（AuthSessionService 的等价行为）。
	if len(req.Cookies) > 0 {
		parts := make([]string, 0, len(req.Cookies))
		keys := make([]string, 0, len(req.Cookies))
		for k := range req.Cookies {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			parts = append(parts, k+"="+req.Cookies[k])
		}
		if existing := httpReq.Header.Get("Cookie"); existing != "" {
			parts = append([]string{existing}, parts...)
		}
		httpReq.Header.Set("Cookie", strings.Join(parts, "; "))
	}
	// 幂等键必须可复用：重试、超时、SSE 重连与 interrupt 恢复都传同一个值。
	if req.IdempotencyKey != "" {
		httpReq.Header.Set("Idempotency-Key", req.IdempotencyKey)
		httpReq.Header.Set("X-Request-ID", req.IdempotencyKey)
	}
	if req.TraceID != "" {
		httpReq.Header.Set("X-Trace-ID", req.TraceID)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return TransportResponse{}, contract.ClassifyContextError(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 4096)
	for {
		n, readErr := resp.Body.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
		}
		if readErr != nil || len(buf) > 4*1024*1024 {
			break
		}
	}
	body := map[string]any{}
	if len(buf) > 0 {
		var decoded any
		if err := contract.Unmarshal(buf, &decoded); err == nil {
			if m, ok := decoded.(map[string]any); ok {
				body = m
			} else {
				body = map[string]any{"value": decoded}
			}
		} else {
			body = map[string]any{"raw": redact.Shorten(string(buf), 2048)}
		}
	}
	if req.RedactResponse {
		body = redact.Map(body)
	}
	return TransportResponse{
		Status:  resp.StatusCode,
		Body:    body,
		Headers: redact.Headers(headerMap(resp.Header)),
		Raw:     buf,
	}, nil
}

func headerMap(h http.Header) map[string]string {
	out := map[string]string{}
	for k, values := range h {
		if len(values) > 0 {
			out[k] = values[0]
		}
	}
	return out
}

// FakeTransport 是可注入的确定性传输实现，用于契约与故障注入测试。
// 工具节点会并发执行多个只读能力，因此计数与预设状态必须加锁，
// 否则 -race 会把测试替身自身判成竞态。
type FakeTransport struct {
	mu       sync.Mutex
	Response TransportResponse
	Err      error
	Calls    int
	LastKey  string
}

// Do 记录调用次数并返回预设结果，验证幂等不会重复执行副作用。
func (f *FakeTransport) Do(ctx context.Context, req TransportRequest) (TransportResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls++
	f.LastKey = req.IdempotencyKey
	if f.Err != nil {
		return TransportResponse{}, f.Err
	}
	if f.Response.Status == 0 {
		f.Response.Status = 200
	}
	return f.Response, nil
}

// CallCount 是并发安全的调用次数读取。
func (f *FakeTransport) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Calls
}

// SetResponse 并发安全地替换预设响应。
func (f *FakeTransport) SetResponse(resp TransportResponse) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Response = resp
}
