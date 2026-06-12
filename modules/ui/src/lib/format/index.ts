// SPDX-License-Identifier: AGPL-3.0-or-later
// en-US formatting helpers. No internationalization layer — locale is fixed.

const LOCALE = 'en-US';

// [K9] All absolute date formats render as ISO 8601 with local offset, e.g.
// `2026-05-02T14:30:00+02:00`. There is only one absolute rendering, so the
// type is narrowed to the variants that are actually meaningful — `relative`
// (distinct output), `datetime`/`short` (identical ISO, kept because callers
// use both names). The previously-advertised `'long'`/`'time'` produced the
// exact same ISO string as `'short'`, a misleading dead surface, and are
// removed.
export function formatDate(
  date: Date | string | number,
  format: 'short' | 'relative' | 'datetime' = 'short',
): string {
  const d = date instanceof Date ? date : new Date(date);
  if (Number.isNaN(d.getTime())) return '—';
  if (format === 'relative') return formatRelative(d);
  return formatIso8601(d);
}

function formatIso8601(d: Date): string {
  const pad = (n: number) => String(n).padStart(2, '0');
  const y = d.getFullYear();
  const mo = pad(d.getMonth() + 1);
  const da = pad(d.getDate());
  const h = pad(d.getHours());
  const mi = pad(d.getMinutes());
  const s = pad(d.getSeconds());
  // getTimezoneOffset returns minutes that must be ADDED to local to reach UTC,
  // so the sign is inverted relative to the ISO 8601 offset.
  const tz = d.getTimezoneOffset();
  const sign = tz <= 0 ? '+' : '-';
  const abs = Math.abs(tz);
  const tzh = pad(Math.floor(abs / 60));
  const tzm = pad(abs % 60);
  return `${y}-${mo}-${da}T${h}:${mi}:${s}${sign}${tzh}:${tzm}`;
}

function formatRelative(d: Date): string {
  const now = Date.now();
  const diffMs = now - d.getTime();
  const sec = Math.round(diffMs / 1000);
  const minute = 60;
  const hour = 60 * minute;
  const day = 24 * hour;
  const week = 7 * day;
  const month = 30 * day;
  const year = 365 * day;

  if (Math.abs(sec) < 10) return 'just now';
  const past = sec >= 0;
  const abs = Math.abs(sec);
  const fmt = (n: number, unit: string) =>
    past ? `${n} ${unit}${n === 1 ? '' : 's'} ago` : `in ${n} ${unit}${n === 1 ? '' : 's'}`;
  if (abs < minute) return fmt(abs, 'second');
  if (abs < hour) return fmt(Math.round(abs / minute), 'minute');
  if (abs < day) return fmt(Math.round(abs / hour), 'hour');
  if (abs < week) return fmt(Math.round(abs / day), 'day');
  if (abs < month) return fmt(Math.round(abs / week), 'week');
  if (abs < year) return fmt(Math.round(abs / month), 'month');
  return fmt(Math.round(abs / year), 'year');
}

export function formatDuration(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds < 0) return '—';
  const s = Math.round(seconds);
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  const rs = s % 60;
  if (m < 60) return rs ? `${m}m ${rs}s` : `${m}m`;
  const h = Math.floor(m / 60);
  const rm = m % 60;
  if (h < 24) return rm ? `${h}h ${rm}m` : `${h}h`;
  const d = Math.floor(h / 24);
  const rh = h % 24;
  return rh ? `${d}d ${rh}h` : `${d}d`;
}

const BYTE_UNITS = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'] as const;
export function formatBytes(bytes: number, decimals = 1): string {
  if (!Number.isFinite(bytes) || bytes < 0) return '—';
  if (bytes === 0) return '0 B';
  const exponent = Math.min(Math.floor(Math.log(bytes) / Math.log(1024)), BYTE_UNITS.length - 1);
  const value = bytes / Math.pow(1024, exponent);
  const fixed = exponent === 0 ? value.toFixed(0) : value.toFixed(decimals);
  return `${fixed} ${BYTE_UNITS[exponent]}`;
}

export function formatNumber(n: number, opts: Intl.NumberFormatOptions = {}): string {
  if (!Number.isFinite(n)) return '—';
  return new Intl.NumberFormat(LOCALE, opts).format(n);
}

export function truncateMid(value: string, max: number): string {
  if (value.length <= max) return value;
  const half = Math.floor((max - 1) / 2);
  return `${value.slice(0, half)}…${value.slice(value.length - (max - half - 1))}`;
}

export function truncate(value: string, max: number): string {
  if (value.length <= max) return value;
  return `${value.slice(0, max)}…`;
}

// Extracts the major[.minor] portion of a Postgres version string.
//
// The agent populates `cluster.pgVersion` from `SELECT version()` which
// returns something like:
//
//   "PostgreSQL 16.13 (Debian 16.13-1.pgdg12+1) on aarch64-unknown-linux-gnu, …"
//
// The build metadata (Debian package id, target triple, gcc version) is
// noise for the cluster overview chip. Strip everything down to "16.13"
// — or "16" if the underlying value is already that short. Falls back
// to the original input when no digit run is found, so tests / callers
// that pass a pre-shortened value (e.g. "16") get it back unchanged.
export function formatPgVersion(value: string | null | undefined): string {
  if (!value) return '—';
  const m = value.match(/(\d+(?:\.\d+)?)/);
  return m?.[1] ?? value;
}
