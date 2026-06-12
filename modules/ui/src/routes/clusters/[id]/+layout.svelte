<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { page } from '$app/stores';
  import { goto } from '$app/navigation';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import Button from '$lib/components/Button.svelte';
  import Modal from '$lib/components/Modal.svelte';
  import { apiClient } from '$lib/api';
  import { clustersStore, ensureClustersLoaded } from '$lib/stores/clusters';
  import { events } from '$lib/stores/events';
  import { onMount, onDestroy } from 'svelte';
  import { canDo } from '$lib/auth/rbac';
  import { clustersCopy } from '$lib/copy/clusters';
  import { toasts } from '$lib/stores/toasts';
  import { session } from '$lib/auth/session';
  import { formatDate, formatDuration, formatBytes } from '$lib/format';
  import type { BackupRun, Cluster } from '$lib/domain';

  type ManualBackupType = 'full' | 'delta';

  let cluster: Cluster | null = null;
  let approveOpen = false;
  let cancelling = false;
  let approving = false;
  let triggeringBackup = false;
  let triggerBackupOpen = false;
  let selectedBackupType: ManualBackupType = 'full';

  $: id = $page.params.id ?? '';

  // Make sure the real cluster list has been loaded once on mount; the
  // store handles SSE-driven refreshes after that.
  onMount(ensureClustersLoaded);

  // Cluster object pulled from the real backend store. The mock fixtures
  // store doesn't carry HTTP-mode data, so reading $fixtures.clusters used
  // to leave `cluster` null and hide the entire per-cluster header.
  $: cluster = $clustersStore.find((c) => c.id === id) ?? null;

  function openTriggerBackup() {
    selectedBackupType = 'full';
    triggerBackupOpen = true;
  }

  async function confirmTriggerBackup() {
    if (!cluster) return;
    triggeringBackup = true;
    try {
      const b = await apiClient.backups.trigger(cluster.id, selectedBackupType);
      toasts.info(`Backup ${b.id} started`, {
        action: { label: 'view', onClick: () => goto(`/clusters/${id}/restore-points`) },
      });
      triggerBackupOpen = false;
    } catch (e) {
      toasts.error(`Backup trigger failed: ${(e as Error).message ?? e}`);
    } finally {
      triggeringBackup = false;
    }
  }

  // Estimate is the median of the last 10 successful runs of that type for this
  // cluster. If there's no history, fall back to a size-based heuristic.
  // Returned values feed the picker cards inside the trigger modal.
  function estimateBackup(
    type: ManualBackupType,
    bs: BackupRun[],
    c: Cluster,
  ): { seconds: number; sizeBytes: number; samples: number; lastAt: string | null } {
    const matching = bs
      .filter(
        (b) =>
          b.clusterId === c.id &&
          b.type === type &&
          b.status === 'success' &&
          b.durationSeconds !== null,
      )
      .sort((a, b) => b.startedAt.localeCompare(a.startedAt))
      .slice(0, 10);
    if (matching.length === 0) {
      // Heuristics: full ≈ 100 MB/s, delta ≈ 10% of full (typical change ratio).
      const fallback =
        type === 'full'
          ? Math.max(60, Math.round(c.sizeBytes / (100 * 1_000_000)))
          : Math.max(20, Math.round(c.sizeBytes / (1000 * 1_000_000)));
      return {
        seconds: fallback,
        sizeBytes: type === 'full' ? c.sizeBytes : Math.round(c.sizeBytes * 0.1),
        samples: 0,
        lastAt: null,
      };
    }
    const durations = matching.map((b) => b.durationSeconds as number).sort((a, b) => a - b);
    const median = durations[Math.floor(durations.length / 2)] ?? durations[0] ?? 60;
    const avgSize = matching.reduce((sum, b) => sum + b.sizeBytes, 0) / matching.length;
    return {
      seconds: median,
      sizeBytes: Math.round(avgSize),
      samples: matching.length,
      lastAt: matching[0]?.startedAt ?? null,
    };
  }

  // Real backup history for the estimator. The mock fixtures store is empty
  // in HTTP mode, so the cards used to fall back to the size-based heuristic
  // even when real backups had run.
  let clusterBackups: BackupRun[] = [];
  let lastFetchedFor = '';
  async function loadBackupHistory(cid: string) {
    if (!cid || lastFetchedFor === cid) return;
    lastFetchedFor = cid;
    try {
      clusterBackups = await apiClient.backups.list(cid);
    } catch {
      clusterBackups = [];
    }
  }
  // Re-fetch when cluster id changes, or when we hear about a new backup.
  $: if (cluster) void loadBackupHistory(cluster.id);
  // Refresh on SSE: backup.completed | backup.failed mean the history shifts.
  const offBackupCompleted = events.on('backup.completed', () => {
    lastFetchedFor = '';
    if (cluster) void loadBackupHistory(cluster.id);
  });
  const offBackupFailed = events.on('backup.failed', () => {
    lastFetchedFor = '';
    if (cluster) void loadBackupHistory(cluster.id);
  });
  onDestroy(() => {
    offBackupCompleted();
    offBackupFailed();
  });
  $: estimateFull = cluster ? estimateBackup('full', clusterBackups, cluster) : null;
  $: estimateDelta = cluster ? estimateBackup('delta', clusterBackups, cluster) : null;

  type EstimateRow = ReturnType<typeof estimateBackup>;
  interface BackupTypeOption {
    type: ManualBackupType;
    est: EstimateRow | null;
    title: string;
    desc: string;
  }
  $: backupTypeOptions = [
    {
      type: 'full',
      est: estimateFull,
      title: 'Full backup',
      desc: 'Complete base + WAL — required as a fresh restore anchor.',
    },
    {
      type: 'delta',
      est: estimateDelta,
      title: 'Delta backup',
      desc: 'Changes since the last full — fast, requires a recent full to restore.',
    },
  ] satisfies BackupTypeOption[];

  $: currentEmail = $session?.email ?? '';
  $: pending = cluster?.pendingDeletion ?? null;
  $: isRequester = pending !== null && pending.requestedBy === currentEmail;
  $: canApproveDelete = canDo('cluster.delete') && pending !== null && !isRequester;

  async function approveDeleteRequest() {
    if (!cluster || !currentEmail) return;
    approving = true;
    try {
      const r = await apiClient.clusters.approveDelete(cluster.id, { actor: currentEmail });
      if (r.ok) {
        toasts.success(`Cluster ${cluster.name} deleted`);
        approveOpen = false;
        goto('/clusters');
      } else {
        toasts.error(r.reason ?? clustersCopy.detail.deleteBlocked);
      }
    } finally {
      approving = false;
    }
  }

  async function cancelDeleteRequest() {
    if (!cluster) return;
    cancelling = true;
    try {
      const r = await apiClient.clusters.cancelDelete(cluster.id);
      if (r.ok) {
        toasts.info(`Deletion request for ${cluster.name} cancelled`);
      } else {
        toasts.error(r.reason ?? 'Cancel failed');
      }
    } finally {
      cancelling = false;
    }
  }
