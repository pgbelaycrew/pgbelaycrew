<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { onDestroy } from 'svelte';
  import OctagonX from 'lucide-svelte/icons/octagon-x';
  import Button from './Button.svelte';
  import Input from './Input.svelte';
  import { commonCopy } from '$lib/copy/common';

  export let open: boolean = false;
  export let title: string;
  export let variant: 'neutral' | 'destructive' = 'neutral';
  export let confirmText: string = commonCopy.actions.confirm;
  export let cancelText: string = commonCopy.actions.cancel;
  export let verbatim: string | undefined = undefined;
  export let loading: boolean = false;
  /** External gate for the confirm button (e.g. required-field validation). */
  export let disabled: boolean = false;
  export let onConfirm: (() => void | Promise<void>) | undefined = undefined;
  export let onCancel: (() => void) | undefined = undefined;
  /** Hide the confirm button — useful for info modals where actions live in the body. */
  export let hideConfirm: boolean = false;
  // Size = max-width tier. Default `md` keeps the historical 560px; pages
  // that need to render wide content (SQL terminals, table dumps, …)
  // bump to `lg` / `xl`.
  export let size: 'sm' | 'md' | 'lg' | 'xl' = 'md';

  let typed = '';
  let dialogEl: HTMLDivElement | null = null;
  // `lastFocusedRef` is a plain object NOT tracked by Svelte's reactivity.
  // Storing the focused element via `let lastFocused = …` would re-trigger any
  // `$:` block that references it — `queueMicrotask` writes inside such a block
  // would loop forever (Svelte 4 invalidates without equality check).
  const lastFocusedRef: { el: HTMLElement | null } = { el: null };
  // Track previous `open` value so we can detect transitions without reading
  // `lastFocused`-style state from inside the reactive block.
  let prevOpen = false;

  $: confirmDisabled =
    loading || disabled || (variant === 'destructive' && verbatim ? typed !== verbatim : false);

  // Manage focus on open/close transitions only. Reads only `open` and
  // `prevOpen`; writes only `prevOpen` (transition flag) and `typed` (cleared
  // on close). No reactive write to focus refs.
  $: if (open !== prevOpen) {
    if (open && typeof document !== 'undefined') {
      const previouslyFocused = document.activeElement as HTMLElement | null;
      lastFocusedRef.el = previouslyFocused;
      queueMicrotask(() => {
        if (dialogEl) {
          const focusable = dialogEl.querySelector<HTMLElement>(
            'button, [href], input, select, textarea, [tabindex]:not([tabindex="-1"])',
          );
          focusable?.focus();
        }
      });
    } else if (!open) {
      typed = '';
      const prev = lastFocusedRef.el;
      lastFocusedRef.el = null;
      if (prev && typeof prev.focus === 'function') {
        queueMicrotask(() => prev.focus());
      }
    }
    prevOpen = open;
  }

  function close() {
    if (loading) return;
    open = false;
    onCancel?.();
  }

  async function confirm() {
    if (confirmDisabled) return;
    if (onConfirm) await onConfirm();
    if (!loading) open = false;
  }

  function onKey(e: KeyboardEvent) {
    if (!open) return;
    if (e.key === 'Escape') {
      e.preventDefault();
      close();
    }
    if (e.key === 'Tab' && dialogEl) {
      const focusables = Array.from(
        dialogEl.querySelectorAll<HTMLElement>(
          'button, [href], input, select, textarea, [tabindex]:not([tabindex="-1"])',
        ),
      ).filter((el) => !el.hasAttribute('disabled'));
      if (focusables.length === 0) return;
      const first = focusables[0]!;
      const last = focusables[focusables.length - 1]!;
      if (e.shiftKey && document.activeElement === first) {
        last.focus();
        e.preventDefault();
      } else if (!e.shiftKey && document.activeElement === last) {
        first.focus();
        e.preventDefault();
      }
    }
  }

  function onBackdropClick() {
    if (variant === 'destructive') return;
    close();
  }

  onDestroy(() => {
    typed = '';
  });
</script>

<svelte:window on:keydown={onKey} />

{#if open}
  <div class="backdrop" on:click={onBackdropClick} role="presentation"></div>
  <div
    class="modal surface-opaque variant-{variant} size-{size}"
    role="dialog"
    aria-modal="true"
    aria-labelledby="modal-title"
    bind:this={dialogEl}
  >
    <header class="modal-header">
      {#if variant === 'destructive'}
        <span class="modal-warn-icon" aria-hidden="true"
          ><OctagonX size={18} strokeWidth={1.5} /></span
        >
      {/if}
      <h2 id="modal-title" class="modal-title heading">{title}</h2>
    </header>

    <div class="modal-body">
      <slot />
      {#if variant === 'destructive' && verbatim}
        <div class="verbatim">
          <p class="text-sm text-text-secondary">
            Type <code class="font-mono text-accent">{verbatim}</code> to confirm.
          </p>
          <Input bind:value={typed} placeholder={verbatim} ariaLabel="Confirmation phrase" />
        </div>
      {/if}
    </div>

    <footer class="modal-footer">
      <Button variant="secondary" on:click={close} disabled={loading}>{cancelText}</Button>
      {#if !hideConfirm}
        <Button
          variant={variant === 'destructive' ? 'danger' : 'primary'}
          {loading}
          disabled={confirmDisabled}
          on:click={confirm}
        >
          {confirmText}
        </Button>
      {/if}
    </footer>
  </div>
{/if}

<style>
  .backdrop {
    position: fixed;
    inset: 0;
    background: rgba(0, 0, 0, 0.55);
    z-index: var(--z-modal);
  }
  .modal {
    position: fixed;
    top: 50%;
    left: 50%;
    transform: translate(-50%, -50%);
    background: var(--bg-surface-2);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    width: min(560px, calc(100vw - 32px));
    max-height: calc(100vh - 64px);
    overflow: auto;
    padding: 24px;
    z-index: calc(var(--z-modal) + 1);
    display: flex;
    flex-direction: column;
    gap: 16px;
    box-shadow: 0 24px 64px rgba(0, 0, 0, 0.55);
  }
  .modal.size-sm {
    width: min(420px, calc(100vw - 32px));
  }
  .modal.size-lg {
    width: min(920px, calc(100vw - 32px));
  }
  .modal.size-xl {
    width: min(1200px, calc(100vw - 32px));
  }
  .modal.variant-destructive {
    border-color: var(--danger);
  }
  .modal-header {
    display: flex;
    align-items: center;
    gap: 8px;
  }
  .modal-warn-icon {
    color: var(--danger);
    display: inline-flex;
  }
  .modal-title {
    margin: 0;
    font-size: var(--text-lg);
    font-weight: 500;
  }
  .modal-body {
    display: flex;
    flex-direction: column;
    gap: 12px;
    color: var(--text-secondary);
    font-size: var(--text-base);
  }
  .verbatim {
    margin-top: 8px;
    display: flex;
    flex-direction: column;
    gap: 6px;
  }
  .verbatim code {
    background: var(--bg-surface);
    padding: 1px 6px;
    border-radius: var(--radius-sm);
  }
  .modal-footer {
    display: flex;
    justify-content: flex-end;
    gap: 8px;
  }
</style>
