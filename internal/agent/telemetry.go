package agent

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"strconv"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"julie.ai/internal/knowledge"
	"julie.ai/internal/telemetry"
)

// Attribute names follow the OpenTelemetry GenAI semantic conventions where they
// exist (gen_ai.*); Julie-specific ones use the julie.* namespace.
const instrumentationScope = "julie.ai/agent"

var (
	tracer = otel.Tracer(instrumentationScope)
	meter  = otel.Meter(instrumentationScope)

	operationDuration = mustHistogram(meter.Float64Histogram("gen_ai.client.operation.duration",
		metric.WithUnit("s"), metric.WithDescription("Duration of GenAI model calls"),
		metric.WithExplicitBucketBoundaries(0.1, 0.25, 0.5, 1, 2, 4, 8, 16, 32, 64, 128)))
	tokenUsage = mustInt64Histogram(meter.Int64Histogram("gen_ai.client.token.usage",
		metric.WithUnit("{token}"), metric.WithDescription("Tokens used per model call, by gen_ai.token.type"),
		metric.WithExplicitBucketBoundaries(16, 64, 256, 1024, 4096, 16384, 65536, 262144)))
	outputTokenRate = mustHistogram(meter.Float64Histogram("julie.llm.output_token_rate",
		metric.WithUnit("{token}/s"), metric.WithDescription("Output tokens per second of model call time"),
		metric.WithExplicitBucketBoundaries(1, 2, 5, 10, 20, 40, 80, 160)))
	turnCount = mustCounter(meter.Int64Counter("julie.turns",
		metric.WithDescription("Agent turns, by channel and outcome")))
	turnDuration = mustHistogram(meter.Float64Histogram("julie.turn.duration",
		metric.WithUnit("s"), metric.WithDescription("End-to-end duration of agent turns"),
		metric.WithExplicitBucketBoundaries(0.5, 1, 2, 4, 8, 16, 32, 64, 128, 256)))
	turnModelCalls = mustInt64Histogram(meter.Int64Histogram("julie.agent.model_calls",
		metric.WithDescription("Model calls needed per agent turn"),
		metric.WithExplicitBucketBoundaries(1, 2, 3, 4, 6, 8, 12, 16)))
	toolCalls = mustCounter(meter.Int64Counter("julie.tool.calls",
		metric.WithDescription("Tool calls made by the agent, by tool and outcome")))
	toolDuration = mustHistogram(meter.Float64Histogram("julie.tool.duration",
		metric.WithUnit("s"), metric.WithDescription("Duration of agent tool calls")))
	webSearchOutcomes = mustCounter(meter.Int64Counter("julie.web_search.outcome",
		metric.WithDescription("Outcome of turns where the user explicitly requested web search")))
	retrievalResults = mustInt64Histogram(meter.Int64Histogram("julie.retrieval.results",
		metric.WithDescription("Passages returned per retrieval, by store"),
		metric.WithExplicitBucketBoundaries(0, 1, 2, 3, 5)))
	retrievalUnavailable = mustCounter(meter.Int64Counter("julie.retrieval.unavailable",
		metric.WithDescription("Retrievals that failed, by store")))
)

func mustHistogram(instrument metric.Float64Histogram, err error) metric.Float64Histogram {
	if err != nil {
		otel.Handle(err)
	}
	return instrument
}

func mustInt64Histogram(instrument metric.Int64Histogram, err error) metric.Int64Histogram {
	if err != nil {
		otel.Handle(err)
	}
	return instrument
}

func mustCounter(instrument metric.Int64Counter, err error) metric.Int64Counter {
	if err != nil {
		otel.Handle(err)
	}
	return instrument
}

// genAIProvider names the backend for gen_ai.provider.name. Julie talks to an
// OpenAI-compatible endpoint (normally the LiteLLM gateway), which hides the
// real provider, so the deployment states it.
func genAIProvider() string {
	if provider := os.Getenv("JULIE_GENAI_PROVIDER"); provider != "" {
		return provider
	}
	return "openai_compatible"
}

func serverAttributes(endpoint string) []attribute.KeyValue {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return nil
	}
	attrs := []attribute.KeyValue{attribute.String("server.address", parsed.Hostname())}
	if port, err := strconv.Atoi(parsed.Port()); err == nil {
		attrs = append(attrs, attribute.Int("server.port", port))
	}
	return attrs
}

// responseInfo carries the metadata of a chat completion response.
type responseInfo struct {
	ID           string
	Model        string
	FinishReason string
	InputTokens  int64
	OutputTokens int64
}

