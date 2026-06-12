-- Observer role provisioning for pgBelayCrew agent.
-- Idempotent: safe to re-run after upgrades.
--
-- Run as a superuser:
--   sudo -u postgres psql -f observer-role.sql

DO $do$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pgbelaycrew_observer') THEN
        CREATE ROLE pgbelaycrew_observer LOGIN;
    END IF;
END
$do$;

GRANT pg_monitor TO pgbelaycrew_observer;

-- Functions explicitly allowed (read-only WAL inspection).
GRANT EXECUTE ON FUNCTION pg_current_wal_lsn() TO pgbelaycrew_observer;
GRANT EXECUTE ON FUNCTION pg_last_wal_receive_lsn() TO pgbelaycrew_observer;
GRANT EXECUTE ON FUNCTION pg_is_in_recovery() TO pgbelaycrew_observer;
GRANT EXECUTE ON FUNCTION pg_database_size(name) TO pgbelaycrew_observer;
GRANT EXECUTE ON FUNCTION pg_database_size(oid) TO pgbelaycrew_observer;
GRANT EXECUTE ON FUNCTION pg_control_checkpoint() TO pgbelaycrew_observer;

-- Restore-point creation requires superuser; the agent uses a SECURITY
-- DEFINER wrapper that the DBA chooses to install (or not).
-- See: packaging/sql/restore-point-wrapper.sql

GRANT SELECT ON pg_extension TO pgbelaycrew_observer;
GRANT SELECT ON pg_settings TO pgbelaycrew_observer;
GRANT SELECT ON pg_stat_archiver TO pgbelaycrew_observer;
GRANT SELECT ON pg_stat_user_tables TO pgbelaycrew_observer;

-- Forbid SELECT on user data:
-- pg_monitor does NOT include access to user tables. The agent never queries them.
