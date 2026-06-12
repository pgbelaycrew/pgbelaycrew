<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { goto } from '$app/navigation';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import Button from '$lib/components/Button.svelte';
  import Modal from '$lib/components/Modal.svelte';
  import PageHeader from '$lib/components/PageHeader.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import { apiClient } from '$lib/api';
  import type { ApprovalRequest } from '$lib/api/http-client';
  import { hasRole } from '$lib/auth/rbac';
  import { session } from '$lib/auth/session';
  import { commonCopy } from '$lib/copy/common';
  import { toasts } from '$lib/stores/toasts';
  import { formatDate } from '$lib/format';

  let pending: ApprovalRequest[] = [];
  let loading = true;
  let busyId: string | null = null;
  // Approving here executes irreversible destructive operations (CA / master-
  // key revoke, cluster delete), so Approve routes through a verbatim
  // confirmation Modal rather than firing on a single click. Reject stays a
  // single click — it cancels the operation, the safe direction.
  let confirmReq: ApprovalRequest | null = null;

  $: currentEmail = $session?.email ?? '';

  function labelForResource(t: string): string {
    switch (t) {
      case 'pki_ca.rollover':
        return 'Rotate internal CA';
      case 'pki_ca.revoke':
        return 'Revoke internal CA';
      case 'master_key.rotate':
        return 'Rotate master key';
      case 'master_key.revoke':
        return 'Revoke master key';
      case 'cluster.delete':
        return 'Delete cluster';
      default:
        return t;
    }
  }

  onMount(async () => {
    if (!hasRole('admin')) {
      toasts.error(commonCopy.errors.rbacBlocked);
      goto('/dashboard');
      return;
    }
    await refresh();
    loading = false;
  });

  async function refresh() {
    try {
      pending = await apiClient.approvals.listPending();
    } catch (e) {
      toasts.error((e as Error).message);
    }
  }

  async function decide(req: ApprovalRequest, decision: 'approve' | 'reject') {
    busyId = req.id;
    try {
      await apiClient.approvals.decide(req.id, decision);
      toasts.success(decision === 'approve' ? 'Approval recorded.' : 'Request rejected.');
      confirmReq = null;
      await refresh();
    } catch (e) {
      toasts.error((e as Error).message);
    } finally {
      busyId = null;
    }
  }

  function alreadyVoted(req: ApprovalRequest): boolean {
    if (!currentEmail || !req.approvals) return false;
    return req.approvals.some((a) => a.approver === currentEmail);
  }
</script>

<PageHeader title="Approvals" subtitle="Pending requests waiting on your approval." />

{#if loading}
  <p class="text-sm text-text-tertiary">{commonCopy.loading.default}…</p>
{:else}
  <section class="block">
    <header class="block-head">
      <h2 class="block-title">Pending</h2>
      <span class="block-count">{pending.length}</span>
    </header>
    <BracketFrame>
      <div class="table-wrap">
        {#if pending.length === 0}
          <p class="empty">No pending approvals require your decision.</p>
        {:else}
          <table class="t">
            <thead>
              <tr>
                <th>Action</th>
                <th>Resource</th>
                <th>Requested by</th>
                <th>Requested</th>
                <th>Progress</th>
                <th class="t-actions" aria-label="actions"></th>
              </tr>
            </thead>
            <tbody>
              {#each pending as req (req.id)}
                {@const voted = alreadyVoted(req)}
                <tr>
                  <td>{labelForResource(req.resourceType)}</td>
                  <td><TechBadge value={req.resourceId} /></td>
                  <td class="text-xs text-text-tertiary">{req.requestedBy ?? '—'}</td>
                  <td class="text-xs text-text-tertiary">
                    {formatDate(req.requestedAt, 'relative')}
                  </td>
                  <td class="text-xs text-text-tertiary">
                    {req.currentCount ?? req.approvals?.length ?? 0} / {req.requiredCount}
                  </td>
                  <td class="t-actions">
                    <div class="row-actions">
                      {#if voted}
                        <span class="text-xs text-text-tertiary">Your vote recorded</span>
                      {:else}
                        <Button
                          variant="primary"
                          size="sm"
                          disabled={busyId === req.id}
                          on:click={() => (confirmReq = req)}
                        >
                          Approve
                        </Button>
                        <Button
                          variant="danger"
                          size="sm"
                          disabled={busyId === req.id}
                          on:click={() => decide(req, 'reject')}
                        >
                          Reject
                        </Button>
                      {/if}
                    </div>
                  </td>
                </tr>
              {/each}
            </tbody>
          </table>
        {/if}
      </div>
    </BracketFrame>
  </section>
{/if}

<!-- Destructive approve confirmation: typing the operation label is required
     before an irreversible approval (CA/master-key revoke, cluster delete) is
     recorded — matching every other destructive flow in the app. -->
<Modal
  open={confirmReq !== null}
  title={confirmReq ? labelForResource(confirmReq.resourceType) : ''}
  variant="destructive"
  verbatim={confirmReq ? labelForResource(confirmReq.resourceType) : undefined}
  confirmText="Approve"
  loading={confirmReq !== null && busyId === confirmReq.id}
  onConfirm={() => {
    if (confirmReq) return decide(confirmReq, 'approve');
  }}
  onCancel={() => (confirmReq = null)}
>
  {#if confirmReq}
    <p>
      You are recording a second-person approval for
      <strong>{labelForResource(confirmReq.resourceType)}</strong>
      on resource <code>{confirmReq.resourceId}</code>.
    </p>
    <p class="text-sm text-text-secondary">
      This is irreversible: once the approval quorum is met the operation executes automatically.
    </p>
  {/if}
</Modal>

<style>
  .block {
    margin-top: var(--space-8);
  }
  .block-head {
    display: flex;
    align-items: baseline;
    gap: var(--space-3);
    margin-bottom: var(--space-3);
  }
  .block-title {
    font-size: var(--font-size-md);
    font-weight: 500;
    margin: 0;
  }
  .block-count {
    font-size: var(--font-size-xs);
    color: var(--color-text-tertiary);
  }
  .table-wrap {
    overflow-x: auto;
  }
  .t {
    width: 100%;
    border-collapse: collapse;
    font-size: var(--font-size-sm);
  }
  .t th,
  .t td {
    text-align: left;
    padding: var(--space-2) var(--space-3);
    border-bottom: 1px solid var(--color-border-subtle);
  }
  .t th {
    font-weight: 500;
    color: var(--color-text-secondary);
  }
  .t-actions {
    text-align: right;
    width: 1%;
    white-space: nowrap;
  }
  .row-actions {
    display: flex;
    justify-content: flex-end;
    gap: var(--space-2);
  }
  .empty {
    color: var(--color-text-tertiary);
    font-size: var(--font-size-sm);
    margin: 0;
    padding: var(--space-3);
  }
</style>
