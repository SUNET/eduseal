package helpers

import (
	"context"
	"fmt"
	"time"
)

// drainPoll is how often DrainConn looks at the connection while it drains.
const drainPoll = 20 * time.Millisecond

// DrainConn starts the drain of a NATS connection and waits until the connection is closed. Drain only starts the
// drain, which goes on in the background, so a process that exits when Drain returns can lose the acknowledgement of
// the last request. That request is then delivered again after the restart. The wait ends when ctx does, and the drain
// then goes on without it.
//
// drain and isClosed are the Drain and IsClosed methods of the connection.
func DrainConn(ctx context.Context, drain func() error, isClosed func() bool) error {
	if err := drain(); err != nil {
		return fmt.Errorf("nats drain: %w", err)
	}

	ticker := time.NewTicker(drainPoll)
	defer ticker.Stop()

	for !isClosed() {
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for nats drain: %w", ctx.Err())
		case <-ticker.C:
		}
	}

	return nil
}
