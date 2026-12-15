package queue

import (
	"context"
	"eduseal/pkg/helpers"
	"eduseal/pkg/logger"
	"eduseal/pkg/model"
	"eduseal/pkg/trace"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	jaegerPropagator "go.opentelemetry.io/contrib/propagators/jaeger"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
)

type fakeMsg struct {
	jetstream.Msg

	data    []byte
	headers nats.Header

	acked, naked, termed bool
	nakDelay             time.Duration
	inProgress           atomic.Int32
}

func (m *fakeMsg) Data() []byte         { return m.data }
func (m *fakeMsg) Headers() nats.Header { return m.headers }
func (m *fakeMsg) InProgress() error    { m.inProgress.Add(1); return nil }
func (m *fakeMsg) Ack() error           { m.acked = true; return nil }
func (m *fakeMsg) Term() error          { m.termed = true; return nil }
func (m *fakeMsg) Nak() error           { m.naked = true; return nil }
func (m *fakeMsg) NakWithDelay(delay time.Duration) error {
	m.naked, m.nakDelay = true, delay
	return nil
}

type fakePublisher struct {
	published []*nats.Msg
	err       error
}

func (p *fakePublisher) PublishMsg(_ context.Context, msg *nats.Msg, _ ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	if p.err != nil {
		return nil, p.err
	}

	p.published = append(p.published, msg)

	return &jetstream.PubAck{}, nil
}

type fakeSealer struct {
	calls  int
	failed int
	delay  time.Duration
	err    error
}

// Seal takes `delay`, always fails with `err` when it is set, and otherwise fails the first `failed` calls.
func (s *fakeSealer) Seal(_, _ string) (string, error) {
	time.Sleep(s.delay)

	s.calls++

	if s.err != nil {
		return "", s.err
	}

	if s.calls <= s.failed {
		return "", helpers.ErrSealFailed
	}

	return "sealed", nil
}

// fakeConsumer answers Info only. Any other method panics, as the embedded interface is nil.
type fakeConsumer struct {
	jetstream.Consumer

	info  *jetstream.ConsumerInfo
	err   error
	reads atomic.Int32
}

func (c *fakeConsumer) Info(context.Context) (*jetstream.ConsumerInfo, error) {
	c.reads.Add(1)

	return c.info, c.err
}

type fakeSession struct{ reopened int }

func (s *fakeSession) Reopen() error { s.reopened++; return nil }

func newService(sealer Sealer, session Session) *Service {
	cfg := &model.Cfg{Sealer: model.Sealer{SealRetry: model.Retry{MaxRetries: 3, RetryDelay: 0.001}}}

	// Tracing is off, as it is when common.tracing.enabled is false.
	return &Service{
		cfg:     cfg,
		log:     logger.NewSimple("test"),
		tracer:  trace.NewDisabled(logger.NewSimple("test")),
		sealer:  sealer,
		session: session,
		backend: "test_backend",
	}
}

// newRecordingTracer returns a tracer that keeps its spans, and sets the propagator that the services set.
func newRecordingTracer() (*trace.Client, *tracetest.SpanRecorder) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))

	otel.SetTextMapPropagator(jaegerPropagator.Jaeger{})

	return &trace.Client{TP: provider, Tracer: provider.Tracer("test")}, recorder
}

func newMsg(t *testing.T) *fakeMsg {
	t.Helper()

	data, err := json.Marshal(model.SealRequest{TransactionID: "tx-1", Data: "pdf"})
	require.NoError(t, err)

	return &fakeMsg{data: data, headers: nats.Header{"Nats-Msg-Id": {"tx-1"}}}
}

