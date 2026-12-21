package push

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Mentigen/go-labs/internal/config"
	"github.com/Mentigen/go-labs/internal/infra/retry"
)

var (
	errOpen    = errors.New("push circuit open")
	errLimited = errors.New("push rate limit exceeded")
)

const (
	closed   = "closed"
	open     = "open"
	halfOpen = "half-open"
)

type Guard struct {
	mu                     sync.Mutex
	limits                 config.PushLimits
	retry                  retry.Policy
	decisions, transitions metric.Int64Counter
	tokens                 float64
	last                   time.Time
	state                  string
	generation             uint64
	probe                  bool
	streak                 int
	reopenAt               time.Time
}

func NewGuard(limits config.PushLimits, policy retry.Policy, meters metric.MeterProvider) (*Guard, error) {
	meter := meters.Meter("tripgo.push")
	decisions, err := meter.Int64Counter("tripgo.ratelimit.decisions")
	if err != nil {
		return nil, err
	}
	transitions, err := meter.Int64Counter("tripgo.breaker.transitions")
	if err != nil {
		return nil, err
	}
	return &Guard{
		limits: limits, retry: policy, decisions: decisions, transitions: transitions,
		tokens: float64(limits.Burst), last: time.Now(), state: closed,
	}, nil
}

func (g *Guard) do(ctx context.Context, send func() error) error {
	return g.retry.Do(ctx, "push", retryable, func() error {
		generation, err := g.admit(ctx)
		if err != nil {
			return err
		}
		err = send()
		if g.complete(ctx, generation, err) && retryable(err) {
			return errors.Join(errOpen, err)
		}
		return err
	})
}

func (g *Guard) admit(ctx context.Context) (uint64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if g.state == open {
		if now.Before(g.reopenAt) {
			return 0, errOpen
		}
		g.transition(ctx, halfOpen)
	}
	if g.probe {
		return 0, errOpen
	}
	available := g.tokens + now.Sub(g.last).Seconds()*float64(g.limits.RPS)
	if available < 1 {
		g.decision(ctx, "throttled")
		return 0, errLimited
	}
	g.tokens = min(float64(g.limits.Burst), available) - 1
	g.last = now
	g.decision(ctx, "allowed")
	g.probe = g.state == halfOpen
	return g.generation, nil
}

func (g *Guard) decision(ctx context.Context, result string) {
	g.decisions.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", "push"), attribute.String("result", result)))
}

func (g *Guard) complete(ctx context.Context, generation uint64, err error) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if generation != g.generation {
		return g.state != closed
	}
	g.probe = false
	if ctx.Err() == context.Canceled {
		return false
	}
	if g.state == halfOpen {
		if err != nil {
			g.transition(ctx, open)
			return true
		}
		g.streak++
		if g.streak >= g.limits.Successes {
			g.transition(ctx, closed)
		}
		return false
	}
	if !retryable(err) {
		g.streak = 0
		return false
	}
	g.streak++
	if g.streak < g.limits.Failures {
		return false
	}
	g.transition(ctx, open)
	return true
}

func (g *Guard) transition(ctx context.Context, next string) {
	g.transitions.Add(ctx, 1, metric.WithAttributes(attribute.String("from", g.state), attribute.String("to", next)))
	g.generation++
	g.state = next
	g.streak = 0
	if next == open {
		g.reopenAt = time.Now().Add(g.limits.Cooldown)
	}
}

func retryable(err error) bool {
	if err == nil || errors.Is(err, errOpen) {
		return false
	}
	var remote *HTTPError
	if errors.As(err, &remote) {
		return remote.Status == http.StatusTooManyRequests || remote.Status >= 500 && remote.Status < 600
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.ResourceExhausted, codes.DeadlineExceeded:
		return true
	default:
		return retry.Timeout(err)
	}
}

func (e *HTTPError) RetryAfter() (time.Duration, bool) {
	if e.Status != http.StatusTooManyRequests || e.after == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseUint(e.after, 10, 32); err == nil {
		return time.Duration(seconds) * time.Second, true
	}
	date, err := http.ParseTime(e.after)
	return max(0, time.Until(date)), err == nil
}
