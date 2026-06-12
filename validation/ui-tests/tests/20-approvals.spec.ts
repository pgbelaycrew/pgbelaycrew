// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Use case: the UNIFIED approval model (commit ac6d43e — "single second-person
// approval everywhere"). Every gated operation now opens exactly ONE approval
// request, the requester can never approve their own request, and a granted
// approval therefore always represents two distinct humans (the requester who
// opens it + the one other admin who approves).
//
// This spec exercises every gated approval surface the console exposes in the UI:
//   - restore-cluster:real / emergency   → restore wizard "authorize" gate
//   - cluster.delete                      → cluster danger zone
//   - master_key.rotate / .revoke         → security center
//   - pki_ca.rollover / .revoke           → security center
//   - the /approvals decision queue       → admin-only
//
// Like the rest of the suite it is NON-DESTRUCTIVE by design: it asserts that
// each surface presents the unified single-approval gate and copy, and that no
// stale "dual approval / two admins / second approver / N=2" language survives —
// but it never confirms a destructive action and never creates a pending request
// on the shared harness.
//
// What is deliberately NOT covered here:
//   - The full two-person GRANT (request → a *different* admin approves → the
//     destructive callback fires). The harness seeds a single admin account, and
//     a real grant would execute a destructive op, so the end-to-end grant +
//     "requester cannot self-approve" invariant lives in the backend engine
//     tests (modules/backend/internal/auth/approvals/approvals_test.go ::
//     TestSeparationOfDutyIsAbsolute) and the manual validation scenarios
//     11 (emergency) and 12 (cluster delete).
//   - backup.delete: gated server-side (required_count = 1) but this build
//     surfaces no delete affordance in the backups UI, so it is covered only by
//     the backend tests.
import { test, expect, type Page } from '@playwright/test';
import { openCluster, CLUSTER_A } from '../helpers/nav';
import { USERS } from '../helpers/users';

// Phrases the unification removed. If any of these resurface on an approval
// surface, the copy has regressed to the old dual-control model.
const STALE_APPROVAL_COPY =
  /dual approval|two admins|two-admin|second approver|second admin approval|N=2|requires two|\/\s*2\b/i;

async function bodyText(page: Page): Promise<string> {
  return (await page.locator('body').innerText()) ?? '';
}

test.describe('approvals queue (/approvals)', () => {
  test('renders the pending queue with the unified single-approval framing', async ({ page }) => {
    await page.goto('/approvals');
    await expect(page.getByRole('heading', { name: 'Approvals' })).toBeVisible();
    await expect(page.getByRole('heading', { name: 'Pending' })).toBeVisible();

    // Subtitle was "Pending two-admin requests…" before the unification.
    await expect(
      page.getByText(/Pending requests waiting on your approval/i),
    ).toBeVisible();

    // Either the empty-state message or the pending table renders. When the
    // table renders, the progress column is single-approval framed (… / 1).
    const empty = page.getByText(/No pending approvals require your decision/i);
    const progressHeader = page.getByRole('columnheader', { name: /Progress/i });
    await expect(empty.or(progressHeader).first()).toBeVisible();

    expect(await bodyText(page)).not.toMatch(STALE_APPROVAL_COPY);
  });
});

test.describe('approvals queue is admin-only', () => {
  // The decision queue is gated on the admin role (onMount redirects everyone
  // else). operator@ resolves to the viewer role out of the box, so the viewer
  // session is a faithful "non-admin" probe.
  test.use({ storageState: USERS.viewer.storageState });

  test('a non-admin is bounced from /approvals to the dashboard', async ({ page }) => {
    await page.goto('/approvals');
    await page.waitForURL(/\/dashboard(\?.*)?$/, { timeout: 20_000, waitUntil: 'commit' });
    await expect(page.getByText('Total clusters')).toBeVisible();
  });
});

