<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { page } from '$app/stores';
  import { onDestroy, onMount } from 'svelte';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import Button from '$lib/components/Button.svelte';
  import Modal from '$lib/components/Modal.svelte';
  import Drawer from '$lib/components/Drawer.svelte';
  import VerificationScenarioForm from '$lib/components/VerificationScenarioForm.svelte';
  import { apiClient } from '$lib/api';
  import { events } from '$lib/stores/events';
  import { canDo } from '$lib/auth/rbac';
  import { verificationsCopy } from '$lib/copy/verifications';
  import { commonCopy } from '$lib/copy/common';
  import { toasts } from '$lib/stores/toasts';
  import { session } from '$lib/auth/session';
  import { formatDate, formatDuration } from '$lib/format';
  import type {
    VerificationRun,
    VerificationLevel,
    BackupRun,
    VerificationScenarios,
    VerificationScenario,
    ConfigurableLevel,
  } from '$lib/domain';

  $: id = $page.params.id ?? '';
  let verifs: VerificationRun[] = [];
  let backups: BackupRun[] = [];
  let scenarios: VerificationScenarios | null = null;
  let triggerOpen = false;
  let level: VerificationLevel = 'L2';
  let backupId = '';
  let triggering = false;
  let unsubscribeProgress: (() => void) | null = null;

  // Drawer state
  let drawerOpen = false;
  let activeTab: ConfigurableLevel = 'L2';
  let editL2: VerificationScenario | null = null;
  let editL3: VerificationScenario | null = null;
  let editL4: VerificationScenario | null = null;
  let saving = false;

  async function load() {
    [verifs, backups, scenarios] = await Promise.all([
      apiClient.verifications.list(id),
      apiClient.backups
        .list(id)
        .then((bs) => bs.filter((b) => b.type === 'full' && b.status === 'success')),
      apiClient.verifications.getScenarios(id),
    ]);
    backupId = backups[0]?.id ?? '';
  }
  // [M2] Mount load is handled by `$: if (id) load()`; onMount only wires
  // the SSE subscription so we don't double-fetch on entry.
  onMount(() => {
    unsubscribeProgress = events.on<{
      status?: string;
      id?: string;
      verificationId?: string;
      runId?: string;
    }>('verification.completed', (data) => {
      const verificationId = data.id ?? data.verificationId ?? data.runId ?? 'unknown';
      const status = data.status ?? 'success';
      void load();
      toasts[status === 'success' ? 'success' : 'error'](
        `Verification ${verificationId} ${status}`,
      );
    });
  });
  onDestroy(() => unsubscribeProgress?.());
  $: if (id) load();

  async function trigger() {
    if (!backupId) {
      toasts.error('No verified full backup available — run one first');
      return;
    }
    triggering = true;
    try {
      const created = await apiClient.verifications.trigger(id, level, backupId);
      toasts.info(`Verification ${level} started — ${created.id}`);
      await load();
    } catch (e) {
      toasts.error(`Trigger failed: ${(e as Error).message ?? e}`);
    } finally {
      triggering = false;
      triggerOpen = false;
    }
  }

  function openDrawer(tab: ConfigurableLevel = 'L2') {
    if (!scenarios) return;
    activeTab = tab;
    // Clone scenarios so we edit a draft and only persist on save.
    editL2 = structuredClone(scenarios.L2);
    editL3 = structuredClone(scenarios.L3);
    editL4 = structuredClone(scenarios.L4);
    drawerOpen = true;
  }

  function openDrawerForCurrentLevel() {
    triggerOpen = false;
    const tab: ConfigurableLevel = level === 'L1' ? 'L2' : level;
    openDrawer(tab);
  }

  const TABS: ConfigurableLevel[] = ['L2', 'L3', 'L4'];

  async function saveScenarios() {
    if (!editL2 || !editL3 || !editL4) return;
    saving = true;
    try {
      const r = await apiClient.verifications.updateScenarios(id, {
        actor: $session?.email ?? 'unknown',
        scenarios: { L2: editL2, L3: editL3, L4: editL4 },
      });
      if (r.ok && r.scenarios) {
        scenarios = r.scenarios;
        toasts.success(`Scenarios updated — version ${r.scenarios.version}`);
        drawerOpen = false;
      } else {
        toasts.error(r.reason ?? 'Save failed');
      }
    } finally {
      saving = false;
    }
  }

  $: previewScenario =
    level === 'L1' || !scenarios
      ? null
      : level === 'L2'
        ? scenarios.L2
        : level === 'L3'
          ? scenarios.L3
          : scenarios.L4;
</script>

