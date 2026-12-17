package tripcommands

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	"github.com/Mentigen/go-labs/internal/model"
)

//go:generate go tool mockgen -source ${GOFILE} -destination mocks_test.go -package ${GOPACKAGE}

type Creator interface {
	ExecuteCommand(context.Context, uuid.UUID, model.CreateTripInput) (bool, error)
}

type coordinates struct {
	Latitude  *float64 `json:"latitude"`
	Longitude *float64 `json:"longitude"`
}

func (c coordinates) point(field string) (trip.Coordinates, error) {
	if c.Latitude == nil || c.Longitude == nil {
		return trip.Coordinates{}, trip.NewValidationError(field, "latitude and longitude are required")
	}

	return trip.Coordinates{Latitude: *c.Latitude, Longitude: *c.Longitude}, nil
}

type command struct {
	CommandID  uuid.UUID   `json:"command_id"`
	UserID     uuid.UUID   `json:"user_id"`
	DriverID   uuid.UUID   `json:"driver_id"`
	Price      *int64      `json:"price"`
	StartPoint coordinates `json:"start_point"`
	EndPoint   coordinates `json:"end_point"`
	IssuedAt   time.Time   `json:"issued_at"`
}

func Handle(ctx context.Context, value []byte, creator Creator) (bool, error) {
	var cmd command
	if err := json.Unmarshal(value, &cmd); err != nil {
		return false, fmt.Errorf("decode command: %w", err)
	}

	if cmd.CommandID == uuid.Nil {
		return false, trip.NewValidationError("command_id", "required")
	}

	if cmd.IssuedAt.IsZero() {
		return false, trip.NewValidationError("issued_at", "required")
	}

	if _, offset := cmd.IssuedAt.Zone(); offset != 0 {
		return false, trip.NewValidationError("issued_at", "must be UTC")
	}

	if cmd.Price == nil {
		return false, trip.NewValidationError("price", "required")
	}

	start, err := cmd.StartPoint.point("start_point")
	if err != nil {
		return false, err
	}

	end, err := cmd.EndPoint.point("end_point")
	if err != nil {
		return false, err
	}

	return creator.ExecuteCommand(ctx, cmd.CommandID, model.CreateTripInput{UserID: cmd.UserID, DriverID: cmd.DriverID, Price: *cmd.Price, StartPoint: start, EndPoint: end})
}
