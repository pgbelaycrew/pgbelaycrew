// SPDX-License-Identifier: AGPL-3.0-or-later
// Centralised domain types. Aligned with the future OpenAPI contract.

export type Criticality = 'critical' | 'high' | 'medium' | 'low';
export type ClusterHealth = 'healthy' | 'warning' | 'critical' | 'unknown';
export type AgentStatus = 'online' | 'offline' | 'degraded';
export type AgentRole = 'primary' | 'replica';

export interface ClusterDeletionRequest {
  requestedBy: string;
  requestedAt: string;
  reason: string | null;
}

export interface Cluster {
  id: string;
  name: string;
  description: string;
  criticality: Criticality;
  pgVersion: string;
  extensions: { name: string; version: string }[];
  sizeBytes: number;
  storageBackendId: string;
  schedule: string; // cron
  rtoTargetSeconds: number;
  rpoTargetSeconds: number;
  rtoMeasuredSeconds: number | null;
  rpoMeasuredSeconds: number | null;
  health: ClusterHealth;
  lastBackupAt: string | null;
  nextBackupAt: string | null;
  createdAt: string;
  pendingDeletion: ClusterDeletionRequest | null;
  /**
   * Who owns /etc/pgbelaycrew/walg.json on the agent.
   *
   * - `console` (default for new clusters): the dispatcher renders the
   *   whole file from storage credentials + policy on every
   *   policy.apply, and the agent overwrites it verbatim.
   * - `operator`: the file is host-managed; the console only merges
   *   policy-level WALG_* keys into whatever's on disk.
   */
  walgManagedBy: 'console' | 'operator';
}

export interface Agent {
  id: string;
  clusterId: string;
  hostname: string;
  role: AgentRole;
  version: string;
  status: AgentStatus;
  fingerprint: string;
  lastSeenAt: string;
  enrolledAt: string;
  /** OS-stable identifier (Linux: /etc/machine-id). Empty for legacy agents. */
  machineId?: string;
}

export type StorageType = 's3' | 'gcs' | 'azure';

// `type` is the wire protocol (S3 vs GCS vs Azure Blob).
// `provider` is *who* runs the bucket — drives the metrics/usage API we
// query, billing attribution, and the credential rotation flow. Multiple
// providers speak the S3 protocol, so the two fields are independent.
export type StorageProvider =
  | 'aws'
  | 'scaleway'
  | 'ovh'
  | 'minio'
  | 'cloudflare-r2'
  | 'gcp'
  | 'azure'
  | 'other';

export interface StorageBackend {
  id: string;
  name: string;
  type: StorageType;
  provider: StorageProvider;
  endpoint: string;
  region: string;
  bucket: string;
  versioning: boolean;
  objectLock: boolean;
  status: 'connected' | 'degraded' | 'inaccessible';
  lastCheckedAt: string;
  clustersUsing: string[];
}

// Metadata for the libsodium key configured on a storage backend. The key
// material itself never leaves the backend; the UI uses the fingerprint to
// confirm "a key is set" and timestamps to surface when it was last rotated.
export interface LibsodiumKeyMeta {
  storageBackendId: string;
  fingerprint: string;
  createdAt: string;
  createdBy: string | null;
  rotatedAt: string | null;
}

export type BackupType = 'full' | 'delta' | 'wal';
export type BackupStatus = 'running' | 'success' | 'failed' | 'queued';

export interface BackupRun {
  id: string;
  clusterId: string;
  type: BackupType;
  status: BackupStatus;
  startedAt: string;
  completedAt: string | null;
  durationSeconds: number | null;
  sizeBytes: number;
  lsnStart: string;
  lsnEnd: string | null;
  walgBackupName: string;
  sha256: string;
  storageBackendId: string;
  errorMessage?: string | null;
}

// One gRPC control-plane lifecycle event (agent connect/disconnect,
// auth failure, command dispatch outcome) from the console's event log.
export interface AgentEvent {
  id: string;
  type: string;
  clusterId: string | null;
  occurredAt: string;
  payload: Record<string, unknown>;
}

export interface Policy {
  clusterId: string;
  version: number;
  fullSchedule: string;
  deltaSchedule: string | null;
  retentionDays: number;
  retentionMinFulls: number;
  compression: 'zstd' | 'lz4' | 'none';
  encryption: boolean;
  appliedAt: string;
  appliedBy: string;
}

export type VerificationLevel = 'L1' | 'L2' | 'L3' | 'L4';
export type VerificationStatus = 'queued' | 'running' | 'success' | 'failed';
export type SandboxDriver = 'docker' | 'k8s' | 'ec2' | 'host';
export type ConfigurableLevel = 'L2' | 'L3' | 'L4';
export type AssertionSeverity = 'critical' | 'important' | 'info';

