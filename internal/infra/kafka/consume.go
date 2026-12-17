package kafka

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/Mentigen/go-labs/internal/consumer/tripcommands"
	"github.com/Mentigen/go-labs/internal/domain/trip"
)

const (
	maxPollRecords      = 16
	maxPartitionWorkers = 4
)

func (b *Broker) consume() {
	for b.pollCtx.Err() == nil {
		fetches := b.client.PollRecords(b.pollCtx, maxPollRecords)
		if b.pollCtx.Err() == nil {
			for _, err := range fetches.Errors() {
				b.logger.WarnContext(b.pollCtx, "fetch commands", "partition", err.Partition, "error", err.Err)
			}
		}

		b.batch(fetches)
		b.client.AllowRebalance()
	}
}

func (b *Broker) batch(fetches kgo.Fetches) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, maxPartitionWorkers)
	failed := make(chan *kgo.Record, maxPollRecords)
	fetches.EachPartition(func(p kgo.FetchTopicPartition) {
		if len(p.Records) == 0 {
			return
		}

		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if r := b.partition(b.pollCtx, b.workCtx, p.Records); r != nil {
				failed <- r
			}
		})
	})
	wg.Wait()
	close(failed)
	offsets := make(map[int32]kgo.EpochOffset)
	for r := range failed {
		offsets[r.Partition] = kgo.EpochOffset{Epoch: r.LeaderEpoch, Offset: r.Offset}
	}

	if len(offsets) > 0 {
		b.client.SetOffsets(map[string]map[int32]kgo.EpochOffset{b.cfg.CommandsTopic: offsets})
	}
}

func (b *Broker) partition(poll, work context.Context, records []*kgo.Record) *kgo.Record {
	for _, r := range records {
		if poll.Err() != nil {
			return nil
		}

		if err := b.process(work, r); err != nil {
			b.logger.ErrorContext(work, "command offset unconfirmed", "topic", r.Topic, "partition", r.Partition, "offset", r.Offset, "error", err)
			return r
		}
	}

	return nil
}

func (b *Broker) process(ctx context.Context, r *kgo.Record) error {
	ctx = b.propagator.Extract(ctx, recordHeaders{r})
	ctx, span := b.tracer.Start(ctx, "consume", trace.WithSpanKind(trace.SpanKindConsumer), trace.WithAttributes(attribute.String("messaging.destination.name", r.Topic)))
	defer span.End()
	created, err := tripcommands.Handle(ctx, r.Value, b.creator)
	result := "ok"
	switch {
	case err != nil:
		if ctx.Err() != nil {
			return ctx.Err()
		}

		span.RecordError(err)
		if publishErr := b.publish(ctx, b.deadLetter(r, err), false); publishErr != nil {
			span.SetStatus(codes.Error, "DLQ publish failed")
			return fmt.Errorf("command failed (%v): %w", err, publishErr)
		}

		b.logger.ErrorContext(ctx, "command routed to DLQ", "topic", r.Topic, "partition", r.Partition, "offset", r.Offset, "error", err)
		result = "dlq"
	case !created:
		result = "duplicate"
	}

	b.metrics.consumed.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))

	commitCtx, cancel := context.WithTimeout(ctx, b.cfg.Timeout)
	defer cancel()
	if err := b.records.CommitRecords(commitCtx, r); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "commit failed")
		return fmt.Errorf("commit offset: %w", err)
	}

	return nil
}

func (b *Broker) deadLetter(r *kgo.Record, cause error) *kgo.Record {
	reason := "processing_error"
	var validation *trip.ValidationError
	switch {
	case errors.As(cause, &validation):
		reason = "invalid_command"
	case errors.Is(cause, trip.ErrDriverBusy):
		reason = "driver_busy"
	}

	headers := append(slices.Clone(r.Headers),
		header("dlq.reason", reason),
		header("dlq.error", cause.Error()),
		header("dlq.original_topic", r.Topic),
		header("dlq.original_partition", strconv.FormatInt(int64(r.Partition), 10)),
		header("dlq.original_offset", strconv.FormatInt(r.Offset, 10)),
		header("dlq.occurred_at", time.Now().UTC().Format(time.RFC3339Nano)))
	return &kgo.Record{Topic: b.cfg.DLQTopic, Key: r.Key, Value: r.Value, Headers: headers}
}
