<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { connectionStatus } from '$lib/stores/events';
  import StatusDot from './StatusDot.svelte';

  $: dotStatus =
    $connectionStatus === 'connected'
      ? 'online'
      : $connectionStatus === 'reconnecting'
        ? 'warning'
        : 'offline';
</script>

<span class="sse-badge" title="Live event stream · SSE: {$connectionStatus}">
  <StatusDot status={dotStatus} label={`SSE ${$connectionStatus}`} />
  <span class="sse-label">live</span>
</span>

<style>
  .sse-badge {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    padding: 4px 12px;
    border: 1px solid var(--border-default);
    border-radius: 4px;
    background: var(--bg-surface-2);
    font-size: 11px;
    color: var(--text-secondary);
  }
  .sse-label {
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
</style>
