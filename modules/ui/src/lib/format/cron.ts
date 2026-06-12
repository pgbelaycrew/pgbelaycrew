// SPDX-License-Identifier: AGPL-3.0-or-later
// Lightweight cron utility — only handles the subset used by pgBelayCrew policies:
//   "M H dom mon dow" with M / H supporting `*`, `*/N`, single integers and CSV.
//   `dow` supports `*`, single integers (0–6 Sunday-first), CSV, and `*/N`.
//   `dom` / `mon` are NOT evaluated — only `*` is accepted for them;
//   isValidCron() rejects any other value so previews can't be silently wrong.
//
// Used by:
//   - mock fixture generator (to produce backup history that matches policy)
//   - BackupSchedulePreview.svelte (to draw the next-N-hours visualization)

export interface CronFields {
  minutes: number[];
  hours: number[];
  dows: number[]; // 0 = Sunday
  raw: string;
}

const MINUTE_MS = 60_000;
const HOUR_MS = 3_600_000;
const DAY_MS = 24 * HOUR_MS;

function expandField(field: string, min: number, max: number): number[] {
  if (field === '*') {
    const out: number[] = [];
    for (let i = min; i <= max; i++) out.push(i);
    return out;
  }
  if (field.startsWith('*/')) {
    const step = parseInt(field.slice(2), 10);
    if (!Number.isFinite(step) || step < 1) return [min];
    const out: number[] = [];
    for (let i = min; i <= max; i += step) out.push(i);
    return out;
  }
  if (field.includes(',')) {
    return field
      .split(',')
      .map((v) => parseInt(v, 10))
      .filter((n) => Number.isFinite(n) && n >= min && n <= max);
  }
  // Single number
  const n = parseInt(field, 10);
  if (!Number.isFinite(n) || n < min || n > max) return [min];
  return [n];
}

function parseCron(expr: string): CronFields {
  const parts = expr.trim().split(/\s+/);
  const [m = '*', h = '*', _dom = '*', _mon = '*', dow = '*'] = parts;
  return {
    minutes: expandField(m, 0, 59),
    hours: expandField(h, 0, 23),
    dows: expandField(dow, 0, 6),
    raw: expr,
  };
}

// [K4] Validate a single cron field against [min, max]. Supports the subset
// this module actually evaluates: `*`, `*/N` (N >= 1, within range), a single
// integer, or a CSV of in-range integers. Anything else (negative steps,
// ranges like `1-5`, out-of-range numbers, garbage) is rejected so callers
// don't silently render a plausible-but-wrong preview.
function isValidField(field: string, min: number, max: number): boolean {
  if (field === '*') return true;
  if (field.startsWith('*/')) {
    const step = Number(field.slice(2));
    return Number.isInteger(step) && step >= 1 && step <= max;
  }
  const tokens = field.includes(',') ? field.split(',') : [field];
  if (tokens.length === 0) return false;
  return tokens.every((tok) => {
    if (tok === '') return false;
    const n = Number(tok);
    return Number.isInteger(n) && n >= min && n <= max;
  });
}

export function isValidCron(expr: string): boolean {
  if (!expr) return false;
  const parts = expr.trim().split(/\s+/);
  if (parts.length !== 5) return false;
  const [m, h, dom, mon, dow] = parts as [string, string, string, string, string];
  // [K4] day-of-month and month are NOT evaluated by cronTimestamps (treated
  // as `*`). Rather than silently mis-preview a `0 2 1 * *` (monthly) schedule
  // as daily, reject any non-`*` dom/mon outright so the validation surfaces
  // the unsupported expression to the operator.
  if (dom !== '*') return false;
  if (mon !== '*') return false;
  return (
    isValidField(m, 0, 59) &&
    isValidField(h, 0, 23) &&
    isValidField(dom, 1, 31) &&
    isValidField(mon, 1, 12) &&
    isValidField(dow, 0, 6)
  );
}

