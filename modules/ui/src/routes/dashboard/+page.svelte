<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { onMount, onDestroy } from 'svelte';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import KPI from '$lib/components/KPI.svelte';
  import PageHeader from '$lib/components/PageHeader.svelte';
  import Section from '$lib/components/Section.svelte';
  import AuditRow from '$lib/components/AuditRow.svelte';
  import Sparkline from '$lib/components/Sparkline.svelte';
  import AttentionPanel from '$lib/components/AttentionPanel.svelte';
  import BackupHeatmap from '$lib/components/BackupHeatmap.svelte';
  import { apiClient } from '$lib/api';
  import { clustersStore, ensureClustersLoaded } from '$lib/stores/clusters';
  import { events, type EventName } from '$lib/stores/events';
  import { dashboardScope, type DashboardScope } from '$lib/stores/dashboard-prefs';
  import { commonCopy } from '$lib/copy/common';
  import type {
    AuditEntry,
    BackupRun,
    Cluster,
    ComplianceGap,
    Finding,
    RestoreRun,
    StorageBackend,
    VerificationRun,
  } from '$lib/domain';
  import { formatDuration } from '$lib/format';
  import {
    backupSuccessRatioByDay,
    buildAttentionItems,
    buildBackupHeatmap,
    fillForward,
    findingsDetectedByDay,
    isAnomaly,
    verificationSuccessRateByDay,
  } from '$lib/dashboard/derive';

  let clusters: Cluster[] = [];
  let backups: BackupRun[] = [];
  let verifs: VerificationRun[] = [];
  let findings: Finding[] = [];
  let audit: AuditEntry[] = [];
  let storageBackends: StorageBackend[] = [];
  let restores: RestoreRun[] = [];
  let gaps: ComplianceGap[] = [];
  let loading = true;

  let scope: DashboardScope = 'all';

  // Subscribe to the shared cluster store so dashboard KPIs reflect SSE
  // cluster.* events without needing the user to refresh.
  const unsubClusters = clustersStore.subscribe((v) => (clusters = v));
  const unsubScope = dashboardScope.subscribe((v) => (scope = v));

  // [M10] The dashboard's KPIs/attention panel derive from the list endpoints.
  // SSE drives refreshes when the stream is live; the 60s timer is a *fallback*
  // that we re-arm on every successful refresh, so a quiet stream still keeps
  // numbers fresh but a busy stream doesn't double up SSE + a fixed-interval
  // re-fetch of all seven endpoints. SSE refreshes are debounced so a burst of
  // events collapses into a single re-fetch.
  const REFRESH_MS = 60_000;
  const SSE_DEBOUNCE_MS = 1_000;
  let refreshTimer: ReturnType<typeof setTimeout> | null = null;
  let sseDebounce: ReturnType<typeof setTimeout> | null = null;
  const sseUnsubs: (() => void)[] = [];

  function armFallback() {
    if (refreshTimer) clearTimeout(refreshTimer);
    refreshTimer = setTimeout(() => {
      if (typeof document !== 'undefined' && document.hidden) {
        armFallback();
        return;
      }
      void refreshAll();
    }, REFRESH_MS);
  }

  async function refreshAll() {
    [backups, verifs, findings, audit, storageBackends, restores, gaps] = await Promise.all([
      apiClient.backups.list(),
      apiClient.verifications.list(),
      apiClient.configuration.findings(),
      apiClient.compliance.auditLog(),
      apiClient.storageBackends.list().catch(() => [] as StorageBackend[]),
      apiClient.restores.list().catch(() => [] as RestoreRun[]),
      apiClient.compliance.gaps().catch(() => [] as ComplianceGap[]),
    ]);
    void ensureClustersLoaded();
    // Reset the fallback poll: a fresh load means we don't also need the
    // timer to fire for at least another full interval.
    armFallback();
  }

  function scheduleSseRefresh() {
    if (sseDebounce) clearTimeout(sseDebounce);
    sseDebounce = setTimeout(() => {
      if (typeof document !== 'undefined' && document.hidden) return;
      void refreshAll();
    }, SSE_DEBOUNCE_MS);
  }

  onMount(async () => {
    void ensureClustersLoaded();
    await refreshAll();
    loading = false;
    // SSE events that move any dashboard number trigger a debounced refresh;
    // refreshAll() re-arms the fallback timer.
    const liveEvents: EventName[] = [
      'backup.completed',
      'backup.failed',
      'verification.completed',
      'restore.completed',
      'restore.failed',
      'finding.new',
      'config.drift_detected',
    ];
    for (const e of liveEvents) sseUnsubs.push(events.on(e, scheduleSseRefresh));
  });

  onDestroy(() => {
    unsubClusters();
    unsubScope();
    for (const off of sseUnsubs) off();
    if (refreshTimer) clearTimeout(refreshTimer);
    if (sseDebounce) clearTimeout(sseDebounce);
  });

  function setScope(next: DashboardScope) {
    dashboardScope.set(next);
  }

  // Scope filter — the toggle constrains the *cluster set*, then everything
  // downstream (KPIs, attention panel, heatmap) re-derives off the filtered
  // arrays so a single click reframes the whole page.
  $: scopedClusters =
    scope === 'critical-only' ? clusters.filter((c) => c.criticality === 'critical') : clusters;
  $: scopedClusterIds = new Set(scopedClusters.map((c) => c.id));
  $: scopedBackups =
    scope === 'critical-only' ? backups.filter((b) => scopedClusterIds.has(b.clusterId)) : backups;
  $: scopedVerifs =
    scope === 'critical-only' ? verifs.filter((v) => scopedClusterIds.has(v.clusterId)) : verifs;
  $: scopedFindings =
    scope === 'critical-only'
      ? findings.filter((f) => scopedClusterIds.has(f.clusterId))
      : findings;
  $: scopedRestores =
    scope === 'critical-only'
      ? restores.filter((r) => scopedClusterIds.has(r.clusterId))
      : restores;

  // -----------------------------------------------------------------------
  // KPIs
  // -----------------------------------------------------------------------
  $: total = scopedClusters.length;
  $: healthy = scopedClusters.filter((c) => c.health === 'healthy').length;
  $: warning = scopedClusters.filter((c) => c.health === 'warning').length;
  $: critical = scopedClusters.filter((c) => c.health === 'critical').length;

  $: backups24h = scopedBackups.filter(
    (b) => Date.now() - new Date(b.startedAt).getTime() < 24 * 60 * 60 * 1000,
  );
  $: backupsSuccess24h = backups24h.filter((b) => b.status === 'success').length;

  $: verifs7d = scopedVerifs.filter(
    (v) => Date.now() - new Date(v.startedAt).getTime() < 7 * 24 * 60 * 60 * 1000,
  );
  $: verifSuccessRate =
    verifs7d.length === 0
      ? 100
      : Math.round((verifs7d.filter((v) => v.status === 'success').length / verifs7d.length) * 100);

  $: rpoVals = scopedClusters
    .map((c) => c.rpoMeasuredSeconds)
    .filter((v): v is number => v !== null);
  $: rtoVals = scopedClusters
    .map((c) => c.rtoMeasuredSeconds)
    .filter((v): v is number => v !== null);
  $: medianRpo =
    rpoVals.length === 0
      ? 0
      : (rpoVals.slice().sort((a, b) => a - b)[Math.floor(rpoVals.length / 2)] ?? 0);
  $: medianRto =
    rtoVals.length === 0
      ? 0
      : (rtoVals.slice().sort((a, b) => a - b)[Math.floor(rtoVals.length / 2)] ?? 0);
  $: rpoTargetMet = scopedClusters.filter(
    (c) =>
      c.rpoMeasuredSeconds !== null &&
      c.rpoTargetSeconds > 0 &&
      c.rpoMeasuredSeconds <= c.rpoTargetSeconds,
  ).length;
  $: rtoTargetMet = scopedClusters.filter(
    (c) =>
      c.rtoMeasuredSeconds !== null &&
      c.rtoTargetSeconds > 0 &&
      c.rtoMeasuredSeconds <= c.rtoTargetSeconds,
  ).length;
  $: rpoCount = rpoVals.length;
  $: rtoCount = rtoVals.length;

  $: openCritical = scopedFindings.filter(
    (f) => f.severity === 'critical' && f.status === 'open',
  ).length;
  $: openImportant = scopedFindings.filter(
    (f) => f.severity === 'important' && f.status === 'open',
  ).length;
  $: openAlerts = openCritical + openImportant;

  // Compliance posture is fleet-wide: the gaps endpoint doesn't return a
  // cluster scope, so the critical-only toggle does NOT filter it. Keep
  // a separate label to make that scope explicit.
  $: critGaps = gaps.filter((g) => g.severity === 'critical' && !g.snoozedUntil);
  $: highGaps = gaps.filter((g) => g.severity === 'high' && !g.snoozedUntil);
  $: gapsByFramework = (() => {
    const m = new Map<string, number>();
    for (const g of critGaps) m.set(g.framework, (m.get(g.framework) ?? 0) + 1);
    return Array.from(m.entries())
      .sort((a, b) => b[1] - a[1])
      .map(([k, v]) => `${k.toUpperCase()} ${v}`)
      .join(' · ');
  })();

  // -----------------------------------------------------------------------
  // 14-day sparkline series (oldest → newest)
  // -----------------------------------------------------------------------
  $: backupSeries = fillForward(backupSuccessRatioByDay(scopedBackups, 14));
  $: verifSeries = fillForward(verificationSuccessRateByDay(scopedVerifs, 14));
  $: findingsSeries = findingsDetectedByDay(scopedFindings, 14);

  // -----------------------------------------------------------------------
  // Attention panel
  // -----------------------------------------------------------------------
  $: attentionItems = buildAttentionItems({
    clusters: scopedClusters,
    backups: scopedBackups,
    verifs: scopedVerifs,
    findings: scopedFindings,
    storageBackends,
    restores: scopedRestores,
    gaps,
  });

  // -----------------------------------------------------------------------
  // Backup heatmap (sorted: critical clusters first, then by name)
  // -----------------------------------------------------------------------
  $: heatmapRows = buildBackupHeatmap(
    [...scopedClusters].sort((a, b) => {
      const rank = { critical: 0, high: 1, medium: 2, low: 3 };
      const ra = rank[a.criticality] ?? 9;
      const rb = rank[b.criticality] ?? 9;
      if (ra !== rb) return ra - rb;
      return a.name.localeCompare(b.name);
    }),
    scopedBackups,
    14,
  );

  // -----------------------------------------------------------------------
  // Anomaly-only audit feed
  // -----------------------------------------------------------------------
  $: anomalyAudit = audit.filter(isAnomaly).slice(-10).reverse();
