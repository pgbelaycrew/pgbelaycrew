<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { toasts } from '$lib/stores/toasts';
  import { commonCopy } from '$lib/copy/common';

  export let value: string = '';
  export let truncate: number | undefined = undefined;
  export let tooltip: string | undefined = undefined;
  export let copyable: boolean = false;
  export let variant: 'default' | 'accent' | 'success' | 'delta' | 'pitr' | 'warning' | 'danger' =
    'default';

  $: shouldTruncate = truncate !== undefined && value.length > truncate;
  $: shown = shouldTruncate ? `${value.slice(0, truncate as number)}…` : value;
  $: tip = tooltip ?? (shouldTruncate ? value : undefined);

  async function copy(): Promise<void> {
    if (!copyable || !value) return;
    try {
      if (typeof navigator !== 'undefined' && 'clipboard' in navigator) {
        await navigator.clipboard.writeText(value);
        toasts.success(commonCopy.actions.copied);
      }
    } catch {
      toasts.error('Could not copy to clipboard');
    }
  }
</script>

{#if copyable}
  <button
    type="button"
    class="tech-badge variant-{variant} clickable"
    on:click={copy}
    title={tip}
    aria-label="Copy {value}"
  >
    {#if $$slots.default}<slot />{:else}{shown}{/if}
  </button>
{:else}
  <span class="tech-badge variant-{variant}" title={tip}>
    {#if $$slots.default}<slot />{:else}{shown}{/if}
  </span>
{/if}

<style>
  .tech-badge {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    padding: 2px 8px;
    font-family: var(--font-mono);
    font-size: var(--text-xs);
    background: var(--bg-surface-2);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-sm);
    color: var(--text-primary);
    letter-spacing: 0;
    line-height: 1.4;
    white-space: nowrap;
  }
  .tech-badge.variant-accent {
    color: var(--accent);
    border-color: rgba(255, 85, 68, 0.3);
    background: rgba(255, 85, 68, 0.08);
  }
  .tech-badge.variant-success {
    color: var(--success);
    border-color: rgba(34, 197, 94, 0.3);
    background: rgba(34, 197, 94, 0.08);
  }
  .tech-badge.variant-delta {
    color: var(--backup-delta);
    border-color: rgba(6, 182, 212, 0.35);
    background: rgba(6, 182, 212, 0.1);
  }
  .tech-badge.variant-pitr {
    color: var(--pitr-marker);
    border-color: rgba(249, 115, 22, 0.3);
    background: rgba(249, 115, 22, 0.08);
  }
  .tech-badge.variant-warning {
    color: var(--warning);
    border-color: rgba(234, 179, 8, 0.3);
    background: rgba(234, 179, 8, 0.08);
  }
  .tech-badge.variant-danger {
    color: var(--danger);
    border-color: rgba(239, 68, 68, 0.3);
    background: rgba(239, 68, 68, 0.08);
  }
  button.tech-badge {
    cursor: pointer;
    transition: background 120ms var(--transition-zerobyte);
  }
  button.tech-badge:hover {
    background: var(--bg-surface-3);
  }
</style>
