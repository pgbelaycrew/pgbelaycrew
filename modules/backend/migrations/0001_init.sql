-- +goose Up
-- +goose StatementBegin
--
-- Foundations: extensions, idempotency middleware backing store, and the
-- shared enum-as-domain types every later table draws from. Domains are
-- TEXT + CHECK so adding a value is a single ALTER DOMAIN, not a full
-- ALTER TYPE dance.
--

CREATE EXTENSION IF NOT EXISTS pgcrypto;

-- Idempotency-Key middleware backing store. Expired rows are purged by
-- the retention worker that ships in 0013.
CREATE TABLE idempotency_keys (
    key             TEXT PRIMARY KEY,
    actor_id        UUID,
    request_hash    TEXT NOT NULL,
    response_status INT NOT NULL,
    response_body   BYTEA,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at      TIMESTAMPTZ NOT NULL DEFAULT now() + INTERVAL '24 hours'
);
CREATE INDEX idx_idempotency_expires ON idempotency_keys (expires_at);

-- Shared enum-as-domain types.
CREATE DOMAIN criticality_kind AS TEXT
    CHECK (VALUE IN ('critical', 'high', 'medium', 'low'));

CREATE DOMAIN cluster_health AS TEXT
    CHECK (VALUE IN ('healthy', 'warning', 'critical', 'unknown'));

CREATE DOMAIN agent_status_kind AS TEXT
    CHECK (VALUE IN ('online', 'offline', 'degraded'));

CREATE DOMAIN agent_role_kind AS TEXT
    CHECK (VALUE IN ('primary', 'replica'));

CREATE DOMAIN backup_type_kind AS TEXT
    CHECK (VALUE IN ('full', 'delta', 'wal'));

CREATE DOMAIN backup_status_kind AS TEXT
    CHECK (VALUE IN ('queued', 'running', 'success', 'failed', 'aborted'));

CREATE DOMAIN backup_trigger_kind AS TEXT
    CHECK (VALUE IN ('scheduled', 'manual', 'pre-event'));

CREATE DOMAIN storage_type_kind AS TEXT
    CHECK (VALUE IN ('s3', 'gcs', 'azure'));

CREATE DOMAIN storage_provider_kind AS TEXT
    CHECK (VALUE IN ('aws', 'scaleway', 'ovh', 'minio', 'cloudflare-r2', 'gcp', 'azure', 'other'));

CREATE DOMAIN storage_status_kind AS TEXT
    CHECK (VALUE IN ('connected', 'degraded', 'inaccessible', 'unknown'));

CREATE DOMAIN verification_level_kind AS TEXT
    CHECK (VALUE IN ('L1', 'L2', 'L3', 'L4'));

CREATE DOMAIN verification_status_kind AS TEXT
    CHECK (VALUE IN ('queued', 'running', 'success', 'failed'));

CREATE DOMAIN sandbox_driver_kind AS TEXT
    CHECK (VALUE IN ('docker', 'k8s', 'ec2', 'host'));

CREATE DOMAIN restore_intent_kind AS TEXT
    CHECK (VALUE IN ('sandbox', 'recover-data', 'restore-cluster', 'emergency'));

CREATE DOMAIN restore_target_type_kind AS TEXT
    CHECK (VALUE IN ('latest', 'time', 'lsn', 'name'));

CREATE DOMAIN restore_status_kind AS TEXT
    CHECK (VALUE IN ('pending', 'awaiting-approval', 'running', 'success', 'failed', 'aborted'));

-- restore_point_mode_kind ships with all four modes from the start
-- (the original schema had `light/safe/paranoid` and 0014 added `enough`
-- as a fourth value; the consolidated version bakes it in).
CREATE DOMAIN restore_point_mode_kind AS TEXT
    CHECK (VALUE IN ('light', 'enough', 'safe', 'paranoid'));

CREATE DOMAIN restore_point_status_kind AS TEXT
    CHECK (VALUE IN ('creating', 'valid', 'incomplete', 'expired', 'consumed'));

