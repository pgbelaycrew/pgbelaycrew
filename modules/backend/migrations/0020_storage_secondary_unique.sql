-- SPDX-License-Identifier: AGPL-3.0-or-later
-- +goose Up
-- +goose StatementBegin

-- #9: AddSecondary had no uniqueness guard, so a backend could accumulate
-- more than one live 'secondary' credential row. PromoteSecondary would then
-- promote an arbitrary one — and, given no existence check, a promote with no
-- secondary at all silently revoked the primary and left the backend with
-- zero usable credentials. Enforce at most one live secondary per backend,
-- mirroring the existing idx_storage_credentials_primary (0005:55).
--
-- Reconcile any pre-existing duplicates first so the unique index can be built
-- without failing on historical data (this migration must not fail on
-- pre-existing data): keep the most recently created secondary per backend and
-- revoke the rest. A revoked row carries role='revoked', so it no longer
-- participates in the partial index.
WITH ranked AS (
    SELECT id,
           row_number() OVER (
               PARTITION BY storage_backend_id
               ORDER BY created_at DESC, id DESC
           ) AS rn
      FROM storage_credentials
     WHERE role = 'secondary'
)
UPDATE storage_credentials c
   SET role = 'revoked', revoked_at = now()
  FROM ranked
 WHERE c.id = ranked.id AND ranked.rn > 1;

CREATE UNIQUE INDEX IF NOT EXISTS idx_storage_credentials_secondary
    ON storage_credentials (storage_backend_id) WHERE role = 'secondary';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_storage_credentials_secondary;
-- +goose StatementEnd
