<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  export let width: string = '100%';
  export let height: string = '16px';
  export let radius: 'sm' | 'default' | 'md' | 'circle' = 'default';
  export let lines: number = 1;

  const radiusMap = {
    sm: 'var(--radius-sm)',
    default: 'var(--radius-default)',
    md: 'var(--radius-md)',
    circle: '50%',
  } as const;
  $: br = radiusMap[radius];
</script>

{#if lines === 1}
  <span
    class="skeleton"
    aria-hidden="true"
    style="width: {width}; height: {height}; border-radius: {br}; display: inline-block;"
  ></span>
{:else}
  <div class="skeleton-stack" aria-hidden="true">
    {#each Array.from({ length: lines }, (_, i) => i) as i (i)}
      <span
        class="skeleton"
        style="width: {i === lines - 1
          ? '60%'
          : width}; height: {height}; border-radius: {br}; display: block;"
      ></span>
    {/each}
  </div>
{/if}

<style>
  .skeleton-stack {
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
</style>
