<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { goto } from '$app/navigation';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import Button from '$lib/components/Button.svelte';
  import Input from '$lib/components/Input.svelte';
  import Modal from '$lib/components/Modal.svelte';
  import PageHeader from '$lib/components/PageHeader.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import { apiClient } from '$lib/api';
  import { canDo, hasRole } from '$lib/auth/rbac';
  import { session } from '$lib/auth/session';
  import { teamCopy } from '$lib/copy/team';
  import { commonCopy } from '$lib/copy/common';
  import { toasts } from '$lib/stores/toasts';
  import { formatDate } from '$lib/format';
  import type { TeamMember, TeamInvite, TeamRole } from '$lib/domain';

  let members: TeamMember[] = [];
  let invites: TeamInvite[] = [];
  let loading = true;

  // Invite form
  let inviteOpen = false;
  let inviteEmail = '';
  let inviteRole: TeamRole = 'operator';
  let inviteEmailError = '';
  let inviteSubmitting = false;
  let lastInviteToken = ''; // shown once on success

  // Remove confirmation
  let removeOpen = false;
  let removeTarget: TeamMember | null = null;
  let removeSubmitting = false;

  $: currentEmail = $session?.email ?? '';
  $: pendingInvites = invites.filter((i) => i.status === 'pending');
  $: otherInvites = invites.filter((i) => i.status !== 'pending');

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
    [members, invites] = await Promise.all([apiClient.team.list(), apiClient.team.listInvites()]);
  }

  function roleLabel(r: TeamRole): string {
    return teamCopy.roles[r];
  }

  function memberStatus(m: TeamMember): { dot: 'online' | 'warning' | 'offline'; text: string } {
    if (m.status === 'suspended') return { dot: 'warning', text: 'suspended' };
    if (!m.lastActiveAt) return { dot: 'offline', text: 'never signed in' };
    return { dot: 'online', text: 'active' };
  }

  function openInvite() {
    inviteEmail = '';
    inviteRole = 'operator';
    inviteEmailError = '';
    lastInviteToken = '';
    inviteOpen = true;
  }

  async function submitInvite() {
    inviteEmailError = '';
    if (!inviteEmail.trim()) {
      inviteEmailError = teamCopy.invite.emailLabel + ' required';
      return;
    }
    inviteSubmitting = true;
    try {
      const r = await apiClient.team.inviteCreate({
        email: inviteEmail,
        role: inviteRole,
        invitedBy: currentEmail || 'unknown',
      });
      if (!r.ok) {
        inviteEmailError = r.reason ?? 'Failed to send invite.';
        return;
      }
      lastInviteToken = r.tokenOnce ?? '';
      toasts.success(teamCopy.invite.success);
      await refresh();
    } finally {
      inviteSubmitting = false;
    }
  }

  async function revokeInvite(inv: TeamInvite) {
    const r = await apiClient.team.inviteRevoke(inv.id);
    if (!r.ok) {
      toasts.error(r.reason ?? 'Could not revoke invite.');
      return;
    }
    toasts.success('Invite revoked.');
    await refresh();
  }

  async function changeRole(m: TeamMember, ev: Event) {
    const next = (ev.target as HTMLSelectElement).value as TeamRole;
    if (next === m.role) return;
    const wasAdmin = m.role === 'admin';
    if (wasAdmin && next !== 'admin' && !confirm(teamCopy.changeRole.confirmDemoteAdmin)) {
      // Reset the select back to the current role.
      (ev.target as HTMLSelectElement).value = m.role;
      return;
    }
    const r = await apiClient.team.updateRole(m.id, next, currentEmail || 'unknown');
    if (!r.ok) {
      toasts.error(r.reason ?? 'Could not update role.');
      (ev.target as HTMLSelectElement).value = m.role;
      return;
    }
    toasts.success(teamCopy.changeRole.success);
    await refresh();
  }

  function openRemove(m: TeamMember) {
    removeTarget = m;
    removeOpen = true;
  }

  async function toggleSuspend(m: TeamMember) {
    const next: 'active' | 'suspended' = m.status === 'active' ? 'suspended' : 'active';
    const r = await apiClient.team.setStatus(m.id, next, currentEmail || 'unknown');
    if (!r.ok) {
      toasts.error(r.reason ?? 'Could not update status.');
      return;
    }
    toasts.success(
      next === 'suspended' ? teamCopy.suspend.suspendSuccess : teamCopy.suspend.reactivateSuccess,
    );
    await refresh();
  }

  async function confirmRemove() {
    if (!removeTarget) return;
    removeSubmitting = true;
    try {
      const r = await apiClient.team.remove(removeTarget.id, currentEmail || 'unknown');
      if (!r.ok) {
        toasts.error(r.reason ?? 'Could not remove member.');
        return;
      }
      toasts.success(teamCopy.remove.success);
      removeOpen = false;
      removeTarget = null;
      await refresh();
    } finally {
      removeSubmitting = false;
    }
  }
