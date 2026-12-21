package create_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestCommandAlreadyProcessed(t *testing.T) {
	f := newFixture(t)
	f.expectTransaction()
	f.repository.EXPECT().ClaimCommand(gomock.Any(), key, tripID).Return(false, nil)
	created, err := f.usecase.ExecuteCommand(t.Context(), key, validInput())
	require.NoError(t, err)
	require.False(t, created)
}