</script>

<header class="head">
  {#if cluster}
    <div class="title-row">
      <h1 class="title heading text-accent">{cluster.name}</h1>
      <StatusDot
        status={cluster.health === 'healthy'
          ? 'online'
          : cluster.health === 'warning'
            ? 'warning'
            : cluster.health === 'critical'
              ? 'error'
              : 'offline'}
        label={cluster.health}
        tooltip={cluster.health === 'healthy'
          ? 'Healthy — every enrolled agent is online and heartbeating.'
          : cluster.health === 'warning'
            ? 'Warning — at least one agent is degraded (missed recent heartbeats but cert still valid).'
            : cluster.health === 'critical'
              ? 'Critical — at least one agent is offline.'
              : 'Unknown — no agents enrolled yet.'}
      />
    </div>
    <p class="text-sm text-text-secondary">{cluster.description}</p>

    <div class="actions">
      {#if canDo('backup.trigger')}
        <Button
          variant="filled"
          iconLeft="archive"
          loading={triggeringBackup}
          on:click={openTriggerBackup}>{clustersCopy.detail.triggerBackup}</Button
        >
      {/if}
      {#if canDo('restore-point.create')}
        <Button
          variant="filled"
          iconLeft="bookmark"
          on:click={() => goto(`/clusters/${id}/restore-points/new`)}
          >{clustersCopy.detail.createRestorePoint}</Button
        >
      {/if}
      {#if canDo('restore.sandbox')}
        <span title="Open the restore wizard (Sandbox / Recover data / Restore cluster)">
          <Button
            variant="filled"
            iconLeft="rotate-ccw"
            on:click={() => goto(`/clusters/${id}/restore/new`)}
            >{clustersCopy.detail.restoreCluster}</Button
          >
        </span>
      {/if}
    </div>

    {#if pending}
      <aside class="pending-banner" role="status" aria-live="polite">
        <div class="pending-body">
          <span class="pending-title">⚠ {clustersCopy.detail.pendingDeletionTitle}</span>
          <span class="pending-meta">
            requested by <strong>{pending.requestedBy}</strong>
            · {formatDate(pending.requestedAt, 'relative')}
          </span>
          {#if pending.reason}
            <span class="pending-reason">reason: {pending.reason}</span>
          {/if}
        </div>
        <div class="pending-actions">
          {#if canApproveDelete}
            <Button variant="dangerSolid" iconLeft="trash" on:click={() => (approveOpen = true)}
              >{clustersCopy.detail.approveDelete}</Button
            >
          {:else if isRequester && canDo('cluster.delete')}
            <span class="self-block" title="Approval requires a different user">
              awaiting another admin
            </span>
          {/if}
          {#if canDo('cluster.delete')}
            <Button variant="secondary" loading={cancelling} on:click={cancelDeleteRequest}
              >{clustersCopy.detail.cancelDeleteRequest}</Button
            >
          {/if}
        </div>
      </aside>
    {/if}
  {/if}
</header>

<slot />

<Modal
  bind:open={triggerBackupOpen}
  title={`Trigger backup · ${cluster?.name ?? ''}`}
  loading={triggeringBackup}
  confirmText="Start backup"
  onConfirm={confirmTriggerBackup}
>
  <p class="trigger-intro">
    Choose the backup type to run on <code class="cluster-tag">{cluster?.name ?? ''}</code>. The
    estimate below is the median of the last successful runs.
  </p>
  <div class="type-picker" role="radiogroup" aria-label="Backup type">
    {#each backupTypeOptions as opt (opt.type)}
      <button
        type="button"
        role="radio"
        class="type-card"
        class:selected={selectedBackupType === opt.type}
        aria-checked={selectedBackupType === opt.type}
        on:click={() => (selectedBackupType = opt.type)}
      >
        <header class="type-head">
          <span class="type-mark" aria-hidden="true">
            {selectedBackupType === opt.type ? '●' : '○'}
          </span>
          <span class="type-title">{opt.title}</span>
          {#if opt.est && opt.est.samples === 0}
            <span class="type-badge">estimated</span>
          {:else if opt.est}
            <span class="type-badge">median of {opt.est.samples}</span>
          {/if}
        </header>
        <p class="type-desc">{opt.desc}</p>
        {#if opt.est}
          <dl class="type-stats">
            <dt>est. duration</dt>
            <dd>~{formatDuration(opt.est.seconds)}</dd>
            <dt>est. size</dt>
            <dd>~{formatBytes(opt.est.sizeBytes)}</dd>
            <dt>last run</dt>
            <dd>
              {opt.est.lastAt ? formatDate(opt.est.lastAt, 'relative') : 'never'}
            </dd>
          </dl>
        {/if}
      </button>
    {/each}
  </div>
  <p class="trigger-note">
    Running a backup adds load to the cluster. Verifications run automatically based on the
    configured schedule once the backup succeeds.
  </p>
</Modal>

<Modal
  bind:open={approveOpen}
  title={`Approve deletion of ${cluster?.name ?? ''}`}
  variant="destructive"
  verbatim={cluster?.name ?? ''}
  confirmText={clustersCopy.detail.approveDelete}
  loading={approving}
  onConfirm={approveDeleteRequest}
>
  <p>
    Approving this request will permanently delete the cluster's metadata. Backups in storage are
    not removed. Originally requested by <strong>{pending?.requestedBy ?? ''}</strong>.
  </p>
  {#if pending?.reason}
    <p class="reason-echo">Reason: {pending.reason}</p>
  {/if}
</Modal>

<style>
  .head {
    margin-bottom: 16px;
  }
  .title-row {
    display: flex;
    align-items: center;
    gap: 12px;
  }
  .title {
    margin: 0;
    font-size: var(--text-2xl);
    font-weight: 500;
  }
  .actions {
    display: flex;
    gap: 8px;
    flex-wrap: wrap;
    margin-top: 12px;
  }
  .pending-banner {
    margin-top: 12px;
    padding: 10px 14px;
    background: rgba(255, 85, 68, 0.06);
    border: 1px solid rgba(255, 85, 68, 0.4);
    border-radius: var(--radius-default);
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 16px;
    flex-wrap: wrap;
  }
  .pending-body {
    display: flex;
    flex-direction: column;
    gap: 2px;
    font-size: var(--text-sm);
    min-width: 0;
  }
  .pending-title {
    color: var(--accent);
    font-weight: 500;
    letter-spacing: 0.02em;
  }
  .pending-meta {
    color: var(--text-secondary);
    font-size: var(--text-xs);
  }
  .pending-reason {
    color: var(--text-tertiary);
    font-size: var(--text-xs);
    font-style: italic;
  }
  .pending-actions {
    display: flex;
    gap: 8px;
    align-items: center;
    flex-wrap: wrap;
  }
  .self-block {
    font-size: 11px;
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.06em;
    padding: 4px 8px;
    border: 1px dashed var(--border-default);
    border-radius: var(--radius-sm);
  }
  .reason-echo {
    margin-top: 8px;
    font-size: var(--text-xs);
    color: var(--text-tertiary);
    font-style: italic;
  }
  .trigger-intro {
    margin: 0 0 16px;
    color: var(--text-secondary);
    font-size: var(--text-sm);
  }
  .cluster-tag {
    background: var(--bg-base);
    border: 1px solid var(--border-subtle);
    padding: 1px 6px;
    border-radius: var(--radius-sm);
    color: var(--accent);
    font-family: var(--font-mono);
    font-size: var(--text-xs);
  }
  .type-picker {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 12px;
  }
  .type-card {
    display: flex;
    flex-direction: column;
    gap: 8px;
    text-align: left;
    background: var(--bg-base);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-default);
    padding: 14px;
    cursor: pointer;
    color: inherit;
    font-family: inherit;
    transition:
      border-color 120ms ease,
      background 120ms ease;
  }
  .type-card:hover {
    border-color: var(--border-strong);
  }
  .type-card.selected {
    border-color: var(--accent);
    background: rgba(255, 85, 68, 0.05);
    box-shadow: inset 0 0 0 1px var(--accent);
  }
  .type-card:focus-visible {
    outline: 2px solid var(--accent);
    outline-offset: 2px;
  }
  .type-head {
    display: flex;
    align-items: center;
    gap: 8px;
  }
  .type-mark {
    color: var(--accent);
    font-size: 14px;
    line-height: 1;
    width: 14px;
    text-align: center;
    flex-shrink: 0;
  }
  .type-card:not(.selected) .type-mark {
    color: var(--text-tertiary);
  }
  .type-title {
    flex: 1;
    font-weight: 500;
    font-size: var(--text-sm);
    color: var(--text-primary);
  }
  .type-badge {
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.06em;
    color: var(--text-tertiary);
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-sm);
    padding: 1px 6px;
  }
  .type-desc {
    margin: 0;
    color: var(--text-secondary);
    font-size: var(--text-xs);
    line-height: 1.5;
  }
  .type-stats {
    display: grid;
    grid-template-columns: max-content 1fr;
    gap: 2px 12px;
    margin: 4px 0 0;
    padding-top: 8px;
    border-top: 1px solid var(--border-subtle);
    font-size: var(--text-xs);
  }
  .type-stats dt {
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
    font-size: 10px;
  }
  .type-stats dd {
    margin: 0;
    color: var(--text-primary);
    font-family: var(--font-mono);
  }
  .trigger-note {
    margin: 16px 0 0;
    padding: 8px 12px;
    background: var(--bg-base);
    border-left: 2px solid var(--text-tertiary);
    font-size: var(--text-xs);
    color: var(--text-tertiary);
    line-height: 1.5;
  }
</style>
