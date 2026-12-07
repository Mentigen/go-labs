package listpositions

import (
	"context"
	"time"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	tripv1 "github.com/Mentigen/go-labs/internal/generated/trip/v1"
	triprpc "github.com/Mentigen/go-labs/internal/grpc/trip"
	"github.com/Mentigen/go-labs/internal/grpc/trip/dto"
)

func Handle(ctx context.Context, r *tripv1.ListPositionsRequest, u triprpc.Lister) (*tripv1.ListPositionsResponse, error) {
	id, err := dto.ID("trip_id", r.GetTripId())
	if err != nil {
		return nil, err
	}

	from, to, err := bounds(r)
	if err != nil {
		return nil, err
	}

	positions, err := u.Execute(ctx, id)
	if err != nil {
		return nil, err
	}

	result := &tripv1.ListPositionsResponse{}
	for _, p := range positions {
		if r.GetFrom() != nil && p.RecordedAt.Before(from) || r.GetTo() != nil && p.RecordedAt.After(to) {
			continue
		}

		result.Positions = append(result.Positions, dto.FromPosition(p))
		if limit := int(r.GetLimit()); limit > 0 && len(result.Positions) == limit {
			break
		}
	}

	return result, nil
}

func bounds(r *tripv1.ListPositionsRequest) (from, to time.Time, err error) {
	if r.GetLimit() < 0 {
		return from, to, trip.NewValidationError("limit", "must not be negative")
	}

	if r.GetFrom() != nil {
		from, err = dto.InputTime(r.GetFrom(), "from")
		if err != nil {
			return from, to, err
		}
	}

	if r.GetTo() != nil {
		to, err = dto.InputTime(r.GetTo(), "to")
		if err != nil {
			return from, to, err
		}

		if r.GetFrom() != nil && from.After(to) {
			return from, to, trip.NewValidationError("to", "must be at or after from")
		}
	}

	return from, to, nil
}
