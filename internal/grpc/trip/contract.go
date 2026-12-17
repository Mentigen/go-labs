package triprpc

import (
	"context"

	"github.com/google/uuid"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	"github.com/Mentigen/go-labs/internal/model"
)

//go:generate go tool mockgen -source ${GOFILE} -destination ../mocks_test.go -package tripgrpc_test

type Creator interface {
	Execute(context.Context, model.CreateTripInput) (model.CreateTripResult, error)
}
type TripByID interface {
	Execute(context.Context, uuid.UUID) (trip.Trip, error)
}
type Saver interface {
	Execute(context.Context, uuid.UUID, trip.PositionInput) (trip.Position, error)
}
type Lister interface {
	Execute(context.Context, uuid.UUID) ([]trip.Position, error)
}
type Watcher interface {
	Watch(context.Context, uuid.UUID, func(trip.Position) error) error
}
