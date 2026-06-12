-- +goose Up
-- +goose StatementBegin
--
-- Multi-framework compliance: frameworks, controls, evaluations,
-- waivers, gaps, bundles, team invites.
--
-- The full controls catalogue ships seeded here. Auto-evaluator names
-- map to functions registered in compliance/evaluators.go; controls
-- with NULL auto_evaluator are manual-attestation (the UI shows them
-- as `unknown` until a human attests).
--
-- compliance_controls / compliance_gaps DO NOT carry owner_email —
-- the UI dropped per-control ownership in V1, and a column nothing
-- reads is a maintenance trap.
--

CREATE TABLE compliance_frameworks (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL,
    version     TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT ''
);
INSERT INTO compliance_frameworks (id, name, version, description) VALUES
    ('soc2',     'SOC 2',         '2017',  'Trust Services Criteria — Common Criteria + Availability'),
    ('iso27001', 'ISO/IEC 27001', '2022',  'Information Security Management Systems'),
    ('hipaa',    'HIPAA',         '2013',  'Health Insurance Portability and Accountability Act'),
    ('gdpr',     'GDPR',          '2018',  'General Data Protection Regulation'),
    ('pci-dss',  'PCI DSS',       '4.0',   'Payment Card Industry Data Security Standard');

CREATE TABLE compliance_controls (
    id              TEXT PRIMARY KEY,
    framework_id    TEXT NOT NULL REFERENCES compliance_frameworks(id),
    section         TEXT NOT NULL,
    title           TEXT NOT NULL,
    description     TEXT NOT NULL DEFAULT '',
    also_satisfies  TEXT[] NOT NULL DEFAULT ARRAY[]::TEXT[],
    auto_evaluator  TEXT
);

-- Initial seed — 5 SOC2 / ISO controls used by the smoke tests.
INSERT INTO compliance_controls (id, framework_id, section, title, description, auto_evaluator) VALUES
    ('SOC2-CC7.5',  'soc2',     'CC7.5',  'Recovery testing of backups', 'Backups are tested at least annually with full recovery.', 'verifications.l2_in_last_year'),
    ('SOC2-CC9.1',  'soc2',     'CC9.1',  'Risk mitigation: backups exist', 'Documented backup process; recent successful run.',       'backups.recent_success'),
    ('SOC2-A1.2',   'soc2',     'A1.2',   'Availability monitoring',        'Health monitoring for backup pipelines.',                  'agents.heartbeat_recent'),
    ('SOC2-CC6.1',  'soc2',     'CC6.1',  'Logical access controls',        'mTLS + OIDC + RBAC enforced.',                             'auth.rbac_active'),
    ('ISO-A.12.3.1','iso27001', 'A.12.3', 'Information backup',             'Backup procedures and verification.',                       'verifications.l2_in_last_year');

