// SPDX-License-Identifier: AGPL-3.0-or-later
import { redirect } from '@sveltejs/kit';
import { browser } from '$app/environment';
import type { LayoutLoad } from './$types';
import { fetchSession, session as sessionStore, type Session } from '$lib/auth/session';

export const ssr = false;

const PUBLIC_ROUTES = ['/login'];

function isPublic(pathname: string): boolean {
  return PUBLIC_ROUTES.some((p) => pathname === p || pathname.startsWith(p + '/'));
}

function safeRedirectTarget(raw: string | null): string {
  if (!raw) return '/dashboard';
  // `//host` and `/\host` are both protocol-relative (open redirect) — reject both.
  if (!raw.startsWith('/') || raw.startsWith('//') || raw.startsWith('/\\')) return '/dashboard';
  return raw;
}

export const load: LayoutLoad = async ({ url, fetch }) => {
  let session: Session | null = null;
  if (browser) {
    session = await fetchSession(fetch);
    sessionStore.set(session);
  }

  if (!session && !isPublic(url.pathname)) {
    const target = encodeURIComponent(url.pathname + url.search);
    throw redirect(307, `/login?redirect=${target}`);
  }

  if (session && url.pathname === '/login') {
    const redirectTo = safeRedirectTarget(url.searchParams.get('redirect'));
    throw redirect(307, redirectTo);
  }

  return { session };
};
