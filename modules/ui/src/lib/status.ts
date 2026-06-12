// SPDX-License-Identifier: AGPL-3.0-or-later
// Centralised status → CSS-token colour map (L7). CriticalityBadge,
// SeverityBadge, StatusDot and AuditRow each carried their own copy of the
// same semantic mapping (critical→danger, high/important→warning, …). This is
// the single source of truth; components consume `statusColor()` for the
// foreground colour and `statusBorderColor()` for the dimmed border variant,
// keeping structural CSS (dot shapes, animations, layout) local.
//
// Visual output is unchanged: the returned strings are the exact `var(--…)`
// tokens the components previously hard-coded in their scoped CSS.

/** Severity-/status-class tokens used across badges and dots. */
export type StatusToken =
  // criticality
  | 'critical'
  | 'high'
  | 'medium'
  | 'low'
  // finding severity
  | 'important'
  | 'suggestion'
  | 'info'
  // dot / run status
  | 'online'
  | 'success'
  | 'warning'
  | 'error'
  | 'failure'
  | 'running'
  | 'offline'
  | (string & NonNullable<unknown>);

/** Foreground (text + dot fill) colour token for a status. */
export function statusColor(status: StatusToken): string {
  switch (status) {
    case 'critical':
    case 'error':
    case 'failure':
      return 'var(--danger)';
    case 'high':
    case 'important':
    case 'warning':
      return 'var(--warning)';
    case 'medium':
    case 'suggestion':
    case 'info':
      return 'var(--info)';
    case 'online':
    case 'success':
      return 'var(--success)';
    case 'running':
      return 'var(--accent)';
    case 'offline':
      return 'var(--text-disabled)';
    case 'low':
    default:
      return 'var(--text-secondary)';
  }
}

/** Dimmed border-colour token for the criticality badge outline. */
export function statusBorderColor(status: StatusToken): string {
  switch (status) {
    case 'critical':
      return 'var(--danger-dim)';
    case 'high':
      return 'var(--warning-dim)';
    case 'medium':
      return 'var(--info-dim)';
    default:
      return 'var(--border-default)';
  }
}
