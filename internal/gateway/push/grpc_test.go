package push_test

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/Mentigen/go-labs/internal/gateway/push"
	pushv1 "github.com/Mentigen/go-labs/internal/generated/push/v1"
)

type pushServer struct {
	pushv1.UnimplementedPushServiceServer
	send func(context.Context, *pushv1.SendPushRequest) (*pushv1.SendPushResponse, error)
}

func (s pushServer) SendPush(ctx context.Context, req *pushv1.SendPushRequest) (*pushv1.SendPushResponse, error) {
	return s.send(ctx, req)
}

func newPushGateway(t *testing.T, timeout time.Duration, server pushServer) (*push.GRPCGateway, *sdkmetric.ManualReader) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	pushv1.RegisterPushServiceServer(srv, server)
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(srv.Stop)

	reader := sdkmetric.NewManualReader()
	meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	traces := sdktrace.NewTracerProvider()
	t.Cleanup(func() { require.NoError(t, meters.Shutdown(context.Background())) })
	t.Cleanup(func() { require.NoError(t, traces.Shutdown(context.Background())) })
	gateway, err := push.NewGRPC(listener.Addr().String(), singleAttempt(t), timeout, traces, meters, propagation.TraceContext{})
	require.NoError(t, err)
	t.Cleanup(gateway.Close)
	return gateway, reader
}

func TestGRPCPushSendsPositionRequestsOnOneConnection(t *testing.T) {
	driverID, tripID := uuid.New(), uuid.New()
	parent := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}, TraceFlags: trace.FlagsSampled})
	ctx := trace.ContextWithSpanContext(t.Context(), parent)
	type received struct {
		requestID string
		addr      string
	}
	requests := make(chan received, 2)
	gateway, reader := newPushGateway(t, 2*time.Second, pushServer{send: func(ctx context.Context, req *pushv1.SendPushRequest) (*pushv1.SendPushResponse, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		incoming := propagation.TraceContext{}.Extract(ctx, propagation.MapCarrier{"traceparent": strings.Join(md.Get("traceparent"), ",")})
		assert.Equal(t, parent.TraceID(), trace.SpanContextFromContext(incoming).TraceID())
		assert.Equal(t, driverID.String(), req.GetRecipientId())
		assert.Equal(t, tripID.String(), req.GetData()["trip_id"])
		assert.Equal(t, pushv1.PushKind_PUSH_KIND_REQUEST_POSITION, req.GetKind())
		_, err := uuid.Parse(req.GetRequestId())
		assert.NoError(t, err)
		p, _ := peer.FromContext(ctx)
		requests <- received{req.GetRequestId(), p.Addr.String()}
		return &pushv1.SendPushResponse{}, nil
	}})
	for range 2 {
		require.NoError(t, gateway.RequestPosition(ctx, tripID, driverID))
	}

	require.Len(t, requests, 2)
	first, second := <-requests, <-requests
	require.NotEqual(t, first.requestID, second.requestID)
	require.Equal(t, first.addr, second.addr)
	assertDurationCode(t, reader, codes.OK, 2)
}

func TestGRPCPushRecordsRemoteFailures(t *testing.T) {
	for _, code := range []codes.Code{codes.Unavailable, codes.ResourceExhausted} {
		t.Run(code.String(), func(t *testing.T) {
			gateway, reader := newPushGateway(t, 2*time.Second, pushServer{send: func(context.Context, *pushv1.SendPushRequest) (*pushv1.SendPushResponse, error) {
				return nil, status.Error(code, "push rejected")
			}})
			err := gateway.RequestPosition(t.Context(), uuid.New(), uuid.New())
			require.Equal(t, code, status.Code(err))
			assertDurationCode(t, reader, code, 1)
		})
	}
}

func TestGRPCPushTimesOutWaitingForReply(t *testing.T) {
	gateway, reader := newPushGateway(t, 200*time.Millisecond, pushServer{send: func(ctx context.Context, _ *pushv1.SendPushRequest) (*pushv1.SendPushResponse, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > time.Second {
			return nil, status.Error(codes.FailedPrecondition, "missing push request timeout")
		}

		<-ctx.Done()
		return nil, ctx.Err()
	}})
	err := gateway.RequestPosition(t.Context(), uuid.New(), uuid.New())
	require.Equal(t, codes.DeadlineExceeded, status.Code(err))
	assertDurationCode(t, reader, codes.DeadlineExceeded, 1)
}

func assertDurationCode(t *testing.T, reader *sdkmetric.ManualReader, code codes.Code, count uint64) {
	t.Helper()
	var snapshot metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &snapshot))
	for _, scope := range snapshot.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != "rpc.client.duration" {
				continue
			}

			require.Equal(t, "s", m.Unit)
			histogram, ok := m.Data.(metricdata.Histogram[float64])
			require.True(t, ok, "unexpected rpc.client.duration aggregation")
			require.Len(t, histogram.DataPoints, 1)
			point := histogram.DataPoints[0]
			require.Equal(t, count, point.Count)
			method, found := point.Attributes.Value(attribute.Key("rpc.method"))
			require.True(t, found)
			require.Equal(t, "SendPush", method.AsString())
			statusCode, found := point.Attributes.Value(attribute.Key("rpc.grpc.status_code"))
			require.True(t, found)
			require.Equal(t, int64(code), statusCode.AsInt64())
			return
		}
	}

	t.Fatal("rpc.client.duration missing from meter provider")
}
