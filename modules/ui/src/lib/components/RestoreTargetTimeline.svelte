<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { createEventDispatcher, onMount, onDestroy } from 'svelte';
  import { formatDate } from '$lib/format';
  import type { BackupRun, RestorePoint } from '$lib/domain';
  import { pct as pctFor, buildAxisLabels, createNowTicker, type RangeOption } from '$lib/timeline';

  export let backups: BackupRun[] = [];
  export let restorePoints: RestorePoint[] = [];
  export let rangeDays: number = 7;
  /** Currently chosen target moment (ms epoch). */
  export let targetMs: number = Date.now();
  /** When true, the track captures pointer events to set the target time. */
  export let interactive: boolean = false;

  const dispatch = createEventDispatcher<{ selectTime: { iso: string; ms: number } }>();

  const RANGES: RangeOption[] = [
    { label: '1d', days: 1 },
    { label: '7d', days: 7 },
    { label: '30d', days: 30 },
  ];

  let trackEl: HTMLElement | null = null;
  let hoverMs: number | null = null;
  let dragging = false;

  // `now` needs a real reactive source — a bare `$: now = Date.now()` has no
  // dependencies, so it freezes at mount and the "Now" ceiling / clamp drift
  // wrong over time. Tick a value every 30s (same pattern as
  // RestorePointTimeline) and clean up the interval onDestroy.
  let nowTick = Date.now();
  const ticker = createNowTicker((ms) => (nowTick = ms));
  onMount(ticker.start);
  onDestroy(ticker.stop);

  $: rangeMs = rangeDays * 24 * 60 * 60 * 1000;
  $: now = Math.max(nowTick, 0);
  $: rangeStart = now - rangeMs;
  $: clampedTarget = Math.min(now, Math.max(rangeStart, targetMs));

  function pct(timestampMs: number): number {
    return pctFor(timestampMs, rangeStart, rangeMs, now);
  }

  function msAt(clientX: number): number | null {
    if (!trackEl) return null;
    const rect = trackEl.getBoundingClientRect();
    if (rect.width === 0) return null;
    const ratio = Math.max(0, Math.min(1, (clientX - rect.left) / rect.width));
    return Math.round(rangeStart + ratio * rangeMs);
  }

  function emit(ms: number): void {
    const iso = new Date(ms).toISOString();
    dispatch('selectTime', { iso, ms });
  }

  function onPointerDown(ev: PointerEvent): void {
    if (!interactive) return;
    const ms = msAt(ev.clientX);
    if (ms === null) return;
    dragging = true;
    trackEl?.setPointerCapture(ev.pointerId);
    emit(ms);
    ev.preventDefault();
  }
  function onPointerMove(ev: PointerEvent): void {
    if (!interactive) return;
    const ms = msAt(ev.clientX);
    if (ms === null) return;
    hoverMs = ms;
    if (dragging) emit(ms);
  }
  function onPointerUp(ev: PointerEvent): void {
    if (!dragging) return;
    dragging = false;
    trackEl?.releasePointerCapture(ev.pointerId);
  }
  function onPointerLeave(): void {
    if (!dragging) hoverMs = null;
  }

  function nudge(deltaMs: number): void {
    const next = Math.max(rangeStart, Math.min(now, clampedTarget + deltaMs));
    emit(next);
  }
  function onKey(ev: KeyboardEvent): void {
    if (!interactive) return;
    const minute = 60 * 1000;
    if (ev.key === 'ArrowLeft') {
      ev.preventDefault();
      nudge(-(ev.shiftKey ? 60 * minute : minute));
    } else if (ev.key === 'ArrowRight') {
      ev.preventDefault();
      nudge(ev.shiftKey ? 60 * minute : minute);
    } else if (ev.key === 'Home') {
      ev.preventDefault();
      emit(rangeStart);
    } else if (ev.key === 'End') {
      ev.preventDefault();
      emit(now);
    }
  }

  $: visibleFulls = backups
    .filter((b) => b.type === 'full' && b.status === 'success')
    .filter((b) => new Date(b.startedAt).getTime() >= rangeStart);
  $: visibleRPs = restorePoints
    .filter((rp) => rp.status !== 'expired' && rp.status !== 'consumed')
    .filter((rp) => new Date(rp.createdAt).getTime() >= rangeStart);

  $: axisLabels = buildAxisLabels(rangeDays, rangeStart, rangeMs, now);
