package helpers

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDrainConn(t *testing.T) {
	t.Run("returns only when the connection is closed", func(t *testing.T) {
		var closed atomic.Bool

		drained := make(chan struct{})
		done := make(chan error, 1)

		go func() {
			done <- DrainConn(t.Context(), func() error { close(drained); return nil }, closed.Load)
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

		err := DrainConn(ctx, func() error { return nil }, func() bool { return false })

		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("a drain that cannot start is an error", func(t *testing.T) {
		err := DrainConn(t.Context(), func() error { return nats.ErrConnectionClosed }, func() bool { return true })

		assert.ErrorIs(t, err, nats.ErrConnectionClosed)
	})
}
