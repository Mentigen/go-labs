package trip

import (
	"context"
	"fmt"

	"github.com/Mentigen/go-labs/internal/domain/trip"
	"github.com/Mentigen/go-labs/internal/model"
)

func (r *Repository) EnqueueCompleted(ctx context.Context, completed trip.Trip) error {
	event, err := model.NewCompletedEvent(completed)
	if err != nil {
		return fmt.Errorf("encode trip completion: %w", err)
	}
	ctx, cancel := r.withTimeout(ctx)
	defer cancel()
	_, err = r.executor(ctx).Exec(ctx, `INSERT INTO outbox_events(id,aggregate_type,aggregate_id,event_type,payload)
 VALUES ($1,'trip',$2,$3,$4)`, event.ID, event.TripID, event.Type, event.Payload)
	if err != nil {
		return fmt.Errorf("enqueue trip completion: %w", err)
	}
	return nil
}
