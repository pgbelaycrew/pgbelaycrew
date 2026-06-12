// SPDX-License-Identifier: AGPL-3.0-or-later
// Shared clusters store. One source of truth for every consumer (sidebar
// selector, /clusters list, dashboard, per-feature pages) so that an SSE
// `cluster.*` event refreshes them all at once.
//
// Usage:
//   import { clustersStore, ensureClustersLoaded } from '$lib/stores/clusters';
//   onMount(ensureClustersLoaded);
//   $: clusters = $clustersStore;

import { writable, get, type Writable } from 'svelte/store';
import { browser } from '$app/environment';
import { apiClient } from '$lib/api';
import { events } from '$lib/stores/events';
import type { Cluster } from '$lib/domain';

export const clustersStore: Writable<Cluster[]> = writable([]);

let loaded = false;
let inflight: Promise<void> | null = null;
let refreshTimer: ReturnType<typeof setTimeout> | null = null;

// reload returns whether the list was actually (re)populated from the API.
// [K7] ensureClustersLoaded uses this to avoid caching a failed first load
// as "loaded" — otherwise an early network blip pins an empty list until an
// SSE event happens to fire.
async function reload(): Promise<boolean> {
  try {
    const list = await apiClient.clusters.list();
    clustersStore.set(list);
    return true;
  } catch {
    // Network blip — leave previous state. Next event re-triggers.
    return false;
  }
}

function scheduleReload(): void {
  if (refreshTimer) return;
  refreshTimer = setTimeout(() => {
    refreshTimer = null;
    void reload();
  }, 150);
}

/**
 * Load the cluster list once for the lifetime of the page session, and wire
 * SSE-driven refresh. Safe to call from every consumer's onMount: the second+
 * call returns the cached promise (or resolves immediately once loaded).
 */
export function ensureClustersLoaded(): Promise<void> {
  if (!browser) return Promise.resolve();
  if (loaded) return Promise.resolve();
  if (inflight) return inflight;
  inflight = reload().then((ok) => {
    // Only mark loaded when the fetch succeeded; a failed first load stays
    // un-loaded so the next caller retries instead of caching an empty list.
    loaded = ok;
    inflight = null;
  });
  return inflight;
}

/** Force a reload (e.g. after the user creates a cluster locally and wants
 *  immediate feedback rather than waiting on the SSE round-trip). */
export function refreshClusters(): Promise<void> {
  return reload().then(() => undefined);
}

/** Read the current snapshot synchronously. */
export function currentClusters(): Cluster[] {
  return get(clustersStore);
}

// Module-level subscription: wire once, never tear down. The store survives
// the lifetime of the SPA. Server-side this is a no-op (browser guard).
if (browser) {
  events.on('cluster.created', scheduleReload);
  events.on('cluster.updated', scheduleReload);
  events.on('cluster.deleted', scheduleReload);
}
