-- +goose Up
-- +goose StatementBegin
--
-- Real-time fan-out (events bus + persistent log) and notification
-- destinations (webhooks, email).
--
-- event_log.persistent rows feed the audit-of-events surface; the
-- retention worker that ships in 0013 prunes both persistent and
-- non-persistent rows according to the configured horizon.
--

CREATE TABLE webhook_destinations (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name             TEXT NOT NULL,
    cluster_id       UUID REFERENCES clusters(id) ON DELETE CASCADE,
    type             TEXT NOT NULL CHECK (type IN ('generic','slack')),
    url              TEXT NOT NULL,
    secret_encrypted BYTEA NOT NULL,
    event_filter     JSONB NOT NULL,
    enabled          BOOLEAN NOT NULL DEFAULT true,
    created_by       UUID NOT NULL REFERENCES users(id),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_webhook_destinations_created_by ON webhook_destinations (created_by);
CREATE INDEX idx_webhook_destinations_cluster ON webhook_destinations (cluster_id);

CREATE TABLE webhook_deliveries (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    destination_id   UUID NOT NULL REFERENCES webhook_destinations(id) ON DELETE CASCADE,
    event_id         UUID NOT NULL,
    event_type       TEXT NOT NULL,
    payload          JSONB NOT NULL,
    attempts         INT NOT NULL DEFAULT 0,
    last_attempt_at  TIMESTAMPTZ,
    last_status_code INT,
    last_error       TEXT,
    delivered_at     TIMESTAMPTZ,
    next_retry_at    TIMESTAMPTZ,
    abandoned_at     TIMESTAMPTZ
);
CREATE INDEX idx_webhook_deliveries_pending ON webhook_deliveries (next_retry_at)
    WHERE delivered_at IS NULL AND abandoned_at IS NULL;

CREATE TABLE email_destinations (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    address      TEXT NOT NULL,
    cluster_id   UUID REFERENCES clusters(id) ON DELETE CASCADE,
    event_filter JSONB NOT NULL,
    enabled      BOOLEAN NOT NULL DEFAULT true,
    created_by   UUID NOT NULL REFERENCES users(id),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_email_destinations_created_by ON email_destinations (created_by);
CREATE INDEX idx_email_destinations_cluster ON email_destinations (cluster_id);

CREATE TABLE event_log (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    type        TEXT NOT NULL,
    cluster_id  UUID,
    payload     JSONB NOT NULL,
    occurred_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    persistent  BOOLEAN NOT NULL DEFAULT false
);
CREATE INDEX idx_event_log_persistent ON event_log (occurred_at DESC) WHERE persistent = true;
-- Cluster-scoped time-series queries ("show events for cluster X
-- between A and B") run over this index when the row is persistent.
CREATE INDEX idx_event_log_cluster_ts ON event_log (cluster_id, occurred_at DESC) WHERE persistent = true;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS event_log;
DROP TABLE IF EXISTS email_destinations;
DROP TABLE IF EXISTS webhook_deliveries;
DROP TABLE IF EXISTS webhook_destinations;

-- +goose StatementEnd
