// SPDX-License-Identifier: AGPL-3.0-or-later
export const restorePointsCopy = {
  list: {
    title: 'Restore points',
    empty: 'No restore points yet',
    emptyHint: 'Create a named point before any risky operation.',
    createCta: 'Create restore point',
  },
  modes: {
    light: {
      name: 'Light',
      desc:
        'pg_create_restore_point() marker only. Recovers via WAL replay — requires archive_command to be configured and shipping. ' +
        'If WAL archiving is unhealthy, this falls back to a delta backup so the point still has a recoverable anchor.',
      tag: 'marker · falls back to delta',
    },
    enough: {
      name: 'Enough',
      desc: "Triggers a delta backup since the last full, then writes the marker. Recoverable without WAL replay (the delta + its parent full are enough), and far cheaper than a fresh full. Use this when you want anchored recovery but the workload doesn't justify a new basebackup.",
      tag: 'delta backup + marker',
    },
    safe: {
      name: 'Safe',
      desc: 'Triggers a full backup, then writes the marker. Recovery is anchored by the basebackup itself, so it works even if WAL archiving is broken. Recommended for change windows.',
      tag: 'full backup + marker',
    },
    paranoid: {
      name: 'Paranoid',
      desc: 'Safe + an L2 verification (sandbox restore from the new backup). The point only flips to valid if the verification succeeds, so you can lean on it before destructive work.',
      tag: 'full backup + L2 verify',
    },
  },
  fields: {
    displayName: 'Display name',
    name: 'Technical name',
    description: 'Description',
    tags: 'Tags',
    externalRef: 'External reference',
    ttl: 'TTL (days)',
    expiresIn: 'Expires in',
    createdBy: 'Created by',
    createdAt: 'Created at',
    size: 'Size',
    schemaHash: 'Schema hash',
  },
  actions: {
    explore: 'Explore',
    diff: 'Diff',
    revert: 'Restore',
    extendTtl: 'Extend TTL',
    verifyNow: 'Verify now',
  },
  revert: {
    strategies: {
      complete: 'Complete revert',
      preserve: 'Revert with preservation',
      explore: 'Explore for diagnosis',
    },
    confirmHint: 'Type the restore point name to confirm',
  },
} as const;
