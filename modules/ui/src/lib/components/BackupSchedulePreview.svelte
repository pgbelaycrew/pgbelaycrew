<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { onMount, onDestroy } from 'svelte';
  import TechBadge from './TechBadge.svelte';
  import { cronTimestamps, humanizeCron } from '$lib/format/cron';
  import { formatDate } from '$lib/format';

  export let fullSchedule: string;
  export let deltaSchedule: string | null = null;
  export let lastBackupAt: string | null = null;
  export let nextBackupAt: string | null = null;
  export let windowHours: number = 24;

  // A bare `$: now = Date.now()` has no reactive deps and freezes at mount, so
  // the "Now" marker and the next-N-hours window stop advancing. Tick a value
  // every 30s (same pattern as RestorePointTimeline) and clean up onDestroy.
  let nowTick = Date.now();
  let nowTimer: ReturnType<typeof setInterval> | null = null;
  onMount(() => {
    nowTimer = setInterval(() => {
      nowTick = Date.now();
    }, 30_000);
  });
  onDestroy(() => {
    if (nowTimer) clearInterval(nowTimer);
  });

  $: now = Math.max(nowTick, 0);
  $: rangeFrom = now;
  $: rangeTo = now + windowHours * 60 * 60 * 1000;
  $: rangeMs = rangeTo - rangeFrom;

  function pct(t: number): number {
    if (rangeMs <= 0) return 0;
    return Math.max(0, Math.min(100, ((t - rangeFrom) / rangeMs) * 100));
  }

  $: fullTimes = cronTimestamps(fullSchedule, rangeFrom, rangeTo);
  $: deltaTimes = deltaSchedule ? cronTimestamps(deltaSchedule, rangeFrom, rangeTo) : [];

  // Skip deltas that collide with a full (already counted as a full)
  $: deltaVisible = deltaTimes.filter((t) => !fullTimes.some((f) => Math.abs(f - t) < 60 * 1000));

  // Hour ticks at 4-hour intervals
  $: hourTicks = (() => {
    const out: { ts: number; label: string }[] = [];
    const start = new Date(rangeFrom);
    start.setUTCMinutes(0, 0, 0);
    let t = start.getTime();
    while (t <= rangeTo) {
      const h = new Date(t).getUTCHours();
      if (h % 4 === 0 && t >= rangeFrom) {
        out.push({ ts: t, label: `${h.toString().padStart(2, '0')}:00` });
      }
      t += 60 * 60 * 1000;
    }
    return out;
  })();
</script>

