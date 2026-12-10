//go:build linux

package runner

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"coordinator/internal/lifecycle"
)

// NotifySignals converts process signals into latched-policy inputs. The caller
// supplies a receipt timestamp when delivering an event to the reducer. Cancelling
// the subscription restores the previous signal handling; it is not child cleanup.
func NotifySignals(ctx context.Context) <-chan lifecycle.EventType {
	signals := make(chan os.Signal, 2)
	out := make(chan lifecycle.EventType, 2)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		defer signal.Stop(signals)
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case sig := <-signals:
				kind := lifecycle.Terminate
				if sig == syscall.SIGINT {
					kind = lifecycle.Interrupt
				}
				select {
				case out <- kind:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out
}
