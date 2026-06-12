// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Use case: restore points — timeline, the four creation modes, and creating a
// "light" marker point. Covers SPEC scenario 08 (light / safe / paranoid).
import { test, expect } from '@playwright/test';
import { openCluster, CLUSTER_A } from '../helpers/nav';

test.describe('restore points', () => {
  test('timeline and active list render with a create affordance', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/restore-points`);
    await expect(page.getByRole('heading', { name: 'Timeline' })).toBeVisible();
    await expect(page.getByRole('heading', { name: 'Active restore points' })).toBeVisible();
    // Date-range controls on the timeline.
    for (const range of ['24h', '7d', '30d']) {
      await expect(page.getByRole('button', { name: range, exact: true })).toBeVisible();
    }
    // The sticky action bar offers restore-point creation on every cluster page.
    await expect(page.getByRole('button', { name: 'Create restore point' }).first()).toBeVisible();
  });

  test('create form offers all four modes and required fields', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/restore-points/new`);
    await expect(page.getByRole('heading', { name: 'Create restore point' })).toBeVisible();
    for (const mode of ['Light', 'Enough', 'Safe', 'Paranoid']) {
      await expect(page.getByText(new RegExp(`^${mode}\\b`)).first()).toBeVisible();
    }
    await expect(page.getByText('Display name')).toBeVisible();
    await expect(page.getByText('TTL (days)')).toBeVisible();
  });

  test('creates a light restore point end-to-end', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/restore-points/new`);

    // Light = marker only — cheap and safe to create on the harness.
    await page.getByText(/^Light\b/).first().click();
    const name = `e2e-rp-${Date.now().toString(36)}`;
    await page.getByLabel('Display name').fill(name);

    // The page has no <form> element and the submit shares its label with the
    // sticky action-bar button (rendered first). The page submit is rendered
    // last, so target the last match.
    await page.getByRole('button', { name: 'Create restore point' }).last().click();

    // Creation lands on the new point's detail (or the list) showing its name.
    await expect(page.getByText(name, { exact: true }).first()).toBeVisible({ timeout: 25_000 });
  });
});
