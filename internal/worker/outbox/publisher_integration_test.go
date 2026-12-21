//go:build integration

package outbox_test

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/goleak"

	"github.com/Mentigen/go-labs/internal/config"
	"github.com/Mentigen/go-labs/internal/infra/retry"
	"github.com/Mentigen/go-labs/internal/model"
	store "github.com/Mentigen/go-labs/internal/repository/outbox"
	"github.com/Mentigen/go-labs/internal/worker/outbox"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

func isolatedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	schema := "outbox_" + uuid.NewString()
	name := pgx.Identifier{schema}.Sanitize()
	cfg, err := pgxpool.ParseConfig(os.Getenv("DATABASE_URL"))
	require.NoError(t, err)
	cfg.ConnConfig.RuntimeParams["search_path"] = name
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(t.Context(), `CREATE SCHEMA `+name)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), `DROP SCHEMA `+name+` CASCADE`)
		require.NoError(t, err)
	})
	_, err = pool.Exec(t.Context(), `CREATE TABLE outbox_events (LIKE public.outbox_events INCLUDING ALL)`)
	require.NoError(t, err)
	return pool
}

func publisher(t *testing.T, pool *pgxpool.Pool, send func(context.Context, model.Event) error) *outbox.Publisher {
	t.Helper()
	repo := store.New(pool, tracenoop.NewTracerProvider().Tracer("test"), 3*time.Second, time.Second)
	cfg := config.OutboxConfig{BatchSize: 10, PollInterval: time.Second}
	backoff := retry.Config{Initial: time.Minute, Multiplier: 2, Max: time.Hour}
	p, err := outbox.New(cfg, backoff, repo, send, slog.Default(), noop.NewMeterProvider())
	require.NoError(t, err)
	return p
}

func enqueue(t *testing.T, pool *pgxpool.Pool, tripID uuid.UUID, at time.Time) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := pool.Exec(t.Context(), `
        INSERT INTO outbox_events (id, aggregate_type, aggregate_id, event_type, payload, created_at)
        VALUES ($1, 'trip', $2, 'trip.completed', '{}', $3)`, id, tripID, at)
	require.NoError(t, err)
	return id
}

func TestBrokerRecoveryPreservesOrder(t *testing.T) {
	pool := isolatedPool(t)
	ctx := t.Context()
	tripID := uuid.New()
	first := enqueue(t, pool, tripID, time.Unix(1, 0))
	second := enqueue(t, pool, tripID, time.Unix(2, 0))
	var sent []uuid.UUID
	failure := errors.New("broker unavailable")
	p := publisher(t, pool, func(_ context.Context, event model.Event) error {
		sent = append(sent, event.ID)
		return failure
	})
	require.NoError(t, p.Poll(ctx))

	var attempts int
	var reason string
	var pending, deferred bool
	err := pool.QueryRow(ctx, `
        SELECT attempts, last_error, published_at IS NULL, next_attempt_at > now()
        FROM outbox_events WHERE id = $1`, first).Scan(&attempts, &reason, &pending, &deferred)
	require.NoError(t, err)
	require.Equal(t, 1, attempts)
	require.Equal(t, failure.Error(), reason)
	require.True(t, pending, "failed event marked as published")
	require.True(t, deferred, "retry was not delayed")

	failure = nil
	other := enqueue(t, pool, uuid.New(), time.Unix(3, 0))
	require.NoError(t, p.Poll(ctx))
	require.Equal(t, []uuid.UUID{first, other}, sent)

	_, err = pool.Exec(ctx, `UPDATE outbox_events SET next_attempt_at = now() WHERE id = $1`, first)
	require.NoError(t, err)
	for range 3 {
		require.NoError(t, p.Poll(ctx))
	}
	require.Equal(t, []uuid.UUID{first, other, first, second}, sent)
	var published int
	err = pool.QueryRow(ctx, `
        SELECT count(*) FROM outbox_events
        WHERE published_at IS NOT NULL AND last_error IS NULL`).Scan(&published)
	require.NoError(t, err)
	require.Equal(t, 3, published)
}

func TestReplicaSkipsLockedEvent(t *testing.T) {
	pool := isolatedPool(t)
	id := enqueue(t, pool, uuid.New(), time.Now())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan uuid.UUID, 1)
	release := make(chan struct{})
	first := publisher(t, pool, func(ctx context.Context, e model.Event) error {
		started <- e.ID
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	second := publisher(t, pool, func(context.Context, model.Event) error {
		t.Error("duplicate delivery")
		return nil
	})
	done := make(chan error, 1)
	go func() { done <- first.Poll(ctx) }()
	select {
	case got := <-started:
		require.Equal(t, id, got)
	case err := <-done:
		t.Fatalf("publisher stopped before send: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	err := second.Poll(ctx)
	close(release)
	require.NoError(t, <-done)
	require.NoError(t, err)
	require.NoError(t, second.Poll(ctx))
}
