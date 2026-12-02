// SPDX-FileCopyrightText: 2026 Comcast Cable Communications Management, LLC
// SPDX-License-Identifier: Apache-2.0

package publisher

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"github.com/xmidt-org/splitter/internal/log"
	"github.com/xmidt-org/splitter/internal/metrics"
	"github.com/xmidt-org/splitter/internal/observe"
	"log/slog"
	"os"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl"
	"github.com/twmb/franz-go/pkg/sasl/plain"
	"github.com/twmb/franz-go/pkg/sasl/scram"
	"github.com/xmidt-org/wrpkafka"
)

var (
	ErrMissingBrokers     = errors.New("brokers cannot be empty")
	ErrMissingTopicRoutes = errors.New("topic routes cannot be empty")
	ErrNoFailoverRegions  = errors.New("failover is enabled but no failover regions are available")
)

// Option is a functional option for configuring a KafkaPublisher.
type Option interface {
	apply(*KafkaPublisher) error
}

type optionFunc func(*KafkaPublisher) error

var _ Option = optionFunc(nil)

func (f optionFunc) apply(p *KafkaPublisher) error {
	return f(p)
}

// publisherConfig holds the configuration for a Publisher.
type publisherConfig struct {
	// Required options
	brokers     Brokers
	topicRoutes []wrpkafka.TopicRoute

	// Optional publisher config fields (applied directly to wrpkafka.Publisher)
	sasl                   sasl.Mechanism
	tls                    *tls.Config
	maxBufferedRecords     int
	maxBufferedBytes       int
	requestTimeout         time.Duration
	recordDeliveryTimeout  time.Duration
	cleanupTimeout         time.Duration
	maxRequestRetries      int
	maxRecordRetries       int
	allowAutoTopicCreation bool
	logger                 kgo.Logger
	publishEventListeners  []func(*wrpkafka.PublishEvent)
	prometheus             *PrometheusConfig

	// DynamicConfig contains all runtime-updatable settings
	dynamicConfig wrpkafka.DynamicConfig
}

// validate ensures all required configuration is present.
func (c *publisherConfig) validate() error {
	regions := c.brokers.Regions
	if len(regions) == 0 {
		return ErrMissingBrokers
	}
	// Check if target_region exists in the regions map
	if _, exists := regions[c.brokers.TargetRegion]; !exists {
		return fmt.Errorf("target_region '%s' not found in regions map", c.brokers.TargetRegion)
	}

	// Check if target region has brokers configured
	if brokers := regions[c.brokers.TargetRegion]; len(brokers) == 0 {
		return fmt.Errorf("target_region '%s' has no brokers configured", c.brokers.TargetRegion)
	}
	if len(c.topicRoutes) == 0 {
		return ErrMissingTopicRoutes
	}
	if c.brokers.TargetRegion == "" {
		return fmt.Errorf("target_region cannot be empty")
	}

	return c.brokers.validateFailover()
}

// WithBrokers sets the Kafka broker addresses.
func WithBrokers(brokers Brokers) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		p.config.brokers = brokers
		return nil
	})
}

// WithTopicRoutes sets the WRP topic routing rules.
func WithTopicRoutes(routes ...wrpkafka.TopicRoute) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		p.config.topicRoutes = routes
		return nil
	})
}

// WithLogger sets the logger for the publisher.
func WithLogger(logger *slog.Logger) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		if logger != nil {
			p.logger = logger
		}
		return nil
	})
}

// WithLogEmitter sets the log event emitter.
func WithLogEmitter(emitter *observe.Subject[log.Event]) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		if emitter != nil {
			p.logEmitter = emitter
		}
		return nil
	})
}

// WithMetricsEmitter sets the metrics event emitter.
func WithMetricsEmitter(emitter *observe.Subject[metrics.Event]) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		if emitter != nil {
			p.metricEmitter = emitter
		}
		return nil
	})
}

// WithKafkaLogger sets the kafka client logger.
func WithKafkaLogger(logger kgo.Logger) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		if logger != nil {
			p.config.logger = logger
		}
		return nil
	})
}

// WithMaxBufferedRecords sets the maximum number of records to buffer.
func WithMaxBufferedRecords(maxRecords int) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		p.config.maxBufferedRecords = maxRecords
		return nil
	})
}

// WithMaxBufferedBytes sets the maximum bytes of records to buffer.
func WithMaxBufferedBytes(maxBytes int) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		p.config.maxBufferedBytes = maxBytes
		return nil
	})
}

// WithRequestTimeout sets the maximum time to wait for broker responses.
func WithRequestTimeout(timeout time.Duration) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		p.config.requestTimeout = timeout
		return nil
	})
}

// WithRecordDeliveryTimeout sets the maximum time a record can remain buffered before timing out.
// When exceeded, the record fails and the error callback fires.
// Zero or negative values mean no timeout (records can buffer indefinitely).
func WithRecordDeliveryTimeout(timeout time.Duration) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		p.config.recordDeliveryTimeout = timeout
		return nil
	})
}

// WithCleanupTimeout sets the maximum time to wait for buffered messages to flush on shutdown.
func WithCleanupTimeout(timeout time.Duration) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		p.config.cleanupTimeout = timeout
		return nil
	})
}

// WithMaxRequestRetries sets the number of retries for failed requests.
func WithMaxRequestRetries(retries int) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		p.config.maxRequestRetries = retries
		return nil
	})
}

// WithMaxRecordRetries sets the number of retries for failed records.
func WithMaxRecordRetries(retries int) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		p.config.maxRecordRetries = retries
		return nil
	})
}

