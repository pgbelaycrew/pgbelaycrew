-- SPDX-License-Identifier: AGPL-3.0-or-later
-- +goose Up
-- +goose StatementBegin

-- WP11 / J1: the retention worker prunes the two largest tables with
-- `DELETE ... WHERE <ts> < cutoff ORDER BY <ts> LIMIT n`, but neither had
-- a supporting index on the swept column:
--   - restore_logs indexes all lead with run_id (idx_restore_logs_run_seq,
--     idx_restore_logs_run_ts) → the cutoff sweep on `ts` full-scans.
--   - event_log indexes are partial `WHERE persistent = true`, but the
--     non-persistent rows (the bulk of the swept set) are not covered.
-- Add full (non-partial) indexes on the exact columns the sweep orders by.
CREATE INDEX IF NOT EXISTS idx_restore_logs_ts ON restore_logs (ts);
CREATE INDEX IF NOT EXISTS idx_event_log_occurred_at ON event_log (occurred_at);

-- WP11 / J2: scheduler/offline hot paths scanned full tables every tick.
--   - The backup scheduler polls `clusters WHERE next_backup_at <= now()`
--     among live clusters (deleted_at IS NULL).
--   - The offline sweep walks `agents` by last_seen_at among non-revoked
--     agents (revoked_at IS NULL).
-- Partial indexes keep them small (soft-deleted/revoked rows excluded).
CREATE INDEX IF NOT EXISTS idx_clusters_next_backup_at
    ON clusters (next_backup_at) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_agents_last_seen_at
    ON agents (last_seen_at) WHERE revoked_at IS NULL;

-- WP11 / J6: idx_attestations_verification (non-unique, 0008) is fully
-- shadowed by idx_attestations_verification_unique (UNIQUE, 0016) on the
-- same single column → redundant, doubles write cost. Drop the non-unique
-- one; the unique index serves every lookup it served.
DROP INDEX IF EXISTS idx_attestations_verification;

-- WP11 / J7: team_invites.token_hash had no index and no uniqueness guard,
-- so accept-by-token did a full scan and a hash collision/replay could
-- match multiple rows (unlike webhook_tokens.token_hash UNIQUE). Enforce
-- uniqueness; the index also serves the lookup.
CREATE UNIQUE INDEX IF NOT EXISTS idx_team_invites_token_hash
    ON team_invites (token_hash);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP INDEX IF EXISTS idx_team_invites_token_hash;

-- Restore the non-unique attestations index dropped above so a down-migration
-- returns the schema to its pre-0018 shape.
CREATE INDEX IF NOT EXISTS idx_attestations_verification
    ON attestations (verification_id);

DROP INDEX IF EXISTS idx_agents_last_seen_at;
DROP INDEX IF EXISTS idx_clusters_next_backup_at;
DROP INDEX IF EXISTS idx_event_log_occurred_at;
DROP INDEX IF EXISTS idx_restore_logs_ts;

-- +goose StatementEnd
