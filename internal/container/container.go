package container

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"

	"github.com/Mentigen/go-labs/internal/config"
	"github.com/Mentigen/go-labs/internal/domain/trip"
	"github.com/Mentigen/go-labs/internal/gateway/push"
	tripgrpc "github.com/Mentigen/go-labs/internal/grpc"
	httpserver "github.com/Mentigen/go-labs/internal/http"
	"github.com/Mentigen/go-labs/internal/http/health"
	"github.com/Mentigen/go-labs/internal/http/position"
	createhandler "github.com/Mentigen/go-labs/internal/http/trip/create"
	finishhandler "github.com/Mentigen/go-labs/internal/http/trip/finish"
	gethandler "github.com/Mentigen/go-labs/internal/http/trip/get"
	"github.com/Mentigen/go-labs/internal/infra/kafka"
	"github.com/Mentigen/go-labs/internal/infra/postgres"
	"github.com/Mentigen/go-labs/internal/infra/postgres/transaction"
	"github.com/Mentigen/go-labs/internal/infra/retry"
	"github.com/Mentigen/go-labs/internal/infra/telemetry"
	"github.com/Mentigen/go-labs/internal/infra/triphash"
	outboxstore "github.com/Mentigen/go-labs/internal/repository/outbox"
	triprepository "github.com/Mentigen/go-labs/internal/repository/trip"
	"github.com/Mentigen/go-labs/internal/usecase/position/list"
	"github.com/Mentigen/go-labs/internal/usecase/position/save"
	"github.com/Mentigen/go-labs/internal/usecase/position/watch"
	createusecase "github.com/Mentigen/go-labs/internal/usecase/trip/create"
	finishusecase "github.com/Mentigen/go-labs/internal/usecase/trip/finish"
	getusecase "github.com/Mentigen/go-labs/internal/usecase/trip/get"
	"github.com/Mentigen/go-labs/internal/worker/outbox"
	"github.com/Mentigen/go-labs/internal/worker/positions"
)

const transactionTracerName = "github.com/Mentigen/go-labs/internal/infra/postgres/transaction"

type Container struct {
	Logger *slog.Logger
	Server *http.Server

	pool       *pgxpool.Pool
	telemetry  *telemetry.Telemetry
	positions  *positions.Pool
	push       pushGateway
	GRPC       *grpc.Server
	watch      *watch.Service
	broker     *kafka.Broker
	stopPoll   context.CancelFunc
	publisher  *outbox.Publisher
	outboxDone chan struct{}
}

func New(ctx context.Context, cfg config.Config) (*Container, error) {
	logger := telemetry.NewLogger(os.Stdout, cfg.LogLevel, cfg.Telemetry.ServiceName)

	otel, err := telemetry.Setup(ctx, cfg.Telemetry, logger)
	if err != nil {
		return nil, fmt.Errorf("set up telemetry: %w", err)
	}

	policy, err := retry.New(cfg.Retry, otel.MeterProvider)
	if err != nil {
		_ = otel.Shutdown(ctx)
		return nil, err
	}

	guard, err := push.NewGuard(cfg.Push, policy, otel.MeterProvider)
	if err != nil {
		_ = otel.Shutdown(ctx)
		return nil, err
	}

	pool, err := newPool(ctx, cfg.Database, otel)
	if err != nil {
		_ = otel.Shutdown(ctx)
		return nil, err
	}

	repository := triprepository.New(pool, cfg.Database.QueryTimeout)
	txManager := transaction.NewManager(pool, otel.TracerProvider.Tracer(transactionTracerName), cfg.Database.QueryTimeout)
	worker, gateway, saver, err := newPositions(cfg.Positions, guard, logger, repository, txManager, otel)
	if err != nil {
		pool.Close()
		_ = otel.Shutdown(ctx)
		return nil, err
	}

	c := &Container{Logger: logger, pool: pool, positions: worker, push: gateway, telemetry: otel}
	if err := c.servers(ctx, cfg, policy, repository, txManager, saver); err != nil {
		if c.broker != nil {
			_ = c.broker.Stop(ctx)
		}

		gateway.Close()
		pool.Close()
		_ = otel.Shutdown(ctx)
		return nil, err
	}

	pollCtx, stopPoll := context.WithCancel(ctx)
	c.stopPoll = stopPoll
	c.broker.Start(pollCtx)
	c.outboxDone = make(chan struct{})
	go func() {
		defer close(c.outboxDone)
		c.publisher.Run(pollCtx)
	}()
	worker.Start(context.WithoutCancel(ctx))
	return c, nil
}

func (c *Container) Shutdown(ctx context.Context) error {
	c.stopPoll()
	c.watch.Close()
	grpcDone := make(chan struct{})
	go func() {
		c.GRPC.GracefulStop()
		close(grpcDone)
	}()
	forced := context.AfterFunc(ctx, c.GRPC.Stop)
	defer forced()
	if err := c.Server.Shutdown(ctx); err != nil {
		_ = c.Server.Close()
		c.positions.Abort()
		return fmt.Errorf("drain HTTP requests: %w", err)
	}

	select {
	case <-grpcDone:
	case <-ctx.Done():
		return ctx.Err()
	}

	if err := c.positions.Stop(ctx); err != nil {
		return err
	}

	c.push.Close()
	select {
	case <-c.outboxDone:
	case <-ctx.Done():
		return ctx.Err()
	}

	if err := c.broker.Stop(ctx); err != nil {
		return err
	}

	c.flushTelemetry(ctx)
	closed := make(chan struct{})
	go func() {
		c.pool.Close()
		close(closed)
	}()
	select {
	case <-closed:
		return nil
	case <-ctx.Done():
		return errors.New("close database pool: shutdown budget exceeded")
	}
}

