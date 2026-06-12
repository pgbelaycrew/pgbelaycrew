<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { page } from '$app/stores';
  import { goto } from '$app/navigation';
  import { onDestroy } from 'svelte';
  import LayoutDashboard from 'lucide-svelte/icons/layout-dashboard';
  import Database from 'lucide-svelte/icons/database';
  import ShieldCheck from 'lucide-svelte/icons/shield-check';
  import Bookmark from 'lucide-svelte/icons/bookmark';
  import Settings2 from 'lucide-svelte/icons/settings-2';
  import ScrollText from 'lucide-svelte/icons/scroll-text';
  import History from 'lucide-svelte/icons/history';
  import HardDrive from 'lucide-svelte/icons/hard-drive';
  import KeyRound from 'lucide-svelte/icons/key-round';
  import Users from 'lucide-svelte/icons/users';
  import ClusterSelector from './ClusterSelector.svelte';
  import { hasRole } from '$lib/auth/rbac';
  import { session } from '$lib/auth/session';
  import { commonCopy } from '$lib/copy/common';
  import { APP_VERSION } from '$lib/buildInfo';

  interface NavItem {
    label: string;
    href: string;
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    icon: any;
    kbd?: string;
    match: string[];
    exact?: boolean;
    show: boolean;
  }

  function isActive(pathname: string, matches: string[], exact = false): boolean {
    if (matches.length === 0) return false;
    return matches.some((m) =>
      exact ? pathname === m : pathname === m || pathname.startsWith(m + '/'),
    );
  }

  // All reactivity is concentrated here. `decorated` is the rendered list with `active`
  // already computed — so the template doesn't need to call any function and Svelte
  // re-evaluates correctly when `$page.url.pathname` changes.
  $: pathname = $page.url.pathname;
  $: pathParts = pathname.split('/').filter(Boolean);
  // `/clusters/new` is the onboarding wizard, not a cluster context — don't treat
  // its second path segment as an id, otherwise the cluster-scoped nav appears
  // before the cluster actually exists.
  $: activeClusterId =
    pathParts[0] === 'clusters' && pathParts[1] && pathParts[1] !== 'new' ? pathParts[1] : '';

  // Top item — outside the cluster context.
  $: globalTop = ((): NavItem[] => {
    void $session;
    return [
      {
        label: commonCopy.breadcrumb.dashboard,
        href: '/dashboard',
        icon: LayoutDashboard,
        kbd: 'gd',
        match: ['/dashboard'],
        show: true,
      },
    ];
  })();

  // Per-cluster items (visible only when a cluster context is active).
  $: clusterItems = ((): NavItem[] => {
    void $session;
    if (!activeClusterId) return [];
    const cidPrefix = `/clusters/${activeClusterId}`;
    return [
      {
        label: 'Overview',
        href: cidPrefix,
        icon: LayoutDashboard,
        kbd: 'go',
        match: [cidPrefix],
        exact: true,
        show: true,
      },
      {
        label: commonCopy.breadcrumb['restore-points'],
        href: `${cidPrefix}/restore-points`,
        icon: Bookmark,
        kbd: 'gr',
        match: [`${cidPrefix}/restore-points`],
        show: true,
      },
      {
        label: commonCopy.breadcrumb.verifications,
        href: `${cidPrefix}/verifications`,
        icon: ShieldCheck,
        kbd: 'gv',
        match: [`${cidPrefix}/verifications`],
        show: true,
      },
      {
        label: commonCopy.breadcrumb.configuration,
        href: `${cidPrefix}/configuration`,
        icon: Settings2,
        match: [`${cidPrefix}/configuration`],
        show: hasRole('operator'),
      },
      {
        label: commonCopy.breadcrumb.compliance,
        href: `${cidPrefix}/compliance`,
        icon: ScrollText,
        match: [`${cidPrefix}/compliance`],
        show: hasRole('operator'),
      },
    ];
  })();

  // Global lower items (always visible regardless of cluster context).
  $: globalLower = ((): NavItem[] => {
    void $session;
    return [
      {
        label: commonCopy.breadcrumb.clusters,
        href: '/clusters',
        icon: Database,
        kbd: 'gc',
        match: ['/clusters'],
        exact: true,
        show: true,
      },
      {
        label: commonCopy.breadcrumb.audit,
        href: '/audit',
        icon: History,
        match: ['/audit'],
        show: hasRole('operator'),
      },
      {
        label: commonCopy.breadcrumb['agent-events'],
        href: '/agent-events',
        icon: ScrollText,
        match: ['/agent-events'],
        show: hasRole('operator'),
      },
    ];
  })();

  $: adminItems = ((): NavItem[] => {
    void $session;
    return [
      {
        label: commonCopy.breadcrumb.team,
        href: '/team',
        icon: Users,
        match: ['/team'],
        show: hasRole('admin'),
      },
      {
        label: commonCopy.breadcrumb['storage-backends'],
        href: '/storage-backends',
        icon: HardDrive,
        match: ['/storage-backends'],
        show: hasRole('operator'),
      },
      {
        label: commonCopy.breadcrumb.security,
        href: '/security',
        icon: KeyRound,
        kbd: 'gs',
        match: ['/security'],
        show: hasRole('admin'),
      },
    ];
  })();

  // Decorate with the active flag computed against the current pathname.
  // pathname is read here so Svelte re-runs when it changes.
  $: decoratedTop = globalTop.map((i) => ({ ...i, active: isActive(pathname, i.match, i.exact) }));
  $: decoratedCluster = clusterItems.map((i) => ({
    ...i,
    active: isActive(pathname, i.match, i.exact),
  }));
  $: decoratedLower = globalLower.map((i) => ({
    ...i,
    active: isActive(pathname, i.match, i.exact),
  }));
  $: decoratedAdmin = adminItems.map((i) => ({
    ...i,
    active: isActive(pathname, i.match, i.exact),
  }));

  // Chord shortcuts: press `g` then a letter (d/c/o/r/v/...) to navigate.
  // Map is built from the visible nav items so the labels and bindings can't
  // drift apart. Hidden items (RBAC-gated, off-cluster) are excluded.
  $: chordMap = (() => {
    const m = new Map<string, string>();
    for (const it of [...globalTop, ...clusterItems, ...globalLower, ...adminItems]) {
      if (it.show && it.kbd) m.set(it.kbd, it.href);
    }
    return m;
  })();

  let chordPrefix: string | null = null;
  let chordTimer: ReturnType<typeof setTimeout> | null = null;
  const CHORD_TIMEOUT_MS = 1000;

  function clearChord(): void {
    chordPrefix = null;
    if (chordTimer) {
      clearTimeout(chordTimer);
      chordTimer = null;
    }
  }

  function isEditableTarget(t: EventTarget | null): boolean {
    if (!(t instanceof HTMLElement)) return false;
    const tag = t.tagName;
    if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') return true;
    return t.isContentEditable;
  }

  function onKey(ev: KeyboardEvent): void {
    if (ev.ctrlKey || ev.metaKey || ev.altKey) return;
    if (isEditableTarget(ev.target)) return;
    if (ev.key === 'Escape') {
      clearChord();
      return;
    }
    // Single-char keys only (ignore Tab, Enter, arrows, etc.).
    if (ev.key.length !== 1) {
      clearChord();
      return;
    }
    const k = ev.key.toLowerCase();
    if (chordPrefix === null) {
      // Only `g` opens a chord today; extend here if more prefixes appear.
      if (k === 'g') {
        chordPrefix = 'g';
        chordTimer = setTimeout(clearChord, CHORD_TIMEOUT_MS);
      }
      return;
    }
    const chord = chordPrefix + k;
    const href = chordMap.get(chord);
    clearChord();
    if (href) {
      ev.preventDefault();
      void goto(href);
    }
  }

  onDestroy(clearChord);
