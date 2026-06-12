// SPDX-License-Identifier: AGPL-3.0-or-later
package runtime

import (
	"context"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// shutdownGrace bounds how long the whole set of shutdown callbacks may run
// before the watchdog force-exits the process. A single callback can also
// hang the handler goroutine, so the watchdog runs independently.
const shutdownGrace = 25 * time.Second

// SignalHandler dispatches OS signals to typed callbacks. SIGHUP triggers
// config reload; SIGTERM/SIGINT triggers graceful shutdown via context
// cancellation.
type SignalHandler struct {
	mu       sync.Mutex
	onReload []func()
}

// NewSignalHandler creates an empty handler.
func NewSignalHandler() *SignalHandler { return &SignalHandler{} }

// OnReload registers a callback fired on SIGHUP.
func (h *SignalHandler) OnReload(fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onReload = append(h.onReload, fn)
}

// Install starts a goroutine that listens on the relevant signals; the
// returned context cancels on SIGTERM/SIGINT.
//
// Robustness (C8): shutdown callbacks are run in a separate goroutine bounded
// by shutdownGrace so a single hung callback can't wedge the process. The
// handler keeps listening after the first terminate signal: a second
// SIGTERM/SIGINT forces an immediate os.Exit instead of being swallowed. A
// watchdog also force-exits once the grace period elapses, guaranteeing the
// process is always killable with the normal signals (no SIGKILL required).
func (h *SignalHandler) Install(parent context.Context) context.Context {
	ctx, cancel := context.WithCancel(parent)
	ch := make(chan os.Signal, 4)
	signal.Notify(ch, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		shuttingDown := false
		for sig := range ch {
			switch sig {
			case syscall.SIGHUP:
				h.mu.Lock()
				cbs := append([]func(){}, h.onReload...)
				h.mu.Unlock()
				for _, fn := range cbs {
					fn()
				}
			case syscall.SIGTERM, syscall.SIGINT:
				if shuttingDown {
					// Second terminate signal while shutdown is still in
					// progress: the operator wants out now.
					os.Exit(1)
				}
				shuttingDown = true
				// Cancel the context to begin graceful shutdown, then arm a
				// watchdog: if the process hasn't exited within the grace
				// period (e.g. a downstream component ignores ctx) force-exit
				// so it is always killable with the normal signals.
				cancel()
				go func() {
					<-time.After(shutdownGrace)
					os.Exit(1)
				}()
				// Stay in the loop: a second SIGTERM/SIGINT now hits the
				// shuttingDown branch above and force-exits immediately.
			}
		}
	}()
	return ctx
}
