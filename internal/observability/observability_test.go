package observability

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// installTestProviders 用 InMemoryExporter 装配全局 provider，所有断言都在
// 内存中完成，测试过程不产生任何网络请求。
func installTestProviders(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(exp),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
	)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{},
	))
	t.Cleanup(func() {
		if err := tp.Shutdown(context.Background()); err != nil {
			t.Errorf("关闭测试 TracerProvider 失败: %v", err)
		}
	})
	return exp
}

// TestSetupReturnsDisabledError 校验未配置 exporter 时必须返回明确错误，
// 并且全局 provider 是 no-op，避免调用方误以为数据已上报。
func TestSetupReturnsDisabledError(t *testing.T) {
	shutdown, err := Setup(context.Background(), "", "svc", "1.0.0", false)
	if !errors.Is(err, ErrTelemetryDisabled) {
		t.Fatalf("期望 ErrTelemetryDisabled，得到 %v", err)
	}
	if shutdown == nil {
		t.Fatal("即使未装配 exporter 也必须返回可调用的 shutdown")
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("no-op shutdown 不应报错: %v", err)
	}
	_, span := StartSpan(context.Background(), "test", "op")
	if span.SpanContext().IsValid() {
		t.Fatal("未配置 exporter 时全局 TracerProvider 必须是 no-op")
	}
	span.End()
}

// TestStartSpanAndW3CRoundTrip 校验 span 生成与 W3C Trace Context 注入/提取往返。
func TestStartSpanAndW3CRoundTrip(t *testing.T) {
	exp := installTestProviders(t)

	_, span := StartSpan(context.Background(), "test", "op")
	span.End()
	spans := exp.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("期望生成 1 个 span，得到 %d", len(spans))
	}
	if spans[0].Name != "op" {
		t.Fatalf("span 名不符: %q", spans[0].Name)
	}

	ctx, client := StartSpan(context.Background(), "test", "outbound")
	defer client.End()
	want := trace.SpanContextFromContext(ctx)
	if !want.IsValid() {
		t.Fatal("测试 span 缺少有效 SpanContext")
	}

	h := http.Header{}
	Inject(ctx, h)
	if h.Get("traceparent") == "" {
		t.Fatal("Inject 未写入 traceparent 头")
	}

	got := trace.SpanContextFromContext(Extract(context.Background(), h))
	if !got.IsValid() {
		t.Fatal("Extract 未恢复有效 SpanContext")
	}
	if got.TraceID() != want.TraceID() || got.SpanID() != want.SpanID() {
		t.Fatalf("W3C 往返上下文不一致: want %s/%s, got %s/%s",
			want.TraceID(), want.SpanID(), got.TraceID(), got.SpanID())
	}
}

// TestMiddlewareSpanAndErrorStatus 校验 Middleware 的 W3C 提取、span 命名、
// 状态码属性以及 5xx 时的 Error 状态与 RecordError 事件。
func TestMiddlewareSpanAndErrorStatus(t *testing.T) {
	exp := installTestProviders(t)

	// 构造上游 traceparent，验证入站请求延续同一条 trace。
	parentCtx, parent := StartSpan(context.Background(), "test", "upstream")
	upstream := http.Header{}
	Inject(parentCtx, upstream)
	parentTraceID := parent.SpanContext().TraceID()
	parent.End()

	var seen trace.SpanContext
	handler := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = trace.SpanContextFromContext(r.Context())
		w.WriteHeader(http.StatusInternalServerError)
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/widgets", nil)
	req.Header.Set("traceparent", upstream.Get("traceparent"))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if !seen.IsValid() {
		t.Fatal("Middleware 未把 server span 注入 request context")
	}
	if seen.TraceID() != parentTraceID {
		t.Fatal("Middleware 未从 traceparent 提取并延续上游 trace")
	}
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("响应状态码被包装器改写: %d", rec.Code)
	}

	var server tracetest.SpanStub
	found := false
	for _, s := range exp.GetSpans() {
		if s.SpanKind == trace.SpanKindServer {
			server, found = s, true
			break
		}
	}
	if !found {
		t.Fatal("未生成 server span")
	}
	if server.Name != "GET /api/widgets" {
		t.Fatalf("span 名应为 method+路径，得到 %q", server.Name)
	}
	if server.Status.Code != codes.Error {
		t.Fatalf("5xx 未把 span status 置为 Error，得到 %v", server.Status.Code)
	}
	hasErrorEvent := false
	for _, ev := range server.Events {
		if ev.Name == "exception" {
			hasErrorEvent = true
		}
	}
	if !hasErrorEvent {
		t.Fatal("5xx 未调用 RecordError")
	}
	// otelhttp 的属性名由 OTEL_SEMCONV_STABILITY_OPT_IN 决定：默认输出旧版
	// http.status_code，显式开启新版后输出 http.response.status_code，两者都接受。
	hasStatusCode := false
	for _, a := range server.Attributes {
		key := string(a.Key)
		if (key == "http.status_code" || key == "http.response.status_code") &&
			a.Value.AsInt64() == http.StatusInternalServerError {
			hasStatusCode = true
		}
	}
	if !hasStatusCode {
		t.Fatal("span 未记录 HTTP 状态码 500")
	}
}

