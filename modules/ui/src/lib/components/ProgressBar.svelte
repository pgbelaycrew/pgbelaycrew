<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  export let value: number = 0;
  export let indeterminate: boolean = false;
  export let status: 'running' | 'success' | 'warning' | 'danger' = 'running';
  export let showLabel: boolean = false;
  export let ariaLabel: string;

  $: clamped = Math.max(0, Math.min(100, value));
</script>

<div class="progress-wrapper">
  <div
    class="progress status-{status}"
    role="progressbar"
    aria-valuenow={indeterminate ? undefined : clamped}
    aria-valuemin={0}
    aria-valuemax={100}
    aria-label={ariaLabel}
  >
    {#if indeterminate}
      <div class="progress-fill indeterminate"></div>
    {:else}
      <div class="progress-fill" style="width: {clamped}%;"></div>
    {/if}
  </div>
  {#if showLabel && !indeterminate}
    <span class="progress-label text-xs text-text-secondary">{Math.round(clamped)}%</span>
  {/if}
</div>

<style>
  .progress-wrapper {
    display: flex;
    align-items: center;
    gap: 8px;
    width: 100%;
  }
  .progress {
    flex: 1;
    height: 4px;
    background: var(--bg-surface-2);
    border-radius: 1px;
    overflow: hidden;
    position: relative;
  }
  .progress-fill {
    height: 100%;
    background: var(--accent);
    transition: width 240ms var(--transition-zerobyte);
  }
  .status-success .progress-fill {
    background: var(--success);
  }
  .status-warning .progress-fill {
    background: var(--warning);
  }
  .status-danger .progress-fill {
    background: var(--danger);
  }
  .indeterminate {
    width: 30%;
    animation: progress-indeterminate 1.6s linear infinite;
  }
  .progress-label {
    min-width: 40px;
    text-align: right;
    font-family: var(--font-mono);
  }
  @media (prefers-reduced-motion: reduce) {
    .indeterminate {
      animation: none;
      width: 100%;
      opacity: 0.4;
    }
  }
</style>
