-- SPDX-License-Identifier: AGPL-3.0-or-later
-- +goose Up
-- +goose StatementBegin

-- WP19 / J4 + J5 + J9: SQL schema hygiene & FK integrity.
--
-- This migration only adds referential integrity, supporting FK indexes,
-- value CHECKs, and relaxes audit-actor FKs so users can be deleted. It
-- introduces no new tables/columns. Every ALTER is preceded by a
-- nullable-safe orphan cleanup so it cannot fail on pre-existing data, and
-- every statement is written to be re-runnable (IF EXISTS / NOT EXISTS /
-- catalog-guarded DO blocks) against a partially-migrated DB.
--
-- Scope notes (intentional omissions, documented for reviewers):
--   * event_log.cluster_id is deliberately left WITHOUT a FK. event_log is a
--     high-churn, transient fan-out table (0012); a CASCADE/RESTRICT FK to
--     clusters would either add per-insert validation cost on the hottest
--     write path or block cluster deletion. The column stays a bare,
--     nullable UUID by design (intentional decoupling). [J4]
--   * restore_upgrade_assertions.severity is NOT given a CHECK: the value is
--     operator-supplied scenario text (agent restore.go parseAssertions reads
--     m["severity"] verbatim) and only 'error'/'' are special-cased; there is
--     no authoritative allowed set, so a CHECK could reject valid inserts.
--     SKIPPED. [J9]
--   * upgrade_method_kind ENUM -> TEXT+CHECK domain conversion is a type
--     rewrite (rewrites every restore_runs row, needs USING casts and a
--     transactional drop/recreate of the type). Too risky for this hygiene
--     pass. SKIPPED. [J9]
--   * 0016's `ALTER DOMAIN ... DROP CONSTRAINT` (no IF EXISTS) is a known
--     non-idempotency issue (J8); it lives in 0016 and cannot be edited here.
--     Tracked as a 0016 follow-up. Not addressed in this migration.

-- ---------------------------------------------------------------------------
-- J4: add missing foreign keys (+ supporting indexes) for parent references.
-- ---------------------------------------------------------------------------

-- user_roles.cluster_id (0002:102) is a bare nullable UUID (NULL = global
-- grant). Add a CASCADE FK to clusters and a partial supporting index.
-- Orphan cleanup: NULL out any cluster_id that no longer points at a cluster
-- (degrades a stale scoped grant to a harmless dangling value before the FK).
UPDATE user_roles
   SET cluster_id = NULL
 WHERE cluster_id IS NOT NULL
   AND cluster_id NOT IN (SELECT id FROM clusters);

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'user_roles_cluster_fk'
    ) THEN
        ALTER TABLE user_roles
            ADD CONSTRAINT user_roles_cluster_fk
            FOREIGN KEY (cluster_id) REFERENCES clusters(id) ON DELETE CASCADE;
    END IF;
END $$;

CREATE INDEX IF NOT EXISTS idx_user_roles_cluster
    ON user_roles (cluster_id) WHERE cluster_id IS NOT NULL;

-- enrollment_tokens.cluster_id (0002:198) is a bare NOT NULL UUID. Because it
-- is NOT NULL we cannot null orphans — delete any token whose cluster is gone
-- (an enrollment token for a deleted cluster is useless and a CASCADE would
-- remove it anyway). Then add the CASCADE FK and a supporting index.
DELETE FROM enrollment_tokens
 WHERE cluster_id NOT IN (SELECT id FROM clusters);

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'enrollment_tokens_cluster_fk'
    ) THEN
        ALTER TABLE enrollment_tokens
            ADD CONSTRAINT enrollment_tokens_cluster_fk
            FOREIGN KEY (cluster_id) REFERENCES clusters(id) ON DELETE CASCADE;
    END IF;
END $$;

CREATE INDEX IF NOT EXISTS idx_enrollment_tokens_cluster
    ON enrollment_tokens (cluster_id);

-- compliance_bundles.framework_id (0011:180) is a nullable TEXT column (NOT a
-- UUID) that should reference compliance_frameworks(id) (also TEXT, 0011:18).
-- No ON DELETE action specified -> RESTRICT, which is correct: frameworks are
-- a static seeded catalogue, never deleted. Orphan cleanup: NULL any
-- framework_id not present in the catalogue.
UPDATE compliance_bundles
   SET framework_id = NULL
 WHERE framework_id IS NOT NULL
   AND framework_id NOT IN (SELECT id FROM compliance_frameworks);

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'compliance_bundles_framework_fk'
    ) THEN
        ALTER TABLE compliance_bundles
            ADD CONSTRAINT compliance_bundles_framework_fk
            FOREIGN KEY (framework_id) REFERENCES compliance_frameworks(id);
    END IF;
END $$;

CREATE INDEX IF NOT EXISTS idx_compliance_bundles_framework
    ON compliance_bundles (framework_id) WHERE framework_id IS NOT NULL;

