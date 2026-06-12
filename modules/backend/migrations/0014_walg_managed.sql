-- SPDX-License-Identifier: AGPL-3.0-or-later
-- +goose Up
-- +goose StatementBegin

-- walg.json management mode per cluster.
--
-- 'operator' (default) preserves today's behavior: the agent's
-- /etc/pgbelaycrew/walg.json is seeded out-of-band and the console only
-- merges WALG_* env keys via the legacy walg_env payload.
--
-- 'console' makes the console the source of truth: PolicyDispatcher
-- renders the full walg.json from storage_backends + storage_credentials
-- + storage_libsodium_keys + the policy and ships it in
-- PolicyApplyCommand.walg_file; the agent overwrites the file verbatim.
--
-- last_walg_dispatch_hash is the SHA-256 of the most recently dispatched
-- walg_file bytes. configadvisor compares it against the
-- config_snapshots.walg_file hash coming back from the agent to detect
-- out-of-band edits; it is set only for console-managed clusters.

ALTER TABLE clusters
    ADD COLUMN walg_managed_by         TEXT NOT NULL DEFAULT 'operator'
        CHECK (walg_managed_by IN ('operator', 'console')),
    ADD COLUMN last_walg_dispatch_hash TEXT;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE clusters
    DROP COLUMN IF EXISTS last_walg_dispatch_hash,
    DROP COLUMN IF EXISTS walg_managed_by;

-- +goose StatementEnd
