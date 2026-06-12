-- SPDX-License-Identifier: AGPL-3.0-or-later
-- +goose Up
-- +goose StatementBegin

-- wal_archive_status used to be populated by the console dialing every
-- primary's pg_stat_archiver directly (superuser DSN + console→host network
-- path — broken in production where PGBC_PG_SUPERUSER_PASSWORD gating
-- refuses the connection). It is now fed from the agent's DiscoveryReport,
-- which carries the pg_stat_archiver snapshot read over the agent's local
-- socket. archive_mode / archive_command move here too (previously probed
-- live from pg_settings on every read) so the read path is a pure console-DB
-- lookup. last_failed_at backs the config-advisor's "WAL archiving failed
-- recently" rule.
ALTER TABLE wal_archive_status
    ADD COLUMN IF NOT EXISTS archive_mode    TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS archive_command TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS last_failed_at  TIMESTAMPTZ;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE wal_archive_status
    DROP COLUMN IF EXISTS archive_mode,
    DROP COLUMN IF EXISTS archive_command,
    DROP COLUMN IF EXISTS last_failed_at;
-- +goose StatementEnd
