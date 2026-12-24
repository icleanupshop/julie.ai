// Package telemetry configures OpenTelemetry traces, metrics, and logs for Julie's
// services, plus structured JSON logging that carries trace context.
//
// Exporting is enabled only when an OTLP endpoint is configured through the
// standard OTEL_EXPORTER_OTLP_* environment variables. Without one, services still
// get JSON logs on stderr and no-op telemetry, so behaviour is unchanged.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/log/global"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// contentLogger receives prompt/response records. It only ever writes to OTLP,
// never to stderr, so personal content stays out of `kubectl logs`.
var contentLogger = slog.New(slog.DiscardHandler)

// Setup configures global providers and the default slog logger for service.
// The returned function flushes and stops exporters; call it before exiting.
func Setup(ctx context.Context, service string) (func(context.Context) error, error) {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	stderr := traceContextHandler{slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: logLevel()})}
	if !Enabled() {
		slog.SetDefault(slog.New(stderr))
		return func(context.Context) error { return nil }, nil
	}
	res, err := resource.New(ctx,
		resource.WithAttributes(attribute.String("service.name", service)),
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
	)
	if err != nil {
		return nil, fmt.Errorf("telemetry resource: %w", err)
	}
	traceExporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("trace exporter: %w", err)
	}
	metricExporter, err := otlpmetrichttp.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("metric exporter: %w", err)
	}
	logExporter, err := otlploghttp.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("log exporter: %w", err)
	}
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithResource(res), sdktrace.WithBatcher(traceExporter))
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithResource(res),
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metricExporter, sdkmetric.WithInterval(30*time.Second))))
	loggerProvider := sdklog.NewLoggerProvider(sdklog.WithResource(res), sdklog.WithProcessor(sdklog.NewBatchProcessor(logExporter)))
	otel.SetTracerProvider(tracerProvider)
	otel.SetMeterProvider(meterProvider)
	global.SetLoggerProvider(loggerProvider)
	otlpLogs := otelslog.NewHandler("julie.ai/"+service, otelslog.WithLoggerProvider(loggerProvider))
	slog.SetDefault(slog.New(slog.NewMultiHandler(stderr, otlpLogs)))
	if CaptureContent() {
		contentLogger = slog.New(otelslog.NewHandler("julie.ai/content", otelslog.WithLoggerProvider(loggerProvider)))
	}
	return func(ctx context.Context) error {
		return errors.Join(tracerProvider.Shutdown(ctx), meterProvider.Shutdown(ctx), loggerProvider.Shutdown(ctx))
	}, nil
}

// Enabled reports whether an OTLP endpoint is configured and the SDK is not disabled.
func Enabled() bool {
	if strings.EqualFold(os.Getenv("OTEL_SDK_DISABLED"), "true") {
		return false
	}
	for _, name := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"} {
		if os.Getenv(name) != "" {
			return true
		}
	}
	return false
}

func logLevel() slog.Level {
	var level slog.Level
	if err := level.UnmarshalText([]byte(os.Getenv("JULIE_LOG_LEVEL"))); err != nil {
		return slog.LevelInfo
	}
	return level
}

// traceContextHandler adds trace_id and span_id to JSON log lines so stderr logs
// can be joined with traces.
type traceContextHandler struct{ slog.Handler }

func (handler traceContextHandler) Handle(ctx context.Context, record slog.Record) error {
	if span := trace.SpanContextFromContext(ctx); span.IsValid() {
		record.AddAttrs(slog.String("trace_id", span.TraceID().String()), slog.String("span_id", span.SpanID().String()))
	}
	return handler.Handler.Handle(ctx, record)
}

func (handler traceContextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return traceContextHandler{handler.Handler.WithAttrs(attrs)}
}

func (handler traceContextHandler) WithGroup(name string) slog.Handler {
	return traceContextHandler{handler.Handler.WithGroup(name)}
}

// Start is Setup for a program's main function: it returns a stop function that
// flushes telemetry with a 5 second limit.
func Start(service string) (func(), error) {
	shutdown, err := Setup(context.Background(), service)
	if err != nil {
		return nil, err
	}
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdown(ctx); err != nil {
			slog.Warn("telemetry shutdown failed", "error", err.Error())
		}
	}, nil
}
