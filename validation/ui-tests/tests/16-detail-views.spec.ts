// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Use case (depth): the per-run / per-point detail views that the breadth suite
// only reached transitively — verification-run detail, restore-run detail, and
// restore-point detail with its action set. Destructive/heavy point actions
// (Explore→sandbox, Recover data, Delete, Extend TTL) are asserted present but
// never executed on the shared harness.
import { test, expect } from '@playwright/test';
import { openCluster, CLUSTER_A } from '../helpers/nav';

test.describe('verification run detail', () => {
  test('a verification row opens its detail route', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/verifications`);

    const runLink = page.locator('a[href*="/verifications/"]').filter({ hasText: /.+/ }).first();
    // The harness seeds verification runs; wait for the list to populate.
    await expect(runLink).toBeVisible();
    await runLink.click();
    await expect(page).toHaveURL(/\/verifications\/[0-9a-f-]{8}/i);
    // The detail breadcrumb anchors back to the verifications list.
    await expect(
      page.locator('a[href$="/verifications"]').first(),
    ).toBeVisible();
  });
});

test.describe('restore run detail', () => {
  test('opens a restore run detail when one exists', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}`);
    const runLink = page.locator('a[href*="/restore/"]').filter({ hasText: /.+/ });
    const count = await runLink.count();
    // The non-destructive suite never executes a restore, so there may be no
    // runs to inspect. Skip cleanly in that case.
    test.skip(count === 0, 'no restore runs present (none executed on this harness)');
    await runLink.first().click();
    await expect(page).toHaveURL(/\/restore\/[0-9a-f-]{8}/i);
  });
});

test.describe('restore-point detail', () => {
  test('detail page shows metadata and the point action set', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    // Create a fresh light marker (cheap) and land on its detail page.
    await page.goto(`/clusters/${id}/restore-points/new`);
    await page.getByText(/^Light\b/).first().click();
    const name = `e2e-rpd-${Date.now().toString(36)}`;
    await page.getByLabel('Display name').fill(name);
    await page.getByRole('button', { name: 'Create restore point' }).last().click();

    await page.waitForURL(/\/restore-points\/[0-9a-f-]{8}/i, { timeout: 25_000 });
    await expect(page.getByText(name, { exact: true }).first()).toBeVisible();

    // Metadata definition list.
    for (const field of ['Technical name', 'Created by', 'Created at', 'Size']) {
      await expect(page.getByText(field, { exact: true }).first()).toBeVisible();
    }

    // Action set is present (we do NOT execute heavy/destructive actions).
    await expect(page.getByRole('button', { name: 'Explore' })).toBeVisible();
    await expect(page.getByRole('button', { name: /Extend TTL/i })).toBeVisible();
    await expect(page.getByRole('button', { name: /Recover data/i })).toBeVisible();
  });

  test('restore-point list exposes explore / diff actions', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/restore-points`);
    await expect(page.getByRole('heading', { name: 'Active restore points' })).toBeVisible();
    // At least the Explore affordance should be present for an active point.
    await expect(page.getByRole('button', { name: 'Explore' }).first()).toBeVisible();
  });
});
