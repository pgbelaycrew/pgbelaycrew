// SPDX-License-Identifier: AGPL-3.0-or-later
// Package controlplane manages the persistent gRPC connection to the
// console: TLS handshake, bidirectional Connect stream, heartbeats, ack
// idempotency, exponential reconnect, atomic cert rotation. The actual
// gRPC stubs live in `proto/` (shared with the backend) and are wired in
// AG-02-01.
package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/pgbelaycrew/agent/internal/runtime"
)

// Handler is the function type subsystems register for typed commands.
// `kind` corresponds to the ConsoleMessage's discriminator.
type Handler func(ctx context.Context, cmd Command) error

// Command is the agent-side projection of a ConsoleMessage. Pkg-internal so
// every handler agrees on the shape without sharing the gRPC types.
type Command struct {
	ID      string
	Kind    string
	Payload json.RawMessage
}

// HealthProvider feeds the heartbeat loop with the latest pg signals
// (role, LSN, archived-WAL age). Set via SetHealthProvider; the discovery
// subsystem implements it.
type HealthProvider interface {
	HealthSnapshot() HealthSnapshot
}

// Manager is the controlplane façade. EPIC-AG-02 fills in the gRPC stream;
// the surface here is stable so handlers can be wired right away.
type Manager struct {
	deps      *runtime.Deps
	mu        sync.RWMutex
	handlers  map[string]Handler
	connected atomicBool
	transport Transport
	health    HealthProvider
	// certs is the live client cert, atomically swappable. Shared with the
	// transport (handshake source), the rotate handler (post-write reload),
	// the fsnotify watcher (out-of-band rotation), and the expiry monitor.
	certs *CertStore
}

// New constructs a Manager. The CertStore is loaded eagerly so a
// misconfigured cert path fails at startup rather than at first handshake.
func New(d *runtime.Deps) (*Manager, error) {
	cfg := d.Config.Get()
	store, err := NewCertStore(cfg.Console.CertPath, cfg.Console.KeyPath)
	if err != nil {
		return nil, fmt.Errorf("cert store: %w", err)
	}
	return &Manager{deps: d, handlers: map[string]Handler{}, certs: store}, nil
}

// Certs exposes the live CertStore so out-of-package callers (tests,
// rotation tooling) can trigger a reload after writing new material.
func (m *Manager) Certs() *CertStore { return m.certs }

// Register binds a handler to a command kind.
func (m *Manager) Register(kind string, h Handler) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.handlers[kind] = h
}

// SetHealthProvider injects the source the heartbeat loop reads on each tick.
// Safe to call before or after Run starts.
func (m *Manager) SetHealthProvider(p HealthProvider) {
	m.mu.Lock()
	m.health = p
	m.mu.Unlock()
}

// Send pushes a typed message back to the console using the live transport.
// Returns an error if the agent is not currently connected — callers may
// treat that as a transient condition and retry.
func (m *Manager) Send(ctx context.Context, kind string, payload []byte) error {
	m.mu.RLock()
	t := m.transport
	m.mu.RUnlock()
	if t == nil {
		return errors.New("control plane not connected")
	}
	return t.Send(ctx, kind, payload)
}

// Run establishes the persistent connection. Reconnection uses exponential
// back-off with 20% jitter, capped by Console.ReconnectMaxBackoff.
func (m *Manager) Run(ctx context.Context) error {
	cfg := m.deps.Config.Get()
	logger := m.deps.Logger.With("component", "controlplane")
	backoff := time.Second
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if err := m.connectOnce(ctx); err != nil {
			m.connected.set(false)
			m.deps.Metrics.ConsoleConnected.Set(0)
			m.deps.Metrics.ConsoleReconnects.Inc()
			logger.Warn("control plane disconnected", "err", err, "backoff", backoff)
			if !sleepCtx(ctx, withJitter(backoff)) {
				return ctx.Err()
			}
			backoff = nextBackoff(backoff, cfg.Console.ReconnectMaxBackoff)
			continue
		}
		// connectOnce returned nil = clean shutdown.
		return nil
	}
}

