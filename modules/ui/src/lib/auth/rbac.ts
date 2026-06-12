// SPDX-License-Identifier: AGPL-3.0-or-later
import { get } from 'svelte/store';
import { session, type Role } from '$lib/auth/session';

export type Action =
  | 'cluster.create'
  | 'cluster.delete'
  | 'cluster.edit'
  | 'backup.trigger'
  | 'backup.delete'
  | 'verification.trigger'
  | 'verification.assertions'
  | 'restore.sandbox'
  | 'restore.recover-data'
  | 'restore.recover-data.copy-back'
  | 'restore.cluster.drill'
  | 'restore.cluster.real'
  | 'restore.abort'
  | 'restore-point.create'
  | 'restore-point.create.paranoid'
  | 'restore-point.revert'
  | 'restore-point.delete'
  | 'config.apply'
  | 'config.dryrun'
  | 'config.drift.resolve'
  | 'audit.export'
  | 'compliance.bundle'
  | 'compliance.view'
  | 'approval.grant'
  | 'storage.create'
  | 'storage.update'
  | 'storage.delete'
  | 'storage.test'
  | 'storage.rotate'
  | 'agent.revoke'
  | 'policy.update'
  | 'team.invite'
  | 'team.role.change'
  | 'team.member.remove'
  | 'team.member.suspend';

const ROLES: Record<Role, number> = { viewer: 0, operator: 1, admin: 2 };

export function hasRole(min: Role): boolean {
  const s = get(session);
  if (!s) return false;
  return ROLES[s.role] >= ROLES[min];
}

const MATRIX: Record<Action, Role> = {
  'cluster.create': 'admin',
  'cluster.delete': 'admin',
  'cluster.edit': 'admin',
  'backup.trigger': 'operator',
  'backup.delete': 'admin',
  'verification.trigger': 'operator',
  'verification.assertions': 'operator',
  'restore.sandbox': 'operator',
  'restore.recover-data': 'operator',
  'restore.recover-data.copy-back': 'admin',
  'restore.cluster.drill': 'operator',
  'restore.cluster.real': 'admin',
  'restore.abort': 'operator',
  'restore-point.create': 'operator',
  'restore-point.create.paranoid': 'admin',
  'restore-point.revert': 'admin',
  'restore-point.delete': 'admin',
  'config.apply': 'operator',
  'config.dryrun': 'operator',
  'config.drift.resolve': 'admin',
  'audit.export': 'operator',
  'compliance.bundle': 'admin',
  'compliance.view': 'viewer',
  'approval.grant': 'admin',
  'storage.create': 'admin',
  'storage.update': 'admin',
  'storage.delete': 'admin',
  'storage.test': 'operator',
  'storage.rotate': 'admin',
  'agent.revoke': 'admin',
  'policy.update': 'operator',
  'team.invite': 'admin',
  'team.role.change': 'admin',
  'team.member.remove': 'admin',
  'team.member.suspend': 'admin',
};

export function canDo(action: Action): boolean {
  return hasRole(MATRIX[action]);
}

// ACTIONS is a frozen snapshot of the action→role matrix. Kept as a test
// fixture (rbac.spec.ts asserts the matrix covers the expected action set);
// no production code imports it (K10).
export const ACTIONS = Object.freeze({ ...MATRIX });
