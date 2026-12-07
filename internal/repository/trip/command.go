package trip

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

func (r *Repository) ClaimCommand(ctx context.Context, commandID, tripID uuid.UUID) (bool, error) {
	ctx, cancel := r.withTimeout(ctx)
	defer cancel()

	tag, err := r.executor(ctx).Exec(ctx, `INSERT INTO processed_commands (command_id, trip_id)
 VALUES ($1, $2) ON CONFLICT (command_id) DO NOTHING`, commandID, tripID)
	if err != nil {
		return false, fmt.Errorf("claim create command: %w", err)
	}

	return tag.RowsAffected() == 1, nil
}
