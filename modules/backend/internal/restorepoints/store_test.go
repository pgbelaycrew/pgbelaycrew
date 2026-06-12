// SPDX-License-Identifier: AGPL-3.0-or-later
package restorepoints

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestIsUniqueViolation verifies G12: unique-violation detection keys off the
// typed *pgconn.PgError SQLSTATE, not a substring of the formatted message.
func TestIsUniqueViolation(t *testing.T) {
	// A genuine 23505 from Postgres, possibly wrapped.
	pgErr := &pgconn.PgError{Code: "23505", Message: "duplicate key value violates unique constraint"}
	if !isUniqueViolation(pgErr) {
		t.Fatal("expected typed 23505 PgError to be a unique violation")
	}
	if !isUniqueViolation(fmt.Errorf("create: %w", pgErr)) {
		t.Fatal("expected wrapped 23505 PgError to be a unique violation")
	}

	// A different SQLSTATE must NOT be treated as a unique violation.
	if isUniqueViolation(&pgconn.PgError{Code: "23503", Message: "foreign key violation"}) {
		t.Fatal("foreign-key violation must not be a unique violation")
	}

	// A plain error whose text merely contains "23505" must NOT match — this
	// is exactly the false positive the typed check eliminates.
	if isUniqueViolation(errors.New("worker 23505 timed out")) {
		t.Fatal("non-PgError text containing 23505 must not match")
	}

	if isUniqueViolation(nil) {
		t.Fatal("nil error must not match")
	}
}
