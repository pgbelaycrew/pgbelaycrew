// SPDX-License-Identifier: AGPL-3.0-or-later
package policies

import "testing"

func TestValidateCron(t *testing.T) {
	good := []string{"0 2 * * *", "*/5 * * * *", "0 0 1 * 0"}
	for _, c := range good {
		if err := validateCron(c); err != nil {
			t.Errorf("expected valid cron %q: %v", c, err)
		}
	}
	bad := []string{"", "not a cron", "0 2 * *", "0 0 1 * 0 5", "99 * * * *"}
	for _, c := range bad {
		if err := validateCron(c); err == nil {
			t.Errorf("expected invalid cron %q", c)
		}
	}
}

func TestValidCompression(t *testing.T) {
	for _, c := range []string{"zstd", "lz4", "brotli", "none"} {
		if !validCompression[c] {
			t.Errorf("%q should be valid", c)
		}
	}
	for _, c := range []string{"", "gzip", "snappy"} {
		if validCompression[c] {
			t.Errorf("%q should be invalid", c)
		}
	}
}
