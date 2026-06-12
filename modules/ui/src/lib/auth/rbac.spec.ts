// SPDX-License-Identifier: AGPL-3.0-or-later
import { describe, it, expect, beforeEach } from 'vitest';
import { canDo, hasRole, ACTIONS } from './rbac';
import { session } from './session';

describe('rbac', () => {
  beforeEach(() => {
    session.logout();
  });

  it('allows nothing when not logged in', () => {
    expect(canDo('cluster.create')).toBe(false);
    expect(hasRole('viewer')).toBe(false);
  });

  it('viewer can view but not act', () => {
    session.set({ role: 'viewer', name: 'v', email: 'v@x' });
    expect(hasRole('viewer')).toBe(true);
    expect(hasRole('operator')).toBe(false);
    expect(canDo('compliance.view')).toBe(true);
    expect(canDo('cluster.create')).toBe(false);
    expect(canDo('backup.trigger')).toBe(false);
  });

  it('operator can trigger backups, verifications, restore points', () => {
    session.set({ role: 'operator', name: 'o', email: 'o@x' });
    expect(canDo('backup.trigger')).toBe(true);
    expect(canDo('verification.trigger')).toBe(true);
    expect(canDo('restore-point.create')).toBe(true);
    expect(canDo('restore-point.create.paranoid')).toBe(false);
    expect(canDo('cluster.delete')).toBe(false);
  });

  it('admin can do everything', () => {
    session.set({ role: 'admin', name: 'a', email: 'a@x' });
    expect(canDo('cluster.delete')).toBe(true);
    expect(canDo('restore.cluster.real')).toBe(true);
    expect(canDo('approval.grant')).toBe(true);
    expect(canDo('compliance.bundle')).toBe(true);
  });

  it('matrix covers all actions', () => {
    expect(Object.keys(ACTIONS).length).toBeGreaterThanOrEqual(20);
  });
});
