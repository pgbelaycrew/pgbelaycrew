// SPDX-License-Identifier: AGPL-3.0-or-later
// Package audit emits hash-chained audit log entries. Every action that
// changes state goes through Append. The hash chain is `sha256(prev || canonical(entry))`
// computed atomically inside a transaction so concurrent writers cannot
// race the chain. EPIC-BE-10 verifies the chain and exposes the export.
package audit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// maxAppendRetries bounds how many times Append re-runs after a Postgres
// serialization failure (SQLSTATE 40001). Because Append reads the tail
// hash and inserts inside one Serializable transaction, two concurrent
// appends necessarily conflict; without a retry one of them would drop a
// hash-chained entry — silent evidence loss in a compliance log.
const maxAppendRetries = 10

// Entry is the input passed to Append. The hash and previous_hash are
// computed by Append itself.
type Entry struct {
	Actor        string
	ActorUserID  *uuid.UUID
	ActorAgentID *uuid.UUID
	Action       string
	ResourceType string
	ResourceID   *uuid.UUID
	Status       string
	Details      map[string]any
}

// Logger is the entry point used by every epic.
type Logger struct {
	pool *pgxpool.Pool
}

func NewLogger(pool *pgxpool.Pool) *Logger { return &Logger{pool: pool} }

// Append writes a new audit entry, computing the hash chain inside a single
// transaction. The pool must be the same Postgres instance as the one
// hosting `audit_log`; cross-DB writes break atomicity.
//
// Two concurrent appends both read the same tail hash and then conflict on
// commit (Serializable → SQLSTATE 40001). Append retries such conflicts up
// to maxAppendRetries with a small jittered backoff; each attempt re-reads
// the (now-advanced) tail hash, so the loser of a race is re-chained rather
// than dropped. A non-serialization error fails immediately.
func (l *Logger) Append(ctx context.Context, e Entry) error {
	var lastErr error
	for attempt := 0; attempt < maxAppendRetries; attempt++ {
		err := l.appendOnce(ctx, e)
		if err == nil {
			return nil
		}
		if !isSerializationFailure(err) {
			return err
		}
		lastErr = err
		// Bounded jittered backoff before re-reading the tail and retrying.
		// Give up promptly if the caller's context is done.
		backoff := time.Duration(attempt+1) * time.Millisecond
		jitter := time.Duration(rand.Int63n(int64(time.Millisecond) + 1)) //nolint:gosec // jitter only, not security-sensitive
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff + jitter):
		}
	}
	return lastErr
}

// AppendBestEffort writes an audit entry and, on failure, logs the error
// instead of returning it. Use it from call sites that cannot meaningfully
// propagate an audit error (e.g. after a state change already committed),
// so a dropped audit entry is at least visible in the logs rather than
// silently swallowed by `_ = Append(...)`.
func (l *Logger) AppendBestEffort(ctx context.Context, e Entry) {
	if err := l.Append(ctx, e); err != nil {
		slog.ErrorContext(ctx, "audit append failed",
			"action", e.Action,
			"resource_type", e.ResourceType,
			"actor", e.Actor,
			"error", err,
		)
	}
}

// appendOnce performs a single attempt of the read-tail-then-insert chain
// inside one Serializable transaction.
func (l *Logger) appendOnce(ctx context.Context, e Entry) error {
	tx, err := l.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	prev := make([]byte, 0, 32)
	const sel = `SELECT entry_hash FROM audit_log ORDER BY id DESC LIMIT 1`
	if err := tx.QueryRow(ctx, sel).Scan(&prev); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// First entry: previous_hash = 32 zero bytes.
		prev = make([]byte, 32)
	}

	body := canonicalEntry(e)
	hash := sha256.Sum256(append(prev, body...))

	const ins = `
		INSERT INTO audit_log
			(actor, actor_user_id, actor_agent_id, action, resource_type, resource_id, status, details, previous_hash, entry_hash)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
	`
	if _, err := tx.Exec(ctx, ins,
		e.Actor, e.ActorUserID, e.ActorAgentID,
		e.Action, e.ResourceType, e.ResourceID,
		e.Status, e.Details, prev, hash[:],
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// isSerializationFailure reports whether err is a Postgres serialization
// failure (SQLSTATE 40001) — the conflict two concurrent appends provoke.
func isSerializationFailure(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40001"
}

// canonicalEntry returns a stable JSON serialization. Map keys are sorted to
// guarantee identical bytes across runs.
func canonicalEntry(e Entry) []byte {
	type kv struct {
		K string
		V any
	}
	pairs := []kv{
		{"actor", e.Actor},
		{"actor_user_id", deref(e.ActorUserID)},
		{"actor_agent_id", deref(e.ActorAgentID)},
		{"action", e.Action},
		{"resource_type", e.ResourceType},
		{"resource_id", deref(e.ResourceID)},
		{"status", e.Status},
		{"details", normalizeDetails(e.Details)},
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].K < pairs[j].K })
	out := make(map[string]any, len(pairs))
	for _, p := range pairs {
		out[p.K] = p.V
	}
	b, _ := json.Marshal(out)
	return b
}

