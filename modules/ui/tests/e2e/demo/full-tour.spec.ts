// SPDX-License-Identifier: AGPL-3.0-or-later
import { test, expect } from '@playwright/test';

test.describe('demo tour @nightly', () => {
  test('full operator tour', async ({ page }) => {
    await page.goto('/login');
    await page.getByText('Operator', { exact: true }).click();
    await page.getByRole('button', { name: 'Enter console' }).click();
    await expect(page).toHaveURL(/\/dashboard/);

    await page.getByRole('link', { name: 'Clusters' }).first().click();
    await expect(page.getByText('prod-app-db')).toBeVisible();

    await page.getByText('prod-app-db').click();
    await expect(page).toHaveURL(/clusters\/cl-prod-app-db/);

    await page.getByRole('link', { name: 'Backups' }).first().click();
    await expect(page.getByText('Trigger backup')).toBeVisible();
  });
});
