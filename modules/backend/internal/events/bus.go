// SPDX-License-Identifier: AGPL-3.0-or-later
// Package events implements the in-process pub/sub bus that powers SSE
// fan-out (EPIC-BE-11) and audit/webhook hooks. The default implementation
// is in-memory; a Postgres LISTEN/NOTIFY adapter is wired in EPIC-BE-11.
package events

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// EventTypeResync is a sentinel event emitted to a subscriber after the bus
// had to drop one or more events for it (channel full). A UI receiving this
// marker knows its view may have desynced and should re-fetch the affected
// resource rather than trust its incremental SSE state.
const EventTypeResync = "_resync"

// Event is the canonical envelope used by every emitter.
type Event struct {
	ID         string         `json:"id"`
	Type       string         `json:"type"`
	ClusterID  string         `json:"cluster_id,omitempty"`
	OccurredAt time.Time      `json:"occurred_at"`
	Payload    map[string]any `json:"payload"`
}

// Bus is the abstraction handlers depend on. The in-memory bus is fine for
// V1; switch to Postgres LISTEN/NOTIFY (or Redis) in EPIC-BE-11.
type Bus interface {
	Publish(ctx context.Context, evt Event) error
	Subscribe(ctx context.Context, filter Filter) (<-chan Event, func())
}

// Filter scopes a subscriber to specific event types and clusters.
type Filter struct {
	Types     []string
	ClusterID string
}

// Memory is an in-memory Bus suitable for development and single-instance
// deployments.
type Memory struct {
	mu          sync.RWMutex
	subscribers map[uuid.UUID]*subscriber
}

// reapInterval / reapStuckAfter govern the idle-subscriber reaper. A
// subscriber whose channel has stayed completely full (undrained) for longer
// than reapStuckAfter is assumed dead — a caller that dropped its cancel and
// stopped reading (H11) — and is closed + removed so its 64-event buffer and
// map slot are reclaimed. A healthy SSE client drains within milliseconds, so
// a multi-minute full window is unambiguous.
const (
	reapInterval   = 1 * time.Minute
	reapStuckAfter = 5 * time.Minute
)

// NewMemory returns a fresh in-memory bus and starts its idle-subscriber
// reaper goroutine.
func NewMemory() *Memory {
	m := &Memory{subscribers: make(map[uuid.UUID]*subscriber)}
	go m.reapLoop()
	return m
}

// reapLoop periodically closes subscribers that have been continuously full
// (undrained) past reapStuckAfter. This bounds the leak from callers that
// pass ctx==nil and then forget to call cancel.
func (m *Memory) reapLoop() {
	t := time.NewTicker(reapInterval)
	defer t.Stop()
	for range t.C {
		now := time.Now()
		m.mu.Lock()
		for id, s := range m.subscribers {
			if len(s.ch) < cap(s.ch) {
				// Drained at least one slot since last full → alive.
				s.fullSince = time.Time{}
				continue
			}
			if s.fullSince.IsZero() {
				s.fullSince = now
				continue
			}
			if now.Sub(s.fullSince) >= reapStuckAfter {
				close(s.ch)
				delete(m.subscribers, id)
			}
		}
		m.mu.Unlock()
	}
}

type subscriber struct {
	filter Filter
	ch     chan Event
	// dropped counts events the bus could not deliver because ch was full.
	// When it transitions from 0→>0 (or after a delivered resync resets the
	// pending flag), Publish enqueues an EventTypeResync sentinel so the
	// consumer knows to re-sync. Accessed atomically — Publish holds only a
	// read lock, so multiple publishers may touch the same subscriber.
	dropped       atomic.Uint64
	resyncPending atomic.Bool
	// fullSince is set by the reaper (under m.mu) to the first time it
	// observed ch continuously full; zeroed once a slot frees up. Only the
	// reaper reads/writes it, always under the write lock.
	fullSince time.Time
}

// Publish emits the event to all subscribers whose filters match.
func (m *Memory) Publish(_ context.Context, evt Event) error {
	if evt.ID == "" {
		evt.ID = uuid.NewString()
	}
	if evt.OccurredAt.IsZero() {
		evt.OccurredAt = time.Now().UTC()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, s := range m.subscribers {
		if !match(s.filter, evt) {
			continue
		}
		// If a previous publish to this subscriber dropped an event, try to
		// inject a resync sentinel ahead of the real event so the consumer
		// re-fetches. The sentinel itself is best-effort: if the channel is
		// still full we keep resyncPending set and retry next time.
		if s.resyncPending.Load() {
			select {
			case s.ch <- Event{Type: EventTypeResync, OccurredAt: time.Now().UTC(), ClusterID: s.filter.ClusterID}:
				s.resyncPending.Store(false)
			default:
				// Still backed up — leave the flag set, drop this event too.
				s.dropped.Add(1)
				continue
			}
		}
		// Non-blocking send — drop on buffer-full so a single slow consumer
		// never stalls fan-out to the other subscribers. On a drop, bump the
		// per-subscriber counter and arm a resync marker.
		select {
		case s.ch <- evt:
		default:
			s.dropped.Add(1)
			s.resyncPending.Store(true)
		}
	}
	return nil
}

// SubscriberStats reports observability counters for a live subscription.
type SubscriberStats struct {
	Subscribers int
	TotalDrops  uint64
}

// Stats returns aggregate fan-out health across all current subscribers.
// Used by tests and (optionally) a metrics exporter to detect a desyncing
// consumer.
func (m *Memory) Stats() SubscriberStats {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var total uint64
	for _, s := range m.subscribers {
		total += s.dropped.Load()
	}
	return SubscriberStats{Subscribers: len(m.subscribers), TotalDrops: total}
}

// Subscribe registers a filtered subscription. The returned cancel
// function MUST be called by the caller — but it's also bound to ctx
// so a forgotten cancel (panic, refactor regression, abandoned
// goroutine) cannot leak the subscriber forever. When ctx ends, an
// internal goroutine cleans up the subscription and closes the
// channel; the caller's cancel becomes a no-op.
//
// The cleanup is idempotent: calling cancel after ctx ends, or ctx
// after cancel, both succeed without double-close.
//
// As a backstop for callers that pass ctx==nil AND drop cancel, the bus's
// reaper (see reapLoop) closes any subscriber whose channel stays full for
// reapStuckAfter — a dead consumer can no longer leak its buffer forever.
func (m *Memory) Subscribe(ctx context.Context, filter Filter) (<-chan Event, func()) {
	id := uuid.New()
	sub := &subscriber{filter: filter, ch: make(chan Event, 64)}
	m.mu.Lock()
	m.subscribers[id] = sub
	m.mu.Unlock()

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if s, ok := m.subscribers[id]; ok {
				close(s.ch)
				delete(m.subscribers, id)
			}
		})
	}
	// Bind the subscription's lifetime to ctx. ctx == nil → caller
	// is responsible for cancel exactly as before; that path is kept
	// for backwards compatibility with internal call sites that
	// haven't been migrated.
	if ctx != nil {
		go func() {
			<-ctx.Done()
			cleanup()
		}()
	}
	return sub.ch, cleanup
}

func match(f Filter, evt Event) bool {
	if f.ClusterID != "" && f.ClusterID != evt.ClusterID {
		return false
	}
	if len(f.Types) == 0 {
		return true
	}
	for _, t := range f.Types {
		if t == evt.Type {
			return true
		}
	}
	return false
}
