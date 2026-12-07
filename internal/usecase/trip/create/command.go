package create

import (
	"context"

	"github.com/google/uuid"

	tripdomain "github.com/Mentigen/go-labs/internal/domain/trip"
	"github.com/Mentigen/go-labs/internal/model"
)

func (u *Usecase) ExecuteCommand(ctx context.Context, commandID uuid.UUID, input model.CreateTripInput) (bool, error) {
	trip, err := tripdomain.New(u.newID(), u.now().UTC(), tripParams(input))
	if err != nil {
		return false, err
	}

	var inserted bool
	err = u.txManager.Do(ctx, func(ctx context.Context) error {
		claimed, err := u.repository.ClaimCommand(ctx, commandID, trip.ID)
		if err != nil || !claimed {
			return err
		}

		inserted = true
		return u.insert(ctx, trip)
	})
	if err != nil {
		return false, err
	}

	if inserted {
		u.created(ctx, trip)
	}

	return inserted, nil
}
