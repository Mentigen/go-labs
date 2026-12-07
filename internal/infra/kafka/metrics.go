package kafka

import (
	"context"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/metric"
)

type instruments struct {
	publishDuration     metric.Float64Histogram
	published, consumed metric.Int64Counter
	lagRegistration     metric.Registration
}

func newInstruments(provider metric.MeterProvider, client *kgo.Client, cfg Config) (instruments, error) {
	var m instruments
	var err error
	meter := provider.Meter("tripgo.kafka")
	m.publishDuration, err = meter.Float64Histogram("messaging.publish.duration", metric.WithUnit("s"))
	if err != nil {
		return m, err
	}

	m.published, err = meter.Int64Counter("tripgo.events.published")
	if err != nil {
		return m, err
	}

	m.consumed, err = meter.Int64Counter("tripgo.commands.consumed")
	if err != nil {
		return m, err
	}

	lag, err := meter.Int64ObservableGauge("tripgo.consumer.lag")
	if err != nil {
		return m, err
	}

	admin := kadm.NewClient(client)
	m.lagRegistration, err = meter.RegisterCallback(func(ctx context.Context, o metric.Observer) error {
		ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
		groups, err := admin.Lag(ctx, cfg.Group)
		if err != nil {
			return nil
		}

		group, ok := groups[cfg.Group]
		if !ok || group.Error() != nil {
			return nil
		}

		var sum int64
		partitions := group.Lag[cfg.CommandsTopic]
		if len(partitions) == 0 {
			return nil
		}

		for _, p := range partitions {
			if p.Err != nil {
				return nil
			}

			sum += p.Lag
		}

		o.ObserveInt64(lag, sum)
		return nil
	}, lag)
	return m, err
}
