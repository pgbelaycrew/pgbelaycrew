// SPDX-License-Identifier: AGPL-3.0-or-later
// Package domain houses the canonical Go representation of every API
// resource. The OpenAPI contract is generated *for* the UI; these structs
// are what the handlers serialize. Field names match the JSON contract.
package domain

import (
	"time"

	"github.com/google/uuid"
)

// ============================================================================
// Clusters
// ============================================================================

type Extension struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type ClusterDeletionRequest struct {
	RequestedBy string    `json:"requestedBy"`
	RequestedAt time.Time `json:"requestedAt"`
	Reason      *string   `json:"reason"`
}

type Cluster struct {
	ID                 uuid.UUID               `json:"id"`
	Name               string                  `json:"name"`
	Description        string                  `json:"description"`
	Criticality        string                  `json:"criticality"`
	PgVersion          string                  `json:"pgVersion"`
	Extensions         []Extension             `json:"extensions"`
	SizeBytes          int64                   `json:"sizeBytes"`
	StorageBackendID   *uuid.UUID              `json:"storageBackendId"`
	Schedule           string                  `json:"schedule"`
	RtoTargetSeconds   int                     `json:"rtoTargetSeconds"`
	RpoTargetSeconds   int                     `json:"rpoTargetSeconds"`
	RtoMeasuredSeconds *int                    `json:"rtoMeasuredSeconds"`
	RpoMeasuredSeconds *int                    `json:"rpoMeasuredSeconds"`
	Health             string                  `json:"health"`
	LastBackupAt       *time.Time              `json:"lastBackupAt"`
	NextBackupAt       *time.Time              `json:"nextBackupAt"`
	CreatedAt          time.Time               `json:"createdAt"`
	PendingDeletion    *ClusterDeletionRequest `json:"pendingDeletion"`
	// WalgManagedBy is "console" (default — the dispatcher renders the
	// full /etc/pgbelaycrew/walg.json from storage_backends +
	// credentials + libsodium key + policy and the agent overwrites
	// it on every policy.apply) or "operator" (agent's on-disk file is
	// seeded out-of-band and the console only merges policy-level
	// WALG_* keys; legacy mode kept for clusters whose ops want to
	// keep ownership of the file on the host).
	WalgManagedBy string `json:"walgManagedBy"`
}

type Agent struct {
	ID          uuid.UUID  `json:"id"`
	ClusterID   uuid.UUID  `json:"clusterId"`
	Hostname    string     `json:"hostname"`
	Role        string     `json:"role"`
	Version     string     `json:"version"`
	Status      string     `json:"status"`
	Fingerprint string     `json:"fingerprint"`
	LastSeenAt  *time.Time `json:"lastSeenAt"`
	EnrolledAt  time.Time  `json:"enrolledAt"`
	// MachineID is the OS-stable identifier the agent ships at enroll
	// time (typically /etc/machine-id on Linux). Empty for legacy
	// agents that haven't been re-enrolled with the newer client. The
	// console uses (cluster_id, machine_id) for duplicate-enrollment
	// detection; surfaced in the API so the UI can flag a clone or a
	// reinstall.
	MachineID string `json:"machineId,omitempty"`
}

// ============================================================================
// Storage backends (EPIC-BE-04)
// ============================================================================

type StorageBackend struct {
	ID            uuid.UUID   `json:"id"`
	Name          string      `json:"name"`
	Type          string      `json:"type"`
	Provider      string      `json:"provider"`
	Endpoint      *string     `json:"endpoint"`
	Region        string      `json:"region"`
	Bucket        string      `json:"bucket"`
	Versioning    bool        `json:"versioning"`
	ObjectLock    bool        `json:"objectLock"`
	Status        string      `json:"status"`
	LastCheckedAt *time.Time  `json:"lastCheckedAt"`
	ClustersUsing []uuid.UUID `json:"clustersUsing"`
}

// ============================================================================
// Backups (EPIC-BE-05)
// ============================================================================

type Policy struct {
	ClusterID         uuid.UUID `json:"clusterId"`
	Version           int       `json:"version"`
	FullSchedule      string    `json:"fullSchedule"`
	DeltaSchedule     *string   `json:"deltaSchedule"`
	RetentionDays     int       `json:"retentionDays"`
	RetentionMinFulls int       `json:"retentionMinFulls"`
	Compression       string    `json:"compression"`
	Encryption        bool      `json:"encryption"`
	AppliedAt         time.Time `json:"appliedAt"`
	AppliedBy         string    `json:"appliedBy"`
	Notes             string    `json:"notes,omitempty"`
}

