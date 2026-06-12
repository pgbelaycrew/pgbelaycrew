<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { onDestroy } from 'svelte';
  import X from 'lucide-svelte/icons/x';

  export let open: boolean = false;
  export let title: string = '';
  export let width: string = '560px';
  export let onClose: (() => void) | undefined = undefined;

  let drawerEl: HTMLElement | null = null;
  const lastFocusedRef: { el: HTMLElement | null } = { el: null };
  let prevOpen = false;

  $: if (open !== prevOpen) {
    if (open && typeof document !== 'undefined') {
      lastFocusedRef.el = document.activeElement as HTMLElement | null;
      queueMicrotask(() => {
        const f = drawerEl?.querySelector<HTMLElement>(
          'button, [href], input, select, textarea, [tabindex]:not([tabindex="-1"])',
        );
        f?.focus();
      });
    } else if (!open) {
      const prev = lastFocusedRef.el;
      lastFocusedRef.el = null;
      if (prev && typeof prev.focus === 'function') {
        queueMicrotask(() => prev.focus());
      }
    }
    prevOpen = open;
  }

  function close() {
    open = false;
    onClose?.();
  }

  function onKey(e: KeyboardEvent) {
    if (!open) return;
    if (e.key === 'Escape') {
      e.preventDefault();
      close();
    }
    if (e.key === 'Tab' && drawerEl) {
      const focusables = Array.from(
        drawerEl.querySelectorAll<HTMLElement>(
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

  onDestroy(() => {
    open = false;
  });
</script>

<svelte:window on:keydown={onKey} />

{#if open}
  <div class="drawer-backdrop" on:click={close} role="presentation"></div>
  <aside
    class="drawer surface-opaque"
    role="dialog"
    aria-modal="true"
    aria-labelledby="drawer-title"
    bind:this={drawerEl}
    style="width: min({width}, calc(100vw - 32px));"
  >
    <header class="drawer-header">
      <h2 id="drawer-title" class="drawer-title heading">{title}</h2>
      <button type="button" class="drawer-close" on:click={close} aria-label="Close">
        <X size={16} strokeWidth={1.5} />
      </button>
    </header>
    <div class="drawer-body">
      <slot />
    </div>
    {#if $$slots.footer}
      <footer class="drawer-footer">
        <slot name="footer" />
      </footer>
    {/if}
  </aside>
{/if}

<style>
  .drawer-backdrop {
    position: fixed;
    inset: 0;
    background: rgba(0, 0, 0, 0.6);
    z-index: var(--z-modal);
  }
  .drawer {
    position: fixed;
    top: 0;
    right: 0;
    bottom: 0;
    background: var(--bg-surface-2);
    border-left: 1px solid var(--border-default);
    z-index: calc(var(--z-modal) + 1);
    display: flex;
    flex-direction: column;
    box-shadow: -8px 0 24px rgba(0, 0, 0, 0.4);
  }
  .drawer-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 16px 20px;
    border-bottom: 1px solid var(--border-subtle);
    flex-shrink: 0;
  }
  .drawer-title {
    margin: 0;
    font-size: var(--text-lg);
    font-weight: 500;
    color: var(--text-primary);
  }
  .drawer-close {
    background: transparent;
    border: 1px solid var(--border-default);
    color: var(--text-secondary);
    border-radius: var(--radius-sm);
    width: 28px;
    height: 28px;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    cursor: pointer;
    transition:
      color 120ms ease,
      border-color 120ms ease,
      background 120ms ease;
  }
  .drawer-close:hover {
    color: var(--accent);
    border-color: var(--accent);
    background: rgba(255, 85, 68, 0.04);
  }
  .drawer-body {
    flex: 1;
    overflow-y: auto;
    padding: 20px;
  }
  .drawer-footer {
    border-top: 1px solid var(--border-subtle);
    padding: 12px 20px;
    display: flex;
    justify-content: flex-end;
    gap: 8px;
    flex-shrink: 0;
  }
</style>
