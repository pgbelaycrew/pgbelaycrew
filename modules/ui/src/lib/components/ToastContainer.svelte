<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { toasts } from '$lib/stores/toasts';
  import Toast from './Toast.svelte';
</script>

<div class="toast-container" aria-live="polite">
  {#each $toasts as toast (toast.id)}
    <Toast {toast} />
  {/each}
</div>

<style>
  .toast-container {
    position: fixed;
    bottom: 16px;
    right: 16px;
    display: flex;
    flex-direction: column;
    gap: 8px;
    z-index: var(--z-toast);
    pointer-events: none;
  }
</style>
