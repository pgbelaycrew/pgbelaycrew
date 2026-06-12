// SPDX-License-Identifier: AGPL-3.0-or-later
package restorepoints

import (
	"strings"
	"testing"
)

func TestNameRegex_acceptsValid(t *testing.T) {
	for _, n := range []string{"deploy-2026-05-03", "before_migration_v1.4.2", "rollback/staging-7"} {
		if !nameRegex.MatchString(n) {
			t.Fatalf("expected %q to match", n)
		}
	}
}

func TestNameRegex_rejectsBadInput(t *testing.T) {
	for _, n := range []string{"", "with spaces", "drop table users", "n*g", strings.Repeat("a", 100)} {
		if nameRegex.MatchString(n) {
			t.Fatalf("expected %q to be rejected", n)
		}
	}
}
