package get_test

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	tripdomain "github.com/Mentigen/go-labs/internal/domain/trip"
	"github.com/Mentigen/go-labs/internal/generated"
	"github.com/Mentigen/go-labs/internal/http/trip/get"
)

var tripID = uuid.MustParse("11111111-1111-1111-1111-111111111111")

func TestHandle(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	stored := tripdomain.Trip{ID: tripID, Status: tripdomain.StatusActive, Price: 700, LastPositionAt: &at}
	storageErr := errors.New("pq: password authentication failed for user tripgo_database_user")
	tests := []struct {
		name     string
		setup    func(*Mockusecase)
		status   int
		want     generated.Trip
		wantCode string
	}{
		{
			name: "trip with latest position",
			setup: func(usecase *Mockusecase) {
				usecase.EXPECT().Execute(gomock.Any(), tripID).Return(stored, nil)
			},
			status: http.StatusOK,
			want:   generated.Trip{Id: tripID, Status: generated.Active, Price: 700, LastPositionAt: &at},
		},
		{
			name: "missing trip",
			setup: func(usecase *Mockusecase) {
				usecase.EXPECT().Execute(gomock.Any(), tripID).Return(tripdomain.Trip{}, tripdomain.ErrTripNotFound)
			},
			status:   http.StatusNotFound,
			wantCode: "trip_not_found",
		},
		{
			name: "storage error hides database details",
			setup: func(usecase *Mockusecase) {
				usecase.EXPECT().Execute(gomock.Any(), tripID).Return(tripdomain.Trip{}, storageErr)
			},
			status:   http.StatusInternalServerError,
			wantCode: "internal_error",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			usecase := NewMockusecase(gomock.NewController(t))
			tt.setup(usecase)
			handler := get.New(usecase, slog.New(slog.DiscardHandler))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/trips/"+tripID.String(), nil)
			rec := httptest.NewRecorder()
			handler.Handle(rec, req, tripID)
			require.Equal(t, tt.status, rec.Code)
			if tt.wantCode != "" {
				var problem generated.Problem
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
				assert.Equal(t, tt.wantCode, problem.Code)
				assert.NotContains(t, rec.Body.String(), "password")
				assert.NotContains(t, rec.Body.String(), "tripgo_database_user")
				return
			}
			var got generated.Trip
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			assert.Equal(t, tt.want, got)
		})
	}
}
