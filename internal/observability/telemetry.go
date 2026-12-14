package observability

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otlpmetrichttp "go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	otlptracehttp "go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

const (
	// instrumentationName 同时作为 tracer/meter 名与 otelhttp 的 operation 名。
	instrumentationName = "lui-for-all/backend"
	// defaultSampleRate 未设置采样率环境变量时全量采样，保证升级初期链路完整。
	defaultSampleRate = 1.0
	// metricExportInterval 指标周期性读数的间隔，避免高频导出压垮 collector。
	metricExportInterval = 30 * time.Second
)

// ErrTelemetryDisabled 表示未配置 OTLP exporter：此时只有本地 traceID 与日志。
// 调用方应据此记录 INFO 级说明，而不是把它当作启动失败。
var ErrTelemetryDisabled = errors.New("未配置 OTLP exporter，仅保留本地 traceID 与日志")

// instruments 集中保存四个预建指标，避免每次记录都重新创建 instrument。
type instruments struct {
	httpRequestDuration    metric.Float64Histogram
	activeRequests         metric.Int64UpDownCounter
	llmRequestDuration     metric.Float64Histogram
	buildDiscoveryDuration metric.Float64Histogram
}

var (
	instMu  sync.RWMutex
	instCur *instruments
)

func getInstruments() *instruments {
	instMu.RLock()
	defer instMu.RUnlock()
	return instCur
}

func setInstruments(inst *instruments) {
	instMu.Lock()
	defer instMu.Unlock()
	instCur = inst
}

// Setup 装配全局 TracerProvider / MeterProvider / W3C 传播器，并返回 shutdown。
// endpoint 为空时安装 no-op provider 并返回 ErrTelemetryDisabled，绝不伪造成功。
func Setup(ctx context.Context, endpoint, serviceName, serviceVersion string, insecure bool) (func(context.Context) error, error) {
	// 传播器是纯内存组件，未配置 exporter 时同样需要装配，
	// 保证 Inject/Extract 与 otelhttp 的跨进程传播行为始终一致。
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{},
	))

	host, plainHTTP, err := parseEndpoint(endpoint, insecure)
	if err != nil {
		return nil, err
	}
	if host == "" {
		// 显式回落到 no-op，避免残留上一次 Setup 装配的真实 provider。
		if err := installNoopProviders(); err != nil {
			return nil, err
		}
		return func(context.Context) error { return nil }, ErrTelemetryDisabled
	}

	rate, err := loadSampleRate()
	if err != nil {
		return nil, err
	}
	res, err := newResource(serviceName, serviceVersion)
	if err != nil {
		return nil, err
	}

	traceOpts := []otlptracehttp.Option{otlptracehttp.WithEndpoint(host)}
	metricOpts := []otlpmetrichttp.Option{otlpmetrichttp.WithEndpoint(host)}
	if plainHTTP {
		traceOpts = append(traceOpts, otlptracehttp.WithInsecure())
		metricOpts = append(metricOpts, otlpmetrichttp.WithInsecure())
	}

	traceExporter, err := otlptracehttp.New(ctx, traceOpts...)
	if err != nil {
		return nil, fmt.Errorf("创建 OTLP trace exporter 失败: %w", err)
	}
	metricExporter, err := otlpmetrichttp.New(ctx, metricOpts...)
	if err != nil {
		// traceExporter 已建立但尚未交给 provider 持有，必须立即关闭以免留下后台资源。
		if closeErr := traceExporter.Shutdown(ctx); closeErr != nil {
			return nil, fmt.Errorf("创建 OTLP metric exporter 失败: %w（同时关闭 trace exporter 失败: %v）", err, closeErr)
		}
		return nil, fmt.Errorf("创建 OTLP metric exporter 失败: %w", err)
	}

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(rate))),
		sdktrace.WithBatcher(traceExporter),
	)
	mp := sdkmetric.NewMeterProvider(
		sdkmetric.WithResource(res),
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metricExporter, sdkmetric.WithInterval(metricExportInterval))),
	)
	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)

	inst, err := newInstruments(mp.Meter(instrumentationName))
	if err != nil {
		// 半初始化状态不能留给调用方：先关闭 provider，再回落到 no-op。
		if shutdownErr := shutdownProviders(ctx, tp, mp); shutdownErr != nil {
			return nil, fmt.Errorf("预建指标失败: %w（同时关闭 provider 失败: %v）", err, shutdownErr)
		}
		if noopErr := installNoopProviders(); noopErr != nil {
			return nil, fmt.Errorf("预建指标失败: %w（回落 no-op 失败: %v）", err, noopErr)
		}
		return nil, fmt.Errorf("预建指标失败: %w", err)
	}
	setInstruments(inst)

	return func(shutdownCtx context.Context) error {
		return shutdownProviders(shutdownCtx, tp, mp)
	}, nil
}

// shutdownProviders 依次关闭两个 provider，用 errors.Join 汇总所有错误，
// 保证即使 TracerProvider 关闭失败，MeterProvider 也一定被 flush。
func shutdownProviders(ctx context.Context, tp *sdktrace.TracerProvider, mp *sdkmetric.MeterProvider) error {
	var errs []error
	if err := tp.Shutdown(ctx); err != nil {
		errs = append(errs, fmt.Errorf("关闭 TracerProvider 失败: %w", err))
	}
	if err := mp.Shutdown(ctx); err != nil {
		errs = append(errs, fmt.Errorf("关闭 MeterProvider 失败: %w", err))
	}
	return errors.Join(errs...)
}

