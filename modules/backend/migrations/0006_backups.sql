-- +goose Up
-- +goose StatementBegin
--
-- Backup policies, runs, WAL archive status.
--
-- backup_policies are versioned: every change inserts a new row with
-- version+1 and active=true on the new row, active=false on the old.
-- The partial unique index guarantees exactly one active policy per
-- cluster.
--
-- backup_runs track every wal-g invocation. The columns triggered_by,
-- deleted_by reference users(id) and previously had no index — making
-- a user delete cascade scan the table. We add explicit FK indexes.
-- The (cluster_id, started_at DESC) index is the hot path for the
-- backups list.
--

CREATE TABLE backup_policies (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    cluster_id         UUID NOT NULL REFERENCES clusters(id) ON DELETE CASCADE,
    storage_backend_id UUID NOT NULL REFERENCES storage_backends(id),
    full_schedule      TEXT NOT NULL,
    delta_schedule     TEXT,
    retention_days     INT  NOT NULL,
    retention_min_fulls INT NOT NULL,
    compression        TEXT NOT NULL CHECK (compression IN ('zstd','lz4','none')),
    encryption_enabled BOOLEAN NOT NULL DEFAULT true,
    walg_extra         JSONB NOT NULL DEFAULT '{}'::jsonb,
    version            INT  NOT NULL,
    active             BOOLEAN NOT NULL,
    applied_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    applied_by         UUID NOT NULL REFERENCES users(id),
    notes              TEXT NOT NULL DEFAULT '',
    UNIQUE (cluster_id, version)
);
CREATE UNIQUE INDEX idx_backup_policies_active
    ON backup_policies (cluster_id) WHERE active = true;
CREATE INDEX idx_backup_policies_storage_backend ON backup_policies (storage_backend_id);
CREATE INDEX idx_backup_policies_applied_by      ON backup_policies (applied_by);

CREATE TABLE backup_runs (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    cluster_id         UUID NOT NULL REFERENCES clusters(id),
    agent_id           UUID REFERENCES agents(id),
    storage_backend_id UUID NOT NULL REFERENCES storage_backends(id),
    type               backup_type_kind NOT NULL,
    trigger            backup_trigger_kind NOT NULL,
    triggered_by       UUID REFERENCES users(id),
    triggered_reason   TEXT,
    status             backup_status_kind NOT NULL DEFAULT 'queued',
    started_at         TIMESTAMPTZ,
    completed_at       TIMESTAMPTZ,
    duration_seconds   INT,
    size_bytes         BIGINT NOT NULL DEFAULT 0,
    lsn_start          TEXT,
    lsn_end            TEXT,
    walg_backup_name   TEXT,
    sha256             TEXT,
    pg_version         TEXT,
    extensions         JSONB,
    progress           JSONB,
    error_message      TEXT,
    deleted_at         TIMESTAMPTZ,
    deleted_by         UUID REFERENCES users(id)
);
CREATE INDEX idx_backup_runs_cluster_started ON backup_runs (cluster_id, started_at DESC);
CREATE INDEX idx_backup_runs_active_full     ON backup_runs (cluster_id, type, status) WHERE deleted_at IS NULL;
-- FK indexes — audit cascade scans, "show backups by user" filter.
CREATE INDEX idx_backup_runs_triggered_by ON backup_runs (triggered_by) WHERE triggered_by IS NOT NULL;
CREATE INDEX idx_backup_runs_deleted_by   ON backup_runs (deleted_by)   WHERE deleted_by IS NOT NULL;
CREATE INDEX idx_backup_runs_agent        ON backup_runs (agent_id)     WHERE agent_id IS NOT NULL;
CREATE INDEX idx_backup_runs_storage      ON backup_runs (storage_backend_id);

CREATE TABLE wal_archive_status (
    cluster_id         UUID PRIMARY KEY REFERENCES clusters(id) ON DELETE CASCADE,
    last_archived_lsn  TEXT,
    last_archived_at   TIMESTAMPTZ,
    failed_count_24h   INT NOT NULL DEFAULT 0,
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS wal_archive_status;
DROP TABLE IF EXISTS backup_runs;
DROP TABLE IF EXISTS backup_policies;

-- +goose StatementEnd
