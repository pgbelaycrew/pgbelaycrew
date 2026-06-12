// SPDX-License-Identifier: AGPL-3.0-or-later
import { describe, it, expect, vi, afterEach } from 'vitest';
import { pct, buildAxisLabels, createNowTicker } from './index';

const DAY_MS = 24 * 60 * 60 * 1000;

describe('pct', () => {
  const rangeMs = 7 * DAY_MS;
  const now = 1_000_000_000_000;
  const rangeStart = now - rangeMs;

  it('clamps below range to 0 and above now to 100', () => {
    expect(pct(rangeStart - 1, rangeStart, rangeMs, now)).toBe(0);
    expect(pct(now + 1, rangeStart, rangeMs, now)).toBe(100);
  });

  it('returns 0 for NaN', () => {
    expect(pct(Number.NaN, rangeStart, rangeMs, now)).toBe(0);
  });

  it('positions the midpoint at 50%', () => {
    expect(pct(rangeStart + rangeMs / 2, rangeStart, rangeMs, now)).toBeCloseTo(50);
  });
});

describe('buildAxisLabels', () => {
  const now = 1_700_000_000_000;

  it('labels the final tick "Now" for a 7d window', () => {
    const labels = buildAxisLabels(7, now - 7 * DAY_MS, 7 * DAY_MS, now);
    expect(labels.at(-1)?.label).toBe('Now');
    expect(labels).toHaveLength(8);
  });

  it('labels the final tick "Now" for a 30d window with 6 ticks', () => {
    const labels = buildAxisLabels(30, now - 30 * DAY_MS, 30 * DAY_MS, now);
    expect(labels).toHaveLength(6);
    expect(labels.at(-1)?.label).toBe('Now');
  });

  it('emits 4-hourly HH:00 ticks for a 1d window', () => {
    const labels = buildAxisLabels(1, now - DAY_MS, DAY_MS, now);
    expect(labels.length).toBeGreaterThan(0);
    for (const l of labels) expect(l.label).toMatch(/^\d{2}:00$/);
  });
});

describe('createNowTicker', () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it('fires onTick on the interval and stops cleanly', () => {
    vi.useFakeTimers();
    const seen: number[] = [];
    const t = createNowTicker((ms) => seen.push(ms), 1000);
    t.start();
    t.start(); // idempotent — must not double-register
    vi.advanceTimersByTime(2500);
    expect(seen).toHaveLength(2);
    t.stop();
    vi.advanceTimersByTime(5000);
    expect(seen).toHaveLength(2);
  });
});
