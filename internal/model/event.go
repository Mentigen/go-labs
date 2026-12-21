package model

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/Mentigen/go-labs/internal/domain/trip"
)

type Event struct {
	ID, TripID uuid.UUID
	Type       string
	Payload    []byte
	Attempts   int
}

const completedType = "trip.completed"

type completedEvent struct {
	EventID    uuid.UUID `json:"event_id"`
	EventType  string    `json:"event_type"`
	TripID     uuid.UUID `json:"trip_id"`
	UserID     uuid.UUID `json:"user_id"`
	DriverID   uuid.UUID `json:"driver_id"`
	Price      int64     `json:"price"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	OccurredAt time.Time `json:"occurred_at"`
}

func NewCompletedEvent(t trip.Trip) (Event, error) {
	if t.FinishedAt == nil {
		return Event{}, errors.New("completed trip must have a finish time")
	}

	id := uuid.New()
	payload, err := json.Marshal(completedEvent{
		EventID:    id,
		EventType:  completedType,
		TripID:     t.ID,
		UserID:     t.UserID,
		DriverID:   t.DriverID,
		Price:      t.Price,
		StartedAt:  t.StartedAt.UTC(),
		FinishedAt: t.FinishedAt.UTC(),
		OccurredAt: time.Now().UTC(),
	})
	if err != nil {
		return Event{}, err
	}
	return Event{ID: id, TripID: t.ID, Type: completedType, Payload: payload}, nil
}
