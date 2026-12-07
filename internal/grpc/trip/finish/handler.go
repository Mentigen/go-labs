package finish

import (
	"context"

	tripv1 "github.com/Mentigen/go-labs/internal/generated/trip/v1"
	triprpc "github.com/Mentigen/go-labs/internal/grpc/trip"
	"github.com/Mentigen/go-labs/internal/grpc/trip/dto"
)

func Handle(ctx context.Context, r *tripv1.FinishTripRequest, u triprpc.TripByID) (*tripv1.Trip, error) {
	id, err := dto.ID("trip_id", r.GetTripId())
	if err != nil {
		return nil, err
	}

	found, err := u.Execute(ctx, id)
	if err != nil {
		return nil, err
	}

	return dto.FromTrip(found), nil
}
