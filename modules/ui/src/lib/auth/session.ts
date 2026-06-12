// SPDX-License-Identifier: AGPL-3.0-or-later
import { browser } from '$app/environment';
import { writable, get } from 'svelte/store';

export type Role = 'viewer' | 'operator' | 'admin';
export interface Session {
  role: Role;
  name: string;
  email: string;
}

const ALLOWED: Role[] = ['viewer', 'operator', 'admin'];

const store = writable<Session | null>(null);

export const session = {
  subscribe: store.subscribe,
  get(): Session | null {
    return get(store);
  },
  set(s: Session | null): void {
    store.set(s);
  },
  logout(): void {
    store.set(null);
  },
};

// fetchSession queries /api/v1/auth/me. The session cookie is HttpOnly so
// the UI never sees it directly — credentials: include is what makes the
// round-trip work.
export async function fetchSession(fetchFn: typeof fetch = fetch): Promise<Session | null> {
  if (!browser) return null;
  try {
    const resp = await fetchFn('/api/v1/auth/me', {
      credentials: 'include',
      headers: { Accept: 'application/json' },
    });
    if (!resp.ok) return null;
    const me = (await resp.json()) as { email: string; name?: string; role: string };
    const role = (ALLOWED.includes(me.role as Role) ? me.role : 'viewer') as Role;
    return { email: me.email, name: me.name ?? me.email, role };
  } catch {
    return null;
  }
}
