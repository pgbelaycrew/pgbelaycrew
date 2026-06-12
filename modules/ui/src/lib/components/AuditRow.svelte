<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import type { AuditEntry } from '$lib/domain';
  import StatusDot from './StatusDot.svelte';
  import TechBadge from './TechBadge.svelte';
  import { formatDate } from '$lib/format';
  import { statusColor } from '$lib/status';

  export let entry: AuditEntry;
  export let compact: boolean = false;

  $: dot = entry.status === 'success' ? 'online' : entry.status === 'failure' ? 'error' : 'offline';
  $: statusText =
    entry.status === 'success' ? 'Success' : entry.status === 'failure' ? 'Failure' : 'Info';
  // Label colour from the shared status→token map (L7). Only success/failure
  // are tinted; any other status inherits the default `.status-label` colour,
  // matching the previous CSS which only declared `.status-success`/`-failure`.
  $: labelColor =
    entry.status === 'success' || entry.status === 'failure' ? statusColor(entry.status) : '';
</script>

<a class="row" class:compact href={`/audit/${entry.id}`}>
  <span class="cell ts text-text-tertiary">{formatDate(entry.timestamp, 'datetime')}</span>
  <span class="cell actor">{entry.actor}</span>
  <span class="cell action"><TechBadge value={entry.action} /></span>
  <span class="cell resource text-text-secondary">{entry.resourceType}/{entry.resourceId}</span>
  <span class="cell status">
    <StatusDot status={dot} label={entry.status} />
    <span class="status-label" style:color={labelColor || null}>{statusText}</span>
  </span>
</a>

<style>
  .row {
    display: grid;
    grid-template-columns: 180px 200px 220px 1fr 110px;
    gap: 12px;
    align-items: center;
    padding: 8px 12px;
    border-bottom: 1px solid var(--border-subtle);
    font-size: var(--text-sm);
    color: var(--text-primary);
  }
  .row:hover {
    background: var(--bg-surface-2);
  }
  .row.compact {
    padding: 6px 12px;
    font-size: var(--text-xs);
    grid-template-columns: 160px 180px 200px 1fr 100px;
  }
  .status {
    display: inline-flex;
    align-items: center;
    gap: 6px;
  }
  .status-label {
    font-size: var(--text-xs);
    color: var(--text-secondary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .actor {
    color: var(--text-secondary);
  }
  .ts {
    font-family: var(--font-mono);
  }
  .action {
    overflow: hidden;
  }
  .resource {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  @media (max-width: 1024px) {
    .row,
    .row.compact {
      grid-template-columns: 1fr 1fr 90px;
    }
    .ts,
    .resource {
      display: none;
    }
  }
</style>
