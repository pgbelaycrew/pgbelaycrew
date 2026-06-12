<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { onMount } from 'svelte';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import Section from '$lib/components/Section.svelte';
  import KPI from '$lib/components/KPI.svelte';
  import PageHeader from '$lib/components/PageHeader.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import { apiClient } from '$lib/api';
  import { configurationCopy } from '$lib/copy/configuration';
  import type { Cluster } from '$lib/domain';

  let clusters: Cluster[] = [];
  let scores: Array<{
    cluster: Cluster;
    score: number;
    breakdown: { critical: number; important: number; suggestion: number; info: number };
  }> = [];

  onMount(async () => {
    clusters = await apiClient.clusters.list();
    const results = await Promise.all(
      clusters.map(async (c) => {
        try {
          const s = await apiClient.configuration.score(c.id);
          return { cluster: c, ...s };
        } catch {
          return {
            cluster: c,
            score: 0,
            breakdown: { critical: 0, important: 0, suggestion: 0, info: 0 },
          };
        }
      }),
    );
    scores = results;
  });
</script>

<PageHeader title={configurationCopy.tabs.overview} subtitle="Configuration health by cluster" />

<Section title="Health by cluster">
  <div class="grid">
    {#each scores as s (s.cluster.id)}
      <BracketFrame
        interactive
        ariaLabel={`Open ${s.cluster.name}`}
        as="a"
        href={`/clusters/${s.cluster.id}/configuration`}
      >
        <article class="card">
          <header class="head">
            <span class="name text-accent">{s.cluster.name}</span>
            <StatusDot
              status={s.score >= 80 ? 'online' : s.score >= 60 ? 'warning' : 'error'}
              label={`score ${s.score}`}
            />
          </header>
          <KPI
            label="Score"
            value={s.score}
            unit="/100"
            status={s.score >= 80 ? 'success' : s.score >= 60 ? 'warning' : 'danger'}
          />
          <p class="text-xs text-text-tertiary">
            {s.breakdown.critical} critical · {s.breakdown.important} important · {s.breakdown
              .suggestion} suggestions
          </p>
        </article>
      </BracketFrame>
    {/each}
  </div>
</Section>

<style>
  .grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(280px, 1fr));
    gap: 16px;
  }
  .card {
    display: flex;
    flex-direction: column;
    gap: 12px;
  }
  .head {
    display: flex;
    justify-content: space-between;
    align-items: center;
  }
  .name {
    font-family: var(--font-mono);
    font-size: var(--text-md);
    font-weight: 500;
  }
</style>
