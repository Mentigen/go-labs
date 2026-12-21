package container

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/Mentigen/go-labs/internal/config"
	"github.com/Mentigen/go-labs/internal/gateway/push"
	"github.com/Mentigen/go-labs/internal/infra/postgres/transaction"
	"github.com/Mentigen/go-labs/internal/infra/telemetry"
	triprepository "github.com/Mentigen/go-labs/internal/repository/trip"
	"github.com/Mentigen/go-labs/internal/usecase/position/save"
	"github.com/Mentigen/go-labs/internal/worker/positions"
)

type pushGateway interface {
	RequestPosition(context.Context, uuid.UUID, uuid.UUID) error
	Close()
}

func newGateway(cfg config.PositionsConfig, guard *push.Guard, otel *telemetry.Telemetry) (pushGateway, error) {
	if cfg.PushGRPCAddr != "" {
		return push.NewGRPC(cfg.PushGRPCAddr, guard, cfg.RequestTimeout, otel.TracerProvider, otel.MeterProvider, otel.Propagator)
	}

	return push.New(cfg.PushURL, guard, cfg.RequestTimeout, otel.TracerProvider, otel.Propagator, uuid.New)
}

func newPositions(
	cfg config.PositionsConfig,
	guard *push.Guard,
	logger *slog.Logger,
	repo *triprepository.Repository,
	tx *transaction.Manager,
	otel *telemetry.Telemetry,
) (*positions.Pool, pushGateway, *save.Usecase, error) {
	gateway, err := newGateway(cfg, guard, otel)
	if err != nil {
		return nil, nil, nil, err
	}

	metrics, err := telemetry.NewPositionMetrics(otel.MeterProvider)
	if err != nil {
		gateway.Close()
		return nil, nil, nil, err
	}

	worker := positions.New(positions.Config{
		Interval: cfg.CheckInterval, StaleAfter: cfg.StaleAfter, RequestTimeout: cfg.RequestTimeout,
		Workers: cfg.Workers, QueueSize: cfg.QueueSize, BatchSize: cfg.BatchSize,
	}, repo, gateway, metrics, logger, otel.TracerProvider.Tracer("tripgo.positions"), positions.RealClock{})
	if err := telemetry.RegisterPositionPool(otel.MeterProvider, worker.QueueSize, worker.ActiveWorkers); err != nil {
		gateway.Close()
		return nil, nil, nil, err
	}

	return worker, gateway, save.New(repo, tx, worker, metrics, time.Now), nil
}
