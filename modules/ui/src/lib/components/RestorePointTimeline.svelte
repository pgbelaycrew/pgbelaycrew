<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { createEventDispatcher, onDestroy, onMount } from 'svelte';
  import type { BackupRun, RestorePoint } from '$lib/domain';
  import { formatDate, formatDuration, formatBytes } from '$lib/format';
  import { pct as pctFor, buildAxisLabels, createNowTicker, type RangeOption } from '$lib/timeline';

  export let backups: BackupRun[] = [];
  export let restorePoints: RestorePoint[] = [];
  /** Initial range; user can switch via the inline selector. */
  export let rangeDays: number = 7;
  /**
   * Timestamp (ms epoch) of the most recent WAL segment shipped to S3.
   * Drawn as a secondary "now" marker on the top track. null when WAL
   * archiving hasn't shipped anything yet.
   */
  export let walArchivedAtMs: number | null = null;
  /** Optional LSN of the last archived WAL — surfaced in the head meta. */
  export let walArchivedLsn: string | null = null;
  /**
   * Effective RPO for the cluster, in seconds. Sourced from the cluster
   * payload (`Cluster.rpoMeasuredSeconds`) so this chip stays in sync with
   * the overview KPI — same backend-derived value, same fallback chain.
   * null when no RPO can be derived yet.
   */
  export let rpoMeasuredSeconds: number | null = null;
  /** RPO target in seconds — drives the success/warning colour. */
  export let rpoTargetSeconds: number | null = null;

  const dispatch = createEventDispatcher<{ selectBackup: { id: string } }>();
  function selectBackup(id: string) {
    dispatch('selectBackup', { id });
  }

  const RANGES: RangeOption[] = [
    { label: '24h', days: 1 },
    { label: '7d', days: 7 },
    { label: '30d', days: 30 },
  ];

  // Estimated rendered width of the track (used for adaptive density). Most
  // desktop layouts give ~1100-1400px to the main column. A coarse value is
  // good enough — the threshold below has slack baked in.
  const ESTIMATED_TRACK_WIDTH_PX = 1200;
  const MIN_PX_PER_TICK = 6;

  $: rangeMs = rangeDays * 24 * 60 * 60 * 1000;
  // `now` needs an actual reactive source — `Date.now()` has no
  // dependencies, so a bare `$: now = Date.now()` is evaluated once at
  // mount and never updates. We tick a writable every 30s and read it
  // here so freshly-arrived backups / restore points actually plot in the
  // right place (and the right edge of the track stays at "now").
  let nowTick = Date.now();
  const ticker = createNowTicker((ms) => (nowTick = ms));
  onMount(ticker.start);
  onDestroy(ticker.stop);
  // `now` mirrors `nowTick`; the `Math.max` keeps Svelte's reactive
  // analyser happy (a bare `nowTick` is fine but a comma expression
  // tripped the unused-LHS check) without changing behaviour.
  $: now = Math.max(nowTick, 0);
  $: rangeStart = now - rangeMs;

  function pct(timestampMs: number): number {
    return pctFor(timestampMs, rangeStart, rangeMs, now);
  }

  // [L6] Precompute parsed timestamps once per source-data change, decoupled
  // from `nowTick`. Previously every 30s `nowTick` re-ran `new Date(...)` over
  // every backup / restore point (and the O(n log n) segment build); now the
  // per-tick work is just a numeric `>= rangeStart` filter over cached `startedAtMs`.
  $: fullsWithTs = backups
    .filter((b) => b.type === 'full' && b.status === 'success')
    .map((b) => ({ ...b, startedAtMs: new Date(b.startedAt).getTime() }));
  $: deltasWithTs = backups
    .filter((b) => b.type === 'delta')
    .map((b) => ({ ...b, startedAtMs: new Date(b.startedAt).getTime() }));
  $: rpsWithTs = restorePoints
    .filter((rp) => rp.status !== 'expired' && rp.status !== 'consumed')
    .map((rp) => ({ ...rp, createdAtMs: new Date(rp.createdAt).getTime() }));

  $: visibleFulls = fullsWithTs.filter((b) => b.startedAtMs >= rangeStart);
  $: visibleDeltas = deltasWithTs.filter((b) => b.startedAtMs >= rangeStart);
  $: visibleRPs = rpsWithTs.filter((rp) => rp.createdAtMs >= rangeStart);

  // Adaptive: switch the bottom track to ribbon mode when individual delta ticks
  // would visually overlap.
  $: useRibbon = visibleDeltas.length * MIN_PX_PER_TICK > ESTIMATED_TRACK_WIDTH_PX;

  type Segment = {
    fromMs: number;
    toMs: number;
    kind: 'cover' | 'gap';
    count: number;
  };

  function buildDeltaSegments(items: typeof visibleDeltas): Segment[] {
    const ts = items
      .map((d) => ({ ts: d.startedAtMs, failed: d.status === 'failed' }))
      .filter((d) => Number.isFinite(d.ts))
      .sort((a, b) => a.ts - b.ts);
    if (ts.length === 0) return [];
    if (ts.length === 1)
      return [{ fromMs: ts[0]!.ts, toMs: ts[0]!.ts + 60_000, kind: 'cover', count: 1 }];

    // Median of consecutive intervals — heuristic for the expected cadence.
    const intervals: number[] = [];
    for (let i = 1; i < ts.length; i++) intervals.push(ts[i]!.ts - ts[i - 1]!.ts);
    const sorted = intervals.slice().sort((a, b) => a - b);
    const median = sorted[Math.floor(sorted.length / 2)] ?? 60_000;
    const gapThreshold = Math.max(median * 2.5, 5 * 60 * 1000); // 2.5× median or 5 min, whichever is larger

    const segments: Segment[] = [];
    let segStartMs = ts[0]!.ts;
    let segCount = 1;
    for (let i = 1; i < ts.length; i++) {
      const prev = ts[i - 1]!;
      const cur = ts[i]!;
      const delta = cur.ts - prev.ts;
      if (delta > gapThreshold) {
        segments.push({
          fromMs: segStartMs,
          toMs: prev.ts + Math.min(median, 60_000),
          kind: 'cover',
          count: segCount,
        });
        segments.push({ fromMs: prev.ts, toMs: cur.ts, kind: 'gap', count: 0 });
        segStartMs = cur.ts;
        segCount = 1;
      } else {
        segCount++;
      }
    }
    segments.push({
      fromMs: segStartMs,
      toMs: ts[ts.length - 1]!.ts + Math.min(median, 60_000),
      kind: 'cover',
      count: segCount,
    });
    return segments;
  }

  $: deltaSegments = useRibbon ? buildDeltaSegments(visibleDeltas) : [];
  $: failedDeltas = useRibbon ? visibleDeltas.filter((d) => d.status === 'failed') : [];
  $: successfulDeltas = visibleDeltas.filter((d) => d.status === 'success');
  $: failedDeltaCount = visibleDeltas.length - successfulDeltas.length;

  // Axis labels — granularity scales with the range (shared $lib/timeline).
  $: axisLabels = buildAxisLabels(rangeDays, rangeStart, rangeMs, now);

  $: gapsCount = deltaSegments.filter((s) => s.kind === 'gap').length;
