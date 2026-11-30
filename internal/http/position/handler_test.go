package position_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/mock/gomock"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	"github.com/Mentigen/go-labs/internal/generated"
	httpserver "github.com/Mentigen/go-labs/internal/http"
	"github.com/Mentigen/go-labs/internal/http/position"
)

var tripID = uuid.MustParse("11111111-1111-1111-1111-111111111111")

const validBody = `{"coordinates":{"latitude":37.3,"longitude":-120.4},"recorded_at":"2026-11-01T12:00:00Z"}`

var positionPath = "/api/v1/trips/" + tripID.String() + "/positions"

func router(t *testing.T) (http.Handler, *Mocksaver, *Mocklister) {
	t.Helper()
	ctrl := gomock.NewController(t)
	save, list := NewMocksaver(ctrl), NewMocklister(ctrl)
	logger := slog.New(slog.DiscardHandler)
	handler, err := httpserver.NewRouter(httpserver.Options{
		Handlers:       httpserver.Handlers{Positions: position.New(save, list, logger)},
		Logger:         logger,
		TracerProvider: tracenoop.NewTracerProvider(),
		MeterProvider:  metricnoop.NewMeterProvider(),
		Propagator:     propagation.TraceContext{},
	})
	require.NoError(t, err)
	return handler, save, list
}

func post(ctx context.Context, handler http.Handler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, positionPath, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func assertProblem(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	require.Equal(t, status, rec.Code)
	assert.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"))
	var problem generated.Problem
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
	assert.Equal(t, code, problem.Code)
}

func TestSavePosition(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	point := trip.Coordinates{Latitude: 37.3, Longitude: -120.4}
	input := trip.PositionInput{Coordinates: point, RecordedAt: at}
	saved := trip.Position{ID: 42, TripID: tripID, Coordinates: point, RecordedAt: at}
	tests := []struct {
		name     string
		setup    func(*Mocksaver)
		status   int
		want     generated.TripPosition
		wantCode string
	}{
		{
			name: "position saved",
			setup: func(save *Mocksaver) {
				save.EXPECT().Execute(gomock.Any(), tripID, input).Return(saved, nil)
			},
			status: http.StatusCreated,
			want: generated.TripPosition{
				Id: 42, TripId: tripID, RecordedAt: at,
				Coordinates: generated.Coordinates{Latitude: 37.3, Longitude: -120.4},
			},
		},
		{
			name: "missing trip",
			setup: func(save *Mocksaver) {
				save.EXPECT().Execute(gomock.Any(), tripID, input).Return(trip.Position{}, trip.ErrTripNotFound)
			},
			status:   http.StatusNotFound,
			wantCode: "trip_not_found",
		},
		{
			name: "completed trip",
			setup: func(save *Mocksaver) {
				save.EXPECT().Execute(gomock.Any(), tripID, input).Return(trip.Position{}, trip.ErrTripCompleted)
			},
			status:   http.StatusConflict,
			wantCode: "trip_completed",
		},
		{
			name: "future position",
			setup: func(save *Mocksaver) {
				err := trip.NewValidationError("recorded_at", "future")
				save.EXPECT().Execute(gomock.Any(), tripID, input).Return(trip.Position{}, err)
			},
			status:   http.StatusBadRequest,
			wantCode: "invalid_request",
		},
		{
			name: "storage failure",
			setup: func(save *Mocksaver) {
				save.EXPECT().Execute(gomock.Any(), tripID, input).Return(trip.Position{}, assert.AnError)
			},
			status:   http.StatusInternalServerError,
			wantCode: "internal_error",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, save, _ := router(t)
			tt.setup(save)
			rec := post(t.Context(), h, validBody)
			if tt.wantCode != "" {
				assertProblem(t, rec, tt.status, tt.wantCode)
				return
			}
			require.Equal(t, tt.status, rec.Code)
			var body generated.TripPosition
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			assert.Equal(t, tt.want, body)
		})
	}
}

func TestSavePositionRejectsInvalidBody(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
	}{
		{name: "two objects", body: validBody + " {}"},
		{name: "null body", body: `null`},
		{name: "missing fields", body: `{}`},
		{name: "null coordinates", body: `{"coordinates":null,"recorded_at":"2026-11-01T12:00:00Z"}`},
		{name: "empty coordinates", body: `{"coordinates":{},"recorded_at":"2026-11-01T12:00:00Z"}`},
		{name: "null latitude", body: `{"coordinates":{"latitude":null,"longitude":0},"recorded_at":"2026-11-01T12:00:00Z"}`},
		{name: "null time", body: `{"coordinates":{"latitude":0,"longitude":0},"recorded_at":null}`},
		{name: "invalid time", body: `{"coordinates":{"latitude":0,"longitude":0},"recorded_at":"invalid"}`},
		{name: "latitude out of range", body: `{"coordinates":{"latitude":91,"longitude":0},"recorded_at":"2026-11-01T12:00:00Z"}`},
		{name: "unknown field", body: `{"coordinates":{"latitude":0,"longitude":0},"recorded_at":"2026-11-01T12:00:00Z","extra":1}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, _, _ := router(t)
			rec := post(t.Context(), h, tt.body)
			assertProblem(t, rec, http.StatusBadRequest, "invalid_request")
		})
	}
}

func TestListPositions(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	later := at.Add(time.Minute)
	tests := []struct {
		name     string
		setup    func(*Mocklister)
		status   int
		want     []generated.TripPosition
		wantCode string
	}{
		{
			name: "empty route",
			setup: func(list *Mocklister) {
				list.EXPECT().Execute(gomock.Any(), tripID).Return(nil, nil)
			},
			status: http.StatusOK,
			want:   []generated.TripPosition{},
		},
		{
			name: "ordered route",
			setup: func(list *Mocklister) {
				points := []trip.Position{
					{ID: 3, TripID: tripID, RecordedAt: at, Coordinates: trip.Coordinates{Latitude: 37.3, Longitude: -120.4}},
					{ID: 2, TripID: tripID, RecordedAt: later, Coordinates: trip.Coordinates{Latitude: 37.5, Longitude: -120.6}},
				}
				list.EXPECT().Execute(gomock.Any(), tripID).Return(points, nil)
			},
			status: http.StatusOK,
			want: []generated.TripPosition{
				{Id: 3, TripId: tripID, RecordedAt: at, Coordinates: generated.Coordinates{Latitude: 37.3, Longitude: -120.4}},
				{Id: 2, TripId: tripID, RecordedAt: later, Coordinates: generated.Coordinates{Latitude: 37.5, Longitude: -120.6}},
			},
		},
		{
			name: "missing trip",
			setup: func(list *Mocklister) {
				list.EXPECT().Execute(gomock.Any(), tripID).Return(nil, trip.ErrTripNotFound)
			},
			status:   http.StatusNotFound,
			wantCode: "trip_not_found",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, _, list := router(t)
			tt.setup(list)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, positionPath, nil))
			if tt.wantCode != "" {
				assertProblem(t, rec, tt.status, tt.wantCode)
				return
			}
			require.Equal(t, tt.status, rec.Code)
			var body generated.TripPositionsResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			assert.Equal(t, tt.want, body.Positions)
		})
	}
}
