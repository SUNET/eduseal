package queue

import (
	"context"
	"crypto/tls"
	"eduseal/pkg/certreloader"
	"eduseal/pkg/helpers"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Run seals messages until ctx is cancelled.
// A seal that is already running finishes before Run returns.
func (s *Service) Run(ctx context.Context) error {
	for ctx.Err() == nil && !s.closed.Load() {
		s.markHealth(s.conn.IsConnected())

		// Before the fetch, so that no message waits for this read without a heartbeat.
		s.refreshHeartbeat(ctx)

		batch, err := s.consumer.Fetch(1, jetstream.FetchMaxWait(time.Second))
		if err != nil {
			if ctx.Err() != nil {
				break
			}

			s.log.Error(err, "fetch failed")
			sleep(ctx, time.Second)

			continue
		}

		for msg := range batch.Messages() {
			if err := s.handle(ctx, s.js, msg); err != nil {
				s.log.Error(err, "message handler failed")
				sleep(ctx, time.Second)
			}
		}

		if err := batch.Error(); err != nil && !errors.Is(err, nats.ErrTimeout) && ctx.Err() == nil {
			s.log.Error(err, "fetch batch failed")
			sleep(ctx, time.Second)
		}
	}

	s.log.Info("Shutting down")

	return nil
}

func (s *Service) tlsConfig() (*certreloader.Client, *tls.Config, error) {
	tlsCfg := s.cfg.Common.Queue.TLS
	if !tlsCfg.Enabled {
		return nil, nil, nil
	}

	config := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: tlsCfg.ServerName,
	}

	if tlsCfg.RootCAPath != "" {
		pool, err := helpers.LoadCertPool(tlsCfg.RootCAPath)
		if err != nil {
			return nil, nil, fmt.Errorf("queue root CA: %w", err)
		}

		config.RootCAs = pool
	}

	reloader, err := certreloader.New(tlsCfg.CertFilePath, tlsCfg.KeyFilePath, s.log.New("certreloader"))
	if err != nil {
		return nil, nil, fmt.Errorf("client certificate: %w", err)
	}

	config.GetClientCertificate = reloader.GetClientCertificate

	return reloader, config, nil
}

func (s *Service) connect(ctx context.Context, tlsConfig *tls.Config) (*nats.Conn, error) {
	retry := s.cfg.Sealer.QueueRetry
	queueCfg := s.cfg.Common.Queue

	options := []nats.Option{
		nats.UserInfo(queueCfg.Username, queueCfg.Password),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(5 * time.Second),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			s.log.Info("Queue: got disconnected", "error", fmt.Sprint(err))
			s.markHealth(false)
		}),
		nats.ReconnectHandler(func(_ *nats.Conn) {
			s.log.Info("Queue: got reconnected")
			s.markHealth(true)
		}),
		nats.ClosedHandler(func(_ *nats.Conn) {
			s.log.Info("Queue: connection to NATS is closed")
		}),
		nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
			s.log.Error(err, "Queue: error")
		}),
	}

	if tlsConfig != nil {
		options = append(options, nats.Secure(tlsConfig))
	}

	var lastErr error

	for attempt := 1; attempt <= retry.MaxRetries; attempt++ {
		conn, err := nats.Connect(strings.Join(queueCfg.Addr, ","), options...)
		if err == nil {
			s.log.Info("Connected to NATS", "url", conn.ConnectedUrlRedacted())
			s.markHealth(true)

			return conn, nil
		}

		lastErr = err
		s.log.Error(err, "NATS connection attempt failed", "attempt", attempt, "max_retries", retry.MaxRetries)

		if attempt < retry.MaxRetries && !sleep(ctx, retry.Delay()) {
			return nil, ctx.Err()
		}
	}

	return nil, fmt.Errorf("all %d NATS connection attempts failed: %w", retry.MaxRetries, lastErr)
}

// ensureStreams creates the streams and consumer only when missing, so apigw stays the owner of their settings.
func (s *Service) ensureStreams(ctx context.Context, js jetstream.JetStream) (jetstream.Consumer, error) {
	for _, stream := range []struct{ name, subject string }{
		{"seal_stream", "SEAL"},
		{"cache_stream", "CACHE"},
	} {
		if _, err := js.Stream(ctx, stream.name); err == nil {
			continue
		} else if !errors.Is(err, jetstream.ErrStreamNotFound) {
			return nil, fmt.Errorf("lookup stream %s: %w", stream.name, err)
		}

		s.log.Info("Creating JetStream stream", "name", stream.name)

		if _, err := js.CreateStream(ctx, jetstream.StreamConfig{
			Name:      stream.name,
			Subjects:  []string{stream.subject},
			Retention: jetstream.WorkQueuePolicy,
			NoAck:     false,
		}); err != nil {
			return nil, fmt.Errorf("create stream %s: %w", stream.name, err)
		}
	}

	consumer, err := js.Consumer(ctx, "seal_stream", "sealer")
	if err == nil {
		return consumer, nil
	}

	if !errors.Is(err, jetstream.ErrConsumerNotFound) {
		return nil, fmt.Errorf("lookup consumer sealer: %w", err)
	}

	s.log.Info("Creating JetStream consumer", "name", "sealer")

	consumer, err = js.CreateConsumer(ctx, "seal_stream", jetstream.ConsumerConfig{
		Name:          "sealer",
		Durable:       "sealer",
		AckPolicy:     jetstream.AckExplicitPolicy,
		FilterSubject: "SEAL",
		MaxDeliver:    5,
	})
	if err != nil {
		return nil, fmt.Errorf("create consumer sealer: %w", err)
	}

	return consumer, nil
}

// sleep waits for d and reports false if ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
