// SPDX-License-Identifier: AGPL-3.0-or-later
package verify

import "testing"

func TestIsReadOnly_acceptsSelect(t *testing.T) {
	if !isReadOnly("SELECT 1") {
		t.Fatal("SELECT 1 should be read-only")
	}
	if !isReadOnly("with x as (select 1) select * from x") {
		t.Fatal("WITH … SELECT should be read-only")
	}
	if !isReadOnly("EXPLAIN SELECT * FROM accounts") {
		t.Fatal("EXPLAIN should be read-only")
	}
}

func TestIsReadOnly_rejectsDestructive(t *testing.T) {
	for _, q := range []string{
		"DELETE FROM users",
		"DROP TABLE accounts",
		"INSERT INTO users VALUES (1)",
		"UPDATE users SET name='x'",
		"TRUNCATE accounts",
		"GRANT ALL ON users TO public",
		"CREATE TABLE x ()",
		"ALTER TABLE x ADD COLUMN y int",
	} {
		if isReadOnly(q) {
			t.Fatalf("%q should be rejected", q)
		}
	}
}

func TestIsReadOnly_rejectsCommentedDestructive(t *testing.T) {
	if isReadOnly("SELECT 1; DROP TABLE users") {
		t.Fatal("DROP after SELECT must be rejected")
	}
}
