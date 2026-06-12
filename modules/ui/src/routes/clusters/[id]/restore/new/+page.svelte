<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { page } from '$app/stores';
  import { goto } from '$app/navigation';
  import { onDestroy, onMount } from 'svelte';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import Button from '$lib/components/Button.svelte';
  import Input from '$lib/components/Input.svelte';
  import Modal from '$lib/components/Modal.svelte';
  import LogStream from '$lib/components/LogStream.svelte';
  import PsqlShell from '$lib/components/PsqlShell.svelte';
  import RestoreTargetTimeline from '$lib/components/RestoreTargetTimeline.svelte';
  import { apiClient } from '$lib/api';
  import { events } from '$lib/stores/events';
  import { clustersStore, ensureClustersLoaded } from '$lib/stores/clusters';
  import { canDo } from '$lib/auth/rbac';
  import { restoresCopy } from '$lib/copy/restores';
  import { commonCopy } from '$lib/copy/common';
  import { session } from '$lib/auth/session';
  import { toasts } from '$lib/stores/toasts';
  import { formatBytes, formatDate, formatDuration } from '$lib/format';
  import { estimateRestore } from '$lib/restore/estimate';
  import type {
    BackupRun,
    ClusterRestoreMode,
    RestoreIntent,
    RestorePoint,
    RestoreRun,
    RestoreTargetType,
    SandboxDriver,
  } from '$lib/domain';

  $: cid = $page.params.id ?? '';

  type Phase = 'intent' | 'target' | 'plan' | 'authorize' | 'execute' | 'outcome';

  let phase: Phase = 'intent';
  let intent: RestoreIntent = 'sandbox';
  let clusterMode: ClusterRestoreMode = 'drill';
  let targetType: RestoreTargetType = 'latest';
  let targetLsn = '';
  let targetTime = '';
  let targetName = '';
  let sandboxDriver: SandboxDriver = 'docker';
  let recoveredTables: string[] = [];
  let tableInput = '';
  let verbatim = '';
  // Free-form reason — required by the backend for any intent other
  // than sandbox. The Plan phase exposes a textarea bound to this when
  // the active intent demands it.
  let reason = '';
  let runId: string | null = null;
  let starting = false;
  let aborting = false;
  let copyingBack = false;
  // Copy-back overwrites production, so it routes through a destructive
  // confirmation modal (verbatim = cluster name) instead of firing on click.
  let showCopyBackConfirm = false;

  // Upgrade-test wizard inputs (sandbox intent only). Toggling on
  // reveals a target-version dropdown + method picker; the run is then
  // sent with `targetPgVersion` set, which makes the backend run the
  // dump-and-load pipeline against a fresh target sandbox.
  let upgradeTestEnabled = false;
  let targetPgVersion = '17';
  let upgradeMethod: 'dump-restore' | 'pg_upgrade' = 'dump-restore';
  let acknowledgeMissingExtensions = false;
  // Hard-coded for now; phase 2 can replace this with a server-supplied
  // catalog (filtered by what the agent reports it supports).
  const supportedPgVersions = ['14', '15', '16', '17', '18'];
  // Browse modal state — populated on demand from the sandbox-tables API.
  let browseOpen = false;
  let browseLoading = false;
  let browseTables: Array<{ schema: string; name: string; rowCount: number; sizeBytes: number }> =
    [];
  let browseFilter = '';
  // psql shell modal — same widget shipped on the restore detail page.
  let shellOpen = false;
  // `run` used to be derived from $fixtures.restoreRuns, which is empty in
  // HTTP mode — the wizard appeared to stall on "execute" because the
  // {#if run} body never rendered. Now we store the API response directly
  // and refresh from the backend on SSE progress events.
  let run: RestoreRun | null = null;
  let pollTimer: ReturnType<typeof setInterval> | null = null;

  // Cluster-scoped data backing the timeline + estimate. Used to come from
  // $fixtures, which is empty in HTTP mode — the timeline rendered with no
  // backup or restore-point markers. Fetched from the API on mount instead.
  let clusterBackups: BackupRun[] = [];
  let clusterRPs: RestorePoint[] = [];

  $: cluster = $clustersStore.find((c) => c.id === cid) ?? null;

  // ---- URL pre-fill ------------------------------------------------------
  // The phase the wizard lands on depends on how much context the caller
  // already nailed down:
  //   - target only       → land on `target` (let the user pick intent later? no — when
  //                         a target is set without intent, the user came from a generic
  //                         link; show the target phase so they can confirm and step forward).
  //   - intent + target   → land on `plan` (e.g. RP card "Explore" / "Diff" — both intent
  //                         and target are implicit, no point asking again).
  //   - nothing           → `intent` (default, full wizard).
  onMount(() => {
    const u = $page.url.searchParams;
    const i = u.get('intent');
    const intentSet = i === 'sandbox' || i === 'recover-data' || i === 'restore-cluster';
    if (intentSet) intent = i as RestoreIntent;
    const cm = u.get('clusterMode');
    if (cm === 'drill' || cm === 'real') clusterMode = cm;
    const lsn = u.get('targetLsn');
    if (lsn) {
      targetLsn = lsn;
      targetType = 'lsn';
    }
    const t = u.get('targetTime');
    if (t) {
      targetTime = t;
      targetType = 'time';
    }
    const n = u.get('targetName');
    if (n) {
      targetName = n;
      targetType = 'name';
    }
    const targetSet = Boolean(lsn || t || n);
    // recover-data still needs the operator to enter the table list, which
    // only exists on the `target` phase — never skip past it for that intent
    // even when the caller pre-filled both intent and target.
    if (intentSet && targetSet && intent !== 'recover-data') phase = 'plan';
    else if (intentSet && intent === 'recover-data') phase = 'target';
    else if (targetSet) phase = 'target';

    // Hydrate the timeline data — backups + restore points scoped to this
    // cluster. Failure leaves the lists empty (timeline draws an empty
    // axis), which is the same as the no-backups-yet case.
    if (cid) {
      void apiClient.backups
        .list(cid)
        .then((b) => (clusterBackups = b))
        .catch(() => (clusterBackups = []));
      void apiClient.restorePoints
        .list(cid)
        .then((rps) => (clusterRPs = rps))
        .catch(() => (clusterRPs = []));
    }
  });

  // ---- Live wizard derivations ------------------------------------------
  $: latestSuccess = clusterBackups
    .filter((b) => b.type === 'full' && b.status === 'success' && b.completedAt)
    .sort((a, b) => (b.completedAt ?? '').localeCompare(a.completedAt ?? ''))[0];
  // `parseTargetTime` returns NaN for partial / malformed input. Without
  // the NaN guard, NaN propagates into the timeline component's clamp and
  // eventually into a NaN pixel value that throws — which is the crash
  // the operator sees while typing in the precise-time field.
  $: parsedTargetTime = targetTime ? new Date(targetTime).getTime() : NaN;
  $: targetTimeValid =
    targetTime === '' || (!Number.isNaN(parsedTargetTime) && parsedTargetTime > 0);
  $: targetMs =
    targetType === 'time' && targetTime && !Number.isNaN(parsedTargetTime)
      ? parsedTargetTime
      : targetType === 'name'
        ? new Date(
            clusterRPs.find((rp) => rp.name === targetName)?.createdAt ?? Date.now(),
          ).getTime()
        : targetType === 'latest'
          ? new Date(latestSuccess?.completedAt ?? Date.now()).getTime()
          : Date.now();
  $: estimate = cluster
    ? estimateRestore({
        cluster,
        backups: clusterBackups,
        intent,
        targetType,
        targetLsn: targetLsn || null,
        targetTime: targetTime || null,
      })
    : null;

  $: requiresDualApproval = intent === 'restore-cluster' && clusterMode === 'real';
  $: rbacOk = canRunIntent(intent, clusterMode);
  // Inlined IIFE so Svelte tracks every referenced reactive (clusterRPs in
  // particular — a function call would obscure the dep graph and the summary
  // would stay stuck on the technical RP name).
  $: targetSummary = (() => {
    if (targetType === 'latest')
      return latestSuccess?.completedAt
        ? `Latest verified backup · ${formatDate(latestSuccess.completedAt, 'datetime')}`
        : 'Latest verified backup';
    if (targetType === 'time') return targetTime || '—';
    if (targetType === 'lsn') return targetLsn || '—';
    if (targetType === 'name') {
      const rp = clusterRPs.find((r) => r.name === targetName);
      if (!rp) return targetName || '—';
      return `${rp.displayName} · ${formatDate(rp.createdAt, 'datetime')} · LSN ${rp.lsn}`;
    }
    return '—';
  })();
  $: intentSummary = intent === 'restore-cluster' ? `restore-cluster · ${clusterMode}` : intent;

  function canRunIntent(i: RestoreIntent, m: ClusterRestoreMode): boolean {
    if (i === 'sandbox') return canDo('restore.sandbox');
    if (i === 'recover-data') return canDo('restore.recover-data');
    return m === 'real' ? canDo('restore.cluster.real') : canDo('restore.cluster.drill');
  }

  // ---- Live progress ----------------------------------------------------
  // Backend fans out via SSE — we subscribe to restore.* and re-fetch the
  // run row to refresh stages/status. A 2s poll runs as a fallback because
  // SSE delivery isn't load-bearing (network blips, disabled middleware).
  let unsubSseProgress: (() => void) | null = null;
  let unsubSseCompleted: (() => void) | null = null;
  let unsubSseFailed: (() => void) | null = null;

  async function refreshRun(): Promise<void> {
    if (!runId) return;
    const fresh = await apiClient.restores.get(runId).catch(() => null);
    if (!fresh) return;
    run = fresh;
    if (fresh.status === 'success' || fresh.status === 'failed' || fresh.status === 'aborted') {
      phase = 'outcome';
      if (pollTimer) {
        clearInterval(pollTimer);
        pollTimer = null;
      }
      if (fresh.status === 'aborted') toasts.info(`Restore ${runId} aborted`);
      else if (fresh.status === 'failed') toasts.error(`Restore ${runId} failed`);
      else toasts.success(`Restore ${runId} completed`);
    }
  }

  onMount(() => {
    void ensureClustersLoaded();
    const onAny = (data: Record<string, unknown>) => {
      // Match this run only — backend fans out events for every restore.
      if (data.id !== runId) return;
      void refreshRun();
    };
    unsubSseProgress = events.on('restore.progress', onAny);
    unsubSseCompleted = events.on('restore.completed', onAny);
    unsubSseFailed = events.on('restore.failed', onAny);
  });
  onDestroy(() => {
    unsubSseProgress?.();
    unsubSseCompleted?.();
    unsubSseFailed?.();
    if (pollTimer) clearInterval(pollTimer);
  });

  // ---- Phase transitions -------------------------------------------------
  function setIntent(i: RestoreIntent, mode?: ClusterRestoreMode) {
    intent = i;
    if (mode) clusterMode = mode;
    if (i === 'restore-cluster' && !mode) clusterMode = 'drill';
    phase = 'target';
  }
  function gotoPlan() {
    phase = 'plan';
  }
  function backFrom(p: Phase) {
    if (p === 'target') phase = 'intent';
    else if (p === 'plan') phase = 'target';
    else if (p === 'authorize') phase = 'plan';
  }

  async function execute() {
    // `cluster` resolves from $fixtures.clusters which is empty in HTTP
    // mode — guarding on it would silently swallow the click. The cluster
    // id (cid) from the URL is all the backend needs.
    if (!cid) return;
    // Backend rejects non-sandbox intents without a reason — surface
    // that as a UI validation error before the network round-trip so
    // the operator gets a clear inline hint.
    if (intent !== 'sandbox' && !reason.trim()) {
      toasts.error('Reason is required for ' + intent + ' restores.');
      return;
    }
    starting = true;
    try {
      const r = await apiClient.restores.start({
        clusterId: cid,
        intent,
        ...(intent === 'restore-cluster' ? { clusterMode } : {}),
        targetType,
        ...(targetLsn ? { targetLsn } : {}),
        ...(targetTime ? { targetTime } : {}),
        ...(targetName ? { targetName } : {}),
        recoveredTables,
        reason: reason.trim(),
        // Upgrade-test inputs apply only to sandbox runs and only when
        // the operator opted in. The handler 422s if these arrive on a
        // non-sandbox intent — keep them off the wire otherwise.
        ...(intent === 'sandbox' && upgradeTestEnabled
          ? {
              targetPgVersion,
              upgradeMethod,
              acknowledgeMissingExtensions,
            }
          : {}),
      });
      runId = r.id;
      run = r;
      phase = r.status === 'awaiting-approval' ? 'authorize' : 'execute';
      if (r.status === 'awaiting-approval') {
        toasts.info(restoresCopy.approval.requestSent);
      }
      // Poll every 2s as a fallback to SSE — covers blips and gives the
      // execute view live stage transitions even when the bus is quiet.
      if (!pollTimer) {
        pollTimer = setInterval(() => {
          void refreshRun();
        }, 2000);
      }
    } catch (e) {
      toasts.error(`Start failed: ${(e as Error).message ?? e}`);
    } finally {
      starting = false;
    }
  }

  async function approveRun() {
    if (!runId) return;
    const me = $session;
    const actor = me?.email ?? 'admin@example.com';
    const r = await apiClient.restores.approve(runId, { actor });
    if (r.ok) {
      toasts.success(restoresCopy.approval.granted);
      phase = 'execute';
    } else {
      toasts.error(r.reason ?? 'Approval failed');
    }
  }

  async function cancelRun() {
    if (!runId) return;
    const r = await apiClient.restores.cancel(runId);
    if (r.ok) {
      toasts.info(restoresCopy.approval.cancelled);
      goto(`/clusters/${cid}/restore-points`);
    } else {
      toasts.error(r.reason ?? 'Cancel failed');
    }
  }

  async function abortRun() {
    if (!runId) return;
    aborting = true;
    try {
      const r = await apiClient.restores.abort(runId);
      if (!r.ok) toasts.error(r.reason ?? 'Abort failed');
    } finally {
      aborting = false;
    }
  }

  function addTable() {
    const v = tableInput.trim();
    if (!v || recoveredTables.includes(v)) {
      tableInput = '';
      return;
    }
    recoveredTables = [...recoveredTables, v];
    tableInput = '';
  }
  function removeTable(t: string) {
    recoveredTables = recoveredTables.filter((x) => x !== t);
  }

  async function openBrowse() {
    if (!runId) return;
    browseOpen = true;
    browseLoading = true;
    browseFilter = '';
    try {
      browseTables = await apiClient.restores.listSandboxTables(runId);
    } catch (e) {
      toasts.error(`Browse failed: ${(e as Error).message ?? e}`);
      browseTables = [];
    } finally {
      browseLoading = false;
    }
  }

  function exportTableSql(qualified: string) {
    if (!runId) return;
    // The browser navigates to the URL; the backend sets
    // Content-Disposition: attachment so it downloads instead of rendering.
    const url = apiClient.restores.sandboxTableSqlURL(runId, qualified);
    const a = document.createElement('a');
    a.href = url;
    a.rel = 'noopener';
    a.click();
  }

  async function copyBack() {
    if (!runId) return;
    const me = $session;
    copyingBack = true;
    try {
      const r = await apiClient.restores.copyBack(runId, {
        actor: me?.email ?? 'admin@example.com',
        tables: recoveredTables,
        verbatim: cluster?.name ?? cid,
      });
      if (!r.ok) {
        toasts.error(r.reason ?? 'Copy-back failed');
      } else {
        toasts.success(restoresCopy.outcome.copyBackDone);
        showCopyBackConfirm = false;
      }
    } finally {
      copyingBack = false;
    }
  }

  // Show the Authorize step only for the approval-gated flow this
  // wizard exposes: restore-cluster:real. recover-data and
  // restore-cluster:drill skip the step — table-level COPY back is
  // reversible and drill mode is sandbox-only, so the audit reason
  // captured on the Plan phase is enough. Emergency restores live on
  // a separate path and don't go through this wizard.
  $: showsAuthorize = intent === 'restore-cluster' && clusterMode === 'real';
  $: phases = [
    { id: 'intent', label: restoresCopy.phases.intent },
    { id: 'target', label: restoresCopy.phases.target },
    { id: 'plan', label: restoresCopy.phases.plan },
    ...(showsAuthorize ? [{ id: 'authorize', label: restoresCopy.phases.authorize }] : []),
    { id: 'execute', label: restoresCopy.phases.execute },
    { id: 'outcome', label: restoresCopy.phases.outcome },
  ] as const;

  $: phaseIndex = phases.findIndex((p) => p.id === phase);

  function reversibilityClass(i: RestoreIntent, m: ClusterRestoreMode): string {
    if (i === 'sandbox') return 'rev-green';
    if (i === 'recover-data') return 'rev-yellow';
    return m === 'real' ? 'rev-red' : 'rev-green';
  }

  function reversibilityLabel(i: RestoreIntent, m: ClusterRestoreMode): string {
    if (i === 'sandbox') return 'Fully reversible · auto-expires';
    if (i === 'recover-data') return 'Scoped impact · 2-step audit';
    return m === 'real' ? 'Replaces production · approval required' : 'Isolated cluster · drill';
  }

  function onTimelineSelect(ev: CustomEvent<{ iso: string; ms: number }>): void {
    targetTime = ev.detail.iso;
    if (targetType !== 'time') targetType = 'time';
  }

  function setTimePreset(deltaMs: number): void {
    const ms = Date.now() - deltaMs;
    targetTime = new Date(ms).toISOString();
    if (targetType !== 'time') targetType = 'time';
  }

  const CLUSTER_MODES: ClusterRestoreMode[] = ['drill', 'real'];
  const TARGET_TYPES: RestoreTargetType[] = ['latest', 'time', 'lsn', 'name'];
  const TIME_PRESETS: Array<{ label: string; deltaMs: number }> = [
    { label: 'Now', deltaMs: 0 },
    { label: '−1 h', deltaMs: 60 * 60 * 1000 },
    { label: '−6 h', deltaMs: 6 * 60 * 60 * 1000 },
    { label: '−1 d', deltaMs: 24 * 60 * 60 * 1000 },
    { label: '−7 d', deltaMs: 7 * 24 * 60 * 60 * 1000 },
  ];
