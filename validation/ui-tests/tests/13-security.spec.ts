// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Use case: security center — master-key seal state and the internal CA.
// Read/inspect only; rotation and revocation are surfaced but not executed.
import { test, expect } from '@playwright/test';

test.describe('security center', () => {
  test('shows master keys and internal CA panels', async ({ page }) => {
    await page.goto('/security');
    await expect(page.getByRole('heading', { name: 'Security', level: 1 })).toBeVisible();
    await expect(page.getByRole('heading', { name: 'Master keys' })).toBeVisible();
    await expect(page.getByRole('heading', { name: 'Internal CA' })).toBeVisible();
  });

  test('key/CA lifecycle controls are present', async ({ page }) => {
    await page.goto('/security');
    await expect(page.getByRole('button', { name: 'Refresh' })).toBeVisible();
    await expect(page.getByRole('button', { name: /Rotate…/ })).toBeVisible();
    await expect(page.getByRole('button', { name: /Rotate CA…/ })).toBeVisible();
  });

  test('refresh re-reads seal/CA state without errors', async ({ page }) => {
    const errors: string[] = [];
    page.on('pageerror', (e) => errors.push(e.message));
    await page.goto('/security');
    await page.getByRole('button', { name: 'Refresh' }).click();
    await expect(page.getByRole('heading', { name: 'Master keys' })).toBeVisible();
    expect(errors).toEqual([]);
  });
});
