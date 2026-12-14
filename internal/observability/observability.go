// Package observability 提供结构化日志、进程内追踪标识与 OpenTelemetry 可观测性入口。
//
// 本文件保留 WithTrace/TraceFrom/NewTraceID 这套轻量标识：store、execution、
// runtime、app 等包把它写进日志与落库事件，升级到 W3C Trace Context 之后仍要
// 维持 X-Trace-ID 的既有语义，因此这四个函数的签名与行为一律不改动。
// OpenTelemetry 的装配在 telemetry.go，HTTP 链路接入在 middleware.go。
package observability

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"lui-for-all/backend/internal/contract"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

type traceKey struct{}

// NewLogger 建立 JSON 结构化日志；debug 为 true 时输出调试级别。
func NewLogger(debug bool) *slog.Logger {
	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
}

// WithTrace 把追踪标识放入上下文。空标识时生成一个新的本地 ID。
func WithTrace(ctx context.Context, traceID string) context.Context {
	if traceID == "" {
		traceID = NewTraceID()
	}
	return context.WithValue(ctx, traceKey{}, traceID)
}

// TraceFrom 从上下文取出追踪标识。
func TraceFrom(ctx context.Context) string {
	if v, ok := ctx.Value(traceKey{}).(string); ok {
		return v
	}
	return ""
}

// NewTraceID 生成全局唯一的追踪标识（去掉连字符，便于写入日志字段）。
func NewTraceID() string {
	return strings.ReplaceAll(contract.NewID(), "-", "")
}

// Tracer 返回当前全局 TracerProvider 上的 tracer。
// 采用函数而不是缓存变量，保证 Setup 装配之后调用的一定是已生效的 provider。
func Tracer(name string) trace.Tracer {
	return otel.Tracer(name)
}

// Meter 返回当前全局 MeterProvider 上的 meter。
func Meter(name string) metric.Meter {
	return otel.Meter(name)
}

// StartSpan 在指定 tracer 上开启 span，并把常用属性一次性写入。
func StartSpan(ctx context.Context, tracerName, spanName string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	return Tracer(tracerName).Start(ctx, spanName, trace.WithAttributes(attrs...))
}

// Inject 把当前上下文中的 W3C Trace Context 写入出站 HTTP 请求头。
// 供 llm/execution 等出站调用把本次请求的追踪链路传递给下游服务。
func Inject(ctx context.Context, h http.Header) {
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(h))
}

// Extract 从入站 HTTP 请求头恢复远端 W3C Trace Context。
// otelhttp 已在 Middleware 内完成提取，本函数供自定义入站入口显式使用。
func Extract(ctx context.Context, h http.Header) context.Context {
	return otel.GetTextMapPropagator().Extract(ctx, propagation.HeaderCarrier(h))
}