</script>

<PageHeader
  title={commonCopy.breadcrumb.dashboard}
  subtitle="Operator overview — health, RTO/RPO, recent activity"
>
  <div slot="actions" class="scope-toggle" role="group" aria-label="Dashboard scope">
    <button type="button" class:active={scope === 'all'} on:click={() => setScope('all')}>
      All clusters
    </button>
    <button
      type="button"
      class:active={scope === 'critical-only'}
      on:click={() => setScope('critical-only')}
    >
      Critical only
    </button>
  </div>
</PageHeader>

<Section title="Attention required" compact>
  <BracketFrame padding="sm">
    <AttentionPanel items={attentionItems} {loading} />
  </BracketFrame>
</Section>

<div class="kpi-grid">
  <BracketFrame>
    <KPI
      label="Total clusters"
      value={total}
      {loading}
      delta={{ value: `${healthy} ok / ${warning} warn / ${critical} crit`, direction: 'flat' }}
    />
  </BracketFrame>
  <BracketFrame>
    <KPI
      label="Backups (24h)"
      value={backupsSuccess24h}
      unit={`/ ${backups24h.length}`}
      status={backups24h.length === 0
        ? 'neutral'
        : backupsSuccess24h === backups24h.length
          ? 'success'
          : 'warning'}
      {loading}
    />
    <div class="trend">
      <Sparkline
        values={backupSeries}
        status={backups24h.length && backupsSuccess24h < backups24h.length ? 'warning' : 'success'}
        ariaLabel="Backup success ratio, last 14 days"
        min={0}
        max={1}
      />
      <span class="trend-label text-xs text-text-tertiary">14d ratio</span>
    </div>
  </BracketFrame>
  <BracketFrame>
    <KPI
      label="Verification success (7d)"
      value={verifSuccessRate}
      unit="%"
      status={verifSuccessRate >= 90 ? 'success' : verifSuccessRate >= 75 ? 'warning' : 'danger'}
      {loading}
    />
    <div class="trend">
      <Sparkline
        values={verifSeries}
        status={verifSuccessRate >= 90 ? 'success' : verifSuccessRate >= 75 ? 'warning' : 'danger'}
        ariaLabel="Verification success rate, last 14 days"
        min={0}
        max={1}
      />
      <span class="trend-label text-xs text-text-tertiary">14d rate</span>
    </div>
  </BracketFrame>
  <BracketFrame>
    <KPI
      label="Median RPO"
      value={formatDuration(medianRpo)}
      {loading}
      delta={rpoCount > 0
        ? {
            value: `${rpoTargetMet}/${rpoCount} meeting target`,
            direction: 'flat',
            status: rpoTargetMet === rpoCount ? 'success' : 'warning',
          }
        : undefined}
    />
  </BracketFrame>
  <BracketFrame>
    <KPI
      label="Median RTO"
      value={formatDuration(medianRto)}
      {loading}
      delta={rtoCount > 0
        ? {
            value: `${rtoTargetMet}/${rtoCount} meeting target`,
            direction: 'flat',
            status: rtoTargetMet === rtoCount ? 'success' : 'warning',
          }
        : undefined}
    />
  </BracketFrame>
  <BracketFrame>
    <KPI
      label="Open alerts"
      value={openAlerts}
      status={openCritical > 0 ? 'danger' : openImportant > 0 ? 'warning' : 'success'}
      {loading}
      delta={{
        value: `${openCritical} critical / ${openImportant} important`,
        direction: 'flat',
      }}
    />
    <div class="trend">
      <Sparkline
        values={findingsSeries}
        status={openCritical > 0 ? 'danger' : openImportant > 0 ? 'warning' : 'neutral'}
        ariaLabel="Findings detected per day, last 14 days"
        min={0}
      />
      <span class="trend-label text-xs text-text-tertiary">14d new</span>
    </div>
  </BracketFrame>
  <BracketFrame>
    <KPI
      label="Compliance gaps"
      value={critGaps.length}
      unit={highGaps.length > 0 ? `+ ${highGaps.length} high` : undefined}
      status={critGaps.length > 0 ? 'danger' : highGaps.length > 0 ? 'warning' : 'success'}
      {loading}
      delta={gapsByFramework
        ? { value: gapsByFramework, direction: 'flat' }
        : { value: 'fleet-wide', direction: 'flat' }}
    />
  </BracketFrame>
