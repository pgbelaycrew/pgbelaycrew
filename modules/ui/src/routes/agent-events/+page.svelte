<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { onDestroy, onMount } from 'svelte';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import Input from '$lib/components/Input.svelte';
  import Button from '$lib/components/Button.svelte';
  import PageHeader from '$lib/components/PageHeader.svelte';
  import { apiClient } from '$lib/api';
  import { formatDate } from '$lib/format';
  import { events, type EventName } from '$lib/stores/events';
  import type { AgentEvent, Cluster } from '$lib/domain';

  let entries: AgentEvent[] = [];
  let clusters: Cluster[] = [];
  let search = '';
  let typeFilter = '';
  let clusterFilter = '';
  let visibleCount = 200;

  async function refresh() {
    entries = await apiClient.compliance.agentEvents(clusterFilter || undefined);
  }

  onMount(async () => {
    [entries, clusters] = await Promise.all([
      apiClient.compliance.agentEvents(),
      apiClient.clusters.list().catch(() => [] as Cluster[]),
    ]);
  });

  // Live tail: the gRPC server fans agent.grpc.* events onto the SSE bus.
  // Any of them means the list is stale — re-fetch (cheap, server-bounded).
  const liveTypes: EventName[] = [
    'agent.grpc.connected',
    'agent.grpc.disconnected',
    'agent.grpc.command_sent',
    'agent.grpc.command_failed',
    'agent.grpc.send_failed',
  ];
  const unsubs = liveTypes.map((t) => events.on(t, () => void refresh()));
  onDestroy(() => unsubs.forEach((u) => u()));

  $: clusterName = (id: string | null) =>
    (id && clusters.find((c) => c.id === id)?.name) || (id ?? '—');

  $: types = [...new Set(entries.map((e) => e.type))].sort();

  $: filtered = entries.filter((e) => {
    if (typeFilter && e.type !== typeFilter) return false;
    if (clusterFilter && e.clusterId !== clusterFilter) return false;
    if (search) {
      const q = search.toLowerCase();
      const hay =
        `${e.type} ${clusterName(e.clusterId)} ${JSON.stringify(e.payload)}`.toLowerCase();
      if (!hay.includes(q)) return false;
    }
    return true;
  });

  function statusFor(e: AgentEvent): 'online' | 'error' | 'offline' | 'warning' {
    if (e.type.endsWith('connected') && !e.type.endsWith('disconnected')) return 'online';
    if (
      e.type.endsWith('auth_failed') ||
      e.type.endsWith('command_failed') ||
      e.type.endsWith('send_failed')
    )
      return 'error';
    if (e.type.endsWith('disconnected')) return 'offline';
    return 'warning';
  }

  function detailOf(e: AgentEvent): string {
    const p = e.payload as Record<string, unknown>;
    const parts: string[] = [];
    if (p.hostname) parts.push(String(p.hostname));
    if (p.kind) parts.push(String(p.kind));
    if (p.version) parts.push(`v${p.version}`);
    if (p.reason) parts.push(String(p.reason));
    if (p.error) parts.push(String(p.error));
    return parts.join(' · ') || '—';
  }
</script>

<PageHeader
  title="Agent events"
  subtitle="gRPC control-plane log — connections, disconnections, command outcomes"
>
  <svelte:fragment slot="actions">
    <Button variant="secondary" iconLeft="refresh-cw" on:click={refresh}>Refresh</Button>
  </svelte:fragment>
</PageHeader>

<section class="filters">
  <Input bind:value={search} placeholder="Search hostname, error, payload…" iconLeft="search" />
  <label class="sel">
    <span class="text-xs text-text-secondary">Type</span>
    <select bind:value={typeFilter}>
      <option value="">all</option>
      {#each types as t (t)}
        <option value={t}>{t.replace('agent.grpc.', '')}</option>
      {/each}
    </select>
  </label>
  <label class="sel">
    <span class="text-xs text-text-secondary">Cluster</span>
    <select bind:value={clusterFilter} on:change={refresh}>
      <option value="">all</option>
      {#each clusters as c (c.id)}
        <option value={c.id}>{c.name}</option>
      {/each}
    </select>
  </label>
</section>

<BracketFrame>
  <div class="head">
    <span class="th">Timestamp</span>
    <span class="th">Event</span>
    <span class="th">Cluster</span>
    <span class="th">Detail</span>
  </div>
  <ol class="rows">
    {#each filtered.slice(0, visibleCount) as e (e.id)}
      <li>
        <div class="row">
          <span class="ts">{formatDate(e.occurredAt, 'datetime')}</span>
          <span class="event">
            <StatusDot status={statusFor(e)} label={e.type.replace('agent.grpc.', '')} />
            <TechBadge value={e.type.replace('agent.grpc.', '')} />
          </span>
          <span class="cluster text-text-secondary">{clusterName(e.clusterId)}</span>
          <span class="detail text-text-secondary" title={JSON.stringify(e.payload, null, 2)}
            >{detailOf(e)}</span
          >
        </div>
      </li>
    {/each}
    {#if filtered.length === 0}
      <li class="empty">No agent events recorded yet.</li>
    {/if}
  </ol>
  {#if filtered.length > visibleCount}
    <div class="more">
      <Button variant="secondary" size="sm" on:click={() => (visibleCount += 200)}
        >Load 200 more · {filtered.length - visibleCount} remaining</Button
      >
    </div>
  {/if}
</BracketFrame>

<style>
  .filters {
    display: flex;
    gap: 16px;
    align-items: end;
    margin-bottom: 16px;
    flex-wrap: wrap;
  }
  .filters > :global(.field) {
    width: 320px;
    max-width: 100%;
  }
  .sel {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .sel select {
    background: var(--bg-surface);
    border: 1px solid var(--border-default);
    color: var(--text-primary);
    padding: 8px 12px;
    border-radius: var(--radius-default);
    font-family: var(--font-mono);
    font-size: var(--text-base);
  }
  .head,
  .row {
    display: grid;
    grid-template-columns: 180px 220px 180px 1fr;
    gap: 12px;
    align-items: center;
    padding: 8px 12px;
    font-size: var(--text-sm);
  }
  .head {
    background: var(--bg-surface-2);
    border-bottom: 1px solid var(--border-subtle);
  }
  .th {
    font-size: var(--text-xs);
    color: var(--text-secondary);
    letter-spacing: 0.05em;
    text-transform: uppercase;
  }
  .rows {
    list-style: none;
    margin: 0;
    padding: 0;
  }
  .rows li {
    border-bottom: 1px solid var(--border-subtle);
  }
  .row:hover {
    background: var(--bg-surface-2);
  }
  .event {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
  }
  .ts {
    font-family: var(--font-mono);
    color: var(--text-tertiary);
  }
  .detail,
  .cluster {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .empty {
    padding: 24px 12px;
    color: var(--text-secondary);
    font-size: var(--text-sm);
  }
  .more {
    display: flex;
    justify-content: center;
    padding: 12px;
  }
</style>
