// SPDX-License-Identifier: AGPL-3.0-or-later
package seal

import "testing"

// TestRotationTablesCoverEveryMasterKeyColumn guards against the F3
// data-loss hazard: every column whose blob is wrapped DIRECTLY under
// the master key must appear in rotationTables, or a master-key
// rotation/revoke leaves it undecryptable.
//
// The expected set below is the authoritative list. It must be updated
// (in lockstep with rotationTables and a backfill migration) whenever a
// new master-key-wrapped column is added to the schema. Columns wrapped
// under a per-row DEK (e.g. *.encrypted_blob, sealed under dek_wrapped)
// and master_keys.wrapped_key (sealed under the password KEK) are
// intentionally NOT here — they don't move when the master key rotates.
func TestRotationTablesCoverEveryMasterKeyColumn(t *testing.T) {
	expected := map[string]string{
		"webhook_destinations":     "secret_encrypted",
		"pki_ca":                   "private_key_encrypted",
		"attestation_signing_keys": "private_key_encrypted",
		"storage_credentials":      "dek_wrapped",
		"storage_libsodium_keys":   "dek_wrapped",
	}

	got := map[string]string{}
	for _, rt := range rotationTables {
		if prev, dup := got[rt.table]; dup {
			t.Fatalf("rotationTables lists table %q twice (%q and %q)", rt.table, prev, rt.column)
		}
		got[rt.table] = rt.column
		if rt.pk == "" || rt.column == "" {
			t.Fatalf("rotationTables entry for %q has empty pk/column", rt.table)
		}
	}

	for table, col := range expected {
		gotCol, ok := got[table]
		if !ok {
			t.Errorf("rotationTables is MISSING master-key-wrapped column %s.%s — a rotation would leave it undecryptable", table, col)
			continue
		}
		if gotCol != col {
			t.Errorf("rotationTables[%s] = %q, want %q", table, gotCol, col)
		}
	}
	for table := range got {
		if _, ok := expected[table]; !ok {
			t.Errorf("rotationTables has unexpected table %q — if this is a new master-key-wrapped column, add it to the expected set; if not, remove it", table)
		}
	}
}