</script>

<section class="wizard">
  <header class="wizard-head">
    <div class="head-top">
      <h2 class="title text-accent">
        Restore wizard · <span class="cluster">{cluster?.name ?? cid}</span>
      </h2>
      <span class={`reversibility ${reversibilityClass(intent, clusterMode)}`}>
        {reversibilityLabel(intent, clusterMode)}
      </span>
    </div>
    <div class="head-chips">
      <span class="chip">
        <span class="chip-key">intent</span>
        <span class="chip-val">{intentSummary}</span>
      </span>
      <span class="chip">
        <span class="chip-key">target</span>
        <span class="chip-val">{targetSummary}</span>
      </span>
      {#if estimate}
        <span class="chip">
          <span class="chip-key">est. duration</span>
          <span class="chip-val">~{formatDuration(estimate.seconds)}</span>
        </span>
        <span class="chip">
          <span class="chip-key">RPO loss</span>
          <span class="chip-val">{formatDuration(Math.max(0, estimate.rpoSeconds))}</span>
        </span>
      {/if}
    </div>
    <ol class="phases">
      {#each phases as p, i (p.id)}
        <li class:active={p.id === phase} class:done={i < phaseIndex}>
          <span class="phase-num">{i + 1}</span>
          <span class="phase-label">{p.label}</span>
        </li>
      {/each}
    </ol>
  </header>

  <BracketFrame padding="lg">
    <div class="phase-body">
      {#if phase === 'intent'}
        <p class="phase-help">
          Pick the intent that matches what you want to do. The wizard adapts the rest of the flow
          accordingly.
        </p>
        <div class="intent-grid">
          <button
            type="button"
            class="intent-card rev-green"
            class:active={intent === 'sandbox'}
            disabled={!canDo('restore.sandbox')}
            on:click={() => setIntent('sandbox')}
          >
            <span class="intent-name">{restoresCopy.intents.sandbox.name}</span>
            <span class="intent-tagline">{restoresCopy.intents.sandbox.tagline}</span>
            <p class="intent-desc">{restoresCopy.intents.sandbox.desc}</p>
            <span class="intent-rev">🟢 {restoresCopy.intents.sandbox.reversibility}</span>
          </button>
          <button
            type="button"
            class="intent-card rev-yellow"
            class:active={intent === 'recover-data'}
            disabled={!canDo('restore.recover-data')}
            on:click={() => setIntent('recover-data')}
          >
            <span class="intent-name">{restoresCopy.intents['recover-data'].name}</span>
            <span class="intent-tagline">{restoresCopy.intents['recover-data'].tagline}</span>
            <p class="intent-desc">{restoresCopy.intents['recover-data'].desc}</p>
            <span class="intent-rev">🟡 {restoresCopy.intents['recover-data'].reversibility}</span>
          </button>
          <button
            type="button"
            class="intent-card rev-red"
            class:active={intent === 'restore-cluster'}
            disabled={!canDo('restore.cluster.drill') && !canDo('restore.cluster.real')}
            on:click={() => setIntent('restore-cluster')}
          >
            <span class="intent-name">{restoresCopy.intents['restore-cluster'].name}</span>
            <span class="intent-tagline">{restoresCopy.intents['restore-cluster'].tagline}</span>
            <p class="intent-desc">{restoresCopy.intents['restore-cluster'].desc}</p>
            <span class="intent-rev"
              >🔴 {restoresCopy.intents['restore-cluster'].reversibility}</span
            >
          </button>
        </div>
      {:else if phase === 'target'}
        {#if intent === 'restore-cluster'}
          <fieldset class="cluster-mode">
            <legend class="phase-help">Cluster restore mode</legend>
            {#each CLUSTER_MODES as m (m)}
              <label class={`cm-option ${m === 'real' ? 'rev-red' : 'rev-green'}`}>
                <input
                  type="radio"
                  bind:group={clusterMode}
                  value={m}
                  disabled={m === 'real'
                    ? !canDo('restore.cluster.real')
                    : !canDo('restore.cluster.drill')}
                />
                <span class="cm-name">{restoresCopy.clusterModes[m].name}</span>
                <span class="cm-desc">{restoresCopy.clusterModes[m].desc}</span>
              </label>
            {/each}
          </fieldset>
        {/if}

        <fieldset class="targets">
          <legend class="phase-help">Target selection</legend>
          {#each TARGET_TYPES as t (t)}
            <label class="target-option">
              <input type="radio" bind:group={targetType} value={t} />
              <span class="target-name">{restoresCopy.targetTypes[t].name}</span>
              <span class="target-desc">{restoresCopy.targetTypes[t].desc}</span>
            </label>
          {/each}
        </fieldset>

        {#if targetType === 'time'}
          <div class="time-picker" aria-label="Pick target time">
            <div class="time-presets" role="group" aria-label="Quick presets">
              {#each TIME_PRESETS as p (p.label)}
                <button type="button" class="preset-btn" on:click={() => setTimePreset(p.deltaMs)}
                  >{p.label}</button
                >
              {/each}
            </div>
            <RestoreTargetTimeline
              backups={clusterBackups}
              restorePoints={clusterRPs}
              rangeDays={7}
              {targetMs}
              interactive
              on:selectTime={onTimelineSelect}
            />
            <div class="time-precise" class:invalid={!targetTimeValid}>
              <span class="time-precise-label">precise ISO 8601</span>
              <input
                type="text"
                class="time-precise-input"
                bind:value={targetTime}
                placeholder="2026-05-01T12:30:00+02:00"
                aria-label="Target time (ISO 8601)"
                aria-invalid={!targetTimeValid}
              />
              {#if !targetTimeValid}
                <span class="time-rel time-error">invalid date — use ISO 8601</span>
              {:else if targetTime}
                <span class="time-rel">
                  {formatDate(targetTime, 'relative')}
                </span>
              {/if}
            </div>
          </div>
        {:else if targetType === 'lsn'}
          <Input
            bind:value={targetLsn}
            label={restoresCopy.fields.targetLsn}
            placeholder="0/3A8C9F00"
          />
          <RestoreTargetTimeline
            backups={clusterBackups}
            restorePoints={clusterRPs}
            rangeDays={7}
            {targetMs}
          />
        {:else if targetType === 'name'}
          <label class="row">
            <span class="text-xs text-text-secondary">Restore point</span>
            <select bind:value={targetName}>
              <option value="">— pick a restore point —</option>
              {#each clusterRPs as rp (rp.id)}
                <option value={rp.name}>{rp.displayName} ({rp.mode})</option>
              {/each}
            </select>
          </label>
          <RestoreTargetTimeline
            backups={clusterBackups}
            restorePoints={clusterRPs}
            rangeDays={7}
            {targetMs}
          />
        {:else}
          <RestoreTargetTimeline
            backups={clusterBackups}
            restorePoints={clusterRPs}
            rangeDays={7}
            {targetMs}
          />
        {/if}

        {#if intent === 'recover-data'}
          <fieldset class="tables-fs">
            <legend class="phase-help">{restoresCopy.fields.tables}</legend>
            <div class="tables-list">
              {#each recoveredTables as t (t)}
                <span class="table-chip">
                  {t}
                  <button
                    type="button"
                    class="table-x"
                    on:click={() => removeTable(t)}
                    aria-label={`Remove ${t}`}>×</button
                  >
                </span>
              {/each}
            </div>
            <div class="table-add">
              <Input
                bind:value={tableInput}
                placeholder="schema.table_name"
                ariaLabel="Add table to recover"
              />
              <Button variant="secondary" size="sm" on:click={addTable}>Add</Button>
            </div>
            <p class="phase-help">
              Add the fully-qualified table names you want to recover. They'll be available in the
              sandbox and listed in the copy-back step.
            </p>
          </fieldset>
        {/if}
      {:else if phase === 'plan'}
        <h3 class="plan-title">Plan summary</h3>
        <dl class="plan-kv">
          <dt>cluster</dt>
          <dd><TechBadge value={cluster?.name ?? cid} /></dd>
          <dt>intent</dt>
          <dd>{intentSummary}</dd>
          <dt>target</dt>
          <dd>{targetSummary}</dd>
          {#if intent !== 'restore-cluster' || clusterMode === 'drill'}
            <dt>{restoresCopy.fields.sandboxDriver}</dt>
            <dd>
              <select bind:value={sandboxDriver}>
                <option value="docker">Docker</option>
              </select>
            </dd>
          {/if}
        </dl>

        {#if intent === 'sandbox'}
          <h3 class="plan-title">Upgrade test</h3>
          <p class="phase-help">
            Restore the backup into a sandbox running a different PostgreSQL version, then run the
            dump-restore (or
            <code>pg_upgrade</code>) pipeline against it. Useful for rehearsing major-version
            upgrades against real data.
          </p>
          <label class="toggle">
            <input type="checkbox" bind:checked={upgradeTestEnabled} />
            <span>Test upgrade to a newer PostgreSQL version</span>
          </label>
          {#if upgradeTestEnabled}
            <dl class="plan-kv upgrade-kv">
              <dt>target version</dt>
              <dd>
                <select bind:value={targetPgVersion}>
                  {#each supportedPgVersions as v (v)}
                    <option value={v}>PostgreSQL {v}</option>
                  {/each}
                </select>
              </dd>
              <dt>method</dt>
              <dd>
                <select bind:value={upgradeMethod}>
                  <option value="dump-restore">pg_dumpall → psql (default)</option>
                  <option value="pg_upgrade">pg_upgrade (link mode — agent only)</option>
                </select>
              </dd>
              <dt>missing extensions</dt>
              <dd>
                <label class="toggle compact">
                  <input type="checkbox" bind:checked={acknowledgeMissingExtensions} />
                  <span>
                    Proceed even if extensions present in the source aren't available in the target
                    image
                  </span>
                </label>
              </dd>
            </dl>
            <p class="phase-help compact-help">
              Adds 4 stages to the run: <code>dump</code>,
              <code>target-provision</code>, <code>load</code>,
              <code>post-upgrade-assertions</code>. RTO is captured per stage so you get real
              upgrade-duration numbers on real data.
            </p>
          {/if}
        {/if}

        {#if estimate}
          <h3 class="plan-title">Estimate</h3>
          <dl class="plan-kv">
            <dt>{restoresCopy.fields.estimate}</dt>
            <dd>~{formatDuration(estimate.seconds)}</dd>
            <dt>fetch</dt>
            <dd>{formatBytes(estimate.fetchBytes)}</dd>
            <dt>{restoresCopy.fields.walSegments}</dt>
            <dd>{estimate.walSegments.toLocaleString('en-US')}</dd>
            <dt>{restoresCopy.fields.rpoLoss}</dt>
            <dd>{formatDuration(Math.max(0, estimate.rpoSeconds))}</dd>
            <dt>{restoresCopy.fields.diskRequired}</dt>
            <dd>{formatBytes(estimate.diskBytes)}</dd>
          </dl>
        {/if}

        <h3 class="plan-title">What will happen</h3>
        <ol class="plan-stages">
          <li>1. Fetch base backup via <code>walg backup-fetch</code></li>
          <li>2. Apply WAL segments via <code>walg wal-fetch</code> (replay until target)</li>
          <li>3. Verify restored cluster (sha256 + L1)</li>
          <li>
            4. {intent === 'restore-cluster' && clusterMode === 'real'
              ? 'Promote restored cluster over production'
              : 'Stand up a sandbox endpoint'}
          </li>
          {#if intent === 'recover-data'}
            <li>5. Manually trigger copy-back of selected tables (separate destructive step)</li>
          {/if}
        </ol>

        {#if intent !== 'sandbox'}
          <h3 class="plan-title">Reason</h3>
          <p class="phase-help">
            Required for non-sandbox restores. Goes into the audit trail and into approval requests
            for restore-cluster:real / emergency.
          </p>
          <textarea
            class="reason-input"
            bind:value={reason}
            rows="3"
            placeholder="e.g. INC-1234 — recover deleted customers"
          ></textarea>
        {/if}

        <h3 class="plan-title">Command preview</h3>
        <pre class="cmd"><code
            >walg-restore \
  --cluster {cid} \
  --target-type {targetType} \
  {targetType === 'lsn' ? `--target-lsn ${targetLsn}` : ''}{targetType === 'time'
              ? `--target-time ${targetTime}`
              : ''}{targetType === 'name' ? `--target-name ${targetName}` : ''} \
  --sandbox {intent === 'restore-cluster' && clusterMode === 'real'
              ? 'none (production)'
              : sandboxDriver} \
  --token <span class="redact">[REDACTED]</span></code
          ></pre>
      {:else if phase === 'authorize'}
        <h3 class="plan-title">Approval required</h3>
        <p class="phase-help">
          Restoring over production requires another admin to approve. Type the cluster name to
          record your authorization request.
        </p>
        {#if !runId}
          <Input
            bind:value={verbatim}
            label={restoresCopy.verbatimHint}
            placeholder={cluster?.name ?? cid}
          />
        {:else if run}
          <div class="auth-state">
            <div class="auth-line">
              <StatusDot status="warning" label="awaiting approval" />
              <span>Requested by <strong>{run.requestedBy}</strong></span>
            </div>
            <ul class="approvers">
              {#each run.approvals as a (a.approver)}
                <li>✓ {a.approver}</li>
              {/each}
              {#if run.approvals.length < 1}
                <li class="pending">○ awaiting another admin</li>
              {/if}
            </ul>
            <p class="phase-help">
              {#if run.requestedBy === ($session?.email ?? '')}
                {restoresCopy.approval.selfBlocked}
              {:else if canDo('restore.cluster.real')}
                You can grant the approval below.
              {:else}
                Only an admin can approve.
              {/if}
            </p>
          </div>
        {/if}
      {:else if phase === 'execute'}
        {#if run}
          <h3 class="plan-title">Stages</h3>
          <ul class="stages-list">
            {#each run.stages as s (s.name)}
              <li class={`stage status-${s.status}`}>
                <span class="stage-mark" aria-hidden="true">
                  {s.status === 'done'
                    ? '✓'
                    : s.status === 'running'
                      ? '▶'
                      : s.status === 'failed'
                        ? '✗'
                        : s.status === 'skipped'
                          ? '⊘'
                          : '·'}
                </span>
                <span class="stage-label">{s.label}</span>
                <span class="stage-detail">{s.detail ?? ''}</span>
                {#if s.status === 'running'}
                  <progress class="stage-progress" max="100" value={s.progress}></progress>
                {/if}
              </li>
            {/each}
          </ul>
          {#if run.status === 'running'}
            <div class="execute-actions">
              <Button
                variant="danger"
                iconLeft="x-octagon"
                loading={aborting}
                disabled={run.abortRequested}
                on:click={abortRun}
              >
                {run.abortRequested ? 'Aborting...' : restoresCopy.outcome.abort}
              </Button>
            </div>
          {/if}
          <h3 class="plan-title">Logs</h3>
          <LogStream runId={run.id} live={run.status === 'running'} height="240px" />
        {/if}
      {:else if phase === 'outcome'}
        {#if run}
          <h3 class="plan-title">{intentSummary} · {run.status}</h3>
          {#if run.status === 'success'}
            {#if intent === 'sandbox' || (intent === 'restore-cluster' && clusterMode === 'drill')}
              <div class="outcome-block sandbox-block">
                <header class="outcome-head">
                  <span class="outcome-title">{restoresCopy.outcome.sandboxReady}</span>
                  {#if run.expiresAt}
                    <span class="outcome-meta">
                      {restoresCopy.outcome.sandboxExpiry}
                      <strong>{formatDate(run.expiresAt, 'datetime')}</strong>
                    </span>
                  {/if}
                </header>
                <dl class="outcome-kv">
                  <dt>{restoresCopy.fields.psqlEndpoint}</dt>
                  <dd>
                    <TechBadge value={run.sandboxEndpoint ?? '—'} copyable />
                  </dd>
                  <dt>driver</dt>
                  <dd>{run.sandboxDriver}</dd>
                </dl>
                <div class="outcome-actions">
                  <Button variant="secondary" iconLeft="terminal-square" on:click={openBrowse}
                    >{restoresCopy.outcome.browse}</Button
                  >
                  <Button variant="secondary" iconLeft="diff" disabled
                    >{restoresCopy.outcome.diff}</Button
                  >
                  <!-- Extract = "Export table → SQL" -->
                  <Button variant="secondary" iconLeft="download" on:click={openBrowse}>
                    {restoresCopy.outcome.extract}
                  </Button>
                  <Button
                    variant="secondary"
                    iconLeft="square-terminal"
                    on:click={() => (shellOpen = true)}
                  >
                    psql shell (read-only)
                  </Button>
                </div>
              </div>
            {:else if intent === 'recover-data'}
              <div class="outcome-block recover-block">
                <header class="outcome-head">
                  <span class="outcome-title">Sandbox restored — review then copy back</span>
                </header>
                <p class="phase-help">
                  The selected tables are loaded in the sandbox. Verify the rows you expect, then
                  copy them back into production. Copy-back is destructive on the listed tables
                  only.
                </p>
                <dl class="outcome-kv">
                  <dt>tables</dt>
                  <dd>
                    {#each recoveredTables as t (t)}<TechBadge value={t} />{/each}
                  </dd>
                  <dt>{restoresCopy.fields.psqlEndpoint}</dt>
                  <dd>
                    <TechBadge value={run.sandboxEndpoint ?? '—'} copyable />
                  </dd>
                </dl>
                {#if run.copyBackAt}
                  <p class="text-success">
                    {restoresCopy.outcome.copyBackDone} · {formatDate(run.copyBackAt, 'datetime')}
                  </p>
                {:else}
                  <div class="outcome-actions">
                    <Button
                      variant="danger"
                      iconLeft="rotate-ccw"
                      disabled={!canDo('restore.recover-data.copy-back') ||
                        recoveredTables.length === 0}
                      loading={copyingBack}
                      on:click={() => (showCopyBackConfirm = true)}
                    >
                      {restoresCopy.outcome.copyBack}
                    </Button>
                  </div>
                {/if}
              </div>
            {:else}
              <div class="outcome-block prod-block">
                <header class="outcome-head">
                  <span class="outcome-title">Cluster restored to target</span>
                </header>
                <dl class="outcome-kv">
                  <dt>target</dt>
                  <dd>{targetSummary}</dd>
                  <dt>completed</dt>
                  <dd>{run.completedAt ? formatDate(run.completedAt, 'datetime') : '—'}</dd>
                  <dt>approvers</dt>
                  <dd>
                    {#each run.approvals as a (a.approver)}<TechBadge value={a.approver} />{/each}
                  </dd>
                </dl>
              </div>
            {/if}
          {:else if run.status === 'aborted'}
            <p class="text-warning">Restore aborted before completion. No production touch.</p>
          {:else if run.status === 'failed'}
            <p class="text-danger">Restore failed — check the logs for details.</p>
          {/if}
        {/if}
      {/if}
    </div>
  </BracketFrame>

  <footer class="footer">
    {#if phase === 'intent'}
      <span class="footer-spacer"></span>
      <Button variant="primary" disabled={!rbacOk} on:click={() => (phase = 'target')}>
        {commonCopy.actions.next}
      </Button>
    {:else if phase === 'target'}
      <Button variant="secondary" on:click={() => backFrom('target')}
        >{commonCopy.actions.back}</Button
      >
      <Button
        variant="primary"
        disabled={!rbacOk || (targetType === 'time' && !targetTimeValid)}
        on:click={gotoPlan}
      >
        {commonCopy.actions.next}
      </Button>
    {:else if phase === 'plan'}
      <Button variant="secondary" on:click={() => backFrom('plan')}
        >{commonCopy.actions.back}</Button
      >
      <Button
        variant={requiresDualApproval ? 'danger' : 'primary'}
        loading={starting}
        disabled={!rbacOk || (intent !== 'sandbox' && !reason.trim())}
        on:click={execute}
      >
        {requiresDualApproval ? 'Request authorization' : 'Start restore'}
      </Button>
    {:else if phase === 'authorize'}
      <Button variant="secondary" on:click={cancelRun}>{restoresCopy.approval.cancel}</Button>
      <Button
        variant="primary"
        disabled={!run ||
          run.requestedBy === ($session?.email ?? '') ||
          !canDo('restore.cluster.real') ||
          verbatim.trim() !== (cluster?.name ?? cid)}
        on:click={approveRun}>{restoresCopy.approval.approve}</Button
      >
    {:else if phase === 'execute'}
      <span class="footer-spacer"></span>
    {:else if phase === 'outcome'}
      <Button variant="secondary" on:click={() => goto(`/clusters/${cid}`)}>Back to cluster</Button>
      {#if run}
        {@const _runId = run.id}
        <Button
          variant="primary"
          iconLeft="external-link"
          on:click={() => goto(`/clusters/${cid}/restore/${_runId}`)}
        >
          Open restore details
        </Button>
      {/if}
    {/if}
  </footer>
</section>

<!-- Browse / Export tables in the sandbox PG -->
<Modal
  bind:open={browseOpen}
  title="Browse sandbox tables"
  size="lg"
  hideConfirm
  cancelText="Close"
>
  <div class="browse">
    <div class="browse-head">
      <Input
        bind:value={browseFilter}
        placeholder="Filter by schema or table name"
        ariaLabel="Filter tables"
      />
      <span class="browse-meta text-xs text-text-tertiary">
        Sandbox endpoint <code>{run?.sandboxEndpoint ?? '—'}</code>
      </span>
    </div>
    {#if browseLoading}
      <p class="text-sm text-text-tertiary">Loading tables…</p>
    {:else if browseTables.length === 0}
      <p class="text-sm text-text-tertiary">No tables visible in the sandbox.</p>
    {:else}
      {@const filtered = browseTables.filter(
        (t) =>
          !browseFilter ||
          (t.schema + '.' + t.name).toLowerCase().includes(browseFilter.toLowerCase()),
      )}
      <table class="browse-table">
        <thead>
          <tr>
            <th>Schema.table</th>
            <th class="num">Rows (est.)</th>
            <th class="num">Size</th>
            <th></th>
          </tr>
        </thead>
        <tbody>
          {#each filtered as t (t.schema + '.' + t.name)}
            <tr>
              <td><code>{t.schema}.{t.name}</code></td>
              <td class="num">{t.rowCount.toLocaleString('en-US')}</td>
              <td class="num">{formatBytes(t.sizeBytes)}</td>
              <td>
                <Button
                  variant="secondary"
                  size="sm"
                  iconLeft="download"
                  on:click={() => exportTableSql(`${t.schema}.${t.name}`)}
                >
                  Export → SQL
                </Button>
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
    {/if}
  </div>
</Modal>

<!-- Copy-back is destructive (TRUNCATE + repopulate on the production
     primary). Gate it behind a verbatim confirmation, matching every other
     production-mutating flow. -->
<Modal
  open={showCopyBackConfirm}
  title={restoresCopy.outcome.copyBack}
  variant="destructive"
  verbatim={cluster?.name ?? cid}
  confirmText={restoresCopy.outcome.copyBack}
  loading={copyingBack}
  onConfirm={copyBack}
  onCancel={() => (showCopyBackConfirm = false)}
>
  <p>
    This <strong>TRUNCATEs and repopulates</strong> the selected tables on the production primary of
    <strong>{cluster?.name ?? cid}</strong>. It cannot be undone.
  </p>
  {#if recoveredTables.length > 0}
    <ul class="confirm-tables">
      {#each recoveredTables as t}
        <li><code>{t}</code></li>
      {/each}
    </ul>
  {/if}
</Modal>

<PsqlShell rid={run?.id ?? ''} bind:open={shellOpen} />

<style>
  .wizard {
    display: flex;
    flex-direction: column;
    gap: 16px;
    max-width: 920px;
    padding-top: 16px;
  }
  .wizard-head {
    display: flex;
    flex-direction: column;
    gap: 12px;
  }
  .head-top {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 16px;
  }
  .title {
    margin: 0;
    font-size: var(--text-xl);
    font-weight: 500;
  }
  .cluster {
    font-family: var(--font-mono);
  }
  .reversibility {
    font-size: 11px;
    text-transform: uppercase;
    letter-spacing: 0.06em;
    padding: 3px 10px;
    border-radius: var(--radius-sm);
    font-family: var(--font-mono);
  }
  .reversibility.rev-green {
    color: var(--success);
    background: rgba(0, 200, 100, 0.08);
    border: 1px solid rgba(0, 200, 100, 0.3);
  }
  .reversibility.rev-yellow {
    color: var(--warning);
    background: rgba(255, 170, 0, 0.08);
    border: 1px solid rgba(255, 170, 0, 0.3);
  }
  .reversibility.rev-red {
    color: var(--danger);
    background: rgba(255, 85, 68, 0.08);
    border: 1px solid rgba(255, 85, 68, 0.3);
  }
  .head-chips {
    display: flex;
    gap: 8px;
    flex-wrap: wrap;
  }
  .chip {
    display: inline-flex;
    align-items: baseline;
    gap: 6px;
    padding: 4px 10px;
    background: var(--bg-base);
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-sm);
    font-size: 11px;
  }
  .chip-key {
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
    font-size: 10px;
  }
  .chip-val {
    color: var(--text-primary);
    font-family: var(--font-mono);
  }
  .phases {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    gap: 4px;
    flex-wrap: wrap;
  }
  .phases li {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    padding: 4px 10px;
    border-radius: var(--radius-sm);
    border: 1px solid var(--border-subtle);
    font-size: 11px;
    color: var(--text-tertiary);
  }
  .phase-num {
    font-family: var(--font-mono);
  }
  .phases li.active {
    color: var(--accent);
    border-color: var(--accent);
    background: rgba(255, 85, 68, 0.05);
  }
  .phases li.done {
    color: var(--text-secondary);
  }
  .phase-body {
    display: flex;
    flex-direction: column;
    gap: 16px;
  }
  .phase-help {
    color: var(--text-secondary);
    font-size: var(--text-sm);
    margin: 0;
  }
  .intent-grid {
    display: grid;
    grid-template-columns: 1fr 1fr 1fr;
    gap: 12px;
  }
  .intent-card {
    display: flex;
    flex-direction: column;
    gap: 6px;
    padding: 16px;
    text-align: left;
    background: var(--bg-base);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-default);
    cursor: pointer;
    color: inherit;
    font-family: inherit;
  }
  .intent-card:disabled {
    opacity: 0.4;
    cursor: not-allowed;
  }
  .intent-card.active.rev-green {
    border-color: var(--success);
    box-shadow: inset 0 0 0 1px var(--success);
  }
  .intent-card.active.rev-yellow {
    border-color: var(--warning);
    box-shadow: inset 0 0 0 1px var(--warning);
  }
  .intent-card.active.rev-red {
    border-color: var(--danger);
    box-shadow: inset 0 0 0 1px var(--danger);
  }
  .intent-name {
    font-size: var(--text-md);
    font-weight: 500;
    color: var(--text-primary);
  }
  .intent-tagline {
    font-size: 11px;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    color: var(--text-tertiary);
  }
  .intent-desc {
    margin: 4px 0;
    font-size: var(--text-xs);
    color: var(--text-secondary);
    line-height: 1.5;
  }
  .intent-rev {
    margin-top: auto;
    font-size: 10px;
    color: var(--text-tertiary);
  }
  .cluster-mode,
  .targets,
  .tables-fs {
    border: 0;
    padding: 0;
    margin: 0;
    display: flex;
    flex-direction: column;
    gap: 6px;
  }
  .cm-option,
  .target-option {
    display: grid;
    grid-template-columns: 18px max-content 1fr;
    gap: 8px 12px;
    align-items: center;
    padding: 10px 12px;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-sm);
    cursor: pointer;
    font-size: var(--text-sm);
    background: var(--bg-base);
  }
  .cm-option.rev-red {
    border-color: rgba(255, 85, 68, 0.4);
  }
  .cm-name,
  .target-name {
    color: var(--text-primary);
    font-weight: 500;
  }
  .cm-desc,
  .target-desc {
    color: var(--text-tertiary);
    font-size: 11px;
  }
  .row {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  select {
    background: var(--bg-base);
    border: 1px solid var(--border-default);
    color: var(--text-primary);
    padding: 6px 8px;
    font-family: var(--font-mono);
    font-size: var(--text-sm);
    border-radius: var(--radius-sm);
  }
  .time-picker {
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .time-presets {
    display: flex;
    gap: 6px;
    flex-wrap: wrap;
  }
  .preset-btn {
    background: transparent;
    border: 1px solid var(--border-default);
    color: var(--text-secondary);
    font-family: var(--font-mono);
    font-size: 11px;
    padding: 4px 10px;
    border-radius: var(--radius-sm);
    cursor: pointer;
    transition:
      color 120ms ease,
      border-color 120ms ease,
      background 120ms ease;
  }
  .preset-btn:hover {
    color: var(--accent);
    border-color: var(--accent);
    background: rgba(255, 85, 68, 0.04);
  }
  .time-precise {
    display: grid;
    grid-template-columns: max-content 1fr max-content;
    align-items: center;
    gap: 10px;
    padding: 8px 10px;
    background: var(--bg-base);
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-sm);
  }
  .time-precise-label {
    font-size: 10px;
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .time-precise-input {
    background: transparent;
    border: 0;
    color: var(--text-primary);
    font-family: var(--font-mono);
    font-size: var(--text-sm);
    padding: 2px 0;
    outline: none;
    min-width: 0;
  }
  .time-precise-input:focus {
    color: var(--accent);
  }
  .time-rel {
    font-size: 11px;
    color: var(--text-tertiary);
    font-family: var(--font-mono);
  }
  .time-precise.invalid {
    border-color: var(--danger);
  }
  .time-precise.invalid .time-precise-input {
    color: var(--danger);
  }
  .time-error {
    color: var(--danger) !important;
  }
  .tables-list {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
  }
  .table-chip {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    padding: 3px 8px;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-sm);
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--text-primary);
  }
  .table-x {
    background: transparent;
    border: 0;
    color: var(--text-tertiary);
    cursor: pointer;
    font-size: 14px;
    line-height: 1;
    padding: 0 2px;
  }
  .table-x:hover {
    color: var(--danger);
  }
  .table-add {
    display: flex;
    gap: 8px;
    align-items: flex-end;
  }
  .table-add :global(.input-wrap) {
    flex: 1;
  }
  .plan-title {
    margin: 8px 0 4px;
    font-size: var(--text-sm);
    text-transform: uppercase;
    letter-spacing: 0.05em;
    color: var(--text-tertiary);
  }
  .plan-kv {
    display: grid;
    grid-template-columns: 200px 1fr;
    gap: 4px 12px;
    margin: 0;
    font-size: var(--text-sm);
  }
  .plan-kv dt {
    color: var(--text-tertiary);
  }
  .plan-kv dd {
    margin: 0;
    color: var(--text-primary);
  }
  .plan-stages {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 4px;
    font-size: var(--text-sm);
    color: var(--text-secondary);
  }
  .reason-input {
    width: 100%;
    background: var(--bg-base);
    border: 1px solid var(--border-default);
    color: var(--text-primary);
    font-family: var(--font-mono);
    font-size: var(--text-sm);
    padding: 8px 10px;
    border-radius: var(--radius-sm);
    resize: vertical;
  }
  .browse {
    display: flex;
    flex-direction: column;
    gap: 12px;
    min-width: 520px;
  }
  .browse-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
  }
  .browse-meta code {
    color: var(--text-secondary);
  }
  .browse-table {
    width: 100%;
    border-collapse: collapse;
    font-size: var(--text-sm);
  }
  .browse-table th,
  .browse-table td {
    padding: 6px 10px;
    border-bottom: 1px solid var(--border-subtle);
    text-align: left;
  }
  .browse-table th.num,
  .browse-table td.num {
    text-align: right;
    font-family: var(--font-mono);
  }
  .browse-table tbody tr:hover {
    background: var(--bg-surface-2);
  }
  .cmd {
    background: var(--bg-base);
    border: 1px solid var(--border-subtle);
    padding: 12px;
    font-size: var(--text-xs);
    border-radius: var(--radius-sm);
    overflow-x: auto;
    margin: 0;
  }
  .redact {
    color: var(--warning);
  }
  .auth-state {
    display: flex;
    flex-direction: column;
    gap: 8px;
    padding: 12px;
    background: var(--bg-base);
    border: 1px solid rgba(255, 85, 68, 0.3);
    border-radius: var(--radius-sm);
  }
  .auth-line {
    display: flex;
    align-items: center;
    gap: 8px;
    font-size: var(--text-sm);
  }
  .approvers {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 2px;
    font-size: var(--text-sm);
    font-family: var(--font-mono);
  }
  .approvers .pending {
    color: var(--text-tertiary);
  }
  .stages-list {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 6px;
  }
  .stage {
    display: grid;
    grid-template-columns: 24px 200px 1fr;
    gap: 8px 12px;
    align-items: center;
    padding: 8px 10px;
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-sm);
    background: var(--bg-base);
    font-size: var(--text-sm);
  }
  .stage.status-running {
    border-color: var(--accent);
    box-shadow: inset 2px 0 0 0 var(--accent);
  }
  .stage.status-done {
    color: var(--text-secondary);
  }
  .stage.status-failed {
    border-color: var(--danger);
    color: var(--danger);
  }
  .stage.status-skipped {
    opacity: 0.5;
  }
  .stage-mark {
    text-align: center;
    font-family: var(--font-mono);
    font-weight: 500;
  }
  .stage-label {
    color: var(--text-primary);
  }
  .stage-detail {
    color: var(--text-tertiary);
    font-family: var(--font-mono);
    font-size: 11px;
  }
  .stage-progress {
    grid-column: 1 / -1;
    width: 100%;
    height: 3px;
    margin-top: 4px;
  }
  .execute-actions {
    display: flex;
    justify-content: flex-end;
  }
  .outcome-block {
    padding: 14px;
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-sm);
    background: var(--bg-base);
    display: flex;
    flex-direction: column;
    gap: 10px;
    border-left: 3px solid var(--accent);
  }
  .outcome-block.sandbox-block {
    border-left-color: var(--success);
  }
  .outcome-block.recover-block {
    border-left-color: var(--warning);
  }
  .outcome-block.prod-block {
    border-left-color: var(--accent);
  }
  .outcome-head {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 12px;
  }
  .outcome-title {
    font-size: var(--text-md);
    font-weight: 500;
    color: var(--text-primary);
  }
  .outcome-meta {
    font-size: 11px;
    color: var(--text-tertiary);
  }
  .outcome-kv {
    display: grid;
    grid-template-columns: 160px 1fr;
    gap: 4px 12px;
    margin: 0;
    font-size: var(--text-sm);
  }
  .outcome-kv dt {
    color: var(--text-tertiary);
  }
  .outcome-kv dd {
    margin: 0;
    color: var(--text-primary);
    display: flex;
    gap: 4px;
    flex-wrap: wrap;
  }
  .outcome-actions {
    display: flex;
    gap: 8px;
    flex-wrap: wrap;
  }
  .footer {
    display: flex;
    justify-content: flex-end;
    gap: 8px;
  }
  .footer-spacer {
    flex: 1;
  }
</style>
