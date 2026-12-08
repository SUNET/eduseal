// Package queue consumes seal requests from NATS JetStream and publishes sealed documents.
package queue

import (
	"context"
	"eduseal/pkg/certreloader"
	"eduseal/pkg/helpers"
	"eduseal/pkg/logger"
	"eduseal/pkg/model"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Sealer seals one document.
type Sealer interface {
	Seal(transactionID, data string) (string, error)
}

// Session can rebuild a broken PKCS#11 session.
type Session interface {
	Reopen() error
}

type publisher interface {
	PublishMsg(ctx context.Context, msg *nats.Msg, opts ...jetstream.PublishOpt) (*jetstream.PubAck, error)
}

// defaultHeartbeat is used when the consumer reports no acknowledgement deadline.
const defaultHeartbeat = 250 * time.Millisecond

// Service pulls one seal request at a time.
type Service struct {
	cfg      *model.Cfg
	log      *logger.Log
	sealer   Sealer
	session  Session
	backend  string
	conn     *nats.Conn
	js       jetstream.JetStream
	consumer jetstream.Consumer
	reloader *certreloader.Client

	// heartbeat is how often a message in progress is reported to the server.
	heartbeat time.Duration

	// handling is held while one message is sealed. Close takes it to wait for that seal.
	handling sync.Mutex
	closed   atomic.Bool
}

// New connects to NATS and makes sure the streams and the consumer exist. backend is reported in every reply.
func New(ctx context.Context, cfg *model.Cfg, sealer Sealer, session Session, backend string, log *logger.Log) (*Service, error) {
	s := &Service{
		cfg:     cfg,
		log:     log.New("queue"),
		sealer:  sealer,
		session: session,
		backend: backend,
	}

	reloader, tlsConfig, err := s.tlsConfig()
	if err != nil {
		return nil, err
	}

	s.reloader = reloader

	s.conn, err = s.connect(ctx, tlsConfig)
	if err != nil {
		s.closeReloader()
		return nil, err
	}

	s.js, err = jetstream.New(s.conn)
	if err != nil {
		s.conn.Close()
		s.closeReloader()

		return nil, fmt.Errorf("jetstream: %w", err)
	}

	s.consumer, err = s.ensureStreams(ctx, s.js)
	if err != nil {
		s.conn.Close()
		s.closeReloader()

		return nil, err
	}

	s.heartbeat = heartbeatInterval(s.consumer.CachedInfo())

	s.log.Info("Started", "heartbeat", s.heartbeat.String())

	return s, nil
}

// Close waits for the seal in progress, then drains the NATS connection and stops the certificate reloader.
// The caller must not close the HSM before Close returns. A message fetched after Close is nacked, not sealed.
// If ctx ends first, Close returns an error and leaves the connection open.
func (s *Service) Close(ctx context.Context) error {
	defer s.markHealth(false)

	s.closed.Store(true)

	locked := make(chan struct{})

	go func() {
		s.handling.Lock()
		close(locked)
	}()

	select {
	case <-locked:
		defer s.handling.Unlock()
	case <-ctx.Done():
		return fmt.Errorf("wait for seal in progress: %w", ctx.Err())
	}

	defer s.closeReloader()

	if err := s.conn.Drain(); err != nil {
		return fmt.Errorf("nats drain: %w", err)
	}

	return nil
}

func (s *Service) closeReloader() {
	if s.reloader == nil {
		return
	}

	if err := s.reloader.Close(); err != nil {
		s.log.Error(err, "failed to close certificate reloader")
	}
}

// heartbeatInterval returns a third of the shortest time the server waits for an acknowledgement,
// so a message in progress is reported well before the server redelivers it.
// When BackOff is set, the server uses it instead of AckWait.
func heartbeatInterval(info *jetstream.ConsumerInfo) time.Duration {
	if info == nil {
		return defaultHeartbeat
	}

	shortest := info.Config.AckWait

	if len(info.Config.BackOff) > 0 {
		shortest = info.Config.BackOff[0]

		for _, wait := range info.Config.BackOff {
			shortest = min(shortest, wait)
		}
	}

	if shortest <= 0 {
		return defaultHeartbeat
	}

	return shortest / 3
}

// keepAlive reports msg as in progress now and then every s.heartbeat, until the returned function is called.
func (s *Service) keepAlive(msg jetstream.Msg, msgID string) (stop func()) {
	interval := s.heartbeat
	if interval <= 0 {
		interval = defaultHeartbeat
	}

	report := func() {
		// A message that is already acknowledged needs no more reports.
		if err := msg.InProgress(); err != nil && !errors.Is(err, jetstream.ErrMsgAlreadyAckd) {
			s.log.Error(err, "failed to mark message in progress", "msg_id", msgID)
		}
	}

	report()

	done := make(chan struct{})
	stopped := make(chan struct{})

	go func() {
		defer close(stopped)

		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				report()
			}
		}
	}()

	return func() {
		close(done)
		<-stopped
	}
}

