package positions

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/goleak"
	"go.uber.org/mock/gomock"

	"github.com/Mentigen/go-labs/internal/model"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

type fixture struct {
	pool    *Pool
	repo    *Mockrepository
	gateway *Mockgateway
	metrics *Mockmetrics
}

func newFixture(t *testing.T, workers, capacity int) *fixture {
	t.Helper()
	ctrl := gomock.NewController(t)
	f := &fixture{
		repo:    NewMockrepository(ctrl),
		gateway: NewMockgateway(ctrl),
		metrics: NewMockmetrics(ctrl),
	}
	cfg := Config{
		Interval: time.Second, StaleAfter: time.Minute, RequestTimeout: time.Minute,
		Workers: workers, QueueSize: capacity, BatchSize: 2,
	}
	f.pool = New(cfg, f.repo, f.gateway, f.metrics, slog.New(slog.DiscardHandler), noop.NewTracerProvider().Tracer("test"), RealClock{})
	return f
}

func (f *fixture) expectFirstPage() *gomock.Call {
	return f.repo.EXPECT().StaleTrips(gomock.Any(), time.Minute, time.Time{}, (*model.PositionCursor)(nil), 2)
}

func (f *fixture) expectSuccess(trip model.StaleTrip) *gomock.Call {
	f.repo.EXPECT().PositionRequestNeeded(gomock.Any(), trip).Return(true, nil)
	f.gateway.EXPECT().RequestPosition(gomock.Any(), trip.ID, trip.DriverID).Return(nil)
	f.metrics.EXPECT().RequestDuration(gomock.Any(), resultSuccess, gomock.Any())
	return f.metrics.EXPECT().RequestFinished(gomock.Any(), resultSuccess)
}

func (f *fixture) enqueue(trips ...model.StaleTrip) {
	for _, trip := range trips {
		f.pool.queue.add(trip, trace.SpanContext{})
	}
}

func TestScanOnce(t *testing.T) {
	first, second, third := candidate(1), candidate(2), candidate(3)
	fourth, fifth := candidate(4), candidate(5)
	tests := []struct {
		name     string
		capacity int
		setup    func(*fixture)
		want     []model.StaleTrip
	}{
		{
			name: "next page uses the cutoff and last trip of the previous page", capacity: 5,
			setup: func(f *fixture) {
				afterSecond := &model.PositionCursor{PositionAt: second.PositionAt, ID: second.ID}
				afterFourth := &model.PositionCursor{PositionAt: fourth.PositionAt, ID: fourth.ID}
				gomock.InOrder(
					f.expectFirstPage().Return(model.StalePage{Trips: []model.StaleTrip{first, second}, Cutoff: testTime}, nil),
					f.repo.EXPECT().StaleTrips(gomock.Any(), time.Minute, testTime, afterSecond, 2).
						Return(model.StalePage{Trips: []model.StaleTrip{third, fourth}, Cutoff: testTime}, nil),
					f.repo.EXPECT().StaleTrips(gomock.Any(), time.Minute, testTime, afterFourth, 2).
						Return(model.StalePage{Trips: []model.StaleTrip{fifth}, Cutoff: testTime}, nil),
				)
				f.metrics.EXPECT().RowsRead(gomock.Any(), 5)
				f.metrics.EXPECT().StaleCheck(gomock.Any(), resultQueued).Times(5)
			},
			want: []model.StaleTrip{first, second, third, fourth, fifth},
		},
		{
			name: "full queue drops a newer trip and stops scanning", capacity: 1,
			setup: func(f *fixture) {
				f.expectFirstPage().Return(model.StalePage{Trips: []model.StaleTrip{first, second}, Cutoff: testTime}, nil)
				f.metrics.EXPECT().RowsRead(gomock.Any(), 2)
				f.metrics.EXPECT().StaleCheck(gomock.Any(), resultQueued)
				f.metrics.EXPECT().StaleCheck(gomock.Any(), resultDropped)
			},
			want: []model.StaleTrip{first},
		},
		{
			name: "older trip evicts a waiting trip and stops scanning", capacity: 1,
			setup: func(f *fixture) {
				f.enqueue(third)
				f.expectFirstPage().Return(model.StalePage{Trips: []model.StaleTrip{first, second}, Cutoff: testTime}, nil)
				f.metrics.EXPECT().RowsRead(gomock.Any(), 2)
				f.metrics.EXPECT().StaleCheck(gomock.Any(), resultQueued)
				f.metrics.EXPECT().StaleCheck(gomock.Any(), resultDropped)
			},
			want: []model.StaleTrip{first},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, 1, tt.capacity)
			tt.setup(f)

			f.pool.scanOnce(t.Context())

			assert.Equal(t, tt.want, drainQueue(t, f.pool.queue))
		})
	}
}

