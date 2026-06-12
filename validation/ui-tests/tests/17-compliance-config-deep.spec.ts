// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Use case (depth): compliance evidence operations (control drill-down, audit
// bundle preview, attestation download, gap waiver) and the configuration
// advisor's secondary tabs (findings filters, profiles, drift). State-changing
// operations (waive, apply profile, resolve drift) are taken only to their
// confirmation dialog and then cancelled — no compliance/config mutation.
import { test, expect } from '@playwright/test';
import { openCluster, CLUSTER_A } from '../helpers/nav';

test.describe('compliance — evidence operations', () => {
  test('control drill-down opens an evidence panel', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/compliance`);

    // Controls are listed as "Open <code>" buttons; opening one shows its
    // drill-down (title + section/evidence).
    const control = page.getByRole('button', { name: /^Open [A-Z]/ }).first();
    await expect(control).toBeVisible();
    await control.click();
    // Opens a modal with the control's evidence (framework, section, status).
    const dialog = page.getByRole('dialog');
    await expect(dialog).toBeVisible();
    await expect(dialog.getByText(/Framework|Section|Cluster status|Evidence/i).first()).toBeVisible();
  });

  test('audit bundle preview opens and can be dismissed', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/compliance`);
    await page.getByRole('button', { name: /Preview bundle/i }).first().click();
    await expect(page.getByText(/Bundle preview/i)).toBeVisible();
    // Share-with-auditor mints a token (mutating) — we only inspect, then close.
    await expect(page.getByRole('button', { name: /Share with auditor/i })).toBeVisible();
    await page.getByRole('button', { name: /^Close$/ }).first().click();
  });

  test('attestation download is offered (and downloads if present)', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/compliance`);
    // Attestations render in their own panel; wait for it before asserting.
    await expect(page.getByRole('heading', { name: 'Attestations' })).toBeVisible();
    const dl = page.getByRole('button', { name: /Download attestation/i }).first();
    await expect(dl).toBeVisible();
    const [download] = await Promise.all([
      page.waitForEvent('download', { timeout: 20_000 }).catch(() => null),
      dl.click(),
    ]);
    if (download) expect(download.suggestedFilename()).toMatch(/\.(json|pdf|zip)$/i);
  });

  test('gap register waive opens its dialog (gate-only)', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/compliance`);
    await expect(page.getByRole('heading', { name: 'Gap register' })).toBeVisible();

    // Each open gap row carries a Waive control (accessible name isn't exactly
    // "Waive", so match unanchored). Skip only if there are genuinely no gaps.
    const waive = page.getByRole('button', { name: /Waive/i }).first();
    if (!(await waive.count())) test.skip(true, 'no open gaps to waive');
    await expect(waive).toBeVisible();
    await waive.click();
    // The waiver dialog asks for a reason + expiry; we assert it and cancel.
    await expect(page.getByText(/Reason|Expires in|auditor-disclosed/i).first()).toBeVisible();
    const cancel = page.getByRole('button', { name: /Cancel|Close/i }).first();
    if (await cancel.count()) await cancel.click();
    else await page.keyboard.press('Escape');
  });
});

test.describe('configuration advisor — secondary tabs', () => {
  test('findings tab shows the open/resolved/ignored filters', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/configuration`);
    await page.getByRole('button', { name: 'Findings', exact: true }).click();
    await expect(page.getByText(/Open|Resolved|Ignored|No findings/i).first()).toBeVisible();
  });

  test('profiles tab offers profile application (gate-only)', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/configuration`);
    await page.getByRole('button', { name: 'Profiles', exact: true }).click();
    // Profile cards (workload presets) with an Apply affordance — assert without
    // applying (applying would mutate the cluster's config).
    await expect(page.getByRole('button', { name: 'Apply' }).first()).toBeVisible();
  });

  test('drift tab shows drift state and resolution affordance', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/configuration`);
    await page.getByRole('button', { name: 'Drift', exact: true }).click();
    // Either there is pending drift (with a Resolve action) or an empty state.
    await expect(
      page.getByText(/Resolve drift|No pending drift/i).first(),
    ).toBeVisible();
  });
});