// handle seals one message. An in-flight seal is never cancelled by ctx.
// The message is reported as in progress until handle returns, because the server redelivers it
// after the first BackOff step, which is shorter than one seal.
//
// A pdf that cannot be sealed is not retried, since another attempt gives the same answer and the
// HSM session is fine. The reason goes to the caller in the reply instead, as the title of the error.
func (s *Service) handle(ctx context.Context, js publisher, msg jetstream.Msg) error {
	s.handling.Lock()
	defer s.handling.Unlock()

	if s.closed.Load() {
		return msg.Nak()
	}

	msgID := msg.Headers().Get("Nats-Msg-Id")

	defer s.keepAlive(msg, msgID)()

	var req model.SealRequest
	if err := json.Unmarshal(msg.Data(), &req); err != nil {
		s.log.Error(err, "dropping malformed seal request", "msg_id", msgID)
		return msg.Term()
	}

	if msgID == "" {
		msgID = req.TransactionID
	}

	retry := s.cfg.Sealer.SealRetry

	var (
		sealed  string
		sealErr error
	)

	for attempt := 1; attempt <= retry.MaxRetries; attempt++ {
		s.log.Info("Seal attempt", "attempt", attempt, "max_retries", retry.MaxRetries, "msg_id", msgID)

		sealed, sealErr = s.sealer.Seal(req.TransactionID, req.Data)
		if sealErr == nil {
			break
		}

		s.log.Info("Seal attempt failed", "attempt", attempt, "error", sealErr.Error(), "msg_id", msgID)

		if helpers.InputError(sealErr) != nil || attempt == retry.MaxRetries {
			break
		}

		time.Sleep(retry.Delay())

		if err := s.session.Reopen(); err != nil {
			s.log.Error(err, "pkcs11 session re-init failed", "msg_id", msgID)
		}
	}

	reply := model.SealReply{
		TransactionID: req.TransactionID,
		SealerBackend: s.backend,
	}

	switch inputErr := helpers.InputError(sealErr); {
	case sealErr == nil:
		reply.Data = sealed
	case inputErr != nil:
		s.log.Info("Rejecting pdf", "reason", inputErr.Title, "msg_id", msgID)
		reply.Error = inputErr.Title
	default:
		s.log.Error(sealErr, "all seal attempts failed, nacking", "msg_id", msgID)
		return msg.NakWithDelay(retry.Delay())
	}

	payload, err := json.Marshal(reply)
	if err != nil {
		return errors.Join(err, msg.NakWithDelay(retry.Delay()))
	}

	publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	_, err = js.PublishMsg(publishCtx, &nats.Msg{
		Subject: "CACHE",
		Header:  nats.Header{"Nats-Msg-Id": {msgID}},
		Data:    payload,
	})
	if err == nil {
		err = msg.Ack()
	}

	if err != nil {
		s.log.Error(err, "failed to publish or ack sealed result", "msg_id", msgID)
		return errors.Join(err, msg.NakWithDelay(retry.Delay()))
	}

	return nil
}
