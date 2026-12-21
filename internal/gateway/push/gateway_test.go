package push_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/Mentigen/go-labs/internal/config"
	"github.com/Mentigen/go-labs/internal/gateway/push"
	pushapi "github.com/Mentigen/go-labs/internal/generated/push"
	"github.com/Mentigen/go-labs/internal/infra/retry"
)

func TestRequestPosition(t *testing.T) {
	t.Parallel()
	requestID, driverID, tripID := uuid.New(), uuid.New(), uuid.New()
	spanContext := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}, TraceFlags: trace.FlagsSampled,
	})
	gateway := newGateway(t, time.Second, requestID, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/push", r.URL.Path)
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		parent := propagation.TraceContext{}.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		assert.Equal(t, spanContext.TraceID(), trace.SpanContextFromContext(parent).TraceID())

		var body pushapi.PushRequest
		if assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
			assert.Equal(t, pushapi.PushRequest{
				RequestId: requestID.String(), RecipientId: driverID,
				Kind: pushapi.REQUESTPOSITION, Data: &map[string]string{"trip_id": tripID.String()},
			}, body)
		}
		w.WriteHeader(http.StatusAccepted)
	})

	ctx := trace.ContextWithSpanContext(t.Context(), spanContext)
	require.NoError(t, gateway.RequestPosition(ctx, tripID, driverID))
}

func TestRequestPositionHTTPErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		status  int
		headers map[string]string
	}{
		{name: "invalid command", status: http.StatusBadRequest},
		{name: "rate limited", status: http.StatusTooManyRequests},
		{name: "unavailable", status: http.StatusServiceUnavailable},
		{name: "redirect", status: http.StatusFound, headers: map[string]string{"Location": "/redirected"}},
		{name: "unavailable with truncated body", status: http.StatusServiceUnavailable, headers: map[string]string{"Content-Length": "100"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gateway := newGateway(t, time.Second, uuid.New(), func(w http.ResponseWriter, _ *http.Request) {
				for name, value := range tt.headers {
					w.Header().Set(name, value)
				}
				w.WriteHeader(tt.status)
			})

			err := gateway.RequestPosition(t.Context(), uuid.New(), uuid.New())
			var statusErr *push.HTTPError
			require.ErrorAs(t, err, &statusErr)
			assert.Equal(t, tt.status, statusErr.Status)
		})
	}
}

func TestRequestPositionTimeout(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	defer close(release)
	gateway := newGateway(t, 50*time.Millisecond, uuid.New(), func(http.ResponseWriter, *http.Request) {
		<-release
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := gateway.RequestPosition(ctx, uuid.New(), uuid.New())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, ctx.Err())
	var statusErr *push.HTTPError
	assert.NotErrorAs(t, err, &statusErr)
}

func newGateway(t *testing.T, timeout time.Duration, requestID uuid.UUID, handler http.HandlerFunc) *push.Gateway {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	gateway, err := push.New(server.URL, singleAttempt(t), timeout, noop.NewTracerProvider(), propagation.TraceContext{}, func() uuid.UUID { return requestID })
	require.NoError(t, err)
	t.Cleanup(gateway.Close)
	return gateway
}

func singleAttempt(t *testing.T) *push.Guard {
	t.Helper()
	g, err := push.NewGuard(config.PushLimits{RPS: 10, Burst: 10, Failures: 5}, retry.Policy{Config: retry.Config{MaxAttempts: 1}}, metricnoop.NewMeterProvider())
	require.NoError(t, err)
	return g
}