</div>

<div class="dual">
  <Section title="Backup activity (14 days)" compact>
    <BracketFrame padding="sm">
      <BackupHeatmap rows={heatmapRows} />
    </BracketFrame>
  </Section>

  <Section title="Recent anomalies" compact>
    <BracketFrame>
      {#if anomalyAudit.length === 0}
        <div class="audit-empty text-sm text-text-secondary">
          No anomalies in the last entries — the audit log is quiet.
        </div>
      {:else}
        <div class="audit-list">
          {#each anomalyAudit as e (e.id)}
            <AuditRow entry={e} compact />
          {/each}
        </div>
      {/if}
      <div class="audit-footer">
        <a href="/audit" class="text-sm text-accent">{commonCopy.actions.viewAll}</a>
      </div>
    </BracketFrame>
  </Section>
</div>

<style>
  .scope-toggle {
    display: inline-flex;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-default);
    overflow: hidden;
    background: var(--bg-surface);
  }
  .scope-toggle button {
    appearance: none;
    background: transparent;
    border: 0;
    color: var(--text-secondary);
    padding: 4px 10px;
    font-family: var(--font-mono);
    font-size: var(--text-xs);
    cursor: pointer;
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .scope-toggle button + button {
    border-left: 1px solid var(--border-default);
  }
  .scope-toggle button:hover {
    color: var(--text-primary);
  }
  .scope-toggle button.active {
    background: var(--bg-surface-2);
    color: var(--accent);
  }
  .kpi-grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
    gap: 16px;
    margin: 24px 0;
  }
  .trend {
    display: flex;
    align-items: center;
    justify-content: space-between;
    margin-top: 6px;
    gap: 8px;
  }
  .trend-label {
    font-family: var(--font-mono);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .dual {
    display: grid;
    grid-template-columns: 1fr;
    gap: 24px;
  }
  @media (min-width: 1280px) {
    .dual {
      grid-template-columns: 1fr 1fr;
    }
  }
  .audit-list {
    display: flex;
    flex-direction: column;
  }
  .audit-empty {
    padding: 12px;
  }
  .audit-footer {
    padding: 8px 12px;
    text-align: right;
  }
</style>
