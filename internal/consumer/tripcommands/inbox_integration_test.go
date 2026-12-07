//go:build integration

package tripcommands_test

import (
	"io"
	"log/slog"
	"os"
	"sync"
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
	"github.com/Mentigen/go-labs/internal/infra/triphash"
	"github.com/Mentigen/go-labs/internal/model"
	triprepo "github.com/Mentigen/go-labs/internal/repository/trip"
	"github.com/Mentigen/go-labs/internal/usecase/trip/create"
)

func TestConcurrentDeliveriesAndReplayAfterFinish(t *testing.T) {
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	require.NoError(t, err)
	defer pool.Close()
	repo := triprepo.New(pool, 3*time.Second)
	tx := transaction.NewManager(pool, tracenoop.NewTracerProvider().Tracer("test"), 3*time.Second)
	metrics, err := telemetry.NewTripMetrics(noop.NewMeterProvider())
	require.NoError(t, err)
	uc := create.New(repo, triphash.Hasher{}, tx, metrics, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Now, uuid.New)
	commandID := uuid.New()
	input := model.CreateTripInput{UserID: uuid.New(), DriverID: uuid.New()}

	var wg sync.WaitGroup
	var created [2]bool
	var errs [2]error
	start := make(chan struct{})
	for i := range created {
		wg.Go(func() {
			<-start
			created[i], errs[i] = uc.ExecuteCommand(ctx, commandID, input)
		})
	}

	close(start)
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.NotEqual(t, created[0], created[1])

	var tripID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "SELECT trip_id FROM processed_commands WHERE command_id=$1", commandID).Scan(&tripID))
	defer func() {
		_, err := pool.Exec(ctx, "DELETE FROM trips WHERE id=$1", tripID)
		require.NoError(t, err)
	}()

	var rows int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM trip_status_history WHERE trip_id = $1", tripID).Scan(&rows))
	require.Equal(t, 1, rows)

	conflict := uuid.New()
	_, err = uc.ExecuteCommand(ctx, conflict, input)
	require.ErrorIs(t, err, trip.ErrDriverBusy)

	var retained bool
	require.NoError(t, pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM processed_commands WHERE command_id=$1)", conflict).Scan(&retained))
	require.False(t, retained)

	journey, err := repo.GetByID(ctx, tripID)
	require.NoError(t, err)
	require.NoError(t, journey.Finish(time.Now().UTC()))
	require.NoError(t, repo.Finish(ctx, journey))

	added, err := uc.ExecuteCommand(ctx, commandID, input)
	require.NoError(t, err)
	require.False(t, added)
}