type BackupRun struct {
	ID               uuid.UUID      `json:"id"`
	ClusterID        uuid.UUID      `json:"clusterId"`
	Type             string         `json:"type"`
	Status           string         `json:"status"`
	StartedAt        time.Time      `json:"startedAt"`
	CompletedAt      *time.Time     `json:"completedAt"`
	DurationSeconds  *int           `json:"durationSeconds"`
	SizeBytes        int64          `json:"sizeBytes"`
	LsnStart         string         `json:"lsnStart"`
	LsnEnd           *string        `json:"lsnEnd"`
	WalgBackupName   string         `json:"walgBackupName"`
	SHA256           string         `json:"sha256"`
	StorageBackendID uuid.UUID      `json:"storageBackendId"`
	Progress         map[string]any `json:"progress,omitempty"`
	ErrorMessage     *string        `json:"errorMessage,omitempty"`
}

type WalArchiveStatus struct {
	ClusterID       uuid.UUID  `json:"clusterId"`
	LastArchivedLsn *string    `json:"lastArchivedLsn"`
	LastArchivedAt  *time.Time `json:"lastArchivedAt"`
	FailedCount24h  int        `json:"failedCount24h"`
	// ArchiveMode reflects PostgreSQL's `archive_mode` GUC at probe time
	// ("off" / "on" / "always"). The Light restore-point mode keys off
	// this value: archive_mode=off can never produce a recoverable
	// markup, so the worker falls back to a delta backup.
	ArchiveMode string `json:"archiveMode"`
	// ArchiveCommand is the configured wal-push command. Surfaced so the
	// UI can show *what* will run when archiving fires.
	ArchiveCommand string `json:"archiveCommand"`
}

// ============================================================================
// Verifications (EPIC-BE-07)
// ============================================================================

type AssertionResult struct {
	Name     string `json:"name"`
	SQL      string `json:"sql"`
	Expected string `json:"expected"`
	Actual   string `json:"actual"`
	Passed   bool   `json:"passed"`
}

type VerificationAssertion struct {
	ID       uuid.UUID `json:"id"`
	Name     string    `json:"name"`
	SQL      string    `json:"sql"`
	Expected string    `json:"expected"`
	Severity string    `json:"severity"`
	Levels   []string  `json:"levels,omitempty"`
}

type VerificationRun struct {
	ID                 uuid.UUID             `json:"id"`
	ClusterID          uuid.UUID             `json:"clusterId"`
	BackupID           uuid.UUID             `json:"backupId"`
	Level              string                `json:"level"`
	Status             string                `json:"status"`
	SandboxDriver      string                `json:"sandboxDriver,omitempty"`
	StartedAt          time.Time             `json:"startedAt"`
	CompletedAt        *time.Time            `json:"completedAt"`
	RtoMeasuredSeconds *int                  `json:"rtoMeasuredSeconds"`
	DurationSeconds    *int                  `json:"durationSeconds"`
	AssertionResults   []AssertionResult     `json:"assertionResults"`
	AttestationID      *uuid.UUID            `json:"attestationId"`
	ScenarioVersion    *int                  `json:"scenarioVersion"`
	RtoBreakdown       map[string]int        `json:"rtoBreakdown,omitempty"`
	LogLines           []VerificationLogLine `json:"logLines"`
}

// VerificationLogLine matches the shape LogStream renders. The
// simulation worker writes a fixed buffer per run; the real BE-07
// pipeline will append lines as the sandbox driver streams them.
type VerificationLogLine struct {
	Seq   int64     `json:"seq"`
	Ts    time.Time `json:"ts"`
	Stage string    `json:"stage"`
	Level string    `json:"level"`
	Line  string    `json:"line"`
}

type Attestation struct {
	ID             uuid.UUID `json:"id"`
	VerificationID uuid.UUID `json:"verificationId"`
	ClusterID      uuid.UUID `json:"clusterId"`
	BackupID       uuid.UUID `json:"backupId"`
	Level          string    `json:"level"`
	RtoSeconds     int       `json:"rtoSeconds"`
	SignedAt       time.Time `json:"signedAt"`
	Signature      string    `json:"signature,omitempty"`
}

// ============================================================================
// Restore (EPIC-BE-08)
// ============================================================================

type RestoreStage struct {
	Name        string     `json:"name"`
	Label       string     `json:"label"`
	Status      string     `json:"status"`
	Progress    float64    `json:"progress"`
	Detail      *string    `json:"detail"`
	StartedAt   *time.Time `json:"startedAt"`
	CompletedAt *time.Time `json:"completedAt"`
}

