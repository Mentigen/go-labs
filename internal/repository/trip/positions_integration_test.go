//go:build integration

package trip_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tripdomain "github.com/Mentigen/go-labs/internal/domain/trip"
	"github.com/Mentigen/go-labs/internal/infra/postgres/transaction"
	"github.com/Mentigen/go-labs/internal/model"
)

func pointAt(at time.Time, latitude, longitude float64) tripdomain.PositionInput {
	return tripdomain.PositionInput{
		RecordedAt: at, Coordinates: tripdomain.Coordinates{Latitude: latitude, Longitude: longitude},
	}
}

func (e env) savePosition(ctx context.Context, tripID uuid.UUID, point tripdomain.PositionInput) (tripdomain.Position, error) {
	var saved tripdomain.Position
	err := e.txManager.Do(ctx, func(ctx context.Context) error {
		var err error
		saved, err = e.repository.SavePosition(ctx, tripdomain.Position{
			TripID: tripID, Coordinates: point.Coordinates, RecordedAt: point.RecordedAt,
		})
		return err
	})
	return saved, err
}

func TestSavePosition(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Microsecond)
	first := pointAt(at, 55.75, 37.61)
	older := pointAt(at.Add(-time.Minute), 55.72, 37.57)
	newer := pointAt(at.Add(time.Minute), 55.80, 37.70)
	rollback := errors.New("abort transaction")
	tests := []struct {
		name      string
		point     tripdomain.PositionInput
		afterSave error
		wantRoute []tripdomain.PositionInput
	}{
		{name: "newer point advances last position", point: newer, wantRoute: []tripdomain.PositionInput{first, newer}},
		{name: "late point keeps last position", point: older, wantRoute: []tripdomain.PositionInput{older, first}},
		{name: "rollback discards point and timestamp", point: newer, afterSave: rollback, wantRoute: []tripdomain.PositionInput{first}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			e := newEnv(t)
			trip := newTrip(t)
			require.NoError(t, e.repository.Save(ctx, trip))
			_, err := e.savePosition(ctx, trip.ID, first)
			require.NoError(t, err)

			err = e.txManager.Do(ctx, func(txCtx context.Context) error {
				_, err := e.repository.SavePosition(txCtx, tripdomain.Position{
					TripID: trip.ID, Coordinates: tt.point.Coordinates, RecordedAt: tt.point.RecordedAt,
				})
				if err != nil {
					return err
				}
				return tt.afterSave
			})
			require.ErrorIs(t, err, tt.afterSave)

			got, err := e.repository.GetByID(ctx, trip.ID)
			require.NoError(t, err)
			require.NotNil(t, got.LastPositionAt)
			last := tt.wantRoute[len(tt.wantRoute)-1]
			assert.WithinDuration(t, last.RecordedAt, *got.LastPositionAt, 0)

			points, err := e.repository.ListPositions(ctx, trip.ID)
			require.NoError(t, err)
			require.Len(t, points, len(tt.wantRoute))
			for i, want := range tt.wantRoute {
				assert.Equal(t, want.Coordinates, points[i].Coordinates)
				assert.WithinDuration(t, want.RecordedAt, points[i].RecordedAt, 0)
			}
		})
	}
}

func TestListPositions(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Microsecond)
	tests := []struct {
		name       string
		tripExists bool
		route      []tripdomain.PositionInput
		wantOrder  []int
		wantErr    error
	}{
		{name: "missing trip", wantErr: tripdomain.ErrTripNotFound},
		{name: "empty route", tripExists: true},
		{
			name:       "sort by stored time and break ties by id",
			tripExists: true,
			route: []tripdomain.PositionInput{
				pointAt(at.Add(789*time.Nanosecond), 55.75, 37.61),
				pointAt(at, 55.80, 37.70),
				pointAt(at.Add(-time.Minute), 55.72, 37.57),
			},
			wantOrder: []int{2, 0, 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			e := newEnv(t)
			trip := newTrip(t)
			if tt.tripExists {
				require.NoError(t, e.repository.Save(ctx, trip))
			}
			var saved []tripdomain.Position
			for _, input := range tt.route {
				point, err := e.savePosition(ctx, trip.ID, input)
				require.NoError(t, err)
				assert.WithinDuration(t, input.RecordedAt.Truncate(time.Microsecond), point.RecordedAt, 0)
				assert.Equal(t, input.Coordinates, point.Coordinates)
				saved = append(saved, point)
			}

			points, err := e.repository.ListPositions(ctx, trip.ID)
			require.ErrorIs(t, err, tt.wantErr)
			if tt.wantErr != nil {
				assert.Nil(t, points)
				return
			}
			want := make([]tripdomain.Position, 0, len(tt.wantOrder))
			for _, i := range tt.wantOrder {
				want = append(want, saved[i])
			}
			assert.Equal(t, want, points)
		})
	}
}

