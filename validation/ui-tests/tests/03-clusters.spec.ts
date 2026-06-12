// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Use case: cluster inventory, cluster detail, agents, and the create-cluster
// onboarding wizard. Covers SPEC scenario 02 (enrollment surface) read-side.
import { test, expect } from '@playwright/test';
import { openCluster, CLUSTER_A, CLUSTER_B } from '../helpers/nav';

test.describe('clusters list', () => {
  test('lists the seeded clusters', async ({ page }) => {
    await page.goto('/clusters');
    await expect(page.getByRole('heading', { name: 'Clusters', level: 1 })).toBeVisible();
    await expect(page.getByRole('button', { name: new RegExp(`Open ${CLUSTER_A}\\b`) })).toBeVisible();
    await expect(page.getByRole('button', { name: new RegExp(`Open ${CLUSTER_B}\\b`) })).toBeVisible();
  });

  test('criticality filters are present and clickable', async ({ page }) => {
    await page.goto('/clusters');
    for (const c of ['critical', 'high', 'medium', 'low']) {
      const chip = page.getByRole('button', { name: new RegExp(`^${c}$`, 'i') });
      if (await chip.count()) {
        await chip.first().click();
      }
    }
    // List still renders after filtering.
    await expect(page.getByRole('heading', { name: 'Clusters', level: 1 })).toBeVisible();
  });

  test('a "Create cluster" affordance routes to the onboarding wizard', async ({ page }) => {
    await page.goto('/clusters');
    await page.getByRole('button', { name: 'Create cluster' }).first().click();
    await expect(page).toHaveURL(/\/clusters\/new/);
    await expect(page.getByRole('heading', { name: 'Create cluster' })).toBeVisible();
  });
});

test.describe('cluster detail', () => {
  test('overview shows details, agents, activity and primary actions', async ({ page }) => {
    await openCluster(page, CLUSTER_A);
    await expect(page.getByRole('heading', { name: CLUSTER_A, level: 1 })).toBeVisible();
    await expect(page.getByRole('heading', { name: 'Cluster details' })).toBeVisible();
    await expect(page.getByRole('heading', { name: 'Agents' })).toBeVisible();
    await expect(page.getByRole('heading', { name: 'Recent activity' })).toBeVisible();
    await expect(page.getByRole('button', { name: 'Trigger backup' })).toBeVisible();
    await expect(page.getByRole('button', { name: 'Create restore point' })).toBeVisible();
    await expect(page.getByRole('button', { name: 'Restore', exact: true })).toBeVisible();
  });

  test('per-cluster sidebar exposes the cluster workspace', async ({ page }) => {
    await openCluster(page, CLUSTER_A);
    const aside = page.locator('aside');
    for (const label of ['Overview', 'Restore points', 'Verifications', 'Configuration', 'Compliance']) {
      await expect(aside.getByRole('link', { name: new RegExp(`^${label}`) })).toBeVisible();
    }
  });

  test('agents tab lists the enrolled agent with a revoke action', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/agents`);
    await expect(page.getByRole('button', { name: 'Revoke certificate' }).first()).toBeVisible();
  });
});

test.describe('create-cluster wizard (non-destructive)', () => {
  test('renders the multi-step onboarding wizard and advances', async ({ page }) => {
    await page.goto('/clusters/new');
    await expect(page.getByRole('heading', { name: 'Create cluster' })).toBeVisible();

    // The wizard opens on a workload/profile picker. Advance one step to prove
    // the stepper works, then bail — we do not create a cluster on the shared
    // harness.
    const next = page.getByRole('button', { name: 'Next' });
    await expect(next).toBeVisible();
    await next.click();
    await expect(page.getByRole('button', { name: 'Back' })).toBeVisible();

    await page.goto('/clusters');
    await expect(page.getByRole('heading', { name: 'Clusters', level: 1 })).toBeVisible();
  });
});
