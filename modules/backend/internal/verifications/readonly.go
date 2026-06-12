// SPDX-License-Identifier: AGPL-3.0-or-later
package verifications

import (
	"regexp"
	"strings"
)

// This file is a console-side mirror of the agent's assertion SQL gate
// (modules/agent/internal/verify/verify.go, IsReadOnly). The console-driven
// verification pipeline executes L3 assertions against the docker sandbox
// itself, so it must apply the exact same denylist the agent applies before
// running operator SQL. Keep the two in lockstep — a construct one side
// rejects must be rejected by the other, or an assertion will pass dev
// validation and fail (or worse, mutate) in the other deployment shape.
// The pipeline additionally runs every assertion under
// default_transaction_read_only=on as a backstop.

// bannedSQLKeyword matches mutating / privileged SQL verbs on word
// boundaries (so a column named "created_at" is not mistaken for CREATE).
var bannedSQLKeyword = regexp.MustCompile(`(?i)\b(INSERT|UPDATE|DELETE|DROP|ALTER|TRUNCATE|GRANT|REVOKE|CREATE|MERGE|CALL|DO|VACUUM|REINDEX|CLUSTER|COMMENT|LOCK|REFRESH|SECURITY\s+LABEL|SET\b|RESET|COPY)\b`)

// bannedSQLToken matches dangerous functions/constructs that read or execute
// outside the query (filesystem, shell, large objects, network). These cannot
// appear in a legitimate read-only assertion, so a plain substring match is
// sufficient and avoids word-boundary edge cases.
var bannedSQLToken = []string{
	"pg_read_file", "pg_read_binary_file", "pg_ls_dir", "pg_stat_file",
	"lo_import", "lo_export", "dblink", "pg_logdir_ls", "pg_file_",
	"to program", "from program", "copy ", "pg_terminate", "pg_reload",
	"pg_sleep", "set_config", "pg_read_server_files",
	// Sequence mutators (advance state despite a SELECT shape) and
	// functions that execute an arbitrary SQL string passed as text.
	"nextval", "setval", "query_to_xml", "query_to_xmlschema",
	"query_to_xml_and_xmlschema",
}

// sqlCommentStripper removes -- line comments and /* */ block comments so a
// banned construct cannot be smuggled past the keyword/token checks by
// embedding a comment (e.g. `pg_read/**/_file`, or a keyword split in two
// by a `--\n` line comment).
var sqlCommentStripper = regexp.MustCompile(`(?s)--[^\n]*|/\*.*?\*/`)

// dollarQuote matches a PostgreSQL dollar-quote tag opener ($$ or $tag$).
// Dollar-quoted bodies are opaque to the regex-based comment stripper and
// keyword scanner — a banned construct can hide inside one. A legitimate
// single read-only assertion never needs a dollar-quoted literal, so their
// presence is a hard reject.
var dollarQuote = regexp.MustCompile(`\$[A-Za-z0-9_]*\$`)

// IsReadOnly reports whether sql is a single read-only statement safe to run
// against a sandbox without risking mutation, DDL, or out-of-band file/shell
// access (COPY … TO PROGRAM is RCE). It enforces:
//   - exactly one statement (no `;`-chained injection),
//   - a read-only leading verb (SELECT/WITH/EXPLAIN/SHOW/VALUES/TABLE),
//   - no mutating/privileged keyword anywhere,
//   - no dangerous file/shell/LO function.
//
// Intentionally conservative: a rejected-but-benign query is a false positive
// an operator can rewrite; an accepted dangerous one is an RCE.
func IsReadOnly(sql string) bool {
	s := strings.TrimSpace(sql)
	if s == "" {
		return false
	}
	if dollarQuote.MatchString(s) {
		return false
	}
	// Strip comments BEFORE any other check so a banned keyword/token can't
	// be hidden inside a comment. Replace each comment with a space so token
	// boundaries are preserved.
	s = strings.TrimSpace(sqlCommentStripper.ReplaceAllString(s, " "))
	if s == "" {
		return false
	}
	// Collapse a single optional trailing semicolon; any remaining `;`
	// means multiple statements → reject.
	s = strings.TrimRight(s, "; \t\r\n")
	if strings.Contains(s, ";") {
		return false
	}
	lower := strings.ToLower(s)
	for _, tok := range bannedSQLToken {
		if strings.Contains(lower, tok) {
			return false
		}
	}
	if bannedSQLKeyword.MatchString(s) {
		return false
	}
	upper := strings.ToUpper(s)
	for _, ok := range []string{"SELECT", "WITH", "EXPLAIN", "SHOW", "VALUES", "TABLE"} {
		if strings.HasPrefix(upper, ok) {
			return true
		}
	}
	return false
}
