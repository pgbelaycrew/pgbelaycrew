<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { goto } from '$app/navigation';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import PageHeader from '$lib/components/PageHeader.svelte';
  import { apiClient } from '$lib/api';
  import { canDo } from '$lib/auth/rbac';
  import { storageCopy } from '$lib/copy/storage';
  import { formatBytes, formatDate } from '$lib/format';
  import type { StorageBackend } from '$lib/domain';

  import type { StorageUsageReport } from '$lib/api';

  let backends: StorageBackend[] = [];
  let usage: Record<string, StorageUsageReport> = {};
  let usageLoading = true;

  onMount(async () => {
    backends = await apiClient.storageBackends.list();
    // CloudWatch query runs async after the list lands so the page is
    // interactive immediately; the usage row fills in when the (slower)
    // metric returns.
    apiClient.storageBackends.listUsage().then((u) => {
      usage = u;
      usageLoading = false;
    });
  });
</script>

<PageHeader title={storageCopy.list.title} subtitle="S3-compatible buckets used for backups" />

<div class="grid">
  {#if canDo('storage.create')}
    <button
      type="button"
      class="add-card"
      on:click={() => goto('/storage-backends/new')}
      aria-label={storageCopy.list.create}
    >
      <span class="add-icon" aria-hidden="true">+</span>
      <span class="add-title">{storageCopy.list.create}</span>
      <span class="add-meta">S3-compatible bucket for backups</span>
    </button>
  {/if}
  {#each backends as b (b.id)}
    <BracketFrame
      interactive
      ariaLabel={`Open ${b.name}`}
      as="button"
      on:click={() => goto(`/storage-backends/${b.id}`)}
    >
      <article class="card">
        <header class="head">
          <span class="name text-accent">{b.name}</span>
          <StatusDot
            status={b.status === 'connected'
              ? 'online'
              : b.status === 'degraded'
                ? 'warning'
                : 'error'}
            label={b.status}
          />
        </header>
        <dl class="kv">
          <dt>{storageCopy.fields.type}</dt>
          <dd><TechBadge value={b.type} /></dd>
          <dt>{storageCopy.fields.provider}</dt>
          <dd><TechBadge value={b.provider} /></dd>
          <dt>{storageCopy.fields.endpoint}</dt>
          <dd class="text-text-secondary">{b.endpoint}</dd>
          <dt>{storageCopy.fields.bucket}</dt>
          <dd><TechBadge value={b.bucket} /></dd>
          <dt>{storageCopy.fields.versioning}</dt>
          <dd>{b.versioning ? '✓ enabled' : '⚠ disabled'}</dd>
          <dt>{storageCopy.fields.objectLock}</dt>
          <dd>{b.objectLock ? '✓ enabled' : '⚠ disabled'}</dd>
          <dt>{storageCopy.fields.clustersUsing}</dt>
          <dd>{b.clustersUsing.length}</dd>
          <dt>{storageCopy.fields.usage}</dt>
          <dd class="usage">
            {#if usageLoading}
              <span class="usage-skeleton skeleton" aria-label="Loading usage">…</span>
            {:else}
              {@const u = usage[b.id]}
              {#if u}
                <span class="usage-value">{formatBytes(u.usageBytes)}</span>
                <span class="usage-meta">· {u.objectCount} objects</span>
                <span
                  class="usage-source"
                  title={`${u.source.api} → ${u.source.metric} · ${u.source.cadence}`}
                >
                  via {u.source.service} · refreshed {formatDate(u.refreshedAt, 'relative')}
                </span>
              {:else}
                <span class="text-text-tertiary">—</span>
              {/if}
            {/if}
          </dd>
          <dt>{storageCopy.fields.lastChecked}</dt>
          <dd class="text-text-tertiary">{formatDate(b.lastCheckedAt, 'relative')}</dd>
        </dl>
      </article>
    </BracketFrame>
  {/each}
</div>

<style>
  .grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(360px, 1fr));
    gap: 16px;
  }
  /* Mirrors the "Add restore point" tile in
     routes/clusters/[id]/restore-points/+page.svelte: dashed accent
     border, circled plus glyph, accent-coloured title. Matches the
     enrolment CTA style introduced in the configuration page. */
  .add-card {
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    gap: 8px;
    min-height: 160px;
    background: transparent;
    border: 1px dashed var(--border-default);
    border-radius: var(--radius-sm);
    color: var(--accent);
    font-family: inherit;
    cursor: pointer;
    padding: 20px;
    transition:
      border-color 120ms ease,
      background 120ms ease;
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
  .kv {
    display: grid;
    grid-template-columns: 140px 1fr;
    gap: 4px 12px;
    margin: 0;
    font-size: var(--text-xs);
  }
  .kv dt {
    color: var(--text-tertiary);
  }
  .kv dd {
    margin: 0;
    color: var(--text-primary);
  }
  .usage {
    display: flex;
    flex-wrap: wrap;
    gap: 4px 8px;
    align-items: baseline;
  }
  .usage-value {
    font-family: var(--font-mono);
    font-weight: 500;
  }
  .usage-meta {
    color: var(--text-tertiary);
  }
  .usage-source {
    flex-basis: 100%;
    font-size: 10px;
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .usage-skeleton {
    display: inline-block;
    width: 80px;
    height: 12px;
    border-radius: 2px;
  }
</style>
