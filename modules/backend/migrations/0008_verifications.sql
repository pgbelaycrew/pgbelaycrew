-- +goose Up
-- +goose StatementBegin
--
-- Verifications L1-L4, sandbox runs, attestations, signing keys.
--
-- verification_runs.log_lines is JSONB and inline (the verification
-- pipeline emits a small fixed handful of lines per run, one per
-- breakdown stage — restore_logs handles the chatty case for restores).
-- Migrate to a sibling table only if a future scenario engine starts
-- emitting per-line streams.
--
-- attestation_signing_keys is a single-active table; the rotation
-- worker swaps the active row.
--

CREATE TABLE verification_scenarios (
    cluster_id UUID PRIMARY KEY REFERENCES clusters(id) ON DELETE CASCADE,
    config     JSONB NOT NULL,
    version    INT NOT NULL DEFAULT 1,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_by UUID REFERENCES users(id)
);
CREATE INDEX idx_verification_scenarios_updated_by ON verification_scenarios (updated_by);

CREATE TABLE verification_assertions (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    cluster_id  UUID NOT NULL REFERENCES clusters(id) ON DELETE CASCADE,
    name        TEXT NOT NULL,
    sql         TEXT NOT NULL,
    expected    JSONB NOT NULL,
    severity    TEXT NOT NULL CHECK (severity IN ('critical','important','info')),
    enabled     BOOLEAN NOT NULL DEFAULT true,
    levels      JSONB NOT NULL DEFAULT '["L3","L4"]'::jsonb,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (cluster_id, name)
);

CREATE TABLE verification_runs (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    cluster_id           UUID NOT NULL REFERENCES clusters(id),
    backup_id            UUID NOT NULL REFERENCES backup_runs(id),
    level                verification_level_kind NOT NULL,
    status               verification_status_kind NOT NULL DEFAULT 'queued',
    sandbox_driver       sandbox_driver_kind,
    sandbox_endpoint     TEXT,
    started_at           TIMESTAMPTZ,
    completed_at         TIMESTAMPTZ,
    rto_measured_seconds INT,
    duration_seconds     INT,
    assertion_results    JSONB NOT NULL DEFAULT '[]'::jsonb,
    log_lines            JSONB NOT NULL DEFAULT '[]'::jsonb,
    error_message        TEXT,
    rto_breakdown        JSONB NOT NULL DEFAULT '{}'::jsonb,
    attestation_id       UUID,
    scenario_version     INT,
    target_time          TIMESTAMPTZ
);
CREATE INDEX idx_verification_runs_cluster ON verification_runs (cluster_id, started_at DESC);
CREATE INDEX idx_verification_runs_level   ON verification_runs (cluster_id, level, status);
CREATE INDEX idx_verification_runs_backup  ON verification_runs (backup_id);

CREATE TABLE attestations (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    verification_id UUID NOT NULL REFERENCES verification_runs(id),
    cluster_id      UUID NOT NULL REFERENCES clusters(id),
    backup_id       UUID NOT NULL REFERENCES backup_runs(id),
    level           verification_level_kind NOT NULL,
    rto_seconds     INT NOT NULL,
    signed_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    signing_key_id  UUID NOT NULL,
    signature       BYTEA NOT NULL,
    canonical_json  TEXT NOT NULL
);
CREATE INDEX idx_attestations_cluster      ON attestations (cluster_id, signed_at DESC);
CREATE INDEX idx_attestations_verification ON attestations (verification_id);
CREATE INDEX idx_attestations_backup       ON attestations (backup_id);

-- Console-owned signing keys (Ed25519). Swap the active row to rotate.
CREATE TABLE attestation_signing_keys (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    public_key            BYTEA NOT NULL,
    private_key_encrypted BYTEA NOT NULL,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    active                BOOLEAN NOT NULL DEFAULT true
);
CREATE UNIQUE INDEX idx_attestation_keys_active
    ON attestation_signing_keys (active) WHERE active = true;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS attestation_signing_keys;
DROP TABLE IF EXISTS attestations;
DROP TABLE IF EXISTS verification_runs;
DROP TABLE IF EXISTS verification_assertions;
DROP TABLE IF EXISTS verification_scenarios;

-- +goose StatementEnd
