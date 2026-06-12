// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Use case: the hash-chained audit log. Covers SPEC scenario 13 (audit
// hash-chain + CSV export + entry detail).
import { test, expect } from '@playwright/test';

test.describe('audit log', () => {
  test('renders entries with an export affordance', async ({ page }) => {
    await page.goto('/audit');
    await expect(page.getByRole('heading', { name: 'Audit log' })).toBeVisible();
    await expect(page.getByRole('button', { name: /Export/i }).first()).toBeVisible();
    // The seeded harness has activity (logins, enrollment, backups) — at least
    // one audit entry row (a link to its detail) should be present.
    await expect(page.locator('a[href*="/audit/"]').first()).toBeVisible();
  });

  test('CSV export triggers a download', async ({ page }) => {
    await page.goto('/audit');
    const exportBtn = page.getByRole('button', { name: /Export CSV/i });
    await expect(exportBtn).toBeVisible();
    const [download] = await Promise.all([
      page.waitForEvent('download', { timeout: 20_000 }),
      exportBtn.click(),
    ]);
    expect(download.suggestedFilename()).toMatch(/\.csv$/i);
  });

  test('opening an entry shows hash-chain verification', async ({ page }) => {
    await page.goto('/audit');
    // Entries are links to the per-entry detail (route /audit/[entryId]).
    const firstEntry = page.locator('a[href*="/audit/"]').first();
    await expect(firstEntry).toBeVisible();
    await firstEntry.click();
    await page.waitForURL(/\/audit\/.+/);
    await expect(
      page.getByText(/Entry hash|Previous hash|Chain status|Chain verified/i).first(),
    ).toBeVisible();
  });
});
