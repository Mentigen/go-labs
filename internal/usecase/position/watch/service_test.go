package watch_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	"github.com/Mentigen/go-labs/internal/usecase/position/watch"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for result")
		var zero T
		return zero
	}
}

func TestSaveAndFinishAreSerializedPerTrip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		id := uuid.New()
		commit := make(chan struct{})
		want := trip.Position{ID: 17, TripID: id}
		var saving, finishing bool
		service := watch.New(time.Second, func(context.Context, uuid.UUID) (trip.Trip, error) {
			return trip.Trip{ID: id, Status: trip.StatusActive}, nil
		}, func(_ context.Context, tripID uuid.UUID, _ trip.PositionInput) (trip.Position, error) {
			if tripID != id {
				return trip.Position{TripID: tripID}, nil
			}

			saving = true
			<-commit
			return want, nil
		}, func(context.Context, uuid.UUID) (trip.Trip, error) {
			finishing = true
			return trip.Trip{ID: id, Status: trip.StatusCompleted}, nil
		})
		defer service.Close()

		var seen [2][]trip.Position
		watches := make(chan error, len(seen))
		for i := range seen {
			go func() {
				watches <- service.Watch(t.Context(), id, func(position trip.Position) error {
					seen[i] = append(seen[i], position)
					return nil
				})
			}()
		}

		synctest.Wait()
		saved := make(chan error, 1)
		go func() {
			_, err := service.Save(t.Context(), id, trip.PositionInput{})
			saved <- err
		}()
		synctest.Wait()
		require.True(t, saving)

		otherSaved := make(chan error, 1)
		go func() {
			_, err := service.Save(t.Context(), uuid.New(), trip.PositionInput{})
			otherSaved <- err
		}()
		finished := make(chan error, 1)
		go func() {
			_, err := service.Finish(t.Context(), id)
			finished <- err
		}()
		synctest.Wait()
		select {
		case err := <-otherSaved:
			require.NoError(t, err)
		default:
			t.Error("an unrelated trip was blocked by the position transaction")
		}

		if finishing || len(seen[0])+len(seen[1]) != 0 {
			t.Error("finish or notification preceded the position commit")
		}

		close(commit)
		require.NoError(t, <-saved)
		require.NoError(t, <-finished)
		for range seen {
			require.NoError(t, <-watches)
		}

		for _, positions := range seen {
			require.Equal(t, []trip.Position{want}, positions)
		}
	})
}

func TestWatchRejectsUnavailableTrip(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  trip.Status
		getErr  error
		wantErr error
	}{
		{name: "completed", status: trip.StatusCompleted, wantErr: trip.ErrTripCompleted},
		{name: "not found", getErr: trip.ErrTripNotFound, wantErr: trip.ErrTripNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := watch.New(time.Second, func(context.Context, uuid.UUID) (trip.Trip, error) {
				return trip.Trip{Status: tc.status}, tc.getErr
			}, nil, nil)
			defer service.Close()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			require.ErrorIs(t, service.Watch(ctx, uuid.New(), nil), tc.wantErr)
		})
	}
}

func TestWatchStopsOnCancellationAndServiceClose(t *testing.T) {
	active := uuid.New()
	checked := make(chan struct{}, 1)
	service := watch.New(time.Second, func(context.Context, uuid.UUID) (trip.Trip, error) {
		checked <- struct{}{}
		return trip.Trip{Status: trip.StatusActive}, nil
	}, nil, nil)
	send := func(trip.Position) error { return errors.New("unexpected send") }
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- service.Watch(ctx, active, send) }()
	receive(t, checked)
	cancel()
	require.ErrorIs(t, receive(t, ended), context.Canceled)
	go func() { ended <- service.Watch(t.Context(), active, send) }()
	receive(t, checked)
	service.Close()
	service.Close()
	require.ErrorIs(t, receive(t, ended), watch.ErrClosed)
	require.ErrorIs(t, service.Watch(t.Context(), active, send), watch.ErrClosed)
}

func TestCloseCancelsPendingTripLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		w := watch.New(time.Second, func(ctx context.Context, _ uuid.UUID) (trip.Trip, error) {
			close(started)
			<-ctx.Done()
			return trip.Trip{}, ctx.Err()
		}, nil, nil)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- w.Watch(ctx, uuid.New(), nil) }()
		<-started
		w.Close()
		require.ErrorIs(t, receive(t, result), watch.ErrClosed)
		require.NoError(t, ctx.Err())
	})
}

func TestFinishedTripDrainsForConfiguredTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const drain = 73 * time.Millisecond
		id := uuid.New()
		w := watch.New(drain, func(context.Context, uuid.UUID) (trip.Trip, error) {
			return trip.Trip{Status: trip.StatusActive}, nil
		}, func(context.Context, uuid.UUID, trip.PositionInput) (trip.Position, error) {
			return trip.Position{TripID: id}, nil
		}, func(context.Context, uuid.UUID) (trip.Trip, error) {
			return trip.Trip{Status: trip.StatusCompleted}, nil
		})
		defer w.Close()
		unblock := make(chan struct{})
		defer close(unblock)
		result := make(chan error, 1)
		go func() {
			result <- w.Watch(t.Context(), id, func(trip.Position) error {
				<-unblock
				return nil
			})
		}()
		synctest.Wait()
		_, err := w.Save(t.Context(), id, trip.PositionInput{})
		require.NoError(t, err)
		synctest.Wait()
		start := time.Now()
		_, err = w.Finish(t.Context(), id)
		require.NoError(t, err)
		require.ErrorIs(t, receive(t, result), watch.ErrSlowSubscriber)
		require.Equal(t, drain, time.Since(start))
	})
}

func TestRollbackLeavesStreamOpenAndSilent(t *testing.T) {
	id := uuid.New()
	ready := make(chan struct{})
	rollback := errors.New("transaction rolled back")
	failSave := true
	w := watch.New(time.Second, func(context.Context, uuid.UUID) (trip.Trip, error) {
		close(ready)
		return trip.Trip{ID: id, Status: trip.StatusActive}, nil
	}, func(context.Context, uuid.UUID, trip.PositionInput) (trip.Position, error) {
		if failSave {
			return trip.Position{}, rollback
		}

		return trip.Position{ID: 21}, nil
	}, func(context.Context, uuid.UUID) (trip.Trip, error) {
		return trip.Trip{}, rollback
	})
	defer w.Close()
	seen := make(chan trip.Position, 2)
	finished := make(chan error, 1)
	go func() {
		finished <- w.Watch(t.Context(), id, func(p trip.Position) error {
			seen <- p
			return nil
		})
	}()
	receive(t, ready)
	_, err := w.Save(t.Context(), id, trip.PositionInput{})
	require.ErrorIs(t, err, rollback)
	_, err = w.Finish(t.Context(), id)
	require.ErrorIs(t, err, rollback)
	failSave = false
	_, err = w.Save(t.Context(), id, trip.PositionInput{})
	require.NoError(t, err)
	require.Equal(t, int64(21), receive(t, seen).ID)
	w.Close()
	require.ErrorIs(t, receive(t, finished), watch.ErrClosed)
}
