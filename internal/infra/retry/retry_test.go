package retry

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

func TestBackoff(t *testing.T) {
	cfg := Config{Initial: 100 * time.Millisecond, Max: 500 * time.Millisecond, Multiplier: 2}
	for attempt, ms := range []int{100, 200, 400, 500, 500} {
		require.Equal(t, time.Duration(ms)*time.Millisecond, cfg.Delay(attempt))
	}
	cfg.Jitter = 0.2
	for _, tt := range []struct {
		draw float64
		want time.Duration
	}{
		{0, 160 * time.Millisecond}, {0.5, 200 * time.Millisecond}, {1, 240 * time.Millisecond},
	} {
		require.Equal(t, tt.want, cfg.delay(1, tt.draw))
	}
	require.Equal(t, cfg.Max, cfg.delay(10000, 1))
}

func TestAttempts(t *testing.T) {
	temporary := errors.New("unavailable")
	tests := []struct {
		name    string
		results []error
		wantErr error
		elapsed time.Duration
	}{
		{"permanent failure", []error{context.Canceled}, context.Canceled, 0},
		{"second attempt succeeds", []error{temporary, nil}, nil, time.Second},
		{"attempt limit includes first call", []error{temporary, temporary, temporary}, temporary, 3 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := Policy{Config: Config{MaxAttempts: 3, Initial: time.Second, Multiplier: 2, Max: time.Minute}}
				start := time.Now()
				calls := 0
				err := p.Do(t.Context(), "test", func(err error) bool { return errors.Is(err, temporary) }, func() error {
					require.Less(t, calls, len(tt.results), "unexpected attempt %d", calls+1)
					calls++
					return tt.results[calls-1]
				})
				require.ErrorIs(t, err, tt.wantErr)
				require.Equal(t, len(tt.results), calls)
				require.Equal(t, tt.elapsed, time.Since(start))
			})
		})
	}
}

func TestCancelDuringBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := Policy{Config: Config{MaxAttempts: 2, Initial: time.Minute, Max: time.Minute, Multiplier: 2}}
		start := time.Now()
		time.AfterFunc(time.Second, cancel)
		calls := 0
		err := p.Do(ctx, "test", func(error) bool { return true }, func() error {
			calls++
			return context.DeadlineExceeded
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 1, calls)
		require.Equal(t, time.Second, time.Since(start))
	})
}
