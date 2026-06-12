-- +goose Up
-- +goose StatementBegin
--
-- Sealed master key envelope.
--
-- The 32-byte master key wraps every per-row DEK (storage credentials,
-- webhook secrets, attestation signing keys, the PKI CA private key,
-- future cluster_walg_secrets). On disk it lives only in `wrapped_key`,
-- itself protected by a Key-Encryption-Key derived from the operator's
-- unseal password via Argon2id. Boot starts sealed; the master key is
-- unwrapped into in-memory state on Init / Unseal.
--
-- cipher_id captures which AEAD scheme the wrapped_key was sealed with.
-- The codebase ships with cipher_id = 1 = AES-GCM-256. Future schemes
-- (XChaCha20-Poly1305) get higher numbers and existing rows keep
-- decrypting under the old code path. Without this column an algorithm
-- swap would have no DB-side memory.
--

CREATE TABLE master_keys (
    version     INT          PRIMARY KEY CHECK (version >= 1),
    wrapped_key BYTEA        NOT NULL,
    cipher_id   SMALLINT     NOT NULL DEFAULT 1
                              CHECK (cipher_id >= 1),
    kdf_alg     TEXT         NOT NULL DEFAULT 'argon2id',
    kdf_params  JSONB        NOT NULL,
    status      TEXT         NOT NULL
                              CHECK (status IN ('active','retired','compromised','purged')),
    created_at  TIMESTAMPTZ  NOT NULL DEFAULT now(),
    created_by  TEXT,
    retired_at  TIMESTAMPTZ,
    purged_at   TIMESTAMPTZ,
    reason      TEXT,
    -- Forensic purge: a 'purged' row keeps version + status + created_at
    -- + purged_at for audit, but its wrapped_key is wiped. Non-purged
    -- rows must carry usable bytes.
    CONSTRAINT master_keys_purged_has_no_key
        CHECK ((status = 'purged') = (octet_length(wrapped_key) = 0))
);

-- At most one active row at a time. The expression `(1)` is a constant,
-- so the partial unique index — restricted to active rows — collapses
-- any second active into a violation.
CREATE UNIQUE INDEX master_keys_one_active
    ON master_keys ((1)) WHERE status = 'active';

-- Rotation jobs: same shape as pki_ca_rotations. Both `rotate` (graceful)
-- and `revoke` (compromised; old version flagged) flow through the
-- approval engine and then the background re-encryption worker.
CREATE TABLE master_key_rotations (
    id           UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    from_version INT          NOT NULL REFERENCES master_keys(version),
    to_version   INT                   REFERENCES master_keys(version),
    kind         TEXT         NOT NULL CHECK (kind IN ('rotate','revoke')),
    state        TEXT         NOT NULL DEFAULT 'pending'
                                CHECK (state IN ('pending','approved','running','completed','failed','cancelled')),
    initiated_by TEXT         NOT NULL,
    approval_id  UUID                  REFERENCES approval_requests(id),
    reason       TEXT,
    total_blobs  INT          NOT NULL DEFAULT 0,
    done_blobs   INT          NOT NULL DEFAULT 0,
    last_error   TEXT,
    started_at   TIMESTAMPTZ  NOT NULL DEFAULT now(),
    approved_at  TIMESTAMPTZ,
    finished_at  TIMESTAMPTZ
);
CREATE INDEX idx_master_key_rotations_state ON master_key_rotations (state, started_at DESC);
CREATE INDEX idx_master_key_rotations_approval ON master_key_rotations (approval_id);

CREATE UNIQUE INDEX master_key_rotations_one_in_flight
    ON master_key_rotations ((1))
    WHERE state IN ('pending','approved','running');

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP INDEX IF EXISTS master_key_rotations_one_in_flight;
DROP INDEX IF EXISTS idx_master_key_rotations_state;
DROP TABLE IF EXISTS master_key_rotations;
DROP INDEX IF EXISTS master_keys_one_active;
DROP TABLE IF EXISTS master_keys;

-- +goose StatementEnd
