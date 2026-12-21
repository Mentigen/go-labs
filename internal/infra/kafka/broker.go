package kafka

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/Mentigen/go-labs/internal/consumer/tripcommands"
	"github.com/Mentigen/go-labs/internal/infra/retry"
)

//go:generate go tool mockgen -source ${GOFILE} -destination mocks_test.go -package ${GOPACKAGE}

type recordClient interface {
	ProduceSync(context.Context, ...*kgo.Record) kgo.ProduceResults
	CommitRecords(context.Context, ...*kgo.Record) error
}

type Config struct {
	Brokers       []string
	EventsTopic   string
	CommandsTopic string
	DLQTopic      string
	Group         string
	Timeout       time.Duration
}

type Broker struct {
	retry      retry.Policy
	cfg        Config
	client     *kgo.Client
	creator    tripcommands.Creator
	logger     *slog.Logger
	tracer     trace.Tracer
	propagator propagation.TextMapPropagator
	metrics    instruments
	records    recordClient

	interruptPoll       atomic.Pointer[context.CancelFunc]
	pollCtx             context.Context
	stopPolling         context.CancelFunc
	workCtx             context.Context
	cancelWork          context.CancelFunc
	cancelClient        context.CancelFunc
	startOnce, stopOnce sync.Once
	drained, closed     chan struct{}
}

func New(
	ctx context.Context,
	cfg Config,
	policy retry.Policy,
	creator tripcommands.Creator,
	logger *slog.Logger,
	tracer trace.TracerProvider,
	meter metric.MeterProvider,
	propagator propagation.TextMapPropagator,
) (*Broker, error) {
	base := context.WithoutCancel(ctx)
	clientCtx, cancelClient := context.WithCancel(base)
	b := &Broker{
		retry:        policy,
		cfg:          cfg,
		creator:      creator,
		logger:       logger,
		tracer:       tracer.Tracer("tripgo.kafka"),
		propagator:   propagator,
		cancelClient: cancelClient,
		drained:      make(chan struct{}),
		closed:       make(chan struct{}),
	}
	client, err := kgo.NewClient(
		kgo.WithContext(clientCtx),
		kgo.SeedBrokers(cfg.Brokers...),
		kgo.ConsumerGroup(cfg.Group),
		kgo.ConsumeTopics(cfg.CommandsTopic),
		kgo.DisableAutoCommit(),
		kgo.FetchMaxWait(250*time.Millisecond),
		kgo.BlockRebalanceOnPoll(),
		kgo.OnPartitionsCallbackBlocked(b.requestRebalance),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.AllowIdempotentProduceCancellation(),
		kgo.RecordRetries(0),
	)
	if err != nil {
		cancelClient()
		return nil, fmt.Errorf("create Kafka client: %w", err)
	}

	metrics, err := newInstruments(meter, client, cfg)
	if err != nil {
		cancelClient()
		client.Close()
		return nil, err
	}

	b.client = client
	b.records = client
	b.metrics = metrics
	b.pollCtx, b.stopPolling = context.WithCancel(base)
	b.workCtx, b.cancelWork = context.WithCancel(base)
	return b, nil
}

func (b *Broker) Start(ctx context.Context) {
	b.startOnce.Do(func() {
		go func() {
			defer close(b.drained)
			stop := context.AfterFunc(ctx, b.stopPolling)
			defer stop()
			b.consume()
		}()
	})
}

func (b *Broker) Stop(ctx context.Context) error {
	b.stopPolling()
	b.startOnce.Do(func() { close(b.drained) })
	b.stopOnce.Do(func() {
		go func() {
			defer close(b.closed)
			<-b.drained
			b.cancelWork()
			if err := b.metrics.lagRegistration.Unregister(); err != nil {
				b.logger.Warn("unregister Kafka lag", "error", err)
			}

			leaveCtx, cancel := context.WithTimeout(context.WithoutCancel(b.workCtx), b.cfg.Timeout)
			_ = b.client.LeaveGroupContext(leaveCtx)
			cancel()
			b.cancelClient()
			b.client.Close()
		}()
	})
	select {
	case <-b.closed:
		return nil
	case <-ctx.Done():
		b.cancelWork()
		b.cancelClient()
		return ctx.Err()
	}
}
