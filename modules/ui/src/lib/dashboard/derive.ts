// SPDX-License-Identifier: AGPL-3.0-or-later
// Pure derivation helpers for the operator dashboard. Kept out of the
// route file so the math is unit-testable and so the page stays thin.
//
// Time bucketing uses the *local* day boundary (midnight on the host
// reading the dashboard) so an operator's "yesterday" matches their
// timezone, not UTC. Series are returned oldest → newest.

import type {
  BackupRun,
  Cluster,
  ComplianceGap,
  Finding,
  RestoreRun,
  StorageBackend,
  VerificationRun,
} from '$lib/domain';

const DAY_MS = 24 * 60 * 60 * 1000;

/** Local-day key, e.g. 2026-05-07. Stable across DST shifts (date-only). */
export function dayKey(d: Date): string {
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
}

/** Build the trailing window of day keys, oldest → newest. */
export function lastNDays(n: number, now = new Date()): string[] {
  const out: string[] = [];
  // Anchor at local midnight to avoid duplicate days when crossing midnight.
  const anchor = new Date(now);
  anchor.setHours(0, 0, 0, 0);
  for (let i = n - 1; i >= 0; i--) {
    const d = new Date(anchor);
    d.setDate(anchor.getDate() - i);
    out.push(dayKey(d));
  }
  return out;
}

function bucketByDay<T>(items: T[], at: (t: T) => string | null | undefined): Map<string, T[]> {
  const m = new Map<string, T[]>();
  for (const it of items) {
    const ts = at(it);
    if (!ts) continue;
    const t = new Date(ts);
    if (Number.isNaN(t.getTime())) continue;
    const k = dayKey(t);
    const bucket = m.get(k) ?? [];
    bucket.push(it);
    m.set(k, bucket);
  }
  return m;
}

/** Backup success ratio per day (0..1). Days with zero attempts → null. */
export function backupSuccessRatioByDay(
  backups: BackupRun[],
  days = 14,
  now = new Date(),
): Array<number | null> {
  const buckets = bucketByDay(backups, (b) => b.startedAt);
  return lastNDays(days, now).map((k) => {
    const day = buckets.get(k) ?? [];
    if (day.length === 0) return null;
    const ok = day.filter((b) => b.status === 'success').length;
    return ok / day.length;
  });
}

/** Verification success rate per day (0..1). Days with zero runs → null. */
export function verificationSuccessRateByDay(
  verifs: VerificationRun[],
  days = 14,
  now = new Date(),
): Array<number | null> {
  const buckets = bucketByDay(verifs, (v) => v.startedAt);
  return lastNDays(days, now).map((k) => {
    const day = buckets.get(k) ?? [];
    if (day.length === 0) return null;
    const ok = day.filter((v) => v.status === 'success').length;
    return ok / day.length;
  });
}

/**
 * Findings detected per day — proxy for the open-alerts trend. We have no
 * resolution timestamp on the wire, so this is "incoming volume", not the
 * derivative of the open-set. Still meaningful for operator triage.
 */
export function findingsDetectedByDay(findings: Finding[], days = 14, now = new Date()): number[] {
  const buckets = bucketByDay(findings, (f) => f.detectedAt);
  return lastNDays(days, now).map((k) => buckets.get(k)?.length ?? 0);
}

/** Replace nulls with the last seen value, then a 0 fallback. Sparkline-friendly. */
export function fillForward(series: Array<number | null>): number[] {
  let last = 0;
  const out: number[] = [];
  for (const v of series) {
    if (v == null) {
      out.push(last);
    } else {
      last = v;
      out.push(v);
    }
  }
  return out;
}

// =============================================================================
// Backup heatmap
// =============================================================================

export type HeatCell = 'success' | 'failed' | 'running' | 'none' | 'pre-creation';

export interface HeatmapRow {
  cluster: Cluster;
  cells: HeatCell[];
}

/**
 * Per-cluster × per-day backup status. "Best status wins" within a day
 * (success > running > failed > none). Days before the cluster's
 * `createdAt` are flagged as 'pre-creation' so they render as blank.
 */
