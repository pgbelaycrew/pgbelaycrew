// SPDX-License-Identifier: AGPL-3.0-or-later
// Seal-state store: holds the master-key envelope state polled from
// /api/v1/seal/status. The SealOverlay component subscribes and renders
// a full-screen modal when the system is uninitialized or sealed.
//
// Polling cadence is 15s while unsealed (cheap status-only reads,
// covers `master_key.seal` actions from another tab) and 4s while
// sealed (so the operator's unseal is reflected near-instantly across
// other tabs they may have open).

import { writable, derived, get, type Readable } from 'svelte/store';
import { browser } from '$app/environment';
import { apiClient } from '$lib/api';

export type SealState = 'uninitialized' | 'sealed' | 'unsealed' | 'unknown';

export interface SealVersion {
  version: number;
  status: 'active' | 'retired' | 'compromised' | 'purged';
  createdAt: string;
  createdBy?: string;
  retiredAt?: string;
  purgedAt?: string;
  reason?: string;
}

export interface SealStatus {
  state: SealState;
  activeVersion: number;
  versions: SealVersion[];
}

interface SealStoreShape {
  status: SealStatus;
  loading: boolean;
  lastChecked: number;
  error?: string;
}

const initial: SealStoreShape = {
  status: { state: 'unknown', activeVersion: 0, versions: [] },
  loading: false,
  lastChecked: 0,
};

const inner = writable<SealStoreShape>(initial);

let pollTimer: ReturnType<typeof setTimeout> | null = null;
// [K3] Guards against a second mount spawning a parallel poll chain that
// orphans the first (which would then poll /seal/status forever).
let started = false;

async function fetchOnce() {
  inner.update((s) => {
    const { error: _drop, ...rest } = s;
    void _drop;
    return { ...rest, loading: true };
  });
  try {
    const status = await apiClient.seal.status();
    inner.update((s) => ({ ...s, status, loading: false, lastChecked: Date.now() }));
  } catch (e) {
    inner.update((s) => ({
      ...s,
      loading: false,
      error: (e as Error).message,
      lastChecked: Date.now(),
    }));
  }
}

function schedule() {
  if (!browser) return;
  if (pollTimer) clearTimeout(pollTimer);
  // Snappy poll while not yet usable; lazy poll once unsealed.
  // [K3] Read the current value via get() instead of a subscribe-and-
  // immediately-unsubscribe dance on every tick.
  const interval = get(inner).status.state === 'unsealed' ? 15_000 : 4_000;
  pollTimer = setTimeout(async () => {
    await fetchOnce();
    schedule();
  }, interval);
}

export const sealStore: Readable<SealStoreShape> = { subscribe: inner.subscribe };

/** True when the SPA must show the sealed-shell overlay. */
export const sealOverlay = derived(inner, ($s) => {
  const st = $s.status.state;
  return st === 'uninitialized' || st === 'sealed';
});

export const seal = {
  start() {
    if (!browser) return;
    // [K3] Double-start guard: clear any in-flight timer and bail if a
    // poll chain is already running so two mounts can't create two chains.
    if (started) return;
    if (pollTimer) {
      clearTimeout(pollTimer);
      pollTimer = null;
    }
    started = true;
    void fetchOnce();
    schedule();
  },
  stop() {
    if (pollTimer) clearTimeout(pollTimer);
    pollTimer = null;
    started = false;
  },
  refresh: fetchOnce,
  async init(password: string) {
    await apiClient.seal.init(password);
    await fetchOnce();
  },
  async unseal(password: string) {
    await apiClient.seal.unseal(password);
    await fetchOnce();
  },
  async seal() {
    await apiClient.seal.seal();
    await fetchOnce();
  },
};
