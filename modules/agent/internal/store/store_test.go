// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func openTemp(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir() + "/agent.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestStateRoundTrip(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	if err := s.SetState(ctx, "agent_id", "abc-123"); err != nil {
		t.Fatal(err)
	}
	v, err := s.GetState(ctx, "agent_id")
	if err != nil || v != "abc-123" {
		t.Fatalf("got %q err %v", v, err)
	}
}

func TestState_NotFound(t *testing.T) {
	s := openTemp(t)
	if _, err := s.GetState(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func TestAck_Idempotency(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	if err := s.SaveAck(ctx, "cmd-1", "backup", "done", ""); err != nil {
		t.Fatal(err)
	}
	a, err := s.GetAck(ctx, "cmd-1")
	if err != nil || a.Status != "done" {
		t.Fatalf("got %+v err %v", a, err)
	}
	// Re-save with new status: should overwrite.
	if err := s.SaveAck(ctx, "cmd-1", "backup", "failed", "boom"); err != nil {
		t.Fatal(err)
	}
	a, _ = s.GetAck(ctx, "cmd-1")
	if a.Status != "failed" || a.Error != "boom" {
		t.Fatalf("got %+v", a)
	}
}

func TestPruneAcks(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	_ = s.SaveAck(ctx, "old", "x", "ok", "")
	// Backdate the row to simulate age.
	if _, err := s.DB().ExecContext(ctx,
		`UPDATE last_command_acks SET acked_at = datetime('now', '-2 days') WHERE command_id = 'old'`,
	); err != nil {
		t.Fatal(err)
	}
	if err := s.PruneAcks(ctx, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetAck(ctx, "old"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected not found, got %v", err)
	}
}

func TestGetAck_ParsesAckedAt(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	if err := s.SaveAck(ctx, "cmd-ts", "backup", "done", ""); err != nil {
		t.Fatal(err)
	}
	a, err := s.GetAck(ctx, "cmd-ts")
	if err != nil {
		t.Fatal(err)
	}
	// C2: acked_at must round-trip. The old RFC3339 parse left it zero.
	if a.AckedAt.IsZero() {
		t.Fatalf("AckedAt is zero, format mismatch not fixed")
	}
	if d := time.Since(a.AckedAt); d < 0 || d > time.Hour {
		t.Fatalf("AckedAt %v not near now (delta %v)", a.AckedAt, d)
	}
}

// TestPruneAcks_DayBoundary exercises the C2 fix across a calendar-day
// boundary, where the old RFC3339-vs-datetime('now') format mismatch
// (space vs 'T', trailing 'Z') made the lexical comparison wrong: a row
// just inside the keep window could be deleted, and a row just outside it
// kept. With one canonical format the cutoff comparison is exact.
func TestPruneAcks_DayBoundary(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()

	// "keep" row: 1 hour old — must survive a 24h prune.
	_ = s.SaveAck(ctx, "fresh", "x", "ok", "")
	if _, err := s.DB().ExecContext(ctx,
		`UPDATE last_command_acks SET acked_at = datetime('now', '-1 hours') WHERE command_id = 'fresh'`,
	); err != nil {
		t.Fatal(err)
	}
	// "drop" row: 25 hours old — must be deleted by a 24h prune. 25h reliably
	// straddles midnight relative to the 1h-old row regardless of wall-clock.
	_ = s.SaveAck(ctx, "stale", "x", "ok", "")
	if _, err := s.DB().ExecContext(ctx,
		`UPDATE last_command_acks SET acked_at = datetime('now', '-25 hours') WHERE command_id = 'stale'`,
	); err != nil {
		t.Fatal(err)
	}

	if err := s.PruneAcks(ctx, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetAck(ctx, "stale"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale ack should have been pruned, got %v", err)
	}
	if _, err := s.GetAck(ctx, "fresh"); err != nil {
		t.Fatalf("fresh ack should have survived, got %v", err)
	}
}

// TestPrune covers C17: the agent-local pg_stats_snapshots and discovery_cache
// caches are pruned by age. Rows are normalized through datetime() so both the
// RFC3339 (discovery_cache) and 'YYYY-MM-DD HH:MM:SS' layouts are handled.
func TestPrune(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()

	// pg_stats_snapshots: one stale (datetime layout), one fresh.
	if _, err := s.DB().ExecContext(ctx,
		`INSERT INTO pg_stats_snapshots (captured_at, payload) VALUES (datetime('now','-2 days'), '{}')`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx,
		`INSERT INTO pg_stats_snapshots (captured_at, payload) VALUES (datetime('now'), '{}')`,
	); err != nil {
		t.Fatal(err)
	}
	// discovery_cache: a stale single row written in RFC3339 (as the real
	// producer does) to prove datetime() normalization works across layouts.
	stale := time.Now().UTC().Add(-48 * time.Hour).Format(time.RFC3339)
	if _, err := s.DB().ExecContext(ctx,
		`INSERT INTO discovery_cache (id, captured_at, payload) VALUES (1, ?, '{}')`, stale,
	); err != nil {
		t.Fatal(err)
	}

	if err := s.Prune(ctx, 24*time.Hour); err != nil {
		t.Fatal(err)
	}

	var snaps int
	if err := s.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stats_snapshots`).Scan(&snaps); err != nil {
		t.Fatal(err)
	}
	if snaps != 1 {
		t.Fatalf("expected 1 fresh pg_stats_snapshots row, got %d", snaps)
	}
	var disc int
	if err := s.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM discovery_cache`).Scan(&disc); err != nil {
		t.Fatal(err)
	}
	if disc != 0 {
		t.Fatalf("expected stale discovery_cache row pruned, got %d", disc)
	}
}

func TestFinding_LifeCycle(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	_ = s.SetFinding(ctx, LocalFinding{Code: "DISK", Severity: "warn", Details: "almost full"})
	if err := s.ClearFinding(ctx, "DISK"); err != nil {
		t.Fatal(err)
	}
}