func TestHandle(t *testing.T) {
	t.Run("success publishes to CACHE and acks", func(t *testing.T) {
		session := &fakeSession{}
		service := newService(&fakeSealer{}, session)
		msg, js := newMsg(t), &fakePublisher{}

		require.NoError(t, service.handle(t.Context(), js, msg))

		require.Len(t, js.published, 1)
		assert.Equal(t, "CACHE", js.published[0].Subject)
		assert.Equal(t, "tx-1", js.published[0].Header.Get("Nats-Msg-Id"))

		var got model.SealReply
		require.NoError(t, json.Unmarshal(js.published[0].Data, &got))
		assert.Equal(t, model.SealReply{TransactionID: "tx-1", Data: "sealed", SealerBackend: "test_backend"}, got)

		assert.True(t, msg.acked)
		assert.False(t, msg.naked)
		assert.Zero(t, session.reopened)
	})

	t.Run("retries and reopens the session, then succeeds", func(t *testing.T) {
		sealer, session := &fakeSealer{failed: 2}, &fakeSession{}
		service := newService(sealer, session)
		msg, js := newMsg(t), &fakePublisher{}

		require.NoError(t, service.handle(t.Context(), js, msg))

		assert.Equal(t, 3, sealer.calls)
		assert.Equal(t, 2, session.reopened)
		assert.True(t, msg.acked)
		assert.Len(t, js.published, 1)
	})

	t.Run("all attempts fail: nak and publish nothing", func(t *testing.T) {
		session := &fakeSession{}
		service := newService(&fakeSealer{failed: 99}, session)
		msg, js := newMsg(t), &fakePublisher{}

		require.NoError(t, service.handle(t.Context(), js, msg))

		assert.True(t, msg.naked)
		assert.False(t, msg.acked)
		assert.Empty(t, js.published)
		assert.Equal(t, 3, session.reopened, "after each attempt, the last one too")
	})

	t.Run("with one attempt a failed seal still reopens the session for the next delivery", func(t *testing.T) {
		sealer, session := &fakeSealer{failed: 99}, &fakeSession{}
		service := newService(sealer, session)
		service.cfg.Sealer.SealRetry.MaxRetries = 1
		msg, js := newMsg(t), &fakePublisher{}

		require.NoError(t, service.handle(t.Context(), js, msg))

		assert.Equal(t, 1, sealer.calls)
		assert.Equal(t, 1, session.reopened)
		assert.True(t, msg.naked)
		assert.Empty(t, js.published)
	})

	t.Run("a pdf that cannot be sealed is answered with its error, once", func(t *testing.T) {
		for _, inputErr := range []*helpers.Error{
			helpers.ErrNotBase64,
			helpers.ErrInvalidPDF,
			helpers.ErrEncryptedPDF,
			helpers.ErrNoInfoDictionary,
			helpers.ErrAlreadySigned,
			helpers.ErrUnsupportedPDF,
		} {
			t.Run(inputErr.Title, func(t *testing.T) {
				sealer, session := &fakeSealer{err: fmt.Errorf("%w: %w", inputErr, errors.New("detail"))}, &fakeSession{}
				service := newService(sealer, session)
				msg, js := newMsg(t), &fakePublisher{}

				require.NoError(t, service.handle(t.Context(), js, msg))

				assert.Equal(t, 1, sealer.calls, "no retry")
				assert.Zero(t, session.reopened, "the session is fine")
				assert.True(t, msg.acked)
				assert.False(t, msg.naked)

				require.Len(t, js.published, 1)
				assert.Equal(t, "CACHE", js.published[0].Subject)
				assert.Equal(t, "tx-1", js.published[0].Header.Get("Nats-Msg-Id"))

				var got model.SealReply
				require.NoError(t, json.Unmarshal(js.published[0].Data, &got))
				assert.Equal(t, model.SealReply{TransactionID: "tx-1", Error: inputErr.Title, SealerBackend: "test_backend"}, got)
			})
		}
	})

	t.Run("error reply that cannot be published naks the message", func(t *testing.T) {
		service := newService(&fakeSealer{err: helpers.ErrInvalidPDF}, &fakeSession{})
		msg, js := newMsg(t), &fakePublisher{err: errors.New("nats down")}

		require.Error(t, service.handle(t.Context(), js, msg))

		assert.True(t, msg.naked)
		assert.False(t, msg.acked)
	})

	t.Run("publish failure naks the message", func(t *testing.T) {
		service := newService(&fakeSealer{}, &fakeSession{})
		msg, js := newMsg(t), &fakePublisher{err: errors.New("nats down")}

		require.Error(t, service.handle(t.Context(), js, msg))

		assert.True(t, msg.naked)
		assert.False(t, msg.acked)
	})

	t.Run("malformed json is terminated", func(t *testing.T) {
		service := newService(&fakeSealer{}, &fakeSession{})
		msg := &fakeMsg{data: []byte("{not json"), headers: nats.Header{}}

		require.NoError(t, service.handle(t.Context(), &fakePublisher{}, msg))

		assert.True(t, msg.termed)
		assert.False(t, msg.naked)
	})

	t.Run("message is kept in progress for the whole seal", func(t *testing.T) {
		service := newService(&fakeSealer{delay: 100 * time.Millisecond}, &fakeSession{})
		service.heartbeat = 10 * time.Millisecond

		msg, js := newMsg(t), &fakePublisher{}

		require.NoError(t, service.handle(t.Context(), js, msg))

		assert.True(t, msg.acked)
		// One report at the start, then one per heartbeat while the seal runs.
		assert.GreaterOrEqual(t, msg.inProgress.Load(), int32(5))
	})

	t.Run("the heartbeat follows the consumer that apigw changed after start", func(t *testing.T) {
		service := newService(&fakeSealer{}, &fakeSession{})

		// The sealer started first and saw the default ack wait.
		service.heartbeat = 10 * time.Second

		consumer := &fakeConsumer{info: &jetstream.ConsumerInfo{Config: jetstream.ConsumerConfig{
			AckWait: 30 * time.Second,
			BackOff: []time.Duration{600 * time.Millisecond, time.Second},
		}}}
		service.consumer = consumer

		service.refreshHeartbeat(t.Context())

		assert.Equal(t, int32(1), consumer.reads.Load())
		assert.Equal(t, 200*time.Millisecond, service.heartbeat)
	})

	t.Run("handle does not read the consumer before its first report", func(t *testing.T) {
		service := newService(&fakeSealer{}, &fakeSession{})
		service.heartbeat = 10 * time.Second

		// Run reads the settings before it fetches. handle must not, as that read would delay the first report.
		consumer := &fakeConsumer{info: &jetstream.ConsumerInfo{}}
		service.consumer = consumer

		msg := newMsg(t)

		require.NoError(t, service.handle(t.Context(), &fakePublisher{}, msg))

		assert.Zero(t, consumer.reads.Load())
		assert.GreaterOrEqual(t, msg.inProgress.Load(), int32(1))
	})

	t.Run("a consumer that cannot be read keeps the last heartbeat", func(t *testing.T) {
		service := newService(&fakeSealer{}, &fakeSession{})
		service.heartbeat = 10 * time.Second
		service.consumer = &fakeConsumer{err: errors.New("nats down")}

		service.refreshHeartbeat(t.Context())

		assert.Equal(t, 10*time.Second, service.heartbeat)
	})

	t.Run("message after close is nacked, not sealed", func(t *testing.T) {
		sealer := &fakeSealer{}
		service := newService(sealer, &fakeSession{})
		service.closed.Store(true)

		msg, js := newMsg(t), &fakePublisher{}

		require.NoError(t, service.handle(t.Context(), js, msg))

		assert.True(t, msg.naked)
		assert.Zero(t, sealer.calls)
		assert.Empty(t, js.published)
	})
}

