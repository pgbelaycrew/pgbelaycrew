-- pgBelayCrew agent observer role.
-- Mirrors modules/agent/packaging/sql/observer-role.sql; kept here so the
-- managed-pg Docker image is self-contained.

DO $do$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pgbelaycrew_observer') THEN
        CREATE ROLE pgbelaycrew_observer LOGIN;
    END IF;
END
$do$;

GRANT pg_monitor TO pgbelaycrew_observer;
GRANT EXECUTE ON FUNCTION pg_current_wal_lsn() TO pgbelaycrew_observer;
GRANT EXECUTE ON FUNCTION pg_last_wal_receive_lsn() TO pgbelaycrew_observer;
GRANT EXECUTE ON FUNCTION pg_is_in_recovery() TO pgbelaycrew_observer;
GRANT EXECUTE ON FUNCTION pg_database_size(name) TO pgbelaycrew_observer;
GRANT EXECUTE ON FUNCTION pg_database_size(oid) TO pgbelaycrew_observer;
GRANT EXECUTE ON FUNCTION pg_control_checkpoint() TO pgbelaycrew_observer;
GRANT SELECT ON pg_extension TO pgbelaycrew_observer;
GRANT SELECT ON pg_settings TO pgbelaycrew_observer;
GRANT SELECT ON pg_stat_archiver TO pgbelaycrew_observer;
GRANT SELECT ON pg_stat_user_tables TO pgbelaycrew_observer;

-- Replication role used by cluster-B standby clone via pg_basebackup.
DO $do$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'replicator') THEN
        CREATE ROLE replicator LOGIN REPLICATION PASSWORD 'replicator-validation-pwd';
    END IF;
END
$do$;
