package queue

import (
	"context"
	"eduseal/pkg/logger"
	"eduseal/pkg/trace"
	"time"

	"go.opentelemetry.io/otel/codes"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

type sealQueue struct {
	service *Service
	log     *logger.Log
}

func newSealQueue(ctx context.Context, service *Service) (*sealQueue, error) {
	q := &sealQueue{
		service: service,
		log:     service.log.New("seal"),
	}

	if err := q.createStream(ctx); err != nil {
		return nil, err
	}

	q.log.Info("Started")

	return q, nil
}

// Publish publishes a message to the seal queue, retrying on failure
func (q *sealQueue) Publish(ctx context.Context, payload []byte, transactionID string) error {
	ctx, span := q.service.tp.Start(ctx, "queue:seal:Publish")
	defer span.End()

	q.log.Info("Publishing", "transaction_id", transactionID)

	const maxRetries = 3

	var lastErr error

	// The sealer continues the trace from this span.
	header := nats.Header{"Nats-Msg-Id": {transactionID}}
	trace.InjectHeader(ctx, header)

	for attempt := 1; attempt <= maxRetries; attempt++ {
		publishCtx, cancel := context.WithTimeout(ctx, 2*time.Second)

		ack, err := q.service.js.PublishMsg(publishCtx, &nats.Msg{
			Subject: "SEAL",
			Header:  header,
			Data:    payload,
		})

		cancel()

		if err == nil {
			q.log.Debug("Published", "transaction_id", transactionID, "ack", ack, "attempt", attempt)
			return nil
		}

		lastErr = err
		q.log.Error(err, "Failed to publish, retrying", "transaction_id", transactionID, "attempt", attempt, "max_retries", maxRetries)

		if attempt < maxRetries {
			select {
			case <-ctx.Done():
				span.SetStatus(codes.Error, ctx.Err().Error())
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}
	}

	span.SetStatus(codes.Error, lastErr.Error())
	q.log.Error(lastErr, "Failed to publish after all retries", "transaction_id", transactionID)

	return lastErr
}

func (q *sealQueue) createStream(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	stream, err := q.service.js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:      "seal_stream",
		Subjects:  []string{"SEAL"},
		Retention: jetstream.WorkQueuePolicy,
		NoAck:     false,
		Replicas:  q.service.cfg.Common.Queue.StreamReplicas,
	})
	if err != nil {
		return err
	}

	_, err = stream.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
		Name:          "sealer",
		Durable:       "sealer",
		AckPolicy:     jetstream.AckExplicitPolicy,
		FilterSubject: "SEAL",
		MaxDeliver:    5,
		BackOff:       []time.Duration{500 * time.Millisecond, 1 * time.Second, 2 * time.Second, 3 * time.Second},
	})

	return err
}