type RestoreApproval struct {
	Approver string    `json:"approver"`
	At       time.Time `json:"at"`
}

type RestoreRun struct {
	ID              uuid.UUID         `json:"id"`
	ClusterID       uuid.UUID         `json:"clusterId"`
	Intent          string            `json:"intent"`
	ClusterMode     *string           `json:"clusterMode"`
	Status          string            `json:"status"`
	StartedAt       time.Time         `json:"startedAt"`
	CompletedAt     *time.Time        `json:"completedAt"`
	TargetType      string            `json:"targetType"`
	TargetLsn       *string           `json:"targetLsn"`
	TargetTime      *time.Time        `json:"targetTime"`
	TargetName      *string           `json:"targetName"`
	SandboxDriver   *string           `json:"sandboxDriver"`
	SandboxEndpoint *string           `json:"sandboxEndpoint"`
	ExpiresAt       *time.Time        `json:"expiresAt"`
	RequestedBy     string            `json:"requestedBy"`
	ApprovedBy      *string           `json:"approvedBy"`
	Approvals       []RestoreApproval `json:"approvals"`
	Stages          []RestoreStage    `json:"stages"`
	AbortRequested  bool              `json:"abortRequested"`
	RecoveredTables []string          `json:"recoveredTables"`
	CopyBackAt      *time.Time        `json:"copyBackAt"`

	// Upgrade-test surface — non-nil only for sandbox runs whose target
	// PG version differs from the source. See migration 0026.
	TargetPgVersion   *string            `json:"targetPgVersion"`
	UpgradeMethod     *string            `json:"upgradeMethod"`
	IsUpgradeTest     bool               `json:"isUpgradeTest"`
	UpgradePreflight  *UpgradePreflight  `json:"upgradePreflight,omitempty"`
	UpgradeAssertions []UpgradeAssertion `json:"upgradeAssertions,omitempty"`
}

// UpgradePreflight is the pre-flight summary the precheck step emits when
// the operator chose an upgrade-test target. Persisted in
// `restore_extensions_check.target_extensions_available` + sibling
// columns. The UI surfaces it in the wizard before the run is queued so
// the operator can refuse to proceed if extensions are missing.
type UpgradePreflight struct {
	SourcePgVersion    string     `json:"sourcePgVersion"`
	TargetPgVersion    string     `json:"targetPgVersion"`
	MissingExtensions  []string   `json:"missingExtensions"`
	UnavailableInImage []string   `json:"unavailableInImage,omitempty"`
	Blocking           bool       `json:"blocking"`
	CheckedAt          *time.Time `json:"checkedAt,omitempty"`
}

// UpgradeAssertion is one row from restore_upgrade_assertions — the result
// of a post-upgrade check the agent ran in the target sandbox.
type UpgradeAssertion struct {
	Name       string     `json:"name"`
	Severity   string     `json:"severity"`
	Passed     bool       `json:"passed"`
	Expected   *string    `json:"expected,omitempty"`
	Actual     *string    `json:"actual,omitempty"`
	Detail     *string    `json:"detail,omitempty"`
	RecordedAt *time.Time `json:"recordedAt,omitempty"`
}

// UpgradeTestSummary is one row of the cluster-dashboard "Upgrade tests"
// panel: the *latest* upgrade test per (cluster, targetPgVersion). Built
// off restore_runs WHERE is_upgrade_test = true and aggregated server-side
// to keep the UI a thin renderer.
type UpgradeTestSummary struct {
	ClusterID         uuid.UUID  `json:"clusterId"`
	TargetPgVersion   string     `json:"targetPgVersion"`
	SourcePgVersion   *string    `json:"sourcePgVersion,omitempty"`
	UpgradeMethod     *string    `json:"upgradeMethod,omitempty"`
	RunID             uuid.UUID  `json:"runId"`
	Status            string     `json:"status"`
	StartedAt         time.Time  `json:"startedAt"`
	CompletedAt       *time.Time `json:"completedAt,omitempty"`
	AssertionsPassed  int        `json:"assertionsPassed"`
	AssertionsFailed  int        `json:"assertionsFailed"`
	MissingExtensions []string   `json:"missingExtensions,omitempty"`
}

// ============================================================================
// Restore points (EPIC-BE-09)
// ============================================================================

