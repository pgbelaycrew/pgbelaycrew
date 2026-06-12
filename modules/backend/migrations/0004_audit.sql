-- +goose Up
-- +goose StatementBegin
--
-- Hash-chained audit log.
--
-- previous_hash + entry_hash form a tamper-evident chain
-- (sha256(prev || canonical(entry)) → entry_hash). Verification walks
-- the chain top-down and reports the first divergence.
--
-- actor_agent_id is indexed so an agent revocation cascade doesn't
-- full-scan the table. The action+timestamp index covers the common
-- "show last 100 audit entries for action X" filter.
--

CREATE TABLE audit_log (
    id             BIGSERIAL PRIMARY KEY,
    timestamp      TIMESTAMPTZ NOT NULL DEFAULT now(),
    actor          TEXT,
    actor_user_id  UUID REFERENCES users(id),
    actor_agent_id UUID,
    action         TEXT NOT NULL,
    resource_type  TEXT NOT NULL,
    resource_id    UUID,
    status         audit_status_kind NOT NULL,
    details        JSONB NOT NULL DEFAULT '{}',
    previous_hash  BYTEA NOT NULL,
    entry_hash     BYTEA NOT NULL,
    UNIQUE (entry_hash)
);
CREATE INDEX idx_audit_ts        ON audit_log (timestamp DESC);
CREATE INDEX idx_audit_actor     ON audit_log (actor_user_id, timestamp DESC);
CREATE INDEX idx_audit_resource  ON audit_log (resource_type, resource_id);
CREATE INDEX idx_audit_action    ON audit_log (action, timestamp DESC);
-- FK index for fast cascade lookups when an agent is revoked.
CREATE INDEX idx_audit_actor_agent ON audit_log (actor_agent_id) WHERE actor_agent_id IS NOT NULL;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS audit_log;

-- +goose StatementEnd
