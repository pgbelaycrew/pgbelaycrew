// SPDX-License-Identifier: AGPL-3.0-or-later
package notifications

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"
)

func signHeader(secret, payload []byte, ts int64) string {
	mac := hmac.New(sha256.New, secret)
	fmt.Fprintf(mac, "%d", ts)
	mac.Write([]byte{'.'})
	mac.Write(payload)
	return "t=" + fmt.Sprintf("%d", ts) + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

func TestVerifyReplayWindow(t *testing.T) {
	secret := []byte("s3cr3t")
	payload := []byte(`{"hello":"world"}`)

	// Fresh timestamp → valid.
	if err := Verify(secret, payload, signHeader(secret, payload, time.Now().Unix())); err != nil {
		t.Fatalf("fresh signature rejected: %v", err)
	}
	// Stale timestamp (10 min ago) → rejected.
	stale := time.Now().Add(-10 * time.Minute).Unix()
	if err := Verify(secret, payload, signHeader(secret, payload, stale)); err == nil {
		t.Fatalf("expected stale signature to be rejected")
	}
	// Future-dated beyond tolerance → rejected.
	future := time.Now().Add(10 * time.Minute).Unix()
	if err := Verify(secret, payload, signHeader(secret, payload, future)); err == nil {
		t.Fatalf("expected future signature to be rejected")
	}
	// Non-numeric timestamp → rejected.
	if err := Verify(secret, payload, "t=notanint,v1=deadbeef"); err == nil {
		t.Fatalf("expected non-numeric timestamp to be rejected")
	}
	// Bad signature with fresh ts → rejected.
	if err := Verify(secret, payload, "t="+fmt.Sprintf("%d", time.Now().Unix())+",v1=00"); err == nil {
		t.Fatalf("expected bad signature to be rejected")
	}
}

func TestRedactPayload(t *testing.T) {
	in := map[string]any{
		"event":    "backup.done",
		"password": "hunter2",
		"apiKey":   "AKIA...",
		"nested": map[string]any{
			"db_token": "abc",
			"count":    3,
		},
		"items": []any{
			map[string]any{"authorization": "Bearer x", "name": "ok"},
		},
	}
	out, ok := redactPayload(in).(map[string]any)
	if !ok {
		t.Fatalf("expected map output")
	}
	if out["password"] != redactedPlaceholder {
		t.Errorf("password not redacted: %v", out["password"])
	}
	if out["apiKey"] != redactedPlaceholder {
		t.Errorf("apiKey not redacted: %v", out["apiKey"])
	}
	if out["event"] != "backup.done" {
		t.Errorf("non-secret key mutated: %v", out["event"])
	}
	nested := out["nested"].(map[string]any)
	if nested["db_token"] != redactedPlaceholder {
		t.Errorf("nested token not redacted: %v", nested["db_token"])
	}
	if nested["count"] != 3 {
		t.Errorf("nested non-secret mutated: %v", nested["count"])
	}
	item := out["items"].([]any)[0].(map[string]any)
	if item["authorization"] != redactedPlaceholder {
		t.Errorf("array authorization not redacted: %v", item["authorization"])
	}
	if item["name"] != "ok" {
		t.Errorf("array non-secret mutated: %v", item["name"])
	}
	// Original input must not be mutated.
	if in["password"] != "hunter2" {
		t.Errorf("redactPayload mutated its input")
	}
}
