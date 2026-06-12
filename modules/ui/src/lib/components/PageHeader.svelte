<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  export let title: string;
  export let subtitle: string | undefined = undefined;
</script>

<header class="page-header">
  <div class="page-header-text">
    <h1 class="page-title heading">{title}</h1>
    {#if subtitle}<p class="page-subtitle text-sm text-text-secondary">{subtitle}</p>{/if}
  </div>
  <div class="page-actions">
    <slot name="actions" />
  </div>
</header>

<style>
  .page-header {
    display: flex;
    align-items: flex-end;
    justify-content: space-between;
    gap: 16px;
    margin-bottom: 24px;
  }
  .page-header-text {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .page-title {
    font-size: var(--text-2xl);
    font-weight: 500;
    margin: 0;
  }
  .page-subtitle {
    margin: 0;
  }
  .page-actions {
    display: flex;
    gap: 8px;
    flex-wrap: wrap;
  }
</style>
