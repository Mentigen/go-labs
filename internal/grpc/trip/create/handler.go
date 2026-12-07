package create

import (
	"context"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	tripv1 "github.com/Mentigen/go-labs/internal/generated/trip/v1"
	triprpc "github.com/Mentigen/go-labs/internal/grpc/trip"
	"github.com/Mentigen/go-labs/internal/grpc/trip/dto"
	"github.com/Mentigen/go-labs/internal/model"
)

func Handle(ctx context.Context, r *tripv1.CreateTripRequest, u triprpc.Creator) (*tripv1.Trip, error) {
	input, err := toInput(r)
	if err != nil {
		return nil, err
	}

	result, err := u.Execute(ctx, input)
	if err != nil {
		return nil, err
	}

	return dto.FromTrip(result.Trip), nil
}

func toInput(r *tripv1.CreateTripRequest) (model.CreateTripInput, error) {
	var input model.CreateTripInput
	var err error
	if input.UserID, err = dto.ID("user_id", r.GetUserId()); err != nil {
		return input, err
	}

	if input.DriverID, err = dto.ID("driver_id", r.GetDriverId()); err != nil {
		return input, err
	}

	if input.StartPoint, err = dto.Coordinates(r.GetStartPoint(), "start_point"); err != nil {
		return input, err
	}

	if input.EndPoint, err = dto.Coordinates(r.GetEndPoint(), "end_point"); err != nil {
		return input, err
	}

	if r.Price == nil {
		return input, trip.NewValidationError("price", "required")
	}

	input.Price = r.GetPrice()
	if r.IdempotencyKey != nil {
		key, err := dto.ID("idempotency_key", r.GetIdempotencyKey())
		if err != nil {
			return input, err
		}

		input.IdempotencyKey = &key
	}

	return input, nil
}
