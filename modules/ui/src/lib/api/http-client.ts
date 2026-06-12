// SPDX-License-Identifier: AGPL-3.0-or-later
// HTTP-backed implementation of the apiClient surface. Mirrors the shape of
// `mock-client.ts` exactly so `import { apiClient } from '$lib/api'` swaps
// the two without touching consumers.
//
// Endpoint mapping is documented inline. RFC 7807 errors propagate as
// `ApiError` (see ./http.ts); routes typically catch them and surface
// `error.message` in toasts.
import type {
  Cluster,
  Agent,
  StorageBackend,
  Policy,
  BackupRun,
  VerificationRun,
  RestorePoint,
  RestoreRun,
  RestoreLogLine,
  Finding,
  ConfigProfile,
  DriftEvent,
  Attestation,
  AuditEntry,
  AgentEvent,
  RestoreIntent,
  ClusterRestoreMode,
  RestoreTargetType,
  RestorePointMode,
  Criticality,
  VerificationLevel,
  VerificationScenarios,
  TeamMember,
  TeamInvite,
  TeamRole,
  ComplianceControl,
  ComplianceFramework,
  ComplianceGap,
  ComplianceHistoryDay,
  ComplianceTickerEvent,
  ComplianceClusterCell,
  BundleManifest,
  UpgradeTestSummary,
  LibsodiumKeyMeta,
} from '$lib/domain';
import { http, unwrapPage, idem, ApiError } from './http';

import type { UsageSource } from '$lib/storage/usage-sources';

export interface StorageUsageReport {
  usageBytes: number;
  objectCount: number;
  refreshedAt: string;
  source: UsageSource;
}

export interface ConfigHealthScore {
  score: number;
  breakdown: { critical: number; important: number; suggestion: number; info: number };
}

// Latest config snapshot the agent reported for a cluster — the wal-g env
// + relevant postgresql.conf settings the primary is actually running. Used
// by the configuration page's "WAL-G configuration" panel to display real
// values instead of synthesizing them from the policy template.
export interface EffectiveConfigSnapshot {
  walgEnv: Record<string, string>;
  postgresSettings: Record<string, string>;
  walgVersion: string;
  snapshotHash: string;
  capturedAt: string;
  agentHostname: string;
}

// Advisor rule catalogue — every rule the configadvisor engine ships,
// projected without its predicate so it serializes. Used by the Findings
// help modal so operators can read the full rule book without running
// an audit.
export type AdvisorRule = {
  code: string;
  severity: 'critical' | 'important' | 'suggestion' | 'info';
  title: string;
  description: string;
  impact: string;
  recommendation: string;
};

// Bucket explorer types — backed by an S3 ListObjectsV2 round-trip on the
// server side; the shape is hoisted here because both the http and mock
// clients return the same projection.
export type S3Object = {
  key: string;
  size: number;
  lastModified: string;
  storageClass?: string;
};
export type S3ListResult = {
  prefix: string;
  delimiter: string;
  commonPrefixes: string[];
  objects: S3Object[];
  isTruncated: boolean;
  nextContinuationToken?: string;
  keyCount: number;
};

// Helper: swallow 404 → null. Mock semantics return null for not found.
async function getOrNull<T>(path: string): Promise<T | null> {
  try {
    return await http.get<T>(path);
  } catch (e) {
    if (e instanceof ApiError && e.status === 404) return null;
    throw e;
  }
}

// Helper: swallow ApiError into `{ ok: false, reason }`. Match mock-client
// "soft failure" callers expect.
async function softCall(fn: () => Promise<unknown>): Promise<{ ok: boolean; reason?: string }> {
  try {
    await fn();
    return { ok: true };
  } catch (e) {
    if (e instanceof ApiError) return { ok: false, reason: e.message };
    return { ok: false, reason: (e as Error).message };
  }
}

// ============================================================================
// apiClient — same shape as mock-client.
// ============================================================================

