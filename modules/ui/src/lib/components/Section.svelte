<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  export let title: string | undefined = undefined;
  export let subtitle: string | undefined = undefined;
  // When true, suppresses the top margin — useful for the very first section
  // on a page where the page header already provides separation.
  export let compact: boolean = false;
</script>

<section class="section" class:compact>
  {#if title}
    <header class="section-header">
      <h2 class="section-title">{title}</h2>
      {#if subtitle}<span class="section-meta">{subtitle}</span>{/if}
      <div class="section-actions"><slot name="actions" /></div>
    </header>
  {/if}
  <div class="section-body"><slot /></div>
</section>

<style>
  .section {
    display: flex;
    flex-direction: column;
    gap: 16px;
    margin-top: var(--space-8);
  }
  .section.compact,
  .section:first-child {
    margin-top: 0;
  }
  .section-header {
    display: flex;
    align-items: center;
    gap: var(--space-3);
  }
  .section-title {
    font-size: 16px;
    font-weight: 600;
    color: var(--text-primary);
    margin: 0;
    flex-shrink: 0;
    letter-spacing: -0.01em;
  }
  .section-meta {
    font-size: 11px;
    color: var(--text-tertiary);
    flex-shrink: 0;
    margin-left: auto;
  }
  .section-actions {
    flex-shrink: 0;
    margin-left: auto;
  }
  .section-body {
    display: flex;
    flex-direction: column;
    gap: 12px;
  }
</style>
