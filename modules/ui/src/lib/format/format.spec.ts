// SPDX-License-Identifier: AGPL-3.0-or-later
import { describe, it, expect } from 'vitest';
import {
  formatBytes,
  formatDate,
  formatDuration,
  formatNumber,
  truncateMid,
  truncate,
} from './index';

describe('formatBytes', () => {
  it('formats B/KB/MB/GB/TB', () => {
    expect(formatBytes(0)).toBe('0 B');
    expect(formatBytes(512)).toBe('512 B');
    expect(formatBytes(2048)).toBe('2.0 KB');
    expect(formatBytes(2 * 1024 * 1024)).toBe('2.0 MB');
    expect(formatBytes(3.5 * 1024 * 1024 * 1024)).toBe('3.5 GB');
  });
  it('handles invalid input', () => {
    expect(formatBytes(-5)).toBe('—');
    expect(formatBytes(NaN)).toBe('—');
  });
});

describe('formatDuration', () => {
  it('formats seconds, minutes, hours, days', () => {
    expect(formatDuration(0)).toBe('0s');
    expect(formatDuration(45)).toBe('45s');
    expect(formatDuration(60)).toBe('1m');
    expect(formatDuration(125)).toBe('2m 5s');
    expect(formatDuration(3600)).toBe('1h');
    expect(formatDuration(3700)).toBe('1h 1m');
    expect(formatDuration(86400)).toBe('1d');
    expect(formatDuration(90000)).toBe('1d 1h');
  });
});

describe('formatNumber', () => {
  it('formats with en-US separators', () => {
    expect(formatNumber(1234567)).toBe('1,234,567');
    expect(formatNumber(0)).toBe('0');
  });
});

describe('formatDate', () => {
  const ISO_WITH_OFFSET = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}[+-]\d{2}:\d{2}$/;
  it('emits ISO 8601 with local offset for every absolute format', () => {
    const sample = '2026-05-02T12:30:45Z';
    for (const f of ['short', 'datetime'] as const) {
      const out = formatDate(sample, f);
      expect(out).toMatch(ISO_WITH_OFFSET);
    }
  });
  it('returns "—" for invalid input', () => {
    expect(formatDate('not-a-date', 'datetime')).toBe('—');
  });
  it('still produces relative phrasing for relative mode', () => {
    const out = formatDate(new Date(Date.now() - 5000), 'relative');
    expect(out).not.toMatch(ISO_WITH_OFFSET);
  });
});

describe('truncate helpers', () => {
  it('truncates from end and middle', () => {
    expect(truncate('abcdef', 3)).toBe('abc…');
    expect(truncate('ab', 3)).toBe('ab');
    expect(truncateMid('sha256:abcdef0123456789', 12)).toContain('…');
  });
});