// WithAllowAutoTopicCreation enables automatic topic creation.
func WithAllowAutoTopicCreation(allow bool) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		p.config.allowAutoTopicCreation = allow
		return nil
	})
}

const (
	saslMechanismPlain    = "PLAIN"
	saslMechanismScram256 = "SCRAM-SHA-256"
	saslMechanismScram512 = "SCRAM-SHA-512"
)

// WithSASLConfig configures SASL authentication.
func WithSASLConfig(saslConfig *SASLConfig) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		if saslConfig == nil {
			return nil
		}

		if saslConfig.Username == "" || saslConfig.Password == "" {
			return errors.New("SASL username and password are required")
		}

		var mechanism sasl.Mechanism
		switch saslConfig.Mechanism {
		case saslMechanismPlain:
			mechanism = plain.Auth{
				User: saslConfig.Username,
				Pass: saslConfig.Password,
			}.AsMechanism()
		case saslMechanismScram256:
			mechanism = scram.Auth{
				User: saslConfig.Username,
				Pass: saslConfig.Password,
			}.AsSha256Mechanism()
		case saslMechanismScram512:
			mechanism = scram.Auth{
				User: saslConfig.Username,
				Pass: saslConfig.Password,
			}.AsSha512Mechanism()
		default:
			return fmt.Errorf("unsupported SASL mechanism: %s", saslConfig.Mechanism)
		}

		p.config.sasl = mechanism
		return nil
	})
}

// WithTLSConfig configures TLS encryption.
func WithTLSConfig(tlsConfig *TLSConfig) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		if tlsConfig == nil || !tlsConfig.Enabled {
			return nil
		}

		config := &tls.Config{
			InsecureSkipVerify: tlsConfig.InsecureSkipVerify, // #nosec G402
		}

		// Load CA certificate if provided
		if tlsConfig.CAFile != "" {
			caCert, err := os.ReadFile(tlsConfig.CAFile)
			if err != nil {
				return fmt.Errorf("failed to read CA file: %w", err)
			}

			caCertPool := x509.NewCertPool()
			if !caCertPool.AppendCertsFromPEM(caCert) {
				return errors.New("failed to parse CA certificate")
			}
			config.RootCAs = caCertPool
		}

		// Load client certificate and key if provided
		if tlsConfig.CertFile != "" && tlsConfig.KeyFile != "" {
			cert, err := tls.LoadX509KeyPair(tlsConfig.CertFile, tlsConfig.KeyFile)
			if err != nil {
				return fmt.Errorf("failed to load client certificate: %w", err)
			}
			config.Certificates = []tls.Certificate{cert}
		}

		p.config.tls = config
		return nil
	})
}

// WithPublishEventListener adds a publish event listener.
func WithPublishEventListener(listener func(*wrpkafka.PublishEvent)) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		if listener != nil {
			p.config.publishEventListeners = append(p.config.publishEventListeners, listener)
		}
		return nil
	})
}

// WithSASLPlain configures SASL PLAIN authentication (convenience method).
func WithSASLPlain(username, password string) Option {
	return WithSASLConfig(&SASLConfig{
		Mechanism: "PLAIN",
		Username:  username,
		Password:  password,
	})
}

// WithSASLScram256 configures SASL SCRAM-SHA-256 authentication (convenience method).
func WithSASLScram256(username, password string) Option {
	return WithSASLConfig(&SASLConfig{
		Mechanism: "SCRAM-SHA-256",
		Username:  username,
		Password:  password,
	})
}

// WithSASLScram512 configures SASL SCRAM-SHA-512 authentication (convenience method).
func WithSASLScram512(username, password string) Option {
	return WithSASLConfig(&SASLConfig{
		Mechanism: "SCRAM-SHA-512",
		Username:  username,
		Password:  password,
	})
}

// WithTLS enables TLS with default settings (convenience method).
func WithTLS() Option {
	return WithTLSConfig(&TLSConfig{Enabled: true})
}

// WithPrometheusConfig configures Prometheus metrics for the publisher.
// This consolidates all prometheus settings into a single struct with fine-grained control
// over individual metrics and franz-go specific options.
func WithPrometheusConfig(config *PrometheusConfig) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		if config != nil {
			p.config.prometheus = config
		}
		return nil
	})
}

// WithDynamicConfig sets the complete dynamic configuration.
// This includes TopicMap, Headers, CompressionCodec, Linger, and Acks.
// Note: TopicMap will be overwritten with converted TopicRoutes during publisher creation.
func WithDynamicConfig(dc wrpkafka.DynamicConfig) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		p.config.dynamicConfig = dc
		return nil
	})
}

// WithHeaders sets the Kafka record headers.
// Multiple values per key are supported.
func WithHeaders(headers map[string][]string) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		if headers != nil {
			p.config.dynamicConfig.Headers = headers
		}
		return nil
	})
}

// WithCompressionCodec sets the compression algorithm.
// Valid values: "snappy", "gzip", "lz4", "zstd", "none".
func WithCompressionCodec(codec wrpkafka.Compression) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		p.config.dynamicConfig.CompressionCodec = codec
		return nil
	})
}

// WithLinger sets the batching delay.
// Zero or negative values disable lingering.
func WithLinger(linger time.Duration) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		p.config.dynamicConfig.Linger = linger
		return nil
	})
}

// WithAcks sets the broker acknowledgment requirements.
// Valid values: "all", "leader", "none".
func WithAcks(acks wrpkafka.Acks) Option {
	return optionFunc(func(p *KafkaPublisher) error {
		p.config.dynamicConfig.Acks = acks
		return nil
	})
}
