package watch_test

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	testpb "google.golang.org/grpc/interop/grpc_testing"
	"google.golang.org/grpc/status"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	"github.com/Mentigen/go-labs/internal/usecase/position/watch"
)

type flowControlServer struct {
	testpb.UnimplementedTestServiceServer
	watch   *watch.Service
	id      uuid.UUID
	started chan struct{}
	sent    chan error
	exited  chan error
}

func (s *flowControlServer) StreamingOutputCall(_ *testpb.StreamingOutputCallRequest, stream grpc.ServerStreamingServer[testpb.StreamingOutputCallResponse]) error {
	response := &testpb.StreamingOutputCallResponse{Payload: &testpb.Payload{Body: make([]byte, 1<<20)}}
	err := s.watch.Watch(stream.Context(), s.id, func(trip.Position) error {
		s.started <- struct{}{}
		err := stream.Send(response)
		s.sent <- err
		return err
	})
	s.exited <- err
	if errors.Is(err, watch.ErrSlowSubscriber) {
		return status.Error(codes.ResourceExhausted, err.Error())
	}

	return err
}

func TestBlockedGRPCSend(t *testing.T) {
	t.Run("subscriber queue overflows", func(t *testing.T) {
		stream := startBlockedStream(t)
		for range 17 {
			stream.savePosition()
		}

		stream.requireClosed(t, codes.ResourceExhausted)
	})

	t.Run("trip finishes", func(t *testing.T) {
		stream := startBlockedStream(t)
		_, err := stream.handler.watch.Finish(t.Context(), stream.handler.id)
		require.NoError(t, err)
		stream.requireClosed(t, codes.ResourceExhausted)
	})

	t.Run("client cancels", func(t *testing.T) {
		stream := startBlockedStream(t)
		stream.cancelClient()
		stream.requireClosed(t, codes.Canceled)
	})
}

type blockedStream struct {
	handler      *flowControlServer
	client       grpc.ServerStreamingClient[testpb.StreamingOutputCallResponse]
	cancelClient context.CancelFunc
	savePosition func()
}

func startBlockedStream(t *testing.T) blockedStream {
	t.Helper()
	const drain = 250 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)
	id := uuid.New()
	checks := make(chan struct{}, 2)
	w := watch.New(drain, func(context.Context, uuid.UUID) (trip.Trip, error) {
		checks <- struct{}{}
		return trip.Trip{Status: trip.StatusActive}, nil
	}, func(context.Context, uuid.UUID, trip.PositionInput) (trip.Position, error) {
		return trip.Position{TripID: id}, nil
	}, func(context.Context, uuid.UUID) (trip.Trip, error) {
		return trip.Trip{ID: id, Status: trip.StatusCompleted}, nil
	})
	t.Cleanup(w.Close)
	srv := grpc.NewServer()
	handler := &flowControlServer{watch: w, id: id, started: make(chan struct{}, 1), exited: make(chan error, 1), sent: make(chan error, 2)}
	testpb.RegisterTestServiceServer(srv, handler)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithStaticStreamWindowSize(65535))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	slowCtx, stopSlow := context.WithCancel(ctx)
	t.Cleanup(stopSlow)
	stream, err := testpb.NewTestServiceClient(conn).StreamingOutputCall(slowCtx, &testpb.StreamingOutputCallRequest{})
	require.NoError(t, err)
	receive(t, checks)

	fast := make(chan trip.Position, 1)
	go func() {
		_ = w.Watch(ctx, id, func(p trip.Position) error {
			fast <- p
			return nil
		})
	}()
	receive(t, checks)
	save := func() {
		t.Helper()
		_, saveErr := w.Save(ctx, id, trip.PositionInput{})
		require.NoError(t, saveErr)
		require.Equal(t, id, receive(t, fast).TripID)
	}
	save()
	receive(t, handler.started)
	require.NoError(t, receive(t, handler.sent))
	save()
	receive(t, handler.started)
	return blockedStream{handler: handler, client: stream, cancelClient: stopSlow, savePosition: save}
}

func (s blockedStream) requireClosed(t *testing.T, wantCode codes.Code) {
	t.Helper()
	watchErr := receive(t, s.handler.exited)
	sendErr := receive(t, s.handler.sent)
	require.Error(t, sendErr)
	if wantCode == codes.Canceled {
		require.True(t, errors.Is(watchErr, context.Canceled) || errors.Is(watchErr, sendErr), "Watch returned %v", watchErr)
	} else {
		require.ErrorIs(t, watchErr, watch.ErrSlowSubscriber)
	}

	for {
		_, recvErr := s.client.Recv()
		if recvErr != nil {
			require.Equal(t, wantCode, status.Code(recvErr))
			break
		}
	}
}
