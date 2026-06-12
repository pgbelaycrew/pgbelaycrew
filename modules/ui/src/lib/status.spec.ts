// SPDX-License-Identifier: AGPL-3.0-or-later
import { describe, it, expect } from 'vitest';
import { statusColor, statusBorderColor } from './status';

describe('statusColor', () => {
  it('maps danger-class tokens to --danger', () => {
    for (const s of ['critical', 'error', 'failure'] as const) {
      expect(statusColor(s)).toBe('var(--danger)');
    }
  });

  it('maps warning-class tokens to --warning', () => {
    for (const s of ['high', 'important', 'warning'] as const) {
      expect(statusColor(s)).toBe('var(--warning)');
    }
  });

  it('maps info-class tokens to --info', () => {
    for (const s of ['medium', 'suggestion', 'info'] as const) {
      expect(statusColor(s)).toBe('var(--info)');
    }
  });

  it('maps success/online and running/offline distinctly', () => {
    expect(statusColor('online')).toBe('var(--success)');
    expect(statusColor('success')).toBe('var(--success)');
    expect(statusColor('running')).toBe('var(--accent)');
    expect(statusColor('offline')).toBe('var(--text-disabled)');
  });

  it('falls back to --text-secondary for low/unknown', () => {
    expect(statusColor('low')).toBe('var(--text-secondary)');
    expect(statusColor('whatever')).toBe('var(--text-secondary)');
  });
});

describe('statusBorderColor', () => {
  it('returns dimmed tokens for the criticality outline', () => {
    expect(statusBorderColor('critical')).toBe('var(--danger-dim)');
    expect(statusBorderColor('high')).toBe('var(--warning-dim)');
    expect(statusBorderColor('medium')).toBe('var(--info-dim)');
    expect(statusBorderColor('low')).toBe('var(--border-default)');
  });
});
