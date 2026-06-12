-- Embedded schema applied on every Open(). Idempotent.

CREATE TABLE IF NOT EXISTS agent_state (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL,
    updated_at TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE TABLE IF NOT EXISTS local_jobs (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL,
    status TEXT NOT NULL,
    payload TEXT NOT NULL,
    started_at TEXT,
    completed_at TEXT,
    error TEXT
);
CREATE INDEX IF NOT EXISTS idx_local_jobs_status ON local_jobs (status);

CREATE TABLE IF NOT EXISTS cron_runs (
    cron_name TEXT NOT NULL,
    fired_at TEXT NOT NULL,
    job_id TEXT,
    PRIMARY KEY (cron_name, fired_at)
);

CREATE TABLE IF NOT EXISTS local_findings (
    code TEXT PRIMARY KEY,
    severity TEXT NOT NULL,
    detected_at TEXT NOT NULL DEFAULT (datetime('now')),
    cleared_at TEXT,
    details TEXT
);

-- EPIC-AG-02
CREATE TABLE IF NOT EXISTS last_command_acks (
    command_id TEXT PRIMARY KEY,
    kind TEXT NOT NULL,
    status TEXT NOT NULL,
    error TEXT,
    acked_at TEXT NOT NULL DEFAULT (datetime('now'))
);

-- EPIC-AG-03
CREATE TABLE IF NOT EXISTS discovery_cache (
    id INTEGER PRIMARY KEY,
    captured_at TEXT NOT NULL,
    payload TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS pg_stats_snapshots (
    captured_at TEXT NOT NULL,
    payload TEXT NOT NULL,
    PRIMARY KEY (captured_at)
);

-- EPIC-AG-04
CREATE TABLE IF NOT EXISTS backup_runs_local (
    run_id TEXT PRIMARY KEY,
    type TEXT NOT NULL,
    status TEXT NOT NULL,
    walg_backup_name TEXT,
    started_at TEXT,
    completed_at TEXT,
    size_bytes INTEGER,
    lsn_start TEXT,
    lsn_end TEXT,
    sha256 TEXT,
    error TEXT,
    log_path TEXT
);

CREATE TABLE IF NOT EXISTS cron_schedule (
    name TEXT PRIMARY KEY,
    cron_expr TEXT NOT NULL,
    enabled INTEGER NOT NULL DEFAULT 1
);

-- EPIC-AG-05
CREATE TABLE IF NOT EXISTS config_snapshots_local (
    id TEXT PRIMARY KEY,
    captured_at TEXT NOT NULL,
    payload TEXT NOT NULL,
    hash TEXT NOT NULL,
    is_pre_apply INTEGER NOT NULL DEFAULT 0,
    archive_path TEXT
);

CREATE TABLE IF NOT EXISTS config_dry_runs_local (
    id TEXT PRIMARY KEY,
    received_at TEXT NOT NULL,
    payload TEXT NOT NULL,
    report TEXT NOT NULL,
    expires_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS config_apply_history_local (
    id TEXT PRIMARY KEY,
    applied_at TEXT NOT NULL,
    dry_run_id TEXT NOT NULL,
    idempotency_key TEXT UNIQUE,
    pre_snapshot_id TEXT NOT NULL,
    post_snapshot_id TEXT,
    status TEXT NOT NULL,
    error TEXT
);

-- EPIC-AG-06
CREATE TABLE IF NOT EXISTS verification_runs_local (
    run_id TEXT PRIMARY KEY,
    level TEXT NOT NULL,
    backup_id TEXT NOT NULL,
    status TEXT NOT NULL,
    sandbox_driver TEXT,
    sandbox_workdir TEXT,
    started_at TEXT,
    completed_at TEXT,
    rto_seconds INTEGER,
    rto_breakdown TEXT,
    log_path TEXT,
    error TEXT
);

-- EPIC-AG-07
CREATE TABLE IF NOT EXISTS restore_runs_local (
    run_id TEXT PRIMARY KEY,
    intent TEXT NOT NULL,
    cluster_mode TEXT,
    status TEXT NOT NULL,
    target_type TEXT NOT NULL,
    target TEXT,
    sandbox_workdir TEXT,
    sandbox_dsn TEXT,
    expires_at TEXT,
    started_at TEXT,
    completed_at TEXT,
    log_path TEXT,
    error TEXT
);

CREATE TABLE IF NOT EXISTS restore_stages_local (
    run_id TEXT NOT NULL,
    stage TEXT NOT NULL,
    status TEXT NOT NULL,
    progress INTEGER NOT NULL DEFAULT 0,
    started_at TEXT,
    completed_at TEXT,
    detail TEXT,
    PRIMARY KEY (run_id, stage)
);

-- EPIC-AG-08
CREATE TABLE IF NOT EXISTS restore_points_local (
    rp_id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    mode TEXT NOT NULL,
    lsn TEXT,
    timeline INTEGER,
    pre_state_snapshot TEXT,
    created_at TEXT,
    wal_verified_at TEXT,
    wal_missing TEXT,
    status TEXT NOT NULL
);
