package tripgrpc_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	tripv1 "github.com/Mentigen/go-labs/internal/generated/trip/v1"
	tripgrpc "github.com/Mentigen/go-labs/internal/grpc"
	"github.com/Mentigen/go-labs/internal/infra/telemetry"
	"github.com/Mentigen/go-labs/internal/model"
)

type fixture struct {
	create      *MockCreator
	get, finish *MockTripByID
	save        *MockSaver
	list        *MockLister
	watch       *MockWatcher
	conn        *grpc.ClientConn
	client      tripv1.TripServiceClient
	reader      *sdkmetric.ManualReader
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctrl, mockCtx := gomock.WithContext(t.Context(), t)
	f := &fixture{
		create: NewMockCreator(ctrl),
		get:    NewMockTripByID(ctrl), finish: NewMockTripByID(ctrl),
		save: NewMockSaver(ctrl), list: NewMockLister(ctrl), watch: NewMockWatcher(ctrl),
		reader: sdkmetric.NewManualReader(),
	}
	tel := &telemetry.Telemetry{
		MeterProvider:  sdkmetric.NewMeterProvider(sdkmetric.WithReader(f.reader)),
		TracerProvider: sdktrace.NewTracerProvider(),
		Propagator:     propagation.TraceContext{},
	}
	srv, err := tripgrpc.New(f.create, f.get, f.finish, f.save, f.list, f.watch, slog.New(slog.NewTextHandler(io.Discard, nil)), tel)
	require.NoError(t, err)
	listener := bufconn.Listen(1 << 20)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(listener)
	}()
	stopOnMockFailure := context.AfterFunc(mockCtx, srv.Stop)
	t.Cleanup(func() {
		stopOnMockFailure()
		srv.Stop()
		_ = listener.Close()
		<-done
		require.NoError(t, tel.Shutdown(context.Background()))
	})
	f.conn, err = grpc.NewClient("passthrough:///test",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.conn.Close()) })
	f.client = tripv1.NewTripServiceClient(f.conn)
	return f
}

func validCreate(id uuid.UUID) *tripv1.CreateTripRequest {
	return &tripv1.CreateTripRequest{
		UserId: id.String(), DriverId: id.String(),
		StartPoint: &tripv1.Coordinates{Latitude: proto.Float64(0), Longitude: proto.Float64(0)},
		EndPoint:   &tripv1.Coordinates{Latitude: proto.Float64(59), Longitude: proto.Float64(30)},
		Price:      proto.Int64(0),
	}
}

func validPosition(id uuid.UUID, now time.Time) *tripv1.AddPositionRequest {
	return &tripv1.AddPositionRequest{TripId: id.String(), Coordinates: &tripv1.Coordinates{Latitude: proto.Float64(0), Longitude: proto.Float64(0)}, RecordedAt: timestamppb.New(now)}
}

func requireEqualMessage(t *testing.T, want, got proto.Message) {
	t.Helper()
	require.True(t, proto.Equal(want, got), "got %v, want %v", got, want)
}

func TestTripRPCs(t *testing.T) {
	id, userID, driverID, key := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC()
	req := validCreate(userID)
	req.DriverId = driverID.String()
	req.Price = proto.Int64(12345)
	req.IdempotencyKey = proto.String(key.String())
	input := model.CreateTripInput{
		UserID: userID, DriverID: driverID, IdempotencyKey: &key, Price: 12345,
		StartPoint: trip.Coordinates{}, EndPoint: trip.Coordinates{Latitude: 59, Longitude: 30},
	}
	active := trip.Trip{
		ID: id, UserID: userID, DriverID: driverID, StartPoint: input.StartPoint, EndPoint: input.EndPoint,
		Price: input.Price, Status: trip.StatusActive, StartedAt: now,
	}
	wantTrip := &tripv1.Trip{
		Id: id.String(), UserId: req.UserId, DriverId: req.DriverId, StartPoint: req.StartPoint, EndPoint: req.EndPoint,
		Price: req.GetPrice(), Status: tripv1.TripStatus_TRIP_STATUS_ACTIVE, StartedAt: timestamppb.New(now),
	}

	t.Run("CreateTrip converts route price and idempotency key", func(t *testing.T) {
		f := newFixture(t)
		f.create.EXPECT().Execute(gomock.Any(), input).Return(model.CreateTripResult{Trip: active}, nil)
		got, err := f.client.CreateTrip(t.Context(), req)
		require.NoError(t, err)
		requireEqualMessage(t, wantTrip, got)
	})
	t.Run("GetTrip includes the last reported position time", func(t *testing.T) {
		f := newFixture(t)
		last := now.Add(time.Minute)
		updated := active
		updated.LastPositionAt = &last
		f.get.EXPECT().Execute(gomock.Any(), id).Return(updated, nil)
		got, err := f.client.GetTrip(t.Context(), &tripv1.GetTripRequest{TripId: id.String()})
		require.NoError(t, err)
		want := proto.CloneOf(wantTrip)
		want.LastPositionAt = timestamppb.New(last)
		requireEqualMessage(t, want, got)
	})
	t.Run("FinishTrip returns completion time and status", func(t *testing.T) {
		f := newFixture(t)
		end := now.Add(time.Hour)
		finished := active
		finished.Status, finished.FinishedAt = trip.StatusCompleted, &end
		f.finish.EXPECT().Execute(gomock.Any(), id).Return(finished, nil)
		got, err := f.client.FinishTrip(t.Context(), &tripv1.FinishTripRequest{TripId: id.String()})
		require.NoError(t, err)
		require.Equal(t, tripv1.TripStatus_TRIP_STATUS_COMPLETED, got.GetStatus())
		require.Equal(t, end, got.GetFinishedAt().AsTime())
	})
}

