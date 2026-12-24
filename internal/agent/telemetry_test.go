package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"julie.ai/internal/telemetry"
)

var (
	spanExporterOnce sync.Once
	spanExporter     *tracetest.InMemoryExporter
)

// recordedSpans installs an in-memory tracer provider once for the package and
// clears previously recorded spans.
func recordedSpans(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	spanExporterOnce.Do(func() {
		spanExporter = tracetest.NewInMemoryExporter()
		otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSyncer(spanExporter)))
		otel.SetTextMapPropagator(propagation.TraceContext{})
	})
	spanExporter.Reset()
	return spanExporter
}

func spanByName(t *testing.T, spans tracetest.SpanStubs, name string) tracetest.SpanStub {
	t.Helper()
	for _, span := range spans {
		if span.Name == name {
			return span
		}
	}
	names := make([]string, 0, len(spans))
	for _, span := range spans {
		names = append(names, span.Name)
	}
	t.Fatalf("no span %q; recorded: %s", name, strings.Join(names, ", "))
	return tracetest.SpanStub{}
}

func attributeValue(span tracetest.SpanStub, key string) (attribute.Value, bool) {
	for _, kv := range span.Attributes {
		if string(kv.Key) == key {
			return kv.Value, true
		}
	}
	return attribute.Value{}, false
}

func TestCompleteRecordsUsageAndPropagatesTraceContext(t *testing.T) {
	exporter := recordedSpans(t)
	var traceparent string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		traceparent = request.Header.Get("traceparent")
		_, _ = writer.Write([]byte(`{"id":"resp-1","model":"qwen3.5:9b","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":42,"completion_tokens":7}}`))
	}))
	defer server.Close()
	client := NewClient(Config{}, Model{ID: "julie-default", URL: server.URL})
	if _, err := client.Complete(context.Background(), []Message{{Role: "user", Content: "hello"}}, nil); err != nil {
		t.Fatal(err)
	}
	chat := spanByName(t, exporter.GetSpans(), "chat julie-default")
	for key, want := range map[string]any{
		"gen_ai.operation.name":      "chat",
		"gen_ai.request.model":       "julie-default",
		"gen_ai.response.model":      "qwen3.5:9b",
		"gen_ai.response.id":         "resp-1",
		"gen_ai.usage.input_tokens":  int64(42),
		"gen_ai.usage.output_tokens": int64(7),
	} {
		value, ok := attributeValue(chat, key)
		if !ok || value.AsInterface() != want {
			t.Errorf("%s = %v, want %v", key, value.AsInterface(), want)
		}
	}
	if !strings.Contains(traceparent, chat.SpanContext.TraceID().String()) {
		t.Errorf("model request traceparent %q does not carry trace %s", traceparent, chat.SpanContext.TraceID())
	}
}

func TestAskRecordsTurnAndToolSpans(t *testing.T) {
	exporter := recordedSpans(t)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests++
		if requests == 1 {
			_, _ = writer.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-1","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"private-query\"}"}}]}}],"usage":{"prompt_tokens":10,"completion_tokens":3}}`))
			return
		}
		_, _ = writer.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"done"}}],"usage":{"prompt_tokens":20,"completion_tokens":4}}`))
	}))
	defer server.Close()
	agent := New(NewClient(Config{}, Model{ID: "test", URL: server.URL, ToolCalling: true}), nil, 4)
	agent.MCPTools = &searchTestProvider{advertise: true}
	ctx := telemetry.WithConversation(context.Background(), "session-1")
	if _, err := agent.Ask(ctx, "What changed today?"); err != nil {
		t.Fatal(err)
	}
	spans := exporter.GetSpans()
	turn := spanByName(t, spans, "invoke_agent julie")
	tool := spanByName(t, spans, "execute_tool web_search")
	if tool.Parent.SpanID() != turn.SpanContext.SpanID() {
		t.Error("tool span is not a child of the turn span")
	}
	if value, _ := attributeValue(turn, "gen_ai.conversation.id"); value.AsString() != "session-1" {
		t.Errorf("conversation id = %q", value.AsString())
	}
	if value, _ := attributeValue(turn, "julie.agent.model_calls"); value.AsInt64() != 2 {
		t.Errorf("model calls = %d, want 2", value.AsInt64())
	}
	if value, _ := attributeValue(tool, "gen_ai.tool.call.id"); value.AsString() != "call-1" {
		t.Errorf("tool call id = %q", value.AsString())
	}
	// Content capture is off by default: no span may contain prompt or tool text.
	for _, span := range spans {
		for _, kv := range span.Attributes {
			if text := kv.Value.Emit(); strings.Contains(text, "private-query") || strings.Contains(text, "What changed") {
				t.Errorf("span %q leaked content in %s", span.Name, kv.Key)
			}
		}
	}
}
