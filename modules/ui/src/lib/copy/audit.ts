// SPDX-License-Identifier: AGPL-3.0-or-later
export const auditCopy = {
  list: {
    title: 'Audit log',
    actor: 'Actor',
    action: 'Action',
    resource: 'Resource',
    status: 'Status',
    timestamp: 'Timestamp',
    export: 'Export',
    exportCsv: 'Export CSV',
    exportJson: 'Export JSON',
    exportNdjson: 'Export NDJSON',
    search: 'Search',
  },
  detail: {
    title: 'Audit entry',
    hash: 'Entry hash',
    previousHash: 'Previous hash',
    chainStatus: 'Chain status',
    chainVerified: 'Chain verified',
    chainTampered: 'Chain tampered',
    simulateTampering: 'Simulate tampering (dev)',
    details: 'Details',
  },
} as const;
