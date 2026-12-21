package retry

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"math"
	"net"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type Config struct {
	MaxAttempts        int
	Initial, Max       time.Duration
	Multiplier, Jitter float64
}

func (c Config) Delay(attempt int) time.Duration {
	var sample [4]byte
	rand.Read(sample[:])
	return c.delay(attempt, float64(binary.LittleEndian.Uint32(sample[:]))/math.MaxUint32)
}

func (c Config) delay(attempt int, draw float64) time.Duration {
	base := min(float64(c.Max), float64(c.Initial)*math.Pow(c.Multiplier, float64(attempt)))
	delay := base * (1 + c.Jitter*(2*draw-1))
	if delay >= float64(c.Max) {
		return c.Max
	}
	return time.Duration(delay)
}

type Policy struct {
	Config
	attempts metric.Int64Counter
}

func New(cfg Config, meters metric.MeterProvider) (Policy, error) {
	attempts, err := meters.Meter("tripgo.retry").Int64Counter("tripgo.retry.attempts")
	return Policy{Config: cfg, attempts: attempts}, err
}

func Timeout(err error) bool {
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout()
}

func (p Policy) Do(ctx context.Context, operation string, retryable func(error) bool, call func() error) error {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if attempt > 0 {
			p.record(ctx, operation, "retry")
		}
		err := call()
		if err == nil {
			p.record(ctx, operation, "success")
			return nil
		}
		if !retryable(err) {
			return err
		}
		if attempt+1 >= p.MaxAttempts || ctx.Err() != nil {
			p.record(ctx, operation, "exhausted")
			return err
		}
		delay := p.Delay(attempt)
		var hint interface{ RetryAfter() (time.Duration, bool) }
		if errors.As(err, &hint) {
			if d, ok := hint.RetryAfter(); ok {
				delay = d
			}
		}
		select {
		case <-ctx.Done():
			p.record(ctx, operation, "exhausted")
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

func (p Policy) record(ctx context.Context, operation, outcome string) {
	if p.attempts != nil {
		p.attempts.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", operation), attribute.String("outcome", outcome)))
	}
}
