// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Use case: backups — list, trigger (full/delta), live progress, and the
// retention policy editor. Covers SPEC scenario 04 (policy + manual run + SSE).
import { test, expect } from '@playwright/test';
import { openCluster, CLUSTER_A } from '../helpers/nav';

test.describe('backups', () => {
  test('cluster backups list renders', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/backups`);
    await expect(page.getByRole('heading', { name: CLUSTER_A, level: 1 })).toBeVisible();
    // "Trigger backup" appears in the sticky cluster action bar on every page.
    await expect(page.getByRole('button', { name: 'Trigger backup' }).first()).toBeVisible();
  });

  test('trigger-backup modal offers full and delta and starts a delta run', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/backups`);

    await page.getByRole('button', { name: 'Trigger backup' }).first().click();
    const dialog = page.getByRole('dialog');
    await expect(dialog.getByText(/Trigger backup/)).toBeVisible();
    await expect(dialog.getByText(/Full backup/)).toBeVisible();
    await expect(dialog.getByText(/Delta backup/)).toBeVisible();

    // Choose the cheaper delta run, then start it.
    await dialog.getByText(/Delta backup/).click();
    await dialog.getByRole('button', { name: 'Start backup' }).click();

    // The modal closes once the run is accepted (SSE then drives the row state).
    await expect(dialog).toBeHidden({ timeout: 20_000 });
  });

  test('backup policy editor exposes schedules and retention', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/policy`);
    await expect(page.getByRole('heading', { name: 'Backup policy' })).toBeVisible();
    await expect(page.getByRole('heading', { name: 'History' })).toBeVisible();
    await expect(page.getByRole('button', { name: 'Save' })).toBeVisible();
    await expect(page.getByText(/Full schedule|Delta schedule|Retention/i).first()).toBeVisible();
  });
});
