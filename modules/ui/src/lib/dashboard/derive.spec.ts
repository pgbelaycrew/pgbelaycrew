// SPDX-License-Identifier: AGPL-3.0-or-later
import { describe, it, expect } from 'vitest';
import {
  backupSuccessRatioByDay,
  buildAttentionItems,
  buildBackupHeatmap,
  fillForward,
  findingsDetectedByDay,
  isAnomaly,
  lastNDays,
  verificationSuccessRateByDay,
} from './derive';
import type {
  BackupRun,
  Cluster,
  ComplianceGap,
  Finding,
  RestoreRun,
  StorageBackend,
  VerificationRun,
} from '$lib/domain';

const NOW = new Date('2026-05-07T12:00:00');

function makeCluster(overrides: Partial<Cluster> = {}): Cluster {
  return {
    id: 'c1',
    name: 'cluster-1',
    description: '',
    criticality: 'medium',
    pgVersion: '16',
    extensions: [],
    sizeBytes: 0,
    storageBackendId: 's1',
    schedule: '0 * * * *',
    rtoTargetSeconds: 300,
    rpoTargetSeconds: 60,
    rtoMeasuredSeconds: null,
    rpoMeasuredSeconds: null,
    health: 'healthy',
    lastBackupAt: null,
    nextBackupAt: null,
    createdAt: '2026-01-01T00:00:00Z',
    pendingDeletion: null,
    walgManagedBy: 'console',
    ...overrides,
  };
}

function makeBackup(overrides: Partial<BackupRun> = {}): BackupRun {
  return {
    id: 'b1',
    clusterId: 'c1',
    type: 'full',
    status: 'success',
    startedAt: NOW.toISOString(),
    completedAt: NOW.toISOString(),
    durationSeconds: 60,
    sizeBytes: 1024,
    lsnStart: '0/0',
    lsnEnd: '0/100',
    walgBackupName: 'b',
    sha256: 'x',
    storageBackendId: 's1',
    ...overrides,
  };
}

describe('lastNDays', () => {
  it('returns N consecutive day keys ending today', () => {
    const days = lastNDays(3, NOW);
    expect(days).toHaveLength(3);
    expect(days[2]).toBe('2026-05-07');
    expect(days[1]).toBe('2026-05-06');
    expect(days[0]).toBe('2026-05-05');
  });
});

describe('backupSuccessRatioByDay', () => {
  it('groups by day and computes success ratio', () => {
    const today = NOW.toISOString();
    const yesterday = new Date(NOW.getTime() - 24 * 3600 * 1000).toISOString();
    const out = backupSuccessRatioByDay(
      [
        makeBackup({ id: 'a', startedAt: today, status: 'success' }),
        makeBackup({ id: 'b', startedAt: today, status: 'failed' }),
        makeBackup({ id: 'c', startedAt: yesterday, status: 'success' }),
      ],
      3,
      NOW,
    );
    expect(out).toHaveLength(3);
    // [day-2, day-1, today] — day-2 has no entries.
    expect(out[0]).toBeNull();
    expect(out[1]).toBe(1);
    expect(out[2]).toBe(0.5);
  });
});

describe('verificationSuccessRateByDay', () => {
  it('returns null on empty days', () => {
    const out = verificationSuccessRateByDay([], 3, NOW);
    expect(out).toEqual([null, null, null]);
  });
});

describe('findingsDetectedByDay', () => {
  it('counts detections by local day', () => {
    const today = NOW.toISOString();
    const findings: Finding[] = [
      {
        id: 'f1',
        clusterId: 'c1',
        code: 'WALG-C001',
        severity: 'critical',
        title: '',
        description: '',
        impact: '',
        recommendation: '',
        status: 'open',
        detectedAt: today,
      },
      {
        id: 'f2',
        clusterId: 'c1',
        code: 'WALG-C002',
        severity: 'critical',
        title: '',
        description: '',
        impact: '',
        recommendation: '',
        status: 'open',
        detectedAt: today,
      },
    ];
    const out = findingsDetectedByDay(findings, 2, NOW);
    expect(out).toEqual([0, 2]);
  });
});

describe('fillForward', () => {
  it('replaces nulls with the previous value', () => {
    expect(fillForward([null, 0.5, null, 1])).toEqual([0, 0.5, 0.5, 1]);
  });
});

