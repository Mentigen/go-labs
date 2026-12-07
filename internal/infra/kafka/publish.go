package kafka

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/Mentigen/go-labs/internal/domain/trip"
)

const completedType = "trip.completed"

type completedEvent struct {
	EventID    uuid.UUID `json:"event_id"`
	EventType  string    `json:"event_type"`
	TripID     uuid.UUID `json:"trip_id"`
	UserID     uuid.UUID `json:"user_id"`
	DriverID   uuid.UUID `json:"driver_id"`
	Price      int64     `json:"price"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	OccurredAt time.Time `json:"occurred_at"`
}

func (b *Broker) PublishCompleted(ctx context.Context, t trip.Trip) error {
	id := uuid.New()
	body, err := encodeCompleted(t, id)
	if err == nil {
		record := &kgo.Record{
			Topic: b.cfg.EventsTopic,
			Key:   []byte(t.ID.String()),
			Value: body,
			Headers: []kgo.RecordHeader{
				header("event_type", completedType),
				header("event_id", id.String()),
				header("content-type", "application/json"),
			},
		}
		err = b.publish(ctx, record, true)
	}

	result := "ok"
	if err != nil {
		result = "error"
		b.logger.ErrorContext(ctx, "failed to publish completed trip", "trip_id", t.ID, "event_id", id, "error", err)
	}

	b.metrics.published.Add(ctx, 1, metric.WithAttributes(attribute.String("event_type", completedType), attribute.String("result", result)))
	return err
}

func encodeCompleted(t trip.Trip, id uuid.UUID) ([]byte, error) {
	if t.FinishedAt == nil {
		return nil, errors.New("completed trip must have a finish time")
	}

	return json.Marshal(completedEvent{
		EventID:    id,
		EventType:  completedType,
		TripID:     t.ID,
		UserID:     t.UserID,
		DriverID:   t.DriverID,
		Price:      t.Price,
		StartedAt:  t.StartedAt.UTC(),
		FinishedAt: t.FinishedAt.UTC(),
		OccurredAt: time.Now().UTC(),
	})
}

func (b *Broker) publish(ctx context.Context, record *kgo.Record, inject bool) error {
	ctx, cancel := context.WithTimeout(ctx, b.cfg.Timeout)
	defer cancel()
	dest := attribute.String("messaging.destination.name", record.Topic)
	ctx, span := b.tracer.Start(ctx, "publish", trace.WithSpanKind(trace.SpanKindProducer), trace.WithAttributes(dest))
	defer span.End()
	if inject {
		b.propagator.Inject(ctx, recordHeaders{record})
	}

	started := time.Now()
	err := b.records.ProduceSync(ctx, record).FirstErr()
	b.metrics.publishDuration.Record(ctx, time.Since(started).Seconds(), metric.WithAttributes(dest))
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "publish failed")
		return fmt.Errorf("publish to %s: %w", record.Topic, err)
	}

	return nil
}

type recordHeaders struct{ *kgo.Record }

func (h recordHeaders) Get(key string) string {
	for i := len(h.Headers) - 1; i >= 0; i-- {
		if h.Headers[i].Key == key {
			return string(h.Headers[i].Value)
		}
	}

	return ""
}

func (h recordHeaders) Set(key, value string) { h.Headers = append(h.Headers, header(key, value)) }

func (h recordHeaders) Keys() []string {
	keys := make([]string, 0, len(h.Headers))
	for _, v := range h.Headers {
		keys = append(keys, v.Key)
	}

	return keys
}

func header(key, value string) kgo.RecordHeader {
	return kgo.RecordHeader{Key: key, Value: []byte(value)}
}
