package queue

import (
	"context"
	"eduseal/pkg/helpers"
	"eduseal/pkg/logger"
	"eduseal/pkg/model"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeMsg struct {
	jetstream.Msg

	data    []byte
	headers nats.Header

	acked, naked, termed bool
	nakDelay             time.Duration
}

func (m *fakeMsg) Data() []byte         { return m.data }
func (m *fakeMsg) Headers() nats.Header { return m.headers }
func (m *fakeMsg) InProgress() error    { return nil }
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
}

// Seal fails the first `failed` calls.
func (s *fakeSealer) Seal(_, _ string) (string, error) {
	s.calls++
	if s.calls <= s.failed {
		return "", helpers.ErrSealFailed
	}

	return "sealed", nil
}

type fakeSession struct{ reopened int }

func (s *fakeSession) Reopen() error { s.reopened++; return nil }

func newService(sealer Sealer, session Session) *Service {
	cfg := &model.Cfg{Sealer: model.Sealer{SealRetry: model.Retry{MaxRetries: 3, RetryDelay: 0.001}}}

	return &Service{
		cfg:     cfg,
		log:     logger.NewSimple("test"),
		sealer:  sealer,
		session: session,
		backend: "test_backend",
	}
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
		assert.Equal(t, 2, session.reopened)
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
}
