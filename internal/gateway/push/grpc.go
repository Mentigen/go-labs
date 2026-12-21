package push

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	pushv1 "github.com/Mentigen/go-labs/internal/generated/push/v1"
)

type GRPCGateway struct {
	guard    *Guard
	conn     *grpc.ClientConn
	client   pushv1.PushServiceClient
	timeout  time.Duration
	duration metric.Float64Histogram
}

func NewGRPC(
	addr string,
	guard *Guard,
	timeout time.Duration,
	traces trace.TracerProvider,
	meters metric.MeterProvider,
	propagator propagation.TextMapPropagator,
) (*GRPCGateway, error) {
	duration, err := meters.Meter("tripgo.push").Float64Histogram("rpc.client.duration", metric.WithUnit("s"))
	if err != nil {
		return nil, fmt.Errorf("create push duration metric: %w", err)
	}

	handler := otelgrpc.NewClientHandler(otelgrpc.WithTracerProvider(traces), otelgrpc.WithPropagators(propagator))
	conn, err := grpc.NewClient(addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStatsHandler(handler),
		grpc.WithDisableRetry(),
	)
	if err != nil {
		return nil, fmt.Errorf("open push connection: %w", err)
	}

	return &GRPCGateway{guard: guard, conn: conn, client: pushv1.NewPushServiceClient(conn), timeout: timeout, duration: duration}, nil
}

func (g *GRPCGateway) RequestPosition(ctx context.Context, tripID, driverID uuid.UUID) error {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()

	request := &pushv1.SendPushRequest{
		RequestId:   uuid.NewString(),
		RecipientId: driverID.String(),
		Kind:        pushv1.PushKind_PUSH_KIND_REQUEST_POSITION,
		Data:        map[string]string{"trip_id": tripID.String()},
	}
	return g.guard.do(ctx, func() error {
		start := time.Now()
		_, err := g.client.SendPush(ctx, request)
		g.duration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(
			attribute.String("rpc.method", "SendPush"),
			attribute.Int("rpc.grpc.status_code", int(status.Code(err))),
		))
		return err
	})
}

func (g *GRPCGateway) Close() { _ = g.conn.Close() }