test.describe('cluster deletion request — single second-person approval', () => {
  test('danger zone and modal require another administrator, no dual-approval copy', async ({
    page,
  }) => {
    const id = await openCluster(page, CLUSTER_A);
    await page.goto(`/clusters/${id}/configuration`);
    await expect(page.getByRole('heading', { name: /Danger zone/i })).toBeVisible();

    // The danger-zone blurb itself is the unified copy.
    await expect(
      page.getByText(/requires another administrator to approve/i),
    ).toBeVisible();

    // Open the request modal (but never confirm) and assert it repeats the
    // single second-person framing.
    const requestBtn = page.getByRole('button', { name: /Request deletion/i });
    await expect(requestBtn).toBeVisible();
    await requestBtn.click();

    const dialog = page.getByRole('dialog');
    await expect(
      dialog.getByText(/Another administrator must approve before the cluster is removed/i),
    ).toBeVisible();

    expect(await bodyText(page)).not.toMatch(STALE_APPROVAL_COPY);

    // Close without submitting — the cluster is left untouched.
    await page.keyboard.press('Escape');
    await expect(dialog).toBeHidden();
  });
});

test.describe('master-key & CA rotation requests — single second-person approval', () => {
  test('master-key rotate modal requires approval from another admin', async ({ page }) => {
    await page.goto('/security');
    await page.getByRole('button', { name: /Rotate…/ }).first().click();

    const dialog = page.getByRole('dialog');
    await expect(dialog.getByText(/Rotate master key/i).first()).toBeVisible();
    await expect(
      dialog.getByText(/Another admin must approve before the rotation can be executed/i),
    ).toBeVisible();

    // Do NOT click "Begin rotation" — that would open a real rotation request.
    await page.keyboard.press('Escape');
    await expect(dialog).toBeHidden();
  });

  test('CA rotate modal requires approval from another admin', async ({ page }) => {
    await page.goto('/security');
    await page.getByRole('button', { name: /Rotate CA…/ }).first().click();

    const dialog = page.getByRole('dialog');
    await expect(
      dialog.getByText(/Another admin must approve before the rotation can be executed/i),
    ).toBeVisible();

    await page.keyboard.press('Escape');
    await expect(dialog).toBeHidden();
  });

  test('security center carries no stale two-admin / dual-approval copy', async ({ page }) => {
    await page.goto('/security');
    await expect(page.getByRole('heading', { name: 'Security', level: 1 })).toBeVisible();
    expect(await bodyText(page)).not.toMatch(STALE_APPROVAL_COPY);
  });
});

test.describe('restore-cluster:real authorize gate — single second-person approval', () => {
  test('real takeover is framed as approval-required, never dual approval', async ({ page }) => {
    const id = await openCluster(page, CLUSTER_A);
    // Deep-link straight into the real-takeover variant of the wizard.
    await page.goto(`/clusters/${id}/restore/new?intent=restore-cluster&clusterMode=real`);
    await expect(page.getByRole('heading', { name: /Restore wizard/ })).toBeVisible();

    // The wizard header reversibility label is the deterministic unified-copy
    // signal for real mode: "Replaces production · approval required".
    await expect(page.getByText(/approval required/i).first()).toBeVisible();

    // Bounded, non-destructive walk toward the authorize step. We never submit:
    // phase 'authorize' renders its heading + verbatim input BEFORE any run is
    // created, so reaching it costs nothing. If target selection blocks the walk
    // we stop early — the header label above already proves the unified copy.
    for (let i = 0; i < 6; i++) {
      const gate = page.getByRole('heading', { name: /^Approval required$/i });
      if (await gate.isVisible().catch(() => false)) break;
      const next = page.getByRole('button', { name: 'Next' });
      if (!(await next.isVisible().catch(() => false))) break;
      await next.click();
      await page.waitForTimeout(300);
    }

    const gate = page.getByRole('heading', { name: /^Approval required$/i });
    if (await gate.isVisible().catch(() => false)) {
      // The authorize step's help text is the single second-person framing.
      await expect(
        page.getByText(/Restoring over production requires another admin to approve/i),
      ).toBeVisible();
    }

    // Whatever phase we ended on, the dual-approval language must be gone.
    expect(await bodyText(page)).not.toMatch(STALE_APPROVAL_COPY);
  });
});