</script>

<svelte:window on:keydown={onKey} />

<aside class="sidebar" aria-label="Primary navigation">
  <!-- Dashboard (top — global anchor, above the cluster context) -->
  <nav class="nav nav-top">
    {#each decoratedTop as item (item.href)}
      {#if item.show}
        <a
          href={item.href}
          class="nav-item"
          class:active={item.active}
          aria-current={item.active ? 'page' : undefined}
        >
          <span class="nav-icon"
            ><svelte:component this={item.icon} size={16} strokeWidth={1.5} /></span
          >
          <span class="nav-label">{item.label}</span>
          {#if item.kbd}<span class="kbd">{item.kbd}</span>{/if}
        </a>
      {/if}
    {/each}
  </nav>

  <!-- Cluster selector (drives the cluster-scoped section below) -->
  <ClusterSelector />

  <!-- Cluster-scoped section -->
  {#if decoratedCluster.length > 0}
    <nav class="nav">
      {#each decoratedCluster as item (item.href)}
        {#if item.show}
          <a
            href={item.href}
            class="nav-item"
            class:active={item.active}
            aria-current={item.active ? 'page' : undefined}
          >
            <span class="nav-icon"
              ><svelte:component this={item.icon} size={16} strokeWidth={1.5} /></span
            >
            <span class="nav-label">{item.label}</span>
            {#if item.kbd}<span class="kbd">{item.kbd}</span>{/if}
          </a>
        {/if}
      {/each}
    </nav>
  {/if}

  <!-- Lower global items -->
  {#if decoratedLower.some((i) => i.show)}
    <div class="nav-section">Global</div>
  {/if}
  <nav class="nav">
    {#each decoratedLower as item (item.href)}
      {#if item.show}
        <a
          href={item.href}
          class="nav-item"
          class:active={item.active}
          aria-current={item.active ? 'page' : undefined}
        >
          <span class="nav-icon"
            ><svelte:component this={item.icon} size={16} strokeWidth={1.5} /></span
          >
          <span class="nav-label">{item.label}</span>
          {#if item.kbd}<span class="kbd">{item.kbd}</span>{/if}
        </a>
      {/if}
    {/each}
  </nav>

  {#if decoratedAdmin.some((i) => i.show)}
    <div class="nav-section">Admin</div>
    <nav class="nav">
      {#each decoratedAdmin as item (item.href)}
        {#if item.show}
          <a
            href={item.href}
            class="nav-item"
            class:active={item.active}
            aria-current={item.active ? 'page' : undefined}
          >
            <span class="nav-icon"
              ><svelte:component this={item.icon} size={16} strokeWidth={1.5} /></span
            >
            <span class="nav-label">{item.label}</span>
          </a>
        {/if}
      {/each}
    </nav>
  {/if}

  <!-- Build version pinned to the bottom-left. Inlined at build time from
       modules/ui/VERSION via vite.config.ts. -->
  <footer class="version" title="UI build version">
    v{APP_VERSION}
  </footer>
</aside>

<style>
  .sidebar {
    width: 240px;
    flex-shrink: 0;
    background: var(--bg-surface);
    border-right: 1px solid var(--border-subtle);
    padding: 16px 12px;
    overflow-y: auto;
    height: calc(100vh - 48px);
    position: sticky;
    top: 48px;
    /* Column layout so the version footer can be pushed to the bottom
       via margin-top: auto without hard-coded heights. */
    display: flex;
    flex-direction: column;
  }
  .version {
    margin-top: auto;
    padding: 12px;
    font-family: var(--font-mono);
    font-size: 10px;
    color: var(--text-tertiary);
    letter-spacing: 0.02em;
    user-select: text;
  }
  .nav {
    display: flex;
    flex-direction: column;
    gap: 2px;
  }
  .nav-top {
    margin-bottom: 16px;
  }
  .nav-item {
    display: flex;
    align-items: center;
    gap: 12px;
    padding: 8px 12px;
    color: var(--text-secondary);
    font-size: 13px;
    border-radius: 4px;
    text-decoration: none;
    border-left: 2px solid transparent;
    transition:
      background 120ms ease,
      color 120ms ease,
      border-left-color 120ms ease;
  }
  .nav-item:hover {
    color: var(--text-primary);
    background: var(--bg-surface-2);
  }
  .nav-item.active {
    color: var(--accent);
    background: rgba(255, 85, 68, 0.08);
    border-left-color: var(--accent);
  }
  .nav-icon {
    display: inline-flex;
    flex-shrink: 0;
  }
  .nav-label {
    flex: 1;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .kbd {
    font-size: 10px;
    color: var(--text-tertiary);
    background: var(--bg-surface-2);
    border: 1px solid var(--border-default);
    border-radius: 3px;
    padding: 1px 5px;
    font-family: inherit;
  }
  .nav-item.active .kbd {
    color: var(--accent);
    border-color: rgba(255, 85, 68, 0.3);
    background: rgba(255, 85, 68, 0.04);
  }
  .nav-section {
    margin-top: 20px;
    padding: 0 12px;
    font-size: 10px;
    text-transform: uppercase;
    color: var(--text-tertiary);
    letter-spacing: 0.1em;
    margin-bottom: 8px;
  }
</style>
