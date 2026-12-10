package runner

import (
	"context"
	"sync"
)

// CommitGate serializes publication with acceptance of a stop event. The event
// loop must call Stop BEFORE reducing TERM/INT/expiry to Stopping. Stop waits for
// an already-entered commit; it does not claim to interrupt a filesystem syscall.
// Expensive validation belongs outside the gate; only the final commit belongs
// inside. Unavailable storage still requires the external watchdog/recovery path.
type CommitGate struct {
	mu      sync.Mutex
	stopped bool
}

func (g *CommitGate) Commit(fn func() error) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped {
		return context.Canceled
	}
	return fn()
}
func (g *CommitGate) Stop() { g.mu.Lock(); defer g.mu.Unlock(); g.stopped = true }
