-- SPDX-License-Identifier: AGPL-3.0-or-later
-- +goose Up
-- +goose StatementBegin

-- One libsodium key per storage backend. The key encrypts every WAL-G
-- backup blob bound for the bucket; losing it makes those blobs
-- unrestorable. Stored sealed under the master key, same envelope
-- pattern as storage_credentials.
--
-- A storage backend has at most one active key (UNIQUE on backend_id);
-- rotating to a new key replaces the row. Backups taken under the old
-- key become unrestorable without an off-band copy — the UI must
-- surface this when the operator triggers a rotation.

CREATE TABLE storage_libsodium_keys (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    storage_backend_id UUID NOT NULL UNIQUE REFERENCES storage_backends(id) ON DELETE CASCADE,
    encrypted_blob     BYTEA NOT NULL,
    dek_wrapped        BYTEA NOT NULL,
    fingerprint        TEXT  NOT NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_by         UUID REFERENCES users(id),
    rotated_at         TIMESTAMPTZ
);

CREATE INDEX idx_storage_libsodium_keys_created_by ON storage_libsodium_keys (created_by);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS storage_libsodium_keys;

-- +goose StatementEnd
