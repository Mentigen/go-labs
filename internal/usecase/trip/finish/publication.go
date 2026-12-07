package finish

import (
	"context"

	"github.com/google/uuid"

	"github.com/Mentigen/go-labs/internal/domain/trip"
)

type WithEvent struct {
	finish    func(context.Context, uuid.UUID) (trip.Trip, error)
	publisher completionPublisher
}

func WithPublication(finish func(context.Context, uuid.UUID) (trip.Trip, error), publisher completionPublisher) *WithEvent {
	return &WithEvent{finish: finish, publisher: publisher}
}

func (u *WithEvent) Execute(ctx context.Context, id uuid.UUID) (trip.Trip, error) {
	completed, err := u.finish(ctx, id)
	if err != nil {
		return trip.Trip{}, err
	}

	_ = u.publisher.PublishCompleted(context.WithoutCancel(ctx), completed)
	return completed, nil
}
