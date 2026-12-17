package tripgrpc

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	"github.com/Mentigen/go-labs/internal/usecase/position/watch"
)

var domainCodes = []struct {
	reason error
	code   codes.Code
}{
	{trip.ErrTripNotFound, codes.NotFound},
	{trip.ErrTripCompleted, codes.FailedPrecondition},
	{trip.ErrDriverBusy, codes.AlreadyExists},
	{trip.ErrIdempotencyConflict, codes.AlreadyExists},
	{watch.ErrClosed, codes.Unavailable},
	{watch.ErrSlowSubscriber, codes.ResourceExhausted},
	{context.Canceled, codes.Canceled},
	{context.DeadlineExceeded, codes.DeadlineExceeded},
}

func rpcError(err error) error {
	if err == nil {
		return nil
	}

	var validation *trip.ValidationError
	if errors.As(err, &validation) {
		return status.Error(codes.InvalidArgument, validation.Error())
	}

	for _, entry := range domainCodes {
		if errors.Is(err, entry.reason) {
			return status.Error(entry.code, entry.reason.Error())
		}
	}

	return status.Error(codes.Internal, "internal server error")
}
