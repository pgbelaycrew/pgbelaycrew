<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import X from 'lucide-svelte/icons/x';
  import CheckCircle from 'lucide-svelte/icons/circle-check';
  import TriangleAlert from 'lucide-svelte/icons/triangle-alert';
  import OctagonX from 'lucide-svelte/icons/octagon-x';
  import Info from 'lucide-svelte/icons/info';
  import { toasts, type Toast } from '$lib/stores/toasts';

  export let toast: Toast;

  $: Icon =
    toast.type === 'success'
      ? CheckCircle
      : toast.type === 'warning'
        ? TriangleAlert
        : toast.type === 'error'
          ? OctagonX
          : Info;

  function handleAction() {
    toast.action?.onClick();
    toasts.dismiss(toast.id);
  }
</script>

<div
  class="toast type-{toast.type}"
  role={toast.type === 'error' ? 'alert' : 'status'}
  aria-live={toast.type === 'error' ? 'assertive' : 'polite'}
>
  <span class="toast-icon" aria-hidden="true"
    ><svelte:component this={Icon} size={14} strokeWidth={1.5} /></span
  >
  <p class="toast-msg">{toast.message}</p>
  {#if toast.action}
    <button type="button" class="toast-action" on:click={handleAction}>{toast.action.label}</button>
  {/if}
  <button
    type="button"
    class="toast-close"
    on:click={() => toasts.dismiss(toast.id)}
    aria-label="Dismiss"
  >
    <X size={12} strokeWidth={1.5} />
  </button>
</div>

<style>
  .toast {
    display: flex;
    align-items: flex-start;
    gap: 8px;
    width: 360px;
    background: var(--bg-surface-2);
    border: 1px solid var(--border-default);
    border-left: 3px solid var(--accent);
    border-radius: var(--radius-default);
    padding: 12px 16px;
    font-size: var(--text-sm);
    color: var(--text-primary);
    pointer-events: auto;
    box-shadow: 0 4px 16px rgba(0, 0, 0, 0.4);
  }
  .toast.type-success {
    border-left-color: var(--success);
  }
  .toast.type-warning {
    border-left-color: var(--warning);
  }
  .toast.type-error {
    border-left-color: var(--danger);
  }
  .toast.type-info {
    border-left-color: var(--accent);
  }
  .toast-icon {
    color: var(--text-secondary);
    flex-shrink: 0;
    margin-top: 2px;
  }
  .type-success .toast-icon {
    color: var(--success);
  }
  .type-warning .toast-icon {
    color: var(--warning);
  }
  .type-error .toast-icon {
    color: var(--danger);
  }
  .toast-msg {
    flex: 1;
    margin: 0;
    line-height: 1.4;
  }
  .toast-action {
    background: transparent;
    border: 1px solid var(--border-default);
    color: var(--accent);
    font-size: var(--text-xs);
    padding: 2px 8px;
    border-radius: var(--radius-sm);
    cursor: pointer;
    flex-shrink: 0;
  }
  .toast-action:hover {
    background: var(--bg-surface-3);
  }
  .toast-close {
    background: transparent;
    border: 0;
    color: var(--text-tertiary);
    cursor: pointer;
    padding: 2px;
    border-radius: var(--radius-sm);
    display: inline-flex;
    flex-shrink: 0;
  }
  .toast-close:hover {
    color: var(--text-primary);
  }
</style>
