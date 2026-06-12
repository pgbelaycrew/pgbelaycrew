<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { onMount, onDestroy } from 'svelte';
  import { goto } from '$app/navigation';
  import { page } from '$app/stores';
  import ChevronDown from 'lucide-svelte/icons/chevron-down';
  import { canDo } from '$lib/auth/rbac';
  import { session } from '$lib/auth/session';
  import { clustersStore, ensureClustersLoaded } from '$lib/stores/clusters';
  import { formatPgVersion } from '$lib/format';
  import type { Cluster } from '$lib/domain';

  let clusters: Cluster[] = [];
  let open = false;
  let rootEl: HTMLDivElement | null = null;

  // Subscribe to the shared store so SSE-triggered reloads land here too.
  const unsub = clustersStore.subscribe((v) => (clusters = v));
  onMount(() => {
    void ensureClustersLoaded();
  });
  onDestroy(unsub);

  $: pathParts = $page.url.pathname.split('/').filter(Boolean);
  $: activeId = pathParts[0] === 'clusters' && pathParts[1] ? pathParts[1] : '';
  $: active = clusters.find((c) => c.id === activeId);
  // Recompute canCreate when session changes (canDo reads the session store).
  $: canCreate = ((s) => {
    void s;
    return canDo('cluster.create');
  })($session);

  function pick(id: string) {
    open = false;
    goto(`/clusters/${id}`);
  }
  function addCluster() {
    open = false;
    goto('/clusters/new');
  }

  function onWindowClick(ev: MouseEvent) {
    if (!rootEl || !open) return;
    if (!rootEl.contains(ev.target as Node)) open = false;
  }

  function onKey(ev: KeyboardEvent) {
    if (ev.key === 'Escape') open = false;
  }

  onDestroy(() => (open = false));
</script>

<svelte:window on:click={onWindowClick} on:keydown={onKey} />

<div class="cluster-selector" bind:this={rootEl}>
  <button
    type="button"
    class="cluster-btn"
    aria-haspopup="listbox"
    aria-expanded={open}
    on:click={() => (open = !open)}
  >
    <div class="cluster-label">Cluster</div>
    <div class="cluster-value">
      <span class="cluster-name">{active?.name ?? 'select cluster'}</span>
      <ChevronDown size={12} strokeWidth={2} />
    </div>
    {#if active}
      <div class="cluster-meta">
        postgres {formatPgVersion(active.pgVersion)}{#if active.extensions.length > 0}
          · {active.extensions[0]?.name}
          {active.extensions[0]?.version}{/if}
      </div>
    {:else}
      <div class="cluster-meta">— no cluster context</div>
    {/if}
  </button>

  {#if open}
    <ul class="cluster-list surface-opaque" role="listbox">
      {#if canCreate}
        <li class="add-row">
          <button type="button" class="cluster-item add" on:click={addCluster}>
            <span class="add-icon" aria-hidden="true">+</span>
            <span class="cluster-item-name">Add cluster</span>
            <span class="cluster-item-meta">enroll a new PostgreSQL cluster</span>
          </button>
        </li>
        <li class="divider" aria-hidden="true"></li>
      {/if}
      {#each clusters as c (c.id)}
        <li>
          <button
            type="button"
            class="cluster-item"
            class:active={c.id === activeId}
            role="option"
            aria-selected={c.id === activeId}
            on:click={() => pick(c.id)}
          >
            <span class="cluster-item-name">{c.name}</span>
            <span class="cluster-item-meta">postgres {formatPgVersion(c.pgVersion)}</span>
          </button>
        </li>
      {/each}
    </ul>
  {/if}
</div>

<style>
  .cluster-selector {
    position: relative;
    margin-bottom: 20px;
  }
  .cluster-btn {
    width: 100%;
    text-align: left;
    background: var(--bg-surface-2);
    border: 1px solid var(--border-default);
    border-radius: 4px;
    padding: 12px;
    cursor: pointer;
    color: inherit;
    font-family: inherit;
    transition: border-color 120ms ease;
  }
  .cluster-btn:hover {
    border-color: var(--border-strong);
  }
  .cluster-label {
    font-size: 10px;
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.08em;
    margin-bottom: 4px;
  }
  .cluster-value {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    color: var(--text-primary);
    font-size: 13px;
    font-weight: 500;
  }
  .cluster-meta {
    font-size: 10px;
    color: var(--text-tertiary);
    margin-top: 2px;
  }
  .cluster-list {
    position: absolute;
    top: calc(100% + 4px);
    left: 0;
    right: 0;
    list-style: none;
    margin: 0;
    padding: 4px;
    border: 1px solid var(--border-default);
    border-radius: 4px;
    z-index: 50;
    box-shadow: 0 8px 24px rgba(0, 0, 0, 0.6);
    max-height: 280px;
    overflow-y: auto;
  }
  .cluster-item {
    display: flex;
    flex-direction: column;
    gap: 2px;
    width: 100%;
    background: transparent;
    border: 0;
    color: inherit;
    text-align: left;
    padding: 8px 10px;
    border-radius: 2px;
    cursor: pointer;
    font-family: inherit;
    font-size: 12px;
  }
  .cluster-item:hover {
    background: var(--bg-surface-3);
  }
  .cluster-item.active {
    color: var(--accent);
  }
  .cluster-item.add {
    flex-direction: row;
    align-items: center;
    flex-wrap: wrap;
    gap: 6px;
    color: var(--accent);
  }
  .cluster-item.add:hover {
    background: rgba(255, 85, 68, 0.08);
  }
  .add-icon {
    width: 14px;
    height: 14px;
    border: 1px solid currentColor;
    border-radius: 50%;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    font-size: 12px;
    line-height: 1;
  }
  .add-row .cluster-item-meta {
    width: 100%;
    color: var(--text-tertiary);
    margin-left: 22px;
  }
  .divider {
    height: 1px;
    background: var(--border-subtle);
    margin: 4px 0;
  }
  .cluster-item-name {
    font-weight: 500;
  }
  .cluster-item-meta {
    font-size: 10px;
    color: var(--text-tertiary);
  }
</style>
