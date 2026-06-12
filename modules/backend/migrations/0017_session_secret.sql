-- SPDX-License-Identifier: AGPL-3.0-or-later
-- +goose Up
-- +goose StatementBegin

-- WP7 / F6: the session cookie used to be `<id>.<hmac(id)>`, i.e. a pure
-- function of the (guessable-format) session UUID and the global signing
-- secret, never rotated. Add a per-session random secret (stored only as a
-- SHA-256 hash) so the cookie is no longer derivable from the id alone, and
-- so session-id rotation on login/slide produces an entirely new bearer
-- value. Default '\x' lets pre-existing rows load; they are rejected by the
-- constant-time secret check and the user simply re-authenticates.
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS secret_hash BYTEA NOT NULL DEFAULT '\x';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE sessions DROP COLUMN IF EXISTS secret_hash;
-- +goose StatementEnd
