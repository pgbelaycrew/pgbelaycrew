<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { page } from '$app/stores';
  import { commonCopy } from '$lib/copy/common';
  import { clustersStore, ensureClustersLoaded } from '$lib/stores/clusters';

  // Make sure the cluster list is hydrated so breadcrumb can resolve
  // /clusters/<uuid> to a human name even when the user lands directly
  // on a deep link (skipping the dashboard / clusters list pages).
  onMount(() => {
    void ensureClustersLoaded();
  });

  // UUID v4-ish — the cluster id segment we want to translate.
  const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

  $: parts = $page.url.pathname.split('/').filter(Boolean);
  $: items = parts.map((seg, idx) => {
    const href = '/' + parts.slice(0, idx + 1).join('/');
    const map = commonCopy.breadcrumb as Record<string, string>;
    let label = map[seg] ?? seg;
    // /clusters/<uuid> → swap the uuid for the cluster's human name when
    // we have it loaded. Falls back to a short prefix so the bar stays
    // readable while the store is hydrating.
    if (parts[idx - 1] === 'clusters' && UUID_RE.test(seg)) {
      const c = $clustersStore.find((c) => c.id === seg);
      label = c?.name ?? seg.slice(0, 8);
    }
    return { href, label };
  });
</script>

<nav class="breadcrumb" aria-label="Breadcrumb">
  {#if items.length === 0}
    <span class="crumb root">{commonCopy.breadcrumb.dashboard}</span>
  {:else}
    {#each items as item, i (item.href)}
      {#if i > 0}<span class="sep" aria-hidden="true">/</span>{/if}
      {#if i === items.length - 1}
        <span class="crumb current" aria-current="page">{item.label}</span>
      {:else}
        <a href={item.href} class="crumb link">{item.label}</a>
      {/if}
    {/each}
  {/if}
</nav>

<style>
  .breadcrumb {
    display: flex;
    align-items: center;
    gap: 4px;
    font-size: var(--text-xs);
    color: var(--text-secondary);
  }
  .crumb {
    text-transform: lowercase;
    letter-spacing: 0;
  }
  .crumb.current {
    color: var(--text-primary);
  }
  .crumb.link {
    color: var(--text-secondary);
  }
  .crumb.link:hover {
    color: var(--text-primary);
  }
  .sep {
    color: var(--text-tertiary);
  }
</style>
