package tripgrpc_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	reflectionv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	tripv1 "github.com/Mentigen/go-labs/internal/generated/trip/v1"
)

func TestHealthAndReflection(t *testing.T) {
	f := newFixture(t)
	name := tripv1.TripService_ServiceDesc.ServiceName
	health, err := healthv1.NewHealthClient(f.conn).Check(t.Context(), &healthv1.HealthCheckRequest{Service: name})
	require.NoError(t, err)
	require.Equal(t, healthv1.HealthCheckResponse_SERVING, health.GetStatus())
	ref, err := reflectionv1.NewServerReflectionClient(f.conn).ServerReflectionInfo(t.Context())
	require.NoError(t, err)
	require.NoError(t, ref.Send(&reflectionv1.ServerReflectionRequest{MessageRequest: &reflectionv1.ServerReflectionRequest_ListServices{ListServices: ""}}))
	msg, err := ref.Recv()
	require.NoError(t, err)
	names := make([]string, 0, len(msg.GetListServicesResponse().GetService()))
	for _, svc := range msg.GetListServicesResponse().GetService() {
		names = append(names, svc.GetName())
	}

	require.Contains(t, names, name)
}

func TestGetTripContinuesIncomingTrace(t *testing.T) {
	f := newFixture(t)
	id := uuid.New()
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const parentSpanID = "00f067aa0ba902b7"

	handlerSpan := make(chan trace.SpanContext, 1)
	f.get.EXPECT().Execute(gomock.Any(), id).
		DoAndReturn(func(ctx context.Context, _ uuid.UUID) (trip.Trip, error) {
			handlerSpan <- trace.SpanContextFromContext(ctx)
			return trip.Trip{ID: id}, nil
		})

	ctx := metadata.AppendToOutgoingContext(t.Context(), "traceparent", "00-"+traceID+"-"+parentSpanID+"-01")
	_, err := f.client.GetTrip(ctx, &tripv1.GetTripRequest{TripId: id.String()})

	require.NoError(t, err)
	span := <-handlerSpan
	require.True(t, span.IsValid())
	require.Equal(t, traceID, span.TraceID().String())
	require.NotEqual(t, parentSpanID, span.SpanID().String())
}

func TestGetTripRecoversFromPanic(t *testing.T) {
	f := newFixture(t)
	id := uuid.New()
	const panicText = "sensitive detail"
	f.get.EXPECT().Execute(gomock.Any(), id).
		DoAndReturn(func(context.Context, uuid.UUID) (trip.Trip, error) {
			panic(panicText)
		})

	_, err := f.client.GetTrip(t.Context(), &tripv1.GetTripRequest{TripId: id.String()})

	require.Error(t, err)
	require.Equal(t, codes.Internal, status.Code(err))
	require.NotContains(t, err.Error(), panicText)
	requireFailedGetTripDuration(t, f.reader)
}

func requireFailedGetTripDuration(t *testing.T, reader *sdkmetric.ManualReader) {
	t.Helper()
	var metrics metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &metrics))

	for _, scope := range metrics.ScopeMetrics {
		for _, metric := range scope.Metrics {
			if metric.Name != "rpc.server.duration" {
				continue
			}

			require.Equal(t, "s", metric.Unit)
			histogram, ok := metric.Data.(metricdata.Histogram[float64])
			require.True(t, ok, "rpc.server.duration must be a histogram")
			for _, point := range histogram.DataPoints {
				method, _ := point.Attributes.Value("rpc.method")
				code, _ := point.Attributes.Value("rpc.grpc.status_code")
				if method.AsString() == "GetTrip" && code.AsInt64() == int64(codes.Internal) {
					require.EqualValues(t, 1, point.Count)
					return
				}
			}
		}
	}

	t.Fatal("missing rpc.server.duration for GetTrip with status Internal")
}
