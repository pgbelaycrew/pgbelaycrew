<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { page } from '$app/stores';
  import { onMount } from 'svelte';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import Button from '$lib/components/Button.svelte';
  import KPI from '$lib/components/KPI.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import AuditRow from '$lib/components/AuditRow.svelte';
  import Section from '$lib/components/Section.svelte';
  import { apiClient } from '$lib/api';
  import { canDo } from '$lib/auth/rbac';
  import { session } from '$lib/auth/session';
  import { toasts } from '$lib/stores/toasts';
  import { restoresCopy } from '$lib/copy/restores';
  import { clustersStore, ensureClustersLoaded, refreshClusters } from '$lib/stores/clusters';
  import type { Agent, AuditEntry, RestoreRun } from '$lib/domain';
  import { formatDate, formatDuration, formatBytes, formatPgVersion } from '$lib/format';
  import { clustersCopy } from '$lib/copy/clusters';

  // Auto-refresh: cluster overview KPIs (RPO/RTO/last_backup) are derived
  // by the backend at read time, so a periodic re-fetch is cheap and lets
  // numbers tick forward without an SSE event for every change. The
  // interval is paused when the tab is hidden and torn down on unmount.
  const REFRESH_MS = 60_000;
  let refreshTimer: ReturnType<typeof setInterval> | null = null;

  $: id = $page.params.id ?? '';
  // Read cluster reactively from the shared store so SSE-driven updates
  // (e.g. RTO/RPO target changes from the Configuration page) propagate
  // here without waiting for the periodic refresh.
  $: cluster = $clustersStore.find((c) => c.id === id) ?? null;
  let agents: Agent[] = [];
  let audit: AuditEntry[] = [];
  let configScore = { score: 0, breakdown: { critical: 0, important: 0, suggestion: 0, info: 0 } };
  let approvingId: string | null = null;
  let cancellingId: string | null = null;
  // Cluster restores — pulled from the API. Used to live-read $fixtures
  // .restoreRuns which is empty in HTTP mode, so the overview's "Recent
  // restores" section was always blank.
  let clusterRestores: RestoreRun[] = [];
  // Latest upgrade test per target PG version. Powers the "Upgrade
  // tests" panel: compliance evidence ("we tested upgrading to PG 17 on
  // <date>") plus a quick "the upgrade is broken on this version" signal.
  let upgradeTests: import('$lib/domain').UpgradeTestSummary[] = [];
  // Client-side pagination for the Restores table. Page size is fixed
  // at 10 — the page is reset on a fresh load() so a refresh-driven
  // re-fetch can't strand the user on a now-empty trailing page.
  const RESTORES_PAGE_SIZE = 10;
  let restoresPage = 0;
  $: restoresPageCount = Math.max(1, Math.ceil(clusterRestores.length / RESTORES_PAGE_SIZE));
  $: clampedRestoresPage = Math.min(restoresPage, restoresPageCount - 1);
  $: pagedRestores = clusterRestores.slice(
    clampedRestoresPage * RESTORES_PAGE_SIZE,
    clampedRestoresPage * RESTORES_PAGE_SIZE + RESTORES_PAGE_SIZE,
  );
  function prevRestoresPage() {
    restoresPage = Math.max(0, clampedRestoresPage - 1);
  }
  function nextRestoresPage() {
    restoresPage = Math.min(restoresPageCount - 1, clampedRestoresPage + 1);
  }

  async function loadRestores() {
    try {
      const list = await apiClient.restores.listForCluster(id);
      clusterRestores = list
        .slice()
        .sort((a, b) => (b.startedAt ?? '').localeCompare(a.startedAt ?? ''));
    } catch {
      clusterRestores = [];
    }
    try {
      upgradeTests = await apiClient.restores.listUpgradeTests(id);
    } catch {
      upgradeTests = [];
    }
  }

  async function load() {
    const [agentsRes, auditRes, scoreRes] = await Promise.all([
      apiClient.agents.listForCluster(id),
      apiClient.compliance.auditLogByCluster(id),
      apiClient.configuration.score(id).catch(() => configScore),
    ]);
    agents = agentsRes;
    audit = auditRes;
    configScore = scoreRes;
    void loadRestores();
  }

  // [M2] The reactive `$: if (id) load()` below already runs on mount and on
  // id changes, so onMount only owns ensureClustersLoaded + the poll timer —
  // calling load() here too double-fetched on every entry.
  onMount(() => {
    void ensureClustersLoaded();
    refreshTimer = setInterval(() => {
      if (typeof document !== 'undefined' && document.hidden) return;
      void refreshClusters();
      void load();
    }, REFRESH_MS);
    return () => {
      if (refreshTimer) clearInterval(refreshTimer);
    };
  });
  $: if (id) load();

  // [M9] `audit` already comes from auditLogByCluster(id), so it is fully
  // cluster-scoped. Re-filtering on resourceId === id dropped most rows
  // (sub-resources like backups/restores carry their own ids), leaving
  // "Recent activity" near-empty. Take the latest entries directly.
  $: relatedAudit = audit.slice(-10).reverse();

  function intentLabel(r: RestoreRun): string {
    return r.intent === 'restore-cluster'
      ? `restore-cluster · ${r.clusterMode ?? 'drill'}`
      : r.intent;
  }
  function statusFor(r: RestoreRun) {
    if (r.status === 'success') return 'online';
    if (r.status === 'running') return 'running';
    if (r.status === 'awaiting-approval') return 'warning';
    if (r.status === 'failed' || r.status === 'aborted') return 'error';
    return 'warning';
  }
  function targetSummary(r: RestoreRun): string {
    if (r.targetType === 'name' && r.targetName) return r.targetName;
    if (r.targetType === 'time' && r.targetTime) return r.targetTime;
    if (r.targetType === 'lsn' && r.targetLsn) return r.targetLsn;
    return r.targetType;
  }

  async function approveRestore(r: RestoreRun) {
    const me = $session;
    if (!me) return;
    approvingId = r.id;
    try {
      const res = await apiClient.restores.approve(r.id, { actor: me.email });
      if (res.ok) toasts.success(restoresCopy.approval.granted);
      else toasts.error(res.reason ?? 'Approval failed');
      void loadRestores();
    } finally {
      approvingId = null;
    }
  }
  async function cancelRestore(r: RestoreRun) {
    cancellingId = r.id;
    try {
      const res = await apiClient.restores.cancel(r.id);
      if (res.ok) toasts.info(restoresCopy.approval.cancelled);
      else toasts.error(res.reason ?? 'Cancel failed');
      void loadRestores();
    } finally {
      cancellingId = null;
    }
  }

  function canApprove(r: RestoreRun): boolean {
    return (
      r.status === 'awaiting-approval' &&
      canDo('restore.cluster.real') &&
      r.requestedBy !== ($session?.email ?? '') &&
      !r.approvals.some((a) => a.approver === ($session?.email ?? ''))
    );
  }
  function canCancel(r: RestoreRun): boolean {
    return r.status === 'awaiting-approval' && canDo('restore.cluster.real');
  }
