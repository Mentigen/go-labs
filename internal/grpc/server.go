package tripgrpc

import (
	"context"
	"log/slog"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"

	tripv1 "github.com/Mentigen/go-labs/internal/generated/trip/v1"
	triprpc "github.com/Mentigen/go-labs/internal/grpc/trip"
	"github.com/Mentigen/go-labs/internal/grpc/trip/addposition"
	"github.com/Mentigen/go-labs/internal/grpc/trip/create"
	"github.com/Mentigen/go-labs/internal/grpc/trip/finish"
	"github.com/Mentigen/go-labs/internal/grpc/trip/get"
	"github.com/Mentigen/go-labs/internal/grpc/trip/listpositions"
	"github.com/Mentigen/go-labs/internal/grpc/trip/watchpositions"
	"github.com/Mentigen/go-labs/internal/infra/telemetry"
)

type service struct {
	tripv1.UnimplementedTripServiceServer
	create      triprpc.Creator
	get, finish triprpc.TripByID
	save        triprpc.Saver
	list        triprpc.Lister
	watch       triprpc.Watcher
}

func New(
	createUC triprpc.Creator,
	getUC, finishUC triprpc.TripByID,
	saveUC triprpc.Saver,
	listUC triprpc.Lister,
	watchUC triprpc.Watcher,
	logger *slog.Logger,
	tel *telemetry.Telemetry,
) (*grpc.Server, error) {
	middleware, err := newMiddleware(logger, tel)
	if err != nil {
		return nil, err
	}

	server := grpc.NewServer(grpc.UnaryInterceptor(middleware.unary), grpc.StreamInterceptor(middleware.stream))
	tripv1.RegisterTripServiceServer(server, &service{create: createUC, get: getUC, finish: finishUC, save: saveUC, list: listUC, watch: watchUC})
	healthService := health.NewServer()
	healthService.SetServingStatus(tripv1.TripService_ServiceDesc.ServiceName, healthv1.HealthCheckResponse_SERVING)
	healthv1.RegisterHealthServer(server, healthService)
	reflection.Register(server)
	return server, nil
}

func (s *service) CreateTrip(ctx context.Context, r *tripv1.CreateTripRequest) (*tripv1.Trip, error) {
	return create.Handle(ctx, r, s.create)
}

func (s *service) GetTrip(ctx context.Context, r *tripv1.GetTripRequest) (*tripv1.Trip, error) {
	return get.Handle(ctx, r, s.get)
}

func (s *service) FinishTrip(ctx context.Context, r *tripv1.FinishTripRequest) (*tripv1.Trip, error) {
	return finish.Handle(ctx, r, s.finish)
}

func (s *service) AddPosition(ctx context.Context, r *tripv1.AddPositionRequest) (*tripv1.Position, error) {
	return addposition.Handle(ctx, r, s.save)
}

func (s *service) ListPositions(ctx context.Context, r *tripv1.ListPositionsRequest) (*tripv1.ListPositionsResponse, error) {
	return listpositions.Handle(ctx, r, s.list)
}

func (s *service) WatchTripPositions(r *tripv1.WatchTripPositionsRequest, stream grpc.ServerStreamingServer[tripv1.Position]) error {
	return watchpositions.Handle(r, stream, s.watch)
}
