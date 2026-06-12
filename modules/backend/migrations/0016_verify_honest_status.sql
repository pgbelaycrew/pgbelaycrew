-- SPDX-License-Identifier: AGPL-3.0-or-later
-- +goose Up
-- +goose StatementBegin

-- WP-A / C1: the verification worker used to fabricate `success` (with a
-- signed attestation) without ever restoring a backup. It is now gated
-- behind PGBC_SIMULATE_VERIFY. When that flag is OFF (the production
-- default, until the real agent-driven pipeline lands — WP-B) a run ends
-- in the new honest terminal state `simulated`: it did NOT verify anything
-- and carries no attestation. Add the value to the status domain.
ALTER DOMAIN verification_status_kind DROP CONSTRAINT verification_status_kind_check;
ALTER DOMAIN verification_status_kind ADD CONSTRAINT verification_status_kind_check
    CHECK (VALUE IN ('queued', 'running', 'success', 'failed', 'simulated'));

-- WP-A / C6: one verification run must map to at most one attestation. The
-- old worker reimplemented signing with no uniqueness guard, so a re-run
-- could mint a second attestation. Enforce it at the schema level; all
-- signing now flows through verifications.Store.Complete.
CREATE UNIQUE INDEX IF NOT EXISTS idx_attestations_verification_unique
    ON attestations (verification_id);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_attestations_verification_unique;
ALTER DOMAIN verification_status_kind DROP CONSTRAINT verification_status_kind_check;
ALTER DOMAIN verification_status_kind ADD CONSTRAINT verification_status_kind_check
    CHECK (VALUE IN ('queued', 'running', 'success', 'failed'));
-- +goose StatementEnd
