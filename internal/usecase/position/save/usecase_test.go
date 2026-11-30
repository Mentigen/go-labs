package save_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	"github.com/Mentigen/go-labs/internal/usecase/position/save"
)

var (
	at     = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	tripID = uuid.MustParse("11111111-1111-1111-1111-111111111111")
	point  = trip.Coordinates{Latitude: 20, Longitude: 30}
)

type fixture struct {
	repository *Mockrepository
	tx         *Mocktransactions
	pending    *MockpendingRequests
	metrics    *Mockmetrics
	usecase    *save.Usecase
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	ctrl := gomock.NewController(t)
	f := &fixture{
		repository: NewMockrepository(ctrl),
		tx:         NewMocktransactions(ctrl),
		pending:    NewMockpendingRequests(ctrl),
		metrics:    NewMockmetrics(ctrl),
	}
	f.usecase = save.New(f.repository, f.tx, f.pending, f.metrics, func() time.Time { return at })
	return f
}

func runTransaction(ctx context.Context, fn func(context.Context) error) error {
	return fn(ctx)
}

func TestExecute(t *testing.T) {
	input := trip.PositionInput{Coordinates: point, RecordedAt: at}
	position := trip.Position{TripID: tripID, Coordinates: point, RecordedAt: at}
	saved := position
	saved.ID = 42

	tests := []struct {
		name    string
		setup   func(*fixture)
		want    trip.Position
		wantErr error
	}{
		{
			name: "save point and cancel pending request",
			setup: func(f *fixture) {
				type txKey struct{}
				txCtx := context.WithValue(t.Context(), txKey{}, true)
				f.tx.EXPECT().Do(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, fn func(context.Context) error) error {
					return fn(txCtx)
				})
				f.repository.EXPECT().SavePosition(txCtx, position).Return(saved, nil)
				f.pending.EXPECT().Cancel(tripID)
				f.metrics.EXPECT().PositionSaved(gomock.Any())
			},
			want: saved,
		},
		{
			name: "trip not found",
			setup: func(f *fixture) {
				f.tx.EXPECT().Do(gomock.Any(), gomock.Any()).DoAndReturn(runTransaction)
				f.repository.EXPECT().SavePosition(gomock.Any(), position).Return(trip.Position{}, trip.ErrTripNotFound)
			},
			wantErr: trip.ErrTripNotFound,
		},
		{
			name: "trip already completed",
			setup: func(f *fixture) {
				f.tx.EXPECT().Do(gomock.Any(), gomock.Any()).DoAndReturn(runTransaction)
				f.repository.EXPECT().SavePosition(gomock.Any(), position).Return(trip.Position{}, trip.ErrTripCompleted)
			},
			wantErr: trip.ErrTripCompleted,
		},
		{
			name: "cannot insert point",
			setup: func(f *fixture) {
				f.tx.EXPECT().Do(gomock.Any(), gomock.Any()).DoAndReturn(runTransaction)
				f.repository.EXPECT().SavePosition(gomock.Any(), position).Return(trip.Position{}, assert.AnError)
			},
			wantErr: assert.AnError,
		},
		{
			name: "commit fails after insert",
			setup: func(f *fixture) {
				f.tx.EXPECT().Do(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, fn func(context.Context) error) error {
					if err := fn(ctx); err != nil {
						return err
					}
					return assert.AnError
				})
				f.repository.EXPECT().SavePosition(gomock.Any(), position).Return(saved, nil)
			},
			wantErr: assert.AnError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			tt.setup(f)

			got, err := f.usecase.Execute(t.Context(), tripID, input)
			require.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestExecuteRejectsFutureTimestamp(t *testing.T) {
	f := newFixture(t)
	input := trip.PositionInput{Coordinates: point, RecordedAt: at.Add(2 * time.Minute)}

	got, err := f.usecase.Execute(t.Context(), tripID, input)

	var validation *trip.ValidationError
	require.ErrorAs(t, err, &validation)
	assert.Equal(t, "recorded_at", validation.Field)
	assert.Equal(t, trip.Position{}, got)
}
