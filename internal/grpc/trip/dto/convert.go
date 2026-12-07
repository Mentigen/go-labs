package dto

import (
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	tripv1 "github.com/Mentigen/go-labs/internal/generated/trip/v1"
)

func ID(field, raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, trip.NewValidationError(field, "must be a UUID")
	}

	return id, nil
}

func Coordinates(p *tripv1.Coordinates, field string) (trip.Coordinates, error) {
	if p == nil || p.Latitude == nil || p.Longitude == nil {
		return trip.Coordinates{}, trip.NewValidationError(field, "latitude and longitude are required")
	}

	return trip.Coordinates{Latitude: p.GetLatitude(), Longitude: p.GetLongitude()}, nil
}

func InputTime(ts *timestamppb.Timestamp, field string) (time.Time, error) {
	if err := ts.CheckValid(); err != nil {
		return time.Time{}, trip.NewValidationError(field, "must be a valid timestamp")
	}

	return ts.AsTime(), nil
}

func FromTrip(t trip.Trip) *tripv1.Trip {
	status := tripv1.TripStatus_TRIP_STATUS_UNSPECIFIED
	switch t.Status {
	case trip.StatusActive:
		status = tripv1.TripStatus_TRIP_STATUS_ACTIVE
	case trip.StatusCompleted:
		status = tripv1.TripStatus_TRIP_STATUS_COMPLETED
	}

	return &tripv1.Trip{
		Id: t.ID.String(), UserId: t.UserID.String(), DriverId: t.DriverID.String(),
		StartPoint: fromCoordinates(t.StartPoint),
		EndPoint:   fromCoordinates(t.EndPoint),
		Price:      t.Price, Status: status,
		StartedAt:      timestamp(&t.StartedAt),
		FinishedAt:     timestamp(t.FinishedAt),
		LastPositionAt: timestamp(t.LastPositionAt),
	}
}

func FromPosition(p trip.Position) *tripv1.Position {
	return &tripv1.Position{Id: p.ID, TripId: p.TripID.String(), Coordinates: fromCoordinates(p.Coordinates), RecordedAt: timestamp(&p.RecordedAt)}
}

func timestamp(t *time.Time) *timestamppb.Timestamp {
	if t == nil || t.IsZero() {
		return nil
	}

	return timestamppb.New(*t)
}

func fromCoordinates(p trip.Coordinates) *tripv1.Coordinates {
	return &tripv1.Coordinates{Latitude: proto.Float64(p.Latitude), Longitude: proto.Float64(p.Longitude)}
}
