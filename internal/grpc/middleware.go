package tripgrpc

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	tripv1 "github.com/Mentigen/go-labs/internal/generated/trip/v1"
	"github.com/Mentigen/go-labs/internal/infra/telemetry"
)

const instrumentation = "github.com/Mentigen/go-labs/internal/grpc"

type middleware struct {
	logger     *slog.Logger
	tracer     trace.Tracer
	propagator propagation.TextMapPropagator
	duration   metric.Float64Histogram
}

func newMiddleware(logger *slog.Logger, tel *telemetry.Telemetry) (*middleware, error) {
	duration, err := tel.MeterProvider.Meter(instrumentation).Float64Histogram("rpc.server.duration", metric.WithUnit("s"))
	if err != nil {
		return nil, fmt.Errorf("create gRPC server duration histogram: %w", err)
	}

	return &middleware{
		logger: logger, tracer: tel.TracerProvider.Tracer(instrumentation),
		propagator: tel.Propagator, duration: duration,
	}, nil
}

func (m *middleware) unary(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (response any, err error) {
	err = m.call(ctx, info.FullMethod, func(ctx context.Context) error {
		var callErr error
		response, callErr = next(ctx, req)
		return callErr
	})
	return response, err
}

type serverStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s serverStream) Context() context.Context { return s.ctx }
func (m *middleware) stream(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, next grpc.StreamHandler) error {
	return m.call(ss.Context(), info.FullMethod, func(ctx context.Context) error {
		return next(srv, serverStream{ServerStream: ss, ctx: ctx})
	})
}

func (m *middleware) call(ctx context.Context, fullMethod string, next func(context.Context) error) (err error) {
	started := time.Now()
	service, method, _ := strings.Cut(strings.TrimPrefix(fullMethod, "/"), "/")
	ctx = m.extract(ctx)
	methodAttr := attribute.String("rpc.method", method)
	ctx, span := m.tracer.Start(ctx, strings.TrimPrefix(fullMethod, "/"),
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String("rpc.system", "grpc"), attribute.String("rpc.service", service), methodAttr),
	)
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("gRPC handler panic: %v\n%s", recovered, debug.Stack())
		}

		original := err
		if service == tripv1.TripService_ServiceDesc.ServiceName || status.Code(err) == codes.Unknown {
			err = rpcError(err)
		}

		code := status.Code(err)
		codeAttr := attribute.Int("rpc.grpc.status_code", int(code))
		m.duration.Record(ctx, time.Since(started).Seconds(), metric.WithAttributes(methodAttr, codeAttr))
		span.SetAttributes(codeAttr)
		if code == codes.Internal {
			span.SetStatus(otelcodes.Error, code.String())
			m.logger.ErrorContext(ctx, "gRPC request failed", "method", method, "error", original)
		} else {
			m.logger.DebugContext(ctx, "gRPC request completed", "method", method, "code", code.String())
		}

		span.End()
	}()
	return next(ctx)
}

func (m *middleware) extract(ctx context.Context) context.Context {
	md, _ := metadata.FromIncomingContext(ctx)
	carrier := propagation.MapCarrier{}
	for _, key := range m.propagator.Fields() {
		if values := md.Get(key); len(values) > 0 {
			carrier.Set(key, strings.Join(values, ","))
		}
	}

	return m.propagator.Extract(ctx, carrier)
}
