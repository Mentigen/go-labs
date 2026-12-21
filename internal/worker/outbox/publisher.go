package outbox

import (
	"context"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/Mentigen/go-labs/internal/config"
	"github.com/Mentigen/go-labs/internal/infra/retry"
	"github.com/Mentigen/go-labs/internal/model"
	store "github.com/Mentigen/go-labs/internal/repository/outbox"
)

type Publisher struct {
	cfg       config.OutboxConfig
	backoff   retry.Config
	repo      *store.Repository
	publish   func(context.Context, model.Event) error
	logger    *slog.Logger
	pending   metric.Int64Gauge
	published metric.Int64Counter
	age       metric.Float64Histogram
}

func New(
	cfg config.OutboxConfig,
	backoff retry.Config,
	repo *store.Repository,
	publish func(context.Context, model.Event) error,
	logger *slog.Logger,
	meters metric.MeterProvider,
) (*Publisher, error) {
	meter := meters.Meter("tripgo.outbox")
	pending, err := meter.Int64Gauge("tripgo.outbox.pending")
	if err != nil {
		return nil, err
	}
	published, err := meter.Int64Counter("tripgo.outbox.published")
	if err != nil {
		return nil, err
	}
	age, err := meter.Float64Histogram("tripgo.outbox.age", metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}
	return &Publisher{
		cfg: cfg, backoff: backoff, repo: repo, publish: publish, logger: logger,
		pending: pending, published: published, age: age,
	}, nil
}

func (p *Publisher) Run(ctx context.Context) {
	ticker := time.NewTicker(p.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := p.Poll(ctx); err != nil && ctx.Err() == nil {
				p.logger.ErrorContext(ctx, "poll outbox", "error", err)
			}
		}
	}
}

func (p *Publisher) Poll(ctx context.Context) error {
	count, age, err := p.repo.Stats(ctx)
	if err != nil {
		return err
	}
	p.pending.Record(ctx, count)
	if count == 0 {
		return nil
	}
	p.age.Record(ctx, age)
	return p.repo.Batch(ctx, p.cfg.BatchSize, p.send)
}

func (p *Publisher) send(ctx context.Context, event model.Event) error {
	if err := p.publish(ctx, event); err != nil {
		p.published.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "error")))
		p.logger.WarnContext(ctx, "publish outbox event", "event_id", event.ID, "trip_id", event.TripID, "error", err)
		return p.repo.Failed(ctx, event.ID, err.Error(), p.backoff.Delay(event.Attempts))
	}
	p.published.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "ok")))
	return p.repo.Published(ctx, event.ID)
}
