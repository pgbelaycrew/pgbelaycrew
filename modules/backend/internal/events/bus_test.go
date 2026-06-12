// SPDX-License-Identifier: AGPL-3.0-or-later
package events

import (
	"context"
	"testing"
	"time"
)

// Publish must never block on a full subscriber channel: a slow consumer
// drops events but fan-out continues (D6/H11).
func TestPublishNonBlockingOnFullChannel(t *testing.T) {
	m := NewMemory()
	ch, cancel := m.Subscribe(context.Background(), Filter{})
	defer cancel()

	// Fill the 64-slot buffer plus a few extra; the extras must drop
	// rather than block.
	done := make(chan struct{})
	go func() {
		for i := 0; i < 200; i++ {
			_ = m.Publish(context.Background(), Event{Type: "x"})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Publish blocked on a full subscriber channel")
	}

	if got := m.Stats().TotalDrops; got == 0 {
		t.Fatalf("expected dropped events to be counted, got 0")
	}
	_ = ch
}

// After a drop, the next matching publish that fits should be preceded by a
// resync sentinel so the consumer knows to re-fetch.
func TestResyncSentinelAfterDrop(t *testing.T) {
	m := NewMemory()
	ch, cancel := m.Subscribe(context.Background(), Filter{})
	defer cancel()

	// Overflow the buffer to force at least one drop + arm resync.
	for i := 0; i < 70; i++ {
		_ = m.Publish(context.Background(), Event{Type: "x"})
	}
	if m.Stats().TotalDrops == 0 {
		t.Fatal("setup: expected a drop")
	}

	// Drain everything; the queued events plus eventually a resync marker.
	// Once a slot frees, the next Publish injects the sentinel.
	drainUntil := time.After(2 * time.Second)
	sawResync := false
	go func() {
		for i := 0; i < 5; i++ {
			_ = m.Publish(context.Background(), Event{Type: "x"})
			time.Sleep(10 * time.Millisecond)
		}
	}()
	for !sawResync {
		select {
		case e := <-ch:
			if e.Type == EventTypeResync {
				sawResync = true
			}
		case <-drainUntil:
			t.Fatal("never observed a resync sentinel after a drop")
		}
	}
}

// A matching filter delivers; a non-matching cluster filter does not.
func TestFilterScoping(t *testing.T) {
	m := NewMemory()
	ch, cancel := m.Subscribe(context.Background(), Filter{ClusterID: "c1"})
	defer cancel()

	_ = m.Publish(context.Background(), Event{Type: "x", ClusterID: "c2"})
	_ = m.Publish(context.Background(), Event{Type: "x", ClusterID: "c1"})

	select {
	case e := <-ch:
		if e.ClusterID != "c1" {
			t.Fatalf("got cluster %q, want c1", e.ClusterID)
		}
	case <-time.After(time.Second):
		t.Fatal("expected the matching event")
	}
}

// Cancelling via the returned func removes the subscriber.
func TestCancelRemovesSubscriber(t *testing.T) {
	m := NewMemory()
	_, cancel := m.Subscribe(context.Background(), Filter{})
	if m.Stats().Subscribers != 1 {
		t.Fatalf("want 1 subscriber, got %d", m.Stats().Subscribers)
	}
	cancel()
	if m.Stats().Subscribers != 0 {
		t.Fatalf("want 0 subscribers after cancel, got %d", m.Stats().Subscribers)
	}
}
