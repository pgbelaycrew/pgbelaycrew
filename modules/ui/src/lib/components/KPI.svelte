<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import Skeleton from './Skeleton.svelte';
  import ArrowUp from 'lucide-svelte/icons/arrow-up';
  import ArrowDown from 'lucide-svelte/icons/arrow-down';
  import Minus from 'lucide-svelte/icons/minus';

  export let label: string;
  export let value: string | number = '';
  export let unit: string | undefined = undefined;
  export let delta:
    | {
        value: string;
        direction: 'up' | 'down' | 'flat';
        status?: 'success' | 'warning' | 'danger' | 'info' | 'neutral';
      }
    | undefined = undefined;
  export let status: string = 'neutral';
  export let size: 'md' | 'lg' = 'md';
  export let loading = false;

  $: ariaLabel = `${label}: ${value}${unit ?? ''}${
    delta ? `, ${delta.value} ${delta.direction}` : ''
  }`;
</script>

<div class="kpi" aria-label={ariaLabel}>
  <div class="kpi-label tracking-label text-xs text-text-secondary">{label}</div>

  {#if loading}
    <Skeleton width="80px" height={size === 'lg' ? '40px' : '28px'} />
  {:else}
    <div class="kpi-value status-{status} size-{size}">
      <span class="value">{value}</span>
      {#if unit}<span class="unit text-text-secondary">{unit}</span>{/if}
    </div>
  {/if}

  {#if delta && !loading}
    <div class="kpi-delta delta-{delta.status ?? 'neutral'}">
      {#if delta.direction === 'up'}
        <ArrowUp size={12} strokeWidth={1.5} />
      {:else if delta.direction === 'down'}
        <ArrowDown size={12} strokeWidth={1.5} />
      {:else}
        <Minus size={12} strokeWidth={1.5} />
      {/if}
      <span>{delta.value}</span>
    </div>
  {/if}
</div>

<style>
  .kpi {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .kpi-label {
    font-weight: 500;
  }
  .kpi-value {
    font-family: var(--font-display);
    line-height: 1.1;
    letter-spacing: -0.02em;
    color: var(--text-primary);
    display: flex;
    align-items: baseline;
    gap: 6px;
  }
  .kpi-value.size-md {
    font-size: var(--text-2xl);
  }
  .kpi-value.size-lg {
    font-size: var(--text-3xl);
  }
  .kpi-value.status-success {
    color: var(--success);
  }
  .kpi-value.status-warning {
    color: var(--warning);
  }
  .kpi-value.status-danger {
    color: var(--danger);
  }
  .kpi-value.status-info {
    color: var(--info);
  }
  .unit {
    font-size: var(--text-md);
  }
  .kpi-delta {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    font-size: var(--text-xs);
    color: var(--text-secondary);
  }
  .delta-success {
    color: var(--success);
  }
  .delta-warning {
    color: var(--warning);
  }
  .delta-danger {
    color: var(--danger);
  }
  .delta-info {
    color: var(--info);
  }
</style>
