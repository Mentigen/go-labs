package finish_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	"github.com/Mentigen/go-labs/internal/usecase/trip/finish"
)

func TestCommittedTripSurvivesPublishFailure(t *testing.T) {
	ctx, disconnect := context.WithCancel(t.Context())
	defer disconnect()

	completed := trip.Trip{ID: tripID, Status: trip.StatusCompleted, FinishedAt: &now}
	publisher := NewMockcompletionPublisher(gomock.NewController(t))
	liveContext := gomock.Cond(func(ctx context.Context) bool { return ctx.Err() == nil })
	publisher.EXPECT().PublishCompleted(liveContext, completed).Return(errors.New("broker unavailable"))
	uc := finish.WithPublication(func(_ context.Context, id uuid.UUID) (trip.Trip, error) {
		require.Equal(t, tripID, id)
		disconnect()
		return completed, nil
	}, publisher)

	got, err := uc.Execute(ctx, tripID)
	require.NoError(t, err)
	require.Equal(t, completed, got)
}

func TestRejectedFinishSkipsPublication(t *testing.T) {
	publisher := NewMockcompletionPublisher(gomock.NewController(t))
	uc := finish.WithPublication(func(context.Context, uuid.UUID) (trip.Trip, error) {
		return trip.Trip{}, trip.ErrTripCompleted
	}, publisher)

	_, err := uc.Execute(t.Context(), tripID)
	require.ErrorIs(t, err, trip.ErrTripCompleted)
}