</script>

<PageHeader title={teamCopy.list.title} subtitle={teamCopy.list.subtitle}>
  <svelte:fragment slot="actions">
    {#if canDo('team.invite')}
      <Button variant="primary" iconLeft="user-plus" on:click={openInvite}>
        {teamCopy.list.invite}
      </Button>
    {/if}
  </svelte:fragment>
</PageHeader>

{#if loading}
  <p class="text-sm text-text-tertiary">{commonCopy.loading.default}…</p>
{:else}
  <section class="block">
    <header class="block-head">
      <h2 class="block-title">{teamCopy.list.members}</h2>
      <span class="block-count">{members.length}</span>
    </header>
    <BracketFrame>
      <div class="table-wrap">
        {#if members.length === 0}
          <p class="empty">{teamCopy.list.emptyMembers}</p>
        {:else}
          <table class="t">
            <thead>
              <tr>
                <th>{teamCopy.fields.name}</th>
                <th>{teamCopy.fields.email}</th>
                <th>{teamCopy.fields.role}</th>
                <th>{teamCopy.fields.status}</th>
                <th>{teamCopy.fields.lastActiveAt}</th>
                <th>{teamCopy.fields.addedAt}</th>
                <th class="t-actions" aria-label="actions"></th>
              </tr>
            </thead>
            <tbody>
              {#each members as m (m.id)}
                {@const s = memberStatus(m)}
                <tr class:self={m.email === currentEmail}>
                  <td>
                    <span class="name">{m.name}</span>
                    {#if m.email === currentEmail}<span class="self-tag">you</span>{/if}
                  </td>
                  <td><TechBadge value={m.email} /></td>
                  <td>
                    {#if canDo('team.role.change') && m.email !== currentEmail}
                      <select
                        class="role-select"
                        value={m.role}
                        on:change={(e) => changeRole(m, e)}
                        aria-label={`Change role for ${m.email}`}
                      >
                        <option value="viewer">{roleLabel('viewer')}</option>
                        <option value="operator">{roleLabel('operator')}</option>
                        <option value="admin">{roleLabel('admin')}</option>
                      </select>
                    {:else}
                      <span class="role-static">{roleLabel(m.role)}</span>
                    {/if}
                  </td>
                  <td>
                    <span class="status">
                      <StatusDot status={s.dot} label={s.text} />
                      <span class="status-text">{s.text}</span>
                    </span>
                  </td>
                  <td class="text-xs text-text-tertiary">
                    {m.lastActiveAt ? formatDate(m.lastActiveAt, 'relative') : '—'}
                  </td>
                  <td class="text-xs text-text-tertiary">
                    {formatDate(m.addedAt, 'relative')}
                  </td>
                  <td class="t-actions">
                    <div class="row-actions">
                      {#if canDo('team.member.suspend') && m.email !== currentEmail}
                        <Button
                          variant="secondary"
                          size="sm"
                          ariaLabel={m.status === 'active'
                            ? `Suspend ${m.email}`
                            : `Reactivate ${m.email}`}
                          on:click={() => toggleSuspend(m)}
                        >
                          {m.status === 'active'
                            ? teamCopy.suspend.suspendLabel
                            : teamCopy.suspend.reactivateLabel}
                        </Button>
                      {/if}
                      {#if canDo('team.member.remove') && m.email !== currentEmail}
                        <Button
                          variant="danger"
                          size="sm"
                          ariaLabel={`Remove ${m.email}`}
                          on:click={() => openRemove(m)}
                        >
                          {commonCopy.actions.delete}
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

  <section class="block">
    <header class="block-head">
      <h2 class="block-title">{teamCopy.list.invites}</h2>
      <span class="block-count">{pendingInvites.length}</span>
    </header>
    <BracketFrame>
      <div class="table-wrap">
        {#if pendingInvites.length === 0 && otherInvites.length === 0}
          <p class="empty">{teamCopy.list.emptyInvites}</p>
        {:else}
          <table class="t">
            <thead>
              <tr>
                <th>{teamCopy.fields.email}</th>
                <th>{teamCopy.fields.role}</th>
                <th>{teamCopy.fields.status}</th>
                <th>{teamCopy.fields.invitedBy}</th>
                <th>{teamCopy.fields.expiresAt}</th>
                <th class="t-actions" aria-label="actions"></th>
              </tr>
            </thead>
            <tbody>
              {#each pendingInvites as inv (inv.id)}
                <tr>
                  <td><TechBadge value={inv.email} /></td>
                  <td>{roleLabel(inv.role)}</td>
                  <td>
                    <span class="status">
                      <StatusDot status="warning" label={inv.status} />
                      <span class="status-text">{inv.status}</span>
                    </span>
                  </td>
                  <td class="text-xs text-text-tertiary">{inv.invitedBy}</td>
                  <td class="text-xs text-text-tertiary">
                    {formatDate(inv.expiresAt, 'relative')}
                  </td>
                  <td class="t-actions">
                    <Button
                      variant="secondary"
                      size="sm"
                      ariaLabel={`Revoke invite for ${inv.email}`}
                      on:click={() => revokeInvite(inv)}
                    >
                      Revoke
                    </Button>
                  </td>
                </tr>
              {/each}
              {#each otherInvites as inv (inv.id)}
                <tr class="muted">
                  <td><TechBadge value={inv.email} /></td>
                  <td class="text-text-tertiary">{roleLabel(inv.role)}</td>
                  <td>
                    <span class="status">
                      <StatusDot
                        status={inv.status === 'accepted' ? 'online' : 'offline'}
                        label={inv.status}
                      />
                      <span class="status-text">{inv.status}</span>
                    </span>
                  </td>
                  <td class="text-xs text-text-tertiary">{inv.invitedBy}</td>
                  <td class="text-xs text-text-tertiary">
                    {formatDate(inv.expiresAt, 'relative')}
                  </td>
                  <td class="t-actions"></td>
                </tr>
              {/each}
            </tbody>
          </table>
        {/if}
      </div>
    </BracketFrame>
  </section>
{/if}

<Modal
  bind:open={inviteOpen}
  title={teamCopy.invite.title}
  confirmText={teamCopy.invite.submit}
  hideConfirm={lastInviteToken !== ''}
  loading={inviteSubmitting}
  onConfirm={submitInvite}
>
  {#if lastInviteToken === ''}
    <div class="form">
      <Input
        label={teamCopy.invite.emailLabel}
        type="email"
        placeholder={teamCopy.invite.emailPlaceholder}
        bind:value={inviteEmail}
        error={inviteEmailError}
        required
        autocomplete="email"
      />
      <label class="role-pick">
        <span class="role-pick-label">{teamCopy.invite.roleLabel}</span>
        <select bind:value={inviteRole} class="role-select">
          <option value="viewer">{roleLabel('viewer')}</option>
          <option value="operator">{roleLabel('operator')}</option>
          <option value="admin">{roleLabel('admin')}</option>
        </select>
      </label>
      <p class="role-hint">{teamCopy.roles.descriptions[inviteRole]}</p>
    </div>
  {:else}
    <div class="form">
      <p class="text-sm text-text-secondary">{teamCopy.invite.tokenNotice}</p>
      <div class="token-row">
        <TechBadge value={lastInviteToken} truncate={48} />
        <Button
          variant="filled"
          size="sm"
          on:click={async () => {
            await navigator.clipboard.writeText(lastInviteToken);
            toasts.success(commonCopy.actions.copied);
          }}
        >
          {commonCopy.actions.copy}
        </Button>
      </div>
      <Button variant="secondary" on:click={() => (inviteOpen = false)}>
        {commonCopy.actions.close}
      </Button>
    </div>
  {/if}
</Modal>

<Modal
  bind:open={removeOpen}
  title={teamCopy.remove.title}
  variant="destructive"
  confirmText={teamCopy.remove.submit}
  verbatim={removeTarget?.email}
  loading={removeSubmitting}
  onConfirm={confirmRemove}
>
  <p>{teamCopy.remove.body}</p>
  {#if removeTarget}
    <p class="text-sm text-text-secondary" style="margin-top: 8px;">
      <strong>{removeTarget.name}</strong> · <TechBadge value={removeTarget.email} /> ·
      {roleLabel(removeTarget.role)}
    </p>
    <p class="text-xs text-text-tertiary" style="margin-top: 12px;">
      {teamCopy.remove.confirmHint}
    </p>
  {/if}
</Modal>

<style>
  .block {
    margin-top: 24px;
  }
  .block-head {
    display: flex;
    align-items: baseline;
    gap: 8px;
    margin-bottom: 8px;
  }
  .block-title {
    font-size: var(--text-md);
    font-weight: 500;
    margin: 0;
  }
  .block-count {
    font-size: var(--text-xs);
    color: var(--text-tertiary);
    font-family: var(--font-mono);
  }
  .table-wrap {
    overflow-x: auto;
  }
  .empty {
    padding: 12px;
    color: var(--text-tertiary);
    font-size: var(--text-sm);
    text-align: center;
  }
  .t {
    width: 100%;
    border-collapse: collapse;
    font-size: var(--text-sm);
  }
  .t thead th {
    text-align: left;
    font-weight: 500;
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.08em;
    color: var(--text-tertiary);
    padding: 6px 12px 8px;
    border-bottom: 1px solid var(--border-subtle);
  }
  .t tbody td {
    padding: 10px 12px;
    border-bottom: 1px solid var(--border-subtle);
    vertical-align: middle;
  }
  .t tbody tr:last-child td {
    border-bottom: 0;
  }
  .t tbody tr.muted td {
    opacity: 0.55;
  }
  .t tbody tr.self {
    background: rgba(255, 85, 68, 0.025);
  }
  .t-actions {
    text-align: right;
    width: 1px;
    white-space: nowrap;
  }
  .row-actions {
    display: inline-flex;
    gap: 6px;
    justify-content: flex-end;
  }
  .name {
    font-weight: 500;
  }
  .self-tag {
    display: inline-block;
    margin-left: 6px;
    font-size: 9px;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    padding: 1px 6px;
    border-radius: var(--radius-sm);
    color: var(--accent);
    border: 1px solid rgba(255, 85, 68, 0.4);
    background: rgba(255, 85, 68, 0.08);
    font-weight: 600;
  }
  .role-select {
    background: var(--bg-surface);
    border: 1px solid var(--border-default);
    color: var(--text-primary);
    padding: 4px 8px;
    font-family: var(--font-mono);
    font-size: var(--text-xs);
    border-radius: var(--radius-default);
    cursor: pointer;
  }
  .role-select:hover {
    border-color: var(--border-strong);
  }
  .role-static {
    color: var(--text-secondary);
  }
  .status {
    display: inline-flex;
    align-items: center;
    gap: 6px;
  }
  .status-text {
    font-size: var(--text-xs);
    color: var(--text-secondary);
  }
  .form {
    display: flex;
    flex-direction: column;
    gap: 12px;
  }
  .role-pick {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .role-pick-label {
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.08em;
    color: var(--text-tertiary);
  }
  .role-hint {
    font-size: var(--text-xs);
    color: var(--text-tertiary);
    margin: 0;
  }
  .token-row {
    display: flex;
    gap: 8px;
    align-items: center;
    flex-wrap: wrap;
  }
</style>
