package config

import (
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/Mentigen/go-labs/internal/infra/retry"
)

type PushLimits struct {
	RPS, Burst          int
	Failures, Successes int
	Cooldown            time.Duration
}

type OutboxConfig struct {
	PollInterval time.Duration
	BatchSize    int
}

func (c *Config) loadResilience() error {
	for _, field := range []struct {
		name     string
		target   *int
		fallback int
	}{
		{"PUSH_RETRY_MAX_ATTEMPTS", &c.Retry.MaxAttempts, 3},
		{"PUSH_RATE_LIMIT_RPS", &c.Push.RPS, 20},
		{"PUSH_RATE_LIMIT_BURST", &c.Push.Burst, 40},
		{"PUSH_BREAKER_FAILURES", &c.Push.Failures, 5},
		{"PUSH_BREAKER_SUCCESSES", &c.Push.Successes, 2},
		{"OUTBOX_BATCH_SIZE", &c.Outbox.BatchSize, 100},
	} {
		v, err := optionalPositiveInt(field.name, field.fallback)
		if err != nil {
			return err
		}

		*field.target = v
	}

	for _, field := range []struct {
		name     string
		target   *time.Duration
		fallback time.Duration
	}{
		{"PUSH_BACKOFF_INITIAL", &c.Retry.Initial, 100 * time.Millisecond},
		{"PUSH_BACKOFF_MAX", &c.Retry.Max, 2 * time.Second},
		{"PUSH_BREAKER_COOLDOWN", &c.Push.Cooldown, 10 * time.Second},
		{"OUTBOX_POLL_INTERVAL", &c.Outbox.PollInterval, time.Second},
	} {
		v, err := optionalDuration(field.name, field.fallback)
		if err != nil {
			return err
		}

		*field.target = v
	}

	return loadBackoff(&c.Retry)
}

func loadBackoff(c *retry.Config) error {
	if c.Max < c.Initial {
		return fmt.Errorf("PUSH_BACKOFF_MAX must not be less than PUSH_BACKOFF_INITIAL")
	}

	multiplier, err := strconv.ParseFloat(optionalString("PUSH_BACKOFF_MULTIPLIER", "2"), 64)
	if err != nil || !(multiplier > 1) || math.IsInf(multiplier, 1) {
		return fmt.Errorf("PUSH_BACKOFF_MULTIPLIER must be finite and greater than 1")
	}

	jitter, err := strconv.ParseFloat(optionalString("PUSH_BACKOFF_JITTER", "0.2"), 64)
	if err != nil || !(jitter > 0 && jitter <= 1) {
		return fmt.Errorf("PUSH_BACKOFF_JITTER must be greater than 0 and at most 1")
	}

	c.Multiplier, c.Jitter = multiplier, jitter
	return nil
}