export interface VerificationRun {
  id: string;
  clusterId: string;
  backupId: string;
  level: VerificationLevel;
  status: VerificationStatus;
  sandboxDriver: SandboxDriver;
  startedAt: string;
  completedAt: string | null;
  rtoMeasuredSeconds: number | null;
  durationSeconds: number | null;
  assertionResults: AssertionResult[];
  attestationId: string | null;
  scenarioVersion: number | null;
  logLines?: VerificationLogLine[];
}

export interface VerificationLogLine {
  seq: number;
  ts: string;
  stage: string;
  level: 'info' | 'warn' | 'error' | 'success';
  line: string;
}

export interface AssertionResult {
  name: string;
  sql: string;
  expected: string;
  actual: string;
  passed: boolean;
}

export interface VerificationAssertion {
  id: string;
  name: string;
  sql: string;
  expected: string;
  severity: AssertionSeverity;
}

export interface VerificationScenario {
  level: ConfigurableLevel;
  sandboxDriver: SandboxDriver;
  rtoTargetSeconds: number;
  timeoutSeconds: number;
  assertions: VerificationAssertion[];
  autoTrigger: boolean;
  cron: string | null;
}

export interface VerificationScenarios {
  L2: VerificationScenario;
  L3: VerificationScenario;
  L4: VerificationScenario;
  version: number;
  updatedAt: string;
  updatedBy: string;
}

export type RestorePointMode = 'light' | 'enough' | 'safe' | 'paranoid';
export type RestorePointStatus = 'creating' | 'valid' | 'incomplete' | 'expired' | 'consumed';

export interface RestorePoint {
  id: string;
  clusterId: string;
  name: string;
  displayName: string;
  description: string;
  mode: RestorePointMode;
  status: RestorePointStatus;
  tags: string[];
  externalRef: string | null;
  createdBy: string;
  createdAt: string;
  expiresAt: string;
  ttlDays: number;
  baseBackupId: string | null;
  /** Non-null only for `paranoid` mode: the L2 verification run linked to this RP. */
  verificationId?: string | null;
  lsn: string;
  sizeBytes: number;
  schemaHash: string;
  tableCount: number;
}

export type RestoreIntent = 'sandbox' | 'recover-data' | 'restore-cluster';
export type ClusterRestoreMode = 'drill' | 'real';
export type RestoreStatus =
  | 'pending'
  | 'awaiting-approval'
  | 'running'
  | 'success'
  | 'failed'
  | 'aborted';

export type RestoreTargetType = 'latest' | 'time' | 'lsn' | 'name';

export type RestoreStageName =
  | 'fetch-base'
  | 'apply-wal'
  | 'verify'
  | 'stand-up'
  | 'copy-back'
  | 'dump'
  | 'target-provision'
  | 'load'
  | 'post-upgrade-assertions';
export type RestoreStageStatus = 'pending' | 'running' | 'done' | 'failed' | 'skipped';

export type UpgradeMethod = 'dump-restore' | 'pg_upgrade';

export interface UpgradeAssertion {
  name: string;
  severity: 'error' | 'warn' | 'info';
  passed: boolean;
  expected?: string | null;
  actual?: string | null;
  detail?: string | null;
  recordedAt?: string | null;
}

export interface UpgradePreflight {
  sourcePgVersion: string;
  targetPgVersion: string;
  missingExtensions: string[];
  unavailableInImage?: string[];
  blocking: boolean;
  checkedAt?: string | null;
}

/**
 * One row of the cluster dashboard's "Upgrade tests" panel. Returned
 * by GET /api/v1/clusters/{id}/upgrade-tests — latest result per
 * (cluster, targetPgVersion). Doubles as compliance evidence.
 */
export interface UpgradeTestSummary {
  clusterId: string;
  targetPgVersion: string;
  sourcePgVersion?: string | null;
  upgradeMethod?: UpgradeMethod | null;
  runId: string;
  status: RestoreStatus;
  startedAt: string;
  completedAt?: string | null;
  assertionsPassed: number;
  assertionsFailed: number;
  missingExtensions?: string[];
}

export interface RestoreStage {
  name: RestoreStageName;
  label: string;
  status: RestoreStageStatus;
  progress: number;
  detail: string | null;
  startedAt: string | null;
  completedAt: string | null;
}

export interface RestoreApproval {
  approver: string;
  at: string;
}