type RestorePoint struct {
	ID           uuid.UUID  `json:"id"`
	ClusterID    uuid.UUID  `json:"clusterId"`
	Name         string     `json:"name"`
	DisplayName  string     `json:"displayName"`
	Description  string     `json:"description"`
	Mode         string     `json:"mode"`
	Status       string     `json:"status"`
	Tags         []string   `json:"tags"`
	ExternalRef  *string    `json:"externalRef"`
	CreatedBy    string     `json:"createdBy"`
	CreatedAt    time.Time  `json:"createdAt"`
	ExpiresAt    time.Time  `json:"expiresAt"`
	TTLDays      int        `json:"ttlDays"`
	BaseBackupID *uuid.UUID `json:"baseBackupId"`
	// VerificationID is non-nil only for `paranoid` restore points whose
	// companion L2 verification has linked back. The UI surfaces this as
	// a clickable link to the verification run page.
	VerificationID *uuid.UUID `json:"verificationId"`
	LSN            string     `json:"lsn"`
	SizeBytes      int64      `json:"sizeBytes"`
	SchemaHash     string     `json:"schemaHash"`
	TableCount     int        `json:"tableCount"`
}

// ============================================================================
// Findings & drift (EPIC-BE-06)
// ============================================================================

type Finding struct {
	ID             uuid.UUID  `json:"id"`
	ClusterID      uuid.UUID  `json:"clusterId"`
	Code           string     `json:"code"`
	Severity       string     `json:"severity"`
	Title          string     `json:"title"`
	Description    string     `json:"description"`
	Impact         string     `json:"impact"`
	Recommendation string     `json:"recommendation"`
	Status         string     `json:"status"`
	DetectedAt     time.Time  `json:"detectedAt"`
	ResolvedAt     *time.Time `json:"resolvedAt,omitempty"`
	ResolvedBy     *string    `json:"resolvedBy,omitempty"`
}

type DriftEvent struct {
	ID            uuid.UUID      `json:"id"`
	ClusterID     uuid.UUID      `json:"clusterId"`
	AgentID       uuid.UUID      `json:"agentId"`
	AgentHostname string         `json:"agentHostname"`
	Mode          string         `json:"mode"`
	Status        string         `json:"status"`
	DetectedAt    time.Time      `json:"detectedAt"`
	Description   string         `json:"description"`
	ExpectedHash  string         `json:"expectedHash"`
	ActualHash    string         `json:"actualHash"`
	Diff          map[string]any `json:"diff,omitempty"`
	ResolvedAt    *time.Time     `json:"resolvedAt,omitempty"`
}

// ============================================================================
// Compliance & audit (EPIC-BE-10)
// ============================================================================

type AuditEntry struct {
	ID           int64          `json:"id"`
	Timestamp    time.Time      `json:"timestamp"`
	Actor        string         `json:"actor"`
	Action       string         `json:"action"`
	ResourceType string         `json:"resourceType"`
	ResourceID   string         `json:"resourceId"`
	Status       string         `json:"status"`
	Details      map[string]any `json:"details"`
	Hash         string         `json:"hash"`
	PreviousHash string         `json:"previousHash"`
}

type ComplianceWaiver struct {
	Reason    string    `json:"reason"`
	GrantedBy string    `json:"grantedBy"`
	GrantedAt time.Time `json:"grantedAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type ComplianceControl struct {
	ID                string            `json:"id"`
	Framework         string            `json:"framework"`
	Section           string            `json:"section"`
	Title             string            `json:"title"`
	Description       string            `json:"description"`
	Status            string            `json:"status"`
	Evidence          []EvidenceLink    `json:"evidence"`
	EvidenceFreshness string            `json:"evidenceFreshness"`
	EvidenceUpdatedAt *time.Time        `json:"evidenceUpdatedAt"`
	AlsoSatisfies     []string          `json:"alsoSatisfies"`
	Waiver            *ComplianceWaiver `json:"waiver"`
}

type EvidenceLink struct {
	Type        string    `json:"type"`
	RefID       string    `json:"refId"`
	Label       string    `json:"label"`
	CollectedAt time.Time `json:"collectedAt"`
}

type ComplianceGap struct {
	ID                uuid.UUID         `json:"id"`
	ControlID         string            `json:"controlId"`
	Framework         string            `json:"framework"`
	Title             string            `json:"title"`
	Severity          string            `json:"severity"`
	DetectedAt        time.Time         `json:"detectedAt"`
	BlastRadius       string            `json:"blastRadius"`
	RecommendedAction string            `json:"recommendedAction"`
	Waiver            *ComplianceWaiver `json:"waiver"`
	SnoozedUntil      *time.Time        `json:"snoozedUntil"`
}