export function buildBackupHeatmap(
  clusters: Cluster[],
  backups: BackupRun[],
  days = 14,
  now = new Date(),
): HeatmapRow[] {
  const window = lastNDays(days, now);
  const byCluster = new Map<string, BackupRun[]>();
  for (const b of backups) {
    const arr = byCluster.get(b.clusterId) ?? [];
    arr.push(b);
    byCluster.set(b.clusterId, arr);
  }

  return clusters.map((cluster) => {
    const cBackups = byCluster.get(cluster.id) ?? [];
    const buckets = bucketByDay(cBackups, (b) => b.startedAt);
    const created = new Date(cluster.createdAt);
    const cells: HeatCell[] = window.map((k) => {
      // Compare on day boundary, not exact time. A cell spans
      // [dayStart, dayStart+DAY_MS); the cluster's own creation day must
      // render as a real cell, so a day is 'pre-creation' only when the
      // cluster was created on a strictly later day — i.e. `created` lands at
      // or after this cell's end. The previous `> dayStart + DAY_MS` (K9)
      // over-extended by a full day, blanking the creation day itself.
      const dayStart = new Date(`${k}T00:00:00`);
      if (created.getTime() >= dayStart.getTime() + DAY_MS) return 'pre-creation';
      const day = buckets.get(k) ?? [];
      if (day.length === 0) return 'none';
      if (day.some((b) => b.status === 'success')) return 'success';
      if (day.some((b) => b.status === 'running' || b.status === 'queued')) return 'running';
      if (day.some((b) => b.status === 'failed')) return 'failed';
      return 'none';
    });
    return { cluster, cells };
  });
}

// =============================================================================
// Attention panel — surface only items the operator can act on.
// =============================================================================

export type AttentionSeverity = 'critical' | 'warning' | 'info';

export interface AttentionItem {
  id: string;
  severity: AttentionSeverity;
  title: string;
  detail: string;
  href: string;
  count: number;
}

/** Backup window already past `nextBackupAt` and no successful backup since. */
function missedBackup(c: Cluster, nowMs: number): boolean {
  if (!c.nextBackupAt) return false;
  const next = new Date(c.nextBackupAt).getTime();
  if (Number.isNaN(next) || next > nowMs) return false;
  // Grace window: nextBackupAt is a *target*, not an SLA. Only flag when it's
  // been missed by more than one full schedule period (heuristic: 6h).
  return nowMs - next > 6 * 60 * 60 * 1000;
}

