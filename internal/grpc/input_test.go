package tripgrpc_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	tripv1 "github.com/Mentigen/go-labs/internal/generated/trip/v1"
	"github.com/Mentigen/go-labs/internal/usecase/position/watch"
)

const invalidID = "invalid-uuid"

func TestCreateTripRejectsMalformedInput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*tripv1.CreateTripRequest)
	}{
		{"invalid user ID", func(r *tripv1.CreateTripRequest) { r.UserId = invalidID }},
		{"invalid driver ID", func(r *tripv1.CreateTripRequest) { r.DriverId = invalidID }},
		{"missing price", func(r *tripv1.CreateTripRequest) { r.Price = nil }},
		{"missing start point", func(r *tripv1.CreateTripRequest) { r.StartPoint = nil }},
		{"missing end longitude", func(r *tripv1.CreateTripRequest) { r.EndPoint.Longitude = nil }},
		{"missing start latitude", func(r *tripv1.CreateTripRequest) { r.StartPoint.Latitude = nil }},
		{"empty idempotency key", func(r *tripv1.CreateTripRequest) { r.IdempotencyKey = proto.String("") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			req := validCreate(uuid.New())
			tc.change(req)
			_, err := f.client.CreateTrip(t.Context(), req)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}

func TestAddPositionRejectsInvalidTimestamps(t *testing.T) {
	id := uuid.New()
	for _, tc := range []struct {
		name string
		ts   *timestamppb.Timestamp
	}{
		{"missing timestamp", nil},
		{"negative nanoseconds", &timestamppb.Timestamp{Nanos: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			req := &tripv1.AddPositionRequest{
				TripId: id.String(), Coordinates: &tripv1.Coordinates{
					Latitude: proto.Float64(0), Longitude: proto.Float64(0),
				},
				RecordedAt: tc.ts,
			}
			_, err := f.client.AddPosition(t.Context(), req)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}

func TestAddPositionPassesZeroTimeToUsecase(t *testing.T) {
	f := newFixture(t)
	id := uuid.New()
	f.save.EXPECT().Execute(gomock.Any(), id, trip.PositionInput{}).
		Return(trip.Position{}, trip.NewValidationError("recorded_at", "required"))
	_, err := f.client.AddPosition(t.Context(), validPosition(id, time.Time{}))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestListPositionsRejectsInvalidBounds(t *testing.T) {
	id := uuid.New().String()
	for _, tc := range []struct {
		name string
		req  *tripv1.ListPositionsRequest
	}{
		{"invalid trip ID", &tripv1.ListPositionsRequest{TripId: invalidID}},
		{"negative limit", &tripv1.ListPositionsRequest{TripId: id, Limit: -1}},
		{"invalid from", &tripv1.ListPositionsRequest{TripId: id, From: &timestamppb.Timestamp{Nanos: -1}}},
		{"invalid to", &tripv1.ListPositionsRequest{TripId: id, To: &timestamppb.Timestamp{Nanos: -1}}},
		{"reversed interval", &tripv1.ListPositionsRequest{TripId: id, From: &timestamppb.Timestamp{Seconds: 10}, To: &timestamppb.Timestamp{Seconds: 9}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			_, err := f.client.ListPositions(t.Context(), tc.req)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}

func TestListPositionsAppliesInclusiveBoundsBeforeLimit(t *testing.T) {
	id := uuid.New()
	now := time.Now().UTC()
	positions := []trip.Position{
		{ID: 1, RecordedAt: now.Add(-time.Second)},
		{ID: 2, RecordedAt: now},
		{ID: 3, RecordedAt: now.Add(time.Second)},
		{ID: 4, RecordedAt: now.Add(2 * time.Second)},
	}
	setup := func(t *testing.T) *fixture {
		t.Helper()
		f := newFixture(t)
		f.list.EXPECT().Execute(gomock.Any(), id).Return(positions, nil)
		return f
	}

	for _, tc := range []struct {
		name  string
		limit int32
		want  []int64
	}{
		{"both endpoints included", 0, []int64{2, 3}},
		{"limit counts matching points", 1, []int64{2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			got, err := f.client.ListPositions(t.Context(), &tripv1.ListPositionsRequest{
				TripId: id.String(), From: timestamppb.New(now), To: timestamppb.New(now.Add(time.Second)), Limit: tc.limit,
			})
			require.NoError(t, err)
			ids := make([]int64, 0, len(got.GetPositions()))
			for _, position := range got.GetPositions() {
				ids = append(ids, position.GetId())
			}

			require.Equal(t, tc.want, ids)
		})
	}
}

func TestWatchSubscriberFailures(t *testing.T) {
	id := uuid.New()
	setup := func(t *testing.T, cause error) *fixture {
		t.Helper()
		f := newFixture(t)
		f.watch.EXPECT().Watch(gomock.Any(), id, gomock.Any()).Return(cause)
		return f
	}
	for _, tt := range []struct {
		name string
		err  error
		want codes.Code
	}{
		{"subscriber queue is full", watch.ErrSlowSubscriber, codes.ResourceExhausted},
		{"watch service is closed", watch.ErrClosed, codes.Unavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := setup(t, tt.err)
			stream, err := f.client.WatchTripPositions(t.Context(), &tripv1.WatchTripPositionsRequest{TripId: id.String()})
			require.NoError(t, err)
			_, err = stream.Recv()
			require.Equal(t, tt.want, status.Code(err))
		})
	}
}

func TestZeroDomainTimes(t *testing.T) {
	f := newFixture(t)
	id := uuid.New()
	zero := time.Time{}
	f.get.EXPECT().Execute(gomock.Any(), id).Return(trip.Trip{FinishedAt: &zero}, nil)
	got, err := f.client.GetTrip(t.Context(), &tripv1.GetTripRequest{TripId: id.String()})
	require.NoError(t, err)
	require.Nil(t, got.GetStartedAt())
	require.Nil(t, got.GetFinishedAt())
	require.Nil(t, got.GetLastPositionAt())
	require.Equal(t, tripv1.TripStatus_TRIP_STATUS_UNSPECIFIED, got.GetStatus())
}
