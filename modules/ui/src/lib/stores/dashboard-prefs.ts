// SPDX-License-Identifier: AGPL-3.0-or-later
// Dashboard view preferences. Persisted in localStorage so an operator's
// scope choice (e.g. "show critical-only") survives reloads. Module-level
// subscription writes through; SSR returns the default.

import { browser } from '$app/environment';
import { writable } from 'svelte/store';

export type DashboardScope = 'all' | 'critical-only';

const KEY = 'pgbelaycrew:dashboard-scope';

function read(): DashboardScope {
  if (!browser) return 'all';
  const v = localStorage.getItem(KEY);
  return v === 'critical-only' ? 'critical-only' : 'all';
}

export const dashboardScope = writable<DashboardScope>(read());

if (browser) {
  dashboardScope.subscribe((s) => localStorage.setItem(KEY, s));
}
