<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { page } from '$app/stores';
  import { goto } from '$app/navigation';
  import { onMount } from 'svelte';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import Input from '$lib/components/Input.svelte';
  import Button from '$lib/components/Button.svelte';
  import { apiClient } from '$lib/api';
  import { canDo } from '$lib/auth/rbac';
  import { restorePointsCopy } from '$lib/copy/restore-points';
  import { commonCopy } from '$lib/copy/common';
  import { toasts } from '$lib/stores/toasts';
  import { formatBytes, formatDuration } from '$lib/format';
  import type { BackupRun, Cluster, RestorePointMode } from '$lib/domain';

  $: id = $page.params.id ?? '';
  let mode: RestorePointMode = 'safe';
  let displayName = '';
  let name = '';
  let description = '';
  let tags = '';
  let externalRef = '';
  let ttlDays = 7;
  let saving = false;
  const modeOptions: RestorePointMode[] = ['light', 'enough', 'safe', 'paranoid'];

  // Live signals used to estimate per-mode impact:
  //   • cluster.sizeBytes  →  expected basebackup size
  //   • last full backup's duration  →  expected `safe` runtime
  //   • WAL archive health  →  whether `light` will fall back to delta
  let cluster: Cluster | null = null;
  let lastFullBackup: BackupRun | null = null;
  // archiveMode is the literal pg_settings value — drives whether Light
  // writes a markup or falls back to a delta backup.
  let archiveMode: string = '';

  onMount(async () => {
    if (!canDo('restore-point.create')) {
      toasts.error(commonCopy.errors.rbacBlocked);
      goto(`/clusters/${id}/restore-points`);
      return;
    }
    const [c, backups, wal] = await Promise.all([
      apiClient.clusters.get(id).catch(() => null),
      apiClient.backups.list(id).catch(() => [] as BackupRun[]),
      apiClient.backups.walStatus(id).catch(() => null),
    ]);
    cluster = c;
    lastFullBackup =
      backups
        .filter((b) => b.type === 'full' && b.status === 'success')
        .sort((a, b) => (b.completedAt ?? '').localeCompare(a.completedAt ?? ''))[0] ?? null;
    archiveMode = wal?.archiveMode ?? '';
  });

  // archiveMode is what the worker actually keys off — "on"/"always"
  // means Light writes a markup; anything else triggers the delta
  // fallback. The UI mirrors that decision so the operator sees the
  // real outcome before clicking Create.
  $: archiveOn = archiveMode === 'on' || archiveMode === 'always';

  // Estimate model — kept simple so a fresh cluster (no prior full backup)
  // still gets a defensible number. Order of preference for "expected
  // basebackup size": last successful full backup's size_bytes (most
  // accurate post-compression), then cluster.sizeBytes (raw on-disk),
  // then a 100 MB floor so an unprovisioned cluster doesn't read as 0.
  $: clusterBytes =
    lastFullBackup?.sizeBytes && lastFullBackup.sizeBytes > 0
      ? lastFullBackup.sizeBytes
      : (cluster?.sizeBytes ?? 0) || 100 * 1024 * 1024;
  $: lastFullSeconds = lastFullBackup?.durationSeconds ?? 0;
  $: estimate = (() => {
    const base = lastFullSeconds || Math.max(60, Math.round(clusterBytes / (50 * 1024 * 1024))); // ~50MB/s baseline
    if (mode === 'light') {
      // Light's actual behaviour depends on the cluster's archive_mode:
      //   on / always → markup only (fast, near-zero footprint)
      //   off         → worker falls back to a delta backup so the
      //                 point still has a recoverable anchor.
      if (!archiveOn) {
        return {
          seconds: Math.max(10, Math.round(base * 0.1)),
          sizeBytes: Math.round(clusterBytes * 0.05),
          load: 'low',
          note: `archive_mode=${archiveMode || 'unknown'} — will run a delta backup instead of a markup`,
          warn: true,
        };
      }
      return {
        seconds: 5,
        sizeBytes: 0,
        load: 'negligible',
        note: 'archive_mode=' + archiveMode + ' — markup only, recovery via WAL replay',
        warn: false,
      };
    }
    if (mode === 'enough') {
      // A delta is roughly 5–10% of the parent full's size and runs in
      // ~1/3 of the time, give or take. Numbers stay defensible even
      // when there's no prior full to read from.
      return {
        seconds: Math.max(15, Math.round(base * 0.3)),
        sizeBytes: Math.round(clusterBytes * 0.07),
        load: 'low',
        note: 'Triggers a delta backup, then writes the marker',
        warn: false,
      };
    }
    if (mode === 'safe') {
      return {
        seconds: base,
        sizeBytes: clusterBytes,
        load: 'medium',
        note: 'Triggers a full backup before writing the marker',
        warn: false,
      };
    }
    // paranoid
    return {
      seconds: base + Math.max(60, Math.round(base * 0.4)), // sandbox provisioning + verify
      sizeBytes: clusterBytes,
      load: 'high',
      note: 'Full backup + L2 verification (sandbox restore)',
      warn: false,
    };
  })();

  $: if (mode === 'paranoid' && !canDo('restore-point.create.paranoid')) {
    mode = 'safe';
    toasts.warning('Paranoid mode requires admin role');
  }

  $: nameSlug =
    name ||
    displayName
      .toLowerCase()
      .replace(/\s+/g, '-')
      .replace(/[^a-z0-9-]/g, '');

  async function submit() {
    if (!nameSlug) {
      toasts.error('Name is required');
      return;
    }
    saving = true;
    const rp = await apiClient.restorePoints.create({
      clusterId: id,
      name: nameSlug,
      displayName: displayName || nameSlug,
      description,
      mode,
      tags: tags
        .split(',')
        .map((t) => t.trim())
        .filter(Boolean),
      ttlDays,
      ...(externalRef ? { externalRef } : {}),
    });
    saving = false;
    toasts.success(`Restore point ${rp.displayName} created`);
    goto(`/clusters/${id}/restore-points/${rp.id}`);
  }
