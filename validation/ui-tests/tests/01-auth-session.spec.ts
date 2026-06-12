// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Use case: authentication, session and role-based access.
// Covers SPEC scenario 01 (cold boot / sign-in) and the RBAC surface.
import { test, expect } from '@playwright/test';
import { loginViaDex, logout } from '../helpers/auth';
import { USERS } from '../helpers/users';

test.describe('auth & session', () => {
  test('unauthenticated user is redirected to login', async ({ browser }) => {
    // Fresh context with no stored session.
    const ctx = await browser.newContext({ storageState: { cookies: [], origins: [] } });
    const page = await ctx.newPage();
    await page.goto('/clusters');
    await expect(page).toHaveURL(/\/login/);
    // "Welcome to pgBelayCrew" is the heading's aria-label (the visible text is
    // the stylised "pgBelayCrew"); assert via role name + the SSO entry point.
    await expect(page.getByRole('heading', { name: /welcome to pgbelaycrew/i })).toBeVisible();
    await expect(page.getByRole('button', { name: /sign in with sso/i })).toBeVisible();
    await ctx.close();
  });

  test('full Dex SSO sign-in lands on the dashboard', async ({ browser }) => {
    const ctx = await browser.newContext({ storageState: { cookies: [], origins: [] } });
    const page = await ctx.newPage();
    await loginViaDex(page, USERS.admin);
    await expect(page).toHaveURL(/\/dashboard/);
    await expect(page.getByRole('heading', { name: 'Dashboard' })).toBeVisible();
    await ctx.close();
  });

  test('wrong credentials are rejected by Dex', async ({ browser }) => {
    const ctx = await browser.newContext({ storageState: { cookies: [], origins: [] } });
    const page = await ctx.newPage();
    await page.goto('/login');
    await page.getByRole('button', { name: /sign in with sso/i }).click();
    await page.waitForURL(/:5556\//);
    await page.locator('#login').fill('admin@pgbelaycrew.local');
    await page.locator('#password').fill('definitely-wrong');
    await page.locator('#submit-login').click();
    // Dex re-renders the form with an inline error and never reaches the console.
    await expect(page.locator('#login-error')).toBeVisible();
    await expect(page).not.toHaveURL(/\/dashboard/);
    await ctx.close();
  });

  test('authenticated admin session reaches the dashboard directly', async ({ page }) => {
    await page.goto('/dashboard');
    await expect(page.getByRole('heading', { name: 'Dashboard' })).toBeVisible();
    await expect(page.getByText('Total clusters')).toBeVisible();
  });

  test('logout returns to the login screen', async ({ browser }) => {
    // Use a throwaway logged-in context: logout revokes the session server-side
    // (DB-backed sessions), so doing it on the shared admin storageState would
    // invalidate every other test's session. Log in fresh, then log out.
    const ctx = await browser.newContext({ storageState: { cookies: [], origins: [] } });
    const page = await ctx.newPage();
    await loginViaDex(page, USERS.admin);
    await logout(page);
    await expect(page).toHaveURL(/\/login/);
    await ctx.close();
  });
});

test.describe('RBAC — viewer is read-only', () => {
  test.use({ storageState: USERS.viewer.storageState });

  test('viewer can read the dashboard and clusters', async ({ page }) => {
    await page.goto('/dashboard');
    await expect(page.getByRole('heading', { name: 'Dashboard' })).toBeVisible();
    await page.goto('/clusters');
    await expect(page.getByRole('heading', { name: 'Clusters', level: 1 })).toBeVisible();
  });

  test('viewer does not see destructive cluster actions', async ({ page }) => {
    await page.goto('/clusters');
    await page.getByRole('button', { name: /Open cluster-a/i }).first().click();
    await page.waitForURL(/\/clusters\/[0-9a-f-]{36}/i);
    // Read-only role must not be offered the mutating actions.
    await expect(page.getByRole('button', { name: 'Trigger backup' })).toHaveCount(0);
    await expect(page.getByRole('button', { name: 'Create restore point' })).toHaveCount(0);
  });
});

test.describe('RBAC — operator', () => {
  test.use({ storageState: USERS.operator.storageState });

  test('operator can read clusters', async ({ page }) => {
    await page.goto('/clusters');
    await expect(page.getByRole('heading', { name: 'Clusters', level: 1 })).toBeVisible();
    await page.getByRole('button', { name: /Open cluster-a/i }).first().click();
    await page.waitForURL(/\/clusters\/[0-9a-f-]{36}/i);
    await expect(page.getByRole('heading', { name: 'Cluster details' })).toBeVisible();
  });

  test('operator cannot manage the team (admin-only)', async ({ page }) => {
    await page.goto('/team');
    // Operator either sees a read-only team view or an access-denied page;
    // either way, member invitation (an admin capability) must not be usable.
    await expect(
      page
        .getByRole('heading', { name: 'Team', level: 1 })
        .or(page.getByText(/Access denied|does not allow/i)),
    ).toBeVisible();
    const invite = page.getByRole('button', { name: 'Invite member' });
    if (await invite.count()) {
      await expect(invite).toBeDisabled();
    } else {
      await expect(invite).toHaveCount(0);
    }
  });
});
