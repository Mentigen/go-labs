//go:build integration

package kafka

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/attribute"
	meternoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/mock/gomock"

	"github.com/Mentigen/go-labs/internal/config"
	"github.com/Mentigen/go-labs/internal/infra/postgres"
	"github.com/Mentigen/go-labs/internal/infra/postgres/transaction"
	"github.com/Mentigen/go-labs/internal/infra/retry"
	"github.com/Mentigen/go-labs/internal/infra/telemetry"
	"github.com/Mentigen/go-labs/internal/infra/triphash"
	"github.com/Mentigen/go-labs/internal/model"
	tripstore "github.com/Mentigen/go-labs/internal/repository/trip"
	"github.com/Mentigen/go-labs/internal/usecase/trip/create"
)

func testTopics(t *testing.T, ctx context.Context, partitions int32) (Config, *kgo.Client) {
	t.Helper()
	seeds := os.Getenv("BROKER_BROKERS")
	require.NotEmpty(t, seeds)
	id := "test.trip." + uuid.NewString()
	cfg := Config{Brokers: strings.Split(seeds, ","), EventsTopic: id + ".events", CommandsTopic: id + ".commands", DLQTopic: id + ".dlq", Group: id, Timeout: 3 * time.Second}
	sink, err := kgo.NewClient(kgo.SeedBrokers(cfg.Brokers...), kgo.ConsumePartitions(map[string]map[int32]kgo.Offset{cfg.DLQTopic: {0: kgo.NewOffset().AtStart()}}))
	require.NoError(t, err)
	t.Cleanup(sink.Close)
	admin := kadm.NewClient(sink)
	names := []string{cfg.CommandsTopic, cfg.DLQTopic, cfg.EventsTopic}
	res, err := admin.CreateTopics(ctx, partitions, 1, nil, names...)
	require.NoError(t, err)
	require.NoError(t, res.Error())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := admin.DeleteGroup(ctx, cfg.Group)
		require.NoError(t, err)
		res, err := admin.DeleteTopics(ctx, names...)
		require.NoError(t, err)
		require.NoError(t, res.Error())
	})
	return cfg, sink
}

func TestConsumerReplaysCommandAfterLostOffsetCommit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()

	firstDriver, replayDriver := uuid.New(), uuid.New()
	f := setupReplay(t, ctx, firstDriver, replayDriver)
	commandID := uuid.New()
	first := commandRecord(f.cfg.CommandsTopic, uuid.New(), firstDriver)
	replay := commandRecord(f.cfg.CommandsTopic, commandID, replayDriver)
	invalid := &kgo.Record{
		Topic:   f.cfg.CommandsTopic,
		Key:     replay.Key,
		Value:   []byte("bad command"),
		Headers: []kgo.RecordHeader{header("custom", "preserved")},
	}

	broker := f.newBroker()
	stopBeforeOffsetCommit(t, broker, replay.Value)
	broker.Start(ctx)
	for _, record := range []*kgo.Record{invalid, first, replay} {
		require.NoError(t, broker.publish(ctx, record, true))
	}

	select {
	case <-broker.drained:
	case <-ctx.Done():
		t.Fatal("consumer did not stop after Kafka rejected the offset commit")
	}

	admin := kadm.NewClient(f.dlq)
	committed := committedOffset(t, ctx, admin, f.cfg, 0)
	require.Equal(t, replay.Offset, committed)
	lag, beforeReplay := consumerObservations(t, ctx, f.metrics)
	require.EqualValues(t, 2, beforeReplay["ok"])
	require.EqualValues(t, 1, lag)
	requireOneTripForCommand(t, ctx, f.pool, replayDriver, commandID)

	require.NoError(t, broker.Stop(ctx))
	f.newBroker().Start(ctx)

	requireDeadLetter(t, ctx, f.dlq, invalid)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		lag, results := consumerObservations(c, ctx, f.metrics)
		require.Zero(c, lag)
		require.Equal(c, map[string]int64{"ok": 2, "duplicate": 1, "dlq": 1}, results)
	}, 18*time.Second, 100*time.Millisecond)
	requireOneTripForCommand(t, ctx, f.pool, replayDriver, commandID)

	require.NoError(t, f.tracer.ForceFlush(ctx))
	traceID := assertDBTrace(t, f.spans.Ended())
	t.Logf("publish -> consume -> transaction -> insert trace_id=%s", traceID)
}

