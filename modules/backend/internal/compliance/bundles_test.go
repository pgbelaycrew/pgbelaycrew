// SPDX-License-Identifier: AGPL-3.0-or-later
package compliance

import (
	"testing"
	"time"
)

func TestCsvSafe(t *testing.T) {
	cases := map[string]string{
		"":              "",
		"alice@x.com":   "alice@x.com", // '@' is mid-string, leading 'a' is safe
		"=cmd":          "'=cmd",
		"+1":            "'+1",
		"-1":            "'-1",
		"@SUM(A1)":      "'@SUM(A1)",
		"\tx":           "'\tx",
		"\rx":           "'\rx",
		"admin":         "admin",
		"role,with,com": "role,with,com", // commas handled by csv writer, not csvSafe
	}
	for in, want := range cases {
		if got := csvSafe(in); got != want {
			t.Errorf("csvSafe(%q) = %q; want %q", in, got, want)
		}
	}
}

func TestPeriodWindow(t *testing.T) {
	// Anchor "now" at 2026-05-30 (Q2).
	now := time.Date(2026, time.May, 30, 12, 0, 0, 0, time.UTC)

	// Unknown / all → not scoped.
	for _, p := range []string{"", "all", "weird"} {
		if _, _, scoped := periodWindow(p, now); scoped {
			t.Errorf("periodWindow(%q) should not be scoped", p)
		}
	}

	// Q1 2026 has fully passed → current-year Q1.
	from, to, scoped := periodWindow("Q1", now)
	if !scoped {
		t.Fatal("Q1 should be scoped")
	}
	if !from.Equal(time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)) ||
		!to.Equal(time.Date(2026, time.April, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("Q1 window = [%s,%s)", from, to)
	}

	// Q4 2026 hasn't started yet on 2026-05-30 → roll back to Q4 2025.
	from, to, _ = periodWindow("Q4", now)
	if !from.Equal(time.Date(2025, time.October, 1, 0, 0, 0, 0, time.UTC)) ||
		!to.Equal(time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("Q4 window = [%s,%s); want Oct2025..Jan2026", from, to)
	}

	// Annual → full current year.
	from, to, _ = periodWindow("annual", now)
	if !from.Equal(time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)) ||
		!to.Equal(time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("Annual window = [%s,%s)", from, to)
	}
}
