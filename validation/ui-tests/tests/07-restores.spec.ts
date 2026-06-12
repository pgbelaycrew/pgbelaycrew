// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Use case: the restore wizard. Covers SPEC scenarios 09 (sandbox / recover-data),
// 10 (drill) and 11 (emergency) on the *flow* level. Destructive execution is
// deliberately NOT performed on the shared harness — these tests assert that the
// wizard exposes the right intents, modes, and safety gates, and stop at the
// final confirm button.
import { test, expect } from '@playwright/test';
import { openCluster, CLUSTER_A } from '../helpers/nav';

async function openWizard(page: import('@playwright/test').Page): Promise<string> {
  const id = await openCluster(page, CLUSTER_A);
  await page.goto(`/clusters/${id}/restore/new`);
  await expect(page.getByRole('heading', { name: /Restore wizard/ })).toBeVisible();
  return id;
}

test.describe('restore wizard', () => {
  test('intent step offers sandbox, recover-data and restore-cluster', async ({ page }) => {
    await openWizard(page);
    await expect(page.getByRole('button', { name: /^Sandbox/ })).toBeVisible();
    await expect(page.getByRole('button', { name: /^Recover data/ })).toBeVisible();
    await expect(page.getByRole('button', { name: /^Restore cluster/ })).toBeVisible();
  });

  test('sandbox flow reaches the execute gate (without starting)', async ({ page }) => {
    await openWizard(page);
    await page.getByRole('button', { name: /^Sandbox/ }).click();
    await page.getByRole('button', { name: 'Next' }).click();

    // The sandbox path is fully reversible and should reach a "Start restore"
    // affordance. We assert the gate exists but do NOT execute it.
    await expect(page.getByRole('button', { name: /Start restore/i })).toBeVisible();
  });

  test('restore-cluster advances to an execute/authorize gate (without executing)', async ({
    page,
  }) => {
    await openWizard(page);
    await page.getByRole('button', { name: /^Restore cluster/ }).click();
    await page.getByRole('button', { name: 'Next' }).click();

    // The disaster-recovery path is mode-driven (drill vs real). We assert the
    // wizard reaches a terminal action gate but never click it — no production
    // touch. Bounded walk to the final step.
    for (let i = 0; i < 4; i++) {
      const guard = page.getByText(
        /approval required|Type the cluster name|RESTORE PROD NOW|Awaiting another admin/i,
      );
      if (await guard.first().isVisible().catch(() => false)) break;
      const next = page.getByRole('button', { name: 'Next' });
      if (!(await next.isVisible().catch(() => false))) break;
      await next.click();
      await page.waitForTimeout(300);
    }

    // Either a destructive safety gate or the generic execute gate must be the
    // terminal control. We stop here.
    await expect(
      page
        .getByText(/approval required|Type the cluster name|RESTORE PROD NOW|Awaiting another admin/i)
        .first()
        .or(page.getByRole('button', { name: /Start restore/i })),
    ).toBeVisible();
  });
});

test.describe('approvals queue', () => {
  test('approvals page renders the pending queue', async ({ page }) => {
    await page.goto('/approvals');
    await expect(page.getByRole('heading', { name: 'Approvals' })).toBeVisible();
    await expect(page.getByRole('heading', { name: 'Pending' })).toBeVisible();
  });
});
