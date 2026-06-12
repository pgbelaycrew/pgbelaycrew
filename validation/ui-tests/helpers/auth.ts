// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Drives the real OIDC sign-in: console /login -> "Sign in with SSO" ->
// Dex password form (#login / #password / #submit-login) -> callback ->
// /dashboard. The Dex template lives at ../../config/dex/web/templates/password.html.
import { expect, type Page } from '@playwright/test';
import type { TestUser } from './users';

/**
 * Sign in through Dex starting from the console login page. Leaves the page on
 * the authenticated dashboard.
 *
 * The console rate-limits /api/v1/auth/* at ~20 req/min/IP (burst 5) and each
 * login spends 2 tokens (login + callback). A burst of logins (multi-role
 * setup, retries) can trip a 429; we detect that and back off using the
 * server's Retry-After, then retry.
 */
export async function loginViaDex(page: Page, user: TestUser): Promise<void> {
  const maxAttempts = 3;
  for (let attempt = 1; attempt <= maxAttempts; attempt++) {
    await page.goto('/login');

    // The console login page only exposes the SSO entry point.
    const ssoButton = page.getByRole('button', { name: /sign in with sso/i });
    await expect(ssoButton).toBeVisible();
    await ssoButton.click();

    // If the rate limiter refuses the redirect, the console renders a 429 JSON
    // body instead of bouncing to Dex. Back off and retry.
    if (await isRateLimited(page)) {
      await backOff(page, attempt);
      continue;
    }

    // Dex serves the password connector directly (it is the only connector).
    await page.waitForURL(/:5556\//, { timeout: 30_000 });
    const login = page.locator('#login');
    await expect(login).toBeVisible();
    await login.fill(user.email);
    await page.locator('#password').fill(user.password);
    await page.locator('#submit-login').click();

    // The callback can also be throttled — check before asserting the dashboard.
    await page.waitForTimeout(500);
    if (await isRateLimited(page)) {
      await backOff(page, attempt);
      continue;
    }

    // Back through the console callback to the dashboard. Wait on `commit` (not
    // the default `load`): the final hop can be a client-side SPA navigation, so
    // a full `load` event for /dashboard isn't guaranteed to fire. We then
    // anchor on a dashboard element to know the page actually rendered.
    await page.waitForURL(/\/dashboard(\?.*)?$/, { timeout: 30_000, waitUntil: 'commit' });
    await expect(page.getByText('Total clusters')).toBeVisible({ timeout: 30_000 });
    return;
  }
  throw new Error(`loginViaDex: gave up after ${maxAttempts} attempts (rate limited)`);
}

/** True when the current page is the console's 429 "Too Many Requests" body. */
async function isRateLimited(page: Page): Promise<boolean> {
  if (!/localhost(\/|$)/.test(page.url()) && !page.url().includes('/api/')) {
    // Only the console origin serves the 429; Dex pages are never rate-limited.
    if (page.url().includes(':5556')) return false;
  }
  const body = await page.locator('body').innerText().catch(() => '');
  return /Too Many Requests|auth rate limit exceeded/i.test(body);
}

/** Sleep for the limiter window (Retry-After ~60s) with light jitter per attempt. */
async function backOff(page: Page, attempt: number): Promise<void> {
  // Refill is ~1 token / 3s; a full burst recovers within the minute. Wait a
  // bounded slice that grows per attempt rather than a blunt 60s every time.
  const waitMs = Math.min(60_000, 12_000 * attempt);
  await page.waitForTimeout(waitMs);
}

/** Log out via the topbar Logout button, asserting we land back on /login. */
export async function logout(page: Page): Promise<void> {
  const logoutBtn = page.getByRole('button', { name: 'Logout' });
  await expect(logoutBtn).toBeVisible();
  await logoutBtn.click();
  await page.waitForURL(/\/login(\?.*)?$/, { timeout: 15_000, waitUntil: 'commit' });
}