-- Full catalogue across SOC2 / ISO27001:2022 / HIPAA / GDPR / PCI DSS.
INSERT INTO compliance_controls (id, framework_id, section, title, description, auto_evaluator) VALUES
    ('SOC2-CC6.6',  'soc2',     'CC6.6',  'Encryption at rest',
        'Backup data must be encrypted at rest in the storage backend.',
        'storage.versioning_enabled'),
    ('SOC2-CC6.7',  'soc2',     'CC6.7',  'Encryption in transit',
        'mTLS between agents and console; TLS to storage backends.',
        'auth.mtls_in_transit'),
    ('SOC2-CC7.2',  'soc2',     'CC7.2',  'Continuous monitoring',
        'Agents heartbeat and drift events are observed.',
        'agents.heartbeat_recent'),
    ('SOC2-CC7.3',  'soc2',     'CC7.3',  'Incident response',
        'Audit log is immutable (sha256 chain) and exportable.',
        'audit.chain_intact'),
    ('SOC2-A1.1',   'soc2',     'A1.1',   'Capacity & availability planning',
        'Bucket versioning + retention policies meet RTO/RPO targets.',
        'storage.versioning_enabled'),
    ('SOC2-A1.3',   'soc2',     'A1.3',   'Recovery testing executed',
        'Restore drills are run on a cadence matching policy.',
        'restores.drill_recent'),
    ('SOC2-CC8.1-UPGRADE', 'soc2', 'CC8.1',
        'Major-version upgrade rehearsal',
        'A successful upgrade test (sandbox restore into a newer PG version, with extensions parity verified) ran in the last 365 days.',
        'restores.upgrade_test_recent'),
    ('ISO-A.5.29',  'iso27001', 'A.5.29', 'Information security during disruption',
        'Documented backup/restore process verified for ICT continuity.',
        'restores.drill_recent'),
    ('ISO-A.5.30',  'iso27001', 'A.5.30', 'ICT readiness for business continuity',
        'BC plans validated by drill restores within the period.',
        'restores.drill_recent'),
    ('ISO-A.8.13',  'iso27001', 'A.8.13', 'Information backup',
        'Backup procedures executed and verified.',
        'backups.recent_success'),
    ('ISO-A.8.14',  'iso27001', 'A.8.14', 'Redundancy of processing facilities',
        'Object Lock or equivalent immutability for backup media.',
        'storage.object_lock_enabled'),
    ('ISO-A.8.16',  'iso27001', 'A.8.16', 'Monitoring activities',
        'Backup pipeline events captured in audit + heartbeats observed.',
        'agents.heartbeat_recent'),
    ('ISO-A12.3.1-UPGRADE', 'iso27001', 'A.12.3.1',
        'Backup recoverability across PG versions',
        'A successful upgrade test ran in the last 365 days proving that backups can be loaded into a newer PG major version.',
        'restores.upgrade_test_recent'),
    ('HIPAA-308a7iiA','hipaa',  '§164.308(a)(7)(ii)(A)', 'Data Backup Plan',
        'Established retrievable exact copy procedures.',
        'backups.recent_success'),
    ('HIPAA-308a7iiB','hipaa',  '§164.308(a)(7)(ii)(B)', 'Disaster Recovery Plan',
        'Restore procedures documented and exercised.',
        'restores.drill_recent'),
    ('HIPAA-308a7iiC','hipaa',  '§164.308(a)(7)(ii)(C)', 'Emergency Mode Operation Plan',
        'Procedures to continue critical processes during disruption.',
        'hipaa.emergency_mode_ready'),
    ('HIPAA-308a7iiD','hipaa',  '§164.308(a)(7)(ii)(D)', 'Testing and Revision Procedures',
        'Periodic testing of contingency plans (verifications + restore drills).',
        'verifications.l2_in_last_year'),
    ('HIPAA-310d2iv','hipaa',   '§164.310(d)(2)(iv)',     'Data backup and storage',
        'Retrievable exact copy before equipment movement.',
        'storage.versioning_enabled'),
    ('GDPR-Art32-1b','gdpr',    'Art. 32(1)(b)', 'Confidentiality, integrity, availability',
        'Encryption + immutability for personal data backups.',
        'storage.object_lock_enabled'),
    ('GDPR-Art32-1c','gdpr',    'Art. 32(1)(c)', 'Restore availability and access',
        'Ability to restore in a timely manner after an incident.',
        'restores.drill_recent'),
    ('GDPR-Art32-1d','gdpr',    'Art. 32(1)(d)', 'Regular testing',
        'Process for regularly testing the effectiveness of safeguards.',
        'verifications.l2_in_last_year'),
    ('GDPR-Art5-1f','gdpr',     'Art. 5(1)(f)',  'Integrity and confidentiality',
        'Hash-chained audit log demonstrates integrity.',
        'audit.chain_intact'),
    ('GDPR-Art33',   'gdpr',    'Art. 33',       'Breach notification',
        'Audit log retained 6+ years and immutable for forensics.',
        'audit.chain_intact'),
    ('PCI-3.5',     'pci-dss',  '3.5',    'Cryptographic key management',
        'DEK/KEK split + rotation procedures documented.',
        'crypto.kek_dek_split'),
    ('PCI-9.4',     'pci-dss',  '9.4',    'Backup media protection',
        'Media is inventoried, classified, and protected.',
        'storage.object_lock_enabled'),
    ('PCI-10.5',    'pci-dss',  '10.5',   'Audit log integrity',
        'Audit logs are protected from modification.',
        'audit.chain_intact'),
    ('PCI-11.5',    'pci-dss',  '11.5',   'Critical files monitored',
        'Configuration drift detection is active.',
        'agents.heartbeat_recent'),
    ('PCI-12.10',   'pci-dss',  '12.10',  'Incident response',
        'Plan + tested via restore drills; audit available.',
        'restores.drill_recent');

