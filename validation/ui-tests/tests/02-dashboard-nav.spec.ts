// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Use case: the operator's home dashboard and global navigation.
import { test, expect } from '@playwright/test';

test.describe('dashboard', () => {
  test.beforeEach(async ({ page }) => {
    await page.goto('/dashboard');
  });

  test('renders KPIs and the attention panel without console errors', async ({ page }) => {
    const errors: string[] = [];
    page.on('pageerror', (e) => errors.push(e.message));
    page.on('console', (m) => {
      if (m.type() === 'error') errors.push(m.text());
    });

    await expect(page.getByRole('heading', { name: 'Dashboard' })).toBeVisible();
    await expect(page.getByText('Total clusters')).toBeVisible();
    await expect(page.getByRole('heading', { name: 'Attention required' })).toBeVisible();
    await expect(page.getByRole('heading', { name: /Backup activity/ })).toBeVisible();

    // Allow SSE reconnect chatter but fail on real script errors.
    const real = errors.filter((e) => !/EventSource|SSE|network|Failed to fetch/i.test(e));
    expect(real).toEqual([]);
  });

  test('dashboard scope toggle (all / critical) works', async ({ page }) => {
    await page.getByRole('button', { name: 'Critical only' }).click();
    await expect(page.getByRole('button', { name: 'Critical only' })).toBeVisible();
    await page.getByRole('button', { name: 'All clusters' }).click();
    await expect(page.getByText('Total clusters')).toBeVisible();
  });
});

test.describe('global navigation', () => {
  const targets: Array<{ label: string; url: RegExp; heading: RegExp }> = [
    { label: 'Clusters', url: /\/clusters$/, heading: /Clusters/ },
    { label: 'Audit', url: /\/audit/, heading: /Audit log/ },
    { label: 'Team', url: /\/team/, heading: /Team/ },
    { label: 'Storage backends', url: /\/storage-backends/, heading: /Storage backends/ },
    { label: 'Security', url: /\/security/, heading: /Security/ },
  ];

  for (const t of targets) {
    test(`sidebar navigates to ${t.label}`, async ({ page }) => {
      await page.goto('/dashboard');
      await page
        .locator('aside')
        .getByRole('link', { name: new RegExp(`^${t.label}`, 'i') })
        .first()
        .click();
      await expect(page).toHaveURL(t.url);
      await expect(page.getByRole('heading', { name: t.heading }).first()).toBeVisible();
    });
  }

  test('dashboard links back from clusters', async ({ page }) => {
    await page.goto('/clusters');
    await page.locator('aside').getByRole('link', { name: /^Dashboard/ }).first().click();
    await expect(page).toHaveURL(/\/dashboard/);
  });
});
