// SPDX-License-Identifier: AGPL-3.0-or-later
package configadvisor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/domain"
)

// Store wraps cluster_configurations and the snapshot/finding tables.
type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

var ErrNotFound = errors.New("not found")

// IngestSnapshot persists a ConfigSnapshot streamed by an agent. The
// agent computes its own canonical hash and sends it with the snapshot,
// so the console stores that hash verbatim — guarantees both sides agree
// on what "the same configuration" means.
//
// walgFile is the agent's already-redacted on-disk walg.json content
// (secret values replaced by sha256 digests). It's persisted in
// config_snapshots.walg_file for the configuration page and used by
// DetectWalgOOBEdit to compare against the dispatcher's expected hash.
func (s *Store) IngestSnapshot(ctx context.Context, agentID, clusterID uuid.UUID, walgEnv, settings map[string]any, walgFile, walgVersion, snapshotHash string) error {
	walg, _ := json.Marshal(walgEnv)
	pg, _ := json.Marshal(settings)
	const q = `
		INSERT INTO config_snapshots (agent_id, cluster_id, walg_env, walg_file, postgres_settings, walg_version, snapshot_hash)
		VALUES ($1, $2, $3, NULLIF($4, ''), $5, $6, $7)
	`
	_, err := s.pool.Exec(ctx, q, agentID, clusterID, walg, walgFile, pg, walgVersion, snapshotHash)
	return err
}

