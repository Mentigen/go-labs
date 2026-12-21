//go:build integration

package container_test

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	"github.com/Mentigen/go-labs/internal/infra/postgres/transaction"
	"github.com/Mentigen/go-labs/internal/infra/telemetry"
	tripstore "github.com/Mentigen/go-labs/internal/repository/trip"
	"github.com/Mentigen/go-labs/internal/usecase/trip/finish"
)

func TestFinishCommitsWithOutbox(t *testing.T) {
	pool, err := pgxpool.New(t.Context(), os.Getenv("DATABASE_URL"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	repo := tripstore.New(pool, 3*time.Second)
	txManager := transaction.NewManager(pool, tracenoop.NewTracerProvider().Tracer("test"), 3*time.Second)
	ctx := t.Context()
	active, err := trip.New(uuid.New(), time.Now().UTC(), trip.NewParams{
		UserID: uuid.New(), DriverID: uuid.New(), Price: 500,
		StartPoint: trip.Coordinates{Latitude: 55, Longitude: 37},
		EndPoint:   trip.Coordinates{Latitude: 56, Longitude: 38},
	})
	require.NoError(t, err)
	require.NoError(t, repo.Save(ctx, active))
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), `DELETE FROM outbox_events WHERE aggregate_id=$1`, active.ID)
		require.NoError(t, err)
		_, err = pool.Exec(context.Background(), `DELETE FROM trips WHERE id=$1`, active.ID)
		require.NoError(t, err)
	})
	metrics, err := telemetry.NewTripMetrics(noop.NewMeterProvider())
	require.NoError(t, err)
	uc := finish.New(repo, txManager, metrics, slog.Default(), time.Now)
	check := func(status trip.Status, events int) {
		t.Helper()
		var got string
		var count int
		err := pool.QueryRow(ctx, `
   SELECT status, (
       SELECT count(*) FROM outbox_events
       WHERE aggregate_id = trips.id AND event_type = 'trip.completed'
         AND payload->>'event_id' = id::text AND published_at IS NULL
   ) FROM trips WHERE id = $1`, active.ID).Scan(&got, &count)
		require.NoError(t, err)
		require.Equal(t, string(status), got)
		require.Equal(t, events, count)
	}
	rollback := errors.New("abort finish")
	err = txManager.Do(ctx, func(tx context.Context) error {
		if _, err := uc.Execute(tx, active.ID); err != nil {
			return err
		}

		check(trip.StatusActive, 0)
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	check(trip.StatusActive, 0)
	_, err = uc.Execute(ctx, active.ID)
	require.NoError(t, err)
	check(trip.StatusCompleted, 1)
}