export const apiClient = {
  // --------------------------------------------------------------------------
  // EPIC-BE-03 — clusters + agents
  // --------------------------------------------------------------------------
  clusters: {
    async list(): Promise<Cluster[]> {
      return unwrapPage(await http.get<{ data: Cluster[] }>('/api/v1/clusters'));
    },
    async get(id: string): Promise<Cluster | null> {
      return getOrNull<Cluster>(`/api/v1/clusters/${id}`);
    },
    async create(input: {
      name: string;
      description: string;
      criticality: Criticality;
      rtoTargetSeconds: number;
      rpoTargetSeconds: number;
      storageBackendId: string;
    }): Promise<Cluster> {
      return http.post<Cluster>('/api/v1/clusters', { body: input });
    },
    async update(id: string, patch: Partial<Cluster>): Promise<Cluster | null> {
      try {
        return await http.patch<Cluster>(`/api/v1/clusters/${id}`, { body: patch });
      } catch (e) {
        if (e instanceof ApiError && e.status === 404) return null;
        throw e;
      }
    },
    async requestDelete(
      id: string,
      input: { actor: string; reason: string | null },
    ): Promise<{ ok: boolean; reason?: string; cluster?: Cluster }> {
      try {
        const cluster = await http.post<Cluster>(`/api/v1/clusters/${id}/deletion-request`, {
          body: { reason: input.reason ?? '' },
        });
        return { ok: true, cluster };
      } catch (e) {
        if (e instanceof ApiError) return { ok: false, reason: e.message };
        return { ok: false, reason: (e as Error).message };
      }
    },
    async approveDelete(id: string, _input: { actor: string }) {
      // Two-step backend flow:
      //   1. POST /api/v1/approvals/{approvalId}/decide {decision: "approve"}
      //      — the engine records the second approval; on reaching the
      //      required count it fires the registered cluster.delete callback,
      //      which performs the soft-delete server-side.
      //   2. (Optional) DELETE /api/v1/clusters/{id} no longer needed —
      //      kept here as a defensive call to surface 4xx if the callback
      //      didn't run for some reason. A 409 ("approvals pending") at
      //      this point means the engine didn't reach the threshold.
      try {
        const pending =
          await http.get<Array<{ id: string; resourceType: string; resourceId: string }>>(
            '/api/v1/approvals',
          );
        const req = pending.find((p) => p.resourceType === 'cluster.delete' && p.resourceId === id);
        if (!req) {
          return {
            ok: false,
            reason:
              'No pending approval found for this cluster — either it was already approved/cancelled, or your account is not an eligible voter.',
          };
        }
        await http.post(`/api/v1/approvals/${req.id}/decide`, {
          body: { decision: 'approve' },
        });
        return { ok: true };
      } catch (e) {
        if (e instanceof ApiError) return { ok: false, reason: e.message };
        return { ok: false, reason: (e as Error).message };
      }
    },
    async cancelDelete(id: string) {
      return softCall(() => http.post(`/api/v1/clusters/${id}/cancel-deletion`));
    },
    async enrollToken(id: string): Promise<{
      token: string;
      compoundToken: string;
      consoleUrl: string;
      caFingerprint: string;
      ttlSeconds: number;
    }> {
      const resp = await http.post<{
        token: string;
        compoundToken?: string;
        consoleUrl?: string;
        caFingerprint?: string;
        expiresAt: string;
      }>(`/api/v1/clusters/${id}/enroll-token`);
      const ttl = Math.max(0, Math.floor((new Date(resp.expiresAt).getTime() - Date.now()) / 1000));
      return {
        token: resp.token,
        compoundToken: resp.compoundToken ?? '',
        consoleUrl: resp.consoleUrl ?? '',
        caFingerprint: resp.caFingerprint ?? '',
        ttlSeconds: ttl,
      };
    },
  },

  agents: {
    async listForCluster(clusterId: string): Promise<Agent[]> {
      return http.get<Agent[]>(`/api/v1/clusters/${clusterId}/agents`);
    },
    async revoke(id: string): Promise<{ ok: boolean }> {
      try {
        await http.post(`/api/v1/agents/${id}/revoke`);
        return { ok: true };
      } catch {
        return { ok: false };
      }
    },
    async pushConfig(id: string, toml: string): Promise<{ commandId: string }> {
      // The agent validates + installs the file and hot-reloads; the
      // outcome lands as the command's ack (visible on the agent-events
      // page when it fails).
      return http.put<{ commandId: string }>(`/api/v1/agents/${id}/config`, { body: { toml } });
    },
  },

  // --------------------------------------------------------------------------
  // EPIC-BE-04 — storage backends
  // --------------------------------------------------------------------------
  storageBackends: {
    async list(): Promise<StorageBackend[]> {
      return unwrapPage(await http.get<{ data: StorageBackend[] }>('/api/v1/storage-backends'));
    },
    async get(id: string): Promise<StorageBackend | null> {
      return getOrNull<StorageBackend>(`/api/v1/storage-backends/${id}`);
    },
    async create(
      input: Omit<StorageBackend, 'id' | 'lastCheckedAt' | 'clustersUsing' | 'status'> & {
        accessKey?: string;
        secretKey?: string;
      },
    ): Promise<StorageBackend> {
      return http.post<StorageBackend>('/api/v1/storage-backends', {
        body: {
          ...input,
          // The mock allowed creating without keys; the backend requires
          // them. UIs that didn't collect creds default to placeholders.
          accessKey: (input as { accessKey?: string }).accessKey ?? 'PLACEHOLDER',
          secretKey: (input as { secretKey?: string }).secretKey ?? 'PLACEHOLDER',
        },
      });
    },
    async update(id: string, patch: Partial<StorageBackend>): Promise<StorageBackend | null> {
      try {
        return await http.patch<StorageBackend>(`/api/v1/storage-backends/${id}`, { body: patch });
      } catch (e) {
        if (e instanceof ApiError && e.status === 404) return null;
        throw e;
      }
    },
    async delete(id: string): Promise<{ ok: boolean; reason?: string }> {
      return softCall(() => http.delete(`/api/v1/storage-backends/${id}`));
    },
    async testConnection(id: string): Promise<{
      headOk: boolean;
      putOk: boolean;
      versioningOff: boolean;
      objectLockOff: boolean;
      latencyMs: number;
    }> {
      try {
        const r = await http.post<{
          status: string;
          latencyMs?: number;
          versioning?: boolean;
          objectLock?: boolean;
        }>(`/api/v1/storage-backends/${id}/probe`);
        const ok = r.status === 'connected';
        return {
          headOk: ok,
          putOk: ok,
          versioningOff: !(r.versioning ?? false),
          objectLockOff: !(r.objectLock ?? false),
          latencyMs: r.latencyMs ?? 0,
        };
      } catch {
        return {
          headOk: false,
          putOk: false,
          versioningOff: true,
          objectLockOff: true,
          latencyMs: 0,
        };
      }
    },
    async listUsage(): Promise<Record<string, StorageUsageReport>> {
      try {
        return await http.get<Record<string, StorageUsageReport>>('/api/v1/storage-backends/usage');
      } catch {
        return {};
      }
    },
    async listObjects(
      id: string,
      opts: { prefix?: string; token?: string } = {},
    ): Promise<S3ListResult> {
      const qs = new URLSearchParams();
      if (opts.prefix) qs.set('prefix', opts.prefix);
      if (opts.token) qs.set('token', opts.token);
      const suffix = qs.toString() ? `?${qs.toString()}` : '';
      return http.get<S3ListResult>(`/api/v1/storage-backends/${id}/objects${suffix}`);
    },
    async getLibsodiumKey(id: string): Promise<LibsodiumKeyMeta | null> {
      return getOrNull<LibsodiumKeyMeta>(`/api/v1/storage-backends/${id}/libsodium-key`);
    },
    async generateLibsodiumKey(id: string): Promise<LibsodiumKeyMeta> {
      return http.put<LibsodiumKeyMeta>(`/api/v1/storage-backends/${id}/libsodium-key`, {
        body: { generate: true },
      });
    },
    async deleteLibsodiumKey(id: string): Promise<void> {
      await http.delete(`/api/v1/storage-backends/${id}/libsodium-key`);
    },
  },

  // --------------------------------------------------------------------------
  // EPIC-BE-05 — policies + backups
  // --------------------------------------------------------------------------
  policies: {
    async get(clusterId: string): Promise<Policy | null> {
      return getOrNull<Policy>(`/api/v1/clusters/${clusterId}/policy`);
    },
    async history(clusterId: string): Promise<Policy[]> {
      return http.get<Policy[]>(`/api/v1/clusters/${clusterId}/policy/history`);
    },
    async update(clusterId: string, patch: Partial<Policy>): Promise<Policy> {
      return http.put<Policy>(`/api/v1/clusters/${clusterId}/policy`, { body: patch });
    },
    // Force a policy.apply push to the cluster's primary agent without
    // changing the policy itself. Used after flipping walgManagedBy so
    // the rendered walg.json lands on the agent immediately rather
    // than waiting for the next save.
    async dispatch(clusterId: string): Promise<void> {
      await http.post(`/api/v1/clusters/${clusterId}/policy/dispatch`, { body: {} });
    },
    // Redacted preview of the walg.json the dispatcher would render
    // right now. Secrets are sha256 digests — safe to display.
    async walgPreview(clusterId: string): Promise<Record<string, string>> {
      return http.get<Record<string, string>>(`/api/v1/clusters/${clusterId}/walg-config/preview`);
    },
  },

  backups: {
    async list(clusterId?: string): Promise<BackupRun[]> {
      if (!clusterId) {
        // [K1] No backend all-clusters aggregate endpoint exists for backups,
        // so we fan out one request per cluster. Parallelised via Promise.all
        // (bounded by the browser's per-host connection pool). TODO: collapse
        // to a single `GET /api/v1/backups?all=1` once the backend grows an
        // aggregate list endpoint — do not add the fan-out elsewhere.
        const clusters = await apiClient.clusters.list();
        const pages = await Promise.all(
          clusters.map((c) =>
            http
              .get<{ data: BackupRun[] }>(`/api/v1/clusters/${c.id}/backups`)
              .catch(() => ({ data: [] as BackupRun[] })),
          ),
        );
        return pages.flatMap((p) => unwrapPage(p));
      }
      return unwrapPage(
        await http.get<{ data: BackupRun[] }>(`/api/v1/clusters/${clusterId}/backups`),
      );
    },
    async trigger(clusterId: string, type: 'full' | 'delta' = 'full'): Promise<BackupRun> {
      return http.post<BackupRun>(`/api/v1/clusters/${clusterId}/backups`, {
        body: { type, reason: 'manual' },
      });
    },
    async walStatus(clusterId: string): Promise<{
      clusterId: string;
      lastArchivedLsn: string | null;
      lastArchivedAt: string | null;
      failedCount24h: number;
      archiveMode: string;
      archiveCommand: string;
    }> {
      return http.get(`/api/v1/clusters/${clusterId}/wal-status`);
    },
  },

  // --------------------------------------------------------------------------
  // EPIC-BE-07 — verifications + assertions
  // --------------------------------------------------------------------------
  verifications: {
    async list(clusterId?: string): Promise<VerificationRun[]> {
      if (!clusterId) {
        // [K1] No all-clusters aggregate endpoint; fan out per cluster in
        // parallel. TODO: replace with a single aggregate list endpoint when
        // the backend provides one.
        const clusters = await apiClient.clusters.list();
        const pages = await Promise.all(
          clusters.map((c) =>
            http
              .get<{ data: VerificationRun[] }>(`/api/v1/clusters/${c.id}/verifications`)
              .catch(() => ({ data: [] as VerificationRun[] })),
          ),
        );
        return pages.flatMap((p) => unwrapPage(p));
      }
      return unwrapPage(
        await http.get<{ data: VerificationRun[] }>(`/api/v1/clusters/${clusterId}/verifications`),
      );
    },
    async get(id: string): Promise<VerificationRun | null> {
      return getOrNull<VerificationRun>(`/api/v1/verifications/${id}`);
    },
    async trigger(
      clusterId: string,
      level: VerificationLevel,
      backupId: string,
    ): Promise<VerificationRun> {
      return http.post<VerificationRun>(`/api/v1/clusters/${clusterId}/verifications`, {
        body: { level, backupId: backupId || null },
      });
    },
    async attestation(id: string): Promise<Attestation | null> {
      return getOrNull<Attestation>(`/api/v1/verifications/${id}/attestation`);
    },
    async getScenarios(clusterId: string): Promise<VerificationScenarios | null> {
      return getOrNull<VerificationScenarios>(
        `/api/v1/clusters/${clusterId}/verification-scenarios`,
      );
    },
    async updateScenarios(
      clusterId: string,
      input: { actor: string; scenarios: Pick<VerificationScenarios, 'L2' | 'L3' | 'L4'> },
    ): Promise<{ ok: boolean; scenarios?: VerificationScenarios; reason?: string }> {
      try {
        const scenarios = await http.put<VerificationScenarios>(
          `/api/v1/clusters/${clusterId}/verification-scenarios`,
          { body: input.scenarios },
        );
        return { ok: true, scenarios };
      } catch (e) {
        return { ok: false, reason: e instanceof ApiError ? e.message : (e as Error).message };
      }
    },
  },

  // --------------------------------------------------------------------------
  // EPIC-BE-09 — restore points
  // --------------------------------------------------------------------------
  restorePoints: {
    async list(clusterId?: string): Promise<RestorePoint[]> {
      if (!clusterId) {
        // [K1] No all-clusters aggregate endpoint; fan out per cluster in
        // parallel. TODO: replace with a single aggregate list endpoint when
        // the backend provides one.
        const clusters = await apiClient.clusters.list();
        const pages = await Promise.all(
          clusters.map((c) =>
            http
              .get<{ data: RestorePoint[] }>(`/api/v1/clusters/${c.id}/restore-points`)
              .catch(() => ({ data: [] as RestorePoint[] })),
          ),
        );
        return pages.flatMap((p) => unwrapPage(p));
      }
      return unwrapPage(
        await http.get<{ data: RestorePoint[] }>(`/api/v1/clusters/${clusterId}/restore-points`),
      );
    },
    async get(id: string): Promise<RestorePoint | null> {
      return getOrNull<RestorePoint>(`/api/v1/restore-points/${id}`);
    },
    async create(input: {
      clusterId: string;
      name: string;
      displayName?: string;
      description?: string;
      mode: RestorePointMode;
      ttlDays: number;
      tags?: string[];
      externalRef?: string | null;
    }): Promise<RestorePoint> {
      return http.post<RestorePoint>(`/api/v1/clusters/${input.clusterId}/restore-points`, {
        body: {
          name: input.name,
          displayName: input.displayName,
          description: input.description ?? '',
          mode: input.mode,
          ttlDays: input.ttlDays,
          tags: input.tags ?? [],
          externalRef: input.externalRef ?? null,
        },
        idempotencyKey: idem(`rp-${input.clusterId}-${input.name}`),
      });
    },
    async diff(id: string): Promise<{
      point: {
        lsn: string;
        sizeBytes: number;
        tableCount: number;
        schemaHash: string;
        capturedAt: string;
      };
      current?: { sizeBytes: number; tableCount: number; schemaHash: string };
      delta?: { sizeBytes: number; tableCount: number; schemaChanged: boolean };
      capturedAt: string;
      currentAt?: string;
      note?: string;
    }> {
      return http.get(`/api/v1/restore-points/${id}/diff`);
    },
    async extend(id: string, addDays: number): Promise<RestorePoint | null> {
      try {
        return await http.post<RestorePoint>(`/api/v1/restore-points/${id}/extend`, {
          body: { days: addDays },
        });
      } catch (e) {
        if (e instanceof ApiError && e.status === 404) return null;
        throw e;
      }
    },
    async delete(id: string): Promise<{ ok: boolean }> {
      try {
        await http.delete(`/api/v1/restore-points/${id}`);
        return { ok: true };
      } catch {
        return { ok: false };
      }
    },
    async acknowledge(id: string): Promise<{ ok: boolean }> {
      try {
        await http.post(`/api/v1/restore-points/${id}/acknowledge`);
        return { ok: true };
      } catch {
        return { ok: false };
      }
    },
  },

  // --------------------------------------------------------------------------
  // EPIC-BE-08 — restores
  // --------------------------------------------------------------------------
  restores: {
    async list(): Promise<RestoreRun[]> {
      // [K1] No all-clusters aggregate endpoint; fan out per cluster in
      // parallel. TODO: replace with a single aggregate list endpoint when
      // the backend provides one.
      const clusters = await apiClient.clusters.list();
      const pages = await Promise.all(
        clusters.map((c) =>
          http
            .get<{ data: RestoreRun[] }>(`/api/v1/clusters/${c.id}/restores`)
            .catch(() => ({ data: [] as RestoreRun[] })),
        ),
      );
      return pages.flatMap((p) => unwrapPage(p));
    },
    async listForCluster(clusterId: string): Promise<RestoreRun[]> {
      const r = await http
        .get<{ data: RestoreRun[] }>(`/api/v1/clusters/${clusterId}/restores`)
        .catch(() => ({ data: [] as RestoreRun[] }));
      return unwrapPage(r);
    },
    async get(id: string): Promise<RestoreRun | null> {
      return getOrNull<RestoreRun>(`/api/v1/restores/${id}`);
    },
    /**
     * Fetch the per-line restore log buffer the agent streams during
     * long-running commands. Pass the largest `seq` already rendered
     * as `after` to fetch only the tail; the response's `nextCursor`
     * is what to pass on the next call.
     *
     * Returns an empty page (not null) on 404 / network error so the
     * caller's tail loop doesn't have to special-case "no logs yet".
     */
    async logs(
      id: string,
      after = 0,
      limit = 1000,
    ): Promise<{ data: RestoreLogLine[]; nextCursor: number }> {
      try {
        const r = await http.get<{ data: RestoreLogLine[]; next_cursor: number }>(
          `/api/v1/restores/${id}/logs?after=${after}&limit=${limit}`,
        );
        return { data: r.data ?? [], nextCursor: r.next_cursor ?? after };
      } catch {
        return { data: [], nextCursor: after };
      }
    },
    async start(input: {
      clusterId: string;
      intent: RestoreIntent;
      clusterMode?: ClusterRestoreMode | null;
      targetType: RestoreTargetType;
      targetLsn?: string | null;
      targetTime?: string | null;
      targetName?: string | null;
      recoveredTables?: string[];
      reason?: string;
      destroyExisting?: boolean;
      verbatim?: string | null;
      // Upgrade-test inputs (sandbox intent only). When `targetPgVersion`
      // is set and differs from the source's, the run is treated as an
      // upgrade test and the dump-and-load pipeline is appended.
      targetPgVersion?: string | null;
      upgradeMethod?: 'dump-restore' | 'pg_upgrade' | null;
      acknowledgeMissingExtensions?: boolean;
    }): Promise<RestoreRun> {
      return http.post<RestoreRun>(`/api/v1/clusters/${input.clusterId}/restores`, {
        body: {
          intent: input.intent,
          clusterMode: input.clusterMode ?? undefined,
          targetType: input.targetType,
          targetLsn: input.targetLsn ?? null,
          targetTime: input.targetTime ?? null,
          targetName: input.targetName ?? null,
          recoveredTables: input.recoveredTables ?? [],
          reason: input.reason ?? '',
          destroyExisting: input.destroyExisting ?? false,
          verbatim: input.verbatim ?? null,
          targetPgVersion: input.targetPgVersion ?? null,
          upgradeMethod: input.upgradeMethod ?? null,
          acknowledgeMissingExtensions: input.acknowledgeMissingExtensions ?? false,
        },
      });
    },
    async listUpgradeTests(clusterId: string): Promise<UpgradeTestSummary[]> {
      const r = await http
        .get<{ data: UpgradeTestSummary[] }>(`/api/v1/clusters/${clusterId}/upgrade-tests`)
        .catch(() => ({ data: [] as UpgradeTestSummary[] }));
      return r.data ?? [];
    },
    async approve(
      id: string,
      _input?: { actor: string },
    ): Promise<{ ok: boolean; reason?: string; run?: RestoreRun }> {
      try {
        const r = await http.post<RestoreRun>(`/api/v1/restores/${id}/approve`);
        return { ok: true, run: r };
      } catch (e) {
        return { ok: false, reason: e instanceof ApiError ? e.message : (e as Error).message };
      }
    },
    async cancel(id: string): Promise<{ ok: boolean; reason?: string }> {
      return softCall(() => http.post(`/api/v1/restores/${id}/abort`));
    },
    async abort(id: string): Promise<{ ok: boolean; reason?: string }> {
      return softCall(() => http.post(`/api/v1/restores/${id}/abort`));
    },
    async destroySandbox(id: string): Promise<void> {
      await http.post(`/api/v1/restores/${id}/sandbox/destroy`);
    },
    async sandboxQuery(
      id: string,
      sql: string,
      database = 'postgres',
    ): Promise<{
      columns: string[];
      rows: unknown[][];
      rowCount: number;
      truncated: boolean;
      durationMs: number;
    }> {
      return http.post(`/api/v1/restores/${id}/sandbox/query`, {
        body: { sql, database },
      });
    },
    async sandboxStatus(
      id: string,
    ): Promise<{ reachable: boolean; endpoint: string; detail?: string }> {
      try {
        return await http.get<{ reachable: boolean; endpoint: string; detail?: string }>(
          `/api/v1/restores/${id}/sandbox`,
        );
      } catch {
        return { reachable: false, endpoint: '' };
      }
    },
    async listSandboxTables(id: string): Promise<
      Array<{
        schema: string;
        name: string;
        rowCount: number;
        sizeBytes: number;
      }>
    > {
      const r = await http.get<{
        data: Array<{ schema: string; name: string; rowCount: number; sizeBytes: number }>;
      }>(`/api/v1/restores/${id}/tables`);
      return r.data ?? [];
    },
    sandboxTableSqlURL(id: string, qualified: string): string {
      return `/api/v1/restores/${id}/tables/${encodeURIComponent(qualified)}/sql`;
    },
    async copyBack(
      id: string,
      input: { actor: string; tables: string[]; verbatim: string },
    ): Promise<{ ok: boolean; reason?: string; run?: RestoreRun }> {
      try {
        // [K5] Forward the selected table set (and actor) in the body. Without
        // it the destructive copy-back ran against the backend's default set
        // rather than the operator's selection.
        // The backend requires `verbatim` to equal the cluster name before it
        // TRUNCATEs + repopulates the production primary (#6).
        await http.post(`/api/v1/restores/${id}/copy-back`, {
          body: { actor: input.actor, tables: input.tables, verbatim: input.verbatim },
        });
        return { ok: true };
      } catch (e) {
        return { ok: false, reason: e instanceof ApiError ? e.message : (e as Error).message };
      }
    },
  },

  // --------------------------------------------------------------------------
  // EPIC-BE-06 — config advisor (findings, drift, profiles)
  // --------------------------------------------------------------------------
  configuration: {
    async findings(clusterId?: string): Promise<Finding[]> {
      if (!clusterId) {
        // [K1] No all-clusters aggregate endpoint; fan out per cluster in
        // parallel. TODO: replace with a single aggregate list endpoint when
        // the backend provides one.
        const clusters = await apiClient.clusters.list();
        const all = await Promise.all(
          clusters.map((c) =>
            http.get<Finding[]>(`/api/v1/clusters/${c.id}/findings`).catch(() => [] as Finding[]),
          ),
        );
        return all.flat();
      }
      return http.get<Finding[]>(`/api/v1/clusters/${clusterId}/findings`);
    },
    async profiles(): Promise<ConfigProfile[]> {
      return http.get<ConfigProfile[]>('/api/v1/config-profiles');
    },
    async createProfile(input: {
      name: string;
      workload: string;
      description: string;
      fullSchedule: string;
      deltaSchedule?: string | null;
      retentionDays: number;
      retentionMinFulls: number;
      compression: 'zstd' | 'lz4' | 'none';
    }): Promise<{ id: string; name: string }> {
      // The backend stores templated JSON; the UI works with flat fields.
      // Map UI → templates here so the rest of the app keeps the simple
      // shape (matches ListProfiles' projection on the read side).
      return http.post<{ id: string; name: string }>('/api/v1/config-profiles', {
        body: profilePayload(input),
      });
    },
    async updateProfile(
      id: string,
      input: {
        name: string;
        workload: string;
        description: string;
        fullSchedule: string;
        deltaSchedule?: string | null;
        retentionDays: number;
        retentionMinFulls: number;
        compression: 'zstd' | 'lz4' | 'none';
      },
    ): Promise<{ id: string; name: string }> {
      return http.patch<{ id: string; name: string }>(`/api/v1/config-profiles/${id}`, {
        body: profilePayload(input),
      });
    },
    async deleteProfile(id: string): Promise<void> {
      await http.delete(`/api/v1/config-profiles/${id}`);
    },
    async driftEvents(clusterId?: string): Promise<DriftEvent[]> {
      if (!clusterId) {
        // [K1] No all-clusters aggregate endpoint; fan out per cluster in
        // parallel. TODO: replace with a single aggregate list endpoint when
        // the backend provides one.
        const clusters = await apiClient.clusters.list();
        const all = await Promise.all(
          clusters.map((c) =>
            http
              .get<DriftEvent[]>(`/api/v1/clusters/${c.id}/drift-events`)
              .catch(() => [] as DriftEvent[]),
          ),
        );
        return all.flat();
      }
      return http.get<DriftEvent[]>(`/api/v1/clusters/${clusterId}/drift-events`);
    },
    async resolveDrift(id: string): Promise<DriftEvent | null> {
      // Backend needs (clusterId, did) — find which cluster owns this drift.
      const evt = await findDriftCluster(id);
      if (!evt) return null;
      try {
        return await http.post<DriftEvent>(
          `/api/v1/clusters/${evt.clusterId}/drift-events/${id}/resolve`,
          { body: { action: 'adopt' } },
        );
      } catch (e) {
        if (e instanceof ApiError && e.status === 404) return null;
        throw e;
      }
    },
    async ignoreFinding(
      clusterId: string,
      findingId: string,
      justification: string,
    ): Promise<Finding> {
      return http.patch<Finding>(`/api/v1/clusters/${clusterId}/findings/${findingId}`, {
        body: { status: 'ignored', note: justification },
      });
    },
    async triggerAudit(clusterId: string): Promise<Finding[]> {
      // Synchronous: backend connects to the cluster's primary, pulls
      // pg_settings, runs every advisor rule, and returns the refreshed
      // findings list. Caller can replace local state with the result.
      return http.post<Finding[]>(`/api/v1/clusters/${clusterId}/configuration/audit`);
    },
    async advisorRules(): Promise<AdvisorRule[]> {
      return http.get<AdvisorRule[]>('/api/v1/configuration/advisor/rules');
    },
    async score(clusterId: string): Promise<ConfigHealthScore> {
      return http.get<ConfigHealthScore>(`/api/v1/clusters/${clusterId}/configuration/score`);
    },
    // Fetches the latest agent-reported snapshot. Returns null when the
    // agent has not reported yet (no enrolled primary, or the configadvisor
    // sweep hasn't run); callers fall back to a "no snapshot yet" state
    // rather than synthesizing values from the policy.
    async effectiveConfig(clusterId: string): Promise<EffectiveConfigSnapshot | null> {
      return getOrNull<EffectiveConfigSnapshot>(
        `/api/v1/clusters/${clusterId}/configuration/effective`,
      );
    },
  },

  // --------------------------------------------------------------------------
  // EPIC-BE-10 — compliance + audit + bundles
  // --------------------------------------------------------------------------
  compliance: {
    async attestations(clusterId?: string): Promise<Attestation[]> {
      // The backend stores one attestation row per successful L2+
      // verification; this endpoint projects them for the compliance
      // dashboard. `clusterId` scopes to a single cluster server-side so
      // the UI doesn't have to load every cluster's history.
      const out = await http.get<Attestation[]>('/api/v1/compliance/attestations', {
        query: { clusterId: clusterId ?? undefined },
      });
      return out ?? [];
    },
    async auditLog(): Promise<AuditEntry[]> {
      const r = await http.get<{ data: AuditEntry[] }>('/api/v1/audit-log', {
        query: { limit: 200 },
      });
      return unwrapPage(r);
    },
    async agentEvents(clusterId?: string, limit = 200): Promise<AgentEvent[]> {
      // gRPC control-plane lifecycle log (agent connect/disconnect, auth
      // failures, command outcomes) — plain array, newest first.
      const out = await http.get<AgentEvent[]>('/api/v1/agent-events', {
        query: { clusterId: clusterId ?? undefined, limit },
      });
      return out ?? [];
    },
    async auditLogByCluster(clusterId: string, limit = 200): Promise<AuditEntry[]> {
      const r = await http.get<{ data: AuditEntry[] }>('/api/v1/audit-log', {
        query: { resource_type: 'cluster', limit },
      });
      return unwrapPage(r).filter((e) => e.resourceId === clusterId);
    },
    async controls(
      framework?: ComplianceFramework,
      clusterId?: string,
    ): Promise<ComplianceControl[]> {
      // `clusterId` scopes evaluation rows to that cluster (with global
      // fallback). Required for the per-cluster compliance drawer to
      // surface this cluster's evidence — without it the backend returns
      // whichever cluster's row was inserted last.
      return http.get<ComplianceControl[]>('/api/v1/compliance/controls', {
        query: { framework: framework ?? undefined, clusterId: clusterId ?? undefined },
      });
    },
    /**
     * Re-runs every registered evaluator and persists the refreshed
     * status/freshness for each control. The UI calls this before
     * reading controls/matrix when the user explicitly refreshes the
     * compliance page — without it, a freshly-completed L2 verification
     * would not flip the L2-coverage control to "fresh" until the next
     * scheduled evaluator sweep.
     *
     * Returns the refreshed control list so callers can avoid a
     * separate `controls()` round-trip.
     */
    async evaluate(
      framework?: ComplianceFramework,
      clusterId?: string,
    ): Promise<ComplianceControl[]> {
      return http.post<ComplianceControl[]>('/api/v1/compliance/evaluate', {
        query: { framework: framework ?? undefined, clusterId: clusterId ?? undefined },
      });
    },
    async gaps(framework?: ComplianceFramework): Promise<ComplianceGap[]> {
      const r = await http.get<{ data: ComplianceGap[] }>('/api/v1/compliance/gaps');
      const all = unwrapPage(r);
      return framework ? all.filter((g) => g.framework === framework) : all;
    },
    async history(days = 90, clusterId?: string): Promise<ComplianceHistoryDay[]> {
      return http.get<ComplianceHistoryDay[]>('/api/v1/compliance/history', {
        query: { days, clusterId: clusterId ?? undefined },
      });
    },
    async ticker(_limit = 25): Promise<ComplianceTickerEvent[]> {
      return http.get<ComplianceTickerEvent[]>('/api/v1/compliance/ticker');
    },
    async matrix(framework?: ComplianceFramework): Promise<ComplianceClusterCell[]> {
      // Real backend projection of compliance_evaluations: one row per
      // (cluster, control) with the latest persisted status. Global
      // evaluators (fleet-wide controls) are fanned out across active
      // clusters server-side so the UI never sees gaps.
      const cells = await http.get<
        Array<{
          clusterId: string;
          controlId: string;
          framework: string;
          status: ComplianceClusterCell['status'];
          evidenceFreshness: string;
          evidenceUpdatedAt: string | null;
        }>
      >('/api/v1/compliance/matrix', {
        query: { framework: framework ?? undefined },
      });
      return cells.map((c) => ({
        clusterId: c.clusterId,
        controlId: c.controlId,
        status: c.status,
      }));
    },
    async waiveGap(
      gapId: string,
      input: { reason: string; grantedBy: string; expiresInDays: number },
    ): Promise<{ ok: boolean; reason?: string; gap?: ComplianceGap }> {
      try {
        const gaps = unwrapPage(
          await http.get<{ data: ComplianceGap[] }>('/api/v1/compliance/gaps'),
        );
        const gap = gaps.find((g) => g.id === gapId);
        if (!gap) return { ok: false, reason: 'Gap not found.' };
        if (!input.reason.trim()) return { ok: false, reason: 'A reason is required.' };
        const expiresAt = new Date(Date.now() + input.expiresInDays * 86400_000).toISOString();
        await http.post(`/api/v1/compliance/controls/${gap.controlId}/waiver`, {
          body: { reason: input.reason.trim(), expiresAt, clusterId: null },
        });
        return { ok: true, gap };
      } catch (e) {
        return { ok: false, reason: e instanceof ApiError ? e.message : (e as Error).message };
      }
    },
    // waiveControl persists a waiver keyed on the control (optionally
    // cluster-scoped). Used for cluster-only divergences that have no
    // materialized global gap row — previously those faked a success toast
    // and persisted nothing.
    async waiveControl(
      controlId: string,
      clusterId: string | null,
      input: { reason: string; grantedBy: string; expiresInDays: number },
    ): Promise<{ ok: boolean; reason?: string }> {
      try {
        if (!input.reason.trim()) return { ok: false, reason: 'A reason is required.' };
        const expiresAt = new Date(Date.now() + input.expiresInDays * 86400_000).toISOString();
        await http.post(`/api/v1/compliance/controls/${controlId}/waiver`, {
          body: { reason: input.reason.trim(), expiresAt, clusterId },
        });
        return { ok: true };
      } catch (e) {
        return { ok: false, reason: e instanceof ApiError ? e.message : (e as Error).message };
      }
    },
    async snoozeGap(gapId: string, days: number): Promise<{ ok: boolean; gap?: ComplianceGap }> {
      try {
        const until = new Date(Date.now() + days * 86400_000).toISOString();
        await http.patch(`/api/v1/compliance/gaps/${gapId}`, {
          body: { snoozedUntil: until },
        });
        return { ok: true };
      } catch {
        return { ok: false };
      }
    },
    async previewBundle(input: {
      framework: ComplianceFramework | 'all';
      period: string;
      clusterId?: string;
    }): Promise<BundleManifest> {
      // Generate is the only operation: the backend produces the manifest
      // synchronously. UI semantics treat preview = generate-without-share.
      return apiClient.compliance.generateBundle({ ...input, withShareToken: false });
    },
    async generateBundle(input: {
      framework: ComplianceFramework | 'all';
      period: string;
      clusterId?: string;
      withShareToken?: boolean;
    }): Promise<BundleManifest> {
      // [K5] Forward `withShareToken` so the backend actually mints a share
      // token (the returned `shareToken` was always null before, leaving the
      // share-token UI path inert).
      return http.post<BundleManifest>('/api/v1/compliance/bundles', {
        body: {
          framework: input.framework === 'all' ? undefined : input.framework,
          period: input.period,
          clusterId: input.clusterId ?? null,
          withShareToken: input.withShareToken ?? false,
        },
      });
    },
  },

  // --------------------------------------------------------------------------
  // EPIC-BE-10 — team management
  // --------------------------------------------------------------------------
  team: {
    async list(): Promise<TeamMember[]> {
      return http.get<TeamMember[]>('/api/v1/team/members');
    },
    async listInvites(): Promise<TeamInvite[]> {
      return http.get<TeamInvite[]>('/api/v1/team/invites');
    },
    async inviteCreate(input: {
      email: string;
      role: TeamRole;
      invitedBy: string;
    }): Promise<{ ok: boolean; reason?: string; invite?: TeamInvite; tokenOnce?: string }> {
      try {
        const r = await http.post<{ id: string; token: string; email: string }>(
          '/api/v1/team/invites',
          { body: { email: input.email, role: input.role } },
        );
        const invite: TeamInvite = {
          id: r.id,
          email: r.email,
          role: input.role,
          status: 'pending',
          invitedBy: input.invitedBy,
          invitedAt: new Date().toISOString(),
          expiresAt: new Date(Date.now() + 7 * 86400_000).toISOString(),
          tokenMasked: r.token.slice(0, 8) + '…',
        };
        return { ok: true, invite, tokenOnce: r.token };
      } catch (e) {
        return { ok: false, reason: e instanceof ApiError ? e.message : (e as Error).message };
      }
    },
    async inviteRevoke(id: string) {
      return softCall(() => http.delete(`/api/v1/team/invites/${id}`));
    },
    async updateRole(memberId: string, role: TeamRole, _actor: string) {
      try {
        const m = await http.patch<TeamMember>(`/api/v1/team/members/${memberId}`, {
          body: { role },
        });
        return { ok: true, member: m };
      } catch (e) {
        if (e instanceof ApiError) return { ok: false, reason: e.message };
        return { ok: false, reason: (e as Error).message };
      }
    },
    async setStatus(memberId: string, status: 'active' | 'suspended', _actor: string) {
      try {
        const m = await http.patch<TeamMember>(`/api/v1/team/members/${memberId}`, {
          body: { status },
        });
        return { ok: true, member: m };
      } catch (e) {
        if (e instanceof ApiError) return { ok: false, reason: e.message };
        return { ok: false, reason: (e as Error).message };
      }
    },
    async remove(memberId: string, _actor: string) {
      return softCall(() => http.delete(`/api/v1/team/members/${memberId}`));
    },
  },

  // --------------------------------------------------------------------------
  // Master-key seal management (migration 0027 / phase BE-seal).
  // --------------------------------------------------------------------------
  seal: {
    async status(): Promise<{
      state: 'uninitialized' | 'sealed' | 'unsealed' | 'unknown';
      activeVersion: number;
      versions: Array<{
        version: number;
        status: 'active' | 'retired' | 'compromised' | 'purged';
        createdAt: string;
        createdBy?: string;
        retiredAt?: string;
        purgedAt?: string;
        reason?: string;
      }>;
    }> {
      return http.get('/api/v1/seal/status');
    },
    async init(password: string): Promise<void> {
      await http.post('/api/v1/seal/init', { body: { password } });
    },
    async unseal(password: string): Promise<void> {
      await http.post('/api/v1/seal/unseal', { body: { password } });
    },
    async seal(): Promise<void> {
      await http.post('/api/v1/seal/seal');
    },
    async beginRotate(reason: string): Promise<{ rotationId: string; approvalId: string }> {
      return http.post('/api/v1/master-keys/rotate', { body: { reason } });
    },
    async beginRevoke(reason: string): Promise<{ rotationId: string; approvalId: string }> {
      return http.post('/api/v1/master-keys/revoke', { body: { reason } });
    },
    async executeRotation(id: string, password: string): Promise<void> {
      await http.post(`/api/v1/master-keys/rotations/${id}/execute`, { body: { password } });
    },
    async getRotation(id: string): Promise<{
      id: string;
      fromVersion: number;
      toVersion?: number;
      kind: 'rotate' | 'revoke';
      state: 'pending' | 'approved' | 'running' | 'completed' | 'failed' | 'cancelled';
      initiatedBy: string;
      approvalId?: string;
      reason?: string;
      totalBlobs: number;
      doneBlobs: number;
      lastError?: string;
      startedAt: string;
      approvedAt?: string;
      finishedAt?: string;
    }> {
      return http.get(`/api/v1/master-keys/rotations/${id}`);
    },
    async listRotations() {
      return http.get<
        Array<{
          id: string;
          fromVersion: number;
          toVersion?: number;
          kind: 'rotate' | 'revoke';
          state: string;
          initiatedBy: string;
          reason?: string;
          totalBlobs: number;
          doneBlobs: number;
          startedAt: string;
          finishedAt?: string;
        }>
      >('/api/v1/master-keys/rotations');
    },
  },

  // --------------------------------------------------------------------------
  // Internal-CA rollover / revoke (migration 0028 / EPIC-BE-13).
  // --------------------------------------------------------------------------
  pkiCA: {
    async list(): Promise<
      Array<{
        id: string;
        status: 'active' | 'pending' | 'retiring' | 'retired' | 'compromised' | 'purged';
        subjectCn?: string;
        fingerprint?: string;
        notBefore?: string;
        notAfter?: string;
        createdAt: string;
      }>
    > {
      return http.get('/api/v1/pki/ca');
    },
    async beginRollover(reason: string): Promise<{ rotationId: string; approvalId: string }> {
      return http.post('/api/v1/pki/ca/rollover', { body: { reason } });
    },
    async beginRevoke(reason: string): Promise<{ rotationId: string; approvalId: string }> {
      return http.post('/api/v1/pki/ca/revoke', { body: { reason } });
    },
    async executeRotation(id: string, trustWindowSeconds?: number): Promise<void> {
      await http.post(`/api/v1/pki/ca/rotations/${id}/execute`, {
        body: trustWindowSeconds ? { trustWindowSeconds } : {},
      });
    },
    async cancelRotation(id: string, reason: string): Promise<void> {
      await http.post(`/api/v1/pki/ca/rotations/${id}/cancel`, {
        body: { reason },
      });
    },
    async listRotations(): Promise<CARotation[]> {
      return http.get('/api/v1/pki/ca/rotations');
    },
  },

  approvals: {
    async listPending(): Promise<ApprovalRequest[]> {
      return http.get<ApprovalRequest[]>('/api/v1/approvals?pending=me');
    },
    async decide(
      id: string,
      decision: 'approve' | 'reject',
      note?: string,
    ): Promise<ApprovalRequest> {
      return http.post<ApprovalRequest>(`/api/v1/approvals/${id}/decide`, {
        body: { decision, ...(note ? { note } : {}) },
      });
    },
  },
};

