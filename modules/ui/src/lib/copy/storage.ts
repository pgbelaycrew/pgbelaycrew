// SPDX-License-Identifier: AGPL-3.0-or-later
export const storageCopy = {
  list: {
    title: 'Storage backends',
    create: 'Create storage backend',
  },
  fields: {
    type: 'Type',
    provider: 'Provider',
    endpoint: 'Endpoint',
    region: 'Region',
    bucket: 'Bucket',
    accessKey: 'Access key',
    secretKey: 'Secret key',
    versioning: 'Versioning',
    objectLock: 'Object lock',
    lastChecked: 'Last checked',
    clustersUsing: 'Clusters using',
    usage: 'Used',
  },
  test: {
    label: 'Test connection',
    headOk: 'HEAD bucket',
    putOk: 'PUT allowed',
    versioningOn: 'Versioning enabled',
    versioningOff: 'Versioning disabled',
    objectLockOn: 'Object Lock enabled',
    objectLockOff: 'Object Lock disabled',
  },
  rotate: {
    title: 'Rotate credentials',
    steps: {
      add: 'Add new',
      validate: 'Validate',
      deactivate: 'Deactivate old',
      confirm: 'Confirm',
    },
  },
  delete: {
    blocked: 'Cannot delete: clusters reference this backend.',
  },
} as const;