func recordChat(ctx context.Context, span trace.Span, model string, info responseInfo, elapsed time.Duration, err error) {
	common := []attribute.KeyValue{
		attribute.String("gen_ai.operation.name", "chat"),
		attribute.String("gen_ai.provider.name", genAIProvider()),
		attribute.String("gen_ai.request.model", model),
	}
	if info.Model != "" {
		common = append(common, attribute.String("gen_ai.response.model", info.Model))
	}
	if err != nil {
		errorType := errorType(ctx, err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "model call failed")
		span.SetAttributes(attribute.String("error.type", errorType))
		common = append(common, attribute.String("error.type", errorType))
	} else {
		span.SetAttributes(
			attribute.String("gen_ai.response.id", info.ID),
			attribute.String("gen_ai.response.model", info.Model),
			attribute.StringSlice("gen_ai.response.finish_reasons", []string{info.FinishReason}),
			attribute.Int64("gen_ai.usage.input_tokens", info.InputTokens),
			attribute.Int64("gen_ai.usage.output_tokens", info.OutputTokens),
		)
		if info.InputTokens > 0 {
			tokenUsage.Record(ctx, info.InputTokens, metric.WithAttributes(append(common, attribute.String("gen_ai.token.type", "input"))...))
		}
		if info.OutputTokens > 0 {
			tokenUsage.Record(ctx, info.OutputTokens, metric.WithAttributes(append(common, attribute.String("gen_ai.token.type", "output"))...))
			if seconds := elapsed.Seconds(); seconds > 0 {
				rate := float64(info.OutputTokens) / seconds
				span.SetAttributes(attribute.Float64("julie.llm.output_token_rate", rate))
				outputTokenRate.Record(ctx, rate, metric.WithAttributes(common...))
			}
		}
	}
	operationDuration.Record(ctx, elapsed.Seconds(), metric.WithAttributes(common...))
}

func errorType(ctx context.Context, err error) string {
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		return "timeout"
	case ctx.Err() == context.Canceled:
		return "canceled"
	default:
		return "model_error"
	}
}

// turnStats collects what happened during one Ask call for its span and metrics.
type turnStats struct {
	modelCalls    int
	searchOutcome string
	tools         []toolOutcome
}

func (agent *Agent) retrieve(ctx context.Context, store string, query string,
	search func(context.Context, string, int) ([]knowledge.Result, error)) ([]knowledge.Result, error) {
	ctx, span := tracer.Start(ctx, "retrieve "+store, trace.WithAttributes(
		attribute.String("julie.retrieval.store", store),
		attribute.Int("julie.retrieval.limit", 3),
	))
	defer span.End()
	results, err := search(ctx, query, 3)
	storeAttr := metric.WithAttributes(attribute.String("julie.retrieval.store", store))
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "retrieval failed")
		retrievalUnavailable.Add(ctx, 1, storeAttr)
		return nil, err
	}
	span.SetAttributes(attribute.Int("julie.retrieval.results", len(results)))
	retrievalResults.Record(ctx, int64(len(results)), storeAttr)
	return results, nil
}

// callTool runs one tool call inside an execute_tool span. name is the advertised
// tool name (or "unadvertised") so metrics keep a bounded set of values.
func (agent *Agent) callTool(ctx context.Context, name, callID string, call FunctionCall) (string, error) {
	ctx, span := tracer.Start(ctx, "execute_tool "+name, trace.WithAttributes(
		attribute.String("gen_ai.operation.name", "execute_tool"),
		attribute.String("gen_ai.tool.name", name),
		attribute.String("gen_ai.tool.type", "function"),
		attribute.String("gen_ai.tool.call.id", callID),
	))
	defer span.End()
	start := time.Now()
	var result string
	var err error
	if agent.MCPTools != nil {
		result, err = agent.MCPTools.Call(ctx, call)
	} else {
		result, err = agent.execute(ctx, call)
	}
	outcome := "succeeded"
	if err != nil {
		outcome = "failed"
		span.RecordError(err)
		span.SetStatus(codes.Error, "tool call failed")
	}
	span.SetAttributes(attribute.String("julie.tool.outcome", outcome), attribute.Int("julie.tool.result.size", len(result)))
	attrs := metric.WithAttributes(attribute.String("gen_ai.tool.name", name), attribute.String("julie.tool.outcome", outcome))
	toolCalls.Add(ctx, 1, attrs)
	toolDuration.Record(ctx, time.Since(start).Seconds(), attrs)
	if telemetry.CaptureContent() {
		fields := []any{"gen_ai.tool.name", name, "gen_ai.tool.call.id", callID, "julie.tool.outcome", outcome}
		fields = append(fields, telemetry.ContentAttrs("gen_ai.tool.call.arguments", call.Arguments)...)
		if err != nil {
			fields = append(fields, telemetry.ContentAttrs("gen_ai.tool.call.error", err.Error())...)
		} else {
			fields = append(fields, telemetry.ContentAttrs("gen_ai.tool.call.result", result)...)
		}
		telemetry.LogContent(ctx, "gen_ai.tool.message", fields...)
	}
	return result, err
}

func messagesJSON(messages []Message) string {
	data, err := json.Marshal(messages)
	if err != nil {
		return ""
	}
	return string(data)
}
