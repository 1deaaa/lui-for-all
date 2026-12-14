package observability

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// Middleware 为入站 HTTP 请求建立 server span 并维护在途请求计数。
// otelhttp.NewHandler 负责从 traceparent 提取远端上下文、把 span 注入
// request context，并记录 http.request.method / http.response.status_code
// 等语义属性；这里再补 span 命名、5xx 错误事件与 SSE 所需的接口转发。
func Middleware(next http.Handler) http.Handler {
	traced := otelhttp.NewHandler(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			addActiveRequests(r.Context(), 1)
			defer addActiveRequests(r.Context(), -1)

			rw := newStatusRecorder(w)
			next.ServeHTTP(rw, r)

			// 5xx 视为服务端异常：otelhttp 只按状态码调整 span status，
			// 这里补一次 RecordError，让 OTLP 后端能检索到失败事件。
			if rw.status >= http.StatusInternalServerError {
				span := trace.SpanFromContext(r.Context())
				span.SetStatus(codes.Error, http.StatusText(rw.status))
				span.RecordError(fmt.Errorf("HTTP %d %s", rw.status, http.StatusText(rw.status)))
			}
		}),
		instrumentationName,
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			// method+路径与日志、审计里的请求标识保持一致，便于交叉检索。
			return r.Method + " " + r.URL.Path
		}),
		otelhttp.WithSpanOptions(trace.WithSpanKind(trace.SpanKindServer)),
	)
	return traced
}

// statusRecorder 捕获真实响应状态码，同时把 ResponseWriter 的可选接口
// 完整透传给 otelhttp 的包装器。项目里的 SSE 端点直接以 w.(http.Flusher)
// 断言，缺少任一转发都会让流式响应失效。
type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func newStatusRecorder(w http.ResponseWriter) *statusRecorder {
	return &statusRecorder{ResponseWriter: w, status: http.StatusOK}
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.wroteHeader {
		s.status = code
		s.wroteHeader = true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if !s.wroteHeader {
		s.WriteHeader(http.StatusOK)
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := s.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	return h.Hijack()
}

func (s *statusRecorder) Push(target string, opts *http.PushOptions) error {
	p, ok := s.ResponseWriter.(http.Pusher)
	if !ok {
		return http.ErrNotSupported
	}
	return p.Push(target, opts)
}

func (s *statusRecorder) ReadFrom(src io.Reader) (int64, error) {
	if !s.wroteHeader {
		s.WriteHeader(http.StatusOK)
	}
	if rf, ok := s.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(src)
	}
	// 不能 io.Copy(s, src)：s 自身实现了 ReaderFrom，会无限递归。
	return io.Copy(s.ResponseWriter, src)
}

// Unwrap 让 http.ResponseController（Go 1.20+）穿透到真正的 ResponseWriter，
// 从而拿到底层的 Flush / Hijack / 写超时等能力。
func (s *statusRecorder) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}
