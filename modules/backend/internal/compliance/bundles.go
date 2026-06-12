// SPDX-License-Identifier: AGPL-3.0-or-later
package compliance

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BundleFile is one entry in a bundle's manifest contents — the path inside
// the ZIP, its uncompressed size, and the sha256 digest of its bytes.
type BundleFile struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"sizeBytes"`
	SHA256    string `json:"sha256"`
}

// Bundle is the manifest the UI renders. It mirrors the BundleManifest type in
// modules/ui/src/lib/domain (framework, period, contents[], totalSizeBytes,
// manifestHash, shareToken). The ZIP itself is held by the caller and either
// streamed for download or persisted to object storage.
type Bundle struct {
	ID             uuid.UUID    `json:"id"`
	Framework      any          `json:"framework"`
	Period         string       `json:"period"`
	ClusterID      *uuid.UUID   `json:"clusterId"`
	GeneratedAt    time.Time    `json:"generatedAt"`
	Contents       []BundleFile `json:"contents"`
	TotalSizeBytes int64        `json:"totalSizeBytes"`
	ManifestHash   string       `json:"manifestHash"`
	StoragePath    string       `json:"storagePath"`
	ShareToken     *string      `json:"shareToken"`
}

// Generate produces an in-memory ZIP. Production deployments stream this to
// S3 with object lock; the V1 console returns the bytes directly.
//
// NOTE (memory bound): the ZIP is buffered in memory because the function
// signature returns []byte and the HTTP handler writes it in one shot.
// The dominant input — the audit log — is now period-scoped (see
// buildAuditLog), so the buffer is bounded by a single reporting window
// rather than the whole table. A future revision that needs unbounded
// exports should change this signature to accept an io.Writer (or
// *zip.Writer) and stream entries as they are produced; both audit-log
// and attestation builders already iterate row-by-row and could write
// incrementally without materialising the full slice.
func Generate(ctx context.Context, pool *pgxpool.Pool, framework *string, clusterID *uuid.UUID, period string, generatedBy uuid.UUID) (*Bundle, []byte, error) {
	buf := &bytes.Buffer{}
	zw := zip.NewWriter(buf)
	files := []BundleFile{}

	add := func(path string, body []byte) error {
		w, err := zw.Create(path)
		if err != nil {
			return err
		}
		if _, err := w.Write(body); err != nil {
			return err
		}
		sum := sha256.Sum256(body)
		files = append(files, BundleFile{
			Path:      path,
			SizeBytes: int64(len(body)),
			SHA256:    hex.EncodeToString(sum[:]),
		})
		return nil
	}

	auditLog, err := buildAuditLog(ctx, pool, period)
	if err != nil {
		return nil, nil, err
	}
	if err := add("audit-log.jsonl", auditLog); err != nil {
		return nil, nil, err
	}
	atts, err := buildAttestations(ctx, pool, clusterID)
	if err != nil {
		return nil, nil, err
	}
	if err := add("attestations.json", atts); err != nil {
		return nil, nil, err
	}
	rbacCSV, err := buildRBACInventory(ctx, pool)
	if err != nil {
		return nil, nil, err
	}
	if err := add("rbac-inventory.csv", rbacCSV); err != nil {
		return nil, nil, err
	}
	controls, err := buildControlsSnapshot(ctx, pool, framework)
	if err != nil {
		return nil, nil, err
	}
	if err := add("controls.json", controls); err != nil {
		return nil, nil, err
	}

	// `framework` is a pointer so JSON-marshals to `null` when nil, which the
	// UI renders as the "all" tab. Forwarding the pointer keeps that
	// semantics intact.
	var totalSize int64
	for _, f := range files {
		totalSize += f.SizeBytes
	}
	manifestBody := map[string]any{
		"framework":      framework,
		"period":         period,
		"clusterId":      clusterID,
		"generatedAt":    time.Now().UTC(),
		"contents":       files,
		"totalSizeBytes": totalSize,
	}
	canonical, _ := json.Marshal(manifestBody)
	manifestHash := sha256.Sum256(canonical)
	manifestHex := hex.EncodeToString(manifestHash[:])
	manifestBody["manifestHash"] = manifestHex
	pretty, _ := json.MarshalIndent(manifestBody, "", "  ")
	mw, err := zw.Create("manifest.json")
	if err != nil {
		return nil, nil, err
	}
	if _, err := mw.Write(pretty); err != nil {
		return nil, nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, nil, err
	}

	id := uuid.New()
	const ins = `
		INSERT INTO compliance_bundles (id, framework_id, cluster_id, period, generated_by, manifest, storage_path)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`
	storagePath := fmt.Sprintf("memory://%s.zip", id)
	if _, err := pool.Exec(ctx, ins, id, framework, clusterID, period, generatedBy, manifestBody, storagePath); err != nil {
		return nil, nil, err
	}
	frameworkOut := any(nil)
	if framework != nil {
		frameworkOut = *framework
	} else {
		frameworkOut = "all"
	}
	return &Bundle{
		ID:             id,
		Framework:      frameworkOut,
		Period:         period,
		ClusterID:      clusterID,
		GeneratedAt:    time.Now().UTC(),
		Contents:       files,
		TotalSizeBytes: totalSize,
		ManifestHash:   manifestHex,
		StoragePath:    storagePath,
	}, buf.Bytes(), nil
}

func buildAuditLog(ctx context.Context, pool *pgxpool.Pool, period string) ([]byte, error) {
	// Scope the audit log to the bundle's reporting period instead of
	// dumping the entire table. An empty/"all"/unrecognised period falls
	// back to the full table (the [from,to) window is left open-ended) so
	// callers that don't pass a window still get a complete export.
	from, to, scoped := periodWindow(period, time.Now().UTC())
	q := `SELECT id, timestamp, actor, action, resource_type, resource_id, status, details FROM audit_log`
	args := []any{}
	if scoped {
		q += ` WHERE timestamp >= $1 AND timestamp < $2`
		args = append(args, from, to)
	}
	q += ` ORDER BY id`
	rows, err := pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	buf := &bytes.Buffer{}
	for rows.Next() {
		var (
			id      int64
			ts      time.Time
			actor   *string
			action  string
			resType string
			resID   *uuid.UUID
			status  string
			details []byte
		)
		if err := rows.Scan(&id, &ts, &actor, &action, &resType, &resID, &status, &details); err != nil {
			return nil, err
		}
		entry := map[string]any{
			"id": id, "timestamp": ts, "actor": actor, "action": action,
			"resourceType": resType, "resourceId": resID, "status": status,
			"details": json.RawMessage(details),
		}
		body, _ := json.Marshal(entry)
		body = append(body, '\n')
		buf.Write(body)
	}
	return buf.Bytes(), nil
}

func buildAttestations(ctx context.Context, pool *pgxpool.Pool, clusterID *uuid.UUID) ([]byte, error) {
	q := `SELECT id, verification_id, cluster_id, backup_id, level, rto_seconds, signed_at, canonical_json
	      FROM attestations`
	args := []any{}
	if clusterID != nil {
		q += " WHERE cluster_id = $1"
		args = append(args, *clusterID)
	}
	q += " ORDER BY signed_at"
	rows, err := pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var (
			id, vid, cid, bid uuid.UUID
			level             string
			rto               int
			signedAt          time.Time
			canonical         string
		)
		if err := rows.Scan(&id, &vid, &cid, &bid, &level, &rto, &signedAt, &canonical); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{
			"id": id, "verificationId": vid, "clusterId": cid, "backupId": bid,
			"level": level, "rtoSeconds": rto, "signedAt": signedAt, "canonical": canonical,
		})
	}
	return json.MarshalIndent(out, "", "  ")
}

func buildRBACInventory(ctx context.Context, pool *pgxpool.Pool) ([]byte, error) {
	buf := &bytes.Buffer{}
	cw := csv.NewWriter(buf)
	if err := cw.Write([]string{"user_email", "role", "cluster_id", "granted_at"}); err != nil {
		return nil, err
	}
	rows, err := pool.Query(ctx, `
		SELECT u.email, r.name, COALESCE(ur.cluster_id::text, ''), ur.granted_at
		FROM user_roles ur
		JOIN users u ON u.id = ur.user_id
		JOIN roles r ON r.id = ur.role_id
		ORDER BY u.email, r.name
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var email, role, cluster string
		var granted time.Time
		if err := rows.Scan(&email, &role, &cluster, &granted); err != nil {
			return nil, err
		}
		// encoding/csv handles quoting/escaping of commas, quotes and
		// newlines; csvSafe additionally neutralises spreadsheet formula
		// injection (leading = + - @, and tab/CR variants) so an attacker
		// who controls an email or role name can't smuggle a formula into
		// an auditor's Excel/Sheets import.
		if err := cw.Write([]string{
			csvSafe(email), csvSafe(role), csvSafe(cluster), granted.Format(time.RFC3339),
		}); err != nil {
			return nil, err
		}
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// csvSafe prefixes a field with a single quote when it begins with a
// character that a spreadsheet would interpret as the start of a formula.
// Per OWASP CSV-injection guidance the dangerous leads are = + - @ as well
// as the control characters tab (0x09) and CR (0x0d).
func csvSafe(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}

