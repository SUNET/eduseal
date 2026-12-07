package queue

import (
	"context"
	"eduseal/pkg/logger"
	"eduseal/pkg/model"
	"encoding/json"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

type cacheQueue struct {
	service         *Service
	log             *logger.Log
	consumerContext jetstream.ConsumeContext
}

func newCacheQueue(ctx context.Context, service *Service) (*cacheQueue, error) {
	q := &cacheQueue{
		service: service,
		log:     service.log.New("cache"),
	}

	consumer, err := q.createStream(ctx)
	if err != nil {
		return nil, err
	}

	q.consumerContext, err = consumer.Consume(func(msg jetstream.Msg) { q.handle(ctx, msg) })
	if err != nil {
		return nil, err
	}

	q.log.Info("Started")

	return q, nil
}

func (q *cacheQueue) createStream(ctx context.Context) (jetstream.Consumer, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// The cluster needs a moment before a new stream accepts its replicas.
	time.Sleep(3 * time.Second)

	stream, err := q.service.js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:      "cache_stream",
		Subjects:  []string{"CACHE"},
		Retention: jetstream.WorkQueuePolicy,
		NoAck:     false,
		Replicas:  q.service.cfg.Common.Queue.StreamReplicas,
	})
	if err != nil {
		return nil, err
	}

	return stream.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
		Name:          "cacher",
		Durable:       "cacher",
		AckPolicy:     jetstream.AckExplicitPolicy,
		FilterSubject: "CACHE",
		MaxDeliver:    5,
		BackOff:       []time.Duration{500 * time.Millisecond, 1 * time.Second, 2 * time.Second, 3 * time.Second},
	})
}

func (q *cacheQueue) handle(ctx context.Context, msg jetstream.Msg) {
	if err := msg.InProgress(); err != nil {
		q.log.Error(err, "Failed to mark message in progress")
		return
	}

	q.log.Info("Received message", "subject", msg.Subject(), "transaction_id", msg.Headers().Get("Nats-Msg-Id"))

	document := &model.Document{}
	if err := json.Unmarshal(msg.Data(), document); err != nil {
		q.log.Error(err, "Failed to unmarshal")
		q.nak(msg)

		return
	}

	if err := q.service.kv.Doc.SaveSigned(ctx, &model.Document{
		TransactionID: document.TransactionID,
		Data:          document.Data,
		SealerBackend: document.SealerBackend,
	}); err != nil {
		q.log.Error(err, "Failed to cache signed document")
		q.nak(msg)

		return
	}

	if err := msg.Ack(); err != nil {
		q.log.Error(err, "Failed to Ack message")
	}
}

func (q *cacheQueue) nak(msg jetstream.Msg) {
	if err := msg.Nak(); err != nil {
		q.log.Error(err, "Failed to Nack message")
	}
}

func (q *cacheQueue) close() {
	q.consumerContext.Stop()
	q.log.Debug("Closing")
}
