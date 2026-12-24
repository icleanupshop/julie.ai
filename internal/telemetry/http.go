package telemetry

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

const scope = "julie.ai/telemetry"

var (
	tracer = otel.Tracer(scope)
	meter  = otel.Meter(scope)

	mcpToolDuration, _ = meter.Float64Histogram("julie.mcp.tool.duration",
		metric.WithUnit("s"), metric.WithDescription("Duration of MCP tool calls handled by this server"))
)

// Handler instruments an HTTP server: one span per request (named after the
// matched route), standard HTTP server metrics, trace context extraction, and a
// structured access log. Health checks are neither traced nor logged.
func Handler(next http.Handler, service string) http.Handler {
	logged := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if isHealthCheck(request) {
			// Probes hit this every few seconds; logging them would drown real requests.
			next.ServeHTTP(writer, request)
			return
		}
		start := time.Now()
		recorder := &statusRecorder{ResponseWriter: writer, status: http.StatusOK}
		next.ServeHTTP(recorder, request)
		route := request.Pattern
		if route == "" {
			route = request.URL.Path
		}
		// Patterns from ServeMux look like "POST /sessions/{id}"; keep only the path.
		if _, path, found := strings.Cut(route, " "); found {
			route = path
		}
		trace.SpanFromContext(request.Context()).SetName(request.Method + " " + route)
		level := slog.LevelInfo
		if recorder.status >= 500 {
			level = slog.LevelError
		} else if recorder.status >= 400 {
			level = slog.LevelWarn
		}
		slog.Log(request.Context(), level, "http request",
			"http.request.method", request.Method,
			"http.route", route,
			"http.response.status_code", recorder.status,
			"duration_ms", time.Since(start).Milliseconds())
	})
	return otelhttp.NewHandler(logged, service,
		otelhttp.WithFilter(func(request *http.Request) bool { return !isHealthCheck(request) }),
		otelhttp.WithRouteTracking(),
	)
}

func isHealthCheck(request *http.Request) bool {
	return request.URL.Path == "/healthz"
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (recorder *statusRecorder) WriteHeader(status int) {
	recorder.status = status
	recorder.ResponseWriter.WriteHeader(status)
}

func (recorder *statusRecorder) Flush() {
	if flusher, ok := recorder.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (recorder *statusRecorder) Unwrap() http.ResponseWriter { return recorder.ResponseWriter }

// Transport instruments outgoing HTTP requests to internal services: client
// spans, HTTP client metrics, and W3C trace context injection.
func Transport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return otelhttp.NewTransport(base, otelhttp.WithSpanNameFormatter(func(_ string, request *http.Request) string {
		return "HTTP " + request.Method + " " + request.URL.Host
	}))
}

// RedactedTransport traces requests to an external API whose URLs carry secrets
// (for example Telegram's /bot<token>/ paths). It records a redacted URL, does not
// propagate trace context to the third party, and only creates spans inside an
// existing trace so idle long-polling doesn't generate root spans.
func RedactedTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return redactedTransport{base: base}
}

type redactedTransport struct{ base http.RoundTripper }

func (transport redactedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	parent := trace.SpanFromContext(request.Context())
	if !parent.SpanContext().IsValid() {
		return transport.base.RoundTrip(request)
	}
	ctx, span := tracer.Start(request.Context(), "HTTP "+request.Method+" "+request.URL.Host,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("http.request.method", request.Method),
			attribute.String("server.address", request.URL.Hostname()),
			attribute.String("url.full", RedactURL(request.URL)),
		))
	defer span.End()
	response, err := transport.base.RoundTrip(request.WithContext(ctx))
	if err != nil {
		span.SetStatus(codes.Error, "request failed")
		span.SetAttributes(attribute.String("error.type", "transport"))
		return nil, err
	}
	span.SetAttributes(attribute.Int("http.response.status_code", response.StatusCode))
	if response.StatusCode >= 400 {
		span.SetStatus(codes.Error, http.StatusText(response.StatusCode))
	}
	return response, nil
}

var secretPatterns = []struct {
	pattern     *regexp.Regexp
	replacement string
}{
	{regexp.MustCompile(`/bot[0-9]+:[A-Za-z0-9_-]+`), "/bot<redacted>"},
	{regexp.MustCompile(`\b[0-9]{6,12}:[A-Za-z0-9_-]{30,}\b`), "<redacted-telegram-token>"},
	{regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{8,}`), "Bearer <redacted>"},
	{regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`), "<redacted-aws-key>"},
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`), "<redacted-api-key>"},
}

// Redact removes known secret formats (bot tokens, bearer tokens, API keys).
func Redact(value string) string {
	for _, secret := range secretPatterns {
		value = secret.pattern.ReplaceAllString(value, secret.replacement)
	}
	return value
}

// RedactURL returns the URL without credentials, query string, or secrets in the path.
func RedactURL(address *url.URL) string {
	clean := *address
	clean.User = nil
	clean.RawQuery = ""
	clean.Fragment = ""
	clean.RawPath = ""
	return Redact(clean.String())
}

// MCPToolMiddleware traces each MCP tools/call handled by a server and records
// its duration and outcome.
func MCPToolMiddleware(next mcpserver.ToolHandlerFunc) mcpserver.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		name := request.Params.Name
		ctx, span := tracer.Start(ctx, "tools/call "+name, trace.WithAttributes(
			attribute.String("mcp.method.name", "tools/call"),
			attribute.String("gen_ai.operation.name", "execute_tool"),
			attribute.String("gen_ai.tool.name", name),
		))
		defer span.End()
		start := time.Now()
		result, err := next(ctx, request)
		outcome := "succeeded"
		switch {
		case err != nil:
			outcome = "failed"
			span.RecordError(err)
			span.SetStatus(codes.Error, "tool handler error")
		case result != nil && result.IsError:
			outcome = "failed"
			span.SetStatus(codes.Error, "tool returned an error")
			if message := toolResultText(result); message != "" {
				span.SetAttributes(attribute.String("julie.tool.error", Redact(message)))
			}
		}
		span.SetAttributes(attribute.String("julie.tool.outcome", outcome))
		mcpToolDuration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(
			attribute.String("gen_ai.tool.name", name), attribute.String("julie.tool.outcome", outcome)))
		if outcome == "failed" {
			slog.WarnContext(ctx, "mcp tool failed", "gen_ai.tool.name", name)
		}
		return result, err
	}
}

func toolResultText(result *mcp.CallToolResult) string {
	for _, item := range result.Content {
		if text, ok := item.(mcp.TextContent); ok {
			if runes := []rune(text.Text); len(runes) > 300 {
				return string(runes[:300])
			}
			return text.Text
		}
	}
	return ""
}
