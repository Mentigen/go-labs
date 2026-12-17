package kafka

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.uber.org/mock/gomock"

	"github.com/Mentigen/go-labs/internal/domain/trip"
)

const testCommands = "commands"

func testBroker(t *testing.T) (*Broker, *MockrecordClient, *tracetest.SpanRecorder) {
	t.Helper()
	spans := tracetest.NewSpanRecorder()
	records := NewMockrecordClient(gomock.NewController(t))
	broker := &Broker{
		cfg:        Config{EventsTopic: "events", CommandsTopic: testCommands, DLQTopic: "dlq", Timeout: time.Second},
		logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		tracer:     sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)).Tracer("test"),
		propagator: propagation.TraceContext{},
		metrics:    instruments{consumed: noop.Int64Counter{}, published: noop.Int64Counter{}, publishDuration: noop.Float64Histogram{}},
		records:    records,
		pollCtx:    t.Context(),
		workCtx:    t.Context(),
	}
	return broker, records, spans
}

func TestPublishCompletedContractAndTrace(t *testing.T) {
	b, io, spans := testBroker(t)
	var published *kgo.Record
	io.EXPECT().ProduceSync(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, r ...*kgo.Record) kgo.ProduceResults {
		published = r[0]
		return kgo.ProduceResults{{Record: published}}
	}).Times(2)
	finished := time.Date(2026, 8, 24, 16, 0, 0, 0, time.FixedZone("UTC+3", 10800))
	journey := trip.Trip{ID: uuid.New(), UserID: uuid.New(), DriverID: uuid.New(), Price: 1<<53 + 1, StartedAt: finished.Add(-time.Minute), FinishedAt: &finished}
	before := time.Now()
	require.NoError(t, b.PublishCompleted(t.Context(), journey))
	after := time.Now()
	require.Equal(t, "events", published.Topic)
	require.Equal(t, journey.ID.String(), string(published.Key))
	var body struct {
		EventID    string    `json:"event_id"`
		EventType  string    `json:"event_type"`
		TripID     uuid.UUID `json:"trip_id"`
		UserID     uuid.UUID `json:"user_id"`
		DriverID   uuid.UUID `json:"driver_id"`
		Price      int64     `json:"price"`
		StartedAt  string    `json:"started_at"`
		FinishedAt string    `json:"finished_at"`
		OccurredAt time.Time `json:"occurred_at"`
	}
	require.NoError(t, json.Unmarshal(published.Value, &body))
	headers := headerMap(published)
	_, err := uuid.Parse(headers["event_id"])
	require.NoError(t, err)
	require.Equal(t, headers["event_id"], body.EventID)
	require.Equal(t, "trip.completed", headers["event_type"])
	require.Equal(t, "application/json", headers["content-type"])
	require.Equal(t, "trip.completed", body.EventType)
	require.Equal(t, journey.ID, body.TripID)
	require.Equal(t, journey.UserID, body.UserID)
	require.Equal(t, journey.DriverID, body.DriverID)
	require.Equal(t, journey.Price, body.Price)
	require.WithinRange(t, body.OccurredAt, before, after)
	require.Same(t, time.UTC, body.OccurredAt.Location())
	require.Equal(t, "2026-08-24T13:00:00Z", body.FinishedAt)
	require.Equal(t, "2026-08-24T12:59:00Z", body.StartedAt)
	require.Contains(t, headers["traceparent"], spans.Ended()[0].SpanContext().SpanID().String())

	journey.ID = uuid.New()
	require.NoError(t, b.PublishCompleted(t.Context(), journey))
	secondID, err := uuid.Parse(headerMap(published)["event_id"])
	require.NoError(t, err)
	require.NotEqual(t, body.EventID, secondID.String())
}

func headerMap(r *kgo.Record) map[string]string {
	headers := make(map[string]string)
	for _, h := range r.Headers {
		headers[h.Key] = string(h.Value)
	}

	return headers
}

