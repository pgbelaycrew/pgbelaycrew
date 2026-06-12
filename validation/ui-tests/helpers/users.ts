// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Default validation-harness accounts. All three share the bcrypt hash of
// "admin" (see ../../config/dex/config.yaml). The console derives the RBAC
// role from the email local-part.
export type Role = 'admin' | 'operator' | 'viewer';

export interface TestUser {
  role: Role;
  email: string;
  password: string;
  /** Path (relative to repo ui-tests root) where the signed-in state is cached. */
  storageState: string;
}

export const USERS: Record<Role, TestUser> = {
  admin: {
    role: 'admin',
    email: 'admin@pgbelaycrew.local',
    password: 'admin',
    storageState: '.auth/admin.json',
  },
  operator: {
    role: 'operator',
    email: 'operator@pgbelaycrew.local',
    password: 'admin',
    storageState: '.auth/operator.json',
  },
  viewer: {
    role: 'viewer',
    email: 'viewer@pgbelaycrew.local',
    password: 'admin',
    storageState: '.auth/viewer.json',
  },
};
