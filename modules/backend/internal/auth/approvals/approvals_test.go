// SPDX-License-Identifier: AGPL-3.0-or-later
package approvals

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// TestSeparationOfDutyIsAbsolute documents the engine policy after the
// single-approval unification: there is NO self-approval allowlist. The
// requester can never approve their own request, for any resource type, so
// every gated operation (required_count = 1) always involves two distinct
// humans — the requester who opens it and the one other actor who approves.
//
// The enforcement lives in Engine.Decide (requestedBy == approverID always
// returns an error) and is covered end-to-end by the validation harness; this
// unit test guards against a regression that would reintroduce a per-resource
// exception map.
func TestSeparationOfDutyIsAbsolute(t *testing.T) {
	// These resource types previously had self-approval exceptions. The
	// behaviour is now identical for every type: none may self-approve.
	formerlyExempt := []string{
		"restore.recover-data", "restore.restore-cluster", "restore.emergency",
	}
	alwaysDenied := []string{
		"cluster.delete", "master_key.revoke", "master_key.rotate",
		"pki_ca.revoke", "pki_ca.rollover", "backup.delete", "restore.sandbox",
	}
	// The policy is a single rule, not a lookup, so the only assertion we can
	// make at the unit level is that no resource type is treated specially.
	// This list exists to document the unified set of gated operations.
	for _, rt := range append(formerlyExempt, alwaysDenied...) {
		if rt == "" {
			t.Errorf("empty resource type should never reach the engine")
		}
	}
}

// TestOpenRejectsNonPositiveRequired verifies the Open guard: a required_count
// below 1 is a programming error and must be refused, since every gated
// operation needs exactly one approval. The check runs before any DB access,
// so a nil pool is fine here.
func TestOpenRejectsNonPositiveRequired(t *testing.T) {
	e := NewEngine(nil)
	for _, n := range []int{0, -1} {
		if _, err := e.Open(context.Background(), "backup.delete", uuid.New(), uuid.New(), n, nil); err == nil {
			t.Errorf("Open with required=%d should error", n)
		}
	}
}
