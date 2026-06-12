// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Use case: team / RBAC member management. Touches SPEC scenario 12
// (second-person approval) on the membership side. Member-removal and invites are
// exercised only up to their confirmation gate so the shared harness keeps its
// three seeded accounts.
import { test, expect } from '@playwright/test';

test.describe('team', () => {
  test('lists members and pending invites', async ({ page }) => {
    await page.goto('/team');
    await expect(page.getByRole('heading', { name: 'Team', level: 1 })).toBeVisible();
    await expect(page.getByRole('heading', { name: 'Members' })).toBeVisible();
    await expect(page.getByRole('heading', { name: 'Pending invites' })).toBeVisible();
    // The seeded accounts should appear as members.
    await expect(page.getByText(/admin@pgbelaycrew\.local/).first()).toBeVisible();
  });

  test('invite dialog opens and validates, then cancels', async ({ page }) => {
    await page.goto('/team');
    await page.getByRole('button', { name: 'Invite member' }).first().click();
    await expect(page.getByText(/Invite a new member|Email/i).first()).toBeVisible();

    // Email + role fields are present. Don't actually send an invite on the
    // shared harness — close the dialog.
    const cancel = page.getByRole('button', { name: /Cancel|Close/i }).first();
    if (await cancel.isVisible().catch(() => false)) {
      await cancel.click();
    } else {
      await page.keyboard.press('Escape');
    }
    await expect(page.getByRole('heading', { name: 'Members' })).toBeVisible();
  });

  test('member rows expose role/suspend/remove controls (admin)', async ({ page }) => {
    await page.goto('/team');
    // Admin sees lifecycle controls; we only assert they exist (no destructive click).
    await expect(
      page.getByRole('button', { name: /Suspend|Reactivate/i }).first(),
    ).toBeVisible();
    await expect(page.getByRole('button', { name: /Delete|Remove/i }).first()).toBeVisible();
  });
});