func TestInvalidCommandAcknowledgement(t *testing.T) {
	record := &kgo.Record{
		Topic:     testCommands,
		Partition: 2,
		Offset:    19,
		Key:       []byte("driver"),
		Value:     []byte{0xff},
		Headers:   []kgo.RecordHeader{{Key: "custom", Value: []byte("abc")}},
	}

	t.Run("failed DLQ write leaves offset uncommitted", func(t *testing.T) {
		broker, client, _ := testBroker(t)
		var logs bytes.Buffer
		broker.logger = slog.New(slog.NewTextHandler(&logs, nil))

		unavailable := errors.New("DLQ unavailable")
		client.EXPECT().ProduceSync(gomock.Any(), gomock.Any()).Return(kgo.ProduceResults{{Err: unavailable}})

		err := broker.process(t.Context(), record)

		require.ErrorIs(t, err, unavailable)
		require.ErrorContains(t, err, "decode command")
		require.NotContains(t, logs.String(), "command routed to DLQ")
	})

	t.Run("DLQ acknowledgement allows commit", func(t *testing.T) {
		broker, client, _ := testBroker(t)
		var logs bytes.Buffer
		broker.logger = slog.New(slog.NewTextHandler(&logs, nil))

		var letter *kgo.Record
		gomock.InOrder(
			client.EXPECT().ProduceSync(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, records ...*kgo.Record) kgo.ProduceResults {
				letter = records[0]
				return kgo.ProduceResults{{Record: letter}}
			}),
			client.EXPECT().CommitRecords(gomock.Any(), record).Return(nil),
		)

		err := broker.process(t.Context(), record)

		require.NoError(t, err)
		require.Contains(t, logs.String(), "command routed to DLQ")
		require.NotNil(t, letter)
		require.Equal(t, "dlq", letter.Topic)
		require.Equal(t, record.Key, letter.Key)
		require.Equal(t, record.Value, letter.Value)

		headers := headerMap(letter)
		require.Equal(t, "abc", headers["custom"])
		require.Equal(t, testCommands, headers["dlq.original_topic"])
		require.Equal(t, "2", headers["dlq.original_partition"])
		require.Equal(t, "19", headers["dlq.original_offset"])
		for _, name := range []string{"dlq.reason", "dlq.error", "dlq.occurred_at"} {
			require.NotEmpty(t, headers[name], name)
		}
	})
}

func TestFailedCommitStopsPartitionAtUnacknowledgedRecord(t *testing.T) {
	broker, client, _ := testBroker(t)
	first := &kgo.Record{Topic: testCommands, Partition: 2, Offset: 12, LeaderEpoch: 3}
	next := &kgo.Record{Topic: testCommands, Partition: 2, Offset: 13}
	client.EXPECT().ProduceSync(gomock.Any(), gomock.Any()).Return(kgo.ProduceResults{{}})
	client.EXPECT().CommitRecords(gomock.Any(), first).Return(errors.New("commit failed"))

	resumeAt := broker.partition(t.Context(), t.Context(), []*kgo.Record{first, next})

	require.Same(t, first, resumeAt)
}

func TestBatchProcessesPartitionsConcurrentlyWithinWorkerLimit(t *testing.T) {
	const partitions = maxPartitionWorkers + 1
	topic := kgo.FetchTopic{Topic: testCommands}
	for i := range int32(partitions) {
		record := &kgo.Record{Topic: testCommands, Partition: i}
		topic.Partitions = append(topic.Partitions, kgo.FetchPartition{Partition: i, Records: []*kgo.Record{record}})
	}

	synctest.Test(t, func(t *testing.T) {
		b, client, _ := testBroker(t)
		entered := make(chan struct{}, partitions)
		release := make(chan struct{})
		client.EXPECT().ProduceSync(gomock.Any(), gomock.Any()).Return(kgo.ProduceResults{{}}).Times(partitions)
		client.EXPECT().CommitRecords(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, ...*kgo.Record) error {
			entered <- struct{}{}
			<-release
			return nil
		}).Times(partitions)
		go b.batch(kgo.Fetches{{Topics: []kgo.FetchTopic{topic}}})
		synctest.Wait()
		pending := len(entered)
		close(release)
		synctest.Wait()
		require.Greater(t, pending, 1)
		require.LessOrEqual(t, pending, maxPartitionWorkers)
		require.Len(t, entered, partitions)
	})
}

func TestIncompleteTripCannotPublishCompletion(t *testing.T) {
	b, _, _ := testBroker(t)
	require.Error(t, b.PublishCompleted(t.Context(), trip.Trip{ID: uuid.New()}))
}
