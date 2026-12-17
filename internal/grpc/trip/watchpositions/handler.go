package watchpositions

import (
	"google.golang.org/grpc"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	tripv1 "github.com/Mentigen/go-labs/internal/generated/trip/v1"
	triprpc "github.com/Mentigen/go-labs/internal/grpc/trip"
	"github.com/Mentigen/go-labs/internal/grpc/trip/dto"
)

func Handle(r *tripv1.WatchTripPositionsRequest, stream grpc.ServerStreamingServer[tripv1.Position], u triprpc.Watcher) error {
	id, err := dto.ID("trip_id", r.GetTripId())
	if err != nil {
		return err
	}

	return u.Watch(stream.Context(), id, func(position trip.Position) error { return stream.Send(dto.FromPosition(position)) })
}
