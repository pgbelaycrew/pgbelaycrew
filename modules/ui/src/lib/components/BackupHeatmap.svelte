<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  // 14-day × N-cluster backup heatmap. Replaces a tabular cluster mini-list
  // with a density view that makes failure clusters and stale rows pop out
  // at a glance. Each cell deeplinks to its cluster page.

  import type { HeatmapRow } from '$lib/dashboard/derive';
  import { lastNDays } from '$lib/dashboard/derive';

  export let rows: HeatmapRow[] = [];
  export let days: number = 14;

  $: dayKeys = lastNDays(days);
  // Only render the day-of-month digit on the first/last column and every
  // 7th day to keep the header readable on narrow viewports.
  $: dayLabels = dayKeys.map((k, i) => {
    if (i === 0 || i === dayKeys.length - 1 || (dayKeys.length - 1 - i) % 7 === 0) {
      return k.slice(8, 10);
    }
    return '';
  });

  function cellTitle(name: string, key: string, status: string): string {
    return `${name} — ${key} — ${status}`;
  }
</script>

<div class="heatmap">
  <div class="header" style:grid-template-columns={`160px repeat(${days}, 1fr)`}>
    <span class="row-label tracking-label text-xs text-text-tertiary">Cluster</span>
    <!-- [L6] Key columns by the stable day key, not the array index. -->
    {#each dayLabels as label, i (dayKeys[i] ?? i)}
      <span class="day-label text-xs text-text-tertiary">{label}</span>
    {/each}
  </div>

  {#if rows.length === 0}
    <div class="empty text-sm text-text-secondary">No clusters yet.</div>
  {/if}

  {#each rows as row (row.cluster.id)}
    <a
      class="row"
      href={`/clusters/${row.cluster.id}`}
      style:grid-template-columns={`160px repeat(${days}, 1fr)`}
    >
      <span class="row-label">
        <span class="dot dot-{row.cluster.health}" aria-hidden="true"></span>
        <span class="name text-accent">{row.cluster.name}</span>
      </span>
      <!-- [L6] Key cells by the stable day key (per cluster row), not index. -->
      {#each row.cells as cell, i (dayKeys[i] ?? i)}
        <span class="cell cell-{cell}" title={cellTitle(row.cluster.name, dayKeys[i] ?? '', cell)}
        ></span>
      {/each}
    </a>
  {/each}

  <div class="legend text-xs text-text-tertiary">
    <span class="legend-item"
      ><span class="cell cell-success" aria-hidden="true"></span>success</span
    >
    <span class="legend-item"><span class="cell cell-failed" aria-hidden="true"></span>failed</span>
    <span class="legend-item"
      ><span class="cell cell-running" aria-hidden="true"></span>running</span
    >
    <span class="legend-item"><span class="cell cell-none" aria-hidden="true"></span>no run</span>
  </div>
</div>

<style>
  .heatmap {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .header,
  .row {
    display: grid;
    gap: 2px;
    align-items: center;
  }
  .header {
    padding: 0 12px 4px;
  }
  .row {
    padding: 4px 12px;
    text-decoration: none;
    color: inherit;
  }
  .row:hover {
    background: var(--bg-surface-2);
  }
  .row-label {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    font-size: var(--text-sm);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .name {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .day-label {
    text-align: center;
    font-family: var(--font-mono);
  }
  .cell {
    display: inline-block;
    width: 100%;
    height: 14px;
    border-radius: 2px;
    background: var(--bg-surface-2);
    border: 1px solid var(--border-subtle);
  }
  .cell-success {
    background: var(--success-dim);
    border-color: var(--success);
  }
  .cell-failed {
    background: var(--danger-dim);
    border-color: var(--danger);
  }
  .cell-running {
    background: rgba(59, 130, 246, 0.4);
    border-color: var(--info);
  }
  .cell-none {
    background: var(--bg-surface-2);
    border-color: var(--border-subtle);
  }
  .cell-pre-creation {
    background: transparent;
    border-color: transparent;
  }
  .dot {
    display: inline-block;
    width: 6px;
    height: 6px;
    border-radius: 50%;
    flex-shrink: 0;
    background: var(--text-tertiary);
  }
  .dot-healthy {
    background: var(--success);
  }
  .dot-warning {
    background: var(--warning);
  }
  .dot-critical {
    background: var(--danger);
  }
  .legend {
    display: flex;
    gap: 16px;
    padding: 6px 12px 0;
    border-top: 1px solid var(--border-subtle);
    margin-top: 6px;
  }
  .legend-item {
    display: inline-flex;
    align-items: center;
    gap: 6px;
  }
  .legend .cell {
    width: 10px;
    height: 10px;
  }
  .empty {
    padding: 12px;
  }
</style>
