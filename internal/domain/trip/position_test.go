package trip_test

import (
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Mentigen/go-labs/internal/domain/trip"
)

func TestNewPosition(t *testing.T) {
	lower := trip.Coordinates{Latitude: -90, Longitude: -180}
	upper := trip.Coordinates{Latitude: 90, Longitude: 180}
	yesterday := now.Add(-24 * time.Hour)
	limit := now.Add(time.Minute)
	tests := []struct {
		name string
		id   uuid.UUID
		in   trip.PositionInput
		want trip.Position
	}{
		{
			name: "lower coordinate bounds",
			id:   tripID,
			in:   trip.PositionInput{Coordinates: lower, RecordedAt: now},
			want: trip.Position{TripID: tripID, Coordinates: lower, RecordedAt: now},
		},
		{
			name: "upper bounds and exactly one minute ahead",
			id:   tripID,
			in:   trip.PositionInput{Coordinates: upper, RecordedAt: limit},
			want: trip.Position{TripID: tripID, Coordinates: upper, RecordedAt: limit},
		},
		{
			name: "old point with a time zone offset",
			id:   tripID,
			in:   trip.PositionInput{RecordedAt: yesterday.In(time.FixedZone("UTC+3", 3*60*60))},
			want: trip.Position{TripID: tripID, RecordedAt: yesterday},
		},
		{
			name: "trip existence is checked by storage",
			id:   uuid.Nil,
			in:   trip.PositionInput{RecordedAt: now},
			want: trip.Position{RecordedAt: now},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := trip.NewPosition(tt.id, tt.in, now)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestNewPositionRejectsInvalidInput(t *testing.T) {
	const coordinatesField = "coordinates"
	tests := []struct {
		name      string
		point     trip.Coordinates
		at        time.Time
		wantField string
	}{
		{"latitude above 90", trip.Coordinates{Latitude: 90.01}, now, coordinatesField},
		{"longitude below -180", trip.Coordinates{Longitude: -180.01}, now, coordinatesField},
		{"NaN latitude", trip.Coordinates{Latitude: math.NaN()}, now, coordinatesField},
		{"infinite longitude", trip.Coordinates{Longitude: math.Inf(1)}, now, coordinatesField},
		{"missing timestamp", trip.Coordinates{}, time.Time{}, "recorded_at"},
		{"more than one minute ahead", trip.Coordinates{}, now.Add(time.Minute + time.Nanosecond), "recorded_at"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := trip.NewPosition(tripID, trip.PositionInput{Coordinates: tt.point, RecordedAt: tt.at}, now)

			var validation *trip.ValidationError
			require.ErrorAs(t, err, &validation)
			assert.Equal(t, tt.wantField, validation.Field)
			assert.Equal(t, trip.Position{}, got)
		})
	}
}
