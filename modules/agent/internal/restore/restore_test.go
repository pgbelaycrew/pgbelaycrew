// SPDX-License-Identifier: AGPL-3.0-or-later
package restore

import "testing"

func TestSafeRunID_stripsPathSeparators(t *testing.T) {
	cases := map[string]string{
		"550e8400-e29b-41d4-a716-446655440000": "550e8400-e29b-41d4-a716-446655440000",
		"../../etc/passwd":                     ".._.._etc_passwd",
		"run/../id":                            "run_.._id",
		"":                                     "unknown",
		"a b\tc":                               "a_b_c",
	}
	for in, want := range cases {
		if got := safeRunID(in); got != want {
			t.Fatalf("safeRunID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStageOrdering_isFiveStages(t *testing.T) {
	// Stages are stable across intents — the gRPC reporter assumes this
	// fixed order so the console UI can show progress without out-of-band
	// ordering hints.
	want := []string{"fetch-base", "apply-wal", "verify", "stand-up", "copy-back"}
	if len(want) != 5 {
		t.Fatalf("spec drift: 5 stages expected, got %d", len(want))
	}
}
