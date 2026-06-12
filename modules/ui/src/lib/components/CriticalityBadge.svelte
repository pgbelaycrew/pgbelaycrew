<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import type { Criticality } from '$lib/domain';
  import { clustersCopy } from '$lib/copy/clusters';
  import { statusColor, statusBorderColor } from '$lib/status';

  export let value: Criticality;

  $: label = clustersCopy.criticality[value];
</script>

<span class="crit" style="color: {statusColor(value)}; border-color: {statusBorderColor(value)};"
  >{label}</span
>

<style>
  .crit {
    display: inline-flex;
    align-items: center;
    padding: 2px 8px;
    font-size: var(--text-xs);
    font-family: var(--font-mono);
    border-radius: var(--radius-sm);
    border: 1px solid var(--border-default);
    color: var(--text-secondary);
    text-transform: lowercase;
    letter-spacing: 0;
    background: var(--bg-surface-2);
  }
</style>