// normalizeDetails returns a byte-stable representation of the details map.
//
// At insert time `e.Details` holds native Go values (e.g. int64, string);
// at verify time `details` is decoded back from the JSONB column. To make
// the hashed bytes identical across both paths we round-trip the map
// through JSON with a Decoder using UseNumber() so every number — including
// int64 values larger than 2^53 — is represented as json.Number rather than
// float64. A float64 round-trip would silently lose precision on large
// integers, making verify-time bytes differ from insert-time bytes and
// raising a false tamper alarm (H2). Map keys are sorted by canonicalMap so
// the serialization is deterministic regardless of Go map iteration order.
func normalizeDetails(m map[string]any) any {
	if m == nil {
		return nil
	}
	// First marshal the raw map, then re-decode with UseNumber so the
	// numeric representation is canonical (json.Number) on both paths.
	raw, err := json.Marshal(m)
	if err != nil {
		return canonicalMap(m)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var normalized any
	if err := dec.Decode(&normalized); err != nil {
		return canonicalMap(m)
	}
	if mm, ok := normalized.(map[string]any); ok {
		return canonicalMap(mm)
	}
	return normalized
}

func canonicalMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]any, len(m))
	for _, k := range keys {
		out[k] = m[k]
	}
	return out
}

func deref[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

// VerifyChain replays every entry and returns the first ID where the chain
// breaks (or 0 if intact). EPIC-BE-10 exposes this as /audit-log/verify.
func (l *Logger) VerifyChain(ctx context.Context) (bool, int64, error) {
	const q = `SELECT id, actor, actor_user_id, actor_agent_id, action, resource_type, resource_id, status, details, previous_hash, entry_hash FROM audit_log ORDER BY id`
	rows, err := l.pool.Query(ctx, q)
	if err != nil {
		return false, 0, err
	}
	defer rows.Close()
	prev := make([]byte, 32)
	for rows.Next() {
		var (
			id      int64
			actor   string
			userID  *uuid.UUID
			agentID *uuid.UUID
			action  string
			resType string
			resID   *uuid.UUID
			status  string
			// Scan details as raw JSONB bytes and decode with UseNumber()
			// below, so large int64 values survive as json.Number instead
			// of being coerced to float64 (which would lose precision and
			// produce verify-time bytes that differ from insert time → H2).
			detailsRaw []byte
			//nolint:prealloc // filled by pgx Scan; suggestion's "len(body)" is wrong size
			previousHash []byte
			entryHash    []byte
		)
		if err := rows.Scan(&id, &actor, &userID, &agentID, &action, &resType, &resID, &status, &detailsRaw, &previousHash, &entryHash); err != nil {
			return false, 0, err
		}
		var details map[string]any
		if len(detailsRaw) > 0 {
			dec := json.NewDecoder(bytes.NewReader(detailsRaw))
			dec.UseNumber()
			if err := dec.Decode(&details); err != nil {
				return false, 0, err
			}
		}
		if !bytesEqual(previousHash, prev) {
			return false, id, nil
		}
		body := canonicalEntry(Entry{
			Actor: actor, ActorUserID: userID, ActorAgentID: agentID,
			Action: action, ResourceType: resType, ResourceID: resID,
			Status: status, Details: details,
		})
		expected := sha256.Sum256(append(previousHash, body...))
		if !bytesEqual(expected[:], entryHash) {
			return false, id, nil
		}
		prev = entryHash
	}
	return true, 0, nil
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
