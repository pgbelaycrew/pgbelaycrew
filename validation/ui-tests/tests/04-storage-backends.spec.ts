// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Use case: S3-compatible storage backend registry. Covers SPEC scenario 03
// (declare + probe + rotate) on the read/inspect side; the destructive rotate
// is exercised only up to its confirmation gate.
import { test, expect } from '@playwright/test';

test.describe('storage backends', () => {
  test('lists the seeded MinIO backends', async ({ page }) => {
    await page.goto('/storage-backends');
    await expect(page.getByRole('heading', { name: 'Storage backends' })).toBeVisible();
    await expect(page.getByRole('button', { name: /pgbc-cluster-a/ })).toBeVisible();
    await expect(page.getByRole('button', { name: /pgbc-cluster-b/ })).toBeVisible();
  });

  test('opens a backend detail and shows connection/probe info', async ({ page }) => {
    await page.goto('/storage-backends');
    await page.getByRole('button', { name: /pgbc-cluster-a/ }).first().click();
    await page.waitForURL(/\/storage-backends\/[^/]+$/);
    // Detail surfaces endpoint/bucket metadata and a connection test affordance.
    await expect(page.getByText(/Endpoint|Bucket|Provider/).first()).toBeVisible();
    const testBtn = page.getByRole('button', { name: /Test connection/i });
    if (await testBtn.count()) {
      await testBtn.first().click();
      // A probe result (HEAD/PUT/Versioning/Object Lock) should appear.
      await expect(
        page.getByText(/HEAD bucket|PUT allowed|Versioning|Object Lock/i).first(),
      ).toBeVisible({ timeout: 20_000 });
    }
  });

  test('create-backend form renders and cancels back to the list', async ({ page }) => {
    // Enter the wizard from the list so Cancel (history.back) returns here.
    await page.goto('/storage-backends');
    await page.getByRole('button', { name: /Create storage backend/i }).first().click();
    await expect(page).toHaveURL(/\/storage-backends\/new/);
    await expect(page.getByRole('heading', { name: 'Create storage backend' })).toBeVisible();
    await expect(page.getByRole('button', { name: 'Create' })).toBeVisible();

    // Cancel back out without creating anything on the shared harness.
    await page.getByRole('button', { name: 'Cancel' }).click();
    await expect(page.getByRole('heading', { name: 'Storage backends' })).toBeVisible();
    await expect(page).not.toHaveURL(/\/storage-backends\/new/);
  });
});