-- verification_runs.attestation_id (0008:54) is a bare nullable UUID pointing
-- back at attestations(id). attestations.verification_id already FKs
-- verification_runs(id) (0008:64) -> this is a CIRCULAR reference. A normal
-- (immediate) FK would make it impossible to insert either side first. Add it
-- DEFERRABLE INITIALLY DEFERRED so both rows can be created within one tx and
-- the constraint is only checked at COMMIT. Orphan cleanup: NULL any
-- attestation_id with no matching attestation.
UPDATE verification_runs
   SET attestation_id = NULL
 WHERE attestation_id IS NOT NULL
   AND attestation_id NOT IN (SELECT id FROM attestations);

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'verification_runs_attestation_fk'
    ) THEN
        ALTER TABLE verification_runs
            ADD CONSTRAINT verification_runs_attestation_fk
            FOREIGN KEY (attestation_id) REFERENCES attestations(id)
            DEFERRABLE INITIALLY DEFERRED;
    END IF;
END $$;

CREATE INDEX IF NOT EXISTS idx_verification_runs_attestation
    ON verification_runs (attestation_id) WHERE attestation_id IS NOT NULL;

-- ---------------------------------------------------------------------------
-- J5: relax audit-actor FKs to ON DELETE SET NULL so a user with history can
-- be deleted (today they default to RESTRICT and pin the user forever). Each
-- column must be nullable for SET NULL to be legal; two are currently NOT NULL
-- and are relaxed. The original FK constraint names are auto-generated by
-- PostgreSQL (e.g. user_roles_granted_by_fkey); we locate and drop the actual
-- FK on each column via pg_constraint, then re-add it with ON DELETE SET NULL
-- under a deterministic name so the Down section can reverse it precisely.
-- ---------------------------------------------------------------------------

-- Helper pattern: drop whatever FK currently constrains (table, column) ->
-- users(id), regardless of its generated name.
DO $$
DECLARE
    c text;
BEGIN
    -- user_roles.granted_by (0002:103) — already nullable.
    FOR c IN
        SELECT con.conname
          FROM pg_constraint con
          JOIN pg_attribute a
            ON a.attrelid = con.conrelid AND a.attnum = ANY (con.conkey)
         WHERE con.conrelid = 'user_roles'::regclass
           AND con.contype = 'f'
           AND a.attname = 'granted_by'
    LOOP
        EXECUTE format('ALTER TABLE user_roles DROP CONSTRAINT %I', c);
    END LOOP;

    -- approval_requests.requested_by (0002:211) — currently NOT NULL.
    FOR c IN
        SELECT con.conname
          FROM pg_constraint con
          JOIN pg_attribute a
            ON a.attrelid = con.conrelid AND a.attnum = ANY (con.conkey)
         WHERE con.conrelid = 'approval_requests'::regclass
           AND con.contype = 'f'
           AND a.attname = 'requested_by'
    LOOP
        EXECUTE format('ALTER TABLE approval_requests DROP CONSTRAINT %I', c);
    END LOOP;

    -- approvals.approver_id (0002:223) — currently NOT NULL.
    FOR c IN
        SELECT con.conname
          FROM pg_constraint con
          JOIN pg_attribute a
            ON a.attrelid = con.conrelid AND a.attnum = ANY (con.conkey)
         WHERE con.conrelid = 'approvals'::regclass
           AND con.contype = 'f'
           AND a.attname = 'approver_id'
    LOOP
        EXECUTE format('ALTER TABLE approvals DROP CONSTRAINT %I', c);
    END LOOP;

    -- audit_log.actor_user_id (0004:19) — already nullable.
    FOR c IN
        SELECT con.conname
          FROM pg_constraint con
          JOIN pg_attribute a
            ON a.attrelid = con.conrelid AND a.attnum = ANY (con.conkey)
         WHERE con.conrelid = 'audit_log'::regclass
           AND con.contype = 'f'
           AND a.attname = 'actor_user_id'
    LOOP
        EXECUTE format('ALTER TABLE audit_log DROP CONSTRAINT %I', c);
    END LOOP;
END $$;

-- Make the two NOT NULL actor columns nullable so SET NULL is legal. The
-- audit value of "who requested/approved" survives in the audit_log chain;
-- nulling the FK on user deletion preserves the row while removing the pin.
ALTER TABLE approval_requests ALTER COLUMN requested_by DROP NOT NULL;
ALTER TABLE approvals         ALTER COLUMN approver_id  DROP NOT NULL;

