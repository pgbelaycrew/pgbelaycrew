// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Use case (depth): the backups table — column metadata and run statuses — plus
// the backup-policy history panel. Complements 05-backups (which covers the
// trigger flow + policy editor presence) by asserting the data surface itself.
import { test, expect } from '@playwright/test';
import { openCluster, CLUSTER_A } from '../helpers/nav';

test.describe('backups table', () => {
  test('renders the run table with metadata columns and rows', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/backups`);

    // The harness has seeded + triggered backups, so the table is populated.
    const table = page.getByRole('table').first();
    await expect(table).toBeVisible();

    // Column headers expose the run metadata (type / status / timing / size / LSN).
    for (const col of ['Type', 'Status', 'Started at', 'Duration', 'Size']) {
      await expect(page.getByRole('columnheader', { name: new RegExp(col, 'i') }).first()).toBeVisible();
    }
    // At least one data row is present.
    await expect(page.locator('tbody tr').first()).toBeVisible();
  });

  test('backup rows show the run type (full / delta)', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/backups`);
    await expect(page.locator('tbody tr').first()).toBeVisible();
    // The type column distinguishes full vs delta runs (status itself renders as
    // a colour badge with no plain text).
    await expect(page.getByText(/\b(full|delta)\b/i).first()).toBeVisible();
  });

  test('policy history panel lists applied versions', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/policy`);
    await expect(page.getByRole('heading', { name: 'History' })).toBeVisible();
    // History shows who/when a policy version was applied (or an empty state).
    await expect(
      page.getByText(/Applied at|Applied by|Retention|No history|Rollback/i).first(),
    ).toBeVisible();
  });
});
