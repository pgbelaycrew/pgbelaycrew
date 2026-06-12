// SPDX-License-Identifier: AGPL-3.0-or-later
// Package audit wires the audit-log REST endpoints.
package audit

import (
	"encoding/csv"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	pgbcaudit "github.com/pgbelaycrew/console/internal/audit"
	"github.com/pgbelaycrew/console/internal/auth/rbac"
)

type Deps struct {
	Pool   *pgxpool.Pool
	Logger *pgbcaudit.Logger
	// RBAC gates the (global) audit-log read. GET routes bypass WriteGate,
	// so without this any authenticated user — including one with zero
	// permissions — could read the entire org's audit trail.
	RBAC *rbac.Engine
}

// requireAuditRead returns a problem unless the actor holds audit:read.
func (d *Deps) requireAuditRead(r *http.Request) *apierr.Problem {
	if d.RBAC == nil {
		return nil
	}
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		return problem
	}
	if err := d.RBAC.Authorize(actor, "audit", "read", nil); err != nil {
		return apierr.Forbidden("insufficient permissions")
	}
	return nil
}

// auditMaxLimit caps the number of rows a single List call can return.
// The audit table has a JSONB `details` column with arbitrary shape,
// so a 1000-row response with 10KB-of-details rows allocates ~10MB
// before the handler can flush. 500 is comfortable for the UI's "tail
// the log" view (which paginates on top of this) and keeps worst-case
// memory bounded.
const auditMaxLimit = 500

// List returns the audit log filtered by actor / action / resource_type /
// time range. Streaming CSV is supported via ?format=csv. The JSON path
// also streams: rows are written incrementally inside the `data` array
// rather than buffered into a slice, so a 500-row response with chunky
// details JSONB doesn't sit in memory waiting for the encoder.
func (d *Deps) List(w http.ResponseWriter, r *http.Request) {
	if problem := d.requireAuditRead(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	q := r.URL.Query()
	limit := 200
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= auditMaxLimit {
			limit = n
		}
	}
	args := []any{}
	where := "WHERE 1=1"
	if v := q.Get("actor"); v != "" {
		args = append(args, v)
		where += " AND actor ILIKE '%' || $" + itoa(len(args)) + " || '%'"
	}
	if v := q.Get("action"); v != "" {
		args = append(args, v)
		where += " AND action = $" + itoa(len(args))
	}
	if v := q.Get("resource_type"); v != "" {
		args = append(args, v)
		where += " AND resource_type = $" + itoa(len(args))
	}
	if v := q.Get("from"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			args = append(args, t)
			where += " AND timestamp >= $" + itoa(len(args))
		}
	}
	if v := q.Get("to"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			args = append(args, t)
			where += " AND timestamp <= $" + itoa(len(args))
		}
	}
	args = append(args, limit)
	sql := "SELECT id, timestamp, actor, action, resource_type, COALESCE(resource_id::text, ''), status, details, encode(previous_hash, 'hex'), encode(entry_hash, 'hex') FROM audit_log " + where + " ORDER BY id DESC LIMIT $" + itoa(len(args))

	rows, err := d.Pool.Query(r.Context(), sql, args...)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	defer rows.Close()

	if q.Get("format") == "csv" {
		w.Header().Set("Content-Type", "text/csv")
		cw := csv.NewWriter(w)
		_ = cw.Write([]string{"id", "timestamp", "actor", "action", "resource_type", "resource_id", "status", "hash"})
		for rows.Next() {
			var id int64
			var ts time.Time
			var actor *string
			var action, resType, resID, status string
			var details []byte
			var prev, hash string
			if err := rows.Scan(&id, &ts, &actor, &action, &resType, &resID, &status, &details, &prev, &hash); err != nil {
				return
			}
			a := ""
			if actor != nil {
				a = *actor
			}
			_ = cw.Write([]string{strconv.FormatInt(id, 10), ts.Format(time.RFC3339),
				csvSafe(a), csvSafe(action), csvSafe(resType), csvSafe(resID), csvSafe(status), hash})
		}
		cw.Flush()
		return
	}

	// Streaming JSON: write the envelope, encode each row inline,
	// finish with the cursor field. We cannot use json.Encoder for
	// the whole document because it would buffer the slice; we use
	// it per-row so the marshalling is still correct (escapes etc.).
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	if _, err := w.Write([]byte(`{"data":[`)); err != nil {
		return
	}
	first := true
	for rows.Next() {
		var id int64
		var ts time.Time
		var actor *string
		var action, resType, resID, status string
		var details []byte
		var prev, hash string
		if err := rows.Scan(&id, &ts, &actor, &action, &resType, &resID, &status, &details, &prev, &hash); err != nil {
			// Stream is half-written; the best we can do is close
			// the array, return cursor=null, and let the client
			// see a truncated response. Logging happens via the
			// access log middleware — we don't have a handle here.
			break
		}
		var detailMap map[string]any
		_ = json.Unmarshal(details, &detailMap)
		entry := map[string]any{
			"id": id, "timestamp": ts, "actor": actor, "action": action,
			"resourceType": resType, "resourceId": resID, "status": status,
			"details": detailMap, "hash": hash, "previousHash": prev,
		}
		if !first {
			if _, err := w.Write([]byte(",")); err != nil {
				return
			}
		}
		first = false
		if err := enc.Encode(entry); err != nil {
			return
		}
	}
	_, _ = w.Write([]byte(`],"next_cursor":null}`))
}

// Verify replays the chain.
func (d *Deps) Verify(w http.ResponseWriter, r *http.Request) {
	if problem := d.requireAuditRead(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	ok, brokenAt, err := d.Logger.VerifyChain(r.Context())
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	body := map[string]any{"ok": ok}
	if !ok {
		body["brokenAtId"] = brokenAt
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func itoa(i int) string { return strconv.Itoa(i) }

// csvSafe neutralises spreadsheet formula injection (U-2): a cell beginning
// with =, +, -, @ (or a leading tab/CR) is interpreted as a formula by Excel
// / Sheets when the exported CSV is opened. Prefix such cells with a single
// quote so they render as literal text.
func csvSafe(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}
