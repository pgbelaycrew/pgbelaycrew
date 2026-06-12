-- +goose Up
-- +goose StatementBegin
--
-- Restore orchestration.
--
-- restore_runs ships from day one with the upgrade-test fields
-- (target_pg_version, upgrade_method, is_upgrade_test) plus the
-- CHECK that an upgrade test must use the sandbox intent. The two
-- "drill" / "real" cluster_modes apply to restore-cluster only.
--
-- restore_logs is a sibling table (per-line streams from wal-g /
-- pg_ctl) so the chatty path doesn't bloat restore_runs.stages JSONB
-- on every UPDATE.
--
-- restore_extensions_check carries both the original phase-1 fields
-- (extensions_diff, compatible) and the phase-2 preflight fields
-- (target_extensions_available, missing_in_target, preflight_at).
--

CREATE TABLE restore_runs (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    cluster_id          UUID NOT NULL REFERENCES clusters(id),
    intent              restore_intent_kind NOT NULL,
    cluster_mode        TEXT CHECK (cluster_mode IN ('drill','real')),
    status              restore_status_kind NOT NULL DEFAULT 'pending',
    target_type         restore_target_type_kind NOT NULL,
    target_lsn          TEXT,
    target_time         TIMESTAMPTZ,
    target_name         TEXT,
    target_backup_id    UUID REFERENCES backup_runs(id),
    sandbox_driver      sandbox_driver_kind,
    sandbox_endpoint    TEXT,
    expires_at          TIMESTAMPTZ,
    started_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at        TIMESTAMPTZ,
    requested_by        UUID NOT NULL REFERENCES users(id),
    requested_reason    TEXT,
    approvals           JSONB NOT NULL DEFAULT '[]'::jsonb,
    approval_request_id UUID REFERENCES approval_requests(id),
    abort_requested     BOOLEAN NOT NULL DEFAULT false,
    abort_reason        TEXT,
    recovered_tables    JSONB NOT NULL DEFAULT '[]'::jsonb,
    copy_back_at        TIMESTAMPTZ,
    stages              JSONB NOT NULL DEFAULT '[]'::jsonb,
    target_pg_version   TEXT,
    upgrade_method      upgrade_method_kind,
    is_upgrade_test     BOOLEAN NOT NULL DEFAULT false,
    CONSTRAINT restore_runs_upgrade_test_intent
        CHECK (
            is_upgrade_test = false
            OR (intent = 'sandbox' AND target_pg_version IS NOT NULL)
        )
);
CREATE INDEX idx_restore_runs_cluster ON restore_runs (cluster_id, started_at DESC);
CREATE INDEX idx_restore_runs_active  ON restore_runs (status)
    WHERE status IN ('pending','awaiting-approval','running');
CREATE INDEX idx_restore_runs_upgrade_test
    ON restore_runs (cluster_id, target_pg_version, started_at DESC)
    WHERE is_upgrade_test = true;
-- FK indexes — used by user-suspension cascades and "restores by user".
CREATE INDEX idx_restore_runs_requested_by ON restore_runs (requested_by);
CREATE INDEX idx_restore_runs_target_backup ON restore_runs (target_backup_id);
CREATE INDEX idx_restore_runs_approval ON restore_runs (approval_request_id);

CREATE TABLE restore_extensions_check (
    restore_run_id              UUID PRIMARY KEY REFERENCES restore_runs(id) ON DELETE CASCADE,
    backup_pg_version           TEXT NOT NULL,
    target_pg_version           TEXT NOT NULL,
    extensions_diff             JSONB NOT NULL,
    compatible                  BOOLEAN NOT NULL,
    target_extensions_available JSONB,
    missing_in_target           JSONB,
    preflight_at                TIMESTAMPTZ,
    checked_at                  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE restore_logs (
    id     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    run_id UUID NOT NULL REFERENCES restore_runs(id) ON DELETE CASCADE,
    seq    BIGINT NOT NULL,
    stage  TEXT NOT NULL DEFAULT '',
    level  TEXT NOT NULL DEFAULT 'info',
    line   TEXT NOT NULL,
    ts     TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (run_id, seq)
);
CREATE INDEX idx_restore_logs_run_seq ON restore_logs (run_id, seq);
CREATE INDEX idx_restore_logs_run_ts  ON restore_logs (run_id, ts DESC);

CREATE TABLE restore_upgrade_assertions (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    restore_run_id UUID NOT NULL REFERENCES restore_runs(id) ON DELETE CASCADE,
    name           TEXT NOT NULL,
    severity       TEXT NOT NULL DEFAULT 'error',
    passed         BOOLEAN NOT NULL,
    expected       TEXT,
    actual         TEXT,
    detail         TEXT,
    recorded_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_restore_upgrade_assertions_run ON restore_upgrade_assertions (restore_run_id);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS restore_upgrade_assertions;
DROP TABLE IF EXISTS restore_logs;
DROP TABLE IF EXISTS restore_extensions_check;
DROP TABLE IF EXISTS restore_runs;

-- +goose StatementEnd
