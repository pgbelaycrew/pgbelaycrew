// SPDX-License-Identifier: AGPL-3.0-or-later
package restores

import "testing"

func TestValidPgVersion(t *testing.T) {
	ok := []string{"16", "15", "16.3", "9.6"}
	bad := []string{
		"", "16-alpine", "16; rm -rf /", "latest", "16 ", "../evil",
		"16.3.1", "v16", "16@sha256:abc", "alpine",
	}
	for _, v := range ok {
		if !validPgVersion(v) {
			t.Errorf("expected %q to be a valid pg version", v)
		}
	}
	for _, v := range bad {
		if validPgVersion(v) {
			t.Errorf("expected %q to be REJECTED", v)
		}
	}
}
