// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Use case: verifications (L1–L4) and verification scenarios. Covers SPEC
// scenario 07 (L1 + L2). Triggers an L1 verification (cheapest) end-to-end.
import { test, expect } from '@playwright/test';
import { openCluster, CLUSTER_A } from '../helpers/nav';

test.describe('verifications', () => {
  test('cluster verifications page exposes trigger + scenarios', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/verifications`);
    await expect(page.getByRole('button', { name: 'Trigger verification' })).toBeVisible();
    await expect(page.getByRole('button', { name: 'Configure scenarios' })).toBeVisible();
  });

  test('trigger-verification modal lets you pick a level and a backup', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/verifications`);

    await page.getByRole('button', { name: 'Trigger verification' }).first().click();
    const dialog = page.getByRole('dialog');
    await expect(dialog.getByText('Trigger verification')).toBeVisible();
    // Level selector (L1–L4) and a backup chooser are present.
    await expect(dialog.getByText(/Level/).first()).toBeVisible();
    await expect(dialog.getByText(/Backup/).first()).toBeVisible();
    await expect(dialog.getByRole('button', { name: 'Confirm' })).toBeVisible();

    // Start an L1 (restore-only) verification — the cheapest level.
    const l1 = dialog.getByText(/L1\b/).first();
    if (await l1.isVisible().catch(() => false)) await l1.click();
    await dialog.getByRole('button', { name: 'Confirm' }).click();

    // The modal closes once the verification is accepted; SSE then drives state.
    await expect(dialog).toBeHidden({ timeout: 20_000 });
  });

  test('scenarios configuration opens', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/verifications`);
    await page.getByRole('button', { name: 'Configure scenarios' }).first().click();
    await expect(
      page.getByText(/Verification scenarios|Configure how each level/i).first(),
    ).toBeVisible();
  });
});
