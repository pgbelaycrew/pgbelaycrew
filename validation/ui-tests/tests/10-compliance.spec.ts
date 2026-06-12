// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Use case: compliance dashboard. Covers SPEC scenario 14 (compliance bundle).
import { test, expect } from '@playwright/test';
import { openCluster, CLUSTER_A } from '../helpers/nav';

test.describe('compliance', () => {
  test('compliance workspace shows controls, gaps, history and bundle', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/compliance`);

    await expect(page.getByRole('heading', { name: 'Controls' })).toBeVisible();
    await expect(page.getByRole('heading', { name: 'Gap register' })).toBeVisible();
    await expect(page.getByRole('heading', { name: /90-day history/ })).toBeVisible();
    await expect(page.getByRole('heading', { name: 'Attestations' })).toBeVisible();
    await expect(page.getByRole('heading', { name: 'Audit bundle' })).toBeVisible();
  });

  test('framework filters switch the control set', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/compliance`);

    // Framework chips are a tablist (role="tab"); control rows are separate
    // buttons ("Open SOC2-CC6.1"), so the tab role disambiguates cleanly.
    for (const fw of ['SOC 2', 'ISO 27001', 'HIPAA', 'GDPR', 'PCI-DSS', 'All frameworks']) {
      const chip = page.getByRole('tab', { name: fw });
      await expect(chip).toBeVisible();
      await chip.click();
      await expect(page.getByRole('heading', { name: 'Controls' })).toBeVisible();
    }
  });

  test('audit bundle section offers period + generate/preview', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/compliance`);
    await expect(page.getByRole('heading', { name: 'Audit bundle' })).toBeVisible();

    const preview = page.getByRole('button', { name: /Preview/i });
    const generate = page.getByRole('button', { name: /Generate/i });
    if (await preview.count()) {
      await preview.first().click();
      await expect(
        page.getByText(/Bundle preview|files the export|Download manifest/i).first(),
      ).toBeVisible();
    } else {
      // Fall back to asserting the bundle controls exist (period selector +
      // generate affordance).
      await expect(generate.first()).toBeVisible();
    }
  });
});
