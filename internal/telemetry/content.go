package telemetry

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.opentelemetry.io/otel/baggage"
)

const defaultContentMaxBytes = 16 << 10

// CaptureContent reports whether prompts, responses, and tool payloads may be
// recorded. It follows the OpenTelemetry GenAI convention variable and is off
// unless explicitly enabled.
func CaptureContent() bool {
	return strings.EqualFold(os.Getenv("OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT"), "true")
}

// LogContent records a content event (prompt, response, tool payload) to OTLP only.
// It does nothing unless content capture is enabled and exporting is configured.
func LogContent(ctx context.Context, event string, attrs ...any) {
	contentLogger.InfoContext(ctx, event, attrs...)
}

// Truncate limits value to JULIE_OTEL_CONTENT_MAX_BYTES (default 16 KiB) on a
// UTF-8 boundary and redacts secrets. The original length is reported separately.
func Truncate(value string) (string, int) {
	limit := defaultContentMaxBytes
	if configured, err := strconv.Atoi(os.Getenv("JULIE_OTEL_CONTENT_MAX_BYTES")); err == nil && configured > 0 {
		limit = configured
	}
	original := len(value)
	value = Redact(value)
	if len(value) <= limit {
		return value, original
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut] + fmt.Sprintf("…[truncated %d bytes]", len(value)-cut), original
}

// ContentAttrs returns slog attributes for a content field: the (truncated,
// redacted) value and its original size in bytes.
func ContentAttrs(key, value string) []any {
	truncated, size := Truncate(value)
	return []any{slog.String(key, truncated), slog.Int(key+".size", size)}
}

// Channel returns the channel the request arrived on (for example "telegram"),
// propagated as W3C baggage, or fallback when none was sent.
func Channel(ctx context.Context, fallback string) string {
	if value := baggage.FromContext(ctx).Member("julie.channel").Value(); value != "" {
		return value
	}
	return fallback
}

// WithChannel attaches the channel to outgoing requests as W3C baggage.
func WithChannel(ctx context.Context, channel string) context.Context {
	member, err := baggage.NewMember("julie.channel", channel)
	if err != nil {
		return ctx
	}
	bag, err := baggage.FromContext(ctx).SetMember(member)
	if err != nil {
		return ctx
	}
	return baggage.ContextWithBaggage(ctx, bag)
}

type conversationKey struct{}

// WithConversation records the session ID handling this request.
func WithConversation(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, conversationKey{}, id)
}

// Conversation returns the session ID set by WithConversation, if any.
func Conversation(ctx context.Context) string {
	id, _ := ctx.Value(conversationKey{}).(string)
	return id
}
