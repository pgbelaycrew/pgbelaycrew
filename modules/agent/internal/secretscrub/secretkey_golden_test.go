// SPDX-License-Identifier: AGPL-3.0-or-later
package secretscrub

import "testing"

// goldenSecretKeyCases is the shared classification table. The identical
// table lives in
// modules/backend/internal/backups/walgrender/secretkey_golden_test.go;
// both sides MUST agree, otherwise a secret-bearing key classified as public
// on one side leaks (UI preview / drift hash divergence). Keep the two tables
// in sync when editing the predicate.
var goldenSecretKeyCases = []struct {
	key    string
	secret bool
}{
	// Credential-bearing — must be secret on BOTH sides.
	{"GOOGLE_APPLICATION_CREDENTIALS_JSON", true},
	{"AWS_SECRET_ACCESS_KEY", true},
	{"WALG_LIBSODIUM_KEY", true},
	{"WALG_PGP_KEY", true},
	{"AZURE_STORAGE_ACCESS_KEY", true},
	{"PGPASSWORD", true},
	{"DB_PWD", true},
	{"API_TOKEN", true},
	{"BEARER_TOKEN", true},
	{"WALG_PGP_KEY_PASSPHRASE", true},
	{"AUTH_HEADER", true},
	{"PRIVATE_KEY", true},
	{"SESSION_SECRET", true},
	{"X_AUTH", true},

	// Public knobs — must be NON-secret on BOTH sides.
	{"AWS_ACCESS_KEY_ID", false},
	{"WALG_S3_PREFIX", false},
	{"WALG_GS_PREFIX", false},
	{"AWS_REGION", false},
	{"AWS_ENDPOINT", false},
	{"WALG_COMPRESSION_METHOD", false},
	{"WALG_DELTA_MAX_STEPS", false},
	{"WALG_LIBSODIUM_KEY_TRANSFORM", false}, // _TRANSFORM is not a key suffix; no secret substring
	{"BACKUP_PATH", false},
	{"POLICY_VERSION", false},
}

func TestSecretKeyClassification(t *testing.T) {
	for _, c := range goldenSecretKeyCases {
		if got := IsSecretKey(c.key); got != c.secret {
			t.Errorf("IsSecretKey(%q) = %v, want %v", c.key, got, c.secret)
		}
	}
}
