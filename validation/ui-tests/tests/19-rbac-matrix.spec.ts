// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Use case: the full RBAC matrix — every gated control × every role, asserting
// the console UI hides controls the session's effective role may not use.
//
// Environment note: roles are NOT derived from the email local-part. The
// backend (modules/backend/internal/auth/userstore.go) bootstraps the first
// matching email as `admin` and defaults everyone else to `viewer`; higher
// roles are granted later via the team UI. So out of the box `operator@`
// resolves to the `viewer` role — the last test promotes it to exercise the
// operator tier for real, then reverts.
import { test, expect } from '@playwright/test';
import { USERS } from '../helpers/users';
import { clusterId } from '../helpers/nav';
import { loginViaDex } from '../helpers/auth';
import { GATED_CONTROLS, effectiveRole } from '../helpers/rbac';

test.describe.configure({ mode: 'serial' });

test.describe('RBAC matrix', () => {
  test('admin can access every gated control', async ({ page }) => {
    expect(await effectiveRole(page)).toBe('admin');
    const cid = await clusterId(page);
    for (const ctl of GATED_CONTROLS) {
      await ctl.open(page, cid);
      await expect(ctl.control(page), `admin should see ${ctl.key}`).toBeVisible();
    }
  });

  // viewer is below every gate; the operator *account* currently resolves to
  // viewer too (see file header), so both must be denied all gated controls.
  for (const acct of ['viewer', 'operator'] as const) {
    test(`${acct} account is denied every gated control`, async ({ browser }) => {
      const ctx = await browser.newContext({ storageState: USERS[acct].storageState });
      const page = await ctx.newPage();
      try {
        // Both accounts hold the viewer role in a clean environment.
        expect(await effectiveRole(page)).toBe('viewer');
        const cid = await clusterId(page);
        for (const ctl of GATED_CONTROLS) {
          await ctl.open(page, cid);
          await expect(ctl.control(page), `${acct} must NOT see ${ctl.key}`).toHaveCount(0);
        }
      } finally {
        await ctx.close();
      }
    });
  }

  for (const acct of ['admin', 'operator', 'viewer'] as const) {
    test(`${acct} retains baseline read access`, async ({ browser }) => {
      const ctx = await browser.newContext({ storageState: USERS[acct].storageState });
      const page = await ctx.newPage();
      try {
        await page.goto('/dashboard');
        await expect(page.getByText('Total clusters')).toBeVisible();
        const cid = await clusterId(page);
        await page.goto(`/clusters/${cid}/compliance`);
        await expect(page.getByRole('heading', { name: 'Controls' })).toBeVisible();
        await page.goto('/audit');
        await expect(page.getByRole('button', { name: /Export CSV/i })).toBeVisible();
      } finally {
        await ctx.close();
      }
    });
  }

  test('promoting operator unlocks the operator tier (then reverts)', async ({ browser }) => {
    const adminCtx = await browser.newContext({ storageState: USERS.admin.storageState });
    const adminPage = await adminCtx.newPage();

    await adminPage.goto('/team');
    await expect(adminPage.getByRole('heading', { name: 'Team', level: 1 })).toBeVisible();
    const roleSelect = adminPage
      .locator('tr', { hasText: USERS.operator.email })
      .locator('select')
      .first();
    if (!(await roleSelect.count())) {
      await adminCtx.close();
      test.skip(true, 'no role-change control on the team page');
    }

    await roleSelect.selectOption({ label: 'Operator' });
    // Success toast is best-effort; the authoritative check is /auth/me below.
    await adminPage.getByText(/Role updated/i).first().waitFor({ timeout: 8000 }).catch(() => {});

    try {
      // Fresh operator session now reflects the granted role.
      const opCtx = await browser.newContext({ storageState: { cookies: [], origins: [] } });
      const opPage = await opCtx.newPage();
      try {
        await loginViaDex(opPage, USERS.operator);
        expect(await effectiveRole(opPage)).toBe('operator');
        const cid = await clusterId(opPage);

        // Operator-tier controls are now visible...
        for (const ctl of GATED_CONTROLS.filter((c) => c.min === 'operator')) {
          await ctl.open(opPage, cid);
          await expect(ctl.control(opPage), `operator should see ${ctl.key}`).toBeVisible();
        }
        // ...but admin-only controls remain hidden.
        for (const ctl of GATED_CONTROLS.filter((c) => c.min === 'admin')) {
          await ctl.open(opPage, cid);
          await expect(ctl.control(opPage), `operator must NOT see ${ctl.key}`).toHaveCount(0);
        }
      } finally {
        await opCtx.close();
      }
    } finally {
      // Revert the grant so the shared environment is left as found.
      await adminPage.goto('/team');
      await adminPage
        .locator('tr', { hasText: USERS.operator.email })
        .locator('select')
        .first()
        .selectOption({ label: 'Viewer' })
        .catch(() => {});
      await adminCtx.close();
    }
  });
});
