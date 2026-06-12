-- +goose Up
-- +goose StatementBegin
--
-- Auth + RBAC + PKI + multi-approval engine.
--
-- The auth side is straightforward: users, roles (viewer/operator/admin),
-- per-user role grants (cluster-scoped or global), sessions, and OIDC
-- enrollment hooks.
--
-- The PKI side ships with the full lifecycle from day one (the schema
-- previously evolved in two steps with a `boolean active` flag → status
-- enum migration; we now skip directly to the enum). pki_ca rows can be
-- in 'active', 'pending', 'retiring', 'retired', 'compromised', or
-- 'purged' state. Trust pool composition is a query over status, so a
-- mid-rollover deployment trusts the union of (active, pending,
-- retiring, compromised) without reshuffling the table.
--
-- agent_certificates carry the issuing ca_id and a needs_reenrollment
-- flag so the rotation worker can mark agents that didn't ack the trust
-- update before their window expired.
--
-- Approvals: approval_requests + approvals are the dual-control engine
-- every destructive action (cluster delete, restore-cluster real,
-- emergency restore, master-key rotate/revoke, CA rollover/revoke)
-- routes through. The partial unique index on (resource_type,
-- resource_id) WHERE status='pending' guarantees only one open request
-- per resource at a time.
--

CREATE TABLE users (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    email         TEXT UNIQUE NOT NULL,
    oidc_subject  TEXT UNIQUE,
    name          TEXT,
    status        team_member_status_kind NOT NULL DEFAULT 'active',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_login_at TIMESTAMPTZ
);

CREATE TABLE roles (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name        team_role_kind UNIQUE NOT NULL,
    permissions JSONB NOT NULL
);

INSERT INTO roles (id, name, permissions) VALUES
    ('00000000-0000-0000-0000-000000000001', 'viewer',
     '[
        {"resource":"cluster","action":"read"},
        {"resource":"backup","action":"read"},
        {"resource":"verification","action":"read"},
        {"resource":"restore_point","action":"read"},
        {"resource":"finding","action":"read"},
        {"resource":"audit","action":"read"},
        {"resource":"compliance","action":"read"},
        {"resource":"team","action":"read"}
      ]'::jsonb),
    ('00000000-0000-0000-0000-000000000002', 'operator',
     '[
        {"resource":"cluster","action":"read"},
        {"resource":"cluster","action":"update"},
        {"resource":"backup","action":"read"},
        {"resource":"backup","action":"create"},
        {"resource":"backup","action":"abort"},
        {"resource":"verification","action":"read"},
        {"resource":"verification","action":"create"},
        {"resource":"verification","action":"abort"},
        {"resource":"restore","action":"create"},
        {"resource":"restore","action":"approve"},
        {"resource":"restore","action":"abort"},
        {"resource":"restore_point","action":"read"},
        {"resource":"restore_point","action":"create"},
        {"resource":"restore_point","action":"extend"},
        {"resource":"restore_point","action":"revert"},
        {"resource":"finding","action":"read"},
        {"resource":"finding","action":"update"},
        {"resource":"config","action":"read"},
        {"resource":"config","action":"propose"},
        {"resource":"config","action":"dry-run"},
        {"resource":"config","action":"apply"},
        {"resource":"agent","action":"revoke"},
        {"resource":"audit","action":"read"},
        {"resource":"compliance","action":"read"},
        {"resource":"approval","action":"decide"},
        {"resource":"team","action":"read"}
      ]'::jsonb),
    ('00000000-0000-0000-0000-000000000003', 'admin',
     '[
        {"resource":"*","action":"*"}
      ]'::jsonb);

