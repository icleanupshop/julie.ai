package telegram

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"julie.ai/internal/telemetry"
)

var (
	tracer = otel.Tracer("julie.ai/telegram")
	meter  = otel.Meter("julie.ai/telegram")

	updates, _      = meter.Int64Counter("telegram.updates", metric.WithDescription("Telegram updates processed, by outcome"))
	messagesSent, _ = meter.Int64Counter("telegram.messages_sent", metric.WithDescription("Messages sent to Telegram"))
	pollErrors, _   = meter.Int64Counter("telegram.poll_errors", metric.WithDescription("Failed Telegram getUpdates calls"))
)

// tracedUpdate handles one update as the root of its own trace. The channel is
// sent to Julie as baggage so its turn metrics can tell Telegram traffic apart.
func (service *Service) tracedUpdate(ctx context.Context, item update) error {
	ctx = telemetry.WithChannel(ctx, "telegram")
	attrs := []attribute.KeyValue{attribute.Int64("telegram.update_id", item.ID)}
	if item.Message != nil && item.Message.From != nil {
		attrs = append(attrs, attribute.String("enduser.pseudo.id", pseudonym(item.Message.From.ID)))
	}
	ctx, span := tracer.Start(ctx, "telegram.update", trace.WithNewRoot(), trace.WithAttributes(attrs...))
	defer span.End()
	err := service.processUpdate(ctx, item)
	outcome := "succeeded"
	if err != nil {
		outcome = "failed"
		span.RecordError(err)
		span.SetStatus(codes.Error, "update processing failed")
	}
	updates.Add(ctx, 1, metric.WithAttributes(attribute.String("telegram.outcome", outcome)))
	return err
}

// pseudonym identifies a Telegram user in telemetry without exposing their ID.
func pseudonym(userID int64) string {
	sum := sha256.Sum256([]byte("julie-telegram:" + strconv.FormatInt(userID, 10)))
	return hex.EncodeToString(sum[:8])
}
