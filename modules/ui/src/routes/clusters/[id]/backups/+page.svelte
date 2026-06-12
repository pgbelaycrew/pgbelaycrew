<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { page } from '$app/stores';
  import { onMount } from 'svelte';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import Button from '$lib/components/Button.svelte';
  import Modal from '$lib/components/Modal.svelte';
  import ProgressBar from '$lib/components/ProgressBar.svelte';
  import { apiClient } from '$lib/api';
  import { canDo } from '$lib/auth/rbac';
  import { backupsCopy } from '$lib/copy/backups';
  import { commonCopy } from '$lib/copy/common';
  import { toasts } from '$lib/stores/toasts';
  import { formatDate, formatDuration, formatBytes } from '$lib/format';
  import { events } from '$lib/stores/events';
  import type { BackupRun } from '$lib/domain';

  $: id = $page.params.id ?? '';
  let backups: BackupRun[] = [];
  let triggerOpen = false;
  let triggerType: 'full' | 'delta' = 'full';
  let triggering = false;
  let progressById: Record<string, number> = {};

  async function load() {
    backups = await apiClient.backups.list(id);
  }
  // [M2] Mount load is handled by `$: if (id) load()`; onMount only wires
  // SSE subscriptions to avoid a double-fetch on entry.
  onMount(() => {
    const offProgress = events.on('backup.progress', (data) => {
      const bid = data.backupId as string;
      const p = data.percent as number;
      progressById = { ...progressById, [bid]: p };
    });
    const settle = (data: Record<string, unknown>) => {
      const bid = data.backupId as string;
      const { [bid]: _drop, ...rest } = progressById;
      progressById = rest;
      load();
    };
    const offCompleted = events.on('backup.completed', (data) => {
      settle(data);
      toasts.success(`Backup ${data.backupId} completed`);
    });
    const offFailed = events.on('backup.failed', settle);
    return () => {
      offProgress();
      offCompleted();
      offFailed();
    };
  });
  $: if (id) load();

  async function trigger() {
    triggering = true;
    try {
      const b = await apiClient.backups.trigger(id, triggerType);
      toasts.info(`Backup ${b.id} started`);
      await load();
    } catch (e) {
      toasts.error(`Trigger failed: ${(e as Error).message ?? e}`);
    } finally {
      triggering = false;
      triggerOpen = false;
    }
  }

  function statusFor(b: BackupRun) {
    if (b.status === 'success') return 'online';
    if (b.status === 'failed') return 'error';
    if (b.status === 'running') return 'running';
    return 'warning';
  }
</script>

<section class="backups">
  <header class="head">
    <p class="text-sm text-text-secondary">{backups.length} backups</p>
    {#if canDo('backup.trigger')}
      <Button variant="primary" iconLeft="plus" on:click={() => (triggerOpen = true)}
        >{backupsCopy.list.triggerBackup}</Button
      >
    {/if}
  </header>

  <BracketFrame>
    <table class="t">
      <thead>
        <tr>
          <th>{backupsCopy.fields.type}</th>
          <th>{backupsCopy.fields.status}</th>
          <th>{backupsCopy.fields.startedAt}</th>
          <th>{backupsCopy.fields.duration}</th>
          <th>{backupsCopy.fields.size}</th>
          <th>{backupsCopy.fields.lsnStart}</th>
          <th>{backupsCopy.fields.walgName}</th>
        </tr>
      </thead>
      <tbody>
        {#each backups.slice(0, 100) as b (b.id)}
          <tr>
            <td><TechBadge value={b.type} /></td>
            <td><StatusDot status={statusFor(b)} label={b.status} /></td>
            <td class="text-text-secondary">{formatDate(b.startedAt, 'datetime')}</td>
            <td>{b.durationSeconds !== null ? formatDuration(b.durationSeconds) : '—'}</td>
            <td>{formatBytes(b.sizeBytes)}</td>
            <td><TechBadge value={b.lsnStart} /></td>
            <td class="walg"><TechBadge value={b.walgBackupName} truncate={28} /></td>
          </tr>
          {#if b.status === 'running'}
            <!-- [M5] Progress lives in its own row spanning all columns so the
                 data row keeps exactly 7 cells (a colspan cell appended to the
                 data <tr> produced a malformed table layout). -->
            <tr class="progress-row">
              <td colspan="7">
                <ProgressBar
                  value={progressById[b.id] ?? 0}
                  ariaLabel={`Backup ${b.id} progress`}
                  showLabel
                />
              </td>
            </tr>
          {/if}
          {#if b.status === 'failed' && b.errorMessage}
            <tr class="error-row">
              <td colspan="7">{b.errorMessage}</td>
            </tr>
          {/if}
        {/each}
      </tbody>
    </table>
  </BracketFrame>
</section>

<Modal
  bind:open={triggerOpen}
  title={backupsCopy.list.triggerBackup}
  loading={triggering}
  onConfirm={trigger}
  confirmText={commonCopy.actions.confirm}
>
  <p class="text-text-secondary">{backupsCopy.list.chooseType}</p>
  <div class="trigger-types">
    <label><input type="radio" bind:group={triggerType} value="full" />Full</label>
    <label><input type="radio" bind:group={triggerType} value="delta" />Delta</label>
  </div>
</Modal>

<style>
  .backups {
    padding-top: 16px;
    display: flex;
    flex-direction: column;
    gap: 12px;
  }
  .head {
    display: flex;
    align-items: center;
    justify-content: space-between;
  }
  .t {
    width: 100%;
    border-collapse: collapse;
    font-size: var(--text-sm);
  }
  th {
    text-align: left;
    padding: 8px 12px;
    font-weight: 500;
    font-size: var(--text-xs);
    text-transform: uppercase;
    letter-spacing: 0.05em;
    color: var(--text-secondary);
    border-bottom: 1px solid var(--border-subtle);
  }
  td {
    padding: 8px 12px;
    border-bottom: 1px solid var(--border-subtle);
    vertical-align: middle;
  }
  .error-row td {
    font-size: var(--text-xs);
    font-family: var(--font-mono, monospace);
    color: var(--status-error, #e5484d);
    white-space: pre-wrap;
    word-break: break-word;
  }
  .trigger-types {
    display: flex;
    gap: 12px;
  }
  .trigger-types label {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-size: var(--text-sm);
  }
</style>