func TestSavePositionDuringFinish(t *testing.T) {
	rollback := errors.New("roll back finish")
	tests := []struct {
		name        string
		finishErr   error
		wantSaveErr error
		wantPoints  int
	}{
		{name: "finish committed", wantSaveErr: tripdomain.ErrTripCompleted},
		{name: "finish rolled back", finishErr: rollback, wantPoints: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			trip := newTrip(t)
			require.NoError(t, e.repository.Save(ctx, trip))

			saved := make(chan error, 1)
			err := e.txManager.Do(ctx, func(txCtx context.Context) error {
				locked, err := e.repository.GetByIDForUpdate(txCtx, trip.ID)
				if err != nil {
					return err
				}
				go func() {
					_, err := e.savePosition(ctx, trip.ID, tripdomain.PositionInput{RecordedAt: time.Now()})
					saved <- err
				}()
				if err := waitForPositionWriter(txCtx); err != nil {
					return err
				}
				if err := locked.Finish(time.Now()); err != nil {
					return err
				}
				if err := e.repository.Finish(txCtx, locked); err != nil {
					return err
				}
				return tt.finishErr
			})
			require.ErrorIs(t, err, tt.finishErr)
			require.ErrorIs(t, <-saved, tt.wantSaveErr)

			points, err := e.repository.ListPositions(ctx, trip.ID)
			require.NoError(t, err)
			assert.Len(t, points, tt.wantPoints)
		})
	}
}

func waitForPositionWriter(ctx context.Context) error {
	executor := transaction.ExecutorFromContext(ctx, pool)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		err := executor.QueryRow(ctx, `SELECT EXISTS (
			SELECT FROM pg_locks WHERE NOT granted AND pg_backend_pid() = ANY(pg_blocking_pids(pid))
		)`).Scan(&waiting)
		if err != nil || waiting {
			return err
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func TestStaleTrips(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	stale := now.Add(-time.Hour)
	tests := []struct {
		name       string
		startedAt  time.Time
		recordedAt time.Time
		completed  bool
		want       bool
	}{
		{name: "old start without points", startedAt: stale, want: true},
		{name: "recent start without points", startedAt: now},
		{name: "recent point", startedAt: stale, recordedAt: now},
		{name: "stale point", startedAt: stale, recordedAt: now.Add(-2 * time.Minute), want: true},
		{name: "completed trip", startedAt: stale, completed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			e := newEnv(t)
			trip := newTrip(t)
			trip.StartedAt = tt.startedAt
			if tt.completed {
				require.NoError(t, trip.Finish(now))
			}
			require.NoError(t, e.repository.Save(ctx, trip))
			if !tt.recordedAt.IsZero() {
				_, err := e.savePosition(ctx, trip.ID, tripdomain.PositionInput{RecordedAt: tt.recordedAt})
				require.NoError(t, err)
			}

			page, err := e.repository.StaleTrips(ctx, time.Minute, time.Time{}, nil, 10000)
			require.NoError(t, err)
			included := slices.ContainsFunc(page.Trips, func(row model.StaleTrip) bool { return row.ID == trip.ID })
			assert.Equal(t, tt.want, included)
		})
	}
}

func TestPositionRequestNeeded(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	tests := []struct {
		name   string
		change func(*testing.T, env, tripdomain.Trip)
		want   bool
	}{
		{name: "trip unchanged since scan", want: true},
		{
			name: "older point arrived after scan",
			change: func(t *testing.T, e env, trip tripdomain.Trip) {
				_, err := e.savePosition(t.Context(), trip.ID, tripdomain.PositionInput{RecordedAt: at.Add(-time.Hour)})
				require.NoError(t, err)
			},
		},
		{
			name: "trip finished after scan",
			change: func(t *testing.T, e env, trip tripdomain.Trip) {
				require.NoError(t, trip.Finish(time.Now()))
				require.NoError(t, e.repository.Finish(t.Context(), trip))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			ctx := t.Context()
			trip := newTrip(t)
			require.NoError(t, e.repository.Save(ctx, trip))
			_, err := e.savePosition(ctx, trip.ID, tripdomain.PositionInput{RecordedAt: at})
			require.NoError(t, err)
			cursor := &model.PositionCursor{PositionAt: at}
			page, err := e.repository.StaleTrips(ctx, time.Minute, at.Add(time.Microsecond), cursor, 1)
			require.NoError(t, err)
			require.Len(t, page.Trips, 1)
			scanned := page.Trips[0]
			require.Equal(t, trip.ID, scanned.ID)
			if tt.change != nil {
				tt.change(t, e, trip)
			}

			needed, err := e.repository.PositionRequestNeeded(ctx, scanned)
			require.NoError(t, err)
			assert.Equal(t, tt.want, needed)
		})
	}
}

func TestStalePaginationEqualTimes(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	ids := make([]uuid.UUID, 0, 5)
	for range 5 {
		trip := newTrip(t)
		trip.StartedAt = at
		require.NoError(t, e.repository.Save(ctx, trip))
		ids = append(ids, trip.ID)
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })

	tests := []struct {
		name  string
		after uuid.UUID
		want  []uuid.UUID
	}{
		{name: "first full page", after: uuid.Nil, want: ids[:2]},
		{name: "next full page", after: ids[1], want: ids[2:4]},
		{name: "final partial page", after: ids[3], want: ids[4:]},
		{name: "end of range", after: ids[4]},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cursor := &model.PositionCursor{PositionAt: at, ID: tt.after}
			page, err := e.repository.StaleTrips(ctx, time.Minute, at.Add(time.Microsecond), cursor, 2)
			require.NoError(t, err)
			var got []uuid.UUID
			for _, row := range page.Trips {
				got = append(got, row.ID)
			}
			assert.Equal(t, tt.want, got)
		})
	}
}