<div class="schedule-preview">
  <div class="rows">
    <div class="row">
      <span class="label">Full</span>
      <TechBadge value={fullSchedule} variant="success" />
      <span class="text-sm text-text-secondary">{humanizeCron(fullSchedule)}</span>
    </div>
    <div class="row">
      <span class="label">Delta</span>
      {#if deltaSchedule}
        <TechBadge value={deltaSchedule} variant="delta" />
        <span class="text-sm text-text-secondary">{humanizeCron(deltaSchedule)}</span>
      {:else}
        <span class="text-sm text-text-tertiary">— no deltas configured</span>
      {/if}
    </div>
  </div>

  <div class="meta">
    <div class="meta-item">
      <span class="meta-label">Last backup</span>
      <span class="meta-value">{lastBackupAt ? formatDate(lastBackupAt, 'relative') : 'never'}</span
      >
    </div>
    <div class="meta-item">
      <span class="meta-label">Next run</span>
      <span class="meta-value">
        {#if fullTimes[0] && fullTimes[0] <= (deltaVisible[0] ?? Infinity)}
          <span class="dot full" aria-hidden="true"></span>full · {formatDate(
            new Date(fullTimes[0]).toISOString(),
            'datetime',
          )}
        {:else if deltaVisible[0]}
          <span class="dot delta" aria-hidden="true"></span>delta · {formatDate(
            new Date(deltaVisible[0]).toISOString(),
            'datetime',
          )}
        {:else if nextBackupAt}
          {formatDate(nextBackupAt, 'datetime')}
        {:else}
          —
        {/if}
      </span>
    </div>
    <div class="meta-item">
      <span class="meta-label">Window</span>
      <span class="meta-value"
        >next {windowHours}h · {fullTimes.length} full · {deltaVisible.length} delta</span
      >
    </div>
  </div>

  <div class="strip" role="img" aria-label={`Schedule preview, next ${windowHours} hours`}>
    <div class="track"></div>
    <span class="now-marker" style="left: 0%;" title="Now"></span>
    {#each fullTimes as t (t)}
      <span
        class="marker full"
        style="left: {pct(t)}%;"
        title={`Full · ${formatDate(new Date(t).toISOString(), 'datetime')}`}
      ></span>
    {/each}
    {#each deltaVisible as t (t)}
      <span
        class="marker delta"
        style="left: {pct(t)}%;"
        title={`Delta · ${formatDate(new Date(t).toISOString(), 'datetime')}`}
      ></span>
    {/each}
  </div>
  <div class="axis">
    {#each hourTicks as tick (tick.ts)}
      <span class="tick" style="left: {pct(tick.ts)}%;">{tick.label}</span>
    {/each}
  </div>

  <div class="legend">
    <span class="legend-item"><span class="legend-dot full"></span>Full backup</span>
    <span class="legend-item"><span class="legend-dot delta"></span>Delta backup</span>
    <span class="legend-item"><span class="legend-dot now"></span>Now</span>
  </div>
</div>

<style>
  .schedule-preview {
    display: flex;
    flex-direction: column;
    gap: 16px;
  }
  .rows {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(280px, 1fr));
    gap: 8px;
  }
  .row {
    display: flex;
    align-items: center;
    gap: 12px;
  }
  .label {
    width: 48px;
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.08em;
    color: var(--text-tertiary);
  }
  .meta {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
    gap: 12px;
    padding: 12px 14px;
    background: var(--bg-base);
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-default);
  }
  .meta-item {
    display: flex;
    flex-direction: column;
    gap: 2px;
  }
  .meta-label {
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.08em;
    color: var(--text-tertiary);
  }
  .meta-value {
    font-size: var(--text-sm);
    color: var(--text-primary);
    display: inline-flex;
    align-items: center;
    gap: 6px;
  }
  .strip {
    position: relative;
    height: 28px;
    margin-top: 12px;
  }
  .track {
    position: absolute;
    top: 50%;
    left: 0;
    right: 0;
    height: 2px;
    background: var(--border-default);
    transform: translateY(-50%);
  }
  .marker {
    position: absolute;
    top: 50%;
    transform: translate(-50%, -50%);
    border-radius: 50%;
    cursor: default;
    transition: transform 120ms ease;
  }
  .marker:hover {
    transform: translate(-50%, -50%) scale(1.4);
    z-index: 5;
  }
  .marker.full {
    width: 12px;
    height: 12px;
    background: var(--backup-full);
    border: 2px solid var(--backup-full);
  }
  .marker.delta {
    width: 8px;
    height: 8px;
    background: var(--backup-delta);
    border: 2px solid var(--backup-delta);
  }
  .now-marker {
    position: absolute;
    top: 50%;
    transform: translate(-50%, -50%);
    width: 3px;
    height: 24px;
    background: var(--accent);
    box-shadow: 0 0 12px var(--accent-glow);
  }
  .axis {
    position: relative;
    height: 16px;
  }
  .tick {
    position: absolute;
    transform: translateX(-50%);
    font-size: 10px;
    color: var(--text-tertiary);
    letter-spacing: 0.05em;
    text-transform: uppercase;
    white-space: nowrap;
  }
  .dot {
    width: 10px;
    height: 10px;
    border-radius: 50%;
    flex-shrink: 0;
  }
  .dot.full {
    background: var(--backup-full);
  }
  .dot.delta {
    background: var(--backup-delta);
    width: 8px;
    height: 8px;
  }
  .legend {
    display: flex;
    gap: 20px;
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
    border-radius: 50%;
    flex-shrink: 0;
  }
  .legend-dot.full {
    width: 10px;
    height: 10px;
    background: var(--backup-full);
  }
  .legend-dot.delta {
    width: 8px;
    height: 8px;
    background: var(--backup-delta);
  }
  .legend-dot.now {
    width: 3px;
    height: 12px;
    background: var(--accent);
    border-radius: 0;
  }
</style>
