<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { goto } from '$app/navigation';
  import LogOut from 'lucide-svelte/icons/log-out';
  import Logo from './Logo.svelte';
  import Breadcrumb from './Breadcrumb.svelte';
  import SseStatusBadge from './SseStatusBadge.svelte';
  import { session } from '$lib/auth/session';

  async function logout() {
    // The session lives in an HttpOnly cookie. The local store is mirrored
    // from /api/v1/auth/me on layout load — clearing the cookie via /logout
    // is what actually ends the session.
    try {
      await fetch('/api/v1/auth/logout', {
        method: 'POST',
        credentials: 'include',
        headers: { Accept: 'application/json' },
      });
    } catch {
      // Network failures shouldn't trap the user — clear local state anyway.
    }
    session.logout();
    await goto('/login');
  }

  $: avatarLetter = ($session?.name ?? $session?.email ?? '?').trim().charAt(0).toUpperCase();
  $: handle = $session?.email?.split('@')[0] ?? 'guest';
</script>

<header class="topbar">
  <a class="brand" href="/dashboard" aria-label="pgBelayCrew dashboard">
    <span class="brand-logo"><Logo size={22} /></span>
    <span class="brand-name">
      <span class="brand-pg">pg</span><span class="brand-rest"
        >Belay<span class="crew">Crew</span></span
      >
    </span>
  </a>

  <div class="breadcrumb-wrap">
    <Breadcrumb />
  </div>

  <div class="topbar-spacer"></div>

  <SseStatusBadge />

  {#if $session}
    <div class="user-chip" aria-label={`Signed in as ${$session.name}`}>
      <span class="user-chip-avatar" aria-hidden="true">{avatarLetter}</span>
      <span class="user-chip-name">{handle}</span>
      <span class="user-chip-role">{$session.role}</span>
    </div>
    <button class="btn-logout" type="button" on:click={logout} aria-label="Logout">
      <LogOut size={14} strokeWidth={1.5} />
      <span>Logout</span>
    </button>
  {:else}
    <a href="/login" class="btn-logout">Login</a>
  {/if}
</header>

<style>
  .topbar {
    height: 48px;
    display: flex;
    align-items: center;
    gap: 24px;
    padding: 0 20px;
    background: var(--bg-surface);
    border-bottom: 1px solid var(--border-subtle);
    position: sticky;
    top: 0;
    z-index: 10;
  }
  .brand {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    font-weight: 700;
    font-size: 14px;
    letter-spacing: -0.01em;
    flex-shrink: 0;
    color: var(--text-primary);
  }
  .brand-logo {
    width: 22px;
    height: 22px;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    color: var(--accent);
  }
  .brand-name {
    display: flex;
    align-items: baseline;
    gap: 1px;
  }
  .brand-pg {
    color: var(--text-tertiary);
    font-weight: 500;
  }
  .brand-rest {
    color: var(--text-primary);
  }
  .brand-rest .crew {
    color: var(--accent);
  }
  .breadcrumb-wrap {
    min-width: 0;
  }
  .topbar-spacer {
    flex: 1;
  }
  .user-chip {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    padding: 4px 12px;
    background: var(--bg-surface-2);
    border: 1px solid var(--border-default);
    border-radius: 4px;
    font-size: 12px;
    color: var(--text-secondary);
  }
  .user-chip-avatar {
    width: 16px;
    height: 16px;
    background: var(--accent-dim);
    border-radius: 2px;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    color: #000;
    font-size: 10px;
    font-weight: 700;
  }
  .user-chip-name {
    color: var(--text-primary);
  }
  .user-chip-role {
    font-size: 9px;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    color: var(--text-tertiary);
    font-weight: 600;
    margin-left: 4px;
  }
  .btn-logout {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    padding: 6px 14px;
    background: transparent;
    color: var(--text-primary);
    border: 1px solid var(--border-default);
    border-radius: 4px;
    cursor: pointer;
    font-family: inherit;
    font-size: 11px;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    font-weight: 500;
    text-decoration: none;
    transition:
      background 120ms ease,
      border-color 120ms ease;
  }
  .btn-logout:hover {
    background: var(--bg-surface-2);
    border-color: var(--border-strong);
  }
</style>
