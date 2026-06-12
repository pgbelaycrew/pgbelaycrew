// SPDX-License-Identifier: AGPL-3.0-or-later
package discovery

import "testing"

func TestWhitelistedSettings_includesArchiveTriad(t *testing.T) {
	have := map[string]bool{}
	for _, s := range whitelistedSettings {
		have[s] = true
	}
	for _, must := range []string{"archive_mode", "archive_command", "wal_level"} {
		if !have[must] {
			t.Fatalf("expected %s in whitelist", must)
		}
	}
}

func TestWhitelistedSettings_excludesSecrets(t *testing.T) {
	for _, s := range whitelistedSettings {
		switch s {
		case "ssl_passphrase_command", "krb_server_keyfile", "krb_caseins_users":
			t.Fatalf("secret-bearing setting in whitelist: %s", s)
		}
	}
}
