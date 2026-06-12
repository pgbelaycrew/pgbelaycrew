// SPDX-License-Identifier: AGPL-3.0-or-later
export const teamCopy = {
  list: {
    title: 'Team',
    subtitle:
      'Members and pending invites for this tenant. Roles gate destructive actions across the console.',
    invite: 'Invite member',
    members: 'Members',
    invites: 'Pending invites',
    emptyMembers: 'No members yet — invite someone to start.',
    emptyInvites: 'No pending invites.',
  },
  fields: {
    name: 'Name',
    email: 'Email',
    role: 'Role',
    status: 'Status',
    addedAt: 'Added',
    lastActiveAt: 'Last active',
    invitedBy: 'Invited by',
    expiresAt: 'Expires',
  },
  roles: {
    viewer: 'Viewer',
    operator: 'Operator',
    admin: 'Admin',
    descriptions: {
      viewer: 'Read-only access. Can view clusters, audit, and compliance.',
      operator: 'Run backups, verifications, sandbox restores, apply config.',
      admin: 'Full control: cluster lifecycle, restore-cluster, team and storage management.',
    },
  },
  invite: {
    title: 'Invite a new member',
    emailLabel: 'Email',
    emailPlaceholder: 'name@example.com',
    roleLabel: 'Role',
    submit: 'Send invite',
    success: 'Invite sent — share the token below once.',
    tokenNotice: 'Share this token with the invitee. It will not be shown again.',
  },
  remove: {
    title: 'Remove member',
    body: 'This revokes their access immediately. Audit history is preserved.',
    confirmHint: 'Type the email to confirm:',
    submit: 'Remove member',
    success: 'Member removed.',
  },
  suspend: {
    suspendLabel: 'Suspend',
    reactivateLabel: 'Reactivate',
    suspendSuccess: 'Member suspended.',
    reactivateSuccess: 'Member reactivated.',
  },
  changeRole: {
    success: 'Role updated.',
    confirmDemoteAdmin:
      'Demoting an admin removes their ability to manage the team and clusters. Continue?',
  },
  errors: {
    badEmail: 'Invalid email.',
    duplicateMember: 'A member with this email already exists.',
    duplicateInvite: 'An invite is already pending for this email.',
    lastAdmin: 'Cannot remove the last admin.',
    selfRemove: 'You cannot remove yourself.',
  },
} as const;