-- Re-add each FK with ON DELETE SET NULL under a deterministic name.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'user_roles_granted_by_fk') THEN
        ALTER TABLE user_roles
            ADD CONSTRAINT user_roles_granted_by_fk
            FOREIGN KEY (granted_by) REFERENCES users(id) ON DELETE SET NULL;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'approval_requests_requested_by_fk') THEN
        ALTER TABLE approval_requests
            ADD CONSTRAINT approval_requests_requested_by_fk
            FOREIGN KEY (requested_by) REFERENCES users(id) ON DELETE SET NULL;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'approvals_approver_id_fk') THEN
        ALTER TABLE approvals
            ADD CONSTRAINT approvals_approver_id_fk
            FOREIGN KEY (approver_id) REFERENCES users(id) ON DELETE SET NULL;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'audit_log_actor_user_id_fk') THEN
        ALTER TABLE audit_log
            ADD CONSTRAINT audit_log_actor_user_id_fk
            FOREIGN KEY (actor_user_id) REFERENCES users(id) ON DELETE SET NULL;
    END IF;
END $$;

-- ---------------------------------------------------------------------------
-- J9: non-negative value CHECKs on backup_policies retention columns
-- (0006:24-25). Both are INT NOT NULL today with no lower bound; a negative
-- retention is nonsensical and would corrupt the retention sweep math.
-- Use NOT VALID + VALIDATE so the add is cheap and any (improbable) bad row
-- surfaces explicitly rather than aborting the ALTER.
-- ---------------------------------------------------------------------------
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'backup_policies_retention_days_nonneg'
    ) THEN
        ALTER TABLE backup_policies
            ADD CONSTRAINT backup_policies_retention_days_nonneg
            CHECK (retention_days >= 0) NOT VALID;
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'backup_policies_retention_min_fulls_nonneg'
    ) THEN
        ALTER TABLE backup_policies
            ADD CONSTRAINT backup_policies_retention_min_fulls_nonneg
            CHECK (retention_min_fulls >= 0) NOT VALID;
    END IF;
END $$;

ALTER TABLE backup_policies VALIDATE CONSTRAINT backup_policies_retention_days_nonneg;
ALTER TABLE backup_policies VALIDATE CONSTRAINT backup_policies_retention_min_fulls_nonneg;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

-- Reverse J9: drop the retention CHECKs.
ALTER TABLE backup_policies DROP CONSTRAINT IF EXISTS backup_policies_retention_min_fulls_nonneg;
ALTER TABLE backup_policies DROP CONSTRAINT IF EXISTS backup_policies_retention_days_nonneg;

-- Reverse J5: drop the SET NULL FKs, restore the original RESTRICT FKs under
-- their PostgreSQL-default names, and re-impose NOT NULL on the two columns
-- that were originally NOT NULL. (Down restores any rows nulled by a user
-- deletion to a clean state is not possible; restoring NOT NULL requires no
-- NULLs present — acceptable for a reversal on a dev/test DB.)
ALTER TABLE audit_log         DROP CONSTRAINT IF EXISTS audit_log_actor_user_id_fk;
ALTER TABLE approvals         DROP CONSTRAINT IF EXISTS approvals_approver_id_fk;
ALTER TABLE approval_requests DROP CONSTRAINT IF EXISTS approval_requests_requested_by_fk;
ALTER TABLE user_roles        DROP CONSTRAINT IF EXISTS user_roles_granted_by_fk;

ALTER TABLE approvals         ALTER COLUMN approver_id  SET NOT NULL;
ALTER TABLE approval_requests ALTER COLUMN requested_by SET NOT NULL;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'user_roles_granted_by_fkey') THEN
        ALTER TABLE user_roles
            ADD CONSTRAINT user_roles_granted_by_fkey
            FOREIGN KEY (granted_by) REFERENCES users(id);
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'approval_requests_requested_by_fkey') THEN
        ALTER TABLE approval_requests
            ADD CONSTRAINT approval_requests_requested_by_fkey
            FOREIGN KEY (requested_by) REFERENCES users(id);
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'approvals_approver_id_fkey') THEN
        ALTER TABLE approvals
            ADD CONSTRAINT approvals_approver_id_fkey
            FOREIGN KEY (approver_id) REFERENCES users(id);
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'audit_log_actor_user_id_fkey') THEN
        ALTER TABLE audit_log
            ADD CONSTRAINT audit_log_actor_user_id_fkey
            FOREIGN KEY (actor_user_id) REFERENCES users(id);
    END IF;
END $$;

-- Reverse J4: drop the FKs and supporting indexes added above.
DROP INDEX IF EXISTS idx_verification_runs_attestation;
ALTER TABLE verification_runs DROP CONSTRAINT IF EXISTS verification_runs_attestation_fk;

DROP INDEX IF EXISTS idx_compliance_bundles_framework;
ALTER TABLE compliance_bundles DROP CONSTRAINT IF EXISTS compliance_bundles_framework_fk;

DROP INDEX IF EXISTS idx_enrollment_tokens_cluster;
ALTER TABLE enrollment_tokens DROP CONSTRAINT IF EXISTS enrollment_tokens_cluster_fk;

DROP INDEX IF EXISTS idx_user_roles_cluster;
ALTER TABLE user_roles DROP CONSTRAINT IF EXISTS user_roles_cluster_fk;

-- +goose StatementEnd
