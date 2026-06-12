// SPDX-License-Identifier: AGPL-3.0-or-later
// Package pgadmin centralizes how the console builds management DSNs to the
// PostgreSQL hosts it administers (size collection, config audit, restore
// orchestration). It replaces the ~8 hand-rolled
// "postgres://postgres:postgres@host:5432/db?sslmode=disable" literals that
// hardcoded a superuser password and disabled TLS — a plaintext credential in
// the process table on every connection (WP4).
package pgadmin

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
)

// hostCharsetRE constrains the host to a DNS hostname / IPv4 / bracketed-IPv6
// charset. The host originates from agents.hostname (operator/agent-supplied),
// so without this an attacker could smuggle `@`, `/`, `?`, spaces or
// `options=-c ...` into the connection string (connection-string injection,
// H5). Anything outside this set is rejected outright.
var hostCharsetRE = regexp.MustCompile(`^[A-Za-z0-9.\-:\[\]]+$`)

// extraParamRE constrains an extra query parameter to a `key=value` pair of
// safe characters (e.g. "connect_timeout=2"). The key/value are not allowed
// to carry separators that would let a caller append additional params or
// rewrite the host.
var extraParamRE = regexp.MustCompile(`^[A-Za-z0-9_]+=[A-Za-z0-9_.\-]+$`)

// devSuperuserPassword is the well-known default password used when
// PGBC_PG_SUPERUSER_PASSWORD is unset. Running production on it is the
// admin's call — the console doesn't refuse, it only logs the implications
// at startup (see docs/configure.md).
const devSuperuserPassword = "postgres"

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func isProduction() bool { return os.Getenv("PGBC_ENV") == "production" }

// superuser returns the management role name and password. The password
// comes from PGBC_PG_SUPERUSER_PASSWORD, falling back to the well-known
// default in every environment — whether the default is acceptable in
// production is the operator's decision, not ours.
func superuser() (string, string) {
	user := getenv("PGBC_PG_SUPERUSER", "postgres")
	pass := getenv("PGBC_PG_SUPERUSER_PASSWORD", devSuperuserPassword)
	return user, pass
}

// sslMode resolves the sslmode: explicit PGBC_PG_SSLMODE wins; otherwise
// "require" in production and "disable" in dev/validation.
func sslMode() string {
	if v := os.Getenv("PGBC_PG_SSLMODE"); v != "" {
		return v
	}
	if isProduction() {
		return "require"
	}
	return "disable"
}

// DSN builds a management DSN to the given host/port/database. extraParams are
// appended as additional query parameters (e.g. "connect_timeout=2").
//
// Credential strength and TLS posture are deliberately NOT enforced here:
// the password/sslmode defaults are documented and overridable, and whether
// they're acceptable for a given deployment is the admin's decision. The
// production default for sslmode stays "require" — an admin who wants
// "disable" sets PGBC_PG_SSLMODE=disable explicitly.
func DSN(host, port, db string, extraParams ...string) (string, error) {
	user, pass := superuser()
	// H5: validate the (agent-supplied) host so it can't inject `@`/`/`/`?`
	// or extra connection options. Reject rather than escape — a management
	// host is always a plain hostname/IP.
	if host == "" || !hostCharsetRE.MatchString(host) {
		return "", fmt.Errorf("pgadmin: invalid host %q", host)
	}
	if port != "" && !regexp.MustCompile(`^[0-9]+$`).MatchString(port) {
		return "", fmt.Errorf("pgadmin: invalid port %q", port)
	}

	// Build the query via url.Values so every key/value is escaped, and
	// validate each extra param shape before adopting it (no raw
	// concatenation that could smuggle `&options=...`).
	q := url.Values{}
	q.Set("sslmode", sslMode())
	for _, p := range extraParams {
		if p == "" {
			continue
		}
		if !extraParamRE.MatchString(p) {
			return "", fmt.Errorf("pgadmin: invalid extra param %q", p)
		}
		kv := strings.SplitN(p, "=", 2)
		q.Set(kv[0], kv[1])
	}

	// host is validated above (no `@`/`/`/`?`/space); port is digits-only.
	hostport := host
	if port != "" {
		hostport = host + ":" + port
	}
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(user, pass),
		Host:     hostport,
		Path:     "/" + db,
		RawQuery: q.Encode(),
	}
	return u.String(), nil
}
