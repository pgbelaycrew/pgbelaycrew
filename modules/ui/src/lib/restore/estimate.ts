// SPDX-License-Identifier: AGPL-3.0-or-later
import type { BackupRun, Cluster, RestoreIntent, RestoreTargetType } from '$lib/domain';

export interface RestoreEstimate {
  /** Total seconds for the full restore (fetch + apply WAL + verify + stand-up). */
  seconds: number;
  /** Bytes to fetch from object storage. */
  fetchBytes: number;
  /** WAL segments to replay between the chosen base and the target. */
  walSegments: number;
  /** RPO loss between the target moment and `now`. Negative if target is in the future. */
  rpoSeconds: number;
  /** Disk required at the destination (sandbox or prod). */
  diskBytes: number;
  /** Sample size used to derive the seconds figure (0 → fallback heuristic). */
  samples: number;
}

export interface RestoreEstimateInput {
  cluster: Cluster;
  backups: BackupRun[];
  intent: RestoreIntent;
  targetType: RestoreTargetType;
  targetLsn: string | null;
  targetTime: string | null;
}

const FETCH_BYTES_PER_SEC = 100_000_000; // 100 MB/s — typical S3 single-stream throughput
const WAL_REPLAY_PER_SEC = 8; // segments / second on a warm replica
const VERIFY_FIXED_SEC = 90;
const STAND_UP_FIXED_SEC = 60;
// [K9] Seconds of activity that produce one 16 MB WAL segment on a busy OLTP
// cluster (~1 segment/minute). Named so the value and its describing comment
// can't drift apart again (was a bare `90` under a "per minute"/60s comment).
const SECONDS_PER_WAL_SEGMENT = 60;

// Pick the most recent successful full backup that completed at or before the
// target moment. For LSN targets we fall back to the latest full since LSN
// comparison requires server-side state we don't have client-side.
function pickBaseBackup(input: RestoreEstimateInput): BackupRun | null {
  const fulls = input.backups
    .filter(
      (b) =>
        b.clusterId === input.cluster.id &&
        b.type === 'full' &&
        b.status === 'success' &&
        b.completedAt !== null,
    )
    .sort((a, b) => (b.completedAt ?? '').localeCompare(a.completedAt ?? ''));
  if (fulls.length === 0) return null;
  if (input.targetType === 'time' && input.targetTime) {
    const targetMs = new Date(input.targetTime).getTime();
    const before = fulls.find((b) => new Date(b.completedAt as string).getTime() <= targetMs);
    if (before) return before;
  }
  return fulls[0] ?? null;
}

function targetMoment(input: RestoreEstimateInput, base: BackupRun | null): number {
  if (input.targetType === 'time' && input.targetTime) {
    return new Date(input.targetTime).getTime();
  }
  if (input.targetType === 'latest') {
    return Date.now();
  }
  // For 'lsn' / 'name' we approximate: assume the target is recent (somewhere
  // between base completion and now). Pick the midpoint so the RPO/WAL count
  // both remain plausible; the wizard surfaces the assumption.
  if (base?.completedAt) {
    return (new Date(base.completedAt).getTime() + Date.now()) / 2;
  }
  return Date.now();
}

export function estimateRestore(input: RestoreEstimateInput): RestoreEstimate {
  const base = pickBaseBackup(input);
  const fetchBytes = base?.sizeBytes ?? input.cluster.sizeBytes;
  const fetchSeconds = Math.max(30, Math.round(fetchBytes / FETCH_BYTES_PER_SEC));

  const baseEnd = base?.completedAt ? new Date(base.completedAt).getTime() : Date.now();
  const targetMs = targetMoment(input, base);
  const walWindow = Math.max(0, targetMs - baseEnd);
  // Postgres 16 produces ~1 WAL segment per minute on a busy OLTP cluster.
  const expectedSegments = Math.round(walWindow / 1000 / SECONDS_PER_WAL_SEGMENT);
  const walSegments = Math.max(0, Math.min(expectedSegments, 50_000));
  const walSeconds = Math.round(walSegments / WAL_REPLAY_PER_SEC);

  const seconds = fetchSeconds + walSeconds + VERIFY_FIXED_SEC + STAND_UP_FIXED_SEC;

  const rpoSeconds = Math.round((Date.now() - targetMs) / 1000);

  // Disk: full size + headroom for WAL replay (~10%). For sandbox we also need
  // tablespace temp; same magnitude.
  const diskBytes = Math.round(fetchBytes * 1.15);

  return {
    seconds,
    fetchBytes,
    walSegments,
    rpoSeconds,
    diskBytes,
    samples: base ? 1 : 0,
  };
}
