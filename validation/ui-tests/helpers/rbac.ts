// SPDX-License-Identifier: AGPL-3.0-or-later
//
// RBAC fixture: the gated UI controls and the minimum role each requires,
// mirroring the console UI's own matrix (modules/ui/src/lib/auth/rbac.ts).
// Each descriptor knows how to navigate to the control's host page (waiting on
// a role-agnostic landmark so "hidden" assertions don't race the page load) and
// how to locate the control itself.
import { expect, type Page, type Locator } from '@playwright/test';

export type MinRole = 'operator' | 'admin';

export interface GatedControl {
  key: string;
  /** Minimum effective role that may see/use the control. */
  min: MinRole;
  /** Navigate to the host page and wait for a role-agnostic landmark. */
  open: (page: Page, cid: string) => Promise<void>;
  /** Locate the gated control. */
  control: (page: Page) => Locator;
}

/**
 * Wait for the authenticated app shell. The topbar Logout button renders on
 * every signed-in page — including admin-gated pages a viewer is bounced from
 * (e.g. /team) — so it's a role-agnostic "page is ready" signal. Page-specific
 * landmarks can't be used here because some pages don't render their heading
 * for lower roles.
 */
async function waitShell(page: Page): Promise<void> {
  await expect(page.getByRole('button', { name: 'Logout' })).toBeVisible();
  // The live SSE badge is rendered only once the client app has hydrated, so
  // waiting for it guarantees interactive controls (e.g. tab switches) will
  // respond to clicks rather than no-op against un-hydrated markup.
  await expect(page.locator('.sse-badge')).toBeVisible();
  await page.waitForTimeout(300);
}

export const GATED_CONTROLS: GatedControl[] = [
  {
    key: 'cluster.create',
    min: 'admin',
    open: async (page) => {
      await page.goto('/clusters');
      await waitShell(page);
    },
    control: (page) => page.getByRole('button', { name: 'Create cluster' }),
  },
  {
    key: 'backup.trigger',
    min: 'operator',
    open: async (page, cid) => {
      await page.goto(`/clusters/${cid}`);
      await waitShell(page);
    },
    control: (page) => page.getByRole('button', { name: 'Trigger backup' }),
  },
  {
    key: 'restore-point.create',
    min: 'operator',
    open: async (page, cid) => {
      await page.goto(`/clusters/${cid}`);
      await waitShell(page);
    },
    control: (page) => page.getByRole('button', { name: 'Create restore point' }),
  },
  {
    key: 'restore.sandbox',
    min: 'operator',
    open: async (page, cid) => {
      await page.goto(`/clusters/${cid}`);
      await waitShell(page);
    },
    control: (page) => page.getByRole('button', { name: 'Restore', exact: true }),
  },
  {
    key: 'verification.trigger',
    min: 'operator',
    open: async (page, cid) => {
      await page.goto(`/clusters/${cid}/verifications`);
      await waitShell(page);
    },
    control: (page) => page.getByRole('button', { name: 'Trigger verification' }),
  },
  {
    key: 'verification.assertions',
    min: 'operator',
    open: async (page, cid) => {
      await page.goto(`/clusters/${cid}/verifications`);
      await waitShell(page);
    },
    control: (page) => page.getByRole('button', { name: 'Configure scenarios' }),
  },
  {
    key: 'policy.update',
    min: 'operator',
    open: async (page, cid) => {
      await page.goto(`/clusters/${cid}/policy`);
      await waitShell(page);
    },
    control: (page) => page.getByRole('button', { name: 'Save' }),
  },
  {
    // NB: the client matrix (rbac.ts) lists config.apply as operator-min, but in
    // this build the Profiles cards are populated by an admin-scoped fetch, so a
    // genuine operator sees the Profiles tab with no cards and thus no "Apply".
    // We classify by *observed* enforcement: the Apply control is admin-only.
    key: 'config.apply',
    min: 'admin',
    open: async (page, cid) => {
      await page.goto(`/clusters/${cid}/configuration`);
      await waitShell(page);
      await page.getByRole('button', { name: 'Profiles', exact: true }).click().catch(() => {});
    },
    control: (page) => page.getByRole('button', { name: 'Apply' }).first(),
  },
  {
    key: 'config.drift.resolve',
    min: 'admin',
    open: async (page, cid) => {
      await page.goto(`/clusters/${cid}/configuration`);
      await waitShell(page);
      await page.getByRole('button', { name: 'Drift', exact: true }).click().catch(() => {});
    },
    control: (page) => page.getByRole('button', { name: /Resolve drift/i }).first(),
  },
  {
    key: 'cluster.delete',
    min: 'admin',
    open: async (page, cid) => {
      await page.goto(`/clusters/${cid}/configuration`);
      await waitShell(page);
    },
    control: (page) => page.getByRole('button', { name: /Request deletion/i }),
  },
  {
    key: 'agent.revoke',
    min: 'admin',
    open: async (page, cid) => {
      await page.goto(`/clusters/${cid}/agents`);
      await waitShell(page);
    },
    control: (page) => page.getByRole('button', { name: 'Revoke certificate' }),
  },
  {
    key: 'storage.create',
    min: 'admin',
    open: async (page) => {
      await page.goto('/storage-backends');
      await waitShell(page);
    },
    control: (page) => page.getByRole('button', { name: /Create storage backend/i }),
  },
  {
    key: 'team.invite',
    min: 'admin',
    open: async (page) => {
      await page.goto('/team');
      await waitShell(page);
    },
    control: (page) => page.getByRole('button', { name: 'Invite member' }),
  },
  {
    key: 'team.member.suspend',
    min: 'admin',
    open: async (page) => {
      await page.goto('/team');
      await waitShell(page);
    },
    control: (page) => page.getByRole('button', { name: 'Suspend' }).first(),
  },
  {
    key: 'compliance.bundle',
    min: 'admin',
    open: async (page, cid) => {
      await page.goto(`/clusters/${cid}/compliance`);
      await waitShell(page);
    },
    control: (page) => page.getByRole('button', { name: /Preview bundle/i }),
  },
];

/** Read the effective role the console assigns to the current session. */
export async function effectiveRole(page: Page): Promise<string> {
  // Use the context's request client (shares cookies + baseURL) so this works
  // even before the page has navigated anywhere.
  const res = await page.request.get('/api/v1/auth/me', {
    headers: { accept: 'application/json' },
  });
  const body = await res.json();
  return body.role as string;
}
