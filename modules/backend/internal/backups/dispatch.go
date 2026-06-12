// SPDX-License-Identifier: AGPL-3.0-or-later
package backups

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	pgbcagents "github.com/pgbelaycrew/console/internal/agents"
	"github.com/pgbelaycrew/console/internal/backups/walgrender"
	"github.com/pgbelaycrew/console/internal/domain"
	pgbcstorage "github.com/pgbelaycrew/console/internal/storage"
)

// StorageLookup is the contract the dispatcher uses to resolve storage
// backend metadata, decrypted credentials, and the libsodium key bound
// to a backend. The storage package implements it on *storage.Store;
// keeping it here as a small interface keeps test substitution cheap.
type StorageLookup interface {
	GetLibsodiumKey(ctx context.Context, backendID uuid.UUID) ([]byte, error)
	ErrNoKey() error
	Get(ctx context.Context, backendID uuid.UUID) (*domain.StorageBackend, error)
	PrimaryCredentials(ctx context.Context, backendID uuid.UUID) (*pgbcstorage.Credentials, error)
}

// PolicyDispatcher enqueues `policy.apply` + `config.snapshot-request`
// commands for the cluster's primary agent. Used by both the policies
// PUT handler (after a save) and the libsodium-key handler (after a
// generate/rotate/delete, so all clusters using the affected bucket
// re-receive their policy with the updated env).
type PolicyDispatcher struct {
	Pool       *pgxpool.Pool
	Dispatcher *pgbcagents.Dispatcher
	Storage    StorageLookup
}

// DispatchForCluster builds and enqueues a policy.apply for the given
// cluster's primary agent, plus a config.snapshot-request so the
// console's effective-config panel refreshes within seconds.
//
// Returns nil (no error, no-op) when the cluster has no primary agent
// enrolled yet — the agent will pick the policy up via the standard
// snapshot/drift flow on first connect.
func (d *PolicyDispatcher) DispatchForCluster(ctx context.Context, clusterID uuid.UUID, p *domain.Policy) error {
	if d == nil || d.Pool == nil || d.Dispatcher == nil || p == nil {
		return nil
	}
	var agentID uuid.UUID
	var storageBackendID *string
	var walgManagedBy string
	err := d.Pool.QueryRow(ctx, `
		SELECT a.id, c.storage_backend_id::text, c.walg_managed_by
		FROM agents a
		JOIN clusters c ON c.id = a.cluster_id
		WHERE a.cluster_id = $1 AND a.role = 'primary' AND a.revoked_at IS NULL
		ORDER BY a.enrolled_at DESC LIMIT 1`, clusterID,
	).Scan(&agentID, &storageBackendID, &walgManagedBy)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	delta := ""
	if p.DeltaSchedule != nil {
		delta = *p.DeltaSchedule
	}
	walgEnv := map[string]any{}
	if p.Compression != "" {
		walgEnv["WALG_COMPRESSION_METHOD"] = p.Compression
	}
	var libsodiumKey []byte
	if p.Encryption && d.Storage != nil && storageBackendID != nil {
		if backendUUID, perr := uuid.Parse(*storageBackendID); perr == nil && backendUUID != uuid.Nil {
			key, kerr := d.Storage.GetLibsodiumKey(ctx, backendUUID)
			switch {
			case kerr == nil:
				libsodiumKey = key
				walgEnv["WALG_LIBSODIUM_KEY"] = base64.StdEncoding.EncodeToString(key)
				walgEnv["WALG_LIBSODIUM_KEY_TRANSFORM"] = "base64"
			case errors.Is(kerr, d.Storage.ErrNoKey()):
				slog.Warn("policy.encryption=true but storage backend has no libsodium key configured; backups will fail until a key is set",
					"cluster_id", clusterID, "storage_backend_id", backendUUID)
			default:
				slog.Warn("policy.apply libsodium key lookup failed",
					"cluster_id", clusterID, "storage_backend_id", backendUUID, "err", kerr)
			}
		}
	}
	// Render the full walg.json bytes when the cluster opted into
	// console-managed mode. Failures degrade to the legacy env-only
	// path: the WALG_* keys still propagate, so backups keep working,
	// and the operator sees a warning in the log instead of a hard
	// dispatch failure. Operator-managed clusters skip the renderer
	// entirely (walg_file stays empty; the agent's existing merge keeps
	// today's behavior).
	walgFile := ""
	var walgFileRedactedHash string
	if walgManagedBy == "console" && d.Storage != nil && storageBackendID != nil {
		if backendUUID, perr := uuid.Parse(*storageBackendID); perr == nil && backendUUID != uuid.Nil {
			rendered, rerr := d.renderWalgFile(ctx, backendUUID, libsodiumKey, p)
			if rerr != nil {
				slog.Warn("policy.apply walg.json render failed; falling back to env-only push",
					"cluster_id", clusterID, "storage_backend_id", backendUUID, "err", rerr)
			} else {
				walgFile = string(rendered.Bytes)
				// Persist the *redacted* hash, not the cleartext hash:
				// the agent's ConfigSnapshot.walg_file is the on-disk
				// file after secretscrub.RedactWalgFile, so the
				// configadvisor can only compare against the hash of
				// the same redacted view. RedactedHash mirrors the
				// agent's redaction byte-for-byte.
				walgFileRedactedHash = walgrender.RedactedHash(rendered.Bytes)
				// S-4/DUP-1: the rendered walg.json already carries the
				// libsodium key (and S3 secret). Drop the duplicate
				// cleartext copies from walg_env so the key is not written
				// TWICE into the (cleartext) DB command queue. The agent
				// overwrites walg.json verbatim from walg_file in
				// console-managed mode, so these env keys are redundant.
				for k := range walgEnv {
					if walgrender.IsSecretKey(k) {
						delete(walgEnv, k)
					}
				}
			}
		}
	}
	slog.Info("dispatching policy.apply",
		"cluster_id", clusterID, "agent_id", agentID,
		"version", p.Version, "compression", p.Compression,
		"encryption", p.Encryption, "walg_env_keys", len(walgEnv),
		"managed_by", walgManagedBy, "walg_file_bytes", len(walgFile))
	if err := d.Dispatcher.Enqueue(ctx, pgbcagents.Command{
		ID:      uuid.New(),
		AgentID: agentID,
		Kind:    "policy.apply",
		Payload: map[string]any{
			"full_schedule":       p.FullSchedule,
			"delta_schedule":      delta,
			"retention_days":      p.RetentionDays,
			"retention_min_fulls": p.RetentionMinFulls,
			"walg_env":            walgEnv,
			"walg_file":           walgFile,
		},
	}); err != nil {
		return err
	}
	// Record the dispatched-file hash so the configadvisor snapshot
	// ingest can compare against the agent's reported file content and
	// flag out-of-band edits. Best-effort: a failure here is worth a
	// log line but not enough to fail the dispatch (the policy already
	// reached the agent at this point).
	if walgFileRedactedHash != "" {
		if _, uerr := d.Pool.Exec(ctx,
			`UPDATE clusters SET last_walg_dispatch_hash = $1 WHERE id = $2`,
			walgFileRedactedHash, clusterID,
		); uerr != nil {
			slog.Warn("policy.apply: persist last_walg_dispatch_hash failed",
				"cluster_id", clusterID, "err", uerr)
		}
	}
	return d.Dispatcher.Enqueue(ctx, pgbcagents.Command{
		ID:      uuid.New(),
		AgentID: agentID,
		Kind:    "config.snapshot-request",
		Payload: map[string]any{"force": true},
	})
}