describe('buildBackupHeatmap', () => {
  it('marks pre-creation days, success/failed/none', () => {
    const cluster = makeCluster({ createdAt: '2026-05-06T00:00:00Z' });
    const backups = [
      makeBackup({
        startedAt: '2026-05-07T08:00:00',
        status: 'success',
      }),
    ];
    const rows = buildBackupHeatmap([cluster], backups, 3, NOW);
    expect(rows).toHaveLength(1);
    // [day-2, day-1, today] = [pre-creation, none, success]
    expect(rows[0]?.cells).toEqual(['pre-creation', 'none', 'success']);
  });

  it('blanks the day before creation, renders the creation day (K9 off-by-one)', () => {
    // Cluster created exactly at local midnight on day-1. Under the old
    // `created > dayStart + DAY_MS` guard, the day *before* creation (day-2)
    // wrongly rendered as a real cell; the corrected `>=` blanks it while the
    // creation day itself stays a real cell.
    const cluster = makeCluster({ createdAt: '2026-05-06T00:00:00' });
    const rows = buildBackupHeatmap([cluster], [], 3, NOW);
    // window [05-05, 05-06, 05-07] = [pre-creation, none, none]
    expect(rows[0]?.cells).toEqual(['pre-creation', 'none', 'none']);
  });

  it('prefers success over failed when both exist same day', () => {
    const cluster = makeCluster({ createdAt: '2025-01-01T00:00:00Z' });
    const day = '2026-05-07T10:00:00';
    const rows = buildBackupHeatmap(
      [cluster],
      [
        makeBackup({ id: 'a', startedAt: day, status: 'failed' }),
        makeBackup({ id: 'b', startedAt: day, status: 'success' }),
      ],
      1,
      NOW,
    );
    expect(rows[0]?.cells[0]).toBe('success');
  });
});

describe('buildAttentionItems', () => {
  const baseInput = {
    clusters: [] as Cluster[],
    backups: [] as BackupRun[],
    verifs: [] as VerificationRun[],
    findings: [] as Finding[],
    storageBackends: [] as StorageBackend[],
    restores: [] as RestoreRun[],
    gaps: [] as ComplianceGap[],
    now: NOW,
  };

  it('returns nothing when everything is healthy', () => {
    expect(buildAttentionItems(baseInput)).toEqual([]);
  });

  it('flags inaccessible storage as critical', () => {
    const items = buildAttentionItems({
      ...baseInput,
      storageBackends: [
        {
          id: 's1',
          name: 'primary',
          type: 's3',
          provider: 'aws',
          endpoint: '',
          region: '',
          bucket: '',
          versioning: false,
          objectLock: false,
          status: 'inaccessible',
          lastCheckedAt: NOW.toISOString(),
          clustersUsing: [],
        },
      ],
    });
    expect(items).toHaveLength(1);
    expect(items[0]?.severity).toBe('critical');
    expect(items[0]?.id).toBe('storage');
  });

  it('flags missed backup window past the grace period', () => {
    const cluster = makeCluster({
      nextBackupAt: new Date(NOW.getTime() - 8 * 3600 * 1000).toISOString(),
    });
    const items = buildAttentionItems({ ...baseInput, clusters: [cluster] });
    expect(items.find((i) => i.id === 'missed-backups')).toBeDefined();
  });

  it('does not flag a missed window inside the 6h grace', () => {
    const cluster = makeCluster({
      nextBackupAt: new Date(NOW.getTime() - 60 * 1000).toISOString(),
    });
    const items = buildAttentionItems({ ...baseInput, clusters: [cluster] });
    expect(items.find((i) => i.id === 'missed-backups')).toBeUndefined();
  });

  it('orders critical items before warnings', () => {
    const items = buildAttentionItems({
      ...baseInput,
      findings: [
        {
          id: 'f1',
          clusterId: 'c1',
          code: 'WALG-C001',
          severity: 'critical',
          title: '',
          description: '',
          impact: '',
          recommendation: '',
          status: 'open',
          detectedAt: NOW.toISOString(),
        },
      ],
      restores: [
        {
          id: 'r1',
          clusterId: 'c1',
          intent: 'restore-cluster',
          clusterMode: 'real',
          status: 'awaiting-approval',
          startedAt: NOW.toISOString(),
          completedAt: null,
          targetType: 'latest',
          targetLsn: null,
          targetTime: null,
          targetName: null,
          sandboxDriver: null,
          sandboxEndpoint: null,
          expiresAt: null,
          requestedBy: 'op',
          approvedBy: null,
          approvals: [],
          stages: [],
          abortRequested: false,
          recoveredTables: [],
          copyBackAt: null,
        },
      ],
    });
    expect(items[0]?.severity).toBe('critical');
  });
});

describe('isAnomaly', () => {
  it('keeps failures and high-signal actions', () => {
    expect(isAnomaly({ action: 'login', status: 'failure' })).toBe(true);
    expect(isAnomaly({ action: 'restore.start', status: 'success' })).toBe(true);
    expect(isAnomaly({ action: 'cluster.deleted', status: 'success' })).toBe(true);
  });
  it('drops chatty info events', () => {
    expect(isAnomaly({ action: 'login', status: 'success' })).toBe(false);
    expect(isAnomaly({ action: 'cluster.created', status: 'success' })).toBe(false);
  });
});
