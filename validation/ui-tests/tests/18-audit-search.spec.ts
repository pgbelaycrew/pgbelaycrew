// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Use case (depth): the audit log's search/filter and the per-entry hash-chain
// detail. Complements 11-audit (list render + CSV export). NB: this build's UI
// exposes only CSV export (no JSON/NDJSON buttons) and no dev tamper-simulation
// control, so those paths are intentionally not asserted.
import { test, expect } from '@playwright/test';

test.describe('audit search', () => {
  test('search narrows the entry list', async ({ page }) => {
    await page.goto('/audit');
    await expect(page.getByRole('heading', { name: 'Audit log' })).toBeVisible();

    const rows = page.locator('a[href*="/audit/"]');
    await expect(rows.first()).toBeVisible();
    const before = await rows.count();

    // Filter to backup-related activity; the result set must shrink (the seed
    // has far more than backup events).
    const search = page.getByPlaceholder(/search/i).or(page.locator('input[type="search"]')).first();
    await search.fill('backup');
    await expect.poll(async () => rows.count(), { timeout: 10_000 }).toBeLessThan(before);

    // Clearing the query restores the full set.
    await search.fill('');
    await expect.poll(async () => rows.count(), { timeout: 10_000 }).toBeGreaterThanOrEqual(before);
  });
});

test.describe('audit entry hash chain', () => {
  test('entry detail shows the hash-chain panel and details', async ({ page }) => {
    await page.goto('/audit');
    await page.locator('a[href*="/audit/"]').first().click();
    await page.waitForURL(/\/audit\/.+/);

    await expect(page.getByRole('heading', { name: /Hash chain/i })).toBeVisible();
    await expect(page.getByRole('heading', { name: /Details/i })).toBeVisible();
    // The chain status / hashes are surfaced for verification.
    await expect(
      page.getByText(/Entry hash|Previous hash|Chain verified|Chain status/i).first(),
    ).toBeVisible();
  });
});
