-- +goose Up
-- +goose StatementBegin
--
-- Named restore points + webhook tokens.
--
-- restore_points carries BOTH soft-delete fields:
--   * acknowledged_at / acknowledged_by — the operator's "I've seen
--     this expired/consumed point, get it out of my list" workflow.
--   * deleted_at / deleted_by — the operator-initiated delete (the
--     hard DELETE used to break the project's append-only invariant
--     because compliance evaluators and downstream restore_runs hold
--     references that need to keep resolving).
-- ListByCluster filters on both being NULL.
--

CREATE TABLE restore_points (
    id                          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    cluster_id                  UUID NOT NULL REFERENCES clusters(id) ON DELETE CASCADE,
    name                        TEXT NOT NULL,
    display_name                TEXT NOT NULL,
    description                 TEXT NOT NULL DEFAULT '',
    mode                        restore_point_mode_kind NOT NULL,
    status                      restore_point_status_kind NOT NULL DEFAULT 'creating',
    lsn                         TEXT NOT NULL DEFAULT '',
    timeline                    INT,
    associated_backup_id        UUID REFERENCES backup_runs(id),
    verification_id             UUID REFERENCES verification_runs(id),
    pre_state_snapshot          JSONB,
    tags                        TEXT[] NOT NULL DEFAULT ARRAY[]::TEXT[],
    external_ref                TEXT,
    size_bytes                  BIGINT NOT NULL DEFAULT 0,
    schema_hash                 TEXT NOT NULL DEFAULT '',
    table_count                 INT NOT NULL DEFAULT 0,
    created_by                  UUID NOT NULL REFERENCES users(id),
    created_at                  TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at                  TIMESTAMPTZ NOT NULL,
    consumed_at                 TIMESTAMPTZ,
    consumed_by                 UUID REFERENCES users(id),
    consumed_via_restore_run_id UUID REFERENCES restore_runs(id),
    acknowledged_at             TIMESTAMPTZ,
    acknowledged_by             UUID REFERENCES users(id),
    deleted_at                  TIMESTAMPTZ,
    deleted_by                  UUID REFERENCES users(id),
    UNIQUE (cluster_id, name)
);
CREATE INDEX idx_restore_points_cluster   ON restore_points (cluster_id, created_at DESC);
CREATE INDEX idx_restore_points_valid     ON restore_points (cluster_id, status) WHERE status = 'valid';
CREATE INDEX idx_restore_points_tags      ON restore_points USING GIN (tags);
CREATE INDEX idx_restore_points_extref    ON restore_points (external_ref) WHERE external_ref IS NOT NULL;
CREATE INDEX idx_restore_points_active
    ON restore_points (cluster_id, created_at DESC)
    WHERE acknowledged_at IS NULL AND deleted_at IS NULL;
CREATE INDEX idx_restore_points_created_by      ON restore_points (created_by);
CREATE INDEX idx_restore_points_consumed_by     ON restore_points (consumed_by);
CREATE INDEX idx_restore_points_acknowledged_by ON restore_points (acknowledged_by);
CREATE INDEX idx_restore_points_deleted_by      ON restore_points (deleted_by);
CREATE INDEX idx_restore_points_backup          ON restore_points (associated_backup_id);
CREATE INDEX idx_restore_points_verification    ON restore_points (verification_id);

CREATE TABLE restore_point_diffs (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    restore_point_id UUID NOT NULL REFERENCES restore_points(id) ON DELETE CASCADE,
    captured_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    diff             JSONB NOT NULL
);

CREATE TABLE webhook_tokens (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name         TEXT NOT NULL,
    token_hash   TEXT UNIQUE NOT NULL,
    cluster_id   UUID REFERENCES clusters(id),
    scopes       JSONB NOT NULL,
    created_by   UUID NOT NULL REFERENCES users(id),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ,
    revoked_at   TIMESTAMPTZ
);
CREATE INDEX idx_webhook_tokens_created_by ON webhook_tokens (created_by);
CREATE INDEX idx_webhook_tokens_cluster    ON webhook_tokens (cluster_id);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS webhook_tokens;
DROP TABLE IF EXISTS restore_point_diffs;
DROP TABLE IF EXISTS restore_points;

-- +goose StatementEnd