<section class="verifs">
  <header class="head">
    <p class="text-sm text-text-secondary">{verifs.length} verifications</p>
    <div class="head-actions">
      {#if canDo('verification.trigger') && scenarios}
        <Button variant="secondary" iconLeft="settings-2" on:click={() => openDrawer('L2')}
          >{verificationsCopy.list.configureScenarios}</Button
        >
      {/if}
      {#if canDo('verification.trigger')}
        <Button variant="primary" iconLeft="shield-check" on:click={() => (triggerOpen = true)}
          >{verificationsCopy.list.triggerVerification}</Button
        >
      {/if}
    </div>
  </header>

  <BracketFrame>
    <table class="t">
      <thead>
        <tr>
          <th>{verificationsCopy.fields.level}</th>
          <th>{verificationsCopy.fields.status}</th>
          <th>{verificationsCopy.fields.backup}</th>
          <th>{verificationsCopy.fields.sandboxDriver}</th>
          <th>scenario</th>
          <th>{verificationsCopy.fields.startedAt}</th>
          <th>{verificationsCopy.fields.duration}</th>
          <th>{verificationsCopy.fields.rtoMeasured}</th>
          <th></th>
        </tr>
      </thead>
      <tbody>
        {#each verifs as v (v.id)}
          <tr>
            <td><TechBadge value={v.level} /></td>
            <td>
              <StatusDot
                status={v.status === 'success'
                  ? 'online'
                  : v.status === 'failed'
                    ? 'error'
                    : v.status === 'running'
                      ? 'running'
                      : 'warning'}
                label={v.status}
              />
            </td>
            <td><TechBadge value={v.backupId} /></td>
            <td class="text-text-secondary">{v.sandboxDriver}</td>
            <td class="text-text-tertiary">
              {v.scenarioVersion !== null ? `v${v.scenarioVersion}` : '—'}
            </td>
            <td class="text-text-tertiary">{formatDate(v.startedAt, 'datetime')}</td>
            <td>{v.durationSeconds !== null ? formatDuration(v.durationSeconds) : '—'}</td>
            <td>{v.rtoMeasuredSeconds !== null ? formatDuration(v.rtoMeasuredSeconds) : '—'}</td>
            <td>
              <a href={`/clusters/${id}/verifications/${v.id}`} class="text-xs text-accent"
                >{commonCopy.actions.viewDetails}</a
              >
            </td>
          </tr>
        {/each}
      </tbody>
    </table>
  </BracketFrame>
</section>

<Modal
  bind:open={triggerOpen}
  title={verificationsCopy.list.triggerVerification}
  loading={triggering}
  onConfirm={trigger}
>
  <div class="trigger-form">
    <label class="row">
      <span class="text-xs text-text-secondary">{verificationsCopy.fields.level}</span>
      <select bind:value={level}>
        <option value="L1">{verificationsCopy.levels.L1}</option>
        <option value="L2">{verificationsCopy.levels.L2}</option>
        <option value="L3">{verificationsCopy.levels.L3}</option>
        <option value="L4">{verificationsCopy.levels.L4}</option>
      </select>
    </label>
    <label class="row">
      <span class="text-xs text-text-secondary">{verificationsCopy.fields.backup}</span>
      <select bind:value={backupId}>
        {#each backups as b (b.id)}
          <option value={b.id}>{b.id} — {formatDate(b.startedAt, 'short')}</option>
        {/each}
      </select>
    </label>
    {#if previewScenario && scenarios}
      <div class="preview">
        <div class="preview-line">
          <span class="preview-key">scenario</span>
          <TechBadge value={`v${scenarios.version}`} />
          <span class="preview-meta">
            updated {formatDate(scenarios.updatedAt, 'relative')} by {scenarios.updatedBy}
          </span>
        </div>
        <div class="preview-grid">
          <span class="preview-key">sandbox</span>
          <span>{previewScenario.sandboxDriver}</span>
          <span class="preview-key">RTO target</span>
          <span>{formatDuration(previewScenario.rtoTargetSeconds)}</span>
          <span class="preview-key">timeout</span>
          <span>{formatDuration(previewScenario.timeoutSeconds)}</span>
          <span class="preview-key">assertions</span>
          <span>{previewScenario.assertions.length}</span>
          <span class="preview-key">auto-trigger</span>
          <span
            >{previewScenario.autoTrigger
              ? `on (${previewScenario.cron ?? 'manual'})`
              : 'off'}</span
          >
        </div>
        <button type="button" class="edit-link" on:click={openDrawerForCurrentLevel}
          >{verificationsCopy.scenarios.editLink} →</button
        >
      </div>
    {:else if level === 'L1'}
      <p class="preview-note">L1 runs an integrity check only — no scenario configuration.</p>
    {/if}
  </div>
</Modal>

<Drawer bind:open={drawerOpen} title={verificationsCopy.scenarios.title} width="720px">
  {#if editL2 && editL3 && editL4 && scenarios}
    <p class="drawer-subtitle">{verificationsCopy.scenarios.subtitle}</p>
    <div class="meta-row">
      <TechBadge value={`scenario v${scenarios.version}`} />
      <span class="meta-text">
        updated {formatDate(scenarios.updatedAt, 'relative')} by {scenarios.updatedBy}
      </span>
    </div>
    <div class="tabs" role="tablist">
      {#each TABS as t (t)}
        <button
          type="button"
          role="tab"
          class="tab"
          class:active={activeTab === t}
          aria-selected={activeTab === t}
          on:click={() => (activeTab = t)}
        >
          {t}
        </button>
      {/each}
    </div>
    {#if activeTab === 'L2'}
      <p class="level-desc">{verificationsCopy.scenarios.levelDescription.L2}</p>
      <VerificationScenarioForm bind:scenario={editL2} />
    {:else if activeTab === 'L3'}
      <p class="level-desc">{verificationsCopy.scenarios.levelDescription.L3}</p>
      <VerificationScenarioForm bind:scenario={editL3} />
    {:else}
      <p class="level-desc">{verificationsCopy.scenarios.levelDescription.L4}</p>
      <VerificationScenarioForm bind:scenario={editL4} />
    {/if}
  {/if}
  <svelte:fragment slot="footer">
    <Button variant="secondary" on:click={() => (drawerOpen = false)} disabled={saving}>
      {commonCopy.actions.cancel}
    </Button>
    <Button variant="primary" loading={saving} on:click={saveScenarios}>
      {verificationsCopy.scenarios.save}
    </Button>
  </svelte:fragment>
</Drawer>

<style>
  .verifs {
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
  .head-actions {
    display: flex;
    gap: 8px;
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
    color: var(--text-secondary);
    border-bottom: 1px solid var(--border-subtle);
  }
  td {
    padding: 8px 12px;
    border-bottom: 1px solid var(--border-subtle);
    vertical-align: middle;
  }
  .trigger-form {
    display: flex;
    flex-direction: column;
    gap: 12px;
  }
  .row {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  select {
    background: var(--bg-surface);
    border: 1px solid var(--border-default);
    color: var(--text-primary);
    padding: 8px 12px;
    font-family: var(--font-mono);
    font-size: var(--text-sm);
    border-radius: var(--radius-default);
  }
  .preview {
    margin-top: 4px;
    padding: 10px 12px;
    background: var(--bg-base);
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-sm);
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .preview-line {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
  }
  .preview-meta {
    font-size: 11px;
    color: var(--text-tertiary);
  }
  .preview-grid {
    display: grid;
    grid-template-columns: max-content 1fr max-content 1fr;
    gap: 4px 12px;
    font-size: var(--text-xs);
    color: var(--text-primary);
  }
  .preview-key {
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
    font-size: 10px;
  }
  .edit-link {
    align-self: flex-start;
    background: transparent;
    border: 0;
    color: var(--accent);
    cursor: pointer;
    font-family: inherit;
    font-size: var(--text-xs);
    padding: 0;
  }
  .edit-link:hover {
    text-decoration: underline;
  }
  .preview-note {
    margin: 4px 0 0;
    font-size: var(--text-xs);
    color: var(--text-tertiary);
  }
  .drawer-subtitle {
    margin: 0 0 12px;
    color: var(--text-secondary);
    font-size: var(--text-sm);
  }
  .meta-row {
    display: flex;
    align-items: center;
    gap: 10px;
    margin-bottom: 16px;
  }
  .meta-text {
    font-size: var(--text-xs);
    color: var(--text-tertiary);
  }
  .tabs {
    display: flex;
    gap: 0;
    border-bottom: 1px solid var(--border-subtle);
    margin-bottom: 16px;
  }
  .tab {
    background: transparent;
    border: 0;
    border-bottom: 2px solid transparent;
    color: var(--text-secondary);
    padding: 8px 16px;
    cursor: pointer;
    font-family: var(--font-mono);
    font-size: var(--text-sm);
    transition:
      color 120ms ease,
      border-color 120ms ease;
  }
  .tab:hover {
    color: var(--text-primary);
  }
  .tab.active {
    color: var(--accent);
    border-bottom-color: var(--accent);
  }
  .level-desc {
    margin: 0 0 16px;
    color: var(--text-tertiary);
    font-size: var(--text-xs);
    font-style: italic;
  }
</style>
