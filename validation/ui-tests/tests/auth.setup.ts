// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Auth bootstrap: sign in once per role through Dex and persist the session so
// the functional specs don't pay the OIDC round-trip on every test. Runs as the
// "setup" project (a dependency of the chromium project).
import { test as setup } from '@playwright/test';
import { loginViaDex } from '../helpers/auth';
import { USERS } from '../helpers/users';

// Sign the three roles in one at a time: concurrent OIDC code exchanges can
// race Dex's in-memory store, and the console rate-limits auth by IP — serial
// logins keep us under the per-minute budget (loginViaDex also backs off on 429).
setup.describe.configure({ mode: 'serial' });

setup('authenticate as admin', async ({ page }) => {
  await loginViaDex(page, USERS.admin);
  await page.context().storageState({ path: USERS.admin.storageState });
});

setup('authenticate as operator', async ({ page }) => {
  await loginViaDex(page, USERS.operator);
  await page.context().storageState({ path: USERS.operator.storageState });
});

setup('authenticate as viewer', async ({ page }) => {
  await loginViaDex(page, USERS.viewer);
  await page.context().storageState({ path: USERS.viewer.storageState });
});
