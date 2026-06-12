// SPDX-License-Identifier: AGPL-3.0-or-later
package leaderlock

import (
	"context"
	"errors"
	"testing"
)

// With a nil pool, Guard runs fn unguarded (the test path). A panic in fn
// must be recovered and surfaced as an error, not crash the caller (I11).
func TestGuardRecoversPanic(t *testing.T) {
	ran, err := Guard(context.Background(), nil, KeyWatchdog, func(context.Context) error {
		panic("boom")
	})
	if !ran {
		t.Fatalf("expected ran=true on nil-pool path")
	}
	if err == nil {
		t.Fatalf("expected an error from a recovered panic, got nil")
	}
}

// A normal error from fn is passed through unchanged.
func TestGuardPassesError(t *testing.T) {
	sentinel := errors.New("sentinel")
	ran, err := Guard(context.Background(), nil, KeyWatchdog, func(context.Context) error {
		return sentinel
	})
	if !ran || !errors.Is(err, sentinel) {
		t.Fatalf("ran=%v err=%v want ran=true err=sentinel", ran, err)
	}
}

// A clean fn returns ran=true, nil.
func TestGuardSuccess(t *testing.T) {
	called := false
	ran, err := Guard(context.Background(), nil, KeyWatchdog, func(context.Context) error {
		called = true
		return nil
	})
	if !ran || err != nil || !called {
		t.Fatalf("ran=%v err=%v called=%v", ran, err, called)
	}
}