</script>

{#if cluster}
  <div class="overview">
    <div class="kpi-row">
      <BracketFrame>
        <KPI
          label={clustersCopy.fields.rpoMeasured}
          value={cluster.rpoMeasuredSeconds !== null
            ? formatDuration(cluster.rpoMeasuredSeconds)
            : '—'}
          status={cluster.rpoMeasuredSeconds === null
            ? 'neutral'
            : cluster.rpoMeasuredSeconds <= cluster.rpoTargetSeconds
              ? 'success'
              : 'warning'}
        />
      </BracketFrame>
      <BracketFrame>
        <KPI
          label={clustersCopy.fields.rtoMeasured}
          value={cluster.rtoMeasuredSeconds !== null
            ? formatDuration(cluster.rtoMeasuredSeconds)
            : '—'}
          status={cluster.rtoMeasuredSeconds === null
            ? 'neutral'
            : cluster.rtoMeasuredSeconds <= cluster.rtoTargetSeconds
              ? 'success'
              : 'warning'}
        />
      </BracketFrame>
      <BracketFrame>
        <KPI
          label={clustersCopy.fields.lastBackup}
          value={cluster.lastBackupAt ? formatDate(cluster.lastBackupAt, 'relative') : 'never'}
        />
      </BracketFrame>
      <BracketFrame>
        <KPI
          label="Configuration health"
          value={configScore.score}
          unit="/100"
          status={configScore.score >= 80
            ? 'success'
            : configScore.score >= 60
              ? 'warning'
              : 'danger'}
        />
      </BracketFrame>
    </div>

    <div class="dual">
      <Section title="Cluster details" compact>
        <BracketFrame>
          <dl class="kv">
            <dt>{clustersCopy.fields.pgVersion}</dt>
            <dd>
              <TechBadge
                value={`postgres ${formatPgVersion(cluster.pgVersion)}`}
                tooltip={cluster.pgVersion}
              />
            </dd>
            <dt>{clustersCopy.fields.extensions}</dt>
            <dd>
              {#each cluster.extensions as ext (ext.name)}
                <TechBadge value={`${ext.name} ${ext.version}`} />
              {:else}
                —
              {/each}
            </dd>
            <dt>{clustersCopy.fields.sizeBytes}</dt>
            <dd>{formatBytes(cluster.sizeBytes)}</dd>
            <dt>{clustersCopy.fields.schedule}</dt>
            <dd><TechBadge value={cluster.schedule} /></dd>
            <dt>{clustersCopy.fields.rtoTarget}</dt>
            <dd>{formatDuration(cluster.rtoTargetSeconds)}</dd>
            <dt>{clustersCopy.fields.rpoTarget}</dt>
            <dd>{formatDuration(cluster.rpoTargetSeconds)}</dd>
          </dl>
        </BracketFrame>
      </Section>

      <Section title="Agents" compact>
        <BracketFrame>
          <ul class="agents">
            {#each agents as a (a.id)}
              <li>
                <span class="agent-meta">
                  <StatusDot
                    status={a.status === 'online'
                      ? 'online'
                      : a.status === 'offline'
                        ? 'offline'
                        : 'warning'}
                    label={a.status}
                  />
                  <span class="agent-host text-text-primary">{a.hostname}</span>
                  <TechBadge value={a.role} />
                </span>
                <span class="agent-seen text-text-tertiary"
                  >last seen {formatDate(a.lastSeenAt, 'relative')}</span
                >
              </li>
            {:else}
              <li class="text-text-tertiary">No agents enrolled</li>
            {/each}
          </ul>
        </BracketFrame>
      </Section>
    </div>

    <Section title="Recent activity">
      <BracketFrame>
        {#each relatedAudit as e (e.id)}
          <AuditRow entry={e} compact />
        {/each}
      </BracketFrame>
    </Section>

    {#if upgradeTests.length > 0}
      <Section
        title="Upgrade tests"
        subtitle="Latest upgrade test per target PostgreSQL version (compliance evidence)"
      >
        <BracketFrame>
          <table class="rt">
            <thead>
              <tr>
                <th>Target</th>
                <th>Source</th>
                <th>Method</th>
                <th>Status</th>
                <th>Assertions</th>
                <th>Missing extensions</th>
                <th>Run</th>
                <th>When</th>
              </tr>
            </thead>
            <tbody>
              {#each upgradeTests as t (t.runId)}
                <tr>
                  <td><TechBadge value={`PG ${t.targetPgVersion}`} /></td>
                  <td class="text-text-secondary">{t.sourcePgVersion ?? '—'}</td>
                  <td class="text-text-secondary">{t.upgradeMethod ?? 'dump-restore'}</td>
                  <td>
                    <StatusDot
                      status={t.status === 'success' && t.assertionsFailed === 0
                        ? 'online'
                        : t.status === 'success'
                          ? 'warning'
                          : t.status === 'running'
                            ? 'running'
                            : 'error'}
                      label={t.status}
                    />
                  </td>
                  <td class="text-text-secondary">
                    <span class="text-success">{t.assertionsPassed} ✓</span>
                    {#if t.assertionsFailed > 0}
                      <span class="text-error"> · {t.assertionsFailed} ✗</span>
                    {/if}
                  </td>
                  <td class="text-text-tertiary">
                    {#if t.missingExtensions?.length}
                      <span class="text-warning">{t.missingExtensions.join(', ')}</span>
                    {:else}
                      none
                    {/if}
                  </td>
                  <td>
                    <a class="text-link" href={`/clusters/${id}/restore/${t.runId}`}>open</a>
                  </td>
                  <td class="text-text-tertiary">{formatDate(t.startedAt, 'datetime')}</td>
                </tr>
              {/each}
            </tbody>
          </table>
        </BracketFrame>
      </Section>
    {/if}

    <Section title="Restores" subtitle="Restore runs on this cluster">
      <BracketFrame>
        {#if clusterRestores.length === 0}
          <p class="text-text-tertiary">No restores yet.</p>
        {:else}
          {#if restoresPageCount > 1}
            <header class="rt-pager" role="group" aria-label="Restore table pagination">
              <span class="rt-pager-meta">
                {clusterRestores.length} entries · page {clampedRestoresPage + 1} / {restoresPageCount}
              </span>
              <div class="rt-pager-actions">
                <button
                  type="button"
                  class="pager-btn"
                  on:click={prevRestoresPage}
                  disabled={clampedRestoresPage === 0}
                  aria-label="Previous page">‹ Prev</button
                >
                <button
                  type="button"
                  class="pager-btn"
                  on:click={nextRestoresPage}
                  disabled={clampedRestoresPage >= restoresPageCount - 1}
                  aria-label="Next page">Next ›</button
                >
              </div>
            </header>
          {/if}
          <table class="rt">
            <thead>
              <tr>
                <th>ID</th>
                <th>Intent</th>
                <th>Target</th>
                <th>Status</th>
                <th>Started</th>
                <th>Approvals</th>
                <th></th>
              </tr>
            </thead>
            <tbody>
              {#each pagedRestores as r (r.id)}
                <tr class:awaiting={r.status === 'awaiting-approval'}>
                  <td><TechBadge value={r.id} /></td>
                  <td><TechBadge value={intentLabel(r)} /></td>
                  <td class="text-text-secondary">{targetSummary(r)}</td>
                  <td><StatusDot status={statusFor(r)} label={r.status} /></td>
                  <td class="text-text-tertiary">{formatDate(r.startedAt, 'datetime')}</td>
                  <td class="text-text-secondary">
                    {r.approvals.length}{r.status === 'awaiting-approval' ? ' / 1' : ''}
                  </td>
                  <td class="actions-cell">
                    <div class="actions-row">
                      {#if r.status === 'awaiting-approval'}
                        {#if canApprove(r)}
                          <Button
                            size="sm"
                            variant="primary"
                            loading={approvingId === r.id}
                            on:click={() => approveRestore(r)}
                            >{restoresCopy.approval.approve}</Button
                          >
                        {:else if r.requestedBy === ($session?.email ?? '') && canDo('restore.cluster.real')}
                          <span class="self-block">{restoresCopy.approval.awaiting}</span>
                        {/if}
                        {#if canCancel(r)}
                          <Button
                            size="sm"
                            variant="secondary"
                            loading={cancellingId === r.id}
                            on:click={() => cancelRestore(r)}>{restoresCopy.approval.cancel}</Button
                          >
                        {/if}
                      {:else}
                        <a href={`/clusters/${id}/restore/${r.id}`} class="text-xs text-accent"
                          >view details</a
                        >
                      {/if}
                    </div>
                  </td>
                </tr>
              {/each}
            </tbody>
          </table>
        {/if}
      </BracketFrame>
    </Section>
  </div>
{/if}

<style>
  .overview {
    display: flex;
    flex-direction: column;
    gap: 24px;
    padding-top: 16px;
  }
  .kpi-row {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
    gap: 16px;
  }
  .dual {
    display: grid;
    grid-template-columns: 1fr;
    gap: 16px;
  }
  @media (min-width: 1280px) {
    .dual {
      grid-template-columns: 1fr 1fr;
    }
  }
  .kv {
    display: grid;
    grid-template-columns: 160px 1fr;
    gap: 6px 12px;
    margin: 0;
    font-size: var(--text-sm);
  }
  .kv dt {
    color: var(--text-tertiary);
  }
  .kv dd {
    margin: 0;
    color: var(--text-primary);
    display: flex;
    flex-wrap: wrap;
    gap: 4px;
  }
  .agents {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .agents li {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    padding: 6px 8px;
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-default);
    background: var(--bg-surface);
  }
  .agent-meta {
    display: flex;
    align-items: center;
    gap: 8px;
    font-size: var(--text-sm);
  }
  .agent-host {
    font-family: var(--font-mono);
  }
  .agent-seen {
    font-size: var(--text-xs);
  }
  .rt {
    width: 100%;
    border-collapse: collapse;
    font-size: var(--text-sm);
  }
  .rt th {
    text-align: left;
    padding: 8px 12px;
    font-weight: 500;
    font-size: var(--text-xs);
    color: var(--text-secondary);
    border-bottom: 1px solid var(--border-subtle);
  }
  .rt td {
    padding: 8px 12px;
    border-bottom: 1px solid var(--border-subtle);
    vertical-align: top;
  }
  .rt tr.awaiting {
    background: rgba(255, 170, 0, 0.04);
  }
  .rt-pager {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    padding-bottom: 8px;
    font-size: var(--text-xs);
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .rt-pager-meta {
    font-family: var(--font-mono);
  }
  .rt-pager-actions {
    display: inline-flex;
    gap: 6px;
  }
  .pager-btn {
    background: transparent;
    border: 1px solid var(--border-default);
    color: var(--text-secondary);
    font-family: inherit;
    font-size: 11px;
    padding: 3px 10px;
    border-radius: 3px;
    cursor: pointer;
    transition:
      color 120ms ease,
      border-color 120ms ease,
      background 120ms ease;
  }
  .pager-btn:hover:not(:disabled) {
    color: var(--text-primary);
    background: var(--bg-surface-2);
  }
  .pager-btn:disabled {
    opacity: 0.4;
    cursor: not-allowed;
  }
  .actions-cell {
    white-space: nowrap;
  }
  .actions-row {
    display: flex;
    gap: 6px;
    align-items: center;
    flex-wrap: wrap;
  }
  .self-block {
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    color: var(--text-tertiary);
    border: 1px dashed var(--border-default);
    padding: 2px 8px;
    border-radius: var(--radius-sm);
  }
</style>
