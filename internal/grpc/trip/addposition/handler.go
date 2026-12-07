package addposition

import (
	"context"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	tripv1 "github.com/Mentigen/go-labs/internal/generated/trip/v1"
	triprpc "github.com/Mentigen/go-labs/internal/grpc/trip"
	"github.com/Mentigen/go-labs/internal/grpc/trip/dto"
)

func Handle(ctx context.Context, r *tripv1.AddPositionRequest, u triprpc.Saver) (*tripv1.Position, error) {
	id, err := dto.ID("trip_id", r.GetTripId())
	if err != nil {
		return nil, err
	}

	coordinates, err := dto.Coordinates(r.GetCoordinates(), "coordinates")
	if err != nil {
		return nil, err
	}

	at, err := dto.InputTime(r.GetRecordedAt(), "recorded_at")
	if err != nil {
		return nil, err
	}

	saved, err := u.Execute(ctx, id, trip.PositionInput{Coordinates: coordinates, RecordedAt: at})
	if err != nil {
		return nil, err
	}

	return dto.FromPosition(saved), nil
}
