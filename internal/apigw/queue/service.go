// Package queue publishes seal requests to NATS and stores sealed documents from it.
package queue

import (
	"context"
	"crypto/tls"
	"eduseal/pkg/certreloader"
	"eduseal/pkg/helpers"
	"eduseal/pkg/kv"
	"eduseal/pkg/logger"
	"eduseal/pkg/model"
	"eduseal/pkg/trace"
	"fmt"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Service is the queue service object
type Service struct {
	log          *logger.Log
	cfg          *model.Cfg
	conn         *nats.Conn
	js           jetstream.JetStream
	kv           *kv.Client
	probeStore   *model.ProbeStore
	statusTick   *time.Ticker
	tp           *trace.Client
	certReloader *certreloader.Client

	Seal  *sealQueue
	Cache *cacheQueue
}

// New creates a new queue service
func New(ctx context.Context, kvClient *kv.Client, tp *trace.Client, cfg *model.Cfg, log *logger.Log) (*Service, error) {
	s := &Service{
		log:        log,
		cfg:        cfg,
		kv:         kvClient,
		probeStore: &model.ProbeStore{},
		statusTick: time.NewTicker(10 * time.Second),
		tp:         tp,
	}

	if err := s.connect(); err != nil {
		return nil, err
	}

	var err error

	s.js, err = jetstream.New(s.conn)
	if err != nil {
		_ = s.Close(ctx)
		return nil, fmt.Errorf("jetstream: %w", err)
	}

	s.probe()

	s.Cache, err = newCacheQueue(ctx, s)
	if err != nil {
		_ = s.Close(ctx)
		return nil, fmt.Errorf("cache queue: %w", err)
	}

	s.Seal, err = newSealQueue(ctx, s)
	if err != nil {
		_ = s.Close(ctx)
		return nil, fmt.Errorf("seal queue: %w", err)
	}

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.statusTick.C:
				s.log.Info("Checking status")
				s.probe()
			}
		}
	}()

	s.log.Info("Started")

	return s, nil
}

func (s *Service) connect() error {
	servers := strings.Join(s.cfg.Common.Queue.Addr, ",")

	s.log.Info("Connecting to NATS", "servers", servers)

	opts := []nats.Option{
		nats.Timeout(2 * time.Second),
		nats.MaxReconnects(100),
		nats.RetryOnFailedConnect(true),
		nats.ReconnectWait(2 * time.Second),
		nats.Name("apigw"),
		nats.UserInfo(s.cfg.Common.Queue.Username, s.cfg.Common.Queue.Password),
	}

	tlsCfg := s.cfg.Common.Queue.TLS

	if tlsCfg.Enabled {
		tlsConfig := &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: tlsCfg.ServerName,
		}

		if tlsCfg.RootCAPath != "" {
			pool, err := helpers.LoadCertPool(tlsCfg.RootCAPath)
			if err != nil {
				return fmt.Errorf("queue root CA: %w", err)
			}

			tlsConfig.RootCAs = pool
		}

		if tlsCfg.CertFilePath != "" {
			reloader, err := certreloader.New(tlsCfg.CertFilePath, tlsCfg.KeyFilePath, s.log)
			if err != nil {
				return fmt.Errorf("queue cert reloader: %w", err)
			}

			s.certReloader = reloader
			tlsConfig.GetClientCertificate = reloader.GetClientCertificate
		}

		opts = append(opts, nats.Secure(tlsConfig))
	}

	conn, err := nats.Connect(servers, opts...)
	if err != nil {
		s.closeCertReloader()
		return fmt.Errorf("connect to NATS: %w", err)
	}

	s.conn = conn

	return nil
}

func (s *Service) probe() {
	probe := &model.Probe{
		Name:          "queue/nats",
		Healthy:       s.conn.IsConnected(),
		Message:       "Not connected",
		LastCheckedTS: time.Now(),
	}

	if probe.Healthy {
		probe.Message = "Connected"
	}

	s.probeStore.Store(probe)
}

// Status returns the status of the queue connection
func (s *Service) Status(ctx context.Context) *model.Probe {
	_, span := s.tp.Start(ctx, "queue:Status")
	defer span.End()

	return s.probeStore.Load()
}

func (s *Service) closeCertReloader() {
	if s.certReloader != nil {
		s.certReloader.Close()
		s.certReloader = nil
	}
}

// Close closes the queue service
func (s *Service) Close(_ context.Context) error {
	s.statusTick.Stop()

	if s.Cache != nil {
		s.Cache.close()
	}

	s.closeCertReloader()
	s.conn.Close()
	s.log.Info("Closed")

	return nil
}
