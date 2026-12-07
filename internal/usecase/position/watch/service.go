package watch

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Mentigen/go-labs/internal/domain/trip"
)

var (
	ErrClosed         = errors.New("position watch closed")
	ErrSlowSubscriber = errors.New("position subscriber queue is full")
)

const subscriberBuffer = 16

type Service struct {
	drainTimeout time.Duration
	get          tripCall
	save         saveCall
	finish       tripCall

	mu       sync.Mutex
	trips    map[uuid.UUID]*tripStreams
	shutdown context.Context
	cancel   context.CancelFunc
}

type tripStreams struct {
	gate chan struct{}
	refs int
	subs map[*subscription]struct{}
}

type subscription struct {
	positions chan trip.Position
	finished  chan struct{}
	overflow  chan struct{}
}
type (
	tripCall func(context.Context, uuid.UUID) (trip.Trip, error)
	saveCall func(context.Context, uuid.UUID, trip.PositionInput) (trip.Position, error)
)

func New(drainTimeout time.Duration, get tripCall, save saveCall, finish tripCall) *Service {
	shutdown, cancel := context.WithCancel(context.Background())
	return &Service{
		drainTimeout: drainTimeout, get: get, save: save, finish: finish,
		trips: make(map[uuid.UUID]*tripStreams), shutdown: shutdown, cancel: cancel,
	}
}

func (s *Service) retain(id uuid.UUID) *tripStreams {
	s.mu.Lock()
	defer s.mu.Unlock()
	group := s.trips[id]
	if group == nil {
		group = &tripStreams{gate: make(chan struct{}, 1), subs: make(map[*subscription]struct{})}
		s.trips[id] = group
	}

	group.refs++
	return group
}

func (s *Service) release(id uuid.UUID, group *tripStreams) {
	s.mu.Lock()
	defer s.mu.Unlock()
	group.refs--
	if group.refs == 0 {
		delete(s.trips, id)
	}
}

func (g *tripStreams) lock(ctx context.Context, stop <-chan struct{}) error {
	select {
	case g.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-stop:
		return ErrClosed
	}
}

func (g *tripStreams) unlock() { <-g.gate }

func (s *Service) Save(ctx context.Context, id uuid.UUID, input trip.PositionInput) (trip.Position, error) {
	group := s.retain(id)
	defer s.release(id, group)
	if err := group.lock(ctx, nil); err != nil {
		return trip.Position{}, err
	}

	defer group.unlock()
	position, err := s.save(ctx, id, input)
	if err != nil {
		return trip.Position{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range group.subs {
		select {
		case sub.positions <- position:
		default:
			delete(group.subs, sub)
			close(sub.overflow)
		}
	}

	return position, nil
}

func (s *Service) Finish(ctx context.Context, id uuid.UUID) (trip.Trip, error) {
	group := s.retain(id)
	defer s.release(id, group)
	if err := group.lock(ctx, nil); err != nil {
		return trip.Trip{}, err
	}

	defer group.unlock()
	finished, err := s.finish(ctx, id)
	if err != nil {
		return trip.Trip{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range group.subs {
		delete(group.subs, sub)
		close(sub.positions)
		close(sub.finished)
	}

	return finished, nil
}

func (s *Service) Watch(ctx context.Context, id uuid.UUID, send func(trip.Position) error) error {
	group := s.retain(id)
	defer s.release(id, group)
	sub, err := s.subscribe(ctx, id, group)
	if err != nil {
		return err
	}

	defer func() {
		s.mu.Lock()
		delete(group.subs, sub)
		s.mu.Unlock()
	}()
	return sub.run(ctx, s.shutdown.Done(), s.drainTimeout, send)
}

func (s *Service) subscribe(ctx context.Context, id uuid.UUID, group *tripStreams) (*subscription, error) {
	if err := group.lock(ctx, s.shutdown.Done()); err != nil {
		return nil, err
	}

	defer group.unlock()
	if s.shutdown.Err() != nil {
		return nil, ErrClosed
	}

	lookupCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(s.shutdown, cancel)
	defer stop()

	current, err := s.get(lookupCtx, id)
	if s.shutdown.Err() != nil {
		return nil, ErrClosed
	}

	if err != nil {
		return nil, err
	}

	if current.Status == trip.StatusCompleted {
		return nil, trip.ErrTripCompleted
	}

	sub := &subscription{positions: make(chan trip.Position, subscriberBuffer), finished: make(chan struct{}), overflow: make(chan struct{})}
	s.mu.Lock()
	group.subs[sub] = struct{}{}
	s.mu.Unlock()
	return sub, nil
}

func (s *Service) Close() {
	s.cancel()
}

func (sub *subscription) run(ctx context.Context, closed <-chan struct{}, drainTimeout time.Duration, send func(trip.Position) error) error {
	stop := make(chan struct{})
	defer close(stop)
	sent := make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				return
			case position, ok := <-sub.positions:
				if !ok {
					sent <- nil
					return
				}

				select {
				case <-stop:
					return
				default:
				}

				if err := send(position); err != nil {
					sent <- err
					return
				}
			}
		}
	}()

	select {
	case err := <-sent:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-closed:
		return ErrClosed
	case <-sub.overflow:
		return ErrSlowSubscriber
	case <-sub.finished:
	}

	timer := time.NewTimer(drainTimeout)
	defer timer.Stop()
	select {
	case err := <-sent:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-closed:
		return ErrClosed
	case <-timer.C:
		return ErrSlowSubscriber
	}
}
