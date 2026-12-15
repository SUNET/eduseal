package queue

import (
	"context"
	"eduseal/pkg/logger"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeConsumeContext records how the consumer was ended. closed is closed by the test, like the library closes it once
// the callbacks of the messages that were taken are done.
type fakeConsumeContext struct {
	jetstream.ConsumeContext

	drained atomic.Bool
	stopped atomic.Bool
	closed  chan struct{}
}

func newFakeConsumeContext() *fakeConsumeContext {
	return &fakeConsumeContext{closed: make(chan struct{})}
}

func (c *fakeConsumeContext) Drain()                  { c.drained.Store(true) }
func (c *fakeConsumeContext) Stop()                   { c.stopped.Store(true) }
func (c *fakeConsumeContext) Closed() <-chan struct{} { return c.closed }

func TestCacheQueueClose(t *testing.T) {
	t.Run("drains the consumer and waits for its callbacks", func(t *testing.T) {
		consumer := newFakeConsumeContext()
		queue := &cacheQueue{log: logger.NewSimple("test"), consumerContext: consumer}

		done := make(chan error, 1)

		go func() { done <- queue.close(t.Context()) }()

		// A callback is still saving a document: Close must not return.
		select {
		case err := <-done:
			t.Fatalf("returned before the callbacks were done: %v", err)
		case <-time.After(100 * time.Millisecond):
		}

		assert.True(t, consumer.drained.Load(), "the consumer is drained, so the buffered messages are processed")
		assert.False(t, consumer.stopped.Load(), "Stop would throw the buffered messages away")

		close(consumer.closed)

		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("did not return after the callbacks were done")
		}
	})

	t.Run("gives up when ctx ends", func(t *testing.T) {
		consumer := newFakeConsumeContext()
		queue := &cacheQueue{log: logger.NewSimple("test"), consumerContext: consumer}

		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()

		err := queue.close(ctx)

		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.True(t, consumer.drained.Load())
	})
}