// connectOnce performs the handshake and runs the bidi stream until error
// or context cancellation. The actual gRPC dial is implemented by the
// concrete transport in transport.go; this loop owns lifecycle.
func (m *Manager) connectOnce(ctx context.Context) error {
	cfg := m.deps.Config.Get()
	t, err := newTransport(cfg, m.deps.Version, m.certs)
	if err != nil {
		return fmt.Errorf("transport init: %w", err)
	}
	defer func() { _ = t.Close() }()
	if err := t.Hello(ctx); err != nil {
		return fmt.Errorf("hello: %w", err)
	}
	m.mu.Lock()
	m.transport = t
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.transport = nil
		m.mu.Unlock()
	}()
	m.connected.set(true)
	m.deps.Metrics.ConsoleConnected.Set(1)
	m.deps.Metrics.CertExpiresInSeconds.Set(t.CertExpiresInSeconds())

	hbCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go m.heartbeatLoop(hbCtx, t)

	// Bounded worker pool for dispatch. The previous loop spawned a
	// fresh goroutine per console message — a hostile or buggy
	// console pumping thousands of commands could exhaust the
	// agent's heap before any backpressure kicks in. The semaphore
	// caps in-flight dispatches; messages waiting for a slot block
	// the receive loop, which in turn applies natural TCP-level
	// backpressure to the console (gRPC stops draining the stream).
	const maxInFlight = 16
	sem := make(chan struct{}, maxInFlight)

	// A2: handlers are scoped to this connection's lifetime (hbCtx), not the
	// parent ctx, so when the stream drops their work is cancelled instead of
	// running detached and acking into a closed stream. connectOnce must not
	// return until every in-flight handler has finished (or been cancelled),
	// so the deferred cancel + WaitGroup join drains them before we tear the
	// transport down and clear m.transport.
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()

	for {
		msg, err := t.Recv(ctx)
		if err != nil {
			return err
		}
		select {
		case sem <- struct{}{}:
		case <-hbCtx.Done():
			return hbCtx.Err()
		}
		wg.Add(1)
		go func(msg Command) {
			defer wg.Done()
			defer func() { <-sem }()
			m.dispatch(hbCtx, t, msg)
		}(msg)
	}
}

func (m *Manager) heartbeatLoop(ctx context.Context, t Transport) {
	ticker := time.NewTicker(m.deps.Config.Get().Console.HeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			snap := m.heartbeatSnapshot()
			if err := t.SendHeartbeat(ctx, snap); err != nil {
				m.deps.Logger.Warn("heartbeat send failed", "err", err)
				return
			}
		}
	}
}

// heartbeatSnapshot reads the registered HealthProvider (if any) and
// guarantees a non-empty Status so the console always sees a valid frame.
func (m *Manager) heartbeatSnapshot() HealthSnapshot {
	m.mu.RLock()
	hp := m.health
	m.mu.RUnlock()
	if hp == nil {
		return HealthSnapshot{Status: "healthy"}
	}
	snap := hp.HealthSnapshot()
	if snap.Status == "" {
		snap.Status = "healthy"
	}
	return snap
}

