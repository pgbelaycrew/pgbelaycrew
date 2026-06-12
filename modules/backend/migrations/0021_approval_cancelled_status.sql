-- SPDX-License-Identifier: AGPL-3.0-or-later
-- +goose Up
-- +goose StatementBegin

-- #5: cancelling a pending cluster deletion must move its approval out of
-- 'pending'. Otherwise (a) a second admin can later approve a deletion the
-- requester already called off (the cluster.delete callback soft-deletes
-- unconditionally), and (b) the partial unique index
-- (resource_type, resource_id) WHERE status='pending' stays occupied, so a
-- fresh request from a different actor is deduped onto the original
-- requester's stale row — letting the new requester approve their own
-- deletion (separation-of-duty defeated). 'cancelled' is the honest terminal
-- status for a withdrawn request; add it to approval_status_kind (the pki
-- rotation state machine already uses the same word, 0002:176).
--
-- The domain CHECK is auto-named on creation; locate and drop it by catalog
-- rather than by a guessed name so this is safe against partial applies.
DO $$
DECLARE c text;
BEGIN
    FOR c IN
        SELECT conname FROM pg_constraint
         WHERE contypid = 'approval_status_kind'::regtype AND contype = 'c'
    LOOP
        EXECUTE format('ALTER DOMAIN approval_status_kind DROP CONSTRAINT %I', c);
    END LOOP;
END $$;

ALTER DOMAIN approval_status_kind
    ADD CONSTRAINT approval_status_kind_check
    CHECK (VALUE IN ('pending', 'granted', 'rejected', 'expired', 'cancelled'));

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

-- Fold any cancelled rows into 'rejected' so the tighter CHECK re-applies.
UPDATE approval_requests SET status = 'rejected' WHERE status = 'cancelled';

DO $$
DECLARE c text;
BEGIN
    FOR c IN
        SELECT conname FROM pg_constraint
         WHERE contypid = 'approval_status_kind'::regtype AND contype = 'c'
    LOOP
        EXECUTE format('ALTER DOMAIN approval_status_kind DROP CONSTRAINT %I', c);
    END LOOP;
END $$;

ALTER DOMAIN approval_status_kind
    ADD CONSTRAINT approval_status_kind_check
    CHECK (VALUE IN ('pending', 'granted', 'rejected', 'expired'));

-- +goose StatementEnd
