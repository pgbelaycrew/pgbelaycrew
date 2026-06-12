<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import type { Cluster } from '$lib/domain';
  import BracketFrame from './BracketFrame.svelte';
  import StatusDot from './StatusDot.svelte';
  import TechBadge from './TechBadge.svelte';
  import CriticalityBadge from './CriticalityBadge.svelte';
  import Database from 'lucide-svelte/icons/database';
  import Check from 'lucide-svelte/icons/check';
  import TriangleAlert from 'lucide-svelte/icons/triangle-alert';
  import OctagonX from 'lucide-svelte/icons/octagon-x';
  import { clustersCopy } from '$lib/copy/clusters';
  import { formatDate, formatDuration, formatPgVersion } from '$lib/format';
  import { goto } from '$app/navigation';

  export let cluster: Cluster;

  $: dotStatus =
    cluster.health === 'healthy'
      ? 'online'
      : cluster.health === 'warning'
        ? 'warning'
        : cluster.health === 'critical'
          ? 'error'
          : 'offline';
  $: rpoOk =
    cluster.rpoMeasuredSeconds === null
      ? null
      : cluster.rpoMeasuredSeconds <= cluster.rpoTargetSeconds;
  $: rtoOk =
    cluster.rtoMeasuredSeconds === null
      ? null
      : cluster.rtoMeasuredSeconds <= cluster.rtoTargetSeconds;

  function go() {
    goto(`/clusters/${cluster.id}`);
  }
</script>

<BracketFrame interactive ariaLabel={`Open ${cluster.name}`} as="button" on:click={go}>
  <article class="cluster-card">
    <header class="head">
      <div class="title">
        <Database size={16} strokeWidth={1.5} />
        <span class="name text-accent">{cluster.name}</span>
      </div>
      <StatusDot status={dotStatus} label={cluster.health} />
    </header>

    <p class="desc text-text-secondary">{cluster.description}</p>

    <div class="meta">
      <TechBadge value={`postgres ${formatPgVersion(cluster.pgVersion)}`} />
      {#each cluster.extensions as ext (ext.name)}
        <TechBadge value={`${ext.name} ${ext.version}`} />
      {/each}
    </div>

    <dl class="kpi-list">
      <dt>{clustersCopy.fields.lastBackup}</dt>
      <dd>{cluster.lastBackupAt ? formatDate(cluster.lastBackupAt, 'datetime') : '—'}</dd>
      <dt>{clustersCopy.fields.nextBackup}</dt>
      <dd>{cluster.nextBackupAt ? formatDate(cluster.nextBackupAt, 'datetime') : '—'}</dd>
      <dt>{clustersCopy.fields.rpoMeasured}</dt>
      <dd class="kpi-val">
        <TechBadge
          value={cluster.rpoMeasuredSeconds !== null
            ? formatDuration(cluster.rpoMeasuredSeconds)
            : '—'}
        />
        {#if rpoOk === true}<Check size={12} class="ok" />
        {:else if rpoOk === false}<TriangleAlert size={12} class="warn" />
        {:else}<OctagonX size={12} class="err" />{/if}
      </dd>
      <dt>{clustersCopy.fields.rtoMeasured}</dt>
      <dd class="kpi-val">
        <TechBadge
          value={cluster.rtoMeasuredSeconds !== null
            ? formatDuration(cluster.rtoMeasuredSeconds)
            : '—'}
        />
        {#if rtoOk === true}<Check size={12} class="ok" />
        {:else if rtoOk === false}<TriangleAlert size={12} class="warn" />
        {:else}<OctagonX size={12} class="err" />{/if}
      </dd>
      <dt>{clustersCopy.fields.schedule}</dt>
      <dd><TechBadge value={cluster.schedule} /></dd>
    </dl>

    <footer class="card-footer">
      <CriticalityBadge value={cluster.criticality} />
    </footer>
  </article>
</BracketFrame>

<style>
  .cluster-card {
    display: flex;
    flex-direction: column;
    gap: 12px;
    padding: 4px;
  }
  .head {
    display: flex;
    align-items: center;
    justify-content: space-between;
  }
  .title {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    font-size: var(--text-md);
    font-weight: 500;
  }
  .name {
    font-family: var(--font-mono);
  }
  .desc {
    margin: 0;
    font-size: var(--text-xs);
    color: var(--text-secondary);
  }
  .meta {
    display: flex;
    flex-wrap: wrap;
    gap: 4px;
  }
  .kpi-list {
    display: grid;
    grid-template-columns: 140px 1fr;
    gap: 4px 12px;
    margin: 0;
    font-size: var(--text-xs);
  }
  .kpi-list dt {
    color: var(--text-tertiary);
    text-transform: lowercase;
  }
  .kpi-list dd {
    margin: 0;
    color: var(--text-primary);
    display: flex;
    align-items: center;
    gap: 6px;
  }
  .kpi-val :global(.ok) {
    color: var(--success);
  }
  .kpi-val :global(.warn) {
    color: var(--warning);
  }
  .kpi-val :global(.err) {
    color: var(--text-tertiary);
  }
  .card-footer {
    display: flex;
    justify-content: flex-end;
  }
</style>
