-- Optional: a SECURITY DEFINER wrapper that lets pgbelaycrew_observer call
-- pg_create_restore_point without holding superuser. Install it on demand.

CREATE OR REPLACE FUNCTION pgbelaycrew_create_restore_point(name text)
RETURNS pg_lsn
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
    SELECT pg_create_restore_point(name);
$$;

REVOKE ALL ON FUNCTION pgbelaycrew_create_restore_point(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION pgbelaycrew_create_restore_point(text) TO pgbelaycrew_observer;
