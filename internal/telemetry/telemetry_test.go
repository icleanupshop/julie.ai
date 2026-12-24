package telemetry

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestRedact(t *testing.T) {
	cases := map[string]string{
		"https://api.telegram.org/bot123456:AAH-abc_DEF/getUpdates":     "https://api.telegram.org/bot<redacted>/getUpdates",
		"token 1234567890:ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghij in text": "token <redacted-telegram-token> in text",
		"Authorization: Bearer abc.def-123456789":                       "Authorization: Bearer <redacted>",
		"key AKIAABCDEFGHIJKLMNOP here":                                 "key <redacted-aws-key> here",
		"nothing secret here":                                           "nothing secret here",
	}
	for input, want := range cases {
		if got := Redact(input); got != want {
			t.Errorf("Redact(%q) = %q, want %q", input, got, want)
		}
	}
	address, _ := url.Parse("https://user:pass@search.local/search?q=private+query#x")
	if got := RedactURL(address); got != "https://search.local/search" {
		t.Errorf("RedactURL = %q", got)
	}
}

func TestTruncateKeepsUTF8AndReportsSize(t *testing.T) {
	t.Setenv("JULIE_OTEL_CONTENT_MAX_BYTES", "5")
	value, size := Truncate("héllo wörld")
	if size != len("héllo wörld") || !utf8.ValidString(value) || !strings.HasPrefix(value, "héll") || !strings.Contains(value, "truncated") {
		t.Errorf("Truncate = %q, %d", value, size)
	}
}

func TestContentCaptureIsOffByDefault(t *testing.T) {
	t.Setenv("OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT", "")
	if CaptureContent() {
		t.Fatal("content capture must be opt-in")
	}
}

func TestChannelBaggage(t *testing.T) {
	ctx := WithChannel(context.Background(), "telegram")
	if got := Channel(ctx, "http"); got != "telegram" {
		t.Errorf("Channel = %q", got)
	}
	if got := Channel(context.Background(), "http"); got != "http" {
		t.Errorf("fallback Channel = %q", got)
	}
}

var (
	recorderOnce sync.Once
	recorder     *tracetest.InMemoryExporter
)

// installRecorder sets one in-memory tracer provider for the package (the global
// tracer only delegates to the first provider) and clears recorded spans.
func installRecorder(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	recorderOnce.Do(func() {
		recorder = tracetest.NewInMemoryExporter()
		otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSyncer(recorder)))
		otel.SetTextMapPropagator(propagation.TraceContext{})
	})
	recorder.Reset()
	return recorder
}

func TestHandlerNamesSpansByRouteAndSkipsHealthChecks(t *testing.T) {
	exporter := installRecorder(t)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	mux := http.NewServeMux()
	mux.HandleFunc("POST /sessions/{id}/messages", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	handler := Handler(mux, "test")
	for _, request := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/sessions/abc/messages", nil),
		httptest.NewRequest(http.MethodGet, "/healthz", nil),
	} {
		handler.ServeHTTP(httptest.NewRecorder(), request)
	}
	spans := exporter.GetSpans()
	if len(spans) != 1 || spans[0].Name != "POST /sessions/{id}/messages" {
		names := []string{}
		for _, span := range spans {
			names = append(names, span.Name)
		}
		t.Fatalf("spans = %v, want only the route span", names)
	}
	if lines := strings.Count(logs.String(), "\n"); lines != 1 || strings.Contains(logs.String(), "/healthz") {
		t.Errorf("access log = %q, want one line for the route and none for /healthz", logs.String())
	}
}

func TestRedactedTransport(t *testing.T) {
	exporter := installRecorder(t)
	var traceparent string
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		traceparent = request.Header.Get("traceparent")
	}))
	defer server.Close()
	client := &http.Client{Transport: RedactedTransport(nil)}

	// Outside a trace (idle polling): no span.
	request, _ := http.NewRequest(http.MethodGet, server.URL+"/bot1:SECRET/getUpdates?offset=1", nil)
	if _, err := client.Do(request); err != nil {
		t.Fatal(err)
	}
	if len(exporter.GetSpans()) != 0 {
		t.Fatal("request outside a trace must not create a span")
	}

	ctx, parent := otel.Tracer("test").Start(context.Background(), "parent")
	request, _ = http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/bot1:SECRET/sendMessage?x=1", nil)
	if _, err := client.Do(request); err != nil {
		t.Fatal(err)
	}
	parent.End()
	spans := exporter.GetSpans()
	if len(spans) != 2 {
		t.Fatalf("recorded %d spans, want parent and client span", len(spans))
	}
	if traceparent != "" {
		t.Error("trace context must not be sent to the external API")
	}
	for _, span := range spans {
		for _, kv := range span.Attributes {
			if strings.Contains(kv.Value.Emit(), "SECRET") || strings.Contains(kv.Value.Emit(), "x=1") {
				t.Errorf("span %q leaked %s=%s", span.Name, kv.Key, kv.Value.Emit())
			}
		}
	}
}

func TestSetupWithoutEndpointIsNoop(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	if Enabled() {
		t.Fatal("telemetry must be disabled without an endpoint")
	}
	stop, err := Start("test")
	if err != nil {
		t.Fatal(err)
	}
	stop()
}
