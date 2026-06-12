// SPDX-License-Identifier: AGPL-3.0-or-later
package verifications

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/domain"
)

// AssertionStore wraps verification_assertions and scenarios.
type AssertionStore struct{ pool *pgxpool.Pool }

func NewAssertionStore(pool *pgxpool.Pool) *AssertionStore {
	return &AssertionStore{pool: pool}
}

// ListAssertions returns assertions for a cluster.
func (s *AssertionStore) ListAssertions(ctx context.Context, clusterID uuid.UUID) ([]domain.VerificationAssertion, error) {
	const q = `
		SELECT id, name, sql, expected, severity, levels FROM verification_assertions
		WHERE cluster_id = $1 ORDER BY name
	`
	rows, err := s.pool.Query(ctx, q, clusterID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.VerificationAssertion{}
	for rows.Next() {
		a := domain.VerificationAssertion{}
		var expected, levels []byte
		if err := rows.Scan(&a.ID, &a.Name, &a.SQL, &expected, &a.Severity, &levels); err != nil {
			return nil, err
		}
		var exp any
		_ = json.Unmarshal(expected, &exp)
		if b, _ := json.Marshal(exp); b != nil {
			a.Expected = string(b)
		}
		_ = json.Unmarshal(levels, &a.Levels)
		out = append(out, a)
	}
	return out, nil
}

// CreateAssertion adds a new assertion.
func (s *AssertionStore) CreateAssertion(ctx context.Context, clusterID uuid.UUID, in domain.VerificationAssertion) (*domain.VerificationAssertion, error) {
	id := uuid.New()
	expected := []byte(in.Expected)
	if expected == nil || string(expected) == "" {
		expected = []byte("null")
	}
	var levels []byte
	if len(in.Levels) > 0 {
		levels, _ = json.Marshal(in.Levels)
	} else {
		levels = []byte(`["L3","L4"]`)
	}
	const q = `
		INSERT INTO verification_assertions (id, cluster_id, name, sql, expected, severity, levels)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`
	if _, err := s.pool.Exec(ctx, q, id, clusterID, in.Name, in.SQL, expected, in.Severity, levels); err != nil {
		return nil, err
	}
	in.ID = id
	return &in, nil
}

// UpdateAssertion updates an existing assertion in place. Returns
// ErrNotFound when no row matches (cluster_id, id) — the PATCH handler
// maps that to 404 instead of silently creating a duplicate.
func (s *AssertionStore) UpdateAssertion(ctx context.Context, clusterID, aid uuid.UUID, in domain.VerificationAssertion) (*domain.VerificationAssertion, error) {
	expected := []byte(in.Expected)
	if expected == nil || string(expected) == "" {
		expected = []byte("null")
	}
	var levels []byte
	if len(in.Levels) > 0 {
		levels, _ = json.Marshal(in.Levels)
	} else {
		levels = []byte(`["L3","L4"]`)
	}
	const q = `
		UPDATE verification_assertions
		SET name = $3, sql = $4, expected = $5, severity = $6, levels = $7
		WHERE id = $2 AND cluster_id = $1
	`
	tag, err := s.pool.Exec(ctx, q, clusterID, aid, in.Name, in.SQL, expected, in.Severity, levels)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	in.ID = aid
	return &in, nil
}

// DeleteAssertion removes an assertion.
func (s *AssertionStore) DeleteAssertion(ctx context.Context, clusterID, aid uuid.UUID) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM verification_assertions WHERE id = $2 AND cluster_id = $1`, clusterID, aid)
	return err
}

// GetScenarios returns the scenarios row, projecting `updated_at` and the
// updater's email into the JSON shape the UI expects (updatedAt / updatedBy).
func (s *AssertionStore) GetScenarios(ctx context.Context, clusterID uuid.UUID) (map[string]any, error) {
	const q = `
		SELECT vs.config, vs.version, vs.updated_at, COALESCE(u.email, '')
		FROM verification_scenarios vs
		LEFT JOIN users u ON u.id = vs.updated_by
		WHERE vs.cluster_id = $1`
	var (
		config    []byte
		version   int
		updatedAt time.Time
		updatedBy string
	)
	if err := s.pool.QueryRow(ctx, q, clusterID).Scan(&config, &version, &updatedAt, &updatedBy); err != nil {
		// Only ErrNoRows means "this cluster has no scenarios row yet", which
		// is the documented "use defaults" state. Any other error (transient
		// DB failure, decode error) must be surfaced — silently reverting an
		// operator's saved verification schedule to seed defaults on a blip
		// would hide real failures and could trigger unexpected jobs (G11).
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		out := defaultScenarios()
		out["updatedAt"] = time.Now().UTC().Format(time.RFC3339)
		out["updatedBy"] = ""
		return out, nil
	}
	out := map[string]any{}
	_ = json.Unmarshal(config, &out)
	ensureAssertions(out)
	out["version"] = version
	out["updatedAt"] = updatedAt.UTC().Format(time.RFC3339)
	out["updatedBy"] = updatedBy
	return out, nil
}

// PutScenarios bumps the version and stores the new config.
func (s *AssertionStore) PutScenarios(ctx context.Context, clusterID uuid.UUID, config map[string]any, by uuid.UUID) (map[string]any, error) {
	body, _ := json.Marshal(config)
	const q = `
		INSERT INTO verification_scenarios (cluster_id, config, version, updated_by)
		VALUES ($1, $2, 1, $3)
		ON CONFLICT (cluster_id) DO UPDATE SET
			config = EXCLUDED.config,
			version = verification_scenarios.version + 1,
			updated_at = now(),
			updated_by = EXCLUDED.updated_by
	`
	if _, err := s.pool.Exec(ctx, q, clusterID, body, by); err != nil {
		return nil, err
	}
	return s.GetScenarios(ctx, clusterID)
}

// defaultScenarios is the seed shape returned when no row exists in
// verification_scenarios. Every field the UI's `VerificationScenario` type
// declares MUST be present; missing keys cause silent template renders to
// break (e.g. `previewScenario.assertions.length` on an undefined array).
func defaultScenarios() map[string]any {
	level := func(level, cron string, rto, timeout int) map[string]any {
		return map[string]any{
			"level":            level,
			"sandboxDriver":    "docker",
			"rtoTargetSeconds": rto,
			"timeoutSeconds":   timeout,
			"autoTrigger":      true,
			"cron":             cron,
			"assertions":       []any{}, // empty but non-nil — UI does .length
		}
	}
	return map[string]any{
		"L2":      level("L2", "0 4 * * *", 300, 1800),
		"L3":      level("L3", "0 5 * * 0", 600, 3600),
		"L4":      level("L4", "0 6 1 * *", 900, 7200),
		"version": 1,
	}
}

// ensureAssertions backfills `assertions: []` into every level in `out`
// when the stored config didn't carry it. Pre-version-2 rows persisted by
// a UI build that didn't yet send assertions can otherwise leave the
// trigger modal blank-rendered.
func ensureAssertions(out map[string]any) {
	for _, key := range []string{"L2", "L3", "L4"} {
		level, ok := out[key].(map[string]any)
		if !ok {
			continue
		}
		if _, has := level["assertions"]; !has {
			level["assertions"] = []any{}
		}
	}
}