export function buildAttentionItems(input: {
  clusters: Cluster[];
  backups: BackupRun[];
  verifs: VerificationRun[];
  findings: Finding[];
  storageBackends: StorageBackend[];
  restores: RestoreRun[];
  gaps: ComplianceGap[];
  now?: Date;
}): AttentionItem[] {
  const now = input.now ?? new Date();
  const nowMs = now.getTime();
  const items: AttentionItem[] = [];

  // 1. Storage backend health — most blast-radius. A degraded bucket can
  //    silently break every backup downstream of it.
  const badStorage = input.storageBackends.filter(
    (s) => s.status === 'inaccessible' || s.status === 'degraded',
  );
  if (badStorage.length > 0) {
    const inaccessible = badStorage.filter((s) => s.status === 'inaccessible').length;
    items.push({
      id: 'storage',
      severity: inaccessible > 0 ? 'critical' : 'warning',
      title: `${badStorage.length} storage backend${badStorage.length === 1 ? '' : 's'} unhealthy`,
      detail: badStorage
        .slice(0, 3)
        .map((s) => `${s.name} (${s.status})`)
        .join(', '),
      href: '/storage-backends',
      count: badStorage.length,
    });
  }

  // 2. Missed backup window — grouped, not per-cluster, so the panel doesn't
  //    explode on a fleet incident.
  const missed = input.clusters.filter((c) => missedBackup(c, nowMs));
  if (missed.length > 0) {
    items.push({
      id: 'missed-backups',
      severity: missed.some((c) => c.criticality === 'critical') ? 'critical' : 'warning',
      title: `${missed.length} cluster${missed.length === 1 ? '' : 's'} missed the backup window`,
      detail: missed
        .slice(0, 3)
        .map((c) => c.name)
        .join(', '),
      href: '/clusters',
      count: missed.length,
    });
  }

  // 3. RPO/RTO target breach.
  const rpoBreach = input.clusters.filter(
    (c) =>
      c.rpoMeasuredSeconds !== null &&
      c.rpoTargetSeconds > 0 &&
      c.rpoMeasuredSeconds > c.rpoTargetSeconds,
  );
  const rtoBreach = input.clusters.filter(
    (c) =>
      c.rtoMeasuredSeconds !== null &&
      c.rtoTargetSeconds > 0 &&
      c.rtoMeasuredSeconds > c.rtoTargetSeconds,
  );
  const slaBreach = Array.from(new Set([...rpoBreach, ...rtoBreach]));
  if (slaBreach.length > 0) {
    items.push({
      id: 'sla-breach',
      severity: slaBreach.some((c) => c.criticality === 'critical') ? 'critical' : 'warning',
      title: `${slaBreach.length} cluster${slaBreach.length === 1 ? '' : 's'} over RPO/RTO target`,
      detail: slaBreach
        .slice(0, 3)
        .map((c) => c.name)
        .join(', '),
      href: '/clusters',
      count: slaBreach.length,
    });
  }

  // 4. Open critical findings.
  const critFindings = input.findings.filter(
    (f) => f.severity === 'critical' && f.status === 'open',
  );
  if (critFindings.length > 0) {
    items.push({
      id: 'findings',
      severity: 'critical',
      title: `${critFindings.length} critical configuration finding${
        critFindings.length === 1 ? '' : 's'
      }`,
      detail: critFindings
        .slice(0, 3)
        .map((f) => f.code)
        .join(', '),
      href: '/configuration',
      count: critFindings.length,
    });
  }

  // 5. Verification stale (no run in the last 14 days, or never).
  const lastVerifByCluster = new Map<string, number>();
  for (const v of input.verifs) {
    const t = new Date(v.startedAt).getTime();
    if (Number.isNaN(t)) continue;
    const prev = lastVerifByCluster.get(v.clusterId);
    if (prev === undefined || t > prev) lastVerifByCluster.set(v.clusterId, t);
  }
  const STALE_MS = 14 * DAY_MS;
  const stale = input.clusters.filter((c) => {
    const last = lastVerifByCluster.get(c.id);
    return last === undefined || nowMs - last > STALE_MS;
  });
  if (stale.length > 0) {
    items.push({
      id: 'verif-stale',
      severity: stale.some((c) => c.criticality === 'critical') ? 'warning' : 'info',
      title: `${stale.length} cluster${stale.length === 1 ? '' : 's'} verified > 14 days ago`,
      detail: stale
        .slice(0, 3)
        .map((c) => c.name)
        .join(', '),
      href: '/verifications',
      count: stale.length,
    });
  }

  // 6. Pending restore approvals — destructive and time-sensitive.
  const pendingRestores = input.restores.filter((r) => r.status === 'awaiting-approval');
  if (pendingRestores.length > 0) {
    items.push({
      id: 'restore-approvals',
      severity: 'warning',
      title: `${pendingRestores.length} restore${
        pendingRestores.length === 1 ? '' : 's'
      } awaiting approval`,
      detail: pendingRestores
        .slice(0, 3)
        .map((r) => r.id.slice(0, 8))
        .join(', '),
      href: '/clusters',
      count: pendingRestores.length,
    });
  }

  // 7. Open critical compliance gaps. The compliance domain has its own
  //    severity scale (critical/high/medium/low), surface only critical here.
  const critGaps = input.gaps.filter((g) => g.severity === 'critical' && !g.snoozedUntil);
  if (critGaps.length > 0) {
    items.push({
      id: 'compliance-gaps',
      severity: 'critical',
      title: `${critGaps.length} critical compliance gap${critGaps.length === 1 ? '' : 's'}`,
      detail: Array.from(new Set(critGaps.map((g) => g.framework)))
        .slice(0, 4)
        .join(', '),
      href: '/verifications',
      count: critGaps.length,
    });
  }

  // Severity-first ordering: critical > warning > info, then count desc.
  const rank: Record<AttentionSeverity, number> = { critical: 0, warning: 1, info: 2 };
  items.sort((a, b) => rank[a.severity] - rank[b.severity] || b.count - a.count);
  return items;
}

// =============================================================================
// Audit anomaly filter — drop high-volume info-level events.
// =============================================================================

const ANOMALY_ACTIONS = new Set<string>([
  'verification.failed',
  'restore.start',
  'restore.aborted',
  'cluster.deleted',
  'agent.revoked',
  'config.drift.resolved',
  'storage.rotated',
  'backup.deleted',
  'restore-point.expired',
  'team.member.removed',
  'team.member.suspended',
]);

export function isAnomaly(entry: { action: string; status: string }): boolean {
  if (entry.status === 'failure') return true;
  return ANOMALY_ACTIONS.has(entry.action);
}
