<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { page } from '$app/stores';
  import { goto } from '$app/navigation';
  import { onDestroy, onMount } from 'svelte';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import Button from '$lib/components/Button.svelte';
  import Modal from '$lib/components/Modal.svelte';
  import Section from '$lib/components/Section.svelte';
  import RestorePointTimeline from '$lib/components/RestorePointTimeline.svelte';
  import { apiClient } from '$lib/api';
  import { events } from '$lib/stores/events';
  import { clustersStore, ensureClustersLoaded, refreshClusters } from '$lib/stores/clusters';
  import { canDo } from '$lib/auth/rbac';
  import { restorePointsCopy } from '$lib/copy/restore-points';
  import { toasts } from '$lib/stores/toasts';
  import { formatDate, formatDuration, formatBytes, truncateMid } from '$lib/format';
  import type { RestorePoint, RestorePointStatus, BackupRun } from '$lib/domain';

  $: id = $page.params.id ?? '';
  // Reactive cluster lookup — same source the overview KPI reads from.
  // RPO/RTO are backend-derived on each cluster fetch, so the chip in
  // the timeline header tracks the overview value exactly.
  $: cluster = $clustersStore.find((c) => c.id === id) ?? null;
  let rps: RestorePoint[] = [];
  let backups: BackupRun[] = [];
  let backupDetail: BackupRun | null = null;
  // WAL archive snapshot — drives the grey "last archived WAL" marker on
  // the timeline and the RPO chip in its head.
  let walArchivedAtMs: number | null = null;
  let walArchivedLsn: string | null = null;

  function onSelectBackup(ev: CustomEvent<{ id: string }>) {
    const target = backups.find((b) => b.id === ev.detail.id);
    if (target) backupDetail = target;
  }
  function closeBackupDetail() {
    backupDetail = null;
  }
  function backupJumpTarget(b: BackupRun): { lsn: string; label: string } {
    return {
      lsn: b.lsnEnd ?? b.lsnStart,
      label: `backup ${b.id} · ${formatDate(b.startedAt, 'datetime')}`,
    };
  }
  function jumpExploreFromBackup() {
    if (!backupDetail) return;
    const t = backupJumpTarget(backupDetail);
    backupDetail = null;
    goto(`/clusters/${id}/restore/new?${buildQuery({ lsn: t.lsn }, 'sandbox')}`);
  }
  function jumpDiffFromBackup() {
    if (!backupDetail) return;
    const t = backupJumpTarget(backupDetail);
    backupDetail = null;
    goto(`/clusters/${id}/restore/new?${buildQuery({ lsn: t.lsn }, 'sandbox')}&action=diff`);
  }
  function jumpRestoreFromBackup() {
    if (!backupDetail) return;
    const t = backupJumpTarget(backupDetail);
    backupDetail = null;
    goto(
      `/clusters/${id}/restore/new?${buildQuery({ lsn: t.lsn }, 'restore-cluster')}&clusterMode=real`,
    );
  }
  // Timeline logs panel state
  let showLogs = false;
  let logPage = 0;
  const LOG_PAGE_SIZE = 25;

  // Carousel state for the Active restore points horizontal slider.
  let trackEl: HTMLDivElement | null = null;
  let scrollLeft = 0;
  let scrollWidth = 0;
  let clientWidth = 0;

  function readTrackMetrics() {
    if (!trackEl) return;
    scrollLeft = trackEl.scrollLeft;
    scrollWidth = trackEl.scrollWidth;
    clientWidth = trackEl.clientWidth;
  }

  function onTrackScroll() {
    readTrackMetrics();
  }

  function scrollByPage(dir: 1 | -1) {
    if (!trackEl) return;
    // Scroll roughly one viewport, snapping to the nearest card via scroll-snap.
    trackEl.scrollBy({ left: dir * trackEl.clientWidth * 0.9, behavior: 'smooth' });
  }
  function scrollLeftClick() {
    scrollByPage(-1);
  }
  function scrollRightClick() {
    scrollByPage(1);
  }

  // Re-measure when the data changes — new mount may settle scrollWidth after layout.
  $: if (rps && trackEl) {
    queueMicrotask(readTrackMetrics);
  }

  $: maxScroll = Math.max(0, scrollWidth - clientWidth);
  $: canScroll = maxScroll > 4;
  $: canScrollLeft = canScroll && scrollLeft > 4;
  $: canScrollRight = canScroll && scrollLeft < maxScroll - 4;
  $: scrollProgress = maxScroll > 0 ? Math.min(100, (scrollLeft / maxScroll) * 100) : 0;
  // Approximate which cards are in view based on track width / card width.
  $: cardSpanPx = 380; // 360 card + 20 gap
  $: cardsVisible = clientWidth > 0 ? Math.max(1, Math.floor(clientWidth / cardSpanPx)) : 1;
  $: visibleStart =
    rps.length === 0 ? 0 : Math.min(rps.length, Math.floor(scrollLeft / cardSpanPx) + 1);
  $: visibleEnd = Math.min(rps.length, visibleStart + cardsVisible - 1);

  type LogLevel = 'info' | 'success' | 'warn' | 'error';
  type LogEntry = { ts: string; level: LogLevel; source: string; text: string };

  function buildTimelineLogs(bs: BackupRun[], points: RestorePoint[]): LogEntry[] {
    const out: LogEntry[] = [];
    for (const b of bs) {
      const sizeMb = b.sizeBytes > 0 ? `${(b.sizeBytes / 1_000_000).toFixed(1)} MB` : '';
      const dur = b.durationSeconds ? ` in ${formatDuration(b.durationSeconds)}` : '';
      const verb =
        b.type === 'full' ? 'Full backup' : b.type === 'delta' ? 'Delta backup' : 'WAL push';
      if (b.status === 'success') {
        out.push({
          ts: b.completedAt ?? b.startedAt,
          level: 'success',
          source: `walg/${b.id}`,
          text: `${verb} completed${dur}${sizeMb ? ` · ${sizeMb}` : ''}`,
        });
      } else if (b.status === 'failed') {
        const reason = b.errorMessage ? ` — ${b.errorMessage}` : '';
        out.push({
          ts: b.completedAt ?? b.startedAt,
          level: 'error',
          source: `walg/${b.id}`,
          text: `${verb} failed${dur}${reason}`,
        });
      } else if (b.status === 'running') {
        out.push({
          ts: b.startedAt,
          level: 'info',
          source: `walg/${b.id}`,
          text: `${verb} running…`,
        });
      } else {
        out.push({
          ts: b.startedAt,
          level: 'info',
          source: `walg/${b.id}`,
          text: `${verb} queued`,
        });
      }
    }
    for (const rp of points) {
      const lvl: LogLevel =
        rp.status === 'valid'
          ? 'success'
          : rp.status === 'incomplete'
            ? 'warn'
            : rp.status === 'expired' || rp.status === 'consumed'
              ? 'info'
              : 'info';
      out.push({
        ts: rp.createdAt,
        level: lvl,
        source: `restore-point/${rp.id}`,
        text: `Restore point '${rp.displayName}' (${rp.mode}) ${rp.status} · LSN ${rp.lsn} · by ${rp.createdBy}`,
      });
    }
    out.sort((a, b) => new Date(b.ts).getTime() - new Date(a.ts).getTime());
    return out;
  }

  $: logEntries = buildTimelineLogs(backups, rps);
  $: pageCount = Math.max(1, Math.ceil(logEntries.length / LOG_PAGE_SIZE));
  $: clampedLogPage = Math.min(logPage, pageCount - 1);
  $: pagedLogs = logEntries.slice(
    clampedLogPage * LOG_PAGE_SIZE,
    clampedLogPage * LOG_PAGE_SIZE + LOG_PAGE_SIZE,
  );

  function toggleLogs() {
    showLogs = !showLogs;
    if (showLogs) logPage = 0;
  }
  function prevLogPage() {
    logPage = Math.max(0, clampedLogPage - 1);
  }
  function nextLogPage() {
    logPage = Math.min(pageCount - 1, clampedLogPage + 1);
  }

  async function load() {
    const [rpList, bList, wal] = await Promise.all([
      apiClient.restorePoints.list(id),
      apiClient.backups.list(id),
      apiClient.backups.walStatus(id).catch(() => null),
    ]);
    rps = rpList;
    backups = bList;
    if (wal && wal.lastArchivedAt) {
      walArchivedAtMs = new Date(wal.lastArchivedAt).getTime();
      walArchivedLsn = wal.lastArchivedLsn ?? null;
    } else {
      walArchivedAtMs = null;
      walArchivedLsn = null;
    }
  }
  // SSE-driven refresh: every backup/restore-point event for this cluster
  // re-loads both lists so the timeline (and the logs panel + cards) stay
  // live without the user needing to hard-refresh. A 60s fallback tick
  // covers SSE blips and matches the cadence used by other pages.
  const sseUnsubs: (() => void)[] = [];
  let refreshTimer: ReturnType<typeof setInterval> | null = null;

  // [M2] Mount load is handled by `$: if (id) load()` below; onMount only
  // wires SSE subscriptions + the poll timer to avoid a double-fetch.
  onMount(() => {
    void ensureClustersLoaded();
    sseUnsubs.push(
      events.on<{ status?: string; runId?: string; restoreId?: string }>(
        'restore.completed',
        (data) => {
          const restoreId = data.restoreId ?? data.runId ?? 'unknown';
          const status = data.status ?? 'success';
          toasts[status === 'success' ? 'success' : 'error'](`Restore ${restoreId} ${status}`);
          void load();
        },
      ),
    );
    const onAny = (data: Record<string, unknown>) => {
      // Backend events fan out to all subscribers; only react when the
      // payload's clusterId is this page's, when present. backup events
      // carry no clusterId today, so we re-load on every event — cost is
      // a single list call and the page is usually short-lived.
      const eventClusterID = data?.clusterId ?? data?.cluster_id;
      if (eventClusterID && eventClusterID !== id) return;
      void load();
    };
    // [M10] `restore.completed` already has a dedicated handler above that
    // toasts AND calls load(); subscribing it here too produced a double
    // load() per event. Keep only the other event types in the batch.
    sseUnsubs.push(
      events.on('backup.progress', onAny),
      events.on('backup.completed', onAny),
      events.on('backup.failed', onAny),
      events.on('restore_point.created', onAny),
      events.on('restore_point.consumed', onAny),
    );
    refreshTimer = setInterval(() => {
      if (typeof document !== 'undefined' && document.hidden) return;
      void load();
      void refreshClusters();
    }, 60_000);
    const onResize = () => readTrackMetrics();
    window.addEventListener('resize', onResize);
    queueMicrotask(readTrackMetrics);
    return () => window.removeEventListener('resize', onResize);
  });
  onDestroy(() => {
    for (const off of sseUnsubs) off();
    if (refreshTimer) clearInterval(refreshTimer);
  });
  $: if (id) load();

  // The backend's ExpireWorker only runs daily, so a row whose
  // expires_at is already in the past can still be reported as `valid`
  // for up to 24h. The UI treats anything past its TTL as expired
  // immediately — both for the status dot/label and for action gating.
  function effectiveStatus(rp: RestorePoint): RestorePointStatus {
    if (rp.status === 'valid' || rp.status === 'incomplete') {
      if (rp.expiresAt && new Date(rp.expiresAt).getTime() <= Date.now()) {
        return 'expired';
      }
    }
    return rp.status;
  }

  function dotFor(rp: RestorePoint) {
    const s = effectiveStatus(rp);
    if (s === 'valid') return 'online';
    if (s === 'creating') return 'running';
    if (s === 'incomplete') return 'warning';
    if (s === 'expired' || s === 'consumed') return 'offline';
    return 'warning';
  }

  function open(rpId: string) {
    goto(`/clusters/${id}/restore-points/${rpId}`);
  }
  // All three card actions route through the new wizard (intent-based) so the
  // sandbox/recover-data/restore-cluster flows stay consistent — no more
  // legacy auto-approval shortcut. The wizard reads the URL params on mount.
  function explore(rp: RestorePoint) {
    goto(`/clusters/${id}/restore/new?intent=sandbox&targetName=${encodeURIComponent(rp.name)}`);
  }
  function diff(rp: RestorePoint) {
    goto(
      `/clusters/${id}/restore/new?intent=sandbox&targetName=${encodeURIComponent(rp.name)}&action=diff`,
    );
  }
  function askRevert(rp: RestorePoint) {
    goto(
      `/clusters/${id}/restore/new?intent=restore-cluster&clusterMode=real&targetName=${encodeURIComponent(rp.name)}`,
    );
  }

  function canRevert(rp: RestorePoint): boolean {
    return canDo('restore.cluster.real') && isUsable(rp);
  }

  // A restore point only carries a usable target while its effective
  // status is valid / incomplete (i.e. server-side status + TTL gate).
  // Expired and consumed rows still render so the operator can dismiss
  // them, but Explore / Diff / Revert are dropped — the WAL needed to
  // restore is no longer pinned.
  function isUsable(rp: RestorePoint): boolean {
    const s = effectiveStatus(rp);
    return s === 'valid' || s === 'incomplete';
  }

  let acknowledgingId: string | null = null;
  async function acknowledge(rp: RestorePoint) {
    acknowledgingId = rp.id;
    try {
      const res = await apiClient.restorePoints.acknowledge(rp.id);
      if (!res.ok) throw new Error('acknowledge endpoint returned non-ok');
      toasts.success(`Restore point '${rp.displayName}' dismissed`);
      await load();
    } catch (e) {
      toasts.error(`Acknowledge failed: ${(e as Error).message ?? e}`);
    } finally {
      acknowledgingId = null;
    }
  }

  // PITR handlers — same primitives as named restore points but with arbitrary target.
  function buildQuery(p: { lsn?: string; time?: string }, intent: string): string {
    const params = new URLSearchParams({ intent });
    if (p.lsn) params.set('targetLsn', p.lsn);
    if (p.time) params.set('targetTime', p.time);
    return params.toString();
  }
