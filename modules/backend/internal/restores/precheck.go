// SPDX-License-Identifier: AGPL-3.0-or-later
package restores

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// pgVersionRE strictly constrains the target PG version before it is
// interpolated into a docker image tag. Only a major (e.g. "16") or
// major.minor (e.g. "16.3") is accepted — nothing that could smuggle a
// different image, registry, or shell metacharacter into the `docker run`
// argv. [G4]
var pgVersionRE = regexp.MustCompile(`^\d+(\.\d+)?$`)

func validPgVersion(v string) bool { return pgVersionRE.MatchString(v) }

// extensionCatalogTTL is how long we cache the result of probing a
// `postgres:<v>-alpine` image's `pg_available_extensions` view. The
// catalog is essentially immutable per image tag, so a long TTL is
// safe. We re-probe on miss when the operator picks a version we
// haven't seen in this process's lifetime.
const extensionCatalogTTL = 24 * time.Hour

type catalogEntry struct {
	exts map[string]string
	at   time.Time
}

var (
	catalogMu    sync.Mutex
	catalogCache = map[string]catalogEntry{}
)

// probeImageExtensions runs `docker run --rm postgres:<v>-alpine` with a
// one-shot SQL query against the maintenance DB to enumerate available
// extensions. Result is cached per process for extensionCatalogTTL.
//
// On any failure we fall back to the caller's `fallback` set so the
// pre-flight degrades to "use the cluster's installed set" rather than
// blocking. That matches phase-1 behaviour and keeps the pre-flight
// useful even on hosts where docker is locked down.
func probeImageExtensions(ctx context.Context, version string, fallback map[string]string) map[string]string {
	// Strictly validate the version before it ever reaches the image tag /
	// docker argv — a malformed value falls back rather than pulling an
	// attacker-chosen image. [G4]
	if !validPgVersion(version) {
		return fallback
	}
	catalogMu.Lock()
	if e, ok := catalogCache[version]; ok && time.Since(e.at) < extensionCatalogTTL {
		catalogMu.Unlock()
		return e.exts
	}
	catalogMu.Unlock()

	image := "postgres:" + version + "-alpine"
	// Use the docker CLI for portability — the workers package already
	// has a docker SDK client we could plumb in, but this code path
	// runs at HTTP-handler time without that dependency wired through.
	// docker run -e POSTGRES_HOST_AUTH_METHOD=trust --rm <image>
	// runs an entrypoint that initialises a fresh datadir; we instead
	// short-circuit with a manual `postgres --single` query. Simpler:
	// run `psql --help` inside the image to confirm we can reach it,
	// then issue an `ENTRYPOINT-bypass` ephemeral container that asks
	// the image's bundled control files via a shell pipeline.
	//
	// In practice the `pg_available_extensions` view is materialised
	// only after the cluster is bootstrapped, which is too expensive
	// for a sync handler. We use a lighter heuristic: list the
	// `share/extension/*.control` files shipped with the image — that
	// IS the truth about availability and is read-only on disk.
	// #nosec G204 -- image is the configured PG image (e.g. postgres:16-alpine);
	// the only variable is a known image tag, the rest of argv is a fixed shell
	// snippet that lists files inside the container.
	out, err := exec.CommandContext(ctx, "docker", "run", "--rm", "--entrypoint", "sh", image,
		"-c", "ls /usr/local/share/postgresql/extension/*.control 2>/dev/null | head -200").CombinedOutput()
	if err != nil {
		return fallback
	}
	exts := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasSuffix(line, ".control") {
			continue
		}
		base := line
		if i := strings.LastIndex(base, "/"); i >= 0 {
			base = base[i+1:]
		}
		name := strings.TrimSuffix(base, ".control")
		exts[strings.ToLower(name)] = ""
	}
	if len(exts) == 0 {
		return fallback
	}
	catalogMu.Lock()
	catalogCache[version] = catalogEntry{exts: exts, at: time.Now()}
	catalogMu.Unlock()
	return exts
}

