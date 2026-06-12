<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { goto } from '$app/navigation';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import KPI from '$lib/components/KPI.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import PageHeader from '$lib/components/PageHeader.svelte';
  import { apiClient } from '$lib/api';
  import { verificationsCopy } from '$lib/copy/verifications';
  import { formatDate, formatDuration } from '$lib/format';
  import type { VerificationRun, Cluster } from '$lib/domain';

  let verifs: VerificationRun[] = [];
  let clusters: Cluster[] = [];

  onMount(async () => {
    [verifs, clusters] = await Promise.all([
      apiClient.verifications.list(),
      apiClient.clusters.list(),
    ]);
  });

  $: tested = new Set(
    verifs
      .filter((v) => Date.now() - new Date(v.startedAt).getTime() < 30 * 24 * 60 * 60 * 1000)
      .map((v) => v.clusterId),
  );
  $: coverage = clusters.length === 0 ? 0 : Math.round((tested.size / clusters.length) * 100);
  $: success30d = verifs.filter(
    (v) => Date.now() - new Date(v.startedAt).getTime() < 30 * 24 * 60 * 60 * 1000,
  );
  $: successRate =
    success30d.length === 0
      ? 100
      : Math.round(
          (success30d.filter((v) => v.status === 'success').length / success30d.length) * 100,
        );
  $: rtos = verifs.map((v) => v.rtoMeasuredSeconds).filter((v): v is number => v !== null);
  $: medianRto =
    rtos.length === 0 ? 0 : (rtos.slice().sort((a, b) => a - b)[Math.floor(rtos.length / 2)] ?? 0);

  $: clusterMap = Object.fromEntries(clusters.map((c) => [c.id, c.name]));
</script>

<PageHeader title={verificationsCopy.list.title} subtitle="Backup verification dashboard" />

<div class="kpi-grid">
  <BracketFrame
    ><KPI
      label={verificationsCopy.dashboard.coverage}
      value={`${coverage}%`}
      status={coverage >= 90 ? 'success' : coverage >= 70 ? 'warning' : 'danger'}
    /></BracketFrame
  >
  <BracketFrame
    ><KPI
      label={verificationsCopy.dashboard.successRate}
      value={`${successRate}%`}
      status={successRate >= 90 ? 'success' : 'warning'}
    /></BracketFrame
  >
  <BracketFrame
    ><KPI
      label={verificationsCopy.dashboard.medianRto}
      value={formatDuration(medianRto)}
    /></BracketFrame
  >
  <BracketFrame><KPI label="Total verifications" value={verifs.length} /></BracketFrame>
</div>

<BracketFrame>
  <table class="t">
    <thead>
      <tr>
        <th>Cluster</th>
        <th>{verificationsCopy.fields.level}</th>
        <th>{verificationsCopy.fields.status}</th>
        <th>{verificationsCopy.fields.startedAt}</th>
        <th>{verificationsCopy.fields.duration}</th>
        <th>{verificationsCopy.fields.rtoMeasured}</th>
      </tr>
    </thead>
    <tbody>
      {#each verifs as v (v.id)}
        <tr on:click={() => goto(`/clusters/${v.clusterId}/verifications/${v.id}`)}>
          <td class="text-accent">{clusterMap[v.clusterId]}</td>
          <td><TechBadge value={v.level} /></td>
          <td>
            <StatusDot
              status={v.status === 'success'
                ? 'online'
                : v.status === 'failed'
                  ? 'error'
                  : 'warning'}
              label={v.status}
            />
          </td>
          <td class="text-text-secondary">{formatDate(v.startedAt, 'datetime')}</td>
          <td>{v.durationSeconds !== null ? formatDuration(v.durationSeconds) : '—'}</td>
          <td>{v.rtoMeasuredSeconds !== null ? formatDuration(v.rtoMeasuredSeconds) : '—'}</td>
        </tr>
      {/each}
    </tbody>
  </table>
</BracketFrame>

<style>
  .kpi-grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(200px, 1fr));
    gap: 16px;
    margin-bottom: 16px;
  }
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