/**
 * All UTC timestamps that match `expr` within `[fromMs, toMs]`.
 * Inclusive bounds. Returns sorted ascending.
 */
export function cronTimestamps(expr: string, fromMs: number, toMs: number): number[] {
  if (!isValidCron(expr)) return [];
  const f = parseCron(expr);
  if (f.minutes.length === 0 || f.hours.length === 0 || f.dows.length === 0) return [];

  const start = new Date(fromMs);
  start.setUTCHours(0, 0, 0, 0);
  const out: number[] = [];

  for (let dayMs = start.getTime(); dayMs <= toMs; dayMs += DAY_MS) {
    const d = new Date(dayMs);
    if (!f.dows.includes(d.getUTCDay())) continue;
    for (const h of f.hours) {
      for (const m of f.minutes) {
        const ts = dayMs + h * HOUR_MS + m * MINUTE_MS;
        if (ts >= fromMs && ts <= toMs) out.push(ts);
      }
    }
  }
  out.sort((a, b) => a - b);
  return out;
}

const DOW_LONG = ['Sunday', 'Monday', 'Tuesday', 'Wednesday', 'Thursday', 'Friday', 'Saturday'];
const DOW_SHORT = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'];

function pad2(n: number): string {
  return n.toString().padStart(2, '0');
}

/** Human-readable description like "Daily at 02:00 UTC", "Every 2 hours". */
export function humanizeCron(expr: string): string {
  if (!isValidCron(expr)) return expr;
  const parts = expr.trim().split(/\s+/);
  const [m = '*', h = '*', dom = '*', _mon = '*', dow = '*'] = parts;

  // Every N minutes
  if (m.startsWith('*/') && h === '*' && dom === '*' && dow === '*') {
    const step = parseInt(m.slice(2), 10);
    return `Every ${step} minute${step === 1 ? '' : 's'}`;
  }
  // Every minute
  if (m === '*' && h === '*') {
    return 'Every minute';
  }
  // Every N hours at minute M
  if (h.startsWith('*/') && /^\d+$/.test(m) && dow === '*') {
    const step = parseInt(h.slice(2), 10);
    const minute = parseInt(m, 10);
    if (minute === 0) return `Every ${step} hour${step === 1 ? '' : 's'}`;
    return `Every ${step} hour${step === 1 ? '' : 's'} at :${pad2(minute)}`;
  }
  // Hourly at :MM
  if (h === '*' && /^\d+$/.test(m) && dow === '*') {
    const minute = parseInt(m, 10);
    return minute === 0 ? 'Every hour' : `Every hour at :${pad2(minute)}`;
  }
  // Specific time daily / weekly
  if (/^\d+$/.test(m) && /^\d+$/.test(h)) {
    const minute = parseInt(m, 10);
    const hour = parseInt(h, 10);
    const time = `${pad2(hour)}:${pad2(minute)} UTC`;
    if (dow === '*') return `Daily at ${time}`;
    if (/^\d+$/.test(dow)) {
      const d = parseInt(dow, 10);
      const name = DOW_LONG[d] ?? `dow=${d}`;
      return `Every ${name} at ${time}`;
    }
    if (dow.includes(',')) {
      const days = dow
        .split(',')
        .map((x) => DOW_SHORT[parseInt(x, 10)] ?? x)
        .join(', ');
      return `${days} at ${time}`;
    }
  }
  return `Cron: ${expr}`;
}

/**
 * First match strictly after `afterMs`. Returns null if none in next 60 days.
 *
 * K10: currently only exercised by cron.spec.ts (no production caller). Kept as
 * a tested utility — it is a thin, useful wrapper over cronTimestamps that a
 * "next run" UI will want — rather than deleted along with its spec.
 */
export function nextCronAfter(expr: string, afterMs: number): number | null {
  const window = cronTimestamps(expr, afterMs + 1000, afterMs + 60 * DAY_MS);
  return window.length > 0 ? (window[0] as number) : null;
}
