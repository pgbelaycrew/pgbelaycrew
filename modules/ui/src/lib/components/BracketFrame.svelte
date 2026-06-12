<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  export let interactive = false;
  export let padding: 'sm' | 'md' | 'lg' = 'md';
  export let bordered = false;
  export let as: 'div' | 'a' | 'button' = 'div';
  export let href: string | undefined = undefined;
  export let ariaLabel: string | undefined = undefined;

  $: paddingClass = padding === 'sm' ? 'p-3' : padding === 'lg' ? 'p-6' : 'p-4';
</script>

<svelte:element
  this={as}
  class="bracket-frame relative {interactive ? 'interactive cursor-pointer' : ''}"
  href={as === 'a' ? href : undefined}
  type={as === 'button' ? 'button' : undefined}
  role={as === 'a' ? 'link' : as === 'button' || interactive ? 'button' : 'presentation'}
  aria-label={ariaLabel}
  on:click
  on:mouseenter
  on:mouseleave
  on:focus
  on:blur
  on:keydown
>
  <span class="bracket bracket-tl"></span>
  <span class="bracket bracket-tr"></span>
  <span class="bracket bracket-bl"></span>
  <span class="bracket bracket-br"></span>
  <div
    class="bracket-content {paddingClass} {bordered ? 'border border-border' : ''}"
    class:rounded={true}
  >
    <slot />
  </div>
</svelte:element>

<style>
  .bracket-frame {
    display: block;
    padding: 8px;
    color: inherit;
    text-decoration: none;
    background: transparent;
    border: 0;
  }
  button.bracket-frame {
    width: 100%;
    text-align: left;
  }
  .bracket {
    position: absolute;
    width: 16px;
    height: 16px;
    border: 1.5px solid var(--border-bracket);
    pointer-events: none;
    transition: border-color 120ms var(--transition-zerobyte);
  }
  .bracket-tl {
    top: 0;
    left: 0;
    border-right: none;
    border-bottom: none;
  }
  .bracket-tr {
    top: 0;
    right: 0;
    border-left: none;
    border-bottom: none;
  }
  .bracket-bl {
    bottom: 0;
    left: 0;
    border-right: none;
    border-top: none;
  }
  .bracket-br {
    bottom: 0;
    right: 0;
    border-left: none;
    border-top: none;
  }
  .bracket-content {
    background: var(--bg-surface);
    border-radius: var(--radius-default);
    height: 100%;
  }
  .bracket-frame.interactive:hover .bracket,
  .bracket-frame.interactive:focus-visible .bracket {
    border-color: var(--accent);
  }
</style>
