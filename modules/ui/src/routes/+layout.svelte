<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import '../app.css';
  import { onMount } from 'svelte';
  import { browser } from '$app/environment';
  import { page } from '$app/stores';
  import Topbar from '$lib/components/Topbar.svelte';
  import Sidebar from '$lib/components/Sidebar.svelte';
  import ToastContainer from '$lib/components/ToastContainer.svelte';
  import SealOverlay from '$lib/components/SealOverlay.svelte';
  import { session } from '$lib/auth/session';
  import { events } from '$lib/stores/events';
  import { seal } from '$lib/stores/seal';

  $: pathname = $page.url.pathname;
  $: hideShell = pathname === '/login' || pathname.startsWith('/login/');

  onMount(() => {
    if (!browser) return;
    // Seal status polls regardless of session — the SealOverlay needs
    // to know the state in order to decide whether to render. Login
    // page hides the shell so the overlay won't paint there either.
    seal.start();
    if ($session) events.start();
    const unsub = session.subscribe((s) => {
      if (s) events.start();
      else events.stop();
    });
    return () => {
      unsub();
      events.stop();
      seal.stop();
    };
  });
</script>

{#if hideShell}
  <slot />
{:else}
  <div class="shell">
    <Topbar />
    <div class="shell-body">
      <Sidebar />
      <main class="main">
        <slot />
      </main>
    </div>
  </div>
{/if}
<SealOverlay />
<ToastContainer />

<style>
  .shell {
    min-height: 100vh;
    display: flex;
    flex-direction: column;
  }
  .shell-body {
    display: flex;
    flex: 1;
  }
  .main {
    flex: 1;
    padding: 32px;
    min-width: 0;
  }
  @media (max-width: 1024px) {
    .main {
      padding: 16px;
    }
  }
</style>
