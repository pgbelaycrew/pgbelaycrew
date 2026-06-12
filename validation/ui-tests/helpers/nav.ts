// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Navigation helpers. Cluster routes are keyed by UUID, not by slug, so tests
// can't hard-code paths — they resolve the id at runtime from the cluster list.
import { expect, type Page } from '@playwright/test';

/** The two clusters the harness seeds (see ../../README.md "Topology"). */
export const CLUSTER_A = 'cluster-a';
export const CLUSTER_B = 'cluster-b';

/**
 * Open the clusters list, click the named cluster card, and return its UUID
 * (parsed from the resulting URL). Leaves the page on the cluster overview.
 */
export async function openCluster(page: Page, name: string = CLUSTER_A): Promise<string> {
  await page.goto('/clusters');
  await expect(page.getByRole('heading', { name: 'Clusters', level: 1 })).toBeVisible();
  // Cluster cards are buttons with an "Open <name>" accessible name.
  await page.getByRole('button', { name: new RegExp(`Open ${name}\\b`, 'i') }).first().click();
  await page.waitForURL(/\/clusters\/[0-9a-f-]{36}/i, { timeout: 20_000 });
  const match = page.url().match(/\/clusters\/([0-9a-f-]{36})/i);
  if (!match) throw new Error(`could not resolve cluster id for "${name}" from ${page.url()}`);
  return match[1];
}

/** Resolve a cluster id without leaving the test on its detail page. */
export async function clusterId(page: Page, name: string = CLUSTER_A): Promise<string> {
  const id = await openCluster(page, name);
  return id;
}

/** Click a primary sidebar item by its visible label. */
export async function sidebarGoto(page: Page, label: string): Promise<void> {
  await page.locator('aside').getByRole('link', { name: new RegExp(`^${label}`, 'i') }).first().click();
}
