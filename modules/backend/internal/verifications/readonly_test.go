// SPDX-License-Identifier: AGPL-3.0-or-later
package verifications

import "testing"

// Mirrors the agent-side suite (modules/agent/internal/verify/readonly_test.go)
// — the two IsReadOnly implementations must stay in lockstep.
func TestIsReadOnly(t *testing.T) {
	allowed := []string{
		"SELECT 1",
		"select count(*) from orders",
		"WITH t AS (SELECT 1) SELECT * FROM t",
		"EXPLAIN SELECT * FROM users",
		"SELECT created_at FROM events", // 'created_at' must not trip CREATE
		"SHOW server_version",
		"TABLE pg_stat_activity",
		"select * from t;", // single trailing semicolon ok
	}
	for _, q := range allowed {
		if !IsReadOnly(q) {
			t.Errorf("expected read-only: %q", q)
		}
	}

	denied := []string{
		"",
		"INSERT INTO t VALUES (1)",
		"UPDATE t SET x=1",
		"DELETE FROM t",
		"DROP TABLE t",
		"TRUNCATE t",
		"SELECT 1; DROP TABLE t",                 // chained
		"COPY t TO PROGRAM 'sh -c id'",           // RCE
		"copy (select 1) to program 'curl evil'", // RCE lower
		"SELECT pg_read_file('/etc/passwd')",     // file read
		"SELECT lo_export(1,'/tmp/x')",           // large object
		"SELECT * FROM dblink('','')",            // network
		"CREATE TABLE t (id int)",                // DDL
		"DO $$ BEGIN PERFORM 1; END $$",          // procedural
		"SELECT set_config('x','y',false)",       // config write
		// Dollar-quoted bodies are rejected wholesale — a banned token or
		// comment marker hidden inside one must never slip through the
		// regex-based stripper/scanner.
		"SELECT $$ pg_read_file('/etc/passwd') $$", // banned token smuggled in $$
		"SELECT $tag$ -- DROP TABLE t\n 1 $tag$",   // comment marker inside tagged $$
		"SELECT 'a' || $$x$$ FROM t",               // any dollar-quote present
	}
	for _, q := range denied {
		if IsReadOnly(q) {
			t.Errorf("expected rejected: %q", q)
		}
	}
}