CREATE DOMAIN finding_severity_kind AS TEXT
    CHECK (VALUE IN ('critical', 'important', 'suggestion', 'info'));

CREATE DOMAIN finding_status_kind AS TEXT
    CHECK (VALUE IN ('open', 'resolved', 'ignored'));

CREATE DOMAIN drift_mode_kind AS TEXT
    CHECK (VALUE IN ('report-only', 'pause-on-drift', 'enforce'));

CREATE DOMAIN drift_status_kind AS TEXT
    CHECK (VALUE IN ('pending', 'resolved', 'reported'));

CREATE DOMAIN compliance_framework_kind AS TEXT
    CHECK (VALUE IN ('soc2', 'iso27001', 'hipaa', 'gdpr', 'pci-dss'));

CREATE DOMAIN control_status_kind AS TEXT
    CHECK (VALUE IN ('pass', 'warn', 'fail', 'unknown'));

CREATE DOMAIN evidence_freshness_kind AS TEXT
    CHECK (VALUE IN ('fresh', 'aging', 'stale', 'expired'));

CREATE DOMAIN audit_status_kind AS TEXT
    CHECK (VALUE IN ('success', 'failure', 'info', 'warn'));

CREATE DOMAIN team_role_kind AS TEXT
    CHECK (VALUE IN ('viewer', 'operator', 'admin'));

CREATE DOMAIN team_member_status_kind AS TEXT
    CHECK (VALUE IN ('active', 'suspended'));

CREATE DOMAIN approval_status_kind AS TEXT
    CHECK (VALUE IN ('pending', 'granted', 'rejected', 'expired'));

-- Upgrade-test method (sandbox restore into a different PG major).
-- Native ENUM here because the value is referenced from a CHECK
-- constraint on restore_runs and we want the planner to be able to
-- index-prune on the column.
CREATE TYPE upgrade_method_kind AS ENUM ('dump-restore', 'pg_upgrade');

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TYPE IF EXISTS upgrade_method_kind;
DROP DOMAIN IF EXISTS approval_status_kind;
DROP DOMAIN IF EXISTS team_member_status_kind;
DROP DOMAIN IF EXISTS team_role_kind;
DROP DOMAIN IF EXISTS audit_status_kind;
DROP DOMAIN IF EXISTS evidence_freshness_kind;
DROP DOMAIN IF EXISTS control_status_kind;
DROP DOMAIN IF EXISTS compliance_framework_kind;
DROP DOMAIN IF EXISTS drift_status_kind;
DROP DOMAIN IF EXISTS drift_mode_kind;
DROP DOMAIN IF EXISTS finding_status_kind;
DROP DOMAIN IF EXISTS finding_severity_kind;
DROP DOMAIN IF EXISTS restore_point_status_kind;
DROP DOMAIN IF EXISTS restore_point_mode_kind;
DROP DOMAIN IF EXISTS restore_status_kind;
DROP DOMAIN IF EXISTS restore_target_type_kind;
DROP DOMAIN IF EXISTS restore_intent_kind;
DROP DOMAIN IF EXISTS sandbox_driver_kind;
DROP DOMAIN IF EXISTS verification_status_kind;
DROP DOMAIN IF EXISTS verification_level_kind;
DROP DOMAIN IF EXISTS storage_status_kind;
DROP DOMAIN IF EXISTS storage_provider_kind;
DROP DOMAIN IF EXISTS storage_type_kind;
DROP DOMAIN IF EXISTS backup_trigger_kind;
DROP DOMAIN IF EXISTS backup_status_kind;
DROP DOMAIN IF EXISTS backup_type_kind;
DROP DOMAIN IF EXISTS agent_role_kind;
DROP DOMAIN IF EXISTS agent_status_kind;
DROP DOMAIN IF EXISTS cluster_health;
DROP DOMAIN IF EXISTS criticality_kind;
DROP TABLE IF EXISTS idempotency_keys;

-- +goose StatementEnd