export interface ApprovalRequestDecision {
  approver: string;
  decision: 'approve' | 'reject';
  decidedAt: string;
}

export interface ApprovalRequest {
  id: string;
  resourceType: string;
  resourceId: string;
  requiredCount: number;
  currentCount?: number;
  requestedBy?: string;
  requestedAt: string;
  status: 'pending' | 'granted' | 'rejected' | 'expired';
  expiresAt?: string | null;
  approvals?: ApprovalRequestDecision[];
}

export interface CARotation {
  id: string;
  fromCaId: string;
  toCaId?: string;
  kind: 'rollover' | 'revoke';
  state:
    | 'pending'
    | 'approved'
    | 'minted'
    | 'propagating'
    | 'flipped'
    | 'reissuing'
    | 'completed'
    | 'failed'
    | 'cancelled';
  initiatedBy: string;
  approvalId?: string;
  reason?: string;
  trustWindowUntil?: string;
  propagationDeadline?: string;
  totalAgents: number;
  propagatedAgents: number;
  reissuedAgents: number;
  lastError?: string;
  startedAt: string;
  approvedAt?: string;
  flippedAt?: string;
  finishedAt?: string;
}

// findDriftCluster looks up which cluster a drift event belongs to. Used to
// route the resolve call.
async function findDriftCluster(driftId: string): Promise<{ clusterId: string } | null> {
  const clusters = await apiClient.clusters.list();
  // Fan the per-cluster drift lookups out concurrently instead of awaiting
  // them one at a time (was O(clusters) sequential round-trips).
  const matches = await Promise.all(
    clusters.map((c) =>
      http
        .get<DriftEvent[]>(`/api/v1/clusters/${c.id}/drift-events`)
        .then((events) => (events.some((d) => d.id === driftId) ? c.id : null))
        .catch(() => null),
    ),
  );
  const clusterId = matches.find((id) => id !== null);
  return clusterId ? { clusterId } : null;
}

// profilePayload maps the UI's flat profile shape to the backend's
// templated JSON; shared by createProfile + updateProfile so they can't
// drift.
function profilePayload(input: {
  name: string;
  workload: string;
  description: string;
  fullSchedule: string;
  deltaSchedule?: string | null;
  retentionDays: number;
  retentionMinFulls: number;
  compression: 'zstd' | 'lz4' | 'none';
}): Record<string, unknown> {
  return {
    name: input.name,
    workload: input.workload,
    description: input.description,
    walgTemplate: { compression: input.compression },
    postgresTemplate: {},
    scheduleTemplate: {
      full: input.fullSchedule,
      ...(input.deltaSchedule ? { delta: input.deltaSchedule } : {}),
    },
    retentionTemplate: {
      days: input.retentionDays,
      minFulls: input.retentionMinFulls,
    },
  };
}