type replayFixture struct {
	cfg       Config
	dlq       *kgo.Client
	pool      *pgxpool.Pool
	metrics   *sdkmetric.ManualReader
	tracer    *sdktrace.TracerProvider
	spans     *tracetest.SpanRecorder
	newBroker func() *Broker
}

func setupReplay(t *testing.T, ctx context.Context, drivers ...uuid.UUID) replayFixture {
	t.Helper()
	cfg, dlq := testTopics(t, ctx, 1)
	tracer, propagator := integrationTraceProvider(t, ctx)
	spans := tracetest.NewSpanRecorder()
	tracer.RegisterSpanProcessor(spans)
	reader := sdkmetric.NewManualReader()
	meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	pool := replayDatabase(t, ctx, tracer, meters, drivers)
	metrics, err := telemetry.NewTripMetrics(meters)
	require.NoError(t, err)
	repo := tripstore.New(pool, cfg.Timeout)
	tx := transaction.NewManager(pool, tracer.Tracer("test"), cfg.Timeout)
	creator := create.New(repo, triphash.Hasher{}, tx, metrics, slog.Default(), time.Now, uuid.New)

	newBroker := func() *Broker {
		broker, err := New(ctx, cfg, retry.Policy{}, creator, slog.Default(), tracer, meters, propagator)
		require.NoError(t, err)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, broker.Stop(ctx))
		})
		return broker
	}
	return replayFixture{
		cfg: cfg, dlq: dlq, pool: pool, metrics: reader,
		tracer: tracer, spans: spans, newBroker: newBroker,
	}
}

func replayDatabase(t *testing.T, ctx context.Context, tracer *sdktrace.TracerProvider, meters *sdkmetric.MeterProvider, drivers []uuid.UUID) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("DATABASE_URL"))
	require.NoError(t, err)
	cfg.ConnConfig.Tracer, err = postgres.NewQueryTracer(tracer, meters)
	require.NoError(t, err)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)

	t.Cleanup(pool.Close)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := pool.Exec(ctx, "DELETE FROM trips WHERE driver_id = ANY($1)", drivers)
		require.NoError(t, err)
	})
	return pool
}

func requireDeadLetter(t *testing.T, ctx context.Context, dlq *kgo.Client, original *kgo.Record) {
	t.Helper()
	fetches := dlq.PollRecords(ctx, 1)
	require.NoError(t, fetches.Err())
	records := fetches.Records()
	require.Len(t, records, 1)

	letter := records[0]
	require.Equal(t, original.Value, letter.Value)
	require.Equal(t, original.Key, letter.Key)
	require.Equal(t, "preserved", headerMap(letter)["custom"])
}

