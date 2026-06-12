<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { onMount } from 'svelte';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import Input from '$lib/components/Input.svelte';
  import Button from '$lib/components/Button.svelte';
  import PageHeader from '$lib/components/PageHeader.svelte';
  import { apiClient } from '$lib/api';
  import { auditCopy } from '$lib/copy/audit';
  import { formatDate } from '$lib/format';
  import { toasts } from '$lib/stores/toasts';
  import type { AuditEntry } from '$lib/domain';

  let entries: AuditEntry[] = [];
  let search = '';
  let actorFilter = '';
  let visibleCount = 200;

  onMount(async () => {
    entries = await apiClient.compliance.auditLog();
    // Newest first
    entries = entries.slice().reverse();
  });

  $: filtered = entries.filter((e) => {
    if (search) {
      const q = search.toLowerCase();
      if (
        !e.action.toLowerCase().includes(q) &&
        !e.resourceId.toLowerCase().includes(q) &&
        !e.actor.toLowerCase().includes(q)
      )
        return false;
    }
    if (actorFilter && e.actor !== actorFilter) return false;
    return true;
  });

  $: actors = [...new Set(entries.map((e) => e.actor))].sort();

  // csvCell quotes a value and neutralizes spreadsheet formula injection: a
  // cell beginning with = + - @ (or a leading tab/CR) is treated as a
  // formula by Excel/Sheets, so prefix those with a single quote.
  function csvCell(v: unknown): string {
    let s = String(v ?? '');
    if (/^[=+\-@\t\r]/.test(s)) s = `'${s}`;
    return `"${s.replace(/"/g, '""')}"`;
  }

  const CSV_EXPORT_LIMIT = 5000;

  function exportCsv() {
    const header = 'id,timestamp,actor,action,resource_type,resource_id,status,hash\n';
    const rows = filtered.slice(0, CSV_EXPORT_LIMIT);
    const truncated = filtered.length > CSV_EXPORT_LIMIT;
    const body = rows
      .map((e) =>
        [e.id, e.timestamp, e.actor, e.action, e.resourceType, e.resourceId, e.status, e.hash]
          .map(csvCell)
          .join(','),
      )
      .join('\n');
    const blob = new Blob([header + body], { type: 'text/csv' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = `audit-${new Date().toISOString().slice(0, 10)}.csv`;
    a.click();
    URL.revokeObjectURL(url);
    // [M12] The export caps at CSV_EXPORT_LIMIT rows. Don't claim a clean
    // success when rows were dropped — warn so the operator knows to narrow
    // the filter (or page) to capture the rest.
    if (truncated) {
      toasts.warning(
        `Exported the first ${CSV_EXPORT_LIMIT.toLocaleString()} of ${filtered.length.toLocaleString()} rows — narrow the filters to export the rest.`,
      );
    } else {
      toasts.success(`Audit exported as CSV (${rows.length.toLocaleString()} rows)`);
    }
  }
</script>

<PageHeader title={auditCopy.list.title} subtitle="Hash-chained immutable audit trail">
  <svelte:fragment slot="actions">
    <Button variant="secondary" iconLeft="download" on:click={exportCsv}
      >{auditCopy.list.exportCsv}</Button
    >
  </svelte:fragment>
</PageHeader>

<section class="filters">
  <Input bind:value={search} placeholder={auditCopy.list.search} iconLeft="search" />
  <label class="actor-filter">
    <span class="text-xs text-text-secondary">{auditCopy.list.actor}</span>
    <select bind:value={actorFilter}>
      <option value="">all</option>
      {#each actors as a (a)}
        <option value={a}>{a}</option>
      {/each}
    </select>
  </label>
</section>

<BracketFrame>
  <div class="head">
    <span class="th">{auditCopy.list.timestamp}</span>
    <span class="th">{auditCopy.list.actor}</span>
    <span class="th">{auditCopy.list.action}</span>
    <span class="th">{auditCopy.list.resource}</span>
    <span class="th">{auditCopy.list.status}</span>
  </div>
  <ol class="rows">
    {#each filtered.slice(0, visibleCount) as e (e.id)}
      <li>
        <a href={`/audit/${e.id}`} class="row">
          <span class="ts">{formatDate(e.timestamp, 'datetime')}</span>
          <span class="actor text-text-secondary">{e.actor}</span>
          <span class="action"><TechBadge value={e.action} /></span>
          <span class="resource text-text-secondary">{e.resourceType}/{e.resourceId}</span>
          <span class="status status-{e.status}">
            <StatusDot
              status={e.status === 'success'
                ? 'online'
                : e.status === 'failure'
                  ? 'error'
                  : 'offline'}
              label={e.status}
            />
            <span class="status-label">
              {e.status === 'success' ? 'Success' : e.status === 'failure' ? 'Failure' : 'Info'}
            </span>
          </span>
        </a>
      </li>
    {/each}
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
  .actor-filter {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .actor-filter select {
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
    grid-template-columns: 180px 180px 200px 1fr 110px;
    gap: 12px;
    align-items: center;
    padding: 8px 12px;
    font-size: var(--text-sm);
  }
  .status {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
    overflow: hidden;
    white-space: nowrap;
  }
  .status-label {
    font-size: var(--text-xs);
    color: var(--text-secondary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .status-success .status-label {
    color: var(--success);
  }
  .status-failure .status-label {
    color: var(--danger);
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
  .row {
    color: var(--text-primary);
  }
  .row:hover {
    background: var(--bg-surface-2);
  }
  .ts {
    font-family: var(--font-mono);
    color: var(--text-tertiary);
  }
  .resource {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .more {
    display: flex;
    justify-content: center;
    padding: 12px;
  }
</style>