// dispatch translates a ConsoleMessage into a Command, runs the handler
// idempotently (replay-safe via ack registry), and sends the ack back.
func (m *Manager) dispatch(ctx context.Context, t Transport, msg Command) {
	if msg.ID == "" {
		msg.ID = uuid.NewString()
	}
	prev, err := m.deps.Store.GetAck(ctx, msg.ID)
	if err == nil && prev != nil {
		// Replay: re-send the previous ack, do not re-execute the handler.
		if err := t.Ack(ctx, msg.ID, prev.Status, prev.Error); err != nil {
			m.deps.Logger.Warn("replay ack send failed", "command_id", msg.ID, "kind", msg.Kind, "err", err)
		}
		m.deps.Metrics.CommandAcks.WithLabelValues(msg.Kind, "replay").Inc()
		return
	}
	m.mu.RLock()
	h := m.handlers[msg.Kind]
	m.mu.RUnlock()
	if h == nil {
		// The handler genuinely doesn't exist, so re-execution on replay is a
		// no-op either way; persist the terminal ack best-effort and report it.
		if err := m.deps.Store.SaveAck(ctx, msg.ID, msg.Kind, "failed", "no handler for kind "+msg.Kind); err != nil {
			m.deps.Logger.Warn("save ack failed", "command_id", msg.ID, "kind", msg.Kind, "err", err)
		}
		if err := t.Ack(ctx, msg.ID, "failed", "unknown command kind"); err != nil {
			m.deps.Logger.Warn("ack send failed", "command_id", msg.ID, "kind", msg.Kind, "err", err)
		}
		m.deps.Metrics.CommandAcks.WithLabelValues(msg.Kind, "failed").Inc()
		return
	}
	status := "done"
	errMsg := ""
	if err := h(ctx, msg); err != nil {
		status = "failed"
		errMsg = err.Error()
	}
	// A14/I10: the local ack record is what makes replay idempotent. If SaveAck
	// fails for a successful command, sending the terminal 'done' ack would tell
	// the console "completed, never resend" while we have no record to replay —
	// a reconnect would then re-execute the (possibly non-idempotent) handler.
	// So on a SaveAck failure for a 'done' command we deliberately do NOT ack:
	// the console will resend, and the replay path (or a fresh execution) runs
	// again. A 'failed' command is safe to ack regardless — re-execution on
	// resend is the intended behaviour for a failure.
	if err := m.deps.Store.SaveAck(ctx, msg.ID, msg.Kind, status, errMsg); err != nil {
		m.deps.Logger.Warn("save ack failed", "command_id", msg.ID, "kind", msg.Kind, "status", status, "err", err)
		if status == "done" {
			m.deps.Metrics.CommandAcks.WithLabelValues(msg.Kind, "save-failed").Inc()
			return
		}
	}
	if err := t.Ack(ctx, msg.ID, status, errMsg); err != nil {
		m.deps.Logger.Warn("ack send failed", "command_id", msg.ID, "kind", msg.Kind, "status", status, "err", err)
	}
	m.deps.Metrics.CommandAcks.WithLabelValues(msg.Kind, status).Inc()
}

// HandleCertRotate is the registered handler for `cert-rotate` commands.
// It writes any inline cert+key from the payload, then reloads the live
// CertStore so the next TLS handshake — agent or console-initiated —
// presents the new material. Existing connections are deliberately left
// alone: in-flight gRPC streams keep their old cert until they reconnect,
// at which point the new one is picked up. That's the zero-downtime
// invariant.
func (m *Manager) HandleCertRotate(ctx context.Context, cmd Command) error {
	return rotateCertImpl(ctx, m.deps, m.certs, cmd.Payload)
}

// IsConnected exposes the live connection state for diagnostics.
func (m *Manager) IsConnected() bool { return m.connected.get() }

// withJitter applies a ±20% jitter to a base backoff.
func withJitter(d time.Duration) time.Duration {
	// #nosec G404 -- jitter is timing decorrelation, not a security primitive.
	pct := 0.8 + rand.Float64()*0.4
	return time.Duration(float64(d) * pct)
}

func nextBackoff(cur, cap time.Duration) time.Duration {
	d := cur * 2
	if d > cap {
		d = cap
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// errClosedByConsole is returned by the transport when a Disconnect is received.
var errClosedByConsole = errors.New("disconnect from console")

// atomicBool is a thin sync wrapper to keep the public field count low.
type atomicBool struct {
	mu sync.RWMutex
	v  bool
}

func (a *atomicBool) set(v bool) { a.mu.Lock(); a.v = v; a.mu.Unlock() }
func (a *atomicBool) get() bool  { a.mu.RLock(); defer a.mu.RUnlock(); return a.v }