// periodWindow maps a bundle period label to a [from, to) UTC time window.
// Bundle periods are quarter labels (Q1..Q4) or "Annual"; they carry no
// explicit year, so we anchor to the most recent occurrence relative to
// `now` (current year, or the prior year when the quarter has not started
// yet). Unknown/empty/"all" labels return scoped=false (full table).
func periodWindow(period string, now time.Time) (from, to time.Time, scoped bool) {
	year := now.Year()
	mk := func(startMonth time.Month, months int) (time.Time, time.Time) {
		start := time.Date(year, startMonth, 1, 0, 0, 0, 0, time.UTC)
		// If this period hasn't started yet this year, use last year's.
		if start.After(now) {
			start = start.AddDate(-1, 0, 0)
		}
		return start, start.AddDate(0, months, 0)
	}
	switch strings.ToLower(strings.TrimSpace(period)) {
	case "q1":
		f, t := mk(time.January, 3)
		return f, t, true
	case "q2":
		f, t := mk(time.April, 3)
		return f, t, true
	case "q3":
		f, t := mk(time.July, 3)
		return f, t, true
	case "q4":
		f, t := mk(time.October, 3)
		return f, t, true
	case "annual":
		f, t := mk(time.January, 12)
		return f, t, true
	default:
		return time.Time{}, time.Time{}, false
	}
}

func buildControlsSnapshot(ctx context.Context, pool *pgxpool.Pool, framework *string) ([]byte, error) {
	q := `SELECT id, framework_id, section, title, COALESCE(description, '') FROM compliance_controls`
	args := []any{}
	if framework != nil {
		q += " WHERE framework_id = $1"
		args = append(args, *framework)
	}
	rows, err := pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, fid, section, title, desc string
		if err := rows.Scan(&id, &fid, &section, &title, &desc); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{
			"id": id, "framework": fid, "section": section, "title": title, "description": desc,
		})
	}
	return json.MarshalIndent(out, "", "  ")
}