export interface RestoreRun {
  id: string;
  clusterId: string;
  intent: RestoreIntent;
  /** Only set when intent === 'restore-cluster'. */
  clusterMode: ClusterRestoreMode | null;
  status: RestoreStatus;
  startedAt: string;
  completedAt: string | null;
  targetType: RestoreTargetType;
  targetLsn: string | null;
  targetTime: string | null;
  targetName: string | null;
  sandboxDriver: SandboxDriver | null;
  sandboxEndpoint: string | null;
  /** Auto-expiry for sandbox runs. */
  expiresAt: string | null;
  requestedBy: string;
  approvedBy: string | null;
  /** Filled as approvers sign off on a destructive run. */
  approvals: RestoreApproval[];
  stages: RestoreStage[];
  abortRequested: boolean;
  /** Tables targeted by recover-data intent. */
  recoveredTables: string[];
  /** Set when copy-back is applied (recover-data only). */
  copyBackAt: string | null;
  /** Upgrade-test surface — non-null only for sandbox runs whose target
   *  PG version differs from the source. */
  targetPgVersion?: string | null;
  upgradeMethod?: UpgradeMethod | null;
  isUpgradeTest?: boolean;
  upgradePreflight?: UpgradePreflight | null;
  upgradeAssertions?: UpgradeAssertion[];
}

/**
 * One streamed line of agent output during a restore run. Emitted by the
 * agent for each line of pg_ctl / wal-g / pg_resetwal stdout/stderr plus
 * the milestone messages logged between commands. Persisted server-side
 * in `restore_logs` and surfaced here via `GET /restores/{id}/logs?after=`
 * + the `restore.log` SSE event.
 *
 * `seq` is the stable cursor: pass the highest value already rendered to
 * `?after=` to resume tailing without gaps after a reconnect.
 */
export interface RestoreLogLine {
  seq: number;
  ts: string;
  stage: string;
  level: 'info' | 'warn' | 'error' | 'success';
  line: string;
}

export type FindingSeverity = 'critical' | 'important' | 'suggestion' | 'info';
export type FindingStatus = 'open' | 'resolved' | 'ignored';

export interface Finding {
  id: string;
  clusterId: string;
  code: string; // WALG-Cxxx, WALG-Wxxx, etc.
  severity: FindingSeverity;
  title: string;
  description: string;
  impact: string;
  recommendation: string;
  status: FindingStatus;
  detectedAt: string;
}

export interface ConfigProfile {
  id: string;
  name: string;
  workload: string;
  description: string;
  fullSchedule: string;
  deltaSchedule: string | null;
  retentionDays: number;
  retentionMinFulls: number;
  compression: 'zstd' | 'lz4' | 'none';
  builtin: boolean;
}

export type DriftMode = 'report-only' | 'pause-on-drift' | 'enforce';
export type DriftStatus = 'pending' | 'resolved' | 'reported';

/** Per-section diff between baseline and the agent's reported config. */
export interface DriftDiffSection {
  added: Record<string, unknown>;
  removed: Record<string, unknown>;
  changed: Record<string, { from: unknown; to: unknown }>;
}

export interface DriftDiff {
  walg_env?: DriftDiffSection;
  postgres_settings?: DriftDiffSection;
}

export interface DriftEvent {
  id: string;
  clusterId: string;
  agentId: string;
  agentHostname: string;
  mode: DriftMode;
  status: DriftStatus;
  detectedAt: string;
  description: string;
  expectedHash: string;
  actualHash: string;
  diff: DriftDiff;
  resolvedAt: string | null;
}

export interface Attestation {
  id: string;
  verificationId: string;
  clusterId: string;
  backupId: string;
  level: VerificationLevel;
  rtoSeconds: number;
  signedAt: string;
  // Hex-encoded ed25519 signature from the backend; the field is omitted
  // from the response when the row was inserted before key rotation, so
  // the UI must treat it as optional.
  signature?: string;
}

// =============================================================================
// Compliance — multi-framework controls, evidence, gaps, history, ticker.
// =============================================================================

export type ComplianceFramework = 'soc2' | 'iso27001' | 'hipaa' | 'gdpr' | 'pci-dss';
export type ControlStatus = 'pass' | 'warn' | 'fail' | 'unknown';
export type EvidenceFreshness = 'fresh' | 'aging' | 'stale' | 'expired';

export interface EvidenceLink {
  // 'restore' is emitted by `restores.upgrade_test_recent` and
  // `restores.drill_recent` evaluators; refId is the restore_runs UUID,
  // letting the drawer link straight to /clusters/:id/restore/:rid.
  type: 'verification' | 'audit' | 'attestation' | 'policy' | 'finding' | 'manual' | 'restore';
  refId: string;
  label: string;
  collectedAt: string;
}

