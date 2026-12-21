package kafka

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/Mentigen/go-labs/internal/infra/retry"
	"github.com/Mentigen/go-labs/internal/model"
)

func (b *Broker) Publish(ctx context.Context, event model.Event) error {
	record := &kgo.Record{
		Topic: b.cfg.EventsTopic, Key: []byte(event.TripID.String()), Value: event.Payload,
		Headers: []kgo.RecordHeader{header("event_type", event.Type), header("event_id", event.ID.String()), header("content-type", "application/json")},
	}
	err := b.publish(ctx, record, true)
	result := "ok"
	if err != nil {
		result = "error"
	}

	b.metrics.published.Add(ctx, 1, metric.WithAttributes(attribute.String("event_type", event.Type), attribute.String("result", result)))
	return err
}

func retryable(err error) bool {
	return kerr.IsRetriable(err) || retry.Timeout(err) || errors.Is(err, io.EOF) || errors.Is(err, kgo.ErrRecordTimeout)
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
	err := b.retry.Do(ctx, "kafka", retryable, func() error {
		attempt := *record
		if err := b.records.ProduceSync(ctx, &attempt).FirstErr(); err != nil {
			return err
		}

		*record = attempt
		return nil
	})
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
