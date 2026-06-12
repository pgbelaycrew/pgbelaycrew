<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { page } from '$app/stores';
  import Button from '$lib/components/Button.svelte';
  import { commonCopy } from '$lib/copy/common';
  import { onMount } from 'svelte';
  import { goto } from '$app/navigation';

  $: status = $page.status;
  $: detail =
    status === 401
      ? commonCopy.errors.unauthorized
      : status === 403
        ? commonCopy.errors.forbidden
        : status === 404
          ? commonCopy.errors.notFound
          : commonCopy.errors.serverError;

  onMount(() => {
    if (status === 401) goto('/login');
  });
</script>

<section class="error-page" role="alert">
  <p class="code">{detail.code}</p>
  <h1 class="title heading">{detail.title}</h1>
  <p class="desc">{detail.description}</p>
  <div class="actions">
    {#if status === 401}
      <Button as="a" href="/login">{commonCopy.actions.goToLogin}</Button>
    {:else if status === 500}
      <Button on:click={() => location.reload()}>{commonCopy.actions.reload}</Button>
    {:else if status === 403}
      <Button on:click={() => history.back()}>{commonCopy.actions.goBack}</Button>
    {:else}
      <Button as="a" href="/dashboard">{commonCopy.actions.backToDashboard}</Button>
    {/if}
  </div>
</section>

<style>
  .error-page {
    min-height: 70vh;
    display: flex;
    flex-direction: column;
    justify-content: center;
    align-items: center;
    gap: 12px;
    text-align: center;
    padding: 32px;
  }
  .code {
    font-family: var(--font-display);
    font-size: var(--text-3xl);
    color: var(--accent);
    letter-spacing: -0.02em;
    margin: 0;
  }
  .title {
    font-size: var(--text-xl);
    font-weight: 500;
    margin: 0;
  }
  .desc {
    color: var(--text-secondary);
    max-width: 360px;
    margin: 0 0 8px;
  }
</style>
