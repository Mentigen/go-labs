package list_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	"github.com/Mentigen/go-labs/internal/usecase/position/list"
)

func TestExecute(t *testing.T) {
	id := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	first := trip.Position{ID: 7, TripID: id}
	second := trip.Position{ID: 2, TripID: id}
	tests := []struct {
		name    string
		setup   func(*Mockrepository)
		want    []trip.Position
		wantErr error
	}{
		{
			name: "trip has no points",
			setup: func(repo *Mockrepository) {
				repo.EXPECT().ListPositions(gomock.Any(), id).Return([]trip.Position{}, nil)
			},
			want: []trip.Position{},
		},
		{
			name: "return points in route order",
			setup: func(repo *Mockrepository) {
				repo.EXPECT().ListPositions(gomock.Any(), id).Return([]trip.Position{first, second}, nil)
			},
			want: []trip.Position{first, second},
		},
		{
			name: "trip not found",
			setup: func(repo *Mockrepository) {
				repo.EXPECT().ListPositions(gomock.Any(), id).Return(nil, trip.ErrTripNotFound)
			},
			wantErr: trip.ErrTripNotFound,
		},
		{
			name: "cannot read positions",
			setup: func(repo *Mockrepository) {
				repo.EXPECT().ListPositions(gomock.Any(), id).Return(nil, assert.AnError)
			},
			wantErr: assert.AnError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := NewMockrepository(gomock.NewController(t))
			tt.setup(repo)

			got, err := list.New(repo).Execute(t.Context(), id)
			require.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, tt.want, got)
		})
	}
}