func TestHandleTracing(t *testing.T) {
	spanContextOf := func(header nats.Header) oteltrace.SpanContext {
		return oteltrace.SpanContextFromContext(trace.ExtractHeader(t.Context(), header))
	}

	t.Run("spans continue the trace of the request and the reply carries it on", func(t *testing.T) {
		tracer, recorder := newRecordingTracer()

		service := newService(&fakeSealer{failed: 2}, &fakeSession{})
		service.tracer = tracer

		// What apigw does: start a span and put its context in the header of the request.
		parentCtx, parent := tracer.Start(t.Context(), "apigw")

		msg, js := newMsg(t), &fakePublisher{}
		trace.InjectHeader(parentCtx, msg.headers)

		require.NoError(t, service.handle(t.Context(), js, msg))
		parent.End()

		var handle sdktrace.ReadOnlySpan

		var seals []sdktrace.ReadOnlySpan

		for _, span := range recorder.Ended() {
			switch span.Name() {
			case "sealer:handle":
				handle = span
			case "sealer:seal":
				seals = append(seals, span)
			}
		}

		require.NotNil(t, handle, "no span for the message")
		assert.Equal(t, parent.SpanContext().TraceID(), handle.SpanContext().TraceID())
		assert.Equal(t, parent.SpanContext().SpanID(), handle.Parent().SpanID(), "the span must be a child of the span of apigw")
		assert.Contains(t, handle.Attributes(), attribute.String("transaction_id", "tx-1"))

		// One span per attempt, so that the retries are visible: two failed and one succeeded.
		require.Len(t, seals, 3)
		assert.Equal(t, codes.Error, seals[0].Status().Code)
		assert.Equal(t, codes.Error, seals[1].Status().Code)
		assert.Equal(t, codes.Unset, seals[2].Status().Code)

		for _, span := range seals {
			assert.Equal(t, handle.SpanContext().SpanID(), span.Parent().SpanID())
		}

		// The reply is a child of the span of the sealer, so that apigw continues the same trace.
		require.Len(t, js.published, 1)

		reply := spanContextOf(js.published[0].Header)
		assert.Equal(t, parent.SpanContext().TraceID(), reply.TraceID())
		assert.Equal(t, handle.SpanContext().SpanID(), reply.SpanID())
	})

	t.Run("a rejected pdf marks the span", func(t *testing.T) {
		tracer, recorder := newRecordingTracer()

		service := newService(&fakeSealer{err: helpers.ErrAlreadySigned}, &fakeSession{})
		service.tracer = tracer

		require.NoError(t, service.handle(t.Context(), &fakePublisher{}, newMsg(t)))

		for _, span := range recorder.Ended() {
			if span.Name() == "sealer:handle" {
				assert.Equal(t, codes.Error, span.Status().Code)
				assert.Equal(t, "rejected: already_signed", span.Status().Description)

				return
			}
		}

		t.Fatal("no span for the message")
	})

	t.Run("with tracing off the trace of the request is not cut", func(t *testing.T) {
		tracer, _ := newRecordingTracer()

		parentCtx, parent := tracer.Start(t.Context(), "apigw")
		defer parent.End()

		service := newService(&fakeSealer{}, &fakeSession{})

		msg, js := newMsg(t), &fakePublisher{}
		trace.InjectHeader(parentCtx, msg.headers)

		require.NoError(t, service.handle(t.Context(), js, msg))
		require.Len(t, js.published, 1)

		assert.Equal(t, parent.SpanContext().TraceID(), spanContextOf(js.published[0].Header).TraceID(),
			"a sealer that does not export spans must still hand the trace on, or the trace of apigw ends there")
	})

	t.Run("a request without trace context starts no trace", func(t *testing.T) {
		service := newService(&fakeSealer{}, &fakeSession{})
		js := &fakePublisher{}

		require.NoError(t, service.handle(t.Context(), js, newMsg(t)))
		require.Len(t, js.published, 1)

		assert.False(t, spanContextOf(js.published[0].Header).IsValid())
	})
}