func TestPositionRPCs(t *testing.T) {
	id := uuid.New()
	now := time.Now().UTC()
	position := trip.Position{ID: 17, TripID: id, Coordinates: trip.Coordinates{Latitude: 55, Longitude: 37}, RecordedAt: now}
	wantPosition := &tripv1.Position{
		Id: 17, TripId: id.String(), Coordinates: &tripv1.Coordinates{Latitude: proto.Float64(55), Longitude: proto.Float64(37)},
		RecordedAt: timestamppb.New(now),
	}

	t.Run("AddPosition returns saved coordinates", func(t *testing.T) {
		f := newFixture(t)
		f.save.EXPECT().Execute(gomock.Any(), id, trip.PositionInput{Coordinates: position.Coordinates, RecordedAt: now}).Return(position, nil)
		got, err := f.client.AddPosition(t.Context(), &tripv1.AddPositionRequest{
			TripId: id.String(), Coordinates: wantPosition.Coordinates, RecordedAt: wantPosition.RecordedAt,
		})
		require.NoError(t, err)
		requireEqualMessage(t, wantPosition, got)
	})
	t.Run("ListPositions returns stored points", func(t *testing.T) {
		f := newFixture(t)
		f.list.EXPECT().Execute(gomock.Any(), id).Return([]trip.Position{position}, nil)
		got, err := f.client.ListPositions(t.Context(), &tripv1.ListPositionsRequest{TripId: id.String()})
		require.NoError(t, err)
		require.Len(t, got.GetPositions(), 1)
		requireEqualMessage(t, wantPosition, got.GetPositions()[0])
	})
	t.Run("WatchTripPositions delivers the point before EOF", func(t *testing.T) {
		f := newFixture(t)
		f.watch.EXPECT().Watch(gomock.Any(), id, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ uuid.UUID, send func(trip.Position) error) error { return send(position) },
		)
		stream, err := f.client.WatchTripPositions(t.Context(), &tripv1.WatchTripPositionsRequest{TripId: id.String()})
		require.NoError(t, err)
		got, err := stream.Recv()
		require.NoError(t, err)
		requireEqualMessage(t, wantPosition, got)
		_, err = stream.Recv()
		require.ErrorIs(t, err, io.EOF)
	})
}

func TestTripRPCErrorMapping(t *testing.T) {
	id := uuid.New()
	setup := func(t *testing.T, cause error) *fixture {
		t.Helper()
		f := newFixture(t)
		f.create.EXPECT().Execute(gomock.Any(), gomock.Any()).Return(model.CreateTripResult{}, cause)
		f.get.EXPECT().Execute(gomock.Any(), id).Return(trip.Trip{}, cause)
		f.finish.EXPECT().Execute(gomock.Any(), id).Return(trip.Trip{}, cause)
		f.save.EXPECT().Execute(gomock.Any(), id, gomock.Any()).Return(trip.Position{}, cause)
		f.list.EXPECT().Execute(gomock.Any(), id).Return(nil, cause)
		f.watch.EXPECT().Watch(gomock.Any(), id, gomock.Any()).Return(cause)
		return f
	}
	tests := []struct {
		name string
		err  error
		want codes.Code
	}{
		{"invalid input", trip.NewValidationError("latitude", "out of range"), codes.InvalidArgument},
		{"driver already has an active trip", trip.ErrDriverBusy, codes.AlreadyExists},
		{"trip already completed", trip.ErrTripCompleted, codes.FailedPrecondition},
		{"trip not found", trip.ErrTripNotFound, codes.NotFound},
		{"storage query failed", errors.New("driver query failed"), codes.Internal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cause := fmt.Errorf("private storage detail: %w", tt.err)
			f := setup(t, cause)

			check := func(method string, err error) {
				t.Helper()
				s := status.Convert(err)
				require.Equal(t, tt.want, s.Code(), method)
				require.NotContains(t, s.Message(), "private storage detail", method)
				if tt.want == codes.Internal {
					require.NotContains(t, s.Message(), tt.err.Error(), method)
				}
			}
			ctx := t.Context()
			_, err := f.client.CreateTrip(ctx, validCreate(id))
			check("CreateTrip", err)
			_, err = f.client.GetTrip(ctx, &tripv1.GetTripRequest{TripId: id.String()})
			check("GetTrip", err)
			_, err = f.client.FinishTrip(ctx, &tripv1.FinishTripRequest{TripId: id.String()})
			check("FinishTrip", err)
			_, err = f.client.AddPosition(ctx, validPosition(id, time.Now()))
			check("AddPosition", err)
			_, err = f.client.ListPositions(ctx, &tripv1.ListPositionsRequest{TripId: id.String()})
			check("ListPositions", err)
			stream, err := f.client.WatchTripPositions(ctx, &tripv1.WatchTripPositionsRequest{TripId: id.String()})
			require.NoError(t, err)
			_, err = stream.Recv()
			check("WatchTripPositions", err)
		})
	}
}
