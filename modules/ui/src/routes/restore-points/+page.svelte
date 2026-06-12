<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { goto } from '$app/navigation';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import PageHeader from '$lib/components/PageHeader.svelte';
  import { apiClient } from '$lib/api';
  import { restorePointsCopy } from '$lib/copy/restore-points';
  import { formatBytes, formatDate, formatDuration } from '$lib/format';
  import type { Cluster, RestorePoint } from '$lib/domain';

  let rps: RestorePoint[] = [];
  let clusters: Cluster[] = [];

  onMount(async () => {
    [rps, clusters] = await Promise.all([
      apiClient.restorePoints.list(),
      apiClient.clusters.list(),
    ]);
  });

  $: clusterMap = Object.fromEntries(clusters.map((c) => [c.id, c.name]));
</script>

<PageHeader title={restorePointsCopy.list.title} subtitle="All named restore points" />

<BracketFrame>
  <table class="t">
    <thead>
      <tr>
        <th>Cluster</th>
        <th>Display</th>
        <th>Mode</th>
        <th>Status</th>
        <th>Created</th>
        <th>Expires</th>
        <th>Size</th>
      </tr>
    </thead>
    <tbody>
      {#each rps as rp (rp.id)}
        <tr on:click={() => goto(`/clusters/${rp.clusterId}/restore-points/${rp.id}`)}>
          <td class="text-accent">{clusterMap[rp.clusterId] ?? rp.clusterId}</td>
          <td>{rp.displayName}</td>
          <td><TechBadge value={rp.mode.toUpperCase()} /></td>
          <td>
            <StatusDot
              status={rp.status === 'valid'
                ? 'online'
                : rp.status === 'creating'
                  ? 'running'
                  : rp.status === 'incomplete'
                    ? 'warning'
                    : 'offline'}
              label={rp.status}
            />
          </td>
          <td class="text-text-tertiary">{formatDate(rp.createdAt, 'relative')}</td>
          <td class="text-text-tertiary">
            {formatDuration(Math.max(0, (new Date(rp.expiresAt).getTime() - Date.now()) / 1000))}
          </td>
          <td>{formatBytes(rp.sizeBytes)}</td>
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
  tbody tr {
    cursor: pointer;
  }
  tbody tr:hover {
    background: var(--bg-surface-2);
  }
</style>