// EnsureActiveBaseline creates a cluster_configurations row with
// active=true if none exists for the cluster. Returns true when a new
// baseline was adopted. The drift detector relies on a baseline row to
// compare snapshots against; auto-adopting on first sight bootstraps
// the pipeline without requiring an explicit operator action. The
// snapshot's walg_env / postgres_settings are stored as the baseline's
// walg_config / postgres_config so subsequent drifts can be diffed
// against them.
func (s *Store) EnsureActiveBaseline(ctx context.Context, clusterID uuid.UUID, configHash string, walgEnv, pgSettings map[string]any) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var exists bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM cluster_configurations WHERE cluster_id = $1 AND active = true)`,
		clusterID,
	).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	walgJSON, _ := json.Marshal(walgEnv)
	pgJSON, _ := json.Marshal(pgSettings)
	const ins = `
		INSERT INTO cluster_configurations
			(cluster_id, profile_id, walg_config, postgres_config, schedule_config,
			 retention_config, drift_mode, config_hash, version, active, applied_by, notes)
		VALUES ($1, NULL, $3::jsonb, $4::jsonb, '{}'::jsonb, '{}'::jsonb,
		        'report-only'::drift_mode_kind, $2, 1, true, NULL,
		        'auto-adopted from first agent snapshot')
	`
	if _, err := tx.Exec(ctx, ins, clusterID, configHash, walgJSON, pgJSON); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// WalgOOBFindingCode is the config_findings.code value used when the
// agent's redacted walg.json hash diverges from what the console
// dispatched. Surfaces in the UI configuration page; the message
// states that the next policy push will overwrite the operator's
// edits. We keep it as a single open finding per cluster (the
// UNIQUE(cluster_id, code) index in 0007 enforces this), and clear it
// implicitly once a snapshot matches again.
const WalgOOBFindingCode = "walg_file_out_of_band_edit"

// walgOOBSeverity is the finding_severity_kind for the out-of-band edit
// finding. It MUST be one of the domain's allowed values
// ('critical','important','suggestion','info' — migration 0001); a value
// outside that set makes every insert fail the domain CHECK, silently
// disabling the control. TestWalgOOBSeverityValid guards this.
const walgOOBSeverity = "important"

// DetectWalgOOBEdit compares the agent-reported walg.json content
// (redacted, hashed) against the dispatcher's last expected hash for a
// console-managed cluster. On mismatch it upserts an open finding; on
// match it resolves any open one so the UI clears as soon as the next
// policy push reconverges the two sides.
//
// The returned bool reports whether the host's walg.json matches what the
// console last dispatched — i.e. the host is running console-intended
// state. The snapshot handler uses it to rebaseline instead of flagging
// the console's own policy push as drift. Always false for
// operator-managed clusters or when there's nothing to compare.
//
// Operator-managed clusters skip the comparison entirely — drift is
// the operator's problem and the existing CompareToActive flow already
// covers it.
func (s *Store) DetectWalgOOBEdit(ctx context.Context, clusterID uuid.UUID, walgFile string) (bool, error) {
	if walgFile == "" {
		// Nothing to compare against; bail without touching findings.
		return false, nil
	}
	var managedBy string
	var expectedHash *string
	if err := s.pool.QueryRow(ctx,
		`SELECT walg_managed_by, last_walg_dispatch_hash FROM clusters WHERE id = $1`,
		clusterID,
	).Scan(&managedBy, &expectedHash); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if managedBy != "console" || expectedHash == nil || *expectedHash == "" {
		return false, nil
	}
	sum := sha256.Sum256([]byte(walgFile))
	actualHash := hex.EncodeToString(sum[:])
	if actualHash == *expectedHash {
		// State matches: clear any open OOB finding. Best-effort —
		// resolve-if-present, ignore if there's nothing to resolve.
		_, err := s.pool.Exec(ctx,
			`UPDATE config_findings
			    SET status      = 'resolved',
			        resolved_at = now(),
			        resolution_note = 'walg.json content reconverged with console-managed state'
			  WHERE cluster_id = $1 AND code = $2 AND status = 'open'`,
			clusterID, WalgOOBFindingCode,
		)
		return true, err
	}
	// Mismatch: open or refresh the finding. UNIQUE(cluster_id, code)
	// gives us idempotent ON CONFLICT — repeated snapshots that show
	// the same drift just bump detected_at instead of stacking rows.
	const ins = `
		INSERT INTO config_findings
		    (cluster_id, code, severity, title, description, impact, recommendation, status)
		VALUES ($1, $2, $3::finding_severity_kind,
		        'walg.json edited out of band',
		        'The on-disk /etc/pgbelaycrew/walg.json content differs from what the console last dispatched for this cluster. Console-managed clusters overwrite walg.json on every policy push, so any manual change made between pushes will be lost.',
		        'Edits made on the host are not authoritative and will be reverted at the next policy.apply. If those edits express intent, they need to be re-expressed through the console (storage backend, credentials, encryption settings, or policy).',
		        'Re-apply the change through the console UI, or switch the cluster to operator-managed mode if the host needs to own walg.json.',
		        'open'::finding_status_kind)
		ON CONFLICT (cluster_id, code) DO UPDATE
		    SET status      = 'open'::finding_status_kind,
		        detected_at = now(),
		        resolved_at = NULL,
		        resolved_by = NULL,
		        resolution_note = NULL
	`
	_, err := s.pool.Exec(ctx, ins, clusterID, WalgOOBFindingCode, walgOOBSeverity)
	return false, err
}

// Rebaseline replaces the active configuration's hash + config payloads
// with the given snapshot and resolves every pending drift event for the
// cluster. Called when the host is verifiably running console-dispatched
// state (walg.json matches last_walg_dispatch_hash): the console's own
// policy push must move the baseline, not show up as drift forever.
// Returns true when the baseline actually changed.
func (s *Store) Rebaseline(ctx context.Context, clusterID uuid.UUID, configHash string, walgEnv, pgSettings map[string]any) (bool, error) {
	walgJSON, _ := json.Marshal(walgEnv)
	pgJSON, _ := json.Marshal(pgSettings)
	tag, err := s.pool.Exec(ctx, `
		UPDATE cluster_configurations
		   SET config_hash = $2, walg_config = $3::jsonb, postgres_config = $4::jsonb
		 WHERE cluster_id = $1 AND active = true AND config_hash <> $2`,
		clusterID, configHash, walgJSON, pgJSON)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	_, err = s.pool.Exec(ctx, `
		UPDATE config_drift_events
		   SET status = 'resolved', resolution = 'adopt', resolved_at = now()
		 WHERE cluster_id = $1 AND status = 'pending'`, clusterID)
	return true, err
}

// UpdateActiveBaselineHash bumps the active configuration's config_hash
// (used by the "adopt" drift resolution to accept the actual state as
// the new baseline).
func (s *Store) UpdateActiveBaselineHash(ctx context.Context, clusterID uuid.UUID, configHash string) error {
	const q = `
		UPDATE cluster_configurations SET config_hash = $2
		WHERE cluster_id = $1 AND active = true
	`
	_, err := s.pool.Exec(ctx, q, clusterID, configHash)
	return err
}

// CompareToActive returns whether the snapshot diverges from the active
// configuration; if so, upserts a drift event keyed by (cluster_id,
// actual_hash). The diff between the baseline's walg_config /
// postgres_config and the new snapshot's walg_env / pg_settings is
// computed and stored so the UI can render what actually changed. The
// upsert lets the agent's per-minute snapshot loop refresh detected_at
// without flooding the table with duplicates of the same drift.
func (s *Store) CompareToActive(ctx context.Context, clusterID, agentID uuid.UUID, snapshotHash string, walgEnv, pgSettings map[string]any) (bool, error) {
	const q = `
		SELECT config_hash, drift_mode, walg_config::text, postgres_config::text
		FROM cluster_configurations WHERE cluster_id = $1 AND active = true
	`
	var expected, mode, baselineWalg, baselinePG string
	if err := s.pool.QueryRow(ctx, q, clusterID).Scan(&expected, &mode, &baselineWalg, &baselinePG); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if expected == snapshotHash {
		return false, nil
	}

	var baselineWalgMap, baselinePGMap map[string]any
	_ = json.Unmarshal([]byte(baselineWalg), &baselineWalgMap)
	_ = json.Unmarshal([]byte(baselinePG), &baselinePGMap)
	walgDiff := diffMaps(baselineWalgMap, walgEnv)
	pgDiff := diffMaps(baselinePGMap, pgSettings)
	diff := map[string]any{
		"walg_env":          walgDiff,
		"postgres_settings": pgDiff,
	}
	// The hash covers fields the diff doesn't (notably the wal-g binary
	// version). When the maps are identical, say so explicitly — an empty
	// diff next to a "drift detected" banner reads as a false positive.
	if diffEmpty(walgDiff) && diffEmpty(pgDiff) {
		diff["note"] = "configuration values are identical; the hash difference comes from a non-diffable field (e.g. the wal-g binary version changed on the host)"
	}
	diffJSON, _ := json.Marshal(diff)

	// Upsert keyed by the partial unique index on (cluster_id, actual_hash)
	// WHERE status='pending'. While a drift is unresolved, every fresh
	// snapshot just bumps detected_at + agent_id + diff on the existing
	// row instead of inserting a copy.
	const ins = `
		INSERT INTO config_drift_events (cluster_id, agent_id, expected_hash, actual_hash, diff, mode)
		VALUES ($1, $2, $3, $4, $5::jsonb, $6::drift_mode_kind)
		ON CONFLICT (cluster_id, actual_hash) WHERE status = 'pending'
		DO UPDATE SET detected_at = now(), agent_id = EXCLUDED.agent_id,
		              expected_hash = EXCLUDED.expected_hash,
		              diff = EXCLUDED.diff, mode = EXCLUDED.mode
	`
	if _, err := s.pool.Exec(ctx, ins, clusterID, agentID, expected, snapshotHash, diffJSON, mode); err != nil {
		return true, err
	}
	return true, nil
}

// diffEmpty reports whether a diffMaps result carries no changes.
func diffEmpty(d map[string]any) bool {
	for _, section := range d {
		if m, ok := section.(map[string]any); ok && len(m) > 0 {
			return false
		}
	}
	return true
}

// diffMaps returns a {"added", "removed", "changed"} summary of the
// keys that moved between two flat string-valued maps. Values that
// aren't strings are stringified so the UI can render them uniformly.
func diffMaps(baseline, actual map[string]any) map[string]any {
	added := map[string]any{}
	removed := map[string]any{}
	changed := map[string]any{}
	for k, av := range actual {
		bv, ok := baseline[k]
		if !ok {
			added[k] = av
			continue
		}
		if !valueEqual(bv, av) {
			changed[k] = map[string]any{"from": bv, "to": av}
		}
	}
	for k, bv := range baseline {
		if _, ok := actual[k]; !ok {
			removed[k] = bv
		}
	}
	return map[string]any{"added": added, "removed": removed, "changed": changed}
}

func valueEqual(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return toString(a) == toString(b)
}

func toString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	out, _ := json.Marshal(v)
	return string(out)
}

// EffectiveConfig is the latest config snapshot the agent reported for a
// cluster — i.e. the actual wal-g env + relevant postgresql.conf settings
// running in production. Backs the "WAL-G configuration" panel on the UI
// configuration page so it stops synthesizing values from the policy.
type EffectiveConfig struct {
	WalgEnv          map[string]string `json:"walgEnv"`
	PostgresSettings map[string]string `json:"postgresSettings"`
	WalgVersion      string            `json:"walgVersion"`
	SnapshotHash     string            `json:"snapshotHash"`
	CapturedAt       time.Time         `json:"capturedAt"`
	AgentHostname    string            `json:"agentHostname"`
}

// LatestSnapshot returns the most recent config_snapshots row for a cluster
// projected as an EffectiveConfig. Returns ErrNotFound when no agent has
// reported yet (first enrollment + audit hasn't completed).
func (s *Store) LatestSnapshot(ctx context.Context, clusterID uuid.UUID) (*EffectiveConfig, error) {
	const q = `
		SELECT cs.walg_env, cs.postgres_settings, cs.walg_version,
		       cs.snapshot_hash, cs.captured_at, COALESCE(a.hostname, '')
		  FROM config_snapshots cs
		  LEFT JOIN agents a ON a.id = cs.agent_id
		 WHERE cs.cluster_id = $1
		 ORDER BY cs.captured_at DESC
		 LIMIT 1`
	var (
		walg, pg    []byte
		walgVersion string
		hash        string
		capturedAt  time.Time
		hostname    string
	)
	if err := s.pool.QueryRow(ctx, q, clusterID).Scan(&walg, &pg, &walgVersion, &hash, &capturedAt, &hostname); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &EffectiveConfig{
		WalgEnv:          flatStringMap(walg),
		PostgresSettings: flatStringMap(pg),
		WalgVersion:      walgVersion,
		SnapshotHash:     hash,
		CapturedAt:       capturedAt,
		AgentHostname:    hostname,
	}, nil
}

// AttachPGSettings updates the cluster's most recent config_snapshots row
// with a postgres_settings payload. Used when the EffectiveConfig handler
// falls back to a live pg_settings pull (because the agent's snapshot
// pipeline doesn't yet ship them) so the next read skips the round-trip.
// No-op when the cluster has no snapshot rows.
// SnapshotSummary is one row of a cluster's configuration history.
type SnapshotSummary struct {
	ID           uuid.UUID `json:"id"`
	CapturedAt   time.Time `json:"capturedAt"`
	WalgVersion  string    `json:"walgVersion"`
	SnapshotHash string    `json:"snapshotHash"`
	WalgFile     string    `json:"walgFile"`
}

// SnapshotHistory returns recent configuration snapshots for a cluster,
// newest first. Backs GET /clusters/{id}/configuration/history, which used
// to return a hardcoded empty list even though config_snapshots is the
// real, agent-populated version history.
func (s *Store) SnapshotHistory(ctx context.Context, clusterID uuid.UUID, limit int) ([]SnapshotSummary, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	const q = `
		SELECT id, captured_at, COALESCE(walg_version, ''), snapshot_hash, COALESCE(walg_file, '')
		  FROM config_snapshots
		 WHERE cluster_id = $1
		 ORDER BY captured_at DESC
		 LIMIT $2`
	rows, err := s.pool.Query(ctx, q, clusterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SnapshotSummary{}
	for rows.Next() {
		var r SnapshotSummary
		if err := rows.Scan(&r.ID, &r.CapturedAt, &r.WalgVersion, &r.SnapshotHash, &r.WalgFile); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) AttachPGSettings(ctx context.Context, clusterID uuid.UUID, settings map[string]string) error {
	if len(settings) == 0 {
		return nil
	}
	body, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	const q = `
		UPDATE config_snapshots
		   SET postgres_settings = $2
		 WHERE id = (
		     SELECT id FROM config_snapshots
		      WHERE cluster_id = $1
		      ORDER BY captured_at DESC LIMIT 1
		 )`
	_, err = s.pool.Exec(ctx, q, clusterID, body)
	return err
}

// flatStringMap unmarshals a JSONB blob and coerces every value to its
// string representation so the API contract is uniform regardless of how
// the agent encoded a given setting (booleans, numbers, etc.).
func flatStringMap(b []byte) map[string]string {
	out := map[string]string{}
	if len(b) == 0 {
		return out
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return out
	}
	for k, v := range raw {
		switch t := v.(type) {
		case nil:
			out[k] = ""
		case string:
			out[k] = t
		default:
			buf, _ := json.Marshal(t)
			out[k] = string(buf)
		}
	}
	return out
}

// GetActive returns the active config row.
func (s *Store) GetActive(ctx context.Context, clusterID uuid.UUID) (map[string]any, error) {
	const q = `
		SELECT id, profile_id, walg_config, postgres_config, schedule_config, retention_config,
		       drift_mode, config_hash, version, applied_at, applied_by, COALESCE(notes, '')
		FROM cluster_configurations WHERE cluster_id = $1 AND active = true
	`
	out := map[string]any{}
	var (
		id                            uuid.UUID
		profileID                     *uuid.UUID
		walg, pg, schedule, retention []byte
		driftMode, hash, notes        string
		version                       int
		appliedAt                     time.Time
		appliedBy                     uuid.UUID
	)
	if err := s.pool.QueryRow(ctx, q, clusterID).Scan(
		&id, &profileID, &walg, &pg, &schedule, &retention,
		&driftMode, &hash, &version, &appliedAt, &appliedBy, &notes,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	out["id"] = id
	out["clusterId"] = clusterID
	out["profileId"] = profileID
	out["walgConfig"] = jsonToMap(walg)
	out["postgresConfig"] = jsonToMap(pg)
	out["scheduleConfig"] = jsonToMap(schedule)
	out["retentionConfig"] = jsonToMap(retention)
	out["driftMode"] = driftMode
	out["configHash"] = hash
	out["version"] = version
	out["appliedAt"] = appliedAt
	out["appliedBy"] = appliedBy
	out["notes"] = notes
	return out, nil
}

// ListFindings returns findings filtered by severity/status.
func (s *Store) ListFindings(ctx context.Context, clusterID uuid.UUID, severity, status string) ([]domain.Finding, error) {
	q := `SELECT id, cluster_id, code, severity, title, description, impact, recommendation, status, detected_at, resolved_at, (SELECT email FROM users WHERE id = resolved_by) FROM config_findings WHERE cluster_id = $1`
	args := []any{clusterID}
	if severity != "" {
		args = append(args, severity)
		q += " AND severity = $2"
	}
	if status != "" {
		args = append(args, status)
		q += " AND status = $" + paramIndex(len(args))
	}
	q += " ORDER BY detected_at DESC"
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Finding{}
	for rows.Next() {
		f := domain.Finding{}
		if err := rows.Scan(
			&f.ID, &f.ClusterID, &f.Code, &f.Severity, &f.Title,
			&f.Description, &f.Impact, &f.Recommendation, &f.Status,
			&f.DetectedAt, &f.ResolvedAt, &f.ResolvedBy,
		); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}

// UpdateFinding sets the status and resolution note (manual ack).
func (s *Store) UpdateFinding(ctx context.Context, clusterID, fID uuid.UUID, status, note string, by uuid.UUID) (*domain.Finding, error) {
	const q = `
		UPDATE config_findings SET status = $3::finding_status_kind, resolved_at = CASE WHEN $3 IN ('resolved','ignored') THEN now() ELSE NULL END,
		       resolved_by = $4, resolution_note = NULLIF($5, '')
		WHERE id = $2 AND cluster_id = $1
		RETURNING id
	`
	var id uuid.UUID
	if err := s.pool.QueryRow(ctx, q, clusterID, fID, status, by, note).Scan(&id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	out, err := s.ListFindings(ctx, clusterID, "", "")
	if err != nil {
		return nil, err
	}
	for _, f := range out {
		if f.ID == fID {
			return &f, nil
		}
	}
	return nil, ErrNotFound
}

// ListDrift returns drift events for the cluster, newest first. Joins
// agents to surface the hostname so the UI can name the host that
// reported the drift without an extra round-trip.
func (s *Store) ListDrift(ctx context.Context, clusterID uuid.UUID) ([]domain.DriftEvent, error) {
	const q = `
		SELECT d.id, d.cluster_id, d.agent_id, COALESCE(a.hostname, ''),
		       d.mode, d.status, d.detected_at,
		       d.expected_hash, d.actual_hash,
		       COALESCE(d.diff::text, '{}'),
		       d.resolved_at
		  FROM config_drift_events d
		  LEFT JOIN agents a ON a.id = d.agent_id
		 WHERE d.cluster_id = $1
		 ORDER BY d.detected_at DESC
	`
	rows, err := s.pool.Query(ctx, q, clusterID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.DriftEvent{}
	for rows.Next() {
		var d domain.DriftEvent
		var diff string
		if err := rows.Scan(
			&d.ID, &d.ClusterID, &d.AgentID, &d.AgentHostname,
			&d.Mode, &d.Status, &d.DetectedAt,
			&d.ExpectedHash, &d.ActualHash, &diff, &d.ResolvedAt,
		); err != nil {
			return nil, err
		}
		d.Description = ""
		_ = json.Unmarshal([]byte(diff), &d.Diff)
		out = append(out, d)
	}
	return out, nil
}

// ResolveDrift transitions a drift event to resolved with the chosen action
// (`adopt` or `enforce`). Adopting also moves the active baseline to the
// drifted state (hash + latest snapshot's configs) — without that the next
// agent snapshot re-opened an identical pending drift immediately, so an
// "adopted" drift never actually went away.
func (s *Store) ResolveDrift(ctx context.Context, clusterID, did uuid.UUID, action string, by uuid.UUID) (*domain.DriftEvent, error) {
	const q = `
		UPDATE config_drift_events SET status = 'resolved', resolution = $3, resolved_at = now(), resolved_by = $4
		WHERE id = $2 AND cluster_id = $1 RETURNING id, actual_hash
	`
	var id uuid.UUID
	var actualHash string
	if err := s.pool.QueryRow(ctx, q, clusterID, did, action, by).Scan(&id, &actualHash); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if action == "adopt" {
		latest, lerr := s.LatestSnapshot(ctx, clusterID)
		if lerr == nil {
			walgJSON, _ := json.Marshal(latest.WalgEnv)
			pgJSON, _ := json.Marshal(latest.PostgresSettings)
			if _, uerr := s.pool.Exec(ctx, `
				UPDATE cluster_configurations
				   SET config_hash = $2, walg_config = $3::jsonb, postgres_config = $4::jsonb
				 WHERE cluster_id = $1 AND active = true`,
				clusterID, actualHash, walgJSON, pgJSON); uerr != nil {
				return nil, uerr
			}
		}
	}
	all, err := s.ListDrift(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	for _, d := range all {
		if d.ID == did {
			return &d, nil
		}
	}
	return nil, ErrNotFound
}

func jsonToMap(b []byte) map[string]any {
	m := map[string]any{}
	if len(b) == 0 {
		return m
	}
	_ = json.Unmarshal(b, &m)
	return m
}

func paramIndex(i int) string { return strconv.Itoa(i) }