// TestStatusRecorderPreservesOptionalInterfaces 校验包装器不破坏 SSE 依赖的
// Flusher，也不会吞掉真实状态码。
func TestStatusRecorderPreservesOptionalInterfaces(t *testing.T) {
	base := httptest.NewRecorder()
	rw := newStatusRecorder(base)
	if _, ok := interface{}(rw).(http.Flusher); !ok {
		t.Fatal("statusRecorder 必须实现 http.Flusher，否则 SSE 端点会失效")
	}
	if _, ok := interface{}(rw).(http.Pusher); !ok {
		t.Fatal("statusRecorder 必须实现 http.Pusher 以透传能力")
	}
	rw.WriteHeader(http.StatusAccepted)
	if rw.status != http.StatusAccepted {
		t.Fatalf("statusRecorder 未捕获状态码: %d", rw.status)
	}
	if base.Code != http.StatusAccepted {
		t.Fatalf("statusRecorder 未把状态码透传给底层: %d", base.Code)
	}
}

// TestInstrumentsRegistered 用 ManualReader 采集一次，验证四个指标都被登记。
func TestInstrumentsRegistered(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() {
		if err := mp.Shutdown(context.Background()); err != nil {
			t.Errorf("关闭测试 MeterProvider 失败: %v", err)
		}
	})

	inst, err := newInstruments(mp.Meter(instrumentationName))
	if err != nil {
		t.Fatalf("预建指标失败: %v", err)
	}
	ctx := context.Background()
	inst.httpRequestDuration.Record(ctx, 0.12)
	inst.activeRequests.Add(ctx, 1)
	inst.llmRequestDuration.Record(ctx, 0.34)
	inst.buildDiscoveryDuration.Record(ctx, 0.56)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		t.Fatalf("采集指标失败: %v", err)
	}
	got := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			got[m.Name] = true
		}
	}
	for _, name := range []string{
		"http.server.request.duration",
		"http.server.active_requests",
		"llm.client.request.duration",
		"build.discovery.duration",
	} {
		if !got[name] {
			t.Errorf("指标 %s 未登记", name)
		}
	}
}

// TestRecordHelpersDoNotPanicWithoutSetup 校验便捷函数在任一装配状态下都安全，
// 便于主代理在启动早期或 exporter 缺失时直接接线。
func TestRecordHelpersDoNotPanicWithoutSetup(t *testing.T) {
	setInstruments(nil)
	ctx := context.Background()
	RecordHTTP(ctx, 0.01)
	RecordLLM(ctx, 0.02)
	RecordDiscovery(ctx, 0.03)
	addActiveRequests(ctx, 1)
	addActiveRequests(ctx, -1)
}

// TestParseEndpoint 覆盖 host:port、带协议 URL、带路径、insecure 参数与非法值。
func TestParseEndpoint(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		insecure bool
		host     string
		plain    bool
		wantErr  bool
	}{
		{"纯 host:port", "collector:4318", false, "collector:4318", false, false},
		{"http URL 自动明文", "http://collector:4318", false, "collector:4318", true, false},
		{"https 带路径丢弃路径", "https://collector:4318/v1/traces", false, "collector:4318", false, false},
		{"insecure 参数生效", "collector:4318", true, "collector:4318", true, false},
		{"空值表示禁用", "", false, "", false, false},
		{"缺少主机报错", "http:///v1/traces", false, "", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, plain, err := parseEndpoint(tc.in, tc.insecure)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v, wantErr=%v", err, tc.wantErr)
			}
			if host != tc.host || plain != tc.plain {
				t.Fatalf("得到 host=%q plain=%v，期望 %q/%v", host, plain, tc.host, tc.plain)
			}
		})
	}
}

// TestLoadSampleRate 校验默认值与非法值必须报错（不允许静默吞掉）。
func TestLoadSampleRate(t *testing.T) {
	t.Setenv("LUI_OTEL_SAMPLE_RATE", "")
	if v, err := loadSampleRate(); err != nil || v != defaultSampleRate {
		t.Fatalf("缺省应为 %v，得到 %v, err=%v", defaultSampleRate, v, err)
	}
	t.Setenv("LUI_OTEL_SAMPLE_RATE", "0.25")
	if v, err := loadSampleRate(); err != nil || v != 0.25 {
		t.Fatalf("合法采样率解析失败: %v, err=%v", v, err)
	}
	for _, bad := range []string{"abc", "1.5", "-0.1"} {
		t.Setenv("LUI_OTEL_SAMPLE_RATE", bad)
		if _, err := loadSampleRate(); err == nil {
			t.Fatalf("非法采样率 %q 应返回错误", bad)
		}
	}
}