func slowPush(ctx context.Context, _, _ uuid.UUID) error {
	time.Sleep(5 * time.Second)
	return ctx.Err()
}

func TestWorkersAreBoundedAndDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, 4, 8)
		for n := byte(1); n <= 8; n++ {
			trip := candidate(n)
			f.enqueue(trip)
			f.repo.EXPECT().PositionRequestNeeded(gomock.Any(), trip).Return(true, nil)
			f.gateway.EXPECT().RequestPosition(gomock.Any(), trip.ID, trip.DriverID).DoAndReturn(slowPush)
		}
		f.metrics.EXPECT().RequestDuration(gomock.Any(), resultSuccess, gomock.Any()).Times(8)
		f.metrics.EXPECT().RequestFinished(gomock.Any(), resultSuccess).Times(8)

		f.pool.Start(t.Context())
		synctest.Wait()
		assert.EqualValues(t, 4, f.pool.ActiveWorkers())
		assert.Equal(t, 4, f.pool.QueueSize())

		require.NoError(t, f.pool.Stop(t.Context()))
		assert.Zero(t, f.pool.ActiveWorkers())
		assert.Zero(t, f.pool.QueueSize())
	})
}

func TestRepeatedTicksDoNotDuplicateInFlightRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, 1, 1)
		trip := candidate(1)
		f.expectFirstPage().Return(model.StalePage{Trips: []model.StaleTrip{trip}, Cutoff: testTime}, nil).Times(2)
		f.metrics.EXPECT().RowsRead(gomock.Any(), 1).Times(2)
		f.metrics.EXPECT().StaleCheck(gomock.Any(), resultQueued)
		f.metrics.EXPECT().StaleCheck(gomock.Any(), resultDuplicate)
		f.repo.EXPECT().PositionRequestNeeded(gomock.Any(), trip).Return(true, nil)
		f.gateway.EXPECT().RequestPosition(gomock.Any(), trip.ID, trip.DriverID).DoAndReturn(slowPush)
		f.metrics.EXPECT().RequestDuration(gomock.Any(), resultSuccess, gomock.Any())
		f.metrics.EXPECT().RequestFinished(gomock.Any(), resultSuccess)

		f.pool.Start(t.Context())
		time.Sleep(f.pool.cfg.Interval)
		synctest.Wait()
		require.EqualValues(t, 1, f.pool.ActiveWorkers())

		time.Sleep(f.pool.cfg.Interval)
		synctest.Wait()
		assert.Zero(t, f.pool.QueueSize())
		assert.EqualValues(t, 1, f.pool.ActiveWorkers())
		require.NoError(t, f.pool.Stop(t.Context()))
	})
}

func TestPoolCancel(t *testing.T) {
	first, second := candidate(1), candidate(2)
	tests := []struct {
		name   string
		setup  func(*fixture)
		cancel uuid.UUID
	}{
		{
			name: "coordinate arrives while waiting", cancel: second.ID,
			setup: func(f *fixture) {
				f.enqueue(first, second)
				f.repo.EXPECT().PositionRequestNeeded(gomock.Any(), first).Return(true, nil)
				f.gateway.EXPECT().RequestPosition(gomock.Any(), first.ID, first.DriverID).DoAndReturn(slowPush)
				f.metrics.EXPECT().RequestDuration(gomock.Any(), resultSuccess, gomock.Any())
				f.metrics.EXPECT().RequestFinished(gomock.Any(), resultSuccess)
				f.metrics.EXPECT().RequestFinished(gomock.Any(), resultCancelled)
			},
		},
		{
			name: "coordinate arrives during database check", cancel: first.ID,
			setup: func(f *fixture) {
				f.enqueue(first)
				f.repo.EXPECT().PositionRequestNeeded(gomock.Any(), first).
					DoAndReturn(func(context.Context, model.StaleTrip) (bool, error) {
						time.Sleep(5 * time.Second)
						return true, nil
					})
				f.metrics.EXPECT().RequestFinished(gomock.Any(), resultCancelled)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(t, 1, 2)
				tt.setup(f)
				f.pool.Start(t.Context())
				synctest.Wait()

				f.pool.Cancel(tt.cancel)
				f.pool.Cancel(tt.cancel)

				assert.Zero(t, f.pool.QueueSize())
				require.NoError(t, f.pool.Stop(t.Context()))
			})
		})
	}
}

