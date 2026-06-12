// SPDX-License-Identifier: AGPL-3.0-or-later
package controlplane

import (
	"testing"
	"time"
)

func TestNextBackoff_capsAtMax(t *testing.T) {
	if got := nextBackoff(50*time.Second, 60*time.Second); got != 60*time.Second {
		t.Fatalf("expected cap, got %s", got)
	}
}

func TestNextBackoff_doubles(t *testing.T) {
	if got := nextBackoff(2*time.Second, 60*time.Second); got != 4*time.Second {
		t.Fatalf("expected 4s, got %s", got)
	}
}

func TestWithJitter_keepsRoughlyInBand(t *testing.T) {
	for i := 0; i < 100; i++ {
		got := withJitter(10 * time.Second)
		if got < 8*time.Second || got > 12*time.Second {
			t.Fatalf("jitter outside ±20%%: %s", got)
		}
	}
}

func TestAtomicBool(t *testing.T) {
	var a atomicBool
	if a.get() {
		t.Fatal("zero value should be false")
	}
	a.set(true)
	if !a.get() {
		t.Fatal("set true did not stick")
	}
}
