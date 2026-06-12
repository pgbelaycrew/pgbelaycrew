// SPDX-License-Identifier: AGPL-3.0-or-later
export const configurationCopy = {
  tabs: {
    overview: 'Overview',
    findings: 'Findings',
    profiles: 'Profiles',
    drift: 'Drift',
    history: 'History',
    enroll: 'Enroll',
  },
  score: {
    label: 'Configuration health',
    breakdown: 'Findings breakdown',
    critical: 'Critical',
    important: 'Important',
    suggestion: 'Suggestion',
    info: 'Info',
  },
  findings: {
    title: 'Findings',
    open: 'Open',
    resolved: 'Resolved',
    ignored: 'Ignored',
    severity: 'Severity',
    impact: 'Impact',
    recommendation: 'Recommendation',
    applyFix: 'Apply fix',
    ignore: 'Ignore',
    ignoreJustification: 'Justification (required)',
  },
  profiles: {
    title: 'Profiles',
    apply: 'Apply profile',
    createCustom: 'Create custom',
    workload: 'Workload',
    dryRun: 'Dry run',
    estimate: 'Impact estimate',
    surveillance: '24h surveillance',
  },
  drift: {
    title: 'Drift',
    mode: 'Mode',
    resolve: 'Resolve drift',
    nothingPending: 'No pending drift events',
  },
  history: {
    title: 'History',
    rollback: 'Rollback to this version',
  },
  enroll: {
    title: 'Enrolled agents',
    empty: 'No agents enrolled in this cluster yet.',
    addAgent: 'Enroll new agent',
    addCardLabel: 'Click to mint an enrollment token and copy the install command',
    unenroll: 'Unregister',
    unenrollConfirm:
      'Revoke this agent? Its certificate will be added to the CRL and the host will go offline within ~5 minutes. ' +
      'To stop wal-g from shipping WAL locally too, run `pgbelaycrew-agent unenroll` on the host afterwards — ' +
      'it removes the wal-g config and the archive_command wrapper.',
    modalTitle: 'Enroll a new agent',
    modalIntro:
      'Install the agent on the target host, then run the command below. The token bundles the console URL and a CA fingerprint that the agent pins during the TLS handshake — no separate --console flag is needed. TTL is 1 hour.',
    machineIdHelp:
      'Duplicate enrollments are detected by the host’s /etc/machine-id. Reinstalling a VM regenerates this id; cloning one without resetting it will be rejected.',
    machineIdLabel: 'machine-id',
    machineIdLegacy: 'legacy (pre-machine-id)',
  },
} as const;