func TestHeartbeatInterval(t *testing.T) {
	info := func(ackWait time.Duration, backOff ...time.Duration) *jetstream.ConsumerInfo {
		return &jetstream.ConsumerInfo{Config: jetstream.ConsumerConfig{AckWait: ackWait, BackOff: backOff}}
	}

	t.Run("backoff replaces ack wait", func(t *testing.T) {
		got := heartbeatInterval(info(30*time.Second, 600*time.Millisecond, time.Second, 2*time.Second))
		assert.Equal(t, 200*time.Millisecond, got)
	})

	t.Run("ack wait without backoff", func(t *testing.T) {
		assert.Equal(t, 10*time.Second, heartbeatInterval(info(30*time.Second)))
	})

	t.Run("unknown deadline uses the default", func(t *testing.T) {
		assert.Equal(t, defaultHeartbeat, heartbeatInterval(nil))
		assert.Equal(t, defaultHeartbeat, heartbeatInterval(info(0)))
	})
}

func TestDrainConn(t *testing.T) {
	t.Run("returns only when the connection is closed", func(t *testing.T) {
		var closed atomic.Bool

		drained := make(chan struct{})
		done := make(chan error, 1)

		go func() {
			done <- drainConn(t.Context(), func() error { close(drained); return nil }, closed.Load)
		}()

		<-drained

		// The drain was started and the connection is still draining: the wait goes on.
		select {
		case err := <-done:
			t.Fatalf("returned while the connection was still draining: %v", err)
		case <-time.After(5 * drainPoll):
		}

		closed.Store(true)

		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("did not return after the connection closed")
		}
	})

	t.Run("gives up when ctx ends", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()

		err := drainConn(ctx, func() error { return nil }, func() bool { return false })

		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("a drain that cannot start is an error", func(t *testing.T) {
		err := drainConn(t.Context(), func() error { return nats.ErrConnectionClosed }, func() bool { return true })

		require.ErrorIs(t, err, nats.ErrConnectionClosed)
	})
}

func TestClose(t *testing.T) {
	t.Run("waits for the seal in progress and gives up when ctx ends", func(t *testing.T) {
		service := newService(&fakeSealer{}, &fakeSession{})

		// Hold the lock like a seal in progress.
		service.handling.Lock()
		defer service.handling.Unlock()

		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()

		require.ErrorIs(t, service.Close(ctx), context.DeadlineExceeded)
		assert.True(t, service.closed.Load())
	})

	t.Run("a Close that gave up does not leave the lock held", func(t *testing.T) {
		service := newService(&fakeSealer{}, &fakeSession{})

		service.handling.Lock()

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()

		require.ErrorIs(t, service.Close(ctx), context.DeadlineExceeded)

		// The seal ends after Close gave up. The next message must not wait for a lock that nobody holds.
		service.handling.Unlock()

		msg := newMsg(t)
		done := make(chan error, 1)

		go func() { done <- service.handle(t.Context(), &fakePublisher{}, msg) }()

		select {
		case err := <-done:
			require.NoError(t, err)
			assert.True(t, msg.naked, "the service is closed, so the message is nacked")
		case <-time.After(2 * time.Second):
			t.Fatal("handle is blocked on a lock that nobody holds")
		}
	})
}
