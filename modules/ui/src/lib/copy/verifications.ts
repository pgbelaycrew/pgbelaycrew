// SPDX-License-Identifier: AGPL-3.0-or-later
export const verificationsCopy = {
  list: {
    title: 'Verifications',
    triggerVerification: 'Trigger verification',
    configureScenarios: 'Configure scenarios',
  },
  scenarios: {
    title: 'Verification scenarios',
    subtitle: 'Configure how each level runs before triggering it.',
    save: 'Save scenarios',
    scenarioVersionLabel: 'scenario',
    editLink: 'Edit scenario',
    levelDescription: {
      L2: 'Structural restore — confirm the database starts and basic schemas are present.',
      L3: 'Functional checks — schema integrity and broad assertions on critical tables.',
      L4: 'Workload replay — full business assertions with realistic load.',
    },
  },
  fields: {
    level: 'Level',
    status: 'Status',
    backup: 'Backup',
    sandboxDriver: 'Sandbox',
    rtoMeasured: 'RTO measured',
    startedAt: 'Started at',
    duration: 'Duration',
  },
  levels: {
    L1: 'L1 — restore only',
    L2: 'L2 — connect & query',
    L3: 'L3 — assertions',
    L4: 'L4 — workload replay',
  },
  detail: {
    assertionResults: 'Assertion results',
    downloadAttestation: 'Download attestation',
    logsTitle: 'Logs',
  },
  assertions: {
    title: 'Assertions',
    new: 'New assertion',
    test: 'Test assertion',
    sql: 'SQL query',
    expected: 'Expected',
    actual: 'Actual',
  },
  dashboard: {
    coverage: 'Clusters tested < 30 days',
    successRate: 'Success rate (30d)',
    medianRto: 'Median RTO',
    rtoDrift: 'Monthly RTO drift',
  },
} as const;
