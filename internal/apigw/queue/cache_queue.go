package queue

import (
	"context"
	"eduseal/pkg/logger"
	"eduseal/pkg/model"
	"eduseal/pkg/trace"
	"encoding/json"
	"fmt"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel/codes"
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

	// The reply carries the trace context of the sealer, so the whole request shows up as one trace.
	ctx, span := q.service.tp.Start(trace.ExtractHeader(ctx, msg.Headers()), "queue:cache:handle")
	defer span.End()

	reply := &model.SealReply{}
	if err := json.Unmarshal(msg.Data(), reply); err != nil {
		q.log.Error(err, "Failed to unmarshal")
		span.SetStatus(codes.Error, "malformed seal reply")
		q.nak(msg)

		return
	}

	// A reply with an error holds no document. The caller gets the error when it fetches the document.
	if err := q.service.kv.Doc.SaveSigned(ctx, &model.Document{
		TransactionID: reply.TransactionID,
		Data:          reply.Data,
		SealerBackend: reply.SealerBackend,
		Error:         reply.Error,
	}); err != nil {
		q.log.Error(err, "Failed to cache signed document")
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to cache the document")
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

// close stops the consumer from taking new messages and waits until the callback of every message that it has
// already taken is done, or until ctx ends. Stop would throw the buffered messages away and not wait for the callback
// that is running, so the acknowledgement of a document that is being saved could be lost. Each message that is
// thrown away has also been delivered once, and a message is delivered a limited number of times.
func (q *cacheQueue) close(ctx context.Context) error {
	q.log.Debug("Closing")

	return drainConsumer(ctx, q.consumerContext)
}

// drainConsumer drains the consumer and waits for it to be closed, which is when its callbacks are done.
func drainConsumer(ctx context.Context, consumer jetstream.ConsumeContext) error {
	consumer.Drain()

	select {
	case <-consumer.Closed():
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for the cache consumer: %w", ctx.Err())
	}
}
