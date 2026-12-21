package outbox

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/trace"

	"github.com/Mentigen/go-labs/internal/infra/postgres/transaction"
	"github.com/Mentigen/go-labs/internal/model"
)

type Repository struct {
	pool                      *pgxpool.Pool
	tx                        *transaction.Manager
	queryTimeout, sendTimeout time.Duration
}

func New(pool *pgxpool.Pool, tracer trace.Tracer, queryTimeout, sendTimeout time.Duration) *Repository {
	return &Repository{pool: pool, tx: transaction.NewManager(pool, tracer, queryTimeout+sendTimeout), queryTimeout: queryTimeout, sendTimeout: sendTimeout}
}

func (r *Repository) Stats(ctx context.Context) (int64, float64, error) {
	ctx, cancel := context.WithTimeout(ctx, r.queryTimeout)
	defer cancel()
	var count int64
	var age float64
	err := r.pool.QueryRow(ctx, `SELECT count(*), COALESCE(EXTRACT(EPOCH FROM now()-min(created_at)),0)
 FROM outbox_events WHERE published_at IS NULL`).Scan(&count, &age)
	if err != nil {
		return 0, 0, fmt.Errorf("read pending events: %w", err)
	}
	return count, age, nil
}

func (r *Repository) Batch(ctx context.Context, limit int, process func(context.Context, model.Event) error) error {
	return r.tx.Do(ctx, func(ctx context.Context) error {
		events, err := r.lock(ctx, limit)
		if err != nil {
			return err
		}
		deadline, _ := ctx.Deadline()
		for _, event := range events {
			if time.Until(deadline) <= r.sendTimeout {
				break
			}
			if err := process(ctx, event); err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *Repository) lock(ctx context.Context, limit int) ([]model.Event, error) {
	ctx, cancel := context.WithTimeout(ctx, r.queryTimeout)
	defer cancel()
	rows, err := transaction.ExecutorFromContext(ctx, r.pool).Query(ctx, `
 SELECT e.id, e.aggregate_id, e.event_type, e.payload, e.attempts
 FROM outbox_events e
 WHERE e.published_at IS NULL AND e.next_attempt_at <= now()
 AND NOT EXISTS (
     SELECT 1 FROM outbox_events prior
     WHERE prior.aggregate_type=e.aggregate_type AND prior.aggregate_id=e.aggregate_id
       AND prior.published_at IS NULL AND (prior.created_at, prior.id) < (e.created_at, e.id)
 )
 ORDER BY e.next_attempt_at, e.created_at, e.id
 LIMIT $1 FOR UPDATE OF e SKIP LOCKED`, limit)
	if err != nil {
		return nil, fmt.Errorf("lock pending events: %w", err)
	}
	defer rows.Close()
	var events []model.Event
	for rows.Next() {
		var e model.Event
		if err := rows.Scan(&e.ID, &e.TripID, &e.Type, &e.Payload, &e.Attempts); err != nil {
			return nil, fmt.Errorf("scan pending event: %w", err)
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

func (r *Repository) Published(ctx context.Context, id uuid.UUID) error {
	ctx, cancel := context.WithTimeout(ctx, r.queryTimeout)
	defer cancel()
	_, err := transaction.ExecutorFromContext(ctx, r.pool).Exec(ctx, `UPDATE outbox_events
 SET published_at=clock_timestamp(), last_error=NULL WHERE id=$1`, id)
	if err != nil {
		return fmt.Errorf("mark published event: %w", err)
	}
	return nil
}

func (r *Repository) Failed(ctx context.Context, id uuid.UUID, reason string, delay time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, r.queryTimeout)
	defer cancel()
	_, err := transaction.ExecutorFromContext(ctx, r.pool).Exec(ctx, `UPDATE outbox_events
 SET attempts=attempts+1, last_error=$2, next_attempt_at=clock_timestamp()+make_interval(secs=>$3)
 WHERE id=$1`, id, reason, delay.Seconds())
	if err != nil {
		return fmt.Errorf("schedule event retry: %w", err)
	}
	return nil
}
