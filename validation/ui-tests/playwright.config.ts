// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Playwright config for the FULL UI end-to-end suite, run against the live
// validation harness (the Docker stack under ../). Unlike modules/ui's config
// — which boots a Vite dev server with mock data on :5173 — this suite drives
// the *real* console behind HAProxy on http://localhost, signs in through the
// real Dex OIDC flow, and talks to real PostgreSQL / MinIO / agents.
//
// Prereqs (see README.md):
//   cd ../ && docker compose up -d && ./scripts/seal-init.sh \
//             && ./scripts/enroll-agents.sh && ./scripts/seed-data.sh
//
import { defineConfig, devices } from '@playwright/test';

// The HAProxy frontend (single origin, same as prod). Override with
// PGBC_BASE_URL when the harness is bound elsewhere.
const BASE_URL = process.env.PGBC_BASE_URL ?? 'http://localhost';

export default defineConfig({
  testDir: './tests',
  // Use-case specs are written to be order-independent and to clean up after
  // themselves, but we keep workers modest so we don't hammer a single-host
  // validation stack (and so SSE assertions stay deterministic).
  fullyParallel: false,
  workers: process.env.CI ? 1 : 2,
  forbidOnly: !!process.env.CI,
  retries: process.env.CI ? 2 : 1,
  timeout: 60_000,
  expect: { timeout: 15_000 },
  reporter: [
    ['list'],
    ['html', { open: 'never', outputFolder: 'playwright-report' }],
  ],
  use: {
    baseURL: BASE_URL,
    // The harness runs cleartext HTTP without TLS — ignore cert noise and
    // don't try to upgrade.
    ignoreHTTPSErrors: true,
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure',
    video: 'retain-on-failure',
    actionTimeout: 15_000,
    navigationTimeout: 30_000,
  },
  projects: [
    // 1. Sign in once through Dex and persist the authenticated session.
    {
      name: 'setup',
      testMatch: /auth\.setup\.ts/,
    },
    // 2. Every functional spec reuses that session as the default (admin) user.
    {
      name: 'chromium',
      use: {
        ...devices['Desktop Chrome'],
        storageState: '.auth/admin.json',
      },
      dependencies: ['setup'],
      testIgnore: /auth\.setup\.ts/,
    },
  ],
});
