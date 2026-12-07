package config

import (
	"fmt"
	"net"
	"strings"
	"time"
)

type BrokerConfig struct {
	Brokers                                     []string
	EventsTopic, CommandsTopic, DLQTopic, Group string
	Timeout                                     time.Duration
}

func loadBroker() (BrokerConfig, error) {
	raw, err := requiredString("BROKER_BROKERS")
	if err != nil {
		return BrokerConfig{}, err
	}

	brokers := strings.Split(raw, ",")
	for i, addr := range brokers {
		brokers[i] = strings.TrimSpace(addr)
		host, port, err := net.SplitHostPort(brokers[i])
		if err != nil || host == "" || port == "" {
			return BrokerConfig{}, fmt.Errorf("invalid address %q in BROKER_BROKERS", addr)
		}
	}

	timeout, err := optionalDuration("BROKER_REQUEST_TIMEOUT", 2*time.Second)
	if err != nil {
		return BrokerConfig{}, err
	}

	return BrokerConfig{
		Brokers: brokers, Timeout: timeout,
		EventsTopic:   optionalString("TRIP_EVENTS_TOPIC", "trip.events.v1"),
		CommandsTopic: optionalString("TRIP_COMMANDS_TOPIC", "trip.commands.v1"),
		DLQTopic:      optionalString("TRIP_COMMANDS_DLQ_TOPIC", "trip.commands.v1.dlq"),
		Group:         optionalString("CONSUMER_GROUP", "trip-service"),
	}, nil
}
