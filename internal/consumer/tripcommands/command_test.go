package tripcommands

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	"github.com/Mentigen/go-labs/internal/model"
)

const commandPrefix = `{
	"command_id":"3a7c1e55-2f90-4b6d-9a11-6d4e0f2b8c73",
	"user_id":"5cb72c04-7650-45c9-a79b-bcdba0631e0c",
	"driver_id":"8860b315-ec86-42eb-a17c-7c163d721ff5",
	"issued_at":"2026-08-24T12:00:00Z",`

const zeroFareCommand = commandPrefix + `
	"start_point":{"latitude":0,"longitude":0},
	"end_point":{"latitude":0,"longitude":0},
	"price":0,
	"future":true
}`

func TestHandleValidCommand(t *testing.T) {
	commandID := uuid.MustParse("3a7c1e55-2f90-4b6d-9a11-6d4e0f2b8c73")
	userID := uuid.MustParse("5cb72c04-7650-45c9-a79b-bcdba0631e0c")
	driverID := uuid.MustParse("8860b315-ec86-42eb-a17c-7c163d721ff5")
	tests := []struct {
		name        string
		payload     string
		input       model.CreateTripInput
		wantCreated bool
	}{
		{
			name:    "duplicate accepts zero coordinates, zero price and extra fields",
			payload: zeroFareCommand,
			input:   model.CreateTripInput{UserID: userID, DriverID: driverID},
		},
		{
			name: "new command passes price and both points to usecase",
			payload: commandPrefix + `
				"start_point":{"latitude":59.94,"longitude":30.31},
				"end_point":{"latitude":-33.86,"longitude":151.21},
				"price":1450
			}`,
			input: model.CreateTripInput{
				UserID:     userID,
				DriverID:   driverID,
				StartPoint: trip.Coordinates{Latitude: 59.94, Longitude: 30.31},
				EndPoint:   trip.Coordinates{Latitude: -33.86, Longitude: 151.21},
				Price:      1450,
			},
			wantCreated: true,
		},
	}
	setup := func(t *testing.T, input model.CreateTripInput, created bool) *MockCreator {
		t.Helper()
		creator := NewMockCreator(gomock.NewController(t))
		creator.EXPECT().ExecuteCommand(gomock.Any(), commandID, input).Return(created, nil)
		return creator
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			creator := setup(t, tt.input, tt.wantCreated)

			created, err := Handle(t.Context(), []byte(tt.payload), creator)

			require.NoError(t, err)
			require.Equal(t, tt.wantCreated, created)
		})
	}
}

func TestRejectInvalidCommandBeforeUsecase(t *testing.T) {
	const decodeError = "decode command"
	tests := []struct {
		name, payload, wantError string
	}{
		{"truncated JSON", "{", decodeError},
		{"second JSON object", zeroFareCommand + "{}", decodeError},
		{"missing price", strings.Replace(zeroFareCommand, `"price":0,`, "", 1), "price"},
		{"missing start latitude", strings.Replace(zeroFareCommand, `"latitude":0,`, "", 1), "start_point"},
		{"nil command ID", strings.Replace(zeroFareCommand, "3a7c1e55-2f90-4b6d-9a11-6d4e0f2b8c73", uuid.Nil.String(), 1), "command_id"},
		{"invalid timestamp", strings.Replace(zeroFareCommand, "12:00:00Z", "bad", 1), decodeError},
		{"positive UTC offset", strings.Replace(zeroFareCommand, "12:00:00Z", "15:00:00+03:00", 1), "issued_at"},
		{"negative UTC offset", strings.Replace(zeroFareCommand, "12:00:00Z", "07:00:00-05:00", 1), "issued_at"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			creator := NewMockCreator(gomock.NewController(t))
			_, err := Handle(t.Context(), []byte(tt.payload), creator)
			require.ErrorContains(t, err, tt.wantError)
		})
	}
}