// renderWalgFile pulls the typed inputs the renderer needs and produces
// the walg.json bytes + content hash. Returns an error when any input
// can't be loaded; the caller treats that as "fall back to env-only".
func (d *PolicyDispatcher) renderWalgFile(ctx context.Context, backendID uuid.UUID, libsodiumKey []byte, p *domain.Policy) (*walgrender.Result, error) {
	backend, err := d.Storage.Get(ctx, backendID)
	if err != nil {
		return nil, err
	}
	creds, err := d.Storage.PrimaryCredentials(ctx, backendID)
	if err != nil {
		return nil, err
	}
	return walgrender.Render(walgrender.Inputs{
		Backend:      backend,
		Credentials:  creds,
		LibsodiumKey: libsodiumKey,
		Policy:       p,
	})
}

// DispatchForStorageBackend re-pushes policy.apply for every cluster
// whose active policy depends on the given storage backend. Called by
// the libsodium-key handler after set/delete so the new key (or
// removal) flows to the agents immediately instead of waiting for
// the operator to also resave each cluster's policy.
//
// Errors are logged per-cluster but do not abort the loop — a
// partial push is better than no push, and the operator can always
// resave the policy manually if a specific cluster's push failed.
func (s *Store) DispatchAllForStorageBackend(ctx context.Context, d *PolicyDispatcher, backendID uuid.UUID) error {
	if d == nil {
		return nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT bp.cluster_id
		FROM backup_policies bp
		WHERE bp.storage_backend_id = $1 AND bp.active = true
	`, backendID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var clusterIDs []uuid.UUID
	for rows.Next() {
		var cid uuid.UUID
		if err := rows.Scan(&cid); err != nil {
			return err
		}
		clusterIDs = append(clusterIDs, cid)
	}
	for _, cid := range clusterIDs {
		p, perr := s.GetActivePolicy(ctx, cid)
		if perr != nil {
			slog.Warn("dispatch-for-backend: load policy failed",
				"cluster_id", cid, "storage_backend_id", backendID, "err", perr)
			continue
		}
		if err := d.DispatchForCluster(ctx, cid, p); err != nil {
			slog.Warn("dispatch-for-backend: dispatch failed",
				"cluster_id", cid, "storage_backend_id", backendID, "err", err)
		}
	}
	return nil
}