// installNoopProviders 把所有全局入口固定为 no-op，保证未装配 exporter 时
// Middleware、StartSpan、Record* 都能安全调用，且不产生任何网络行为。
func installNoopProviders() error {
	tp := tracenoop.NewTracerProvider()
	mp := metricnoop.NewMeterProvider()
	inst, err := newInstruments(mp.Meter(instrumentationName))
	if err != nil {
		return fmt.Errorf("构造 no-op 指标失败: %w", err)
	}
	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)
	setInstruments(inst)
	return nil
}

// newResource 以 semconv 1.26.0 schema 描述服务身份，并合入 SDK 默认资源，
// 使导出的 span/metric 同时带上 telemetry.sdk.* 与进程信息。
func newResource(serviceName, serviceVersion string) (*resource.Resource, error) {
	if serviceName == "" {
		serviceName = instrumentationName
	}
	svc := resource.NewWithAttributes(
		semconv.SchemaURL,
		attribute.String("service.name", serviceName),
		attribute.String("service.version", serviceVersion),
	)
	res, err := resource.Merge(resource.Default(), svc)
	if err != nil {
		return nil, fmt.Errorf("构造 Resource 失败: %w", err)
	}
	return res, nil
}

// loadSampleRate 读取 LUI_OTEL_SAMPLE_RATE，缺省为 1.0（全量采样）。
// 非法值直接报错而不是悄悄取默认值，避免生产环境误以为采样率已生效。
func loadSampleRate() (float64, error) {
	raw := strings.TrimSpace(os.Getenv("LUI_OTEL_SAMPLE_RATE"))
	if raw == "" {
		return defaultSampleRate, nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, fmt.Errorf("LUI_OTEL_SAMPLE_RATE=%q 不是合法数字: %w", raw, err)
	}
	if v < 0 || v > 1 {
		return 0, fmt.Errorf("LUI_OTEL_SAMPLE_RATE=%v 必须落在 [0,1]", v)
	}
	return v, nil
}

// parseEndpoint 把 LUI_OTLP_ENDPOINT 归一化为 exporter 需要的 host[:port]。
// 允许 "host:4318"、"http://host:4318"、"https://host:4318/v1/traces" 等写法；
// OTLP HTTP exporter 会自行补齐 /v1/traces 与 /v1/metrics 路径，因此这里丢弃路径。
// plainHTTP 表示应启用 WithInsecure：显式 http:// 协议或调用方传入的 insecure。
func parseEndpoint(endpoint string, insecure bool) (host string, plainHTTP bool, err error) {
	ep := strings.TrimSpace(endpoint)
	if ep == "" {
		return "", false, nil
	}
	if !strings.Contains(ep, "://") {
		return ep, insecure, nil
	}
	u, parseErr := url.Parse(ep)
	if parseErr != nil {
		return "", false, fmt.Errorf("解析 LUI_OTLP_ENDPOINT %q 失败: %w", endpoint, parseErr)
	}
	if u.Host == "" {
		return "", false, fmt.Errorf("LUI_OTLP_ENDPOINT %q 缺少主机", endpoint)
	}
	return u.Host, insecure || u.Scheme == "http", nil
}

// newInstruments 一次性创建四个业务指标，任何一步失败都返回带上下文的错误。
func newInstruments(m metric.Meter) (*instruments, error) {
	httpDuration, err := m.Float64Histogram(
		"http.server.request.duration",
		metric.WithDescription("HTTP 服务端请求耗时"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, fmt.Errorf("创建 http.server.request.duration 失败: %w", err)
	}
	active, err := m.Int64UpDownCounter(
		"http.server.active_requests",
		metric.WithDescription("HTTP 服务端在途请求数"),
	)
	if err != nil {
		return nil, fmt.Errorf("创建 http.server.active_requests 失败: %w", err)
	}
	llmDuration, err := m.Float64Histogram(
		"llm.client.request.duration",
		metric.WithDescription("LLM 出站请求耗时"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, fmt.Errorf("创建 llm.client.request.duration 失败: %w", err)
	}
	discoveryDuration, err := m.Float64Histogram(
		"build.discovery.duration",
		metric.WithDescription("项目能力发现耗时"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, fmt.Errorf("创建 build.discovery.duration 失败: %w", err)
	}
	return &instruments{
		httpRequestDuration:    httpDuration,
		activeRequests:         active,
		llmRequestDuration:     llmDuration,
		buildDiscoveryDuration: discoveryDuration,
	}, nil
}

// RecordHTTP 把一次 HTTP 请求耗时（秒）写入 http.server.request.duration。
func RecordHTTP(ctx context.Context, durationSeconds float64, attrs ...attribute.KeyValue) {
	inst := getInstruments()
	if inst == nil {
		return
	}
	inst.httpRequestDuration.Record(ctx, durationSeconds, metric.WithAttributes(attrs...))
}

// RecordLLM 把一次 LLM 出站请求耗时（秒）写入 llm.client.request.duration。
func RecordLLM(ctx context.Context, durationSeconds float64, attrs ...attribute.KeyValue) {
	inst := getInstruments()
	if inst == nil {
		return
	}
	inst.llmRequestDuration.Record(ctx, durationSeconds, metric.WithAttributes(attrs...))
}

// RecordDiscovery 把一次能力发现耗时（秒）写入 build.discovery.duration。
func RecordDiscovery(ctx context.Context, durationSeconds float64, attrs ...attribute.KeyValue) {
	inst := getInstruments()
	if inst == nil {
		return
	}
	inst.buildDiscoveryDuration.Record(ctx, durationSeconds, metric.WithAttributes(attrs...))
}

// addActiveRequests 由 Middleware 在请求进入/离开时维护在途计数，
// 这是唯一能准确界定请求边界的位置，因此不暴露给业务层手动调用。
func addActiveRequests(ctx context.Context, delta int64) {
	if inst := getInstruments(); inst != nil {
		inst.activeRequests.Add(ctx, delta)
	}
}
