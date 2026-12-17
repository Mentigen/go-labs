package telemetry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/Mentigen/go-labs/internal/infra/telemetry"
)

func TestLoggerTraceFields(t *testing.T) {
	ctx, span := sdktrace.NewTracerProvider().Tracer("test").Start(t.Context(), "operation")
	defer span.End()
	tests := []struct {
		name            string
		ctx             context.Context
		traceID, spanID string
	}{
		{name: "outside span", ctx: t.Context()},
		{
			name: "inside span", ctx: ctx,
			traceID: span.SpanContext().TraceID().String(),
			spanID:  span.SpanContext().SpanID().String(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buffer bytes.Buffer
			logger := telemetry.NewLogger(&buffer, slog.LevelInfo, "trip-service")

			logger.With("component", "test").InfoContext(tt.ctx, "trip completed")

			var record map[string]any
			require.NoError(t, json.Unmarshal(buffer.Bytes(), &record))
			assert.Equal(t, tt.traceID, record["trace_id"])
			assert.Equal(t, tt.spanID, record["span_id"])
			assert.Equal(t, "trip-service", record["service"])
			assert.Equal(t, "test", record["component"])
			assert.Equal(t, "INFO", record["level"])
			assert.Equal(t, "trip completed", record["msg"])
			assert.Regexp(t, `^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{1,3})?Z$`, record["time"])
		})
	}
}

func TestLoggerHonoursLevel(t *testing.T) {
	t.Parallel()

	var buffer bytes.Buffer

	logger := telemetry.NewLogger(&buffer, slog.LevelWarn, "trip-service")

	logger.InfoContext(context.Background(), "hidden")

	assert.Empty(t, buffer.String())
}