func TestWorkerContinuesAfterError(t *testing.T) {
	first, next := candidate(1), candidate(2)
	tests := []struct {
		name  string
		setup func(*fixture)
	}{
		{
			name: "trip changed",
			setup: func(f *fixture) {
				f.repo.EXPECT().PositionRequestNeeded(gomock.Any(), first).Return(false, nil)
				gomock.InOrder(
					f.metrics.EXPECT().RequestFinished(gomock.Any(), resultCancelled),
					f.expectSuccess(next),
				)
			},
		},
		{
			name: "database error",
			setup: func(f *fixture) {
				f.repo.EXPECT().PositionRequestNeeded(gomock.Any(), first).Return(false, assert.AnError)
				gomock.InOrder(
					f.metrics.EXPECT().RequestFinished(gomock.Any(), resultError),
					f.expectSuccess(next),
				)
			},
		},
		{
			name: "push error",
			setup: func(f *fixture) {
				f.repo.EXPECT().PositionRequestNeeded(gomock.Any(), first).Return(true, nil)
				f.gateway.EXPECT().RequestPosition(gomock.Any(), first.ID, first.DriverID).Return(assert.AnError)
				f.metrics.EXPECT().RequestDuration(gomock.Any(), resultError, gomock.Any())
				gomock.InOrder(
					f.metrics.EXPECT().RequestFinished(gomock.Any(), resultError),
					f.expectSuccess(next),
				)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, 1, 2)
			tt.setup(f)
			f.enqueue(first, next)
			f.pool.queue.close()

			f.pool.work(t.Context())

			assert.Zero(t, f.pool.QueueSize())
		})
	}
}

func TestStopDeadlineCancelsInFlightRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, 1, 1)
		trip := candidate(1)
		var requestCtx context.Context
		f.repo.EXPECT().PositionRequestNeeded(gomock.Any(), trip).Return(true, nil)
		f.gateway.EXPECT().RequestPosition(gomock.Any(), trip.ID, trip.DriverID).
			DoAndReturn(func(ctx context.Context, _, _ uuid.UUID) error {
				requestCtx = ctx
				<-ctx.Done()
				return ctx.Err()
			})
		f.metrics.EXPECT().RequestDuration(gomock.Any(), resultError, gomock.Any())
		f.metrics.EXPECT().RequestFinished(gomock.Any(), resultError)
		f.enqueue(trip)
		f.pool.Start(t.Context())
		synctest.Wait()
		require.NotNil(t, requestCtx)
		require.NoError(t, requestCtx.Err())

		shutdownCtx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		err := f.pool.Stop(shutdownCtx)

		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorIs(t, shutdownCtx.Err(), context.DeadlineExceeded)
		synctest.Wait()
		assert.ErrorIs(t, requestCtx.Err(), context.Canceled)
		assert.Zero(t, f.pool.ActiveWorkers())
		select {
		case <-f.pool.done:
		default:
			t.Fatal("pool did not finish after cancelling the push")
		}
	})
}

func TestParentCancellationStopsBlockedScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, 2, 3)
		var scanCtx context.Context
		f.expectFirstPage().
			DoAndReturn(func(ctx context.Context, _ time.Duration, _ time.Time, _ *model.PositionCursor, _ int) (model.StalePage, error) {
				scanCtx = ctx
				<-ctx.Done()
				return model.StalePage{}, ctx.Err()
			})
		f.metrics.EXPECT().RowsRead(gomock.Any(), 0)
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		f.pool.Start(parent)
		time.Sleep(f.pool.cfg.Interval)
		synctest.Wait()
		require.NotNil(t, scanCtx)

		cancel()
		synctest.Wait()

		assert.ErrorIs(t, scanCtx.Err(), context.Canceled)
		select {
		case <-f.pool.done:
		default:
			t.Fatal("pool is still running after parent cancellation")
		}
		assert.Zero(t, f.pool.ActiveWorkers())
		assert.Zero(t, f.pool.QueueSize())
	})
}

func TestWorkerSpanLinksToScan(t *testing.T) {
	f := newFixture(t, 1, 3)
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { assert.NoError(t, provider.Shutdown(context.Background())) })
	f.pool.tracer = provider.Tracer("test")
	trip := candidate(1)
	f.expectFirstPage().Return(model.StalePage{Trips: []model.StaleTrip{trip}, Cutoff: testTime}, nil)
	f.metrics.EXPECT().RowsRead(gomock.Any(), 1)
	f.metrics.EXPECT().StaleCheck(gomock.Any(), resultQueued)
	f.expectSuccess(trip)

	f.pool.scanOnce(t.Context())
	f.pool.queue.close()
	task, ok := f.pool.queue.take(t.Context())
	require.True(t, ok)
	f.pool.process(t.Context(), task)
	spans := recorder.Ended()
	require.Len(t, spans, 2)
	scan, worker := spans[0], spans[1]
	assert.Equal(t, "positions.scan", scan.Name())
	assert.Equal(t, "positions.request", worker.Name())
	assert.False(t, worker.Parent().IsValid())
	assert.NotEqual(t, scan.SpanContext().TraceID(), worker.SpanContext().TraceID())
	require.Len(t, worker.Links(), 1)
	assert.Equal(t, scan.SpanContext(), worker.Links()[0].SpanContext)
}
