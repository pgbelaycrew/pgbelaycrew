// SPDX-License-Identifier: AGPL-3.0-or-later
package sessions

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

// secretOf returns a manager wired with a long-enough key for the pure
// sign/verify tests (no pool needed).
func testManager(t *testing.T) *Manager {
	t.Helper()
	m, err := New(nil, []byte(strings.Repeat("k", minSecretLen)), false)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return m
}

func TestNewRejectsShortSecret(t *testing.T) {
	if _, err := New(nil, []byte("too-short"), false); err == nil {
		t.Fatal("expected error for short secret")
	}
	if _, err := New(nil, []byte(strings.Repeat("k", minSecretLen)), false); err != nil {
		t.Fatalf("unexpected error for adequate secret: %v", err)
	}
}

func TestSignVerifyRoundTrip(t *testing.T) {
	m := testManager(t)
	id := uuid.New()
	secret, _, err := newSessionSecret()
	if err != nil {
		t.Fatal(err)
	}
	val := m.sign(id, secret)
	// cookie value must be <id>.<secret>.<hmac> — three parts.
	if got := strings.Count(val, "."); got != 2 {
		t.Fatalf("expected 2 dots in cookie value, got %d (%q)", got, val)
	}
	gotID, gotSecret, err := m.verifySigned(val)
	if err != nil {
		t.Fatalf("verifySigned: %v", err)
	}
	if gotID != id {
		t.Fatalf("id mismatch: %v != %v", gotID, id)
	}
	if gotSecret != secret {
		t.Fatalf("secret mismatch")
	}
}

func TestVerifyRejectsTamperedSecret(t *testing.T) {
	m := testManager(t)
	id := uuid.New()
	secret, _, _ := newSessionSecret()
	val := m.sign(id, secret)
	// Swap the secret segment but keep the original HMAC → must fail.
	parts := strings.SplitN(val, ".", 3)
	tampered := parts[0] + ".attackerSecret." + parts[2]
	if _, _, err := m.verifySigned(tampered); err == nil {
		t.Fatal("expected signature failure on tampered secret")
	}
}

func TestVerifyRejectsMalformed(t *testing.T) {
	m := testManager(t)
	for _, s := range []string{"", "onlyone", "two.parts", "not-a-uuid.secret.sig"} {
		if _, _, err := m.verifySigned(s); err == nil {
			t.Fatalf("expected error for %q", s)
		}
	}
}

func TestNewSessionSecretIsRandom(t *testing.T) {
	a, ha, _ := newSessionSecret()
	b, hb, _ := newSessionSecret()
	if a == b {
		t.Fatal("two secrets collided")
	}
	if string(ha) == string(hb) {
		t.Fatal("two secret hashes collided")
	}
	if len(ha) != 32 {
		t.Fatalf("expected sha256 hash length 32, got %d", len(ha))
	}
}