</script>

<section class="rp" style="padding-top: 16px;">
  <header class="head">
    <p class="text-sm text-text-secondary">{rps.length} restore points</p>
  </header>

  <Section title="Timeline" subtitle="Last 7 days · full + delta backups + restore points">
    <svelte:fragment slot="actions">
      <Button
        size="sm"
        variant="secondary"
        iconLeft={showLogs ? 'chevron-up' : 'scroll-text'}
        on:click={toggleLogs}>{showLogs ? 'Hide logs' : 'Logs'}</Button
      >
    </svelte:fragment>
    <RestorePointTimeline
      {backups}
      restorePoints={rps}
      {walArchivedAtMs}
      {walArchivedLsn}
      rpoMeasuredSeconds={cluster?.rpoMeasuredSeconds ?? null}
      rpoTargetSeconds={cluster?.rpoTargetSeconds ?? null}
      rangeDays={7}
      on:selectBackup={onSelectBackup}
    />
    {#if showLogs}
      <div class="logs-panel" aria-label="Timeline event log">
        <header class="logs-head">
          <span class="logs-meta">
            {logEntries.length} entries · page {clampedLogPage + 1} / {pageCount}
          </span>
          <div class="logs-pager" role="group" aria-label="Pagination">
            <button
              type="button"
              class="pager-btn"
              on:click={prevLogPage}
              disabled={clampedLogPage === 0}
              aria-label="Previous page">‹ Prev</button
            >
            <button
              type="button"
              class="pager-btn"
              on:click={nextLogPage}
              disabled={clampedLogPage >= pageCount - 1}
              aria-label="Next page">Next ›</button
            >
          </div>
        </header>
        {#if pagedLogs.length === 0}
          <p class="logs-empty">No log entries in this range.</p>
        {:else}
          <ul class="log-list">
            {#each pagedLogs as entry, i (clampedLogPage * LOG_PAGE_SIZE + i)}
              <li class={`log-line lvl-${entry.level}`}>
                <span class="log-ts">{formatDate(entry.ts, 'datetime')}</span>
                <span class={`log-level lvl-${entry.level}`}>{entry.level.toUpperCase()}</span>
                <span class="log-source">{entry.source}</span>
                <span class="log-text">{entry.text}</span>
              </li>
            {/each}
          </ul>
        {/if}
      </div>
    {/if}
  </Section>

  <Section title="Active restore points" subtitle={`${rps.length} active`}>
    <div class="carousel" class:has-overflow={canScroll}>
      <button
        type="button"
        class="carousel-arrow left"
        class:visible={canScroll}
        on:click={scrollLeftClick}
        disabled={!canScrollLeft}
        aria-label="Scroll restore points left"
      >
        <span class="arrow-glyph" aria-hidden="true">‹</span>
      </button>
      <div
        class="track"
        bind:this={trackEl}
        on:scroll={onTrackScroll}
        role="group"
        aria-label="Restore points carousel"
      >
        {#if canDo('restore-point.create')}
          <button
            type="button"
            class="add-card"
            on:click={() => goto(`/clusters/${id}/restore-points/new`)}
            aria-label={restorePointsCopy.list.createCta}
          >
            <span class="add-icon" aria-hidden="true">+</span>
            <span class="add-title">Add restore point</span>
            <span class="add-meta">
              {rps.length === 0
                ? restorePointsCopy.list.emptyHint
                : 'Capture a named recovery checkpoint'}
            </span>
          </button>
        {/if}
        {#each rps as rp (rp.id)}
          <BracketFrame interactive ariaLabel={`Open ${rp.displayName}`}>
            <article class="card mode-{rp.mode}">
              <button
                type="button"
                class="card-body"
                on:click={() => open(rp.id)}
                aria-label={`View details of ${rp.displayName}`}
              >
                <header class="head-row">
                  <span class="rp-name text-accent">📌 {rp.displayName}</span>
                  <StatusDot status={dotFor(rp)} label={effectiveStatus(rp)} />
                </header>
                <dl class="kv">
                  <dt>mode</dt>
                  <dd>
                    <TechBadge
                      value={rp.mode.toUpperCase()}
                      variant={rp.mode === 'paranoid'
                        ? 'accent'
                        : rp.mode === 'safe'
                          ? 'pitr'
                          : 'default'}
                    />
                  </dd>
                  <dt>created by</dt>
                  <dd class="text-text-secondary">{rp.createdBy}</dd>
                  <dt>created at</dt>
                  <dd>{formatDate(rp.createdAt, 'datetime')}</dd>
                  <dt>expires in</dt>
                  <dd>
                    {formatDuration(
                      Math.max(0, (new Date(rp.expiresAt).getTime() - Date.now()) / 1000),
                    )}
                  </dd>
                  <dt>LSN</dt>
                  <dd><TechBadge value={rp.lsn} /></dd>
                  <dt>size</dt>
                  <dd>{formatBytes(rp.sizeBytes)}</dd>
                  <dt>schema</dt>
                  <dd>
                    <TechBadge value={truncateMid(rp.schemaHash, 24)} tooltip={rp.schemaHash} />
                  </dd>
                </dl>
                {#if rp.tags.length > 0}
                  <div class="tags">
                    {#each rp.tags as t (t)}<TechBadge value={t} />{/each}
                  </div>
                {/if}
              </button>

              <footer class="actions">
                {#if isUsable(rp)}
                  <span title="Open the restore wizard in sandbox mode">
                    <Button size="sm" variant="secondary" on:click={() => explore(rp)}
                      >{restorePointsCopy.actions.explore}</Button
                    >
                  </span>
                  <span title="Sandbox restore with diff against current">
                    <Button size="sm" variant="secondary" on:click={() => diff(rp)}
                      >{restorePointsCopy.actions.diff}</Button
                    >
                  </span>
                  {#if canRevert(rp)}
                    <span
                      title="Open the restore wizard — restore-cluster · real (approval required)"
                    >
                      <Button size="sm" variant="danger" on:click={() => askRevert(rp)}
                        >{restorePointsCopy.actions.revert}</Button
                      >
                    </span>
                  {/if}
                  <span class="action-hint">via wizard</span>
                {:else}
                  <span class="consumed-tag">{effectiveStatus(rp)}</span>
                  <span
                    title="Dismiss this restore point — the row is kept for audit but disappears from the list"
                  >
                    <Button
                      size="sm"
                      variant="secondary"
                      iconLeft="check"
                      loading={acknowledgingId === rp.id}
                      on:click={() => acknowledge(rp)}>Acknowledge</Button
                    >
                  </span>
                {/if}
              </footer>
            </article>
          </BracketFrame>
        {/each}
      </div>
      <button
        type="button"
        class="carousel-arrow right"
        class:visible={canScroll}
        on:click={scrollRightClick}
        disabled={!canScrollRight}
        aria-label="Scroll restore points right"
      >
        <span class="arrow-glyph" aria-hidden="true">›</span>
      </button>
    </div>
    {#if canScroll}
      <div class="carousel-meta" aria-live="polite">
        <span class="carousel-progress">
          <span class="progress-fill" style="width: {scrollProgress}%"></span>
        </span>
        <span class="carousel-position">
          {visibleStart}–{visibleEnd} / {rps.length}
        </span>
      </div>
    {/if}
  </Section>
</section>

<Modal
  open={backupDetail !== null}
  title={`Backup ${backupDetail?.id ?? ''}`}
  cancelText="Close"
  hideConfirm
  onCancel={closeBackupDetail}
>
  {#if backupDetail}
    <header class="bd-head">
      <span
        class="bd-type"
        class:full={backupDetail.type === 'full'}
        class:delta={backupDetail.type === 'delta'}
      >
        {backupDetail.type.toUpperCase()}
      </span>
      <StatusDot
        status={backupDetail.status === 'success'
          ? 'online'
          : backupDetail.status === 'failed'
            ? 'error'
            : backupDetail.status === 'running'
              ? 'running'
              : 'warning'}
        label={backupDetail.status}
      />
    </header>
    <dl class="bd-kv">
      <dt>started</dt>
      <dd>{formatDate(backupDetail.startedAt, 'datetime')}</dd>
      <dt>completed</dt>
      <dd>
        {backupDetail.completedAt ? formatDate(backupDetail.completedAt, 'datetime') : '—'}
      </dd>
      <dt>duration</dt>
      <dd>
        {backupDetail.durationSeconds !== null ? formatDuration(backupDetail.durationSeconds) : '—'}
      </dd>
      <dt>size</dt>
      <dd>{formatBytes(backupDetail.sizeBytes)}</dd>
      <dt>LSN start</dt>
      <dd><TechBadge value={backupDetail.lsnStart} /></dd>
      <dt>LSN end</dt>
      <dd>
        {#if backupDetail.lsnEnd}<TechBadge value={backupDetail.lsnEnd} />{:else}—{/if}
      </dd>
      <dt>walg name</dt>
      <dd><TechBadge value={backupDetail.walgBackupName} /></dd>
      <dt>sha256</dt>
      <dd>
        <TechBadge
          value={truncateMid(backupDetail.sha256, 28)}
          tooltip={backupDetail.sha256}
          copyable
        />
      </dd>
    </dl>

    {#if backupDetail.status === 'success'}
      <section class="bd-jump" aria-label="Open the restore wizard with this backup as target">
        <header class="bd-jump-head">
          <span class="bd-jump-title">Restore from this backup</span>
          <span class="bd-jump-meta">
            target LSN
            <code class="lsn">{backupDetail.lsnEnd ?? backupDetail.lsnStart}</code>
          </span>
        </header>
        <p class="bd-jump-desc">
          Opens the restore wizard pre-filled with this LSN as target. Pick the intent there:
          <strong>Sandbox</strong> for read-only investigation,
          <strong>Recover data</strong> for selective copy-back, or
          <strong>Restore cluster</strong> to replace production (approval required).
        </p>
        <div class="bd-jump-actions">
          <span title="Sandbox restore wizard">
            <Button variant="secondary" iconLeft="search" on:click={jumpExploreFromBackup}
              >Explore (sandbox)</Button
            >
          </span>
          <span title="Sandbox restore + diff against current">
            <Button variant="secondary" iconLeft="diff" on:click={jumpDiffFromBackup}
              >Diff (sandbox)</Button
            >
          </span>
          {#if canDo('restore.cluster.real')}
            <span title="Restore cluster · real (approval required)">
              <Button variant="danger" iconLeft="rotate-ccw" on:click={jumpRestoreFromBackup}
                >Restore cluster</Button
              >
            </span>
          {/if}
        </div>
      </section>
    {:else}
      <p class="bd-jump-disabled">
        This backup is <strong>{backupDetail.status}</strong> — cannot be used as a restore target.
      </p>
    {/if}
  {/if}
</Modal>

<style>
  .head {
    display: flex;
    justify-content: space-between;
    align-items: center;
    margin-bottom: 12px;
  }
  .carousel {
    position: relative;
    margin-top: 12px;
    display: flex;
    align-items: stretch;
    gap: 0;
  }
  .track {
    flex: 1;
    display: flex;
    gap: 20px;
    overflow-x: auto;
    overflow-y: hidden;
    scroll-snap-type: x mandatory;
    scroll-behavior: smooth;
    /* Hide the native scrollbar — the carousel arrows on the side are
       enough as visual affordance. Cards still scroll horizontally via
       wheel/touch/keyboard, but the bar itself doesn't render. */
    scrollbar-width: none;
    padding: 4px 4px;
    /* Make the focus outline visible without being clipped. */
    outline-offset: -2px;
  }
  .track::-webkit-scrollbar {
    display: none;
  }
  .track > :global(*) {
    flex: 0 0 360px;
    scroll-snap-align: start;
  }
  .carousel-arrow {
    flex: 0 0 28px;
    display: none;
    align-items: center;
    justify-content: center;
    background: var(--bg-surface);
    border: 1px solid var(--border-default);
    color: var(--text-secondary);
    cursor: pointer;
    border-radius: var(--radius-sm);
    transition:
      color 120ms ease,
      border-color 120ms ease,
      background 120ms ease;
    padding: 0;
    align-self: stretch;
  }
  .carousel-arrow.visible {
    display: inline-flex;
  }
  .carousel-arrow.left {
    margin-right: 8px;
  }
  .carousel-arrow.right {
    margin-left: 8px;
  }
  .carousel-arrow:hover:not(:disabled) {
    color: var(--accent);
    border-color: var(--accent);
    background: rgba(255, 85, 68, 0.04);
  }
  .carousel-arrow:disabled {
    opacity: 0.3;
    cursor: not-allowed;
  }
  .arrow-glyph {
    font-size: 22px;
    line-height: 1;
    font-family: var(--font-mono);
  }
  .carousel-meta {
    display: flex;
    align-items: center;
    gap: 12px;
    margin-top: 10px;
    padding: 0 4px;
  }
  .carousel-progress {
    flex: 1;
    position: relative;
    height: 2px;
    background: var(--border-subtle);
    border-radius: 1px;
    overflow: hidden;
  }
  .progress-fill {
    position: absolute;
    top: 0;
    left: 0;
    bottom: 0;
    background: var(--accent);
    transition: width 160ms ease-out;
  }
  .carousel-position {
    flex-shrink: 0;
    font-family: var(--font-mono);
    font-size: 10px;
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .add-card {
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    gap: 8px;
    min-height: 160px;
    background: transparent;
    border: 1px dashed var(--border-default);
    border-radius: var(--radius-sm);
    color: var(--accent);
    font-family: inherit;
    cursor: pointer;
    transition:
      border-color 120ms ease,
      background 120ms ease;
    padding: 20px;
  }
  .add-card:hover {
    border-color: var(--accent);
    background: rgba(255, 85, 68, 0.04);
  }
  .add-card .add-icon {
    width: 32px;
    height: 32px;
    border-radius: 50%;
    border: 1px solid currentColor;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    font-size: 20px;
    line-height: 1;
  }
  .add-card .add-title {
    font-size: 13px;
    font-weight: 500;
  }
  .add-card .add-meta {
    font-size: 11px;
    color: var(--text-tertiary);
    text-align: center;
  }
  .card {
    display: flex;
    flex-direction: column;
    gap: 12px;
    border-left: 3px solid var(--pitr-marker);
    padding-left: 8px;
    margin-left: -8px;
  }
  .card.mode-light {
    border-left-color: var(--text-tertiary);
  }
  .card.mode-safe {
    border-left-color: var(--pitr-marker);
  }
  .card.mode-paranoid {
    border-left-color: var(--pitr-marker);
    box-shadow: inset 3px 0 0 0 var(--pitr-marker);
  }
  .card-body {
    background: transparent;
    border: 0;
    color: inherit;
    font-family: inherit;
    font-size: inherit;
    text-align: left;
    cursor: pointer;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 12px;
  }
  .head-row {
    display: flex;
    justify-content: space-between;
    align-items: center;
  }
  .rp-name {
    font-family: var(--font-mono);
    font-weight: 500;
  }
  .kv {
    display: grid;
    grid-template-columns: 110px 1fr;
    gap: 4px 12px;
    margin: 0;
    font-size: var(--text-xs);
  }
  .kv dt {
    color: var(--text-tertiary);
  }
  .kv dd {
    margin: 0;
    color: var(--text-primary);
    display: flex;
    align-items: center;
    gap: 4px;
  }
  .tags {
    display: flex;
    gap: 4px;
    flex-wrap: wrap;
  }
  .actions {
    display: flex;
    gap: 8px;
    flex-wrap: wrap;
    padding-top: 12px;
    border-top: 1px solid var(--border-subtle);
  }
  .consumed-tag {
    margin-left: auto;
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    color: var(--text-tertiary);
    align-self: center;
  }
  .action-hint {
    margin-left: auto;
    align-self: center;
    font-size: 10px;
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .lsn {
    background: var(--bg-base);
    border: 1px solid var(--border-subtle);
    padding: 1px 6px;
    border-radius: var(--radius-sm);
    font-size: var(--text-xs);
  }
  .logs-panel {
    margin-top: 8px;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-sm);
    background: var(--bg-base);
    padding: 12px;
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .logs-head {
    display: flex;
    justify-content: space-between;
    align-items: center;
    font-size: var(--text-xs);
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .logs-meta {
    font-family: var(--font-mono);
  }
  .logs-pager {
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
  .logs-empty {
    margin: 0;
    padding: 12px;
    text-align: center;
    font-size: var(--text-xs);
    color: var(--text-tertiary);
  }
  .log-list {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    font-family: var(--font-mono);
    font-size: 11px;
    line-height: 1.6;
  }
  .log-line {
    display: grid;
    grid-template-columns: 150px 60px 200px 1fr;
    gap: 12px;
    padding: 4px 6px;
    border-bottom: 1px solid var(--border-subtle);
  }
  .log-line:last-child {
    border-bottom: 0;
  }
  .log-ts {
    color: var(--text-tertiary);
  }
  .log-level {
    font-weight: 600;
    letter-spacing: 0.04em;
  }
  .log-level.lvl-info {
    color: var(--text-secondary);
  }
  .log-level.lvl-success {
    color: var(--success);
  }
  .log-level.lvl-warn {
    color: var(--warning);
  }
  .log-level.lvl-error {
    color: var(--danger);
  }
  .log-source {
    color: var(--text-tertiary);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .log-text {
    color: var(--text-primary);
  }
  .bd-head {
    display: flex;
    align-items: center;
    gap: 10px;
    margin-bottom: 12px;
  }
  .bd-type {
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.08em;
    padding: 2px 8px;
    border-radius: var(--radius-sm);
    font-family: var(--font-mono);
    color: var(--bg-base);
    font-weight: 500;
  }
  .bd-type.full {
    background: var(--backup-full);
  }
  .bd-type.delta {
    background: var(--backup-delta);
  }
  .bd-kv {
    display: grid;
    grid-template-columns: 110px 1fr;
    gap: 6px 12px;
    margin: 0;
    font-size: var(--text-sm);
  }
  .bd-kv dt {
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
    font-size: 10px;
    align-self: center;
  }
  .bd-kv dd {
    margin: 0;
    color: var(--text-primary);
    display: flex;
    align-items: center;
    gap: 4px;
    flex-wrap: wrap;
  }
  .bd-jump {
    margin-top: 16px;
    padding: 12px;
    background: var(--bg-base);
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-sm);
    border-left: 2px solid var(--accent);
  }
  .bd-jump-head {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 12px;
    margin-bottom: 4px;
  }
  .bd-jump-title {
    font-size: var(--text-sm);
    color: var(--accent);
    font-weight: 500;
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .bd-jump-meta {
    font-size: 11px;
    color: var(--text-tertiary);
    display: inline-flex;
    align-items: center;
    gap: 6px;
  }
  .bd-jump-desc {
    margin: 0 0 10px;
    font-size: var(--text-xs);
    color: var(--text-secondary);
    line-height: 1.5;
  }
  .bd-jump-actions {
    display: flex;
    gap: 8px;
    flex-wrap: wrap;
  }
  .bd-jump-disabled {
    margin-top: 14px;
    padding: 10px 12px;
    background: var(--bg-base);
    border: 1px dashed var(--border-default);
    border-radius: var(--radius-sm);
    font-size: var(--text-xs);
    color: var(--text-tertiary);
  }
</style>
