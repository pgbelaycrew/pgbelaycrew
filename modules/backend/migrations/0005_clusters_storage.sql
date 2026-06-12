-- +goose Up
-- +goose StatementBegin
--
-- Clusters, storage backends, agents.
--
-- Storage backends ship with a partial-unique-on-active-name index so
-- the operator can re-create a backend with a previously soft-deleted
-- name without a 23505. Credentials live in their own table, encrypted
-- under the sealed master key envelope (DEK wrapped + creds blob), with
-- exactly one 'primary' role per backend.
--
-- Clusters carry a UNIQUE INDEX on (name) WHERE deleted_at IS NULL so
-- two simultaneous creates can't produce duplicates and a soft-deleted
-- name can be reused.
--
-- agents carry the optional machine_id field (Linux /etc/machine-id).
-- Two indexes cover dedup and reverse lookup. Legacy agents that don't
-- emit machine_id keep the (cluster, hostname) revoke-on-re-enroll
-- behaviour.
--

CREATE TABLE storage_backends (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name             TEXT NOT NULL,
    type             storage_type_kind NOT NULL,
    provider         storage_provider_kind NOT NULL,
    endpoint         TEXT,
    region           TEXT NOT NULL,
    bucket           TEXT NOT NULL,
    versioning       BOOLEAN NOT NULL DEFAULT false,
    object_lock      BOOLEAN NOT NULL DEFAULT false,
    status           storage_status_kind NOT NULL DEFAULT 'unknown',
    last_checked_at  TIMESTAMPTZ,
    last_check_error TEXT,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at       TIMESTAMPTZ
);
CREATE INDEX idx_storage_backends_active ON storage_backends (deleted_at) WHERE deleted_at IS NULL;
CREATE UNIQUE INDEX uq_storage_backends_name_active
    ON storage_backends (name) WHERE deleted_at IS NULL;

CREATE TABLE storage_credentials (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    storage_backend_id UUID NOT NULL REFERENCES storage_backends(id) ON DELETE CASCADE,
    role               TEXT NOT NULL CHECK (role IN ('primary','secondary','revoked')),
    encrypted_blob     BYTEA NOT NULL,
    dek_wrapped        BYTEA NOT NULL,
    fingerprint        TEXT  NOT NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    promoted_at        TIMESTAMPTZ,
    revoked_at         TIMESTAMPTZ,
    revoked_by         UUID REFERENCES users(id)
);
CREATE INDEX idx_storage_credentials_lookup ON storage_credentials (storage_backend_id, role);
CREATE UNIQUE INDEX idx_storage_credentials_primary
    ON storage_credentials (storage_backend_id) WHERE role = 'primary';
CREATE INDEX idx_storage_credentials_revoked_by ON storage_credentials (revoked_by);

CREATE TABLE storage_probes (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    storage_backend_id UUID NOT NULL REFERENCES storage_backends(id) ON DELETE CASCADE,
    probed_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    status             storage_status_kind NOT NULL,
    latency_ms         INT,
    error_message      TEXT,
    versioning         BOOLEAN,
    object_lock        BOOLEAN
);
CREATE INDEX idx_storage_probes_history ON storage_probes (storage_backend_id, probed_at DESC);

