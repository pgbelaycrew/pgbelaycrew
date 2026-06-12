// SPDX-License-Identifier: AGPL-3.0-or-later
// Shared timeline math + helpers consumed by RestorePointTimeline and
// RestoreTargetTimeline (L5). Both components previously carried near-identical
// copies of `pct()`, the `axisLabels` IIFE, and the `nowTick` ticking helper —
// and the `Date.now()` reactivity bug (L2) had been fixed in one copy but not
// the other. Centralising removes that drift hazard while keeping each
// component's own RANGES labels (they differ: '24h' vs '1d') local.

export type RangeOption = { label: string; days: number };
export type AxisLabel = { ts: number; label: string };

const HOUR_MS = 60 * 60 * 1000;
const LOCALE = 'en-US';

/**
 * Position a timestamp (ms epoch) as a 0–100 percentage across a window that
 * spans [rangeStart, now] of width rangeMs. Out-of-range timestamps clamp to
 * the edges; NaN renders at the left edge.
 */
export function pct(timestampMs: number, rangeStart: number, rangeMs: number, now: number): number {
  if (Number.isNaN(timestampMs)) return 0;
  if (timestampMs < rangeStart) return 0;
  if (timestampMs > now) return 100;
  return ((timestampMs - rangeStart) / rangeMs) * 100;
}

/**
 * Build the axis tick labels for a given range. Granularity scales with the
 * window: 4-hourly for ≤1d, daily for ≤7d, weekly (5 ticks) otherwise. The
 * final tick is always labelled "Now".
 */
export function buildAxisLabels(
  rangeDays: number,
  rangeStart: number,
  rangeMs: number,
  now: number,
): AxisLabel[] {
  const out: AxisLabel[] = [];
  if (rangeDays <= 1) {
    const start = new Date(rangeStart);
    start.setUTCMinutes(0, 0, 0);
    let t = start.getTime();
    while (t <= now) {
      const h = new Date(t).getUTCHours();
      if (h % 4 === 0 && t >= rangeStart) {
        out.push({ ts: t, label: `${h.toString().padStart(2, '0')}:00` });
      }
      t += HOUR_MS;
    }
  } else if (rangeDays <= 7) {
    for (let i = 0; i <= rangeDays; i++) {
      const ts = rangeStart + (i / rangeDays) * rangeMs;
      out.push({
        ts,
        label:
          i === rangeDays
            ? 'Now'
            : new Date(ts).toLocaleDateString(LOCALE, { weekday: 'short', day: '2-digit' }),
      });
    }
  } else {
    for (let i = 0; i <= 5; i++) {
      const ts = rangeStart + (i / 5) * rangeMs;
      out.push({
        ts,
        label:
          i === 5
            ? 'Now'
            : new Date(ts).toLocaleDateString(LOCALE, { month: 'short', day: '2-digit' }),
      });
    }
  }
  return out;
}

/**
 * A ticking "now" source. `Date.now()` has no reactive dependencies, so a bare
 * `$: now = Date.now()` freezes at mount and the right edge of the track drifts
 * wrong over time (L2). Components call `start()` in onMount and `stop()` in
 * onDestroy, and read `.value` through a reactive `let nowTick` they update in
 * the callback. Returns ms-epoch on each tick.
 */
export function createNowTicker(
  onTick: (nowMs: number) => void,
  intervalMs = 30_000,
): { start: () => void; stop: () => void } {
  let timer: ReturnType<typeof setInterval> | null = null;
  return {
    start() {
      if (timer) return;
      timer = setInterval(() => onTick(Date.now()), intervalMs);
    },
    stop() {
      if (timer) {
        clearInterval(timer);
        timer = null;
      }
    },
  };
}