-- user_roles: cluster_id is nullable for "global" grants. The two partial
-- unique indexes split the namespace cleanly:
--   * idx_user_roles_global  → at most one global grant per (user,role).
--   * idx_user_roles_scoped  → at most one cluster-scoped grant per
--                              (user,role,cluster).
-- Together they replace the old (user_id,role_id,cluster_id) PK that
-- couldn't represent NULLs.
CREATE TABLE user_roles (
    user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role_id    UUID NOT NULL REFERENCES roles(id),
    cluster_id UUID,
    granted_by UUID REFERENCES users(id),
    granted_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX idx_user_roles_global
    ON user_roles (user_id, role_id) WHERE cluster_id IS NULL;
CREATE UNIQUE INDEX idx_user_roles_scoped
    ON user_roles (user_id, role_id, cluster_id) WHERE cluster_id IS NOT NULL;
-- FK index — covers the granted_by reference for fast reverse lookups
-- when a user is suspended/removed.
CREATE INDEX idx_user_roles_granted_by ON user_roles (granted_by);

CREATE TABLE sessions (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id            UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    issued_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at         TIMESTAMPTZ NOT NULL,
    refresh_token_hash BYTEA NOT NULL,
    user_agent         TEXT,
    ip_addr            INET,
    revoked_at         TIMESTAMPTZ
);
CREATE INDEX idx_sessions_user ON sessions (user_id, revoked_at);

-- pki_ca: full lifecycle from day one. status replaces the old `active`
-- bool. cert_pem is kept for purged rows (audit) but private_key_encrypted
-- is wiped — enforced by the purged_has_no_key check.
CREATE TABLE pki_ca (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    cert_pem              BYTEA NOT NULL,
    private_key_encrypted BYTEA NOT NULL,
    status                TEXT  NOT NULL
                          CHECK (status IN ('active','pending','retiring','retired','compromised','purged')),
    subject_cn            TEXT,
    not_before            TIMESTAMPTZ,
    not_after             TIMESTAMPTZ,
    fingerprint           TEXT,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT pki_ca_purged_has_no_key
        CHECK ((status = 'purged') = (octet_length(private_key_encrypted) = 0))
);
CREATE UNIQUE INDEX pki_ca_one_active  ON pki_ca ((1)) WHERE status = 'active';
CREATE UNIQUE INDEX pki_ca_one_pending ON pki_ca ((1)) WHERE status = 'pending';
CREATE INDEX idx_pki_ca_status ON pki_ca (status, created_at DESC);

-- agent_certificates carry the issuing ca_id (so the rotation worker
-- can count agents migrated under the new CA) and the needs_reenrollment
-- flag (set when the agent missed the trust-window propagation deadline).
-- The agent_id FK is added later in 0005, after agents exists.
CREATE TABLE agent_certificates (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    agent_id           UUID,
    ca_id              UUID REFERENCES pki_ca(id),
    fingerprint        TEXT UNIQUE NOT NULL,
    serial             TEXT NOT NULL,
    issued_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at         TIMESTAMPTZ NOT NULL,
    revoked_at         TIMESTAMPTZ,
    revoked_reason     TEXT,
    needs_reenrollment BOOLEAN NOT NULL DEFAULT false
);
CREATE INDEX idx_agent_certs_active           ON agent_certificates (revoked_at) WHERE revoked_at IS NULL;
CREATE INDEX idx_agent_certs_needs_reenroll   ON agent_certificates (agent_id) WHERE needs_reenrollment;
CREATE INDEX idx_agent_certs_ca               ON agent_certificates (ca_id);

CREATE TABLE pki_ca_rotations (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    from_ca_id           UUID NOT NULL REFERENCES pki_ca(id),
    to_ca_id             UUID          REFERENCES pki_ca(id),
    kind                 TEXT NOT NULL CHECK (kind IN ('rollover','revoke')),
    state                TEXT NOT NULL DEFAULT 'pending'
                              CHECK (state IN (
                                  'pending','approved','minted',
                                  'propagating','flipped','reissuing',
                                  'completed','failed','cancelled'
                              )),
    initiated_by         TEXT NOT NULL,
    approval_id          UUID,                  -- FK added below after approval_requests
    reason               TEXT,
    trust_window_until   TIMESTAMPTZ,
    propagation_deadline TIMESTAMPTZ,
    total_agents         INT  NOT NULL DEFAULT 0,
    propagated_agents    INT  NOT NULL DEFAULT 0,
    reissued_agents      INT  NOT NULL DEFAULT 0,
    last_error           TEXT,
    started_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    approved_at          TIMESTAMPTZ,
    flipped_at           TIMESTAMPTZ,
    finished_at          TIMESTAMPTZ
);
CREATE INDEX idx_pki_ca_rotations_state ON pki_ca_rotations (state, started_at DESC);
CREATE UNIQUE INDEX pki_ca_rotations_one_in_flight ON pki_ca_rotations ((1))
    WHERE state IN ('pending','approved','minted','propagating','flipped','reissuing');

CREATE TABLE enrollment_tokens (
    token_hash  TEXT PRIMARY KEY,
    cluster_id  UUID NOT NULL,
    created_by  UUID NOT NULL REFERENCES users(id),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at  TIMESTAMPTZ NOT NULL,
    consumed_at TIMESTAMPTZ
);
CREATE INDEX idx_enrollment_tokens_created_by ON enrollment_tokens (created_by);

CREATE TABLE approval_requests (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    resource_type  TEXT NOT NULL,
    resource_id    UUID NOT NULL,
    required_count INT  NOT NULL,
    requested_by   UUID NOT NULL REFERENCES users(id),
    requested_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    status         approval_status_kind NOT NULL DEFAULT 'pending',
    expires_at     TIMESTAMPTZ
);
CREATE UNIQUE INDEX idx_approval_pending_unique
    ON approval_requests (resource_type, resource_id) WHERE status = 'pending';
CREATE INDEX idx_approval_requests_requested_by ON approval_requests (requested_by);

CREATE TABLE approvals (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    request_id  UUID NOT NULL REFERENCES approval_requests(id) ON DELETE CASCADE,
    approver_id UUID NOT NULL REFERENCES users(id),
    decision    TEXT NOT NULL CHECK (decision IN ('approve','reject')),
    decided_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    note        TEXT,
    UNIQUE (request_id, approver_id)
);
CREATE INDEX idx_approvals_approver ON approvals (approver_id);

-- Now that approval_requests exists, wire the FK from pki_ca_rotations.
ALTER TABLE pki_ca_rotations
    ADD CONSTRAINT pki_ca_rotations_approval_fk
    FOREIGN KEY (approval_id) REFERENCES approval_requests(id);
CREATE INDEX idx_pki_ca_rotations_approval ON pki_ca_rotations (approval_id);

CREATE TABLE cluster_auth_settings (
    cluster_id                 UUID PRIMARY KEY,
    min_approvals_destructive  INT  NOT NULL DEFAULT 2,
    min_approvals_emergency    INT  NOT NULL DEFAULT 2,
    mfa_required               BOOLEAN NOT NULL DEFAULT true,
    allow_ci_bot_self_approve  BOOLEAN NOT NULL DEFAULT false
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE pki_ca_rotations DROP CONSTRAINT IF EXISTS pki_ca_rotations_approval_fk;
DROP TABLE IF EXISTS cluster_auth_settings;
DROP TABLE IF EXISTS approvals;
DROP TABLE IF EXISTS approval_requests;
DROP TABLE IF EXISTS enrollment_tokens;
DROP TABLE IF EXISTS pki_ca_rotations;
DROP TABLE IF EXISTS agent_certificates;
DROP TABLE IF EXISTS pki_ca;
DROP TABLE IF EXISTS sessions;
DROP TABLE IF EXISTS user_roles;
DROP TABLE IF EXISTS roles;
DROP TABLE IF EXISTS users;

-- +goose StatementEnd
