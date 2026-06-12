<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import Loader from 'lucide-svelte/icons/loader-circle';
  import { iconRegistry } from './icons';

  export let variant: 'primary' | 'secondary' | 'filled' | 'danger' | 'dangerSolid' = 'secondary';
  export let size: 'sm' | 'md' | 'lg' = 'md';
  export let loading: boolean = false;
  export let disabled: boolean = false;
  export let as: 'button' | 'a' = 'button';
  export let href: string | undefined = undefined;
  export let iconLeft: string | undefined = undefined;
  export let iconRight: string | undefined = undefined;
  export let fullWidth: boolean = false;
  export let type: 'button' | 'submit' | 'reset' = 'button';
  export let ariaLabel: string | undefined = undefined;

  $: blocked = disabled || loading;

  $: LeftIcon = iconLeft ? (iconRegistry[iconLeft] ?? null) : null;
  $: RightIcon = iconRight ? (iconRegistry[iconRight] ?? null) : null;
</script>

<svelte:element
  this={as}
  class="btn btn-{variant} btn-{size} {fullWidth ? 'btn-full' : ''}"
  href={as === 'a' ? href : undefined}
  type={as === 'button' ? type : undefined}
  disabled={as === 'button' ? blocked : undefined}
  role={as === 'a' ? 'link' : 'button'}
  aria-disabled={blocked}
  aria-busy={loading}
  aria-label={ariaLabel}
  on:click
  on:focus
  on:blur
  on:keydown
>
  {#if loading}
    <span class="btn-spinner" aria-hidden="true">
      <Loader size={14} strokeWidth={1.5} />
    </span>
  {:else if LeftIcon}
    <span class="btn-icon" aria-hidden="true"
      ><svelte:component this={LeftIcon} size={14} strokeWidth={1.5} /></span
    >
  {/if}

  <span class="btn-label"><slot /></span>

  {#if RightIcon && !loading}
    <span class="btn-icon" aria-hidden="true"
      ><svelte:component this={RightIcon} size={14} strokeWidth={1.5} /></span
    >
  {/if}
</svelte:element>

<style>
  .btn {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    gap: 6px;
    font-family: var(--font-mono);
    font-weight: 500;
    letter-spacing: 0.02em;
    border: 1px solid transparent;
    border-radius: var(--radius-default);
    cursor: pointer;
    transition: background 120ms var(--transition-zerobyte);
    text-decoration: none;
    white-space: nowrap;
  }
  .btn[aria-disabled='true'],
  .btn:disabled {
    opacity: 0.5;
    cursor: not-allowed;
  }
  .btn-full {
    width: 100%;
  }
  .btn-sm {
    font-size: var(--text-xs);
    padding: 4px 12px;
  }
  .btn-md {
    font-size: var(--text-sm);
    padding: 8px 16px;
  }
  .btn-lg {
    font-size: var(--text-base);
    padding: 12px 24px;
  }
  .btn-primary {
    background: var(--accent);
    color: #000;
    border-color: var(--accent);
  }
  .btn-primary:hover:not([aria-disabled='true']) {
    background: var(--accent-hover);
  }
  .btn-secondary {
    background: transparent;
    color: var(--text-primary);
    border-color: var(--border-default);
  }
  .btn-secondary:hover:not([aria-disabled='true']) {
    background: var(--bg-surface-2);
    border-color: var(--border-strong);
  }
  /* Solid neutral — same shape as secondary but with a filled surface so action
     bars (cluster header, page actions) read as solid actionable buttons. */
  .btn-filled {
    background: var(--bg-surface-2);
    color: var(--text-primary);
    border-color: var(--border-default);
  }
  .btn-filled:hover:not([aria-disabled='true']) {
    background: var(--bg-surface-3);
    border-color: var(--border-strong);
  }
  .btn-danger {
    background: transparent;
    color: var(--danger);
    border-color: var(--danger-dim);
  }
  .btn-danger:hover:not([aria-disabled='true']) {
    background: rgba(239, 68, 68, 0.1);
  }
  /* Solid destructive — used for high-stakes calls (Delete cluster) so the
     button reads as immediately destructive without relying on transparency. */
  .btn-dangerSolid {
    background: var(--danger-dim);
    color: #fff;
    border-color: var(--danger);
  }
  .btn-dangerSolid:hover:not([aria-disabled='true']) {
    background: var(--danger);
  }
  .btn-spinner :global(svg) {
    animation: spin 0.8s linear infinite;
  }
  .btn-icon,
  .btn-spinner {
    display: inline-flex;
  }
</style>
