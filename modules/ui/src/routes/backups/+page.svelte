<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { onMount } from 'svelte';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import PageHeader from '$lib/components/PageHeader.svelte';
  import { apiClient } from '$lib/api';
  import type { BackupRun, Cluster } from '$lib/domain';
  import { formatDate, formatBytes, formatDuration } from '$lib/format';
  import { backupsCopy } from '$lib/copy/backups';

  let backups: BackupRun[] = [];
  let clusters: Cluster[] = [];

  onMount(async () => {
    [backups, clusters] = await Promise.all([apiClient.backups.list(), apiClient.clusters.list()]);
  });

  $: clusterMap = Object.fromEntries(clusters.map((c) => [c.id, c.name]));
</script>

<PageHeader title={backupsCopy.list.title} subtitle="All backups across managed clusters" />

<BracketFrame>
  <table class="t">
    <thead>
      <tr>
        <th>Cluster</th>
        <th>{backupsCopy.fields.type}</th>
        <th>{backupsCopy.fields.status}</th>
        <th>{backupsCopy.fields.startedAt}</th>
        <th>{backupsCopy.fields.duration}</th>
        <th>{backupsCopy.fields.size}</th>
      </tr>
    </thead>
    <tbody>
      {#each backups.slice(0, 100) as b (b.id)}
        <tr>
          <td class="text-accent">{clusterMap[b.clusterId] ?? b.clusterId}</td>
          <td><TechBadge value={b.type} /></td>
          <td title={b.status === 'failed' && b.errorMessage ? b.errorMessage : undefined}>
            <StatusDot
              status={b.status === 'success'
                ? 'online'
                : b.status === 'failed'
                  ? 'error'
                  : b.status === 'running'
                    ? 'running'
                    : 'warning'}
              label={b.status}
            />
          </td>
          <td class="text-text-secondary">{formatDate(b.startedAt, 'datetime')}</td>
          <td>{b.durationSeconds !== null ? formatDuration(b.durationSeconds) : '—'}</td>
          <td>{formatBytes(b.sizeBytes)}</td>
        </tr>
      {/each}
    </tbody>
  </table>
</BracketFrame>

<style>
  .t {
    width: 100%;
    border-collapse: collapse;
    font-size: var(--text-sm);
  }
  th {
    text-align: left;
    padding: 8px 12px;
    font-weight: 500;
    font-size: var(--text-xs);
    color: var(--text-secondary);
    border-bottom: 1px solid var(--border-subtle);
  }
  td {
    padding: 8px 12px;
    border-bottom: 1px solid var(--border-subtle);
  }
</style>
