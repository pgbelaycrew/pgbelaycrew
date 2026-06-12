// SPDX-License-Identifier: AGPL-3.0-or-later
import { test, expect } from '@playwright/test';

test('login page loads without console errors', async ({ page }) => {
  const errors: string[] = [];
  page.on('pageerror', (e) => errors.push(e.message));
  page.on('console', (msg) => {
    if (msg.type() === 'error') errors.push(msg.text());
  });
  await page.goto('/login');
  await expect(page.getByText('Welcome to pgbelaycrew')).toBeVisible();
  expect(errors).toEqual([]);
});

test('redirects to login when accessing protected route unauthenticated', async ({ page }) => {
  await page.goto('/clusters');
  await expect(page).toHaveURL(/\/login/);
});

test('mock login then dashboard', async ({ page }) => {
  await page.goto('/login');
  await page.getByText('Operator', { exact: true }).click();
  await page.getByRole('button', { name: 'Enter console' }).click();
  await expect(page).toHaveURL(/\/dashboard/);
  await expect(page.getByText('Total clusters')).toBeVisible();
});
