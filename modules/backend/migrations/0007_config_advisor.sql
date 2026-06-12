-- +goose Up
-- +goose StatementBegin
--
-- Configuration Advisor.
--
-- cluster_configurations.applied_by is nullable: auto-adoption (the
-- agent's first ConfigSnapshot lands and there's no human in the
-- loop) writes a row with applied_by IS NULL.
--
-- config_drift_events has a partial-unique on (cluster_id, actual_hash)
-- WHERE status='pending' so the per-minute snapshot ticker can upsert
-- the existing pending row on every tick instead of inserting a fresh
-- duplicate.
--

CREATE TABLE config_profiles (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name              TEXT NOT NULL,
    workload          TEXT NOT NULL,
    description       TEXT NOT NULL DEFAULT '',
    builtin           BOOLEAN NOT NULL DEFAULT false,
    walg_template     JSONB NOT NULL,
    postgres_template JSONB NOT NULL,
    schedule_template JSONB NOT NULL,
    retention_template JSONB NOT NULL,
    applicable_when   JSONB,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_by        UUID REFERENCES users(id)
);
CREATE INDEX idx_config_profiles_created_by ON config_profiles (created_by);

CREATE TABLE cluster_configurations (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    cluster_id       UUID NOT NULL REFERENCES clusters(id) ON DELETE CASCADE,
    profile_id       UUID REFERENCES config_profiles(id),
    walg_config      JSONB NOT NULL,
    postgres_config  JSONB NOT NULL,
    schedule_config  JSONB NOT NULL,
    retention_config JSONB NOT NULL,
    drift_mode       drift_mode_kind NOT NULL DEFAULT 'report-only',
    config_hash      TEXT NOT NULL,
    version          INT  NOT NULL,
    active           BOOLEAN NOT NULL,
    applied_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- Nullable: auto-adopted baselines have no human actor.
    applied_by       UUID REFERENCES users(id),
    rollback_of      UUID REFERENCES cluster_configurations(id),
    notes            TEXT NOT NULL DEFAULT '',
    UNIQUE (cluster_id, version)
);
CREATE UNIQUE INDEX idx_cluster_configurations_active
    ON cluster_configurations (cluster_id) WHERE active = true;
CREATE INDEX idx_cluster_configurations_profile     ON cluster_configurations (profile_id);
CREATE INDEX idx_cluster_configurations_applied_by  ON cluster_configurations (applied_by);

CREATE TABLE config_snapshots (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    agent_id        UUID NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    cluster_id      UUID NOT NULL REFERENCES clusters(id) ON DELETE CASCADE,
    captured_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    walg_env        JSONB,
    walg_file       TEXT,
    postgres_settings JSONB,
    walg_version    TEXT,
    snapshot_hash   TEXT NOT NULL
);
CREATE INDEX idx_config_snapshots_history ON config_snapshots (cluster_id, captured_at DESC);
CREATE INDEX idx_config_snapshots_agent   ON config_snapshots (agent_id);

CREATE TABLE config_findings (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    cluster_id      UUID NOT NULL REFERENCES clusters(id) ON DELETE CASCADE,
    code            TEXT NOT NULL,
    severity        finding_severity_kind NOT NULL,
    title           TEXT NOT NULL,
    description     TEXT NOT NULL DEFAULT '',
    impact          TEXT NOT NULL DEFAULT '',
    recommendation  TEXT NOT NULL DEFAULT '',
    status          finding_status_kind NOT NULL DEFAULT 'open',
    detected_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at     TIMESTAMPTZ,
    resolved_by     UUID REFERENCES users(id),
    resolution_note TEXT,
    UNIQUE (cluster_id, code)
);
CREATE INDEX idx_config_findings_status      ON config_findings (cluster_id, status);
CREATE INDEX idx_config_findings_resolved_by ON config_findings (resolved_by);

CREATE TABLE config_drift_events (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    cluster_id      UUID NOT NULL REFERENCES clusters(id) ON DELETE CASCADE,
    agent_id        UUID NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    detected_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    expected_hash   TEXT NOT NULL,
    actual_hash     TEXT NOT NULL,
    diff            JSONB NOT NULL,
    mode            drift_mode_kind NOT NULL,
    status          drift_status_kind NOT NULL DEFAULT 'pending',
    resolution      TEXT,
    resolved_at     TIMESTAMPTZ,
    resolved_by     UUID REFERENCES users(id)
);
CREATE INDEX idx_drift_events_open ON config_drift_events (cluster_id, status);
CREATE UNIQUE INDEX idx_drift_events_pending_unique
    ON config_drift_events (cluster_id, actual_hash) WHERE status = 'pending';
CREATE INDEX idx_drift_events_resolved_by ON config_drift_events (resolved_by);
CREATE INDEX idx_drift_events_agent       ON config_drift_events (agent_id);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS config_drift_events;
DROP TABLE IF EXISTS config_findings;
DROP TABLE IF EXISTS config_snapshots;
DROP TABLE IF EXISTS cluster_configurations;
DROP TABLE IF EXISTS config_profiles;

-- +goose StatementEnd
