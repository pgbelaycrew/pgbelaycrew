<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { page } from '$app/stores';
  import { goto } from '$app/navigation';
  import { onMount } from 'svelte';
  import RefreshCw from 'lucide-svelte/icons/refresh-cw';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import KPI from '$lib/components/KPI.svelte';
  import Section from '$lib/components/Section.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import Button from '$lib/components/Button.svelte';
  import Drawer from '$lib/components/Drawer.svelte';
  import Modal from '$lib/components/Modal.svelte';
  import Input from '$lib/components/Input.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import { apiClient } from '$lib/api';
  import type { Cluster, VerificationRun } from '$lib/domain';
  import { complianceCopy } from '$lib/copy/compliance';
  import { commonCopy } from '$lib/copy/common';
  import { canDo } from '$lib/auth/rbac';
  import { session } from '$lib/auth/session';
  import { toasts } from '$lib/stores/toasts';
  import { formatBytes, formatDate, formatDuration } from '$lib/format';
  import type {
    Attestation,
    BundleManifest,
    ComplianceClusterCell,
    ComplianceControl,
    ComplianceFramework,
    ComplianceGap,
    ComplianceHistoryDay,
    ComplianceTickerEvent,
    ControlStatus,
    EvidenceLink,
  } from '$lib/domain';

  type FrameworkFilter = ComplianceFramework | 'all';

  $: id = $page.params.id ?? '';
  // Cluster + verifications were live-read off $fixtures, which is empty in
  // HTTP mode (no mock seeded). Fetch from the API on mount instead so the
  // page works against the real backend.
  let cluster: Cluster | null = null;
  let clusterVerifs: VerificationRun[] = [];

  let controls: ComplianceControl[] = [];
  let gaps: ComplianceGap[] = [];
  let history: ComplianceHistoryDay[] = [];
  let ticker: ComplianceTickerEvent[] = [];
  let matrix: ComplianceClusterCell[] = [];
  let attestations: Attestation[] = [];
  let loading = true;

  let framework: FrameworkFilter = 'all';
  let bundleFramework: FrameworkFilter = 'all';
  let bundlePeriod: 'Q1' | 'Q2' | 'Q3' | 'Q4' | 'Annual' = 'Q4';

  // Drawer state
  let drawerOpen = false;
  let drawerControl: ComplianceControl | null = null;

  // Bundle preview modal state
  let previewOpen = false;
  let previewBusy = false;
  let previewManifest: BundleManifest | null = null;
  let bundleBusy = false;

  // Waive modal state
  let waiveOpen = false;
  let waiveTarget: ComplianceGap | null = null;
  let waiveReason = '';
  let waiveDays = 30;
  let waiveBusy = false;

  $: currentEmail = $session?.email ?? '';

  const FRAMEWORK_TABS: FrameworkFilter[] = ['all', 'soc2', 'iso27001', 'hipaa', 'gdpr', 'pci-dss'];

  // Auto-refresh: compliance KPIs/gaps don't change minute-to-minute (they
  // tick over with verification runs and evidence updates, both of which
  // are fairly infrequent). One sweep per day is enough to keep the page
  // honest for users who leave it open across days; in-session updates
  // happen via the explicit refresh button below.
  const REFRESH_MS = 24 * 60 * 60 * 1000;
  let refreshTimer: ReturnType<typeof setInterval> | null = null;
  let refreshing = false;
  let lastRefreshedAt: string | null = null;

  async function loadAll() {
    if (!id) return;
    // [M2] In-flight guard: onMount(loadAll) and the reactive `$: if (id)
    // loadAll()` both fire in the same tick on mount, which previously
    // double-POSTed the synchronous `evaluate` sweep below (16 GETs + 2
    // server-side evaluations per entry). Coalesce concurrent calls so mount
    // (and a poll tick overlapping an id change) only triggers one load.
    if (refreshing) return;
    refreshing = true;
    try {
      // Trigger a synchronous re-evaluation first so the freshness
      // labels reflect the current state of verifications, backups, and
      // agents. Without this, a freshly-completed L2 verification
      // wouldn't flip the L2-coverage control to "fresh" until the next
      // scheduled evaluator sweep. Failures here aren't fatal — the
      // subsequent reads still return the last persisted evaluation.
      await apiClient.compliance.evaluate(undefined, id).catch(() => undefined);

      // Each call gets its own .catch so a single 5xx doesn't blank the whole
      // page. The compliance.history endpoint is currently 500 against the
      // backend; the rest still render with valid data.
      // `controls(undefined, id)` scopes evidence to this cluster's
      // evaluation rows so the drawer surfaces *this* cluster's evidence
      // (e.g. the actual upgrade-test runs) rather than whichever cluster
      // the backend evaluated last for that control.
      const [c, v, ctrls, gp, hist, tk, mx, att] = await Promise.all([
        apiClient.clusters.get(id).catch(() => null),
        apiClient.verifications.list(id).catch(() => [] as VerificationRun[]),
        apiClient.compliance.controls(undefined, id).catch(() => [] as ComplianceControl[]),
        apiClient.compliance.gaps().catch(() => [] as ComplianceGap[]),
        apiClient.compliance.history(90, id).catch(() => [] as ComplianceHistoryDay[]),
        apiClient.compliance.ticker(20).catch(() => [] as ComplianceTickerEvent[]),
        apiClient.compliance.matrix().catch(() => [] as ComplianceClusterCell[]),
        apiClient.compliance.attestations(id).catch(() => [] as Attestation[]),
      ]);
      cluster = c;
      clusterVerifs = v;
      controls = ctrls;
      gaps = gp;
      history = hist;
      ticker = tk;
      matrix = mx;
      attestations = att;
      lastRefreshedAt = new Date().toISOString();
    } finally {
      refreshing = false;
      loading = false;
    }
  }

  // [M2] Mount load is handled by the reactive `$: if (id) loadAll()` below
  // (it runs on mount and on id changes); onMount only owns the poll timer so
  // we don't double-fire the initial load (and its evaluate POST).
  onMount(() => {
    refreshTimer = setInterval(() => {
      if (typeof document !== 'undefined' && document.hidden) return;
      void loadAll();
    }, REFRESH_MS);
    return () => {
      if (refreshTimer) clearInterval(refreshTimer);
    };
  });
  $: if (id) void loadAll();

  function frameworkLabel(f: FrameworkFilter): string {
    return complianceCopy.frameworks[f];
  }

  function statusToDot(s: ControlStatus): 'online' | 'warning' | 'error' | 'offline' {
    if (s === 'pass') return 'online';
    if (s === 'warn') return 'warning';
    if (s === 'fail') return 'error';
    return 'offline';
  }

  function ageDays(iso: string): number {
    return Math.max(0, Math.floor((Date.now() - new Date(iso).getTime()) / 86400000));
  }

  // --------------- Cluster-scoped derivations -----------------------------
  // For each control we look up this cluster's matrix cell — that's the
  // status that drives every count and chip on this page. The control
  // metadata (title, description, owner, evidence) is global.
  $: clusterMatrix = matrix.filter((m) => m.clusterId === id);
  function clusterStatus(controlId: string): ControlStatus {
    return clusterMatrix.find((m) => m.controlId === controlId)?.status ?? 'unknown';
  }

  $: filteredControls = controls.filter((c) =>
    framework === 'all' ? true : c.framework === framework,
  );

  $: filteredControlsWithStatus = filteredControls.map((c) => ({
    ...c,
    // The cluster's local status on this control, possibly stricter or looser
    // than the global rollup.
    clusterStatus: clusterStatus(c.id),
  }));

  $: total = filteredControlsWithStatus.length;
  $: passing = filteredControlsWithStatus.filter((c) => c.clusterStatus === 'pass').length;
  $: warning = filteredControlsWithStatus.filter((c) => c.clusterStatus === 'warn').length;
  $: failing = filteredControlsWithStatus.filter((c) => c.clusterStatus === 'fail').length;
  $: stale = filteredControlsWithStatus.filter(
    (c) =>
      (c.evidenceFreshness === 'stale' || c.evidenceFreshness === 'expired') &&
      c.clusterStatus !== 'pass',
  ).length;
  $: readiness = total === 0 ? 0 : Math.round((passing / total) * 100);

  // Cluster-specific KPIs replace the root page's coverage/RTO/credentials.
  $: clusterAttestations = attestations.filter((a) => a.clusterId === id);

  // Client-side pagination for the Attestations table — mirrors the
  // overview page's Restores pager so the two tables behave the same
  // way. Page resets implicitly via clampedAttestationsPage when a
  // refresh shrinks the list out from under the user.
  const ATTESTATIONS_PAGE_SIZE = 10;
  let attestationsPage = 0;
  $: attestationsPageCount = Math.max(
    1,
    Math.ceil(clusterAttestations.length / ATTESTATIONS_PAGE_SIZE),
  );
  $: clampedAttestationsPage = Math.min(attestationsPage, attestationsPageCount - 1);
  $: pagedAttestations = clusterAttestations.slice(
    clampedAttestationsPage * ATTESTATIONS_PAGE_SIZE,
    clampedAttestationsPage * ATTESTATIONS_PAGE_SIZE + ATTESTATIONS_PAGE_SIZE,
  );
  function prevAttestationsPage() {
    attestationsPage = Math.max(0, clampedAttestationsPage - 1);
  }
  function nextAttestationsPage() {
    attestationsPage = Math.min(attestationsPageCount - 1, clampedAttestationsPage + 1);
  }
  $: lastVerif = clusterVerifs
    .filter((v) => v.status === 'success')
    .sort((a, b) => b.startedAt.localeCompare(a.startedAt))[0];
  $: testedRecently =
    !!lastVerif && Date.now() - new Date(lastVerif.startedAt).getTime() < 30 * 24 * 60 * 60 * 1000;
  $: rtoOk =
    cluster?.rtoMeasuredSeconds != null && cluster.rtoMeasuredSeconds <= cluster.rtoTargetSeconds;
  $: rpoOk =
    cluster?.rpoMeasuredSeconds != null && cluster.rpoMeasuredSeconds <= cluster.rpoTargetSeconds;

  // Synthesize cluster-specific gap rows from the matrix. If a global gap
  // exists for the same controlId, attach its id so waive/snooze still target
  // the canonical record.
  interface ClusterGapRow {
    rowId: string;
    globalGapId: string | null;
    controlId: string;
    framework: ComplianceFramework;
    title: string;
    severity: ComplianceGap['severity'];
    // [M13] null when there is no real detection/evidence timestamp behind
    // this row (a synthesized cluster-only divergence). The age column shows
    // "—" rather than fabricating an authoritative-looking age.
    detectedAt: string | null;
    // True when the row is derived purely from the live control matrix with
    // no materialized gap or evidence date behind it.
    synthetic: boolean;
    blastRadius: ComplianceGap['blastRadius'];
    recommendedAction: string;
    waiver: ComplianceGap['waiver'];
    snoozedUntil: string | null;
  }
  $: clusterGapRows = filteredControlsWithStatus
    .filter((c) => c.clusterStatus !== 'pass' && c.clusterStatus !== 'unknown')
    .map<ClusterGapRow>((c) => {
      const global = gaps.find((g) => g.controlId === c.id);
      // Use a real timestamp when we have one (materialized gap or evidence
      // refresh); otherwise leave it null and flag the row synthetic instead
      // of inventing `now - 7d`.
      const realDetectedAt = global?.detectedAt ?? c.evidenceUpdatedAt ?? null;
      return {
        rowId: `${id}/${c.id}`,
        globalGapId: global?.id ?? null,
        controlId: c.id,
        framework: c.framework,
        title: c.title,
        severity: global?.severity ?? (c.clusterStatus === 'fail' ? 'critical' : 'medium'),
        detectedAt: realDetectedAt,
        synthetic: !global && !c.evidenceUpdatedAt,
        blastRadius: global?.blastRadius ?? 'cluster',
        recommendedAction:
          global?.recommendedAction ??
          (c.clusterStatus === 'fail'
            ? 'Run a fresh L3 verification + drill on this cluster.'
            : 'Refresh evidence; review with control owner.'),
        waiver: global?.waiver ?? null,
        snoozedUntil: global?.snoozedUntil ?? null,
      };
    })
    .sort((a, b) => {
      const sevOrder = { critical: 0, high: 1, medium: 2, low: 3 } as const;
      const d = sevOrder[a.severity] - sevOrder[b.severity];
      if (d !== 0) return d;
      // Rows without a real timestamp sort last within a severity tier.
      return (a.detectedAt ?? '').localeCompare(b.detectedAt ?? '');
    });

  // Sparkline (cluster-specific would need per-cluster history; we reuse the
  // global trend as a proxy and label it accordingly).
  $: sparkPoints = (() => {
    if (history.length === 0) return '';
    const w = 240;
    const h = 36;
    const pad = 2;
    const tot = controls.length || 1;
    const xs = history.map((_, i) => pad + (i / Math.max(1, history.length - 1)) * (w - 2 * pad));
    const ys = history.map((d) => pad + (1 - d.pass / tot) * (h - 2 * pad));
    return xs.map((x, i) => `${x.toFixed(1)},${ys[i]?.toFixed(1) ?? 0}`).join(' ');
  })();

  $: historyDays = 60;
  $: historySlice = history.slice(Math.max(0, history.length - historyDays));

  function openDrillDown(c: ComplianceControl) {
    drawerControl = c;
    drawerOpen = true;
  }
  function closeDrawer() {
    drawerOpen = false;
    drawerControl = null;
  }

  // Per-run evaluators (e.g. `restores.upgrade_test_recent`) emit evidence
  // whose refId is a real UUID — link those to the run's detail page.
  // Aggregate evidence (refId = 'aggregate' / 'drill' / 'roles' / …) has
  // no specific target and stays plain text.
  const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
  function evidenceHref(ev: EvidenceLink): string | null {
    if (!id || !UUID_RE.test(ev.refId)) return null;
    if (ev.type === 'restore') return `/clusters/${id}/restore/${ev.refId}`;
    if (ev.type === 'verification') return `/clusters/${id}/verifications/${ev.refId}`;
    return null;
  }

  // "Run verification" footer action on the control drawer. Triggers a real
  // L2 verification against the most recent successful full backup — that
  // is the evaluator (`verifications.l2_in_last_year`) that backs the
  // backup/recovery-testing controls (SOC2-CC7.5, ISO-A.12.3.1, …) which
  // are the only controls this drawer button is meaningful for.
  let triggeringVerification = false;
  async function runVerification() {
    if (!drawerControl) return;
    triggeringVerification = true;
    try {
      const bs = await apiClient.backups.list(id);
      const latestFull = bs
        .filter((b) => b.type === 'full' && b.status === 'success')
        .sort((a, b) => b.startedAt.localeCompare(a.startedAt))[0];
      if (!latestFull) {
        toasts.error('No verified full backup available — run a full backup first.');
        return;
      }
      const run = await apiClient.verifications.trigger(id, 'L2', latestFull.id);
      toasts.info(`L2 verification queued — ${run.id}`);
      closeDrawer();
      void loadAll();
      void goto(`/clusters/${id}/verifications/${run.id}`);
    } catch (e) {
      toasts.error(`Trigger failed: ${(e as Error).message ?? e}`);
    } finally {
      triggeringVerification = false;
    }
  }

  function openWaive(g: ClusterGapRow) {
    waiveTarget = {
      id: g.globalGapId ?? `synthetic:${g.controlId}`,
      controlId: g.controlId,
      framework: g.framework,
      title: g.title,
      severity: g.severity,
      // For the waive record we need a concrete timestamp; if the row had no
      // real detection time, stamp it now (the moment the waiver is opened).
      detectedAt: g.detectedAt ?? new Date().toISOString(),
      blastRadius: g.blastRadius,
      recommendedAction: g.recommendedAction,
      waiver: g.waiver,
      snoozedUntil: g.snoozedUntil,
    };
    waiveReason = '';
    waiveDays = 30;
    waiveOpen = true;
  }

  async function submitWaive() {
    if (!waiveTarget) return;
    if (!waiveTarget.id || waiveTarget.id.startsWith('synthetic:')) {
      // No materialized global gap for a cluster-only divergence. Persist a
      // cluster-scoped waiver against the control directly — the waiver API
      // is control-keyed and accepts a clusterId — instead of faking a toast.
      if (!waiveReason.trim()) {
        toasts.error('A reason is required.');
        return;
      }
      waiveBusy = true;
      try {
        const r = await apiClient.compliance.waiveControl(waiveTarget.controlId, id, {
          reason: waiveReason,
          grantedBy: currentEmail || 'unknown',
          expiresInDays: waiveDays,
        });
        if (!r.ok) {
          toasts.error(r.reason ?? 'Could not waive.');
          return;
        }
        toasts.success(complianceCopy.gaps.waiveSuccess);
        gaps = await apiClient.compliance.gaps();
        waiveOpen = false;
      } finally {
        waiveBusy = false;
      }
      return;
    }
    waiveBusy = true;
    try {
      const r = await apiClient.compliance.waiveGap(waiveTarget.id, {
        reason: waiveReason,
        grantedBy: currentEmail || 'unknown',
        expiresInDays: waiveDays,
      });
      if (!r.ok) {
        toasts.error(r.reason ?? 'Could not waive.');
        return;
      }
      toasts.success(complianceCopy.gaps.waiveSuccess);
      gaps = await apiClient.compliance.gaps();
      waiveOpen = false;
    } finally {
      waiveBusy = false;
    }
  }

  async function snoozeRow(g: ClusterGapRow) {
    if (!g.globalGapId) {
      // No materialized gap to PATCH — persist a short (7-day) cluster-scoped
      // waiver against the control so the snooze actually takes effect,
      // rather than only showing a toast.
      const r = await apiClient.compliance.waiveControl(g.controlId, id, {
        reason: 'snoozed',
        grantedBy: currentEmail || 'unknown',
        expiresInDays: 7,
      });
      if (!r.ok) {
        toasts.error(r.reason ?? 'Could not snooze.');
        return;
      }
      toasts.success(complianceCopy.gaps.snoozeSuccess);
      gaps = await apiClient.compliance.gaps();
      return;
    }
    const r = await apiClient.compliance.snoozeGap(g.globalGapId, 7);
    if (!r.ok) {
      toasts.error('Could not snooze.');
      return;
    }
    toasts.success(complianceCopy.gaps.snoozeSuccess);
    gaps = await apiClient.compliance.gaps();
  }

  // --------------- Bundle (cluster-scoped) --------------------------------
  async function openPreview() {
    if (!cluster) return;
    previewBusy = true;
    previewOpen = true;
    try {
      previewManifest = await apiClient.compliance.previewBundle({
        framework: bundleFramework,
        period: bundlePeriod,
        clusterId: cluster.id,
      });
    } finally {
      previewBusy = false;
    }
  }

  async function generateBundle(share: boolean) {
    if (!cluster) return;
    bundleBusy = true;
    try {
      const manifest = await apiClient.compliance.generateBundle({
        framework: bundleFramework,
        period: bundlePeriod,
        clusterId: cluster.id,
        withShareToken: share,
      });
      const blob = new Blob([JSON.stringify(manifest, null, 2)], {
        type: 'application/json',
      });
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = `${cluster.name}-${bundleFramework}-${bundlePeriod}.manifest.json`;
      a.click();
      URL.revokeObjectURL(url);
      previewOpen = false;
      if (share && manifest.shareToken) {
        await navigator.clipboard.writeText(manifest.shareToken).catch(() => undefined);
        toasts.success(`${complianceCopy.bundle.shareSuccess} (${manifest.shareToken})`);
      } else {
        toasts.success(complianceCopy.bundle.bundleReady);
      }
    } finally {
      bundleBusy = false;
    }
  }

  function tickerKindClass(kind: ComplianceTickerEvent['kind']): string {
    if (kind === 'control.passed' || kind === 'evidence.refreshed' || kind === 'attestation.signed')
      return 'tk-good';
    if (kind === 'control.regressed' || kind === 'drift.detected') return 'tk-bad';
    return 'tk-neutral';
  }

  function downloadAttestation(att: Attestation) {
    const blob = new Blob([JSON.stringify(att, null, 2)], { type: 'application/json' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = `${att.id}.json`;
    a.click();
    URL.revokeObjectURL(url);
    toasts.success(`Attestation ${att.id} downloaded`);
  }
</script>

{#if !cluster}
  <p class="text-text-tertiary" style="padding-top: 16px;">Loading cluster…</p>
{:else}
  <!-- Continuous-controls strip (cluster-scoped) -->
  <div class="strip" aria-live="polite">
    <span class="strip-pill ok">
      <span class="dot dot-ok"></span>
      {passing}/{total}
      {complianceCopy.dashboard.autoChecked}
    </span>
    <span class="strip-pill warn">
      <span class="dot dot-warn"></span>
      {stale}
      {complianceCopy.dashboard.stale}
    </span>
    <span class="strip-pill fail">
      <span class="dot dot-fail"></span>
      {failing}
      {complianceCopy.dashboard.failing}
    </span>
    <span class="strip-meta">
      {complianceCopy.dashboard.lastRefresh} ·
      {lastRefreshedAt
        ? formatDate(lastRefreshedAt, 'relative')
        : ticker[0]
          ? formatDate(ticker[0].ts, 'relative')
          : '—'}
      <button
        type="button"
        class="strip-refresh"
        on:click={() => void loadAll()}
        disabled={refreshing}
        aria-label="Refresh compliance data"
        title="Refresh now"
      >
        <RefreshCw
          size={12}
          strokeWidth={1.5}
          class={refreshing ? 'strip-refresh-icon spinning' : 'strip-refresh-icon'}
        />
      </button>
    </span>
  </div>

  <!-- Framework tabs -->
  <div class="tabs" role="tablist" aria-label="Framework">
    {#each FRAMEWORK_TABS as f (f)}
      <button
        type="button"
        class="tab"
        class:active={framework === f}
        role="tab"
        aria-selected={framework === f}
        on:click={() => (framework = f)}
      >
        {frameworkLabel(f)}
      </button>
    {/each}
  </div>

  <!-- Hero: cluster readiness + cluster-specific KPIs -->
  <div class="hero">
    <BracketFrame>
      <div class="readiness">
        <div class="readiness-head">
          <div class="readiness-label tracking-label text-xs text-text-secondary">
            {cluster.name} · {complianceCopy.dashboard.readiness}
          </div>
          <div class="readiness-meta">
            {failing > 0 ? '⚠ active failures' : warning > 0 ? 'minor warnings' : 'all clear'}
          </div>
        </div>
        <div class="readiness-row">
          <div
            class="readiness-value"
            class:good={readiness >= 90}
            class:warn={readiness >= 70 && readiness < 90}
            class:bad={readiness < 70}
          >
            {readiness}<span class="readiness-unit">%</span>
          </div>
          <div class="spark">
            <div class="spark-label tracking-label text-xs text-text-tertiary">
              {complianceCopy.dashboard.readiness90d} · tenant
            </div>
            <svg viewBox="0 0 240 36" preserveAspectRatio="none" aria-hidden="true">
              <polyline class="spark-line" points={sparkPoints} />
            </svg>
          </div>
        </div>
        <div class="readiness-bar" aria-hidden="true">
          <span class="bar-pass" style:flex={passing}></span>
          <span class="bar-warn" style:flex={warning}></span>
          <span class="bar-fail" style:flex={failing}></span>
        </div>
        <div class="readiness-counts text-xs text-text-tertiary">
          {passing} pass · {warning} warn · {failing} fail
        </div>
      </div>
    </BracketFrame>
    <BracketFrame>
      <KPI
        label="Last verification"
        value={lastVerif ? formatDate(lastVerif.startedAt, 'relative') : 'never'}
        status={testedRecently ? 'success' : 'warning'}
      />
    </BracketFrame>
    <BracketFrame>
      <KPI
        label="RTO compliance"
        value={cluster.rtoMeasuredSeconds !== null
          ? formatDuration(cluster.rtoMeasuredSeconds)
          : '—'}
        unit={cluster.rtoMeasuredSeconds !== null
          ? `/ ${formatDuration(cluster.rtoTargetSeconds)}`
          : ''}
        status={rtoOk ? 'success' : cluster.rtoMeasuredSeconds === null ? 'neutral' : 'warning'}
      />
    </BracketFrame>
    <BracketFrame>
      <KPI
        label="RPO compliance"
        value={cluster.rpoMeasuredSeconds !== null
          ? formatDuration(cluster.rpoMeasuredSeconds)
          : '—'}
        unit={cluster.rpoMeasuredSeconds !== null
          ? `/ ${formatDuration(cluster.rpoTargetSeconds)}`
          : ''}
        status={rpoOk ? 'success' : cluster.rpoMeasuredSeconds === null ? 'neutral' : 'warning'}
      />
    </BracketFrame>
    <BracketFrame>
      <KPI label="Attestations" value={clusterAttestations.length} status="neutral" />
    </BracketFrame>
  </div>

  <!-- Controls grid (cluster status) -->
  <Section title={complianceCopy.controls.title}>
    {#if loading}
      <p class="text-sm text-text-tertiary">{commonCopy.loading.default}…</p>
    {:else if filteredControlsWithStatus.length === 0}
      <p class="text-sm text-text-tertiary">No controls match the current filter.</p>
    {:else}
      <div class="control-grid">
        {#each filteredControlsWithStatus as c (c.id)}
          <BracketFrame
            interactive
            ariaLabel={`Open ${c.id}`}
            as="button"
            on:click={() => openDrillDown(c)}
          >
            <article class="control">
              <header class="control-head">
                <span class="control-id">{c.id}</span>
                <StatusDot status={statusToDot(c.clusterStatus)} label={c.clusterStatus} />
              </header>
              <p class="control-title text-sm">{c.title}</p>
              <p class="text-xs text-text-secondary">{c.description}</p>
              <footer class="control-foot">
                <span class={`freshness freshness-${c.evidenceFreshness}`}>
                  {complianceCopy.freshness[c.evidenceFreshness]}
                  {#if c.evidenceUpdatedAt}
                    · {ageDays(c.evidenceUpdatedAt)}d
                  {/if}
                </span>
                {#if c.waiver}
                  <span class="waiver-tag">{complianceCopy.controls.waiverActive}</span>
                {/if}
                {#if c.clusterStatus !== c.status}
                  <span
                    class="diverged-tag"
                    title={`Tenant: ${c.status} · Cluster: ${c.clusterStatus}`}
                  >
                    diverged
                  </span>
                {/if}
              </footer>
            </article>
          </BracketFrame>
        {/each}
      </div>
    {/if}
  </Section>

  <!-- Cluster-specific gap register -->
  <Section title={complianceCopy.gaps.title} subtitle={`Scoped to ${cluster.name}`}>
    <BracketFrame>
      {#if clusterGapRows.length === 0}
        <p class="text-sm text-text-tertiary">{complianceCopy.dashboard.noGaps}</p>
      {:else}
        <div class="gap-table-wrap">
          <table class="gap-table">
            <thead>
              <tr>
                <th>{complianceCopy.gaps.severity}</th>
                <th>Control</th>
                <th>{complianceCopy.gaps.age}</th>
                <th>{complianceCopy.gaps.blast}</th>
                <th>{complianceCopy.gaps.action}</th>
                <th class="gap-actions" aria-label="actions"></th>
              </tr>
            </thead>
            <tbody>
              {#each clusterGapRows as g (g.rowId)}
                <tr class:waived={!!g.waiver} class:snoozed={!!g.snoozedUntil}>
                  <td>
                    <span class={`severity sev-${g.severity}`}>{g.severity}</span>
                  </td>
                  <td>
                    <TechBadge value={g.controlId} />
                    {#if g.synthetic}
                      <!-- [M13] Flag rows derived purely from the live control
                           matrix (no materialized gap / evidence date) so a
                           viewer doesn't read the age/severity as audited. -->
                      <span
                        class="synthetic-tag"
                        title="Derived from current control status — no recorded detection event."
                        >derived</span
                      >
                    {/if}
                  </td>
                  <td class="text-xs text-text-tertiary">
                    {g.detectedAt ? `${ageDays(g.detectedAt)}d` : '—'}
                  </td>
                  <td class="text-xs text-text-tertiary">{g.blastRadius}</td>
                  <td class="text-sm">{g.recommendedAction}</td>
                  <td class="gap-actions">
                    <div class="row-actions">
                      {#if !g.waiver}
                        <Button
                          size="sm"
                          variant="secondary"
                          on:click={() => openWaive(g)}
                          ariaLabel={`Waive ${g.controlId}`}
                        >
                          {complianceCopy.gaps.waive}
                        </Button>
                        <Button
                          size="sm"
                          variant="secondary"
                          on:click={() => snoozeRow(g)}
                          ariaLabel={`Snooze ${g.controlId}`}
                        >
                          {complianceCopy.gaps.snooze}
                        </Button>
                      {:else}
                        <span class="waiver-tag"
                          >until {formatDate(g.waiver.expiresAt, 'relative')}</span
                        >
                      {/if}
                    </div>
                  </td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      {/if}
    </BracketFrame>
  </Section>

  <!-- 90-day stacked bar history (scoped to this cluster) -->
  <Section title="90-day history" subtitle={`Daily evaluations · ${cluster.name}`}>
    <BracketFrame>
      <div class="history">
        <div class="history-bars" aria-label="Daily compliance state">
          {#each historySlice as d (d.date)}
            {@const tot = d.pass + d.warn + d.fail || 1}
            <span
              class="hbar"
              title={`${d.date} · ${d.pass} pass · ${d.warn} warn · ${d.fail} fail`}
            >
              <span class="hbar-fail" style:height={`${(d.fail / tot) * 100}%`}></span>
              <span class="hbar-warn" style:height={`${(d.warn / tot) * 100}%`}></span>
              <span class="hbar-pass" style:height={`${(d.pass / tot) * 100}%`}></span>
            </span>
          {/each}
        </div>
        <div class="history-axis text-xs text-text-tertiary">
          <span>{historySlice[0]?.date ?? ''}</span>
          <span>{historySlice[historySlice.length - 1]?.date ?? ''}</span>
        </div>
      </div>
    </BracketFrame>
  </Section>

  <!-- Recent compliance events (tenant-wide) -->
  <Section title={complianceCopy.dashboard.ticker}>
    <BracketFrame>
      <ul class="ticker">
        {#each ticker as e (e.id)}
          <li class={`ticker-row ${tickerKindClass(e.kind)}`}>
            <span class="ticker-ts">{formatDate(e.ts, 'relative')}</span>
            <span class="ticker-kind">{e.kind}</span>
            {#if e.controlId}<TechBadge value={e.controlId} />{/if}
            <span class="ticker-msg">{e.message}</span>
          </li>
        {/each}
      </ul>
    </BracketFrame>
  </Section>

  <!-- Attestations table (cluster-scoped) -->
  <Section
    title={complianceCopy.attestations.title}
    subtitle={`${clusterAttestations.length} on file`}
  >
    <BracketFrame>
      {#if clusterAttestations.length === 0}
        <p class="text-sm text-text-tertiary">
          No attestations yet — run a verification at level L2+ to generate one.
        </p>
      {:else}
        {#if attestationsPageCount > 1}
          <header class="rt-pager" role="group" aria-label="Attestations table pagination">
            <span class="rt-pager-meta">
              {clusterAttestations.length} entries · page {clampedAttestationsPage + 1} / {attestationsPageCount}
            </span>
            <div class="rt-pager-actions">
              <button
                type="button"
                class="pager-btn"
                on:click={prevAttestationsPage}
                disabled={clampedAttestationsPage === 0}
                aria-label="Previous page">‹ Prev</button
              >
              <button
                type="button"
                class="pager-btn"
                on:click={nextAttestationsPage}
                disabled={clampedAttestationsPage >= attestationsPageCount - 1}
                aria-label="Next page">Next ›</button
              >
            </div>
          </header>
        {/if}
        <table class="att-table">
          <thead>
            <tr>
              <th>ID</th>
              <th>Backup</th>
              <th>Level</th>
              <th>RTO</th>
              <th>Signed at</th>
              <th aria-label="actions"></th>
            </tr>
          </thead>
          <tbody>
            {#each pagedAttestations as a (a.id)}
              <tr>
                <td><TechBadge value={a.id} /></td>
                <td><TechBadge value={a.backupId} /></td>
                <td><TechBadge value={a.level} /></td>
                <td>{formatDuration(a.rtoSeconds)}</td>
                <td class="text-xs text-text-secondary">{formatDate(a.signedAt, 'datetime')}</td>
                <td class="t-actions">
                  <Button variant="secondary" size="sm" on:click={() => downloadAttestation(a)}>
                    {complianceCopy.attestations.download}
                  </Button>
                </td>
              </tr>
            {/each}
          </tbody>
        </table>
      {/if}
    </BracketFrame>
  </Section>

  <!-- Bundle preview / generate (cluster-scoped) -->
  <Section title={complianceCopy.bundle.title} subtitle={`Scoped to ${cluster.name}`}>
    <BracketFrame>
      <div class="bundle">
        <label class="row">
          <span class="text-xs text-text-secondary">{complianceCopy.bundle.framework}</span>
          <select bind:value={bundleFramework}>
            <option value="all">{complianceCopy.frameworks.all}</option>
            <option value="soc2">{complianceCopy.frameworks.soc2}</option>
            <option value="iso27001">{complianceCopy.frameworks.iso27001}</option>
            <option value="hipaa">{complianceCopy.frameworks.hipaa}</option>
            <option value="gdpr">{complianceCopy.frameworks.gdpr}</option>
            <option value="pci-dss">{complianceCopy.frameworks['pci-dss']}</option>
          </select>
        </label>
        <label class="row">
          <span class="text-xs text-text-secondary">{complianceCopy.bundle.period}</span>
          <select bind:value={bundlePeriod}>
            <option value="Q1">Q1</option>
            <option value="Q2">Q2</option>
            <option value="Q3">Q3</option>
            <option value="Q4">Q4</option>
            <option value="Annual">Annual</option>
          </select>
        </label>
        {#if canDo('compliance.bundle')}
          <Button variant="secondary" on:click={openPreview}>
            {complianceCopy.bundle.preview}
          </Button>
        {/if}
      </div>
    </BracketFrame>
  </Section>

  <!-- ===================== Drill-down drawer ===================== -->
  <Drawer bind:open={drawerOpen} title={drawerControl?.id ?? ''} onClose={closeDrawer}>
    {#if drawerControl}
      <header class="drawer-head">
        <span class="control-id">{drawerControl.id}</span>
        <StatusDot
          status={statusToDot(clusterStatus(drawerControl.id))}
          label={clusterStatus(drawerControl.id)}
        />
      </header>
      <h3 class="drawer-title">{drawerControl.title}</h3>
      <p class="text-sm text-text-secondary">{drawerControl.description}</p>

      <dl class="drawer-kv">
        <dt>Cluster</dt>
        <dd><TechBadge value={cluster.name} /></dd>
        <dt>Cluster status</dt>
        <dd>
          <span
            class={`severity sev-${clusterStatus(drawerControl.id) === 'fail' ? 'critical' : clusterStatus(drawerControl.id) === 'warn' ? 'medium' : 'low'}`}
          >
            {clusterStatus(drawerControl.id)}
          </span>
        </dd>
        <dt>Tenant rollup</dt>
        <dd>{drawerControl.status}</dd>
        <dt>Framework</dt>
        <dd>{frameworkLabel(drawerControl.framework)}</dd>
        <dt>Section</dt>
        <dd><TechBadge value={drawerControl.section} /></dd>
        <dt>Evidence freshness</dt>
        <dd>
          <span class={`freshness freshness-${drawerControl.evidenceFreshness}`}>
            {complianceCopy.freshness[drawerControl.evidenceFreshness]}
          </span>
          {#if drawerControl.evidenceUpdatedAt}
            <span class="text-xs text-text-tertiary">
              · {formatDate(drawerControl.evidenceUpdatedAt, 'relative')}
            </span>
          {/if}
        </dd>
      </dl>

      <h4 class="drawer-h4">{complianceCopy.controls.evidence}</h4>
      <ul class="evidence-list">
        {#each drawerControl.evidence ?? [] as ev (ev.refId)}
          {@const href = evidenceHref(ev)}
          <li class="evidence-row">
            <TechBadge value={ev.type} />
            {#if href}
              <a class="evidence-label evidence-link text-accent" {href}>{ev.label}</a>
            {:else}
              <span class="evidence-label">{ev.label}</span>
            {/if}
            <span class="text-xs text-text-tertiary">{formatDate(ev.collectedAt, 'relative')}</span>
          </li>
        {:else}
          <li class="text-text-tertiary text-sm">No evidence captured yet.</li>
        {/each}
      </ul>

      {#if (drawerControl.alsoSatisfies ?? []).length > 0}
        <h4 class="drawer-h4">{complianceCopy.controls.alsoSatisfies}</h4>
        <div class="also-list">
          {#each drawerControl.alsoSatisfies as gid (gid)}
            <TechBadge value={gid} />
          {/each}
        </div>
      {/if}

      {#if drawerControl.waiver}
        <h4 class="drawer-h4">{complianceCopy.controls.waiver}</h4>
        <BracketFrame>
          <div class="waiver-box">
            <p class="text-sm">{drawerControl.waiver.reason}</p>
            <p class="text-xs text-text-tertiary">
              Granted by {drawerControl.waiver.grantedBy} · expires
              {formatDate(drawerControl.waiver.expiresAt, 'relative')}
            </p>
          </div>
        </BracketFrame>
      {/if}
    {/if}
    <div slot="footer" class="drawer-actions">
      <Button variant="secondary" on:click={closeDrawer}>{commonCopy.actions.close}</Button>
      {#if drawerControl && canDo('verification.trigger')}
        <Button variant="primary" loading={triggeringVerification} on:click={runVerification}>
          {complianceCopy.controls.runVerification}
        </Button>
      {/if}
    </div>
  </Drawer>

  <!-- ===================== Bundle preview modal ===================== -->
  <Modal
    bind:open={previewOpen}
    title={complianceCopy.bundle.previewTitle}
    size="lg"
    cancelText={commonCopy.actions.close}
    confirmText={complianceCopy.bundle.share}
    loading={bundleBusy}
    disabled={previewBusy || !previewManifest}
    onConfirm={() => generateBundle(true)}
  >
    {#if previewBusy}
      <p class="text-sm text-text-tertiary">{commonCopy.loading.default}…</p>
    {:else if previewManifest}
      <p class="text-sm text-text-secondary">{complianceCopy.bundle.previewBody}</p>
      <dl class="drawer-kv" style="margin-top: 12px;">
        <dt>Cluster</dt>
        <dd>{cluster.name}</dd>
        <dt>Framework</dt>
        <dd>{frameworkLabel(previewManifest.framework)}</dd>
        <dt>Period</dt>
        <dd>{previewManifest.period}</dd>
        <dt>Total size</dt>
        <dd>{formatBytes(previewManifest.totalSizeBytes)}</dd>
        <dt>Manifest hash</dt>
        <dd><TechBadge value={previewManifest.manifestHash} /></dd>
      </dl>
      <h4 class="drawer-h4">Contents</h4>
      <ul class="evidence-list">
        {#each previewManifest.contents as f (f.path)}
          <li class="evidence-row">
            <TechBadge value={f.path} />
            <span class="text-xs text-text-tertiary">{formatBytes(f.sizeBytes)}</span>
            <span class="evidence-hash text-xs text-text-tertiary">{f.sha256.slice(0, 18)}…</span>
          </li>
        {/each}
      </ul>
    {/if}
  </Modal>

  <!-- ===================== Waive modal ===================== -->
  <Modal
    bind:open={waiveOpen}
    title={complianceCopy.gaps.waiveTitle}
    confirmText={complianceCopy.gaps.waiveSubmit}
    loading={waiveBusy}
    onConfirm={submitWaive}
  >
    {#if waiveTarget}
      <p class="text-sm text-text-secondary">{waiveTarget.title}</p>
      <p class="text-xs text-text-tertiary" style="margin-top: 4px;">
        Control {waiveTarget.controlId} · cluster {cluster.name} · severity {waiveTarget.severity}
      </p>
      <div class="form" style="margin-top: 12px; display: flex; flex-direction: column; gap: 12px;">
        <Input
          label={complianceCopy.gaps.waiveReason}
          bind:value={waiveReason}
          placeholder="Why is this gap acceptable for this cluster?"
          required
        />
        <Input label={complianceCopy.gaps.waiveExpires} type="number" bind:value={waiveDays} />
      </div>
    {/if}
  </Modal>
{/if}

<style>
  /* ============== Continuous-controls strip ============== */
  .strip {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 12px;
    margin-bottom: 16px;
    padding: 8px 12px;
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-default);
    background: var(--bg-surface);
  }
  .strip-pill {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-family: var(--font-mono);
    font-size: var(--text-xs);
    color: var(--text-secondary);
  }
  .strip-pill.ok {
    color: var(--success);
  }
  .strip-pill.warn {
    color: var(--warning);
  }
  .strip-pill.fail {
    color: var(--danger);
  }
  .strip-meta {
    margin-left: auto;
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-size: var(--text-xs);
    color: var(--text-tertiary);
    font-family: var(--font-mono);
  }
  .strip-refresh {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 22px;
    height: 22px;
    padding: 0;
    background: transparent;
    border: 1px solid var(--border-default);
    border-radius: 3px;
    color: var(--text-secondary);
    cursor: pointer;
    transition:
      color 120ms ease,
      border-color 120ms ease,
      background 120ms ease;
  }
  .strip-refresh:hover:not(:disabled) {
    color: var(--text-primary);
    background: var(--bg-surface-2);
  }
  .strip-refresh:disabled {
    opacity: 0.5;
    cursor: not-allowed;
  }
  .strip-refresh :global(.spinning) {
    animation: spin 800ms linear infinite;
  }
  @keyframes spin {
    to {
      transform: rotate(360deg);
    }
  }
  .dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    display: inline-block;
  }
  .dot-ok {
    background: var(--success);
    box-shadow: 0 0 6px var(--success);
  }
  .dot-warn {
    background: var(--warning);
    box-shadow: 0 0 6px var(--warning);
  }
  .dot-fail {
    background: var(--danger);
    box-shadow: 0 0 6px var(--danger);
  }

  /* ============== Tabs ============== */
  .tabs {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 4px;
    margin-bottom: 16px;
  }
  .tab {
    background: transparent;
    border: 1px solid var(--border-default);
    color: var(--text-secondary);
    padding: 4px 12px;
    border-radius: var(--radius-sm);
    cursor: pointer;
    font-family: var(--font-mono);
    font-size: var(--text-xs);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .tab:hover {
    color: var(--text-primary);
    background: var(--bg-surface-2);
  }
  .tab.active {
    color: var(--accent);
    border-color: var(--accent-dim);
    background: rgba(255, 85, 68, 0.06);
  }

  /* ============== Hero ============== */
  .hero {
    display: grid;
    grid-template-columns: 2fr 1fr 1fr 1fr 1fr;
    gap: 16px;
    margin-bottom: 24px;
  }
  @media (max-width: 1280px) {
    .hero {
      grid-template-columns: 2fr 1fr 1fr;
    }
  }
  @media (max-width: 900px) {
    .hero {
      grid-template-columns: 1fr 1fr;
    }
  }
  .readiness {
    display: flex;
    flex-direction: column;
    gap: 10px;
  }
  .readiness-head {
    display: flex;
    justify-content: space-between;
    align-items: baseline;
  }
  .readiness-meta {
    font-size: var(--text-xs);
    color: var(--text-tertiary);
    font-family: var(--font-mono);
  }
  .readiness-row {
    display: flex;
    align-items: center;
    gap: 16px;
  }
  .readiness-value {
    font-family: var(--font-mono);
    font-size: 56px;
    line-height: 1;
    font-weight: 600;
    letter-spacing: -0.02em;
    color: var(--text-primary);
  }
  .readiness-value.good {
    color: var(--success);
  }
  .readiness-value.warn {
    color: var(--warning);
  }
  .readiness-value.bad {
    color: var(--danger);
  }
  .readiness-unit {
    font-size: 24px;
    color: var(--text-tertiary);
    margin-left: 4px;
    font-weight: 400;
  }
  .spark {
    flex: 1;
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .spark svg {
    width: 100%;
    height: 36px;
  }
  .spark-line {
    fill: none;
    stroke: var(--accent);
    stroke-width: 1.5;
    stroke-linejoin: round;
    stroke-linecap: round;
  }
  .readiness-bar {
    display: flex;
    height: 4px;
    border-radius: 2px;
    overflow: hidden;
    background: var(--bg-surface-2);
  }
  .bar-pass {
    background: var(--success);
  }
  .bar-warn {
    background: var(--warning);
  }
  .bar-fail {
    background: var(--danger);
  }
  .readiness-counts {
    font-family: var(--font-mono);
  }

  /* ============== Controls grid ============== */
  .control-grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(320px, 1fr));
    gap: 12px;
  }
  .control {
    display: flex;
    flex-direction: column;
    gap: 8px;
    text-align: left;
  }
  .control-head {
    display: flex;
    justify-content: space-between;
    align-items: center;
  }
  .control-id {
    font-family: var(--font-mono);
    color: var(--accent);
    font-size: var(--text-md);
    font-weight: 500;
  }
  .control-title {
    font-weight: 500;
    margin: 0;
  }
  .control-foot {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
    margin-top: 4px;
    align-items: center;
  }
  .freshness {
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    padding: 1px 6px;
    border-radius: var(--radius-sm);
    font-family: var(--font-mono);
    border: 1px solid currentColor;
    background: rgba(255, 255, 255, 0.02);
  }
  .freshness-fresh {
    color: var(--success);
  }
  .freshness-aging {
    color: var(--info);
  }
  .freshness-stale {
    color: var(--warning);
  }
  .freshness-expired {
    color: var(--danger);
  }
  .waiver-tag {
    font-size: 10px;
    padding: 1px 6px;
    border-radius: var(--radius-sm);
    color: var(--info);
    border: 1px solid var(--info);
    background: rgba(59, 130, 246, 0.06);
    font-family: var(--font-mono);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .diverged-tag {
    font-size: 10px;
    padding: 1px 6px;
    border-radius: var(--radius-sm);
    color: var(--accent);
    border: 1px dashed var(--accent-dim);
    font-family: var(--font-mono);
    text-transform: uppercase;
    letter-spacing: 0.05em;
    cursor: help;
  }

  /* ============== Gap table ============== */
  .gap-table-wrap {
    overflow-x: auto;
  }
  .gap-table {
    width: 100%;
    border-collapse: collapse;
    font-size: var(--text-sm);
  }
  .gap-table thead th {
    text-align: left;
    font-weight: 500;
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.08em;
    color: var(--text-tertiary);
    padding: 6px 12px 8px;
    border-bottom: 1px solid var(--border-subtle);
  }
  .gap-table tbody td {
    padding: 10px 12px;
    border-bottom: 1px solid var(--border-subtle);
    vertical-align: middle;
  }
  .gap-table tbody tr.waived td {
    opacity: 0.6;
  }
  .gap-table tbody tr.snoozed td {
    opacity: 0.7;
  }
  .gap-actions {
    text-align: right;
    width: 1px;
    white-space: nowrap;
  }
  .row-actions {
    display: inline-flex;
    gap: 6px;
    justify-content: flex-end;
  }
  .severity {
    display: inline-block;
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.06em;
    padding: 2px 8px;
    border-radius: var(--radius-sm);
    font-family: var(--font-mono);
    font-weight: 600;
    border: 1px solid currentColor;
  }
  .synthetic-tag {
    display: inline-block;
    margin-left: 6px;
    font-size: 9px;
    text-transform: uppercase;
    letter-spacing: 0.06em;
    padding: 1px 5px;
    border-radius: var(--radius-sm);
    color: var(--text-tertiary);
    border: 1px dashed var(--border-default);
    vertical-align: middle;
  }
  .severity.sev-critical {
    color: var(--danger);
  }
  .severity.sev-high {
    color: var(--warning);
  }
  .severity.sev-medium {
    color: var(--info);
  }
  .severity.sev-low {
    color: var(--text-tertiary);
  }

  /* ============== History bars ============== */
  .history {
    display: flex;
    flex-direction: column;
    gap: 6px;
  }
  .history-bars {
    display: flex;
    align-items: flex-end;
    gap: 2px;
    height: 80px;
  }
  .hbar {
    flex: 1;
    display: flex;
    flex-direction: column-reverse;
    height: 100%;
    background: var(--bg-surface-2);
    border-radius: 1px;
    overflow: hidden;
    cursor: help;
  }
  .hbar-pass {
    background: var(--success);
    width: 100%;
  }
  .hbar-warn {
    background: var(--warning);
    width: 100%;
  }
  .hbar-fail {
    background: var(--danger);
    width: 100%;
  }
  .history-axis {
    display: flex;
    justify-content: space-between;
    font-family: var(--font-mono);
  }

  /* ============== Ticker ============== */
  .ticker {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    font-family: var(--font-mono);
    font-size: var(--text-xs);
  }
  .ticker-row {
    display: grid;
    grid-template-columns: 96px 160px 200px 1fr;
    gap: 12px;
    padding: 6px 8px;
    border-bottom: 1px solid var(--border-subtle);
    align-items: center;
  }
  .ticker-row:last-child {
    border-bottom: 0;
  }
  .ticker-ts {
    color: var(--text-tertiary);
  }
  .ticker-kind {
    text-transform: uppercase;
    letter-spacing: 0.04em;
    font-weight: 600;
  }
  .ticker-row.tk-good .ticker-kind {
    color: var(--success);
  }
  .ticker-row.tk-bad .ticker-kind {
    color: var(--danger);
  }
  .ticker-row.tk-neutral .ticker-kind {
    color: var(--info);
  }
  .ticker-msg {
    color: var(--text-primary);
  }

  /* ============== Attestations table ============== */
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
  .att-table {
    width: 100%;
    border-collapse: collapse;
    font-size: var(--text-sm);
  }
  .att-table thead th {
    text-align: left;
    font-weight: 500;
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.08em;
    color: var(--text-tertiary);
    padding: 6px 12px 8px;
    border-bottom: 1px solid var(--border-subtle);
  }
  .att-table tbody td {
    padding: 10px 12px;
    border-bottom: 1px solid var(--border-subtle);
    vertical-align: middle;
  }
  .t-actions {
    text-align: right;
    white-space: nowrap;
    width: 1px;
  }

  /* ============== Bundle row ============== */
  .bundle {
    display: flex;
    align-items: end;
    gap: 16px;
    flex-wrap: wrap;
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
    border-radius: var(--radius-default);
    font-family: var(--font-mono);
    font-size: var(--text-sm);
  }

  /* ============== Drawer content ============== */
  .drawer-head {
    display: flex;
    justify-content: space-between;
    align-items: center;
    margin-bottom: 8px;
  }
  .drawer-title {
    font-size: var(--text-md);
    font-weight: 500;
    margin: 0 0 6px;
  }
  .drawer-h4 {
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.08em;
    color: var(--text-tertiary);
    margin: 16px 0 6px;
    font-weight: 500;
  }
  .drawer-kv {
    display: grid;
    grid-template-columns: 130px 1fr;
    gap: 4px 12px;
    margin: 12px 0 0;
    font-size: var(--text-sm);
  }
  .drawer-kv dt {
    color: var(--text-tertiary);
    font-size: var(--text-xs);
  }
  .drawer-kv dd {
    margin: 0;
    color: var(--text-primary);
  }
  .evidence-list {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .evidence-row {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 4px 0;
    font-size: var(--text-xs);
  }
  .evidence-label {
    flex: 1;
    color: var(--text-secondary);
  }
  .evidence-hash {
    font-family: var(--font-mono);
  }
  .also-list {
    display: flex;
    flex-wrap: wrap;
    gap: 4px;
  }
  .waiver-box {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .drawer-actions {
    display: flex;
    justify-content: flex-end;
    gap: 8px;
  }
</style>
