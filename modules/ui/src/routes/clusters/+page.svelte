<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { onMount, onDestroy } from 'svelte';
  import { goto } from '$app/navigation';
  import PageHeader from '$lib/components/PageHeader.svelte';
  import Input from '$lib/components/Input.svelte';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import ClusterCard from '$lib/components/ClusterCard.svelte';
  import type { Cluster, Criticality } from '$lib/domain';
  import { canDo } from '$lib/auth/rbac';
  import { session } from '$lib/auth/session';
  import { clustersCopy } from '$lib/copy/clusters';
  import { clustersStore, ensureClustersLoaded } from '$lib/stores/clusters';

  let clusters: Cluster[] = [];
  let loading = true;
  let search = '';
  let criticalities: Criticality[] = [];
  const critFilterOptions: Criticality[] = ['critical', 'high', 'medium', 'low'];

  // SSE-driven live updates flow through the shared store; subscribe once.
  const unsub = clustersStore.subscribe((v) => (clusters = v));

  onMount(async () => {
    await ensureClustersLoaded();
    loading = false;
  });

  onDestroy(unsub);

  const order: Record<Criticality, number> = { critical: 0, high: 1, medium: 2, low: 3 };

  $: filtered = clusters
    .filter((c) => (search ? c.name.toLowerCase().includes(search.toLowerCase()) : true))
    .filter((c) => (criticalities.length ? criticalities.includes(c.criticality) : true))
    .sort((a, b) => order[a.criticality] - order[b.criticality] || a.name.localeCompare(b.name));

  $: void $session;
</script>

<PageHeader title={clustersCopy.list.title} subtitle={clustersCopy.list.subtitle} />

<section class="filters">
  <div class="search">
    <Input bind:value={search} placeholder={clustersCopy.list.filters.search} iconLeft="search" />
  </div>
  <div class="chips" role="group" aria-label="Filter by criticality">
    {#each critFilterOptions as c (c)}
      <button
        type="button"
        class="chip"
        class:active={criticalities.includes(c)}
        on:click={() => {
          if (criticalities.includes(c)) criticalities = criticalities.filter((x) => x !== c);
          else criticalities = [...criticalities, c];
        }}
      >
        {c}
      </button>
    {/each}
  </div>
</section>

<div class="grid" aria-busy={loading}>
  {#if loading}
    {#each Array.from({ length: 6 }, (_, i) => i) as i (i)}
      <BracketFrame>
        <div class="placeholder skeleton" style="height: 220px;"></div>
      </BracketFrame>
    {/each}
  {:else}
    {#each filtered as c (c.id)}
      <ClusterCard cluster={c} />
    {/each}
    {#if canDo('cluster.create')}
      <button
        type="button"
        class="add-card"
        on:click={() => goto('/clusters/new')}
        aria-label={clustersCopy.list.createCta}
      >
        <span class="add-icon" aria-hidden="true">+</span>
        <span class="add-title">Add cluster</span>
        <span class="add-meta">
          {filtered.length === 0
            ? 'Enroll a new PostgreSQL cluster'
            : 'Onboard another PostgreSQL cluster'}
        </span>
      </button>
    {/if}
  {/if}
</div>

<style>
  .filters {
    display: flex;
    align-items: center;
    gap: 16px;
    margin-bottom: 16px;
    flex-wrap: wrap;
  }
  .search {
    width: 320px;
    max-width: 100%;
  }
  .chips {
    display: flex;
    gap: 4px;
    flex-wrap: wrap;
  }
  .chip {
    background: transparent;
    border: 1px solid var(--border-default);
    color: var(--text-secondary);
    padding: 4px 12px;
    border-radius: var(--radius-sm);
    cursor: pointer;
    font-family: var(--font-mono);
    font-size: var(--text-xs);
    text-transform: lowercase;
  }
  .chip.active {
    color: var(--accent);
    border-color: var(--accent-dim);
  }
  .grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(360px, 1fr));
    gap: 16px;
  }
  /* Mirrors the "Add restore point" tile in
     src/routes/clusters/[id]/restore-points/+page.svelte so the create
     affordance reads the same across the console. */
  .add-card {
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    gap: 8px;
    min-height: 220px;
    background: transparent;
    border: 1px dashed var(--border-default);
    border-radius: var(--radius-sm);
    color: var(--accent);
    font-family: inherit;
    cursor: pointer;
    transition:
      border-color 120ms ease,
      background 120ms ease;
    padding: 20px;
  }
  .add-card:hover {
    border-color: var(--accent);
    background: rgba(255, 85, 68, 0.04);
  }
  .add-card .add-icon {
    width: 32px;
    height: 32px;
    border-radius: 50%;
    border: 1px solid currentColor;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    font-size: 20px;
    line-height: 1;
  }
  .add-card .add-title {
    font-size: 13px;
    font-weight: 500;
  }
  .add-card .add-meta {
    font-size: 11px;
    color: var(--text-tertiary);
    text-align: center;
  }
  .placeholder {
    width: 100%;
  }
</style>
