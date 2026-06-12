// SPDX-License-Identifier: AGPL-3.0-or-later
package workers

import "testing"

func TestNormalizeExpected(t *testing.T) {
	cases := []struct{ in, want string }{
		{`"42"`, "42"},                 // JSONB scalar text form unwraps
		{`"t"`, "t"},                   // boolean-ish scalar
		{` "spaced" `, "spaced"},       // trimmed then unwrapped
		{`42`, "42"},                   // bare number stays
		{`{"rows": 3}`, `{"rows": 3}`}, // objects untouched
		{`"`, `"`},                     // lone quote is not a pair
		{``, ``},
	}
	for _, c := range cases {
		if got := normalizeExpected(c.in); got != c.want {
			t.Errorf("normalizeExpected(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("short", 10); got != "short" {
		t.Errorf("truncate kept short string wrong: %q", got)
	}
	long := truncate("0123456789abcdef", 10)
	if len(long) <= 10 || long[:10] != "0123456789" {
		t.Errorf("truncate long string wrong: %q", long)
	}
}

func TestSandboxPGImageForMajor(t *testing.T) {
	if got := sandboxPGImageForMajor("postgres:{major}-alpine", "16"); got != "postgres:16-alpine" {
		t.Errorf("placeholder substitution: %q", got)
	}
	if got := sandboxPGImageForMajor("postgres:{major}-alpine", ""); got != "" {
		t.Errorf("unresolved major must return empty, got %q", got)
	}
	if got := sandboxPGImageForMajor("registry.local/pg:16", ""); got != "registry.local/pg:16" {
		t.Errorf("literal image must pass through, got %q", got)
	}
}

func TestRealWalgBackupNameRE(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"base_000000010000000100000062", true},                            // real full
		{"base_000000010000000100000064_D_000000010000000100000062", true}, // real delta
		{"base_1_62000000", false},                                         // ack-time placeholder (prod L2 incident)
		{"base_1_62000000_D", false},                                       // placeholder delta
		{"base_d87fe1f0", false},                                           // placeholder from run id
		{"base_000000010000000100000062_D", false},                         // delta without parent
		{"base_00000001000000010000006", false},                            // 23 hex chars
		{"base_000000010000000100000062extra", false},                      // trailing junk
		{"LATEST", false},
		{"", false},
	}
	for _, c := range cases {
		if got := realWalgBackupNameRE.MatchString(c.name); got != c.want {
			t.Errorf("realWalgBackupNameRE(%q) = %v, want %v", c.name, got, c.want)
		}
	}
}