</script>

<div class="rt-timeline" class:interactive aria-label="Target placement timeline">
  {#if interactive}
    <header class="rt-head">
      <span class="rt-help">Click anywhere to set target · drag to fine-tune · ←/→ ±1m</span>
      <div class="rt-range-bar" role="group" aria-label="Time range">
        {#each RANGES as r (r.days)}
          <button
            type="button"
            class="rt-range-btn"
            class:active={r.days === rangeDays}
            on:click={() => (rangeDays = r.days)}
            aria-pressed={r.days === rangeDays}>{r.label}</button
          >
        {/each}
      </div>
    </header>
  {/if}
  <!-- Conditional slider role: when interactive the div behaves as an aria slider;
       Svelte's static analyser can't see the condition, so suppress the noisy
       tabindex warning explicitly. -->
  <!-- svelte-ignore a11y-no-noninteractive-tabindex -->
  <div
    class="rt-track"
    bind:this={trackEl}
    on:pointerdown={onPointerDown}
    on:pointermove={onPointerMove}
    on:pointerup={onPointerUp}
    on:pointerleave={onPointerLeave}
    on:keydown={onKey}
    role={interactive ? 'slider' : undefined}
    tabindex={interactive ? 0 : undefined}
    aria-valuenow={interactive ? clampedTarget : undefined}
    aria-valuemin={interactive ? rangeStart : undefined}
    aria-valuemax={interactive ? now : undefined}
    aria-valuetext={interactive
      ? formatDate(new Date(clampedTarget).toISOString(), 'datetime')
      : undefined}
  >
    <div class="rt-line"></div>
    {#each visibleFulls as b (b.id)}
      <span
        class="rt-marker full"
        style="left: {pct(new Date(b.startedAt).getTime())}%;"
        title={`Full · ${formatDate(b.startedAt, 'datetime')}`}
      ></span>
    {/each}
    {#each visibleRPs as rp (rp.id)}
      <span
        class="rt-marker rp"
        style="left: {pct(new Date(rp.createdAt).getTime())}%;"
        title={`${rp.displayName} · ${rp.mode}`}
      ></span>
    {/each}
    <span class="rt-now" style="left: 100%;" title="Now"></span>
    {#if interactive && hoverMs !== null}
      <span class="rt-hover" style="left: {pct(hoverMs)}%;"></span>
      <span class="rt-hover-label" style="left: {pct(hoverMs)}%;">
        {formatDate(new Date(hoverMs).toISOString(), 'datetime')}
      </span>
    {/if}
    <span
      class="rt-target"
      class:active={interactive}
      style="left: {pct(clampedTarget)}%;"
      title={`Target · ${formatDate(new Date(clampedTarget).toISOString(), 'datetime')}`}
    ></span>
  </div>
  <div class="rt-axis">
    {#each axisLabels as a, i (a.ts)}
      <!--
        First/last labels would otherwise overflow the track because they
        sit at left:0% / left:100% with transform:translateX(-50%) — half
        of the label ends up outside the container. Anchor the edges
        instead and keep the middle ticks centred on their tick position.
      -->
      <span
        class="rt-axis-label"
        class:edge-left={i === 0}
        class:edge-right={i === axisLabels.length - 1}
        style="left: {pct(a.ts)}%;">{a.label}</span
      >
    {/each}
  </div>
  <div class="rt-legend">
    <span class="rt-legend-item"><span class="rt-dot full"></span>Full backup</span>
    <span class="rt-legend-item"><span class="rt-dot rp"></span>Restore point</span>
    <span class="rt-legend-item"><span class="rt-dot target"></span>Target</span>
    <span class="rt-legend-item"><span class="rt-dot now"></span>Now</span>
  </div>
</div>

<style>
  .rt-timeline {
    background: var(--bg-base);
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-sm);
    padding: 16px 16px 12px;
    display: flex;
    flex-direction: column;
    gap: 6px;
  }
  .rt-timeline.interactive {
    border-color: var(--border-default);
  }
  .rt-head {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 12px;
    margin-bottom: 6px;
  }
  .rt-help {
    font-size: 10px;
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .rt-range-bar {
    display: inline-flex;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-sm);
    overflow: hidden;
  }
  .rt-range-btn {
    background: transparent;
    border: 0;
    color: var(--text-secondary);
    font-family: inherit;
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    padding: 3px 10px;
    cursor: pointer;
    transition:
      color 120ms ease,
      background 120ms ease;
  }
  .rt-range-btn + .rt-range-btn {
    border-left: 1px solid var(--border-default);
  }
  .rt-range-btn:hover {
    color: var(--text-primary);
    background: var(--bg-surface-2);
  }
  .rt-range-btn.active {
    color: var(--accent);
    background: rgba(255, 85, 68, 0.08);
  }
  .rt-track {
    position: relative;
    height: 28px;
    touch-action: none;
  }
  .rt-timeline.interactive .rt-track {
    cursor: crosshair;
  }
  .rt-timeline.interactive .rt-track:focus-visible {
    outline: 2px solid var(--accent);
    outline-offset: 4px;
    border-radius: 2px;
  }
  .rt-line {
    position: absolute;
    left: 0;
    right: 0;
    top: 50%;
    height: 1px;
    background: var(--border-default);
    transform: translateY(-50%);
    pointer-events: none;
  }
  .rt-marker {
    position: absolute;
    top: 50%;
    transform: translate(-50%, -50%);
    pointer-events: none;
  }
  .rt-marker.full {
    width: 10px;
    height: 10px;
    border-radius: 50%;
    background: var(--backup-full);
  }
  .rt-marker.rp {
    width: 12px;
    height: 14px;
    background: var(--pitr-marker);
    clip-path: polygon(0 0, 100% 0, 100% 70%, 50% 100%, 0 70%);
  }
  .rt-now {
    position: absolute;
    top: 50%;
    transform: translate(-50%, -50%);
    width: 2px;
    height: 24px;
    background: var(--text-tertiary);
    pointer-events: none;
  }
  .rt-target {
    position: absolute;
    top: 50%;
    transform: translate(-50%, -50%);
    width: 3px;
    height: 32px;
    background: var(--accent);
    box-shadow: 0 0 12px var(--accent-glow, rgba(255, 85, 68, 0.55));
    transition: left 160ms ease;
    pointer-events: none;
  }
  .rt-target.active {
    width: 4px;
    box-shadow: 0 0 14px var(--accent-glow, rgba(255, 85, 68, 0.7));
  }
  .rt-hover {
    position: absolute;
    top: 0;
    bottom: 0;
    width: 1px;
    background: var(--text-tertiary);
    opacity: 0.6;
    pointer-events: none;
  }
  .rt-hover-label {
    position: absolute;
    top: -22px;
    transform: translateX(-50%);
    font-family: var(--font-mono);
    font-size: 10px;
    color: var(--text-secondary);
    background: var(--bg-surface-2);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-sm);
    padding: 1px 6px;
    white-space: nowrap;
    pointer-events: none;
  }
  .rt-axis {
    position: relative;
    height: 14px;
  }
  .rt-axis-label {
    position: absolute;
    top: 0;
    transform: translateX(-50%);
    font-size: 10px;
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
    white-space: nowrap;
  }
  .rt-axis-label.edge-left {
    transform: translateX(0);
  }
  .rt-axis-label.edge-right {
    transform: translateX(-100%);
  }
  .rt-legend {
    display: flex;
    gap: 14px;
    flex-wrap: wrap;
    font-size: 10px;
    color: var(--text-tertiary);
    margin-top: 4px;
  }
  .rt-legend-item {
    display: inline-flex;
    align-items: center;
    gap: 6px;
  }
  .rt-dot.full {
    width: 8px;
    height: 8px;
    border-radius: 50%;
    background: var(--backup-full);
  }
  .rt-dot.rp {
    width: 9px;
    height: 11px;
    background: var(--pitr-marker);
    clip-path: polygon(0 0, 100% 0, 100% 70%, 50% 100%, 0 70%);
  }
  .rt-dot.target {
    width: 2px;
    height: 12px;
    background: var(--accent);
  }
  .rt-dot.now {
    width: 2px;
    height: 12px;
    background: var(--text-tertiary);
  }
</style>