CREATE TABLE compliance_evaluations (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    control_id          TEXT NOT NULL REFERENCES compliance_controls(id),
    cluster_id          UUID REFERENCES clusters(id) ON DELETE CASCADE,
    status              control_status_kind NOT NULL,
    evidence            JSONB NOT NULL,
    evidence_freshness  evidence_freshness_kind NOT NULL,
    evidence_updated_at TIMESTAMPTZ,
    evaluated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_compliance_evaluations_lookup
    ON compliance_evaluations (control_id, cluster_id, evaluated_at DESC);

CREATE TABLE compliance_waivers (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    control_id  TEXT NOT NULL REFERENCES compliance_controls(id),
    cluster_id  UUID REFERENCES clusters(id) ON DELETE CASCADE,
    reason      TEXT NOT NULL,
    granted_by  UUID NOT NULL REFERENCES users(id),
    granted_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at  TIMESTAMPTZ NOT NULL,
    revoked_at  TIMESTAMPTZ
);
CREATE INDEX idx_compliance_waivers_lookup ON compliance_waivers (control_id, cluster_id);
CREATE INDEX idx_compliance_waivers_granted_by ON compliance_waivers (granted_by);

CREATE TABLE compliance_gaps (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    control_id          TEXT NOT NULL REFERENCES compliance_controls(id),
    framework_id        TEXT NOT NULL REFERENCES compliance_frameworks(id),
    cluster_id          UUID REFERENCES clusters(id) ON DELETE CASCADE,
    title               TEXT NOT NULL,
    severity            TEXT NOT NULL CHECK (severity IN ('critical','high','medium','low')),
    blast_radius        TEXT NOT NULL CHECK (blast_radius IN ('tenant','cluster','environment','org')),
    recommended_action  TEXT NOT NULL,
    detected_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    snoozed_until       TIMESTAMPTZ,
    resolved_at         TIMESTAMPTZ
);
CREATE INDEX idx_compliance_gaps_open ON compliance_gaps (resolved_at) WHERE resolved_at IS NULL;

CREATE TABLE compliance_bundles (
    id                     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    framework_id           TEXT,
    cluster_id             UUID REFERENCES clusters(id) ON DELETE SET NULL,
    period                 TEXT NOT NULL,
    generated_by           UUID NOT NULL REFERENCES users(id),
    generated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    manifest               JSONB NOT NULL,
    storage_path           TEXT NOT NULL,
    share_token_hash       TEXT,
    share_token_expires_at TIMESTAMPTZ
);
CREATE INDEX idx_compliance_bundles_generated_by ON compliance_bundles (generated_by);

CREATE TABLE team_invites (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    email            TEXT NOT NULL,
    role             team_role_kind NOT NULL,
    status           TEXT NOT NULL DEFAULT 'pending'
                          CHECK (status IN ('pending','accepted','expired','revoked')),
    invited_by       UUID NOT NULL REFERENCES users(id),
    invited_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at       TIMESTAMPTZ NOT NULL,
    token_hash       TEXT NOT NULL,
    accepted_user_id UUID REFERENCES users(id)
);
CREATE INDEX idx_team_invites_invited_by ON team_invites (invited_by);
CREATE INDEX idx_team_invites_accepted_user ON team_invites (accepted_user_id);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS team_invites;
DROP TABLE IF EXISTS compliance_bundles;
DROP TABLE IF EXISTS compliance_gaps;
DROP TABLE IF EXISTS compliance_waivers;
DROP TABLE IF EXISTS compliance_evaluations;
DROP TABLE IF EXISTS compliance_controls;
DROP TABLE IF EXISTS compliance_frameworks;

-- +goose StatementEnd
