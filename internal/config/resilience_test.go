package config_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Mentigen/go-labs/internal/config"
)

func TestInvalidResilienceSettings(t *testing.T) {
	const jitter = "PUSH_BACKOFF_JITTER"
	for _, tt := range []struct{ name, value string }{
		{"PUSH_BACKOFF_MULTIPLIER", "1"},
		{"PUSH_BACKOFF_MULTIPLIER", "Inf"},
		{jitter, "NaN"},
		{jitter, "0"},
		{jitter, "1.2"},
		{"PUSH_BACKOFF_MAX", "1ms"},
		{"PUSH_RETRY_MAX_ATTEMPTS", "0"},
		{"PUSH_RATE_LIMIT_RPS", "0"},
		{"PUSH_RATE_LIMIT_BURST", "-1"},
		{"PUSH_BREAKER_FAILURES", "0"},
		{"PUSH_BREAKER_COOLDOWN", "0s"},
		{"PUSH_BREAKER_SUCCESSES", "0"},
		{"OUTBOX_POLL_INTERVAL", "0s"},
		{"OUTBOX_BATCH_SIZE", "-1"},
	} {
		t.Run(tt.name+"="+tt.value, func(t *testing.T) {
			setValidEnvironment(t)
			t.Setenv(tt.name, tt.value)
			_, err := config.Load()
			require.ErrorContains(t, err, tt.name)
		})
	}
}
