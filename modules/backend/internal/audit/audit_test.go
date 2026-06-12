// SPDX-License-Identifier: AGPL-3.0-or-later
package audit

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
)

// decodeAsJSONB mimics how the `details` JSONB column is read back at
// verify time: the bytes Postgres stored are re-decoded with UseNumber()
// so large integers survive as json.Number rather than float64.
func decodeAsJSONB(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal details: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("decode details: %v", err)
	}
	return out
}

// TestCanonicalEntryInt64RoundTrip is the H2 regression: an entry whose
// details carry an int64 larger than 2^53 must canonicalize to identical
// bytes at insert time (native int64) and at verify time (json.Number
// decoded from the stored JSONB). A float64 round-trip would lose
// precision and break the chain with a false tamper alarm.
func TestCanonicalEntryInt64RoundTrip(t *testing.T) {
	userID := uuid.New()
	resID := uuid.New()

	// Insert-time entry: native Go values, including a large int64 that
	// cannot be represented exactly as a float64.
	insert := Entry{
		Actor:        "boris@example.com",
		ActorUserID:  &userID,
		Action:       "backup.run",
		ResourceType: "backup",
		ResourceID:   &resID,
		Status:       "success",
		Details: map[string]any{
			"bytes_written": int64(9007199254740993), // 2^53 + 1
			"shard":         int64(42),
			"name":          "nightly",
			"ratio":         float64(0.5),
			"nested": map[string]any{
				"lsn": int64(123456789012345),
			},
		},
	}

	// Verify-time entry: the same logical content, but details have been
	// round-tripped through JSONB storage (numbers as json.Number).
	verify := insert
	verify.Details = decodeAsJSONB(t, insert.Details)

	insBytes := canonicalEntry(insert)
	verBytes := canonicalEntry(verify)

	if !bytes.Equal(insBytes, verBytes) {
		t.Fatalf("canonical bytes differ across insert/verify:\n insert=%s\n verify=%s", insBytes, verBytes)
	}

	// And the resulting chain hash must match, i.e. no false break.
	prev := make([]byte, 32)
	insHash := sha256.Sum256(append(append([]byte{}, prev...), insBytes...))
	verHash := sha256.Sum256(append(append([]byte{}, prev...), verBytes...))
	if insHash != verHash {
		t.Fatalf("entry hash differs across insert/verify: %x vs %x", insHash, verHash)
	}

	// Sanity: the large integer must round-trip without precision loss.
	if !bytes.Contains(insBytes, []byte("9007199254740993")) {
		t.Fatalf("large int64 lost precision in canonical bytes: %s", insBytes)
	}
}