export interface ComplianceWaiver {
  reason: string;
  grantedBy: string;
  grantedAt: string;
  expiresAt: string;
}

export interface ComplianceControl {
  // Stable id, e.g. "SOC2-CC7.5". Composite of framework + framework section.
  id: string;
  framework: ComplianceFramework;
  // Framework-internal section reference, e.g. CC7.5 / A.12.3.
  section: string;
  title: string;
  description: string;
  status: ControlStatus;
  // Same evidence object can appear under several controls — drives the
  // "shared evidence" callout in the UI.
  evidence: EvidenceLink[];
  evidenceFreshness: EvidenceFreshness;
  evidenceUpdatedAt: string | null;
  // Other controls (by id) that this one satisfies via shared evidence.
  alsoSatisfies: string[];
  waiver: ComplianceWaiver | null;
}

export type GapSeverity = 'critical' | 'high' | 'medium' | 'low';

export interface ComplianceGap {
  id: string;
  controlId: string;
  framework: ComplianceFramework;
  title: string;
  severity: GapSeverity;
  detectedAt: string;
  blastRadius: 'tenant' | 'cluster' | 'environment' | 'org';
  recommendedAction: string;
  waiver: ComplianceWaiver | null;
  snoozedUntil: string | null;
}

export interface ComplianceHistoryDay {
  date: string; // YYYY-MM-DD
  pass: number;
  warn: number;
  fail: number;
}

export type ComplianceTickerKind =
  | 'control.passed'
  | 'control.regressed'
  | 'evidence.refreshed'
  | 'drift.detected'
  | 'attestation.signed'
  | 'waiver.granted'
  | 'waiver.expired';

export interface ComplianceTickerEvent {
  id: string;
  ts: string;
  kind: ComplianceTickerKind;
  controlId: string | null;
  framework: ComplianceFramework | null;
  message: string;
}

export interface ComplianceClusterCell {
  clusterId: string;
  controlId: string;
  status: ControlStatus;
}

export interface BundleManifest {
  framework: ComplianceFramework | 'all';
  period: string;
  // Set when the bundle was generated with a per-cluster scope.
  clusterId?: string;
  generatedAt: string;
  contents: { path: string; sizeBytes: number; sha256: string }[];
  totalSizeBytes: number;
  manifestHash: string;
  shareToken: string | null;
}

export type AuditAction =
  | 'login'
  | 'logout'
  | 'cluster.created'
  | 'cluster.updated'
  | 'cluster.deleted'
  | 'backup.run'
  | 'backup.deleted'
  | 'verification.completed'
  | 'verification.failed'
  | 'restore.start'
  | 'restore.completed'
  | 'restore.aborted'
  | 'restore-point.created'
  | 'restore-point.consumed'
  | 'restore-point.expired'
  | 'policy.updated'
  | 'config.applied'
  | 'config.drift.resolved'
  | 'storage.connected'
  | 'storage.rotated'
  | 'agent.revoked'
  | 'team.member.added'
  | 'team.member.removed'
  | 'team.member.role-changed'
  | 'team.member.suspended'
  | 'team.member.reactivated'
  | 'team.invite.created'
  | 'team.invite.revoked';

export type AuditStatus = 'success' | 'failure' | 'info';

export interface AuditEntry {
  id: string;
  timestamp: string;
  actor: string;
  action: AuditAction;
  resourceType: string;
  resourceId: string;
  status: AuditStatus;
  details: Record<string, unknown>;
  hash: string;
  previousHash: string;
}

export interface ClusterCardKpi {
  rpo: { value: number | null; ok: boolean };
  rto: { value: number | null; ok: boolean };
}

// `Role` is the user-facing role name. Mirrors $lib/auth/rbac > Role.
export type TeamRole = 'viewer' | 'operator' | 'admin';

export type TeamMemberStatus = 'active' | 'suspended';

export interface TeamMember {
  id: string;
  name: string;
  email: string;
  role: TeamRole;
  status: TeamMemberStatus;
  addedAt: string;
  lastActiveAt: string | null;
}

export type TeamInviteStatus = 'pending' | 'expired' | 'revoked' | 'accepted';

export interface TeamInvite {
  id: string;
  email: string;
  role: TeamRole;
  status: TeamInviteStatus;
  invitedBy: string;
  invitedAt: string;
  expiresAt: string;
  // Mock token shown once on creation. Stored truncated thereafter.
  tokenMasked: string;
}