</script>

<section class="new-rp" style="padding-top: 16px;">
  <h2 class="heading text-xl">{restorePointsCopy.list.createCta}</h2>

  <BracketFrame padding="lg">
    <div class="form">
      <fieldset class="modes">
        <legend class="tracking-label text-xs text-text-secondary">Mode</legend>
        <!--
          Cards are intentionally compact: name + tag only. The full
          description is rendered once below the row, full-width, so it
          stays readable instead of wrapping inside a narrow column.
        -->
        <div class="mode-grid">
          {#each modeOptions as v (v)}
            <label class="mode-card" class:active={mode === v}>
              <input type="radio" bind:group={mode} value={v} name="mode" />
              <span class="mode-name text-accent">{restorePointsCopy.modes[v].name}</span>
              <span class="mode-tag">
                {#if v === 'light'}
                  {archiveOn ? 'marker only' : 'delta (archive_mode off)'}
                {:else}
                  {restorePointsCopy.modes[v].tag}
                {/if}
              </span>
            </label>
          {/each}
        </div>

        <!--
          Stable height: every mode's description is rendered into the
          same grid cell. Only the active one is visible (`aria-hidden`
          + `visibility: hidden` for the rest), but the cell's height
          tracks the *tallest* sibling so switching modes never shifts
          the rest of the form. No JS measurement / ResizeObserver
          needed — pure CSS grid.
        -->
        <div class="mode-details" aria-live="polite">
          <p class="mode-desc text-sm text-text-secondary" class:visible={mode === 'light'}>
            {#if archiveOn}
              This cluster has <code>archive_mode = {archiveMode}</code>, so Light writes only a
              <code>pg_create_restore_point()</code> marker. Recovery replays WAL to that LSN — fast and
              cheap.
            {:else if archiveMode}
              This cluster has <code>archive_mode = {archiveMode}</code>: WAL is not being shipped,
              so a marker alone is not recoverable. Light will run a
              <strong>delta backup</strong> instead so the point still has an anchor.
            {:else}
              Light writes a <code>pg_create_restore_point()</code> marker when
              <code>archive_mode</code> is on; otherwise it falls back to a delta backup.
            {/if}
          </p>
          <p class="mode-desc text-sm text-text-secondary" class:visible={mode === 'enough'}>
            {restorePointsCopy.modes.enough.desc}
          </p>
          <p class="mode-desc text-sm text-text-secondary" class:visible={mode === 'safe'}>
            {restorePointsCopy.modes.safe.desc}
          </p>
          <p class="mode-desc text-sm text-text-secondary" class:visible={mode === 'paranoid'}>
            {restorePointsCopy.modes.paranoid.desc}
          </p>
        </div>
      </fieldset>

      <Input label={restorePointsCopy.fields.displayName} bind:value={displayName} />
      <Input
        label={restorePointsCopy.fields.name}
        bind:value={name}
        placeholder="auto from display"
      />
      <Input label={restorePointsCopy.fields.description} bind:value={description} />
      <Input label={restorePointsCopy.fields.tags} bind:value={tags} helpText="Comma-separated" />
      <Input
        label={restorePointsCopy.fields.externalRef}
        bind:value={externalRef}
        placeholder="JIRA-1234"
      />
      <Input label={restorePointsCopy.fields.ttl} type="number" bind:value={ttlDays} />

      <div class="estimate" class:estimate-warn={estimate.warn}>
        <span class="estimate-row">
          <span class="estimate-key">Estimated time</span>
          <span class="estimate-val">~{formatDuration(estimate.seconds)}</span>
        </span>
        <span class="estimate-row">
          <span class="estimate-key">Estimated size</span>
          <span class="estimate-val">
            {estimate.sizeBytes > 0 ? formatBytes(estimate.sizeBytes) : 'marker only'}
          </span>
        </span>
        <span class="estimate-row">
          <span class="estimate-key">Cluster load</span>
          <span class="estimate-val">{estimate.load}</span>
        </span>
        <span class="estimate-row">
          <span class="estimate-key">Notes</span>
          <span class="estimate-val">{estimate.note}</span>
        </span>
      </div>

      <div class="actions">
        <Button variant="secondary" on:click={() => history.back()}
          >{commonCopy.actions.cancel}</Button
        >
        <Button variant="primary" loading={saving} on:click={submit}
          >{restorePointsCopy.list.createCta}</Button
        >
      </div>
    </div>
  </BracketFrame>
</section>

<style>
  .new-rp {
    display: flex;
    flex-direction: column;
    gap: 12px;
    max-width: 720px;
  }
  .form {
    display: flex;
    flex-direction: column;
    gap: 16px;
  }
  .modes {
    border: 0;
    padding: 0;
  }
  .mode-grid {
    display: grid;
    grid-template-columns: repeat(4, 1fr);
    gap: 8px;
    margin-top: 8px;
  }
  @media (max-width: 720px) {
    .mode-grid {
      grid-template-columns: repeat(2, 1fr);
    }
  }
  .mode-card {
    border: 1px solid var(--border-default);
    border-radius: var(--radius-default);
    padding: 10px 12px;
    cursor: pointer;
    background: var(--bg-surface);
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    justify-content: center;
    gap: 4px;
    /* Uniform height across cards — descriptions live in mode-details
       below so the cards don't stretch with longer copy. */
    min-height: 64px;
  }
  .mode-card.active {
    border-color: var(--accent);
    background: rgba(255, 85, 68, 0.04);
  }
  .mode-card input {
    display: none;
  }
  .mode-name {
    font-size: var(--text-sm);
    font-weight: 500;
  }
  .mode-tag {
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    color: var(--text-tertiary);
    font-family: var(--font-mono);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
    max-width: 100%;
  }
  .mode-details {
    margin-top: 12px;
    padding: 12px 14px;
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-default);
    background: var(--bg-surface);
    /* Single grid cell shared by every mode's description so the cell's
       height = tallest sibling. Switching the active mode no longer
       shifts the rest of the form. */
    display: grid;
    grid-template-areas: 'stack';
  }
  .mode-desc {
    grid-area: stack;
    margin: 0;
    line-height: 1.55;
    visibility: hidden;
  }
  .mode-desc.visible {
    visibility: visible;
  }
  .mode-details code {
    font-family: var(--font-mono);
    color: var(--text-primary);
    background: var(--bg-base);
    padding: 1px 4px;
    border-radius: 2px;
  }
  .estimate {
    display: grid;
    grid-template-columns: max-content 1fr;
    gap: 4px 12px;
    padding: 10px 12px;
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-default);
    background: var(--bg-surface);
    font-size: var(--text-sm);
  }
  .estimate.estimate-warn {
    border-color: var(--warning);
    background: rgba(255, 170, 0, 0.05);
  }
  .estimate-row {
    display: contents;
  }
  .estimate-key {
    color: var(--text-tertiary);
  }
  .estimate-val {
    color: var(--text-primary);
    font-family: var(--font-mono);
  }
  .actions {
    display: flex;
    justify-content: flex-end;
    gap: 8px;
  }
</style>
