// SPDX-License-Identifier: AGPL-3.0-or-later
package configadvisor

import "testing"

func ruleByCode(t *testing.T, code string) Rule {
	t.Helper()
	for _, r := range builtinRules {
		if r.Code == code {
			return r
		}
	}
	t.Fatalf("rule %s not found", code)
	return Rule{}
}

func TestLeadingInt(t *testing.T) {
	cases := []struct {
		in   string
		n    int
		unit string
		ok   bool
	}{
		{"60", 60, "", true},
		{"60s", 60, "s", true},
		{"15min", 15, "min", true},
		{"2h", 2, "h", true},
		{"500ms", 500, "ms", true},
		{" 10 ", 10, "", true},
		{"-5", -5, "", true},
		{"8GB", 8, "GB", true},
		{"abc", 0, "", false},
		{"", 0, "", false},
	}
	for _, c := range cases {
		n, unit, ok := leadingInt(c.in)
		if n != c.n || unit != c.unit || ok != c.ok {
			t.Errorf("leadingInt(%q) = (%d,%q,%v); want (%d,%q,%v)", c.in, n, unit, ok, c.n, c.unit, c.ok)
		}
	}
}

// allowedSeverities mirrors the finding_severity_kind domain CHECK in
// migration 0001. A severity literal outside this set fails the domain
// cast at insert time, silently disabling the affected control.
var allowedSeverities = map[string]bool{
	"critical":   true,
	"important":  true,
	"suggestion": true,
	"info":       true,
}

func TestWalgOOBSeverityValid(t *testing.T) {
	// Regression for the OOB walg.json finding that used 'warning'
	// (not a finding_severity_kind value), making every insert fail and
	// silently disabling the tamper-detection control.
	if !allowedSeverities[walgOOBSeverity] {
		t.Fatalf("walgOOBSeverity = %q is not a valid finding_severity_kind", walgOOBSeverity)
	}
}

func TestBuiltinRuleSeveritiesValid(t *testing.T) {
	for _, r := range builtinRules {
		if !allowedSeverities[r.Severity] {
			t.Errorf("rule %s has invalid severity %q", r.Code, r.Severity)
		}
	}
}

func TestAtoi_unitSuffixNoLongerZero(t *testing.T) {
	// The old atoi returned 0 on the first non-digit; "60s" must now be 60.
	if got := atoi("60s"); got != 60 {
		t.Fatalf("atoi(\"60s\") = %d; want 60", got)
	}
	if got := atoi("10"); got != 10 {
		t.Fatalf("atoi(\"10\") = %d; want 10", got)
	}
	if got := atoi("nope"); got != 0 {
		t.Fatalf("atoi(\"nope\") = %d; want 0", got)
	}
}

func TestPgSeconds(t *testing.T) {
	cases := []struct {
		in   string
		secs int
		ok   bool
	}{
		{"60", 60, true},
		{"60s", 60, true},
		{"15min", 900, true},
		{"1h", 3600, true},
		{"5000ms", 5, true},
		{"1d", 86400, true},
		{"", 0, false},
		{"garbage", 0, false},
		{"30kB", 0, false}, // memory unit on a time setting → unparseable
	}
	for _, c := range cases {
		secs, ok := pgSeconds(c.in)
		if secs != c.secs || ok != c.ok {
			t.Errorf("pgSeconds(%q) = (%d,%v); want (%d,%v)", c.in, secs, ok, c.secs, c.ok)
		}
	}
}

// TestArchiveTimeoutRule_unitSuffixed proves the unit-suffixed values are
// evaluated correctly instead of collapsing to 0 (which previously made the
// rule fire spuriously — 0 is treated as "disabled").
func TestArchiveTimeoutRule_unitSuffixed(t *testing.T) {
	r := ruleByCode(t, "WALG-W002")
	fire := func(v string) bool {
		return r.Predicate(Snapshot{PostgresSettings: map[string]any{"archive_timeout": v}})
	}
	// In-window values: must NOT fire.
	for _, v := range []string{"60s", "60", "300s", "5min", "600s", "10min"} {
		if fire(v) {
			t.Errorf("archive_timeout=%q should be in-window (no finding)", v)
		}
	}
	// Out-of-window / disabled: must fire.
	for _, v := range []string{"0", "0s", "601s", "15min", "2h", ""} {
		if !fire(v) {
			t.Errorf("archive_timeout=%q should fire (out of window/disabled)", v)
		}
	}
}

// TestCheckpointTimeoutRule_unitSuffixed: the default "5min" (300s) must
// fire (≤5min), while "15min" (900s) must not.
func TestCheckpointTimeoutRule_unitSuffixed(t *testing.T) {
	r := ruleByCode(t, "WALG-N004")
	fire := func(v string) bool {
		return r.Predicate(Snapshot{PostgresSettings: map[string]any{"checkpoint_timeout": v}})
	}
	for _, v := range []string{"300s", "5min", "300", "60s"} {
		if !fire(v) {
			t.Errorf("checkpoint_timeout=%q should fire (≤5min)", v)
		}
	}
	for _, v := range []string{"15min", "900s", "30min", "1h"} {
		if fire(v) {
			t.Errorf("checkpoint_timeout=%q should NOT fire (>5min)", v)
		}
	}
}

// TestObjectLockRule_acceptsStringBool: a stringified snapshot ("true"/
// "false") must not make the capability rule always fire.
func TestObjectLockRule_acceptsStringBool(t *testing.T) {
	r := ruleByCode(t, "WALG-W005")
	if r.Predicate(Snapshot{WalgEnv: map[string]any{"S3_OBJECT_LOCK": "true"}}) {
		t.Error("S3_OBJECT_LOCK=\"true\" (string) should NOT fire the object-lock-disabled rule")
	}
	if r.Predicate(Snapshot{WalgEnv: map[string]any{"S3_OBJECT_LOCK": true}}) {
		t.Error("S3_OBJECT_LOCK=true (bool) should NOT fire")
	}
	if !r.Predicate(Snapshot{WalgEnv: map[string]any{"S3_OBJECT_LOCK": "false"}}) {
		t.Error("S3_OBJECT_LOCK=\"false\" should fire")
	}
	if !r.Predicate(Snapshot{WalgEnv: map[string]any{}}) {
		t.Error("missing S3_OBJECT_LOCK should fire (not locked)")
	}
}

func TestVersioningRule_acceptsStringBool(t *testing.T) {
	r := ruleByCode(t, "WALG-N003")
	if r.Predicate(Snapshot{WalgEnv: map[string]any{"S3_VERSIONING": "true"}}) {
		t.Error("S3_VERSIONING=\"true\" should NOT fire")
	}
	if !r.Predicate(Snapshot{WalgEnv: map[string]any{"S3_VERSIONING": "false"}}) {
		t.Error("S3_VERSIONING=\"false\" should fire")
	}
}

func TestBoolSetting(t *testing.T) {
	m := map[string]any{
		"a": true, "b": "true", "c": "FALSE", "d": "on", "e": "0", "f": 12.0,
	}
	cases := []struct {
		key     string
		val     bool
		present bool
	}{
		{"a", true, true},
		{"b", true, true},
		{"c", false, true},
		{"d", true, true},
		{"e", false, true},
		{"missing", false, false},
		{"f", false, false}, // non-bool/non-string → not present
	}
	for _, c := range cases {
		v, p := boolSetting(m, c.key)
		if v != c.val || p != c.present {
			t.Errorf("boolSetting(%q) = (%v,%v); want (%v,%v)", c.key, v, p, c.val, c.present)
		}
	}
}