// PreCheck verifies PG version + extension compatibility between the
// chosen backup and the target cluster (or, for upgrade tests, the
// target sandbox PG image).
//
// Behaviour by run type:
//
//   - Same-version sandbox / recover-data / restore-cluster / emergency:
//     backup version must equal cluster version AND extension sets must
//     match. Returns `compatible=false` + an error otherwise.
//
//   - Upgrade test (intent='sandbox' AND target_pg_version IS NOT NULL):
//     version mismatch is the *purpose* of the run, so it does not
//     block. Extensions in the backup that are absent from the target
//     image's catalog DO block — but only when the operator did not
//     pass `acknowledgeMissingExtensions=true` in the create payload.
//     The handler reads that flag; here we just report `blocking=true`
//     when the diff is non-empty so the handler can decide.
//
// Persists everything to restore_extensions_check (extending the row
// with target_extensions_available + missing_in_target + preflight_at —
// migration 0026) so subsequent fetches don't need to re-run the
// catalog probe.
func PreCheck(ctx context.Context, pool *pgxpool.Pool, runID uuid.UUID) (map[string]any, error) {
	const q = `
		SELECT br.pg_version, COALESCE(br.extensions::text, '[]'),
		       c.pg_version, COALESCE(c.extensions::text, '[]'),
		       rr.target_pg_version, rr.is_upgrade_test, rr.intent::text
		FROM restore_runs rr
		JOIN backup_runs br ON br.id = rr.target_backup_id
		JOIN clusters c ON c.id = rr.cluster_id
		WHERE rr.id = $1
	`
	var (
		backupPG, clusterPG, backupExtRaw, clusterExtRaw string
		targetPgVersion                                  *string
		isUpgradeTest                                    bool
		intent                                           string
	)
	if err := pool.QueryRow(ctx, q, runID).Scan(
		&backupPG, &backupExtRaw, &clusterPG, &clusterExtRaw,
		&targetPgVersion, &isUpgradeTest, &intent,
	); err != nil {
		return nil, err
	}

	// Pick the target PG version we're checking *against*: for upgrade
	// tests this is the user-supplied target; otherwise it's the cluster's
	// current version (which must match the backup).
	targetPG := clusterPG
	if isUpgradeTest && targetPgVersion != nil && *targetPgVersion != "" {
		targetPG = *targetPgVersion
	}

	backupExt := parseExtensions(backupExtRaw)
	clusterExt := parseExtensions(clusterExtRaw)

	// For an upgrade test, the cluster's installed extensions are NOT
	// the right comparison target — we want what the *image* makes
	// available. Phase 2's `targetImageExtensions` resolves that;
	// phase 1 falls back to the cluster set, which is a reasonable
	// proxy when the operator's deploying the same OS package family.
	imageExt := clusterExt
	if isUpgradeTest {
		imageExt = targetImageExtensions(ctx, targetPG, clusterExt)
	}

	missing := missingExtensions(backupExt, imageExt)
	versionMismatch := backupPG != targetPG

	// Compatibility decision:
	//   non-upgrade run → must match versions AND have all extensions
	//   upgrade-test run → versions can differ; missing extensions
	//                      are reported but the handler decides whether
	//                      to block via acknowledgeMissingExtensions
	compatible := !versionMismatch && len(missing) == 0
	blocking := !isUpgradeTest && !compatible
	if isUpgradeTest && len(missing) > 0 {
		blocking = true
	}

	availableJSON, _ := json.Marshal(extMapToList(imageExt))
	missingJSON, _ := json.Marshal(missing)
	diff := extensionDiff(backupExt, imageExt) // legacy: human-readable strings

	const ins = `
		INSERT INTO restore_extensions_check
			(restore_run_id, backup_pg_version, target_pg_version, extensions_diff, compatible,
			 target_extensions_available, missing_in_target, preflight_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, now())
		ON CONFLICT (restore_run_id) DO UPDATE SET
			backup_pg_version           = EXCLUDED.backup_pg_version,
			target_pg_version           = EXCLUDED.target_pg_version,
			extensions_diff             = EXCLUDED.extensions_diff,
			compatible                  = EXCLUDED.compatible,
			target_extensions_available = EXCLUDED.target_extensions_available,
			missing_in_target           = EXCLUDED.missing_in_target,
			preflight_at                = EXCLUDED.preflight_at,
			checked_at                  = now()
	`
	diffBody, _ := json.Marshal(diff)
	if _, err := pool.Exec(ctx, ins, runID, backupPG, targetPG, diffBody, compatible, availableJSON, missingJSON); err != nil {
		return nil, err
	}
	report := map[string]any{
		"compatible":         compatible,
		"backup_pg_version":  backupPG,
		"target_pg_version":  targetPG,
		"extensions_diff":    diff,
		"missing_extensions": missing,
		"is_upgrade_test":    isUpgradeTest,
		"blocking":           blocking,
	}
	if blocking {
		return report, errors.New("incompatible backup")
	}
	return report, nil
}

// missingExtensions returns the names of source-side extensions that
// are NOT present in the target catalog at all (case-insensitive). The
// version-mismatch case is intentionally tolerated for upgrade tests:
// PG bumps usually ship newer versions of contrib extensions and that
// is exactly what the operator is testing.
func missingExtensions(source, target map[string]string) []string {
	out := []string{}
	for k := range source {
		if _, ok := target[k]; !ok {
			out = append(out, k)
		}
	}
	return out
}

func extMapToList(m map[string]string) []map[string]string {
	out := make([]map[string]string, 0, len(m))
	for name, ver := range m {
		out = append(out, map[string]string{"name": name, "version": ver})
	}
	return out
}

// targetImageExtensions returns the set of extensions available in the
// sandbox image for the given PG major version. Phase 2 probes the
// public `postgres:<v>-alpine` image's `share/extension/*.control`
// files to build a real catalog; on probe failure (no docker, network
// gated, etc.) we fall back to the cluster's currently-installed set.
func targetImageExtensions(ctx context.Context, version string, fallback map[string]string) map[string]string {
	// 30s budget so a hung docker pull doesn't block the HTTP handler, but
	// derive it from the request ctx so a cancelled/timed-out request also
	// tears down the probe instead of leaking a detached docker run. [G4]
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if cat := probeImageExtensions(ctx, version, fallback); cat != nil {
		return cat
	}
	return fallback
}

func parseExtensions(raw string) map[string]string {
	out := map[string]string{}
	type ext struct{ Name, Version string }
	var arr []ext
	_ = json.Unmarshal([]byte(raw), &arr)
	for _, e := range arr {
		out[strings.ToLower(e.Name)] = e.Version
	}
	return out
}

func extensionDiff(backup, target map[string]string) []string {
	out := []string{}
	for k, v := range backup {
		tv, ok := target[k]
		if !ok {
			out = append(out, fmt.Sprintf("%s missing in target", k))
			continue
		}
		if tv != v {
			out = append(out, fmt.Sprintf("%s: backup=%s target=%s", k, v, tv))
		}
	}
	return out
}
