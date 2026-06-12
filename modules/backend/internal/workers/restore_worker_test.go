// SPDX-License-Identifier: AGPL-3.0-or-later
package workers

import (
	"strings"
	"testing"
)

func TestScrubSecretsInLine(t *testing.T) {
	cases := []struct {
		in        string
		mustHide  string // substring that must NOT remain
		mustKeep  string // substring that must remain (or "")
		redaction bool
	}{
		{`AWS_SECRET_ACCESS_KEY=AKIAIOSFODNN7EXAMPLE`, "AKIAIOSFODNN7EXAMPLE", "AWS_SECRET_ACCESS_KEY", true},
		{`WALG_LIBSODIUM_KEY=deadbeefcafebabe`, "deadbeefcafebabe", "WALG_LIBSODIUM_KEY", true},
		{`error: PGPASSWORD=hunter2 rejected`, "hunter2", "PGPASSWORD", true},
		{`some_token: abc123xyz`, "abc123xyz", "some_token", true},
		{`AWS_ACCESS_KEY_ID = "AKIA12345"`, "AKIA12345", "AWS_ACCESS_KEY_ID", true},
		// Benign lines must pass through untouched.
		{`backup-fetch finished in 12.3s, LSN 0/3000028`, "", "0/3000028", false},
		{`restoring /sandbox/pgdata complete`, "", "/sandbox/pgdata", false},
	}
	for _, c := range cases {
		got := scrubSecretsInLine(c.in)
		if c.mustHide != "" && strings.Contains(got, c.mustHide) {
			t.Errorf("scrub(%q) = %q: secret %q leaked", c.in, got, c.mustHide)
		}
		if c.mustKeep != "" && !strings.Contains(got, c.mustKeep) {
			t.Errorf("scrub(%q) = %q: dropped expected %q", c.in, got, c.mustKeep)
		}
		if c.redaction && !strings.Contains(got, "[REDACTED]") {
			t.Errorf("scrub(%q) = %q: expected a [REDACTED] marker", c.in, got)
		}
		if !c.redaction && got != c.in {
			t.Errorf("scrub(%q) = %q: benign line was modified", c.in, got)
		}
	}
}