</script>

<div class="timeline">
  <header class="head">
    <div class="head-info">
      <span class="head-meta">
        {visibleFulls.length} full · {successfulDeltas.length} delta{failedDeltaCount > 0
          ? ` · ${failedDeltaCount} failed`
          : ''}{gapsCount > 0 ? ` · ${gapsCount} gap${gapsCount === 1 ? '' : 's'}` : ''}
      </span>
      {#if rpoMeasuredSeconds !== null}
        <span
          class="head-meta rpo-meta"
          class:rpo-success={rpoTargetSeconds !== null && rpoMeasuredSeconds <= rpoTargetSeconds}
          class:rpo-warning={rpoTargetSeconds !== null && rpoMeasuredSeconds > rpoTargetSeconds}
          title="Effective RPO — backend-derived from WAL archive lag, falling back to the latest successful backup."
        >
          RPO {formatDuration(rpoMeasuredSeconds)}
          {#if walArchivedLsn}
            · last <code class="rpo-lsn">{walArchivedLsn}</code>
          {/if}
        </span>
      {:else}
        <span
          class="head-meta rpo-meta"
          title="No RPO derivable yet — no WAL archived and no successful backup."
        >
          RPO —
        </span>
      {/if}
    </div>
    <div class="range-bar" role="group" aria-label="Time range">
      {#each RANGES as r (r.days)}
        <button
          type="button"
          class="range-btn"
          class:active={r.days === rangeDays}
          on:click={() => (rangeDays = r.days)}
          aria-pressed={r.days === rangeDays}>{r.label}</button
        >
      {/each}
    </div>
  </header>

  <!-- Top track: fulls + restore points + now -->
  <div class="track top">
    <div class="track-line"></div>
    {#each visibleFulls as b (b.id)}
      <button
        type="button"
        class="marker full"
        style="left: {pct(b.startedAtMs)}%;"
        title={`Full · ${formatDate(b.startedAt, 'datetime')} · ${formatBytes(b.sizeBytes)} · ${formatDuration(b.durationSeconds ?? 0)}`}
        aria-label={`Open full backup ${b.id}`}
        on:click={() => selectBackup(b.id)}
      ></button>
    {/each}
    {#each visibleRPs as rp (rp.id)}
      <span
        class="marker restore-point"
        style="left: {pct(rp.createdAtMs)}%;"
        title={`${rp.displayName} · ${rp.mode} · ${formatDate(rp.createdAt, 'datetime')}`}
      ></span>
    {/each}
    {#if walArchivedAtMs && walArchivedAtMs >= rangeStart}
      <!--
        Grey marker = farthest-forward LSN actually replayable from S3
        right now. Sits to the left of the red `now-marker` by the lag
        between WAL flush on the primary and successful wal-push to MinIO.
        Operator reads the gap between the two as their realised RPO.
      -->
      <span
        class="wal-marker"
        style="left: {pct(walArchivedAtMs)}%;"
        title={`Last archived WAL · ${formatDate(new Date(walArchivedAtMs).toISOString(), 'datetime')}${walArchivedLsn ? ' · ' + walArchivedLsn : ''}`}
      ></span>
    {/if}
    <span class="now-marker" style="left: 100%;" title="Now (current LSN)"></span>
  </div>

  <!-- Bottom track: delta cadence (adaptive — ribbon vs. ticks) -->
  <div class="track bottom">
    <div class="track-line subtle"></div>
    {#if useRibbon}
      {#each deltaSegments as seg, i (i)}
        {@const left = pct(seg.fromMs)}
        {@const width = Math.max(0.4, pct(seg.toMs) - left)}
        {#if seg.kind === 'cover'}
          <span
            class="ribbon cover"
            style="left: {left}%; width: {width}%;"
            title={`${seg.count} delta backup${seg.count === 1 ? '' : 's'} · ${formatDate(new Date(seg.fromMs).toISOString(), 'datetime')} → ${formatDate(new Date(seg.toMs).toISOString(), 'datetime')}`}
          ></span>
        {:else}
          <span
            class="ribbon gap"
            style="left: {left}%; width: {width}%;"
            title={`Coverage gap — no delta between ${formatDate(new Date(seg.fromMs).toISOString(), 'datetime')} and ${formatDate(new Date(seg.toMs).toISOString(), 'datetime')}`}
          ></span>
        {/if}
      {/each}
      {#each failedDeltas as d (d.id)}
        <button
          type="button"
          class="failed-tick"
          style="left: {pct(d.startedAtMs)}%;"
          title={`Failed delta · ${formatDate(d.startedAt, 'datetime')}`}
          aria-label={`Open failed delta backup ${d.id}`}
          on:click={() => selectBackup(d.id)}
        ></button>
      {/each}
    {:else}
      {#each visibleDeltas as b (b.id)}
        <button
          type="button"
          class="delta-tick"
          class:failed={b.status === 'failed'}
          style="left: {pct(b.startedAtMs)}%;"
          title={`Delta · ${formatDate(b.startedAt, 'datetime')} · ${b.status === 'failed' ? 'failed' : formatBytes(b.sizeBytes)}`}
          aria-label={`Open delta backup ${b.id}`}
          on:click={() => selectBackup(b.id)}
        ></button>
      {/each}
    {/if}
  </div>

  <div class="axis">
    {#each axisLabels as a (a.ts)}
      <span class="axis-label" style="left: {pct(a.ts)}%;">{a.label}</span>
    {/each}
  </div>

  <div class="legend">
    <span class="legend-item"><span class="legend-dot full"></span>Full backup</span>
    <span class="legend-item">
      <span class="legend-dot delta"></span>Delta {useRibbon ? 'coverage' : 'backup'}
    </span>
    {#if useRibbon}
      <span class="legend-item"><span class="legend-dot gap"></span>Coverage gap</span>
    {/if}
    {#if failedDeltaCount > 0}
      <span class="legend-item"><span class="legend-dot failed"></span>Failed delta</span>
    {/if}
    <span class="legend-item"><span class="legend-dot rp"></span>Restore point</span>
    <span class="legend-item"><span class="legend-dot now"></span>Current LSN</span>
    <span class="legend-item"><span class="legend-dot wal"></span>Last archived WAL (RPO)</span>
  </div>
</div>

<style>
  .timeline {
    position: relative;
    padding: 16px 20px 20px;
    background: var(--bg-surface);
    border: 1px solid var(--border-default);
    border-radius: 4px;
  }
  .head {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 12px;
    margin-bottom: 20px;
  }
  .head-meta {
    font-size: 11px;
    color: var(--text-secondary);
  }
  .range-bar {
    display: inline-flex;
    border: 1px solid var(--border-default);
    border-radius: 4px;
    overflow: hidden;
  }
  .range-btn {
    background: transparent;
    border: 0;
    color: var(--text-secondary);
    font-family: inherit;
    font-size: 11px;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    padding: 4px 10px;
    cursor: pointer;
    transition:
      background 120ms ease,
      color 120ms ease;
  }
  .range-btn + .range-btn {
    border-left: 1px solid var(--border-default);
  }
  .range-btn:hover {
    color: var(--text-primary);
    background: var(--bg-surface-2);
  }
  .range-btn.active {
    color: var(--accent);
    background: rgba(255, 85, 68, 0.08);
  }

  .track {
    position: relative;
    height: 24px;
  }
  .track.top {
    margin-top: 4px;
  }
  .track.bottom {
    height: 14px;
    margin-top: 4px;
  }
  .track-line {
    position: absolute;
    top: 50%;
    left: 0;
    right: 0;
    height: 2px;
    background: var(--border-default);
    transform: translateY(-50%);
  }
  .track-line.subtle {
    height: 1px;
    background: var(--border-subtle);
  }

  .marker {
    position: absolute;
    top: 50%;
    transform: translate(-50%, -50%);
    cursor: pointer;
    transition: transform 120ms ease;
    /* button reset — children override border/background as needed */
    padding: 0;
    border: 0;
    font: inherit;
    color: inherit;
    appearance: none;
  }
  .marker:hover {
    transform: translate(-50%, -50%) scale(1.4);
    z-index: 5;
  }
  .marker:focus-visible {
    outline: 2px solid var(--accent);
    outline-offset: 2px;
  }
  .marker.full {
    width: 12px;
    height: 12px;
    border-radius: 50%;
    background: var(--backup-full);
    border: 2px solid var(--backup-full);
  }
  .marker.restore-point {
    width: 14px;
    height: 18px;
    border-radius: 0;
    border: none;
    background: var(--pitr-marker);
    clip-path: polygon(0 0, 100% 0, 100% 70%, 50% 100%, 0 70%);
  }
  .now-marker {
    position: absolute;
    top: 50%;
    transform: translate(-50%, -50%);
    width: 3px;
    height: 28px;
    background: var(--accent);
    box-shadow: 0 0 12px var(--accent-glow);
  }
  .wal-marker {
    position: absolute;
    top: 50%;
    transform: translate(-50%, -50%);
    width: 3px;
    height: 24px;
    background: var(--text-tertiary);
    opacity: 0.85;
  }
  .rpo-meta {
    margin-left: 8px;
    color: var(--text-secondary);
  }
  .rpo-meta.rpo-success {
    color: var(--success);
  }
  .rpo-meta.rpo-warning {
    color: var(--warning);
  }
  .rpo-lsn {
    font-family: var(--font-mono);
    color: var(--text-tertiary);
  }

  /* Bottom track — tick mode (sparse) */
  .delta-tick {
    position: absolute;
    top: 50%;
    transform: translate(-50%, -50%);
    width: 2px;
    height: 10px;
    background: var(--backup-delta);
    cursor: pointer;
    transition: transform 120ms ease;
    /* button reset */
    padding: 0;
    border: 0;
    font: inherit;
    color: inherit;
    appearance: none;
  }
  .delta-tick:hover {
    transform: translate(-50%, -50%) scaleY(1.4);
    z-index: 5;
  }
  .delta-tick:focus-visible {
    outline: 2px solid var(--accent);
    outline-offset: 2px;
  }
  .delta-tick.failed {
    background: var(--danger);
    height: 12px;
  }

  /* Bottom track — ribbon mode (dense) */
  .ribbon {
    position: absolute;
    top: 50%;
    transform: translateY(-50%);
    height: 8px;
    border-radius: 1px;
  }
  .ribbon.cover {
    background: var(--backup-delta);
    opacity: 0.85;
  }
  .ribbon.gap {
    background: repeating-linear-gradient(
      90deg,
      transparent 0,
      transparent 3px,
      var(--danger) 3px,
      var(--danger) 5px
    );
    opacity: 0.7;
    height: 4px;
  }
  .failed-tick {
    position: absolute;
    top: 50%;
    transform: translate(-50%, -50%);
    width: 2px;
    height: 14px;
    background: var(--danger);
    cursor: pointer;
    /* button reset */
    padding: 0;
    border: 0;
    font: inherit;
    color: inherit;
    appearance: none;
  }
  .failed-tick:hover {
    transform: translate(-50%, -50%) scaleY(1.4);
    z-index: 5;
  }
  .failed-tick:focus-visible {
    outline: 2px solid var(--accent);
    outline-offset: 2px;
  }

  .axis {
    position: relative;
    height: 18px;
    margin-top: 8px;
  }
  .axis-label {
    position: absolute;
    transform: translateX(-50%);
    font-size: 10px;
    color: var(--text-tertiary);
    letter-spacing: 0.05em;
    text-transform: uppercase;
    white-space: nowrap;
  }

  .legend {
    display: flex;
    gap: 20px;
    margin-top: 12px;
    padding-top: 12px;
    border-top: 1px solid var(--border-subtle);
    font-size: 11px;
    color: var(--text-secondary);
    flex-wrap: wrap;
  }
  .legend-item {
    display: inline-flex;
    align-items: center;
    gap: 8px;
  }
  .legend-dot {
    flex-shrink: 0;
  }
  .legend-dot.full {
    width: 10px;
    height: 10px;
    border-radius: 50%;
    background: var(--backup-full);
  }
  .legend-dot.delta {
    width: 16px;
    height: 6px;
    background: var(--backup-delta);
    border-radius: 1px;
  }
  .legend-dot.gap {
    width: 16px;
    height: 4px;
    background: repeating-linear-gradient(
      90deg,
      transparent 0,
      transparent 3px,
      var(--danger) 3px,
      var(--danger) 5px
    );
  }
  .legend-dot.failed {
    width: 2px;
    height: 12px;
    background: var(--danger);
  }
  .legend-dot.rp {
    background: var(--pitr-marker);
    border-radius: 0;
    clip-path: polygon(0 0, 100% 0, 100% 70%, 50% 100%, 0 70%);
    width: 10px;
    height: 12px;
  }
  .legend-dot.now {
    width: 3px;
    height: 12px;
    background: var(--accent);
  }
  .legend-dot.wal {
    width: 3px;
    height: 12px;
    background: var(--text-tertiary);
    opacity: 0.85;
  }
</style>