func requireOneTripForCommand(t *testing.T, ctx context.Context, pool *pgxpool.Pool, driverID, commandID uuid.UUID) {
	t.Helper()
	var historyRows int
	err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM trips
		JOIN processed_commands ON processed_commands.trip_id = trips.id
		JOIN trip_status_history ON trip_status_history.trip_id = trips.id
		WHERE driver_id = $1 AND command_id = $2
	`, driverID, commandID).Scan(&historyRows)
	require.NoError(t, err)
	require.Equal(t, 1, historyRows)

	var trips int
	err = pool.QueryRow(ctx, "SELECT count(*) FROM trips WHERE driver_id = $1", driverID).Scan(&trips)
	require.NoError(t, err)
	require.Equal(t, 1, trips)
}

func integrationTraceProvider(t *testing.T, ctx context.Context) (*sdktrace.TracerProvider, propagation.TextMapPropagator) {
	t.Helper()
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" {
		return sdktrace.NewTracerProvider(), propagation.TraceContext{}
	}

	otel, err := telemetry.Setup(ctx, config.TelemetryConfig{ServiceName: "trip-service-integration", Protocol: os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL")}, slog.Default())
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, otel.Shutdown(cleanup))
	})
	return otel.TracerProvider, otel.Propagator
}

func commandRecord(topic string, command, driver uuid.UUID) *kgo.Record {
	value := fmt.Sprintf(`{"command_id":"%s","user_id":"%s","driver_id":"%s","start_point":{"latitude":0,"longitude":0},"end_point":{"latitude":1,"longitude":1},"price":0,"issued_at":"2026-08-24T12:00:00Z"}`, command, uuid.New(), driver)
	return &kgo.Record{Topic: topic, Key: []byte(driver.String()), Value: []byte(value), Headers: []kgo.RecordHeader{header("content-type", "application/json")}}
}

func stopBeforeOffsetCommit(t *testing.T, b *Broker, value []byte) {
	t.Helper()
	client := NewMockrecordClient(gomock.NewController(t))
	client.EXPECT().ProduceSync(gomock.Any(), gomock.Any()).DoAndReturn(b.client.ProduceSync).AnyTimes()
	client.EXPECT().CommitRecords(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, records ...*kgo.Record) error {
		if bytes.Equal(records[0].Value, value) {
			b.stopPolling()
			return errors.New("offset commit unavailable")
		}

		return b.client.CommitRecords(ctx, records...)
	}).AnyTimes()
	b.records = client
}

func committedOffset(t require.TestingT, ctx context.Context, admin *kadm.Client, cfg Config, partition int32) int64 {
	offsets, err := admin.FetchOffsetsForTopics(ctx, cfg.Group, cfg.CommandsTopic)
	require.NoError(t, err)
	offset, ok := offsets.Lookup(cfg.CommandsTopic, partition)
	require.True(t, ok)
	require.NoError(t, offset.Err)
	return offset.At
}

func consumerObservations(t require.TestingT, ctx context.Context, reader *sdkmetric.ManualReader) (int64, map[string]int64) {
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	results := map[string]int64{}
	var lag int64 = -1
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			switch m.Name {
			case "tripgo.commands.consumed":
				for _, point := range m.Data.(metricdata.Sum[int64]).DataPoints {
					if result, ok := point.Attributes.Value("result"); ok {
						results[result.AsString()] = point.Value
					}
				}
			case "tripgo.consumer.lag":
				points := m.Data.(metricdata.Gauge[int64]).DataPoints
				require.Len(t, points, 1)
				lag = points[0].Value
			}
		}
	}

	return lag, results
}

func assertDBTrace(t *testing.T, spans []sdktrace.ReadOnlySpan) trace.TraceID {
	t.Helper()
	byID := make(map[trace.SpanID]sdktrace.ReadOnlySpan)
	for _, s := range spans {
		byID[s.SpanContext().SpanID()] = s
	}

	for _, s := range spans {
		if s.Name() != "INSERT" || !slices.Contains(s.Attributes(), attribute.String("db.collection.name", "trips")) {
			continue
		}

		tx := byID[s.Parent().SpanID()]
		if tx == nil || tx.Name() != "transaction" {
			continue
		}

		consumer := byID[tx.Parent().SpanID()]
		if consumer == nil || consumer.Name() != "consume" {
			continue
		}

		producer := byID[consumer.Parent().SpanID()]
		if producer == nil || producer.Name() != "publish" {
			continue
		}

		require.Equal(t, s.SpanContext().TraceID(), producer.SpanContext().TraceID())
		return s.SpanContext().TraceID()
	}

	t.Fatal("missing publish -> consume -> transaction -> INSERT into trips trace")
	return trace.TraceID{}
}

func TestPartitionReplayAndDrain(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cfg, control := testTopics(t, ctx, 2)
	cfg.Timeout = 10 * time.Second
	writer, err := kgo.NewClient(kgo.SeedBrokers(cfg.Brokers...), kgo.RecordPartitioner(kgo.ManualPartitioner()))
	require.NoError(t, err)
	defer writer.Close()
	first := commandRecord(cfg.CommandsTopic, uuid.New(), uuid.New())
	first.Partition = 0
	for _, rec := range []*kgo.Record{
		first,
		{Topic: cfg.CommandsTopic, Partition: 0, Value: []byte("second")},
		{Topic: cfg.CommandsTopic, Partition: 1, Value: []byte("other partition")},
	} {
		require.NoError(t, writer.ProduceSync(ctx, rec).FirstErr())
	}

	poolCfg, err := pgxpool.ParseConfig(os.Getenv("DATABASE_URL"))
	require.NoError(t, err)
	poolCfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	meters := meternoop.NewMeterProvider()
	tracer := tracenoop.NewTracerProvider()
	metrics, err := telemetry.NewTripMetrics(meters)
	require.NoError(t, err)
	tx := transaction.NewManager(pool, tracer.Tracer("test"), cfg.Timeout)
	creator := create.New(tripstore.New(pool, cfg.Timeout), triphash.Hasher{}, tx, metrics, slog.Default(), time.Now, uuid.New)
	b, err := New(ctx, cfg, retry.Policy{}, creator, slog.Default(), tracer, meters, propagation.TraceContext{})
	require.NoError(t, err)
	var firstAttempts atomic.Int32
	var advanced atomic.Bool
	var dbError atomic.Value
	release := make(chan struct{})
	retried := make(chan struct{})
	io := NewMockrecordClient(gomock.NewController(t))
	b.records = io
	io.EXPECT().CommitRecords(gomock.Any(), gomock.Any()).DoAndReturn(b.client.CommitRecords).AnyTimes()
	io.EXPECT().ProduceSync(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, records ...*kgo.Record) kgo.ProduceResults {
		r := records[0]
		switch string(r.Value) {
		case string(first.Value):
			dbError.Store(headerMap(r)["dlq.error"])
			switch firstAttempts.Add(1) {
			case 1:
				return kgo.ProduceResults{{Record: r, Err: errors.New("DLQ unavailable")}}
			case 2:
				close(retried)
			}

			select {
			case <-release:
			case <-ctx.Done():
				return kgo.ProduceResults{{Record: r, Err: ctx.Err()}}
			}
		case "second":
			advanced.Store(true)
		}

		return b.client.ProduceSync(ctx, r)
	}).AnyTimes()
	poll, stop := context.WithCancel(ctx)
	defer stop()
	b.Start(poll)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, b.Stop(ctx))
	})
	select {
	case <-retried:
	case <-ctx.Done():
		t.Fatal("unacknowledged record was not replayed")
	}

	admin := kadm.NewClient(control)
	waitForOffset := func(want int64) {
		t.Helper()
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			require.Equal(c, want, committedOffset(c, ctx, admin, cfg, 1))
		}, 4*time.Second, 50*time.Millisecond)
	}
	waitForOffset(1)

	next := &kgo.Record{Topic: cfg.CommandsTopic, Partition: 1, Value: []byte("next batch")}
	require.NoError(t, writer.ProduceSync(ctx, next).FirstErr())
	waitForOffset(2)

	require.Contains(t, dbError.Load(), "SQLSTATE 25006")
	require.LessOrEqual(t, committedOffset(t, ctx, admin, cfg, 0), first.Offset)
	stop()
	select {
	case <-b.pollCtx.Done():
	case <-ctx.Done():
		t.Fatal("polling did not stop")
	}

	close(release)
	require.NoError(t, b.Stop(ctx))
	require.EqualValues(t, 1, committedOffset(t, ctx, admin, cfg, 0))
	require.False(t, advanced.Load(), "drain started another command after cancellation")
}

func TestPublishTimeoutCountsFailedEvent(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	cfg := Config{Brokers: []string{listener.Addr().String()}, EventsTopic: testEvents, CommandsTopic: testCommands, Group: "test", Timeout: 100 * time.Millisecond}
	broker, err := New(t.Context(), cfg, retry.Policy{}, nil, slog.Default(), sdktrace.NewTracerProvider(), meters, propagation.TraceContext{})
	require.NoError(t, err)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		require.NoError(t, broker.Stop(ctx))
	}()
	now := time.Now().UTC()
	require.Error(t, broker.Publish(t.Context(), model.Event{ID: uuid.New(), TripID: uuid.New(), Type: "trip.completed", Payload: []byte("{}")}))
	require.Less(t, time.Since(now), 2*time.Second)
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	var errorsCount int64
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != "tripgo.events.published" {
				continue
			}

			for _, p := range m.Data.(metricdata.Sum[int64]).DataPoints {
				if result, ok := p.Attributes.Value("result"); ok && result.AsString() == "error" {
					errorsCount += p.Value
				}
			}
		}
	}

	require.EqualValues(t, 1, errorsCount)
}
