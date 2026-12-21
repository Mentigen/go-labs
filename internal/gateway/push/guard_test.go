package push

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
	"go.uber.org/goleak"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Mentigen/go-labs/internal/config"
	"github.com/Mentigen/go-labs/internal/infra/retry"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

func testGuard(t *testing.T, attempts int) *Guard {
	t.Helper()
	cfg := config.PushLimits{RPS: 10, Burst: 4, Failures: 2, Cooldown: time.Minute, Successes: 2}
	p := retry.Policy{Config: retry.Config{MaxAttempts: attempts, Initial: time.Millisecond, Multiplier: 2, Max: time.Second}}
	g, err := NewGuard(cfg, p, noop.NewMeterProvider())
	require.NoError(t, err)
	return g
}

func TestSharedBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		guard := testGuard(t, 1)
		var calls atomic.Int32
		send := func() error {
			calls.Add(1)
			return t.Context().Err()
		}
		var workers sync.WaitGroup
		for range 100 {
			workers.Go(func() {
				if err := guard.do(t.Context(), send); err != nil && !errors.Is(err, errLimited) {
					t.Error(err)
				}
			})
		}
		workers.Wait()
		require.EqualValues(t, 4, calls.Load())
		for range 10 {
			<-time.After(100 * time.Millisecond)
			require.NoError(t, guard.do(t.Context(), send))
			require.ErrorIs(t, guard.do(t.Context(), send), errLimited)
		}
		require.EqualValues(t, 14, calls.Load())
	})
}

func TestRejectedCallsDoNotDelayRefill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		guard := testGuard(t, 1)
		ctx := t.Context()
		for range 4 {
			require.NoError(t, guard.do(ctx, ctx.Err))
		}
		for range 9 {
			<-time.After(10 * time.Millisecond)
			require.ErrorIs(t, guard.do(ctx, ctx.Err), errLimited)
		}
		<-time.After(10 * time.Millisecond)
		require.NoError(t, guard.do(ctx, ctx.Err))
	})
}

func TestPushRetries(t *testing.T) {
	badPayload := &HTTPError{Status: http.StatusBadRequest}
	invalidID := status.Error(codes.InvalidArgument, "bad id")
	tests := []struct {
		name      string
		failure   error
		wantErr   error
		wantCalls int
		wantDelay time.Duration
	}{
		{"bad payload", badPayload, badPayload, 1, 0},
		{"invalid argument", invalidID, invalidID, 1, 0},
		{"unavailable", status.Error(codes.Unavailable, "offline"), nil, 2, time.Millisecond},
		{"quota", status.Error(codes.ResourceExhausted, "busy"), nil, 2, time.Millisecond},
		{"gateway timeout", &HTTPError{Status: 504}, nil, 2, time.Millisecond},
		{"retry after", &HTTPError{Status: 429, after: "2"}, nil, 2, 2 * time.Second},
		{"immediate retry", &HTTPError{Status: 429, after: "0"}, nil, 2, 0},
		{"bad hint", &HTTPError{Status: 429, after: "later"}, nil, 2, time.Millisecond},
		{"server timeout", context.DeadlineExceeded, nil, 2, time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				guard := testGuard(t, 3)
				start := time.Now()
				calls := 0
				err := guard.do(t.Context(), func() error {
					calls++
					if calls == 1 {
						return tt.failure
					}
					return nil
				})
				require.ErrorIs(t, err, tt.wantErr)
				require.Equal(t, tt.wantCalls, calls)
				require.Equal(t, tt.wantDelay, time.Since(start))
			})
		})
	}
}

func TestRetryAfterExceedsTaskBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		guard := testGuard(t, 3)
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		calls := 0
		err := guard.do(ctx, func() error {
			calls++
			return &HTTPError{Status: 429, after: start.Add(time.Minute).Format(http.TimeFormat)}
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 1, calls)
		require.Equal(t, time.Second, time.Since(start))
	})
}

func TestBreakerRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		guard := testGuard(t, 1)
		offline := &HTTPError{Status: 503}
		fail := func() error { return offline }
		ok := func() error { return nil }
		ctx := t.Context()
		for range 2 {
			require.ErrorIs(t, guard.do(ctx, fail), offline)
		}
		require.ErrorIs(t, guard.do(ctx, ok), errOpen)

		<-time.After(time.Minute)
		require.NoError(t, guard.do(ctx, ok))
		require.ErrorIs(t, guard.do(ctx, fail), offline)
		require.ErrorIs(t, guard.do(ctx, ok), errOpen)

		<-time.After(time.Minute)
		require.NoError(t, guard.do(ctx, func() error {
			require.ErrorIs(t, guard.do(ctx, ok), errOpen)
			return nil
		}))
		require.NoError(t, guard.do(ctx, ok))
		require.ErrorIs(t, guard.do(ctx, fail), offline)
		require.NoError(t, guard.do(ctx, ok))
	})
}

func TestLateSuccessDoesNotCloseBreaker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		guard := testGuard(t, 1)
		ctx := t.Context()
		started := make(chan struct{})
		finish := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- guard.do(ctx, func() error {
				close(started)
				<-finish
				return nil
			})
		}()
		<-started
		offline := &HTTPError{Status: http.StatusServiceUnavailable}
		for range 2 {
			require.ErrorIs(t, guard.do(ctx, func() error { return offline }), offline)
		}
		close(finish)
		require.NoError(t, <-done)
		require.ErrorIs(t, guard.do(ctx, func() error {
			t.Fatal("unexpected probe before cooldown")
			return nil
		}), errOpen)
	})
}