func (c *Container) flushTelemetry(ctx context.Context) {
	flushContext := ctx

	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc

		flushContext, cancel = context.WithTimeout(ctx, time.Until(deadline)/2)
		defer cancel()
	}

	if err := c.telemetry.Shutdown(flushContext); err != nil {
		c.Logger.WarnContext(ctx, "telemetry was not flushed", slog.String("error", err.Error()))
	}
}

func newPool(ctx context.Context, cfg config.DatabaseConfig, otel *telemetry.Telemetry) (*pgxpool.Pool, error) {
	queryTracer, err := postgres.NewQueryTracer(otel.TracerProvider, otel.MeterProvider)
	if err != nil {
		return nil, fmt.Errorf("create query tracer: %w", err)
	}

	connectContext, cancel := context.WithTimeout(ctx, cfg.ConnectTimeout)
	defer cancel()

	poolConfig, err := postgres.NewPoolConfig(cfg, queryTracer)
	if err != nil {
		return nil, err
	}

	pool, err := pgxpool.NewWithConfig(connectContext, poolConfig)
	if err != nil {
		return nil, fmt.Errorf("connect to database: %w", err)
	}

	if err := pool.Ping(connectContext); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}

	return pool, nil
}

type finishTrip func(context.Context, uuid.UUID) (trip.Trip, error)

func (f finishTrip) Execute(ctx context.Context, id uuid.UUID) (trip.Trip, error) { return f(ctx, id) }

type savePosition func(context.Context, uuid.UUID, trip.PositionInput) (trip.Position, error)

func (s savePosition) Execute(ctx context.Context, id uuid.UUID, input trip.PositionInput) (trip.Position, error) {
	return s(ctx, id, input)
}

func (c *Container) servers(ctx context.Context, cfg config.Config, policy retry.Policy, repository *triprepository.Repository, txManager *transaction.Manager, saver *save.Usecase) error {
	logger, otel := c.Logger, c.telemetry
	tripMetrics, err := telemetry.NewTripMetrics(otel.MeterProvider)
	if err != nil {
		return fmt.Errorf("create trip metrics: %w", err)
	}

	err = telemetry.RegisterActiveTrips(otel.MeterProvider, repository.CountActive, cfg.Database.QueryTimeout, otel.ReportError)
	if err != nil {
		return fmt.Errorf("register active trips gauge: %w", err)
	}

	now := time.Now

	createUsecase := createusecase.New(repository, triphash.Hasher{}, txManager, tripMetrics, logger, now, uuid.New)
	getUsecase := getusecase.New(repository)
	finishUsecase := finishusecase.New(repository, txManager, tripMetrics, logger, now)

	lister := list.New(repository)
	c.watch = watch.New(cfg.WatchDrainTimeout, getUsecase.Execute, saver.Execute, finishUsecase.Execute)
	broker, err := kafka.New(ctx, kafka.Config(cfg.Broker), policy, createUsecase, logger,
		otel.TracerProvider, otel.MeterProvider, otel.Propagator)
	if err != nil {
		return fmt.Errorf("configure broker: %w", err)
	}

	c.broker = broker
	store := outboxstore.New(c.pool, otel.TracerProvider.Tracer("tripgo.outbox"), cfg.Database.QueryTimeout, cfg.Broker.Timeout)
	c.publisher, err = outbox.New(cfg.Outbox, cfg.Retry, store, broker.Publish, logger, otel.MeterProvider)
	if err != nil {
		return fmt.Errorf("configure outbox: %w", err)
	}

	savePoint := savePosition(c.watch.Save)
	finish := finishTrip(c.watch.Finish)
	c.GRPC, err = tripgrpc.New(createUsecase, getUsecase, finish, savePoint, lister, c.watch, logger, otel)
	if err != nil {
		return err
	}

	router, err := httpserver.NewRouter(httpserver.Options{
		Handlers: httpserver.Handlers{
			Create:    createhandler.New(createUsecase, logger),
			Get:       gethandler.New(getUsecase, logger),
			Finish:    finishhandler.New(finish, logger),
			Health:    health.New(c.pool, cfg.Database.QueryTimeout),
			Positions: position.New(savePoint, lister, logger),
		},
		Logger:         logger,
		TracerProvider: otel.TracerProvider,
		MeterProvider:  otel.MeterProvider,
		Propagator:     otel.Propagator,
	})
	if err != nil {
		return fmt.Errorf("build router: %w", err)
	}

	c.Server = httpserver.NewServer(cfg.HTTPAddr, router, cfg.HTTPTimeouts)
	return nil
}