CREATE TABLE clusters (
    id                     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name                   TEXT NOT NULL,
    description            TEXT NOT NULL DEFAULT '',
    criticality            criticality_kind NOT NULL,
    pg_version             TEXT NOT NULL DEFAULT '',
    extensions             JSONB NOT NULL DEFAULT '[]'::jsonb,
    size_bytes             BIGINT NOT NULL DEFAULT 0,
    -- live_size_bytes is the polled SUM(pg_database_size(datname))
    -- captured by the size collector every 30s; takes precedence over
    -- size_bytes (frozen between backups) when populated.
    live_size_bytes        BIGINT,
    live_size_collected_at TIMESTAMPTZ,
    storage_backend_id     UUID REFERENCES storage_backends(id),
    schedule_cron          TEXT NOT NULL DEFAULT '',
    rto_target_seconds     INT NOT NULL,
    rpo_target_seconds     INT NOT NULL,
    rto_measured_seconds   INT,
    rpo_measured_seconds   INT,
    health                 cluster_health NOT NULL DEFAULT 'unknown',
    last_backup_at         TIMESTAMPTZ,
    next_backup_at         TIMESTAMPTZ,
    pending_deletion       JSONB,
    created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at             TIMESTAMPTZ
);
CREATE INDEX idx_clusters_active     ON clusters (deleted_at) WHERE deleted_at IS NULL;
CREATE INDEX idx_clusters_health     ON clusters (health) WHERE deleted_at IS NULL;
-- Active-only name uniqueness: two clusters with the same name can't
-- coexist while both are live; a soft-deleted name can be reused.
CREATE UNIQUE INDEX uq_clusters_name_active
    ON clusters (name) WHERE deleted_at IS NULL;
CREATE INDEX idx_clusters_storage_backend ON clusters (storage_backend_id);

CREATE TABLE agents (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    cluster_id       UUID NOT NULL REFERENCES clusters(id) ON DELETE CASCADE,
    hostname         TEXT NOT NULL,
    machine_id       TEXT,                          -- /etc/machine-id; NULL = legacy agent
    role             agent_role_kind NOT NULL,
    version          TEXT NOT NULL DEFAULT '',
    cert_fingerprint TEXT NOT NULL UNIQUE,
    status           agent_status_kind NOT NULL DEFAULT 'offline',
    last_seen_at     TIMESTAMPTZ,
    enrolled_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_at       TIMESTAMPTZ
);
CREATE INDEX idx_agents_cluster_status        ON agents (cluster_id, status);
CREATE INDEX idx_agents_cluster_machine
    ON agents (cluster_id, machine_id) WHERE machine_id IS NOT NULL;
CREATE UNIQUE INDEX idx_agents_cluster_machine_active
    ON agents (cluster_id, machine_id)
    WHERE revoked_at IS NULL AND machine_id IS NOT NULL;

-- agent_certificates already exists from 0002; wire the agent_id FK now.
ALTER TABLE agent_certificates
    ADD CONSTRAINT agent_certificates_agent_fk
    FOREIGN KEY (agent_id) REFERENCES agents(id) ON DELETE SET NULL;
CREATE INDEX idx_agent_certs_agent ON agent_certificates (agent_id);

CREATE TABLE agent_discovery (
    agent_id                       UUID PRIMARY KEY REFERENCES agents(id) ON DELETE CASCADE,
    captured_at                    TIMESTAMPTZ NOT NULL DEFAULT now(),
    pg_version                     TEXT,
    extensions                     JSONB,
    pg_settings                    JSONB,
    db_size_bytes                  BIGINT,
    wal_lsn                        TEXT,
    last_archived_wal_age_seconds  INT
);

CREATE TABLE agent_commands (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    agent_id      UUID NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    kind          TEXT NOT NULL,
    payload       JSONB NOT NULL,
    status        TEXT NOT NULL DEFAULT 'queued'
                       CHECK (status IN ('queued','sent','acked','failed','timeout')),
    queued_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    sent_at       TIMESTAMPTZ,
    acked_at      TIMESTAMPTZ,
    error_message TEXT
);
CREATE INDEX idx_agent_commands_pending ON agent_commands (agent_id, status)
    WHERE status IN ('queued','sent');

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE agent_certificates DROP CONSTRAINT IF EXISTS agent_certificates_agent_fk;
DROP TABLE IF EXISTS agent_commands;
DROP TABLE IF EXISTS agent_discovery;
DROP TABLE IF EXISTS agents;
DROP TABLE IF EXISTS clusters;
DROP TABLE IF EXISTS storage_probes;
DROP TABLE IF EXISTS storage_credentials;
DROP TABLE IF EXISTS storage_backends;

-- +goose StatementEnd
