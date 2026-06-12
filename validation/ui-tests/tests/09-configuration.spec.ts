// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Use case: configuration advisor. Covers SPEC scenarios 05 (discovery/drift)
// and 06 (config advisor). Also touches the cluster "danger zone" deletion gate
// (scenario 12) without confirming it.
import { test, expect } from '@playwright/test';
import { openCluster, CLUSTER_A } from '../helpers/nav';

test.describe('configuration — global', () => {
  test('global configuration overview lists per-cluster health', async ({ page }) => {
    await page.goto('/configuration');
    await expect(page.getByRole('heading', { name: 'Overview' })).toBeVisible();
    await expect(page.getByRole('heading', { name: 'Health by cluster' })).toBeVisible();
  });
});

test.describe('configuration — per cluster advisor', () => {
  test('all advisor tabs are reachable', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/configuration`);

    for (const tab of ['Overview', 'Findings', 'Profiles', 'Drift', 'History', 'Enroll']) {
      const btn = page.getByRole('button', { name: tab, exact: true });
      await expect(btn).toBeVisible();
      await btn.click();
      // The page stays on the configuration route after switching tabs.
      await expect(page).toHaveURL(new RegExp(`/clusters/${id}/configuration`));
    }
  });

  test('WAL-G configuration and raw JSON editor are present', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/configuration`);
    await expect(page.getByRole('heading', { name: /WAL-G configuration/i })).toBeVisible();
    await expect(page.getByRole('button', { name: /Edit raw JSON/i })).toBeVisible();
  });

  test('danger zone exposes a gated cluster-deletion request', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/configuration`);
    await expect(page.getByRole('heading', { name: /Danger zone/i })).toBeVisible();
    // The deletion request exists but is approval-gated (one second-person
    // approval) — assert the affordance, do not confirm an actual deletion on
    // the shared harness.
    await expect(page.getByRole('button', { name: /Request deletion/i })).toBeVisible();
  });

  test('enroll tab surfaces agent enrollment for the cluster', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/configuration`);
    await page.getByRole('button', { name: 'Enroll', exact: true }).click();
    await expect(
      page.getByText(/Enrolled agents|Enroll new agent|No agents enrolled/i).first(),
    ).toBeVisible();
  });
});
