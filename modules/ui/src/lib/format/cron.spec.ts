// SPDX-License-Identifier: AGPL-3.0-or-later
import { describe, it, expect } from 'vitest';
import { cronTimestamps, humanizeCron, isValidCron, nextCronAfter } from './cron';

describe('cron parser', () => {
  it('humanizes common patterns', () => {
    expect(humanizeCron('0 2 * * *')).toBe('Daily at 02:00 UTC');
    expect(humanizeCron('15 2 * * *')).toBe('Daily at 02:15 UTC');
    expect(humanizeCron('0 3 * * 0')).toBe('Every Sunday at 03:00 UTC');
    expect(humanizeCron('0 * * * *')).toBe('Every hour');
    expect(humanizeCron('0 */2 * * *')).toBe('Every 2 hours');
    expect(humanizeCron('*/15 * * * *')).toBe('Every 15 minutes');
    expect(humanizeCron('*/30 * * * *')).toBe('Every 30 minutes');
  });

  it('validates structure', () => {
    expect(isValidCron('0 2 * * *')).toBe(true);
    expect(isValidCron('0 2 * *')).toBe(false);
    expect(isValidCron('')).toBe(false);
  });

  it('validates field contents (K4)', () => {
    // Out-of-range / non-numeric fields are rejected.
    expect(isValidCron('99 2 * * *')).toBe(false); // minute > 59
    expect(isValidCron('0 30 * * *')).toBe(false); // hour > 23
    expect(isValidCron('x 2 * * *')).toBe(false); // non-numeric minute
    expect(isValidCron('0 2 * * 9')).toBe(false); // dow > 6
    expect(isValidCron('*/0 2 * * *')).toBe(false); // step < 1
    // CSV and step forms within range are accepted.
    expect(isValidCron('0,30 2 * * *')).toBe(true);
    expect(isValidCron('*/15 * * * *')).toBe(true);
    expect(isValidCron('0 2 * * 1,3,5')).toBe(true);
    // Unsupported day-of-month / month (anything but *) is rejected so the
    // preview can't silently mis-render a monthly schedule as daily.
    expect(isValidCron('0 2 1 * *')).toBe(false);
    expect(isValidCron('0 2 * 6 *')).toBe(false);
  });

  it('produces matching timestamps within range', () => {
    // 2026-05-01 00:00 UTC -> 2026-05-02 00:00 UTC = 24 hours
    const from = Date.UTC(2026, 4, 1, 0, 0, 0);
    const to = from + 24 * 60 * 60 * 1000;
    // Daily at 02:00 → exactly one match
    const daily = cronTimestamps('0 2 * * *', from, to);
    expect(daily).toHaveLength(1);
    expect(new Date(daily[0]!).getUTCHours()).toBe(2);
    // Every 15 min → 96 matches in 24h
    const fifteen = cronTimestamps('*/15 * * * *', from, to - 1);
    expect(fifteen.length).toBe(96);
    // All minutes are multiples of 15
    for (const t of fifteen) {
      expect(new Date(t).getUTCMinutes() % 15).toBe(0);
    }
  });

  it('handles weekly schedules', () => {
    // 2026-05-03 is a Sunday (UTC). Range: 2026-05-01 → 2026-05-08 (7 days)
    const from = Date.UTC(2026, 4, 1, 0, 0, 0);
    const to = from + 7 * 24 * 60 * 60 * 1000;
    const sundays = cronTimestamps('0 3 * * 0', from, to);
    // One Sunday match in this 7-day window (2026-05-03)
    expect(sundays).toHaveLength(1);
    expect(new Date(sundays[0]!).getUTCDay()).toBe(0);
    expect(new Date(sundays[0]!).getUTCHours()).toBe(3);
  });

  it('finds the next match after a given timestamp', () => {
    const t = Date.UTC(2026, 4, 1, 1, 30, 0); // 01:30 UTC
    const next = nextCronAfter('0 2 * * *', t);
    expect(next).not.toBeNull();
    expect(new Date(next!).getUTCHours()).toBe(2);
    expect(new Date(next!).getUTCMinutes()).toBe(0);
  });
});
