<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  // "What needs me right now" panel. Surfaces only items the operator can
  // act on — never raw counts, never duplicate of /clusters. Empty state
  // is the happy path: a single line confirming the fleet is healthy.

  import AlertTriangle from 'lucide-svelte/icons/triangle-alert';
  import AlertOctagon from 'lucide-svelte/icons/octagon-alert';
  import Info from 'lucide-svelte/icons/info';
  import CheckCircle from 'lucide-svelte/icons/circle-check-big';
  import ArrowRight from 'lucide-svelte/icons/arrow-right';
  import type { AttentionItem } from '$lib/dashboard/derive';

  export let items: AttentionItem[] = [];
  export let loading = false;
</script>

<div class="panel">
  {#if loading}
    <div class="row loading text-sm text-text-secondary">Scanning fleet…</div>
  {:else if items.length === 0}
    <div class="row empty">
      <span class="icon icon-success"><CheckCircle size={14} strokeWidth={1.75} /></span>
      <span class="title text-text-primary">All systems good</span>
      <span class="detail text-text-secondary">No action required across the fleet.</span>
    </div>
  {:else}
    {#each items as item (item.id)}
      <a class="row sev-{item.severity}" href={item.href}>
        <span class="icon">
          {#if item.severity === 'critical'}
            <AlertOctagon size={14} strokeWidth={1.75} />
          {:else if item.severity === 'warning'}
            <AlertTriangle size={14} strokeWidth={1.75} />
          {:else}
            <Info size={14} strokeWidth={1.75} />
          {/if}
        </span>
        <span class="title">{item.title}</span>
        <span class="detail text-text-secondary">{item.detail}</span>
        <span class="cta text-text-tertiary"><ArrowRight size={14} strokeWidth={1.5} /></span>
      </a>
    {/each}
  {/if}
</div>

<style>
  .panel {
    display: flex;
    flex-direction: column;
  }
  .row {
    display: grid;
    grid-template-columns: 18px minmax(220px, auto) 1fr 16px;
    gap: 12px;
    align-items: center;
    padding: 10px 12px;
    color: var(--text-primary);
    text-decoration: none;
    font-size: var(--text-sm);
    border-bottom: 1px solid var(--border-subtle);
  }
  .row:last-child {
    border-bottom: none;
  }
  .row:hover:not(.empty):not(.loading) {
    background: var(--bg-surface-2);
  }
  .row.empty,
  .row.loading {
    cursor: default;
  }
  .icon {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    color: var(--text-secondary);
  }
  .icon-success,
  .row.empty .icon {
    color: var(--success);
  }
  .sev-critical .icon {
    color: var(--danger);
  }
  .sev-warning .icon {
    color: var(--warning);
  }
  .sev-info .icon {
    color: var(--info);
  }
  .title {
    font-weight: 500;
  }
  .sev-critical .title {
    color: var(--danger);
  }
  .detail {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    font-family: var(--font-mono);
    font-size: var(--text-xs);
  }
  .cta {
    justify-self: end;
  }
  @media (max-width: 768px) {
    .row {
      grid-template-columns: 18px 1fr 16px;
    }
    .detail {
      display: none;
    }
  }
</style>
