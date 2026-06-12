<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { page } from '$app/stores';
  import { onMount, onDestroy } from 'svelte';
  import { events } from '$lib/stores/events';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import Section from '$lib/components/Section.svelte';
  import KPI from '$lib/components/KPI.svelte';
  import SeverityBadge from '$lib/components/SeverityBadge.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import Button from '$lib/components/Button.svelte';
  import Modal from '$lib/components/Modal.svelte';
  import BackupSchedulePreview from '$lib/components/BackupSchedulePreview.svelte';
  import WalgConfigPanel from '$lib/components/WalgConfigPanel.svelte';
  import { apiClient } from '$lib/api';
  import { clustersStore, ensureClustersLoaded } from '$lib/stores/clusters';
  import { canDo } from '$lib/auth/rbac';
  import { configurationCopy } from '$lib/copy/configuration';
  import { commonCopy } from '$lib/copy/common';
  import { toasts } from '$lib/stores/toasts';
  import { session } from '$lib/auth/session';
  import { clustersCopy } from '$lib/copy/clusters';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import type { Finding, ConfigProfile, DriftEvent, Policy, Agent } from '$lib/domain';
  import { formatDate, formatDuration } from '$lib/format';

  type ConfigTab = 'overview' | 'findings' | 'profiles' | 'drift' | 'history' | 'enroll';
  $: id = $page.params.id ?? '';
  let tab: ConfigTab = 'overview';
  const tabOptions: ConfigTab[] = [
    'overview',
    'findings',
    'profiles',
    'drift',
    'history',
    'enroll',
  ];
  let findings: Finding[] = [];
  let profiles: ConfigProfile[] = [];
  let drifts: DriftEvent[] = [];
  // Drift tab only ever surfaces pending events — once resolved, a drift
  // is historical and shouldn't add noise to the "what do I need to fix"
  // list. We also flatten the walg_env / postgres_settings sections of
  // the diff into an array the template can iterate without indexing
  // into a record by a dynamic string key.
  type DriftSection = {
    label: string;
    added: [string, unknown][];
    removed: [string, unknown][];
    changed: [string, { from: unknown; to: unknown }][];
  };
  function flattenDriftSections(d: DriftEvent): DriftSection[] {
    const order: { key: keyof DriftEvent['diff']; label: string }[] = [
      { key: 'walg_env', label: 'wal-g env' },
      { key: 'postgres_settings', label: 'postgres settings' },
    ];
    const out: DriftSection[] = [];
    for (const { key, label } of order) {
      const s = d.diff?.[key];
      if (!s) continue;
      const added = Object.entries(s.added ?? {});
      const removed = Object.entries(s.removed ?? {});
      const changed = Object.entries(s.changed ?? {}) as [string, { from: unknown; to: unknown }][];
      if (!added.length && !removed.length && !changed.length) continue;
      out.push({ label, added, removed, changed });
    }
    return out;
  }
  $: pendingDrifts = drifts.filter((d) => d.status === 'pending');
  let history: Policy[] = [];
  let storageBackends: import('$lib/domain').StorageBackend[] = [];
  let score = { score: 0, breakdown: { critical: 0, important: 0, suggestion: 0, info: 0 } };
  let applyOpen = false;
  let applyBusy = false;
  let chosenProfile: ConfigProfile | null = null;
  let ignoring: Finding | null = null;
  let justification = '';

  // Per-section editors
  let editPolicyOpen = false;
  let editRuntimeOpen = false;
  let editTargetsOpen = false;
  // Drafts mirror the latest policy / cluster while the modal is open
  let policyDraft = {
    fullSchedule: '',
    deltaSchedule: '' as string | '',
    retentionDays: 30,
    retentionMinFulls: 3,
  };
  let runtimeDraft = {
    compression: 'zstd' as 'zstd' | 'lz4' | 'none',
    encryption: true,
  };
  let targetsDraft = { rtoTargetSeconds: 600, rpoTargetSeconds: 60 };
  let savingPolicy = false;
  let savingRuntime = false;
  let savingTargets = false;

  // Raw JSON advanced editor
  let rawOpen = false;
  let rawText = '';

  // Enroll tab — agent list, unenroll confirm, and the "mint a token"
  // modal that mirrors the cluster-creation wizard's step 4 UX.
  let agents: Agent[] = [];
  let agentsLoading = false;
  let unenrollTarget: Agent | null = null;
  let unenrollOpen = false;
  let unenrollBusy = false;
  // Modal owns the open boolean; clear the target as soon as it closes
  // so a stale hostname doesn't flicker on the next open.
  $: if (!unenrollOpen) unenrollTarget = null;
  let enrollOpen = false;
  let enrollMinting = false;
  let enrollToken = '';
  let enrollCompound = '';
  let enrollConsoleUrl = '';
  let enrollCaFingerprint = '';
  let enrollExpires = 0;
  let enrollRevealed = false;
  $: enrollCommand = enrollCompound
    ? `pgbelaycrew-agent enroll --token=${enrollCompound}`
    : enrollToken
      ? `pgbelaycrew-agent enroll --token=${enrollToken} --console=${enrollConsoleUrl || '<console-url>'}`
      : '';

  // Danger zone — request cluster deletion. Lives here (rather than in the
  // top-of-page actions row) because it's a rare admin-only operation that
  // requires approval from another admin. The pending banner + approve/cancel buttons
  // stay in the cluster layout so they're visible across every sub-page.
  // `cluster` is already derived further down in this script.
  $: currentEmail = $session?.email ?? '';
  let requestDeleteOpen = false;
  let submittingDeleteRequest = false;
  let deletionReason = '';

  async function submitDeleteRequest() {
    if (!cluster || !currentEmail) return;
    submittingDeleteRequest = true;
    try {
      const trimmed = deletionReason.trim();
      const r = await apiClient.clusters.requestDelete(cluster.id, {
        actor: currentEmail,
        reason: trimmed.length > 0 ? trimmed : null,
      });
      if (r.ok) {
        toasts.info(
          `Deletion requested for ${cluster.name}. Awaiting approval from another admin.`,
        );
        deletionReason = '';
        requestDeleteOpen = false;
      } else {
        toasts.error(r.reason ?? 'Could not record deletion request.');
      }
    } finally {
      submittingDeleteRequest = false;
    }
  }

  async function loadAgents() {
    agentsLoading = true;
    try {
      agents = await apiClient.agents.listForCluster(id);
    } catch (e) {
      toasts.error(`Load agents: ${(e as Error).message ?? e}`);
    } finally {
      agentsLoading = false;
    }
  }

  function askUnenroll(a: Agent) {
    unenrollTarget = a;
    unenrollOpen = true;
  }
  async function confirmUnenroll() {
    if (!unenrollTarget) return;
    unenrollBusy = true;
    try {
      const res = await apiClient.agents.revoke(unenrollTarget.id);
      if (!res.ok) throw new Error('revoke endpoint returned non-ok');
      toasts.success(`Agent ${unenrollTarget.hostname} revoked`);
      unenrollOpen = false;
      await loadAgents();
    } catch (e) {
      toasts.error(`Revoke failed: ${(e as Error).message ?? e}`);
    } finally {
      unenrollBusy = false;
    }
  }

  async function openEnroll() {
    enrollOpen = true;
    enrollMinting = true;
    enrollToken = enrollCompound = enrollConsoleUrl = enrollCaFingerprint = '';
    enrollRevealed = false;
    try {
      const t = await apiClient.clusters.enrollToken(id);
      enrollToken = t.token;
      enrollCompound = t.compoundToken;
      enrollConsoleUrl = t.consoleUrl;
      enrollCaFingerprint = t.caFingerprint;
      enrollExpires = t.ttlSeconds;
    } catch (e) {
      toasts.error(`Mint enrollment token: ${(e as Error).message ?? e}`);
    } finally {
      enrollMinting = false;
    }
  }
  let rawError = '';
  let savingRaw = false;

  // Active policy for every cluster, used to derive how many clusters are
  // running each profile (the "Used by N of M clusters" line on the profile
  // cards). Keyed by cluster ID. `null` means we asked but the cluster has
  // no active policy yet.
  let clusterPolicies = new Map<string, Policy | null>();
  // [M1] The cross-cluster "used by N clusters" count is an O(clusters)
  // policy fetch storm — the single most expensive thing this page does. It
  // is only consumed by the profile cards, so we defer it until the profiles
  // tab is actually shown (and fetch it at most once per visit), instead of
  // running it on every load(): mount, id change, and after each edit.
  let clusterPoliciesLoaded = false;
  let clusterPoliciesInFlight = false;

  async function refreshClusterPolicies() {
    if (clusterPoliciesInFlight) return;
    clusterPoliciesInFlight = true;
    try {
      const list = $clustersStore;
      const entries = await Promise.all(
        list.map(async (c) => {
          try {
            return [c.id, await apiClient.policies.get(c.id)] as const;
          } catch {
            return [c.id, null] as const;
          }
        }),
      );
      clusterPolicies = new Map(entries);
      clusterPoliciesLoaded = true;
    } finally {
      clusterPoliciesInFlight = false;
    }
  }

  // Lazily fetch the cross-cluster policy map the first time the profiles
  // tab is opened. SSE profile mutations below also re-run it, but only when
  // the profiles tab is currently active.
  $: if (tab === 'profiles' && !clusterPoliciesLoaded) {
    void refreshClusterPolicies();
  }

  // Latest agent-reported config snapshot — drives the "WAL-G configuration"
  // panel below. `null` until loaded; an explicit null after load means the
  // agent has not reported yet (the panel renders a placeholder).
  let effectiveConfig: import('$lib/api/http-client').EffectiveConfigSnapshot | null = null;

  let loadInFlight = false;
  async function load() {
    // Coalesce the mount-time double call (onMount load() + `$: if (id)
    // load()` both fire in the same tick), which otherwise doubled this
    // O(clusters) fetch storm. A later id change re-runs load() normally
    // because the flag is cleared once the in-flight load resolves.
    if (loadInFlight) return;
    loadInFlight = true;
    try {
      await loadInner();
    } finally {
      loadInFlight = false;
    }
  }
  async function loadInner() {
    const [findingsRes, profilesRes, driftsRes, historyRes, storageRes, scoreRes, effectiveRes] =
      await Promise.all([
        apiClient.configuration.findings(id),
        apiClient.configuration.profiles(),
        apiClient.configuration.driftEvents(id),
        apiClient.policies.history(id),
        apiClient.storageBackends.list(),
        apiClient.configuration.score(id).catch(() => score),
        apiClient.configuration.effectiveConfig(id).catch(() => null),
      ]);
    findings = findingsRes;
    profiles = profilesRes;
    drifts = driftsRes;
    history = historyRes;
    storageBackends = storageRes;
    score = scoreRes;
    effectiveConfig = effectiveRes;
    // [M1] refreshClusterPolicies() is no longer called here — it's deferred
    // to the profiles-tab reactive block so the per-load path doesn't fan out
    // a policy fetch across the whole fleet.
    await loadAgents();
  }
  // SSE: when another operator creates / updates / deletes a profile,
  // refresh the list so cards appear / change / disappear without a hard
  // refresh. Light-touch — we just reload the profiles slice.
  const profileUnsubs: (() => void)[] = [];

  onMount(async () => {
    await ensureClustersLoaded();
    await load();
    const refresh = async () => {
      profiles = await apiClient.configuration.profiles();
      // Keep the per-profile usage count fresh after another operator's edit,
      // but only when the profiles tab is open (where the count is shown).
      if (tab === 'profiles' && clusterPoliciesLoaded) {
        await refreshClusterPolicies();
      }
    };
    profileUnsubs.push(
      events.on('config_profile.created', refresh),
      events.on('config_profile.updated', refresh),
      events.on('config_profile.deleted', refresh),
      events.on('agent.role.changed', () => loadAgents()),
    );
  });
  onDestroy(() => {
    for (const off of profileUnsubs) off();
  });
  $: if (id) load();

  $: scoreStatus = score.score >= 80 ? 'success' : score.score >= 60 ? 'warning' : 'danger';

  // Effective WAL-G configuration. Mostly comes from the agent's latest
  // reported snapshot (postgresql.conf + wal-g env actually loaded on the
  // primary); a few rows that reflect *operator intent* — policy schedule,
  // retention, RTO/RPO targets — stay derived locally because they're set
  // through the console and not always mirrored 1:1 in wal-g env.
  $: cluster = $clustersStore.find((c) => c.id === id) ?? null;
  $: storage = cluster
    ? (storageBackends.find((s) => s.id === cluster!.storageBackendId) ?? null)
    : null;
  $: latestPolicy =
    history.length > 0 ? (history.slice().sort((a, b) => b.version - a.version)[0] ?? null) : null;

  // PG settings the configuration panel surfaces — the agent only ships
  // these specific GUCs (see configadvisor.fetchPGSettings); anything else
  // would render as "—" so we whitelist the rows that have meaning here.
  const PG_ARCHIVING_KEYS = [
    'archive_mode',
    'archive_command',
    'archive_timeout',
    'wal_level',
  ] as const;
  // WAL-G env keys we want to surface in a stable order. Anything reported
  // by the agent that's NOT in this list shows under "WAL-G runtime
  // (other)" so operators can see new keys without us redeploying the UI.
  const WALG_STORAGE_KEYS = [
    'WALG_S3_PREFIX',
    'WALG_GS_PREFIX',
    'WALG_AZURE_PREFIX',
    'WALG_FILE_PREFIX',
    'AWS_REGION',
    'AWS_ENDPOINT',
    'WALG_S3_VERSIONING',
    'WALG_S3_OBJECT_LOCK',
  ];
  const WALG_RUNTIME_KEYS = [
    'WALG_COMPRESSION_METHOD',
    'WALG_DELTA_MAX_STEPS',
    'WALG_LIBSODIUM_KEY',
    'WALG_PGP_KEY',
    'WALG_VERIFY_PAGE_CHECKSUMS',
    'WALG_UPLOAD_DISK_CONCURRENCY',
    'WALG_UPLOAD_CONCURRENCY',
    'WALG_NETWORK_RATE_LIMIT',
  ];

  type WalgRow = { key: string; value: string; group: string; note?: string };

  // M6: WALG_LIBSODIUM_KEY / WALG_PGP_KEY are raw key material. Even though
  // the backend redacts these before they reach effectiveConfig, defend in
  // depth client-side: never render the raw value — show a short fingerprint
  // (first 8 chars of a hash-like prefix) so operators can still tell whether
  // a key is set / changed without exposing it.
  const SECRET_WALG_KEYS = new Set(['WALG_LIBSODIUM_KEY', 'WALG_PGP_KEY']);
  function maskSecretValue(key: string, value: string): string {
    if (!SECRET_WALG_KEYS.has(key)) return value;
    const v = (value ?? '').trim();
    if (v === '') return '—';
    // Backend already redacts to a "sha256:…" / "<redacted>" marker; pass
    // those through. Anything that still looks like raw material gets masked
    // down to a short fingerprint.
    if (v.startsWith('sha256:') || v.startsWith('<redacted')) return v;
    const fp = v.length <= 8 ? v : v.slice(0, 8);
    return `set · fp:${fp}… (${v.length} chars)`;
  }

  $: walgConfig = (() => {
    if (!cluster || !latestPolicy) return [] as WalgRow[];
    const p = latestPolicy;
    const c = cluster;
    const s = storage;
    const ec = effectiveConfig;
    const rows: WalgRow[] = [];

    // PostgreSQL archiving — actual values from the agent's snapshot or,
    // when the snapshot lacks pg_settings, a live pg_settings pull the
    // backend performs on read (see EffectiveConfig handler). A trailing
    // "—" means the primary was unreachable when both paths ran; the
    // section header already explains snapshot freshness, so no extra
    // warning text on the row itself.
    for (const key of PG_ARCHIVING_KEYS) {
      const value = ec?.postgresSettings?.[key];
      rows.push({
        group: 'PostgreSQL archiving',
        key,
        value: value ?? '—',
        note:
          value && key === 'archive_mode' && value !== 'on'
            ? 'archive_mode is not on — WAL is not being shipped'
            : '',
      });
    }

    // WAL-G storage — prefer reported values; fall back to the storage
    // backend's metadata (region/endpoint/versioning) which is set on the
    // console side and never reaches wal-g env on its own. This way both
    // sources are visible and disagreement (drift) is surfaced naturally
    // by the drift detector elsewhere on the page.
    const walgEnv = ec?.walgEnv ?? {};
    const reported = (k: string) => (k in walgEnv ? walgEnv[k] : undefined);

    for (const key of WALG_STORAGE_KEYS) {
      const value = reported(key);
      if (value === undefined) continue;
      let note = '';
      if (key === 'WALG_S3_VERSIONING' && s && !s.versioning) {
        note = 'WALG-W001 — versioning OFF on the storage backend';
      } else if (key === 'WALG_S3_OBJECT_LOCK' && s && !s.objectLock) {
        note = 'WALG-W002 — object lock OFF on the storage backend';
      }
      rows.push({ group: 'WAL-G storage', key, value, note });
    }
    // Surface storage-backend metadata that isn't typically in wal-g env
    // so the operator can still see the configured region/endpoint when
    // wal-g picks them up from the IAM / instance profile instead.
    if (s) {
      if (reported('AWS_REGION') === undefined) {
        rows.push({
          group: 'WAL-G storage',
          key: 'AWS_REGION',
          value: s.region,
          note: 'from storage backend (not in wal-g env)',
        });
      }
      if (reported('AWS_ENDPOINT') === undefined) {
        rows.push({
          group: 'WAL-G storage',
          key: 'AWS_ENDPOINT',
          value: s.endpoint,
          note: 'from storage backend (not in wal-g env)',
        });
      }
    }

    // WAL-G runtime — reported keys, in stable order, plus any unknown
    // WALG_* keys appended afterwards so the operator sees the truth.
    const seenRuntimeKeys = new Set<string>();
    for (const key of WALG_RUNTIME_KEYS) {
      const value = reported(key);
      if (value === undefined) continue;
      seenRuntimeKeys.add(key);
      const note =
        key === 'WALG_COMPRESSION_METHOD' && value === 'none'
          ? 'WALG-W003 — compression disabled'
          : '';
      rows.push({ group: 'WAL-G runtime', key, value: maskSecretValue(key, value), note });
    }
    if (ec) {
      const otherWalg = Object.keys(walgEnv)
        .filter(
          (k) => k.startsWith('WALG_') && !seenRuntimeKeys.has(k) && !WALG_STORAGE_KEYS.includes(k),
        )
        .sort();
      for (const key of otherWalg) {
        rows.push({ group: 'WAL-G runtime', key, value: maskSecretValue(key, walgEnv[key]!) });
      }
    }

    // Policy & retention — operator intent set via the console, not part
    // of wal-g env. Kept locally derived so it always renders even if the
    // agent hasn't reported yet.
    rows.push(
      { group: 'Policy & retention', key: 'full_schedule', value: p.fullSchedule },
      {
        group: 'Policy & retention',
        key: 'delta_schedule',
        value: p.deltaSchedule ?? '— no deltas',
      },
      { group: 'Policy & retention', key: 'retention_days', value: `${p.retentionDays} days` },
      { group: 'Policy & retention', key: 'retention_min_fulls', value: `${p.retentionMinFulls}` },
    );

    // Targets — cluster-level RTO/RPO live on the cluster row, not in
    // wal-g env, so they always derive from local state.
    rows.push(
      { group: 'Targets', key: 'RTO target', value: formatDuration(c.rtoTargetSeconds) },
      { group: 'Targets', key: 'RPO target', value: formatDuration(c.rpoTargetSeconds) },
    );

    return rows;
  })();

  $: walgGroups = (() => {
    const map = new Map<string, typeof walgConfig>();
    for (const row of walgConfig) {
      const existing = map.get(row.group);
      if (existing) existing.push(row);
      else map.set(row.group, [row]);
    }
    return Array.from(map.entries());
  })();

  function startApply(p: ConfigProfile) {
    chosenProfile = p;
    applyOpen = true;
  }

  async function applyConfirm() {
    if (!chosenProfile || applyBusy) return;
    applyBusy = true;
    try {
      await apiClient.policies.update(id, {
        fullSchedule: chosenProfile.fullSchedule,
        deltaSchedule: chosenProfile.deltaSchedule,
        retentionDays: chosenProfile.retentionDays,
        retentionMinFulls: chosenProfile.retentionMinFulls,
        compression: chosenProfile.compression,
      });
      toasts.success(`Profile applied: ${chosenProfile.name}`);
      applyOpen = false;
      await load();
    } catch (err) {
      // Surface the backend's RFC 7807 detail when available.
      const detail = (err as { problem?: { detail?: string }; message?: string })?.problem?.detail;
      toasts.error(detail ?? (err as Error)?.message ?? 'Apply failed');
    } finally {
      applyBusy = false;
    }
  }

  async function resolveDrift(d: DriftEvent) {
    await apiClient.configuration.resolveDrift(d.id);
    toasts.success('Drift resolved');
    await load();
  }

  let ignoringBusy = false;
  async function ignoreFinding() {
    if (!ignoring || !justification.trim()) return;
    ignoringBusy = true;
    try {
      await apiClient.configuration.ignoreFinding(id, ignoring.id, justification);
      ignoring = null;
      justification = '';
      toasts.info('Finding ignored');
      await load();
    } catch (e) {
      toasts.error(`Ignore failed: ${(e as Error).message ?? e}`);
    } finally {
      ignoringBusy = false;
    }
  }

  let auditing = false;
  async function runAudit() {
    auditing = true;
    try {
      const refreshed = await apiClient.configuration.triggerAudit(id);
      findings = refreshed;
      toasts.success(
        `Audit complete — ${refreshed.filter((f) => f.status === 'open').length} open finding(s)`,
      );
    } catch (e) {
      toasts.error(`Audit failed: ${(e as Error).message ?? e}`);
    } finally {
      auditing = false;
    }
  }

  // Help modal — fetches the static advisor rule catalogue lazily on
  // first open so the page load isn't burdened with it.
  let helpOpen = false;
  let rulesLoading = false;
  let advisorRules: import('$lib/api/http-client').AdvisorRule[] = [];
  async function openHelp() {
    helpOpen = true;
    if (advisorRules.length > 0) return;
    rulesLoading = true;
    try {
      advisorRules = await apiClient.configuration.advisorRules();
    } catch (e) {
      toasts.error(`Could not load rule catalogue: ${(e as Error).message ?? e}`);
    } finally {
      rulesLoading = false;
    }
  }

  function openEditPolicy() {
    if (!latestPolicy) return;
    policyDraft = {
      fullSchedule: latestPolicy.fullSchedule,
      deltaSchedule: latestPolicy.deltaSchedule ?? '',
      retentionDays: latestPolicy.retentionDays,
      retentionMinFulls: latestPolicy.retentionMinFulls,
    };
    editPolicyOpen = true;
  }
  function openEditRuntime() {
    if (!latestPolicy) return;
    runtimeDraft = {
      compression: latestPolicy.compression,
      encryption: latestPolicy.encryption,
    };
    editRuntimeOpen = true;
  }
  function openEditTargets() {
    if (!cluster) return;
    targetsDraft = {
      rtoTargetSeconds: cluster.rtoTargetSeconds,
      rpoTargetSeconds: cluster.rpoTargetSeconds,
    };
    editTargetsOpen = true;
  }
  function openRaw() {
    if (!latestPolicy || !cluster) return;
    rawText = JSON.stringify(
      {
        fullSchedule: latestPolicy.fullSchedule,
        deltaSchedule: latestPolicy.deltaSchedule,
        retentionDays: latestPolicy.retentionDays,
        retentionMinFulls: latestPolicy.retentionMinFulls,
        compression: latestPolicy.compression,
        encryption: latestPolicy.encryption,
        rtoTargetSeconds: cluster.rtoTargetSeconds,
        rpoTargetSeconds: cluster.rpoTargetSeconds,
      },
      null,
      2,
    );
    rawError = '';
    rawOpen = true;
  }

  async function savePolicy() {
    if (!isValidCronExpr(policyDraft.fullSchedule)) {
      toasts.error('Invalid full schedule cron');
      return;
    }
    if (policyDraft.deltaSchedule && !isValidCronExpr(policyDraft.deltaSchedule)) {
      toasts.error('Invalid delta schedule cron');
      return;
    }
    savingPolicy = true;
    try {
      await apiClient.policies.update(id, {
        fullSchedule: policyDraft.fullSchedule,
        deltaSchedule: policyDraft.deltaSchedule || null,
        retentionDays: Number(policyDraft.retentionDays),
        retentionMinFulls: Number(policyDraft.retentionMinFulls),
      });
      toasts.success('Policy & retention updated');
      await load();
    } catch (e) {
      toasts.error(`Save failed: ${(e as Error).message ?? e}`);
    } finally {
      savingPolicy = false;
      editPolicyOpen = false;
    }
  }

  async function saveRuntime() {
    savingRuntime = true;
    try {
      await apiClient.policies.update(id, {
        compression: runtimeDraft.compression,
        encryption: runtimeDraft.encryption,
      });
      toasts.success('Runtime config updated');
      await load();
    } catch (e) {
      toasts.error(`Save failed: ${(e as Error).message ?? e}`);
    } finally {
      savingRuntime = false;
      editRuntimeOpen = false;
    }
  }

  async function saveTargets() {
    if (!cluster) return;
    savingTargets = true;
    try {
      await apiClient.clusters.update(cluster.id, {
        rtoTargetSeconds: Number(targetsDraft.rtoTargetSeconds),
        rpoTargetSeconds: Number(targetsDraft.rpoTargetSeconds),
      });
      toasts.success('RTO/RPO targets updated');
    } catch (e) {
      toasts.error(`Save failed: ${(e as Error).message ?? e}`);
    } finally {
      savingTargets = false;
      editTargetsOpen = false;
    }
  }

  async function saveRaw() {
    rawError = '';
    let parsed: Record<string, unknown>;
    try {
      parsed = JSON.parse(rawText);
    } catch (e) {
      rawError = `JSON parse error: ${(e as Error).message}`;
      return;
    }
    // Light validation
    if (
      typeof parsed.fullSchedule !== 'string' ||
      !isValidCronExpr(parsed.fullSchedule as string)
    ) {
      rawError = 'fullSchedule must be a valid cron expression';
      return;
    }
    if (
      parsed.deltaSchedule !== null &&
      (typeof parsed.deltaSchedule !== 'string' || !isValidCronExpr(parsed.deltaSchedule as string))
    ) {
      rawError = 'deltaSchedule must be null or a valid cron expression';
      return;
    }
    if (typeof parsed.retentionDays !== 'number' || parsed.retentionDays <= 0) {
      rawError = 'retentionDays must be a positive number';
      return;
    }
    if (!['zstd', 'lz4', 'none'].includes(parsed.compression as string)) {
      rawError = 'compression must be one of zstd, lz4, none';
      return;
    }
    savingRaw = true;
    try {
      await apiClient.policies.update(id, {
        fullSchedule: parsed.fullSchedule as string,
        deltaSchedule: parsed.deltaSchedule as string | null,
        retentionDays: parsed.retentionDays as number,
        retentionMinFulls: parsed.retentionMinFulls as number,
        compression: parsed.compression as 'zstd' | 'lz4' | 'none',
        encryption: !!parsed.encryption,
      });
      if (cluster && typeof parsed.rtoTargetSeconds === 'number') {
        await apiClient.clusters.update(cluster.id, {
          rtoTargetSeconds: parsed.rtoTargetSeconds as number,
          rpoTargetSeconds: parsed.rpoTargetSeconds as number,
        });
      }
      toasts.success('Raw configuration applied');
      await load();
    } catch (e) {
      rawError = `Apply failed: ${(e as Error).message ?? e}`;
      return;
    } finally {
      savingRaw = false;
    }
    rawOpen = false;
  }

  function isValidCronExpr(s: string): boolean {
    return /^([0-9*/,-]+\s+){4}[0-9*/,-]+$/.test(s.trim());
  }

  // Profile improvements ---------------------------------------------------

  // True when this profile's values match the cluster's currently applied policy.
  function profileMatchesCurrent(p: ConfigProfile, current: Policy | null): boolean {
    if (!current) return false;
    return (
      p.fullSchedule === current.fullSchedule &&
      (p.deltaSchedule ?? null) === (current.deltaSchedule ?? null) &&
      p.retentionDays === current.retentionDays &&
      p.retentionMinFulls === current.retentionMinFulls &&
      p.compression === current.compression
    );
  }

  // Heuristic: pick the best-fit profile for a cluster.
  function recommendedProfileFor(c: typeof cluster): string | null {
    if (!c) return null;
    const hasTimescale = c.extensions.some((x) => x.name === 'timescaledb');
    const sizeTb = c.sizeBytes / 1024 ** 4;
    if (hasTimescale) return 'cp-timeseries';
    if (c.criticality === 'high' && sizeTb >= 2) return 'cp-warehouse';
    if (sizeTb >= 1) return 'cp-very-large';
    if (c.criticality === 'critical') return 'cp-oltp';
    return 'cp-small-critical';
  }

  // Compare modal
  let compareTarget: ConfigProfile | null = null;
  // Custom profile creation / editing — same modal handles both. When
  // `editingProfileId` is null we POST a new profile; when it's set we
  // PATCH that id. Built-in profiles are never editable.
  let createCustomOpen = false;
  let editingProfileId: string | null = null;
  let deletingCustom = false;
  let customDraft = {
    name: '',
    workload: '',
    description: '',
    fullSchedule: '0 2 * * *',
    deltaSchedule: '',
    retentionDays: 30,
    retentionMinFulls: 3,
    compression: 'zstd' as 'zstd' | 'lz4' | 'none',
  };
  let savingCustom = false;

  function createCustom() {
    editingProfileId = null;
    customDraft = {
      name: '',
      workload: '',
      description: '',
      fullSchedule: latestPolicy?.fullSchedule ?? '0 2 * * *',
      deltaSchedule: latestPolicy?.deltaSchedule ?? '',
      retentionDays: latestPolicy?.retentionDays ?? 30,
      retentionMinFulls: latestPolicy?.retentionMinFulls ?? 3,
      compression: latestPolicy?.compression ?? 'zstd',
    };
    createCustomOpen = true;
  }

  function editCustom(p: ConfigProfile) {
    if (p.builtin) return;
    editingProfileId = p.id;
    customDraft = {
      name: p.name,
      workload: p.workload,
      description: p.description,
      fullSchedule: p.fullSchedule,
      deltaSchedule: p.deltaSchedule ?? '',
      retentionDays: p.retentionDays,
      retentionMinFulls: p.retentionMinFulls,
      compression: p.compression,
    };
    createCustomOpen = true;
  }

  // Delete-profile confirmation modal — replaces the native confirm() with
  // an in-app destructive Modal so the look-and-feel matches the rest of
  // the console (and supports keyboard / a11y patterns Modal already
  // implements).
  let deleteConfirmOpen = false;

  function deleteCustom() {
    if (!editingProfileId) return;
    deleteConfirmOpen = true;
  }

  async function confirmDeleteCustom() {
    if (!editingProfileId) return;
    deletingCustom = true;
    try {
      await apiClient.configuration.deleteProfile(editingProfileId);
      toasts.success(`Profile "${customDraft.name}" deleted`);
      deleteConfirmOpen = false;
      createCustomOpen = false;
      editingProfileId = null;
      await load();
    } catch (e) {
      toasts.error(`Delete failed: ${(e as Error).message ?? e}`);
    } finally {
      deletingCustom = false;
    }
  }

  async function saveCustom() {
    if (!customDraft.name.trim()) {
      toasts.error('Name is required');
      return;
    }
    if (!isValidCronExpr(customDraft.fullSchedule)) {
      toasts.error('Invalid full schedule cron');
      return;
    }
    if (customDraft.deltaSchedule && !isValidCronExpr(customDraft.deltaSchedule)) {
      toasts.error('Invalid delta schedule cron');
      return;
    }
    savingCustom = true;
    try {
      const payload = {
        name: customDraft.name.trim(),
        workload: customDraft.workload.trim() || 'custom',
        description: customDraft.description.trim() || 'Custom profile',
        fullSchedule: customDraft.fullSchedule,
        deltaSchedule: customDraft.deltaSchedule || null,
        retentionDays: Number(customDraft.retentionDays),
        retentionMinFulls: Number(customDraft.retentionMinFulls),
        compression: customDraft.compression,
      };
      if (editingProfileId) {
        await apiClient.configuration.updateProfile(editingProfileId, payload);
        toasts.success(`Profile "${payload.name}" updated`);
      } else {
        await apiClient.configuration.createProfile(payload);
        toasts.success(`Profile "${payload.name}" created`);
      }
      await load();
    } catch (e) {
      toasts.error(`Save failed: ${(e as Error).message ?? e}`);
    } finally {
      savingCustom = false;
      createCustomOpen = false;
      editingProfileId = null;
    }
  }

  // Per-profile derived state
  $: recommendedProfileId = recommendedProfileFor(cluster);
  $: currentProfileId = (() => {
    for (const p of profiles) if (profileMatchesCurrent(p, latestPolicy)) return p.id;
    return null;
  })();

  // Cross-cluster usage count: how many clusters have an active policy that
  // matches each profile. Pulled from the real clusters store and the
  // per-cluster policies fetched by load() — no mock fixtures involved.
  $: profileUsage = (() => {
    const map = new Map<string, number>();
    for (const p of profiles) map.set(p.id, 0);
    for (const c of $clustersStore) {
      const latest = clusterPolicies.get(c.id);
      if (!latest) continue;
      for (const p of profiles) {
        if (profileMatchesCurrent(p, latest)) {
          map.set(p.id, (map.get(p.id) ?? 0) + 1);
        }
      }
    }
    return map;
  })();
  $: totalClusters = $clustersStore.length;
</script>

<nav class="subtabs" aria-label="Configuration sections">
  {#each tabOptions as t (t)}
    <button type="button" class="subtab" class:active={tab === t} on:click={() => (tab = t)}>
      {configurationCopy.tabs[t]}
    </button>
  {/each}
</nav>

{#if tab === 'overview'}
  <div class="grid-overview">
    <BracketFrame>
      <KPI
        label={configurationCopy.score.label}
        value={score.score}
        unit="/100"
        status={scoreStatus}
      />
    </BracketFrame>
    <BracketFrame>
      <KPI
        label={configurationCopy.score.critical}
        value={score.breakdown.critical}
        status={score.breakdown.critical > 0 ? 'danger' : 'success'}
      />
    </BracketFrame>
    <BracketFrame>
      <KPI
        label={configurationCopy.score.important}
        value={score.breakdown.important}
        status={score.breakdown.important > 0 ? 'warning' : 'success'}
      />
    </BracketFrame>
    <BracketFrame>
      <KPI label={configurationCopy.score.suggestion} value={score.breakdown.suggestion} />
    </BracketFrame>
  </div>

  {#if latestPolicy}
    <Section
      title="Backup schedule"
      subtitle={`Active policy v${latestPolicy.version} — applied ${formatDate(latestPolicy.appliedAt, 'datetime')} by ${latestPolicy.appliedBy}`}
    >
      <BracketFrame padding="lg">
        <BackupSchedulePreview
          fullSchedule={latestPolicy.fullSchedule}
          deltaSchedule={latestPolicy.deltaSchedule}
          lastBackupAt={cluster?.lastBackupAt ?? null}
          nextBackupAt={cluster?.nextBackupAt ?? null}
          windowHours={24}
        />
      </BracketFrame>
    </Section>
  {/if}

  <Section
    title="WAL-G configuration"
    subtitle={effectiveConfig
      ? `Reported by ${effectiveConfig.agentHostname || 'agent'} · captured ${formatDate(effectiveConfig.capturedAt, 'relative')} · wal-g ${effectiveConfig.walgVersion || '?'}`
      : latestPolicy
        ? `Policy v${latestPolicy.version} · applied ${formatDate(latestPolicy.appliedAt, 'datetime')} by ${latestPolicy.appliedBy} · no agent snapshot yet`
        : 'No policy applied yet'}
  >
    <svelte:fragment slot="actions">
      {#if canDo('config.apply')}
        <Button variant="secondary" size="sm" iconLeft="code" on:click={openRaw}
          >Edit raw JSON</Button
        >
      {/if}
    </svelte:fragment>
    <BracketFrame>
      {#if !effectiveConfig}
        <p class="text-text-tertiary" style="margin-bottom: 8px;">
          No agent snapshot reported yet — values below reflect operator intent (policy + storage
          backend), not what is currently loaded on the primary. Trigger a configuration audit or
          wait for the agent's next sweep to populate this panel with the real wal-g env and
          pg_settings.
        </p>
      {/if}
      {#if walgConfig.length === 0}
        <p class="text-text-tertiary">Loading effective configuration…</p>
      {:else}
        <div class="walg-groups">
          {#each walgGroups as [group, rows] (group)}
            <div class="walg-group">
              <div class="walg-group-head">
                <div class="walg-group-title">{group}</div>
                {#if canDo('config.apply')}
                  {#if group === 'Policy & retention'}
                    <button type="button" class="link" on:click={openEditPolicy}>edit</button>
                  {:else if group === 'WAL-G runtime'}
                    <button type="button" class="link" on:click={openEditRuntime}>edit</button>
                  {:else if group === 'Targets'}
                    <button type="button" class="link" on:click={openEditTargets}>edit</button>
                  {:else if group === 'WAL-G storage'}
                    <a href="/storage-backends/{cluster?.storageBackendId ?? ''}" class="link"
                      >manage in storage backends ↗</a
                    >
                  {:else if group === 'PostgreSQL archiving'}
                    <span class="walg-note-inline">read-only — managed on host</span>
                  {/if}
                {/if}
              </div>
              <dl class="walg-kv">
                {#each rows as row (row.key)}
                  <dt>{row.key}</dt>
                  <dd>
                    <TechBadge value={row.value} />
                    {#if row.note}<span class="walg-note">⚠ {row.note}</span>{/if}
                  </dd>
                {/each}
              </dl>
            </div>
          {/each}
        </div>
      {/if}
    </BracketFrame>
  </Section>
  {#if cluster}
    <WalgConfigPanel {cluster} canEdit={canDo('config.apply')} />
  {/if}
{:else if tab === 'findings'}
  <Section>
    <BracketFrame>
      <header class="findings-head">
        <div class="findings-meta text-sm text-text-secondary">
          {findings.filter((f) => f.status === 'open').length} open ·
          {findings.filter((f) => f.status === 'resolved').length} resolved ·
          {findings.filter((f) => f.status === 'ignored').length} ignored
        </div>
        <div class="findings-actions">
          <Button variant="secondary" iconLeft="circle-help" on:click={openHelp}>
            Rule catalogue
          </Button>
          {#if canDo('config.apply')}
            <Button variant="primary" iconLeft="play" loading={auditing} on:click={runAudit}>
              Run audit
            </Button>
          {/if}
        </div>
      </header>
      {#if findings.length === 0}
        <p class="text-sm text-text-tertiary">
          No findings yet. Click <strong>Run audit</strong> to scan the cluster's PostgreSQL settings
          against the advisor rule registry.
        </p>
      {:else}
        <table class="t">
          <thead>
            <tr>
              <th>Code</th>
              <th>{configurationCopy.findings.severity}</th>
              <th>Title</th>
              <th>{configurationCopy.findings.impact}</th>
              <th>Recommendation</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            {#each findings as f (f.id)}
              <tr class:resolved={f.status === 'resolved'} class:ignored={f.status === 'ignored'}>
                <td><TechBadge value={f.code} /></td>
                <td><SeverityBadge severity={f.severity} /></td>
                <td>
                  <p class="title-line">{f.title}</p>
                  <p class="text-xs text-text-tertiary">{f.description}</p>
                </td>
                <td class="text-text-secondary">{f.impact}</td>
                <td class="text-xs text-text-secondary">{f.recommendation}</td>
                <td class="actions-cell">
                  <div class="actions-row">
                    {#if f.status === 'open' && canDo('config.apply')}
                      <button
                        type="button"
                        class="link"
                        on:click={() => {
                          ignoring = f;
                          justification = '';
                        }}>ignore</button
                      >
                    {:else}
                      <span class="text-xs text-text-tertiary">{f.status}</span>
                    {/if}
                  </div>
                </td>
              </tr>
            {/each}
          </tbody>
        </table>
      {/if}
    </BracketFrame>
  </Section>
{:else if tab === 'profiles'}
  <div class="profile-grid">
    {#each profiles as p (p.id)}
      {@const isCurrent = p.id === currentProfileId}
      {@const isRecommended = p.id === recommendedProfileId}
      {@const usage = profileUsage.get(p.id) ?? 0}
      <BracketFrame>
        <article class="profile" class:is-current={isCurrent} class:is-recommended={isRecommended}>
          <header class="profile-head">
            <h3 class="profile-name text-accent">{p.name}</h3>
            <div class="profile-badges">
              {#if isCurrent}
                <span class="profile-badge active" title="This profile matches the active policy"
                  >✓ Currently applied</span
                >
              {/if}
              {#if isRecommended && !isCurrent}
                <span class="profile-badge recommended" title="Best fit for this cluster's traits"
                  >★ Recommended</span
                >
              {/if}
              {#if !p.builtin}
                <span class="profile-badge custom">custom</span>
              {/if}
            </div>
          </header>
          <p class="text-sm text-text-secondary">{p.description}</p>
          <dl class="profile-kv">
            <dt>workload</dt>
            <dd>{p.workload}</dd>
            <dt>full</dt>
            <dd><TechBadge value={p.fullSchedule} variant="success" /></dd>
            <dt>delta</dt>
            <dd>
              {#if p.deltaSchedule}<TechBadge
                  value={p.deltaSchedule}
                  variant="delta"
                />{:else}—{/if}
            </dd>
            <dt>retention</dt>
            <dd>{p.retentionDays}d / min {p.retentionMinFulls} fulls</dd>
            <dt>compression</dt>
            <dd>{p.compression}</dd>
          </dl>
          <p class="profile-usage">
            Used by <strong>{usage}</strong> of {totalClusters} clusters
          </p>
          <div class="profile-actions">
            {#if canDo('config.apply')}
              {#if !isCurrent}
                <Button variant="filled" size="sm" on:click={() => (compareTarget = p)}
                  >Compare</Button
                >
                <Button variant="primary" size="sm" on:click={() => startApply(p)}>Apply</Button>
              {:else}
                <span class="profile-current-note text-xs text-text-tertiary"
                  >already in effect</span
                >
              {/if}
              {#if !p.builtin}
                <Button variant="secondary" size="sm" on:click={() => editCustom(p)}>Edit</Button>
              {/if}
            {/if}
          </div>
        </article>
      </BracketFrame>
    {/each}

    <!-- Create custom profile -->
    {#if canDo('config.apply')}
      <BracketFrame>
        <button type="button" class="profile-create" on:click={createCustom}>
          <span class="profile-create-icon" aria-hidden="true">+</span>
          <span class="profile-create-title">Create custom profile</span>
          <span class="profile-create-desc text-xs text-text-tertiary"
            >Tailor a schedule + retention bundle to a specific workload.</span
          >
        </button>
      </BracketFrame>
    {/if}
  </div>
{:else if tab === 'drift'}
  <Section title={configurationCopy.drift.title}>
    <BracketFrame>
      {#if pendingDrifts.length === 0}
        <p class="text-text-tertiary">{configurationCopy.drift.nothingPending}</p>
      {:else}
        <ul class="drift-list">
          {#each pendingDrifts as d (d.id)}
            <li class="drift-item">
              <header class="drift-head">
                <div class="drift-meta">
                  <p class="drift-title">
                    Drift on <TechBadge value={d.agentHostname || d.agentId.slice(0, 8)} />
                  </p>
                  <p class="text-xs text-text-tertiary">
                    mode <TechBadge value={d.mode} /> · detected
                    {formatDate(d.detectedAt, 'relative')} · hash
                    <code class="hash">{d.actualHash.slice(0, 12)}…</code>
                  </p>
                </div>
                {#if canDo('config.drift.resolve')}
                  <Button variant="secondary" size="sm" on:click={() => resolveDrift(d)}
                    >{configurationCopy.drift.resolve}</Button
                  >
                {/if}
              </header>

              {#each flattenDriftSections(d) as section (section.label)}
                <div class="diff-section">
                  <p class="diff-section-title">{section.label}</p>
                  <dl class="diff-rows">
                    {#each section.changed as [k, v] (k)}
                      <dt><TechBadge value={k} /></dt>
                      <dd class="diff-changed">
                        <span class="from">{String(v.from)}</span>
                        <span class="arrow" aria-hidden="true">→</span>
                        <span class="to">{String(v.to)}</span>
                      </dd>
                    {/each}
                    {#each section.added as [k, v] (k)}
                      <dt><TechBadge value={k} /></dt>
                      <dd class="diff-added">+ {String(v)}</dd>
                    {/each}
                    {#each section.removed as [k, v] (k)}
                      <dt><TechBadge value={k} /></dt>
                      <dd class="diff-removed">− {String(v)}</dd>
                    {/each}
                  </dl>
                </div>
              {/each}
            </li>
          {/each}
        </ul>
      {/if}
    </BracketFrame>
  </Section>
{:else if tab === 'history'}
  <Section title={configurationCopy.history.title}>
    <BracketFrame>
      <ol class="history">
        {#each history as p (p.version)}
          <li>
            <TechBadge value={`v${p.version}`} />
            <span class="text-sm text-text-primary">{formatDate(p.appliedAt, 'datetime')}</span>
            <span class="text-xs text-text-secondary">by {p.appliedBy}</span>
            <a href={`/clusters/${id}/policy`} class="text-xs text-accent">view policy</a>
          </li>
        {/each}
      </ol>
    </BracketFrame>
  </Section>
{:else if tab === 'enroll'}
  <Section title={configurationCopy.enroll.title}>
    {#if agentsLoading}
      <p class="text-sm text-text-tertiary">Loading…</p>
    {:else}
      <div class="agent-grid">
        {#each agents as a (a.id)}
          <BracketFrame padding="md">
            <div class="agent-card">
              <header class="agent-head">
                <StatusDot
                  status={a.status === 'online'
                    ? 'online'
                    : a.status === 'degraded'
                      ? 'warning'
                      : 'offline'}
                  label={a.status}
                />
                <span class="agent-host text-text-primary">{a.hostname}</span>
                <TechBadge value={a.role} variant={a.role === 'primary' ? 'success' : 'default'} />
              </header>
              <dl class="agent-kv">
                <dt>version</dt>
                <dd>{a.version || '—'}</dd>
                <dt>last seen</dt>
                <dd title={a.lastSeenAt ? formatDate(a.lastSeenAt, 'datetime') : ''}>
                  {a.lastSeenAt ? formatDate(a.lastSeenAt, 'relative') : '—'}
                </dd>
                <dt>{configurationCopy.enroll.machineIdLabel}</dt>
                <dd>
                  {#if a.machineId}
                    <code class="text-text-secondary">{a.machineId.slice(0, 16)}…</code>
                  {:else}
                    <span class="text-text-tertiary"
                      >{configurationCopy.enroll.machineIdLegacy}</span
                    >
                  {/if}
                </dd>
                <dt>fingerprint</dt>
                <dd>
                  <code class="text-text-tertiary">{a.fingerprint.slice(0, 16)}…</code>
                </dd>
              </dl>
              <div class="agent-actions">
                <Button variant="danger" size="sm" iconLeft="trash" on:click={() => askUnenroll(a)}>
                  {configurationCopy.enroll.unenroll}
                </Button>
              </div>
            </div>
          </BracketFrame>
        {/each}
        <button
          type="button"
          class="agent-add-card"
          on:click={openEnroll}
          aria-label={configurationCopy.enroll.addAgent}
        >
          <span class="add-icon" aria-hidden="true">+</span>
          <span class="add-title">{configurationCopy.enroll.addAgent}</span>
          <span class="add-meta">{configurationCopy.enroll.addCardLabel}</span>
        </button>
      </div>
      {#if agents.length === 0}
        <p class="text-xs text-text-tertiary" style="margin-top:8px">
          {configurationCopy.enroll.empty}
        </p>
      {/if}
      <p class="text-xs text-text-tertiary" style="margin-top:12px">
        {configurationCopy.enroll.machineIdHelp}
      </p>
    {/if}
  </Section>
{/if}

<!--
  Danger zone — relocated from the cluster header. Scoped to the
  Configuration overview tab so it doesn't pollute the per-feature
  sub-pages (findings / profiles / drift / history / enroll). The
  pending banner + approve/cancel actions stay in the layout, so when
  a request is in flight this section is hidden too (the banner takes
  over the workflow).
-->
{#if tab === 'overview' && canDo('cluster.delete') && !cluster?.pendingDeletion}
  <Section title="Danger zone">
    <BracketFrame>
      <div class="danger-zone">
        <div class="danger-info">
          <h3 class="danger-title">Request cluster deletion</h3>
          <p class="danger-desc text-sm text-text-secondary">
            Submits a deletion request that requires another administrator to approve before the
            cluster's metadata is removed. Backups stored in S3 are <strong>not</strong> deleted by this
            operation.
          </p>
        </div>
        <Button variant="dangerSolid" iconLeft="trash" on:click={() => (requestDeleteOpen = true)}
          >{clustersCopy.detail.requestDelete}</Button
        >
      </div>
    </BracketFrame>
  </Section>
{/if}

<Modal
  bind:open={requestDeleteOpen}
  title={`Request deletion of ${cluster?.name ?? ''}`}
  variant="destructive"
  verbatim={cluster?.name ?? ''}
  confirmText={clustersCopy.detail.requestDelete}
  loading={submittingDeleteRequest}
  onConfirm={submitDeleteRequest}
  onCancel={() => {
    deletionReason = '';
    requestDeleteOpen = false;
  }}
>
  <p>
    Another administrator must approve before the cluster is removed. Type the cluster name to
    confirm the request.
  </p>
  <label class="reason-label" for="deletion-reason">Reason (optional)</label>
  <textarea
    id="deletion-reason"
    class="reason-input"
    rows="2"
    placeholder="e.g. decommission · migration to new cluster"
    bind:value={deletionReason}
  ></textarea>
</Modal>

<Modal
  bind:open={applyOpen}
  title={`Apply profile: ${chosenProfile?.name ?? ''}`}
  confirmText={applyBusy ? 'Applying…' : 'Apply'}
  onConfirm={applyConfirm}
>
  {#if chosenProfile}
    <p class="text-sm text-text-secondary">
      This replaces the cluster's active backup policy with the values below. The previous policy is
      kept in history and can be rolled back from this page.
    </p>
    <dl class="apply-summary">
      <dt>Full schedule</dt>
      <dd><code>{chosenProfile.fullSchedule}</code></dd>
      <dt>Delta schedule</dt>
      <dd>
        {#if chosenProfile.deltaSchedule}<code>{chosenProfile.deltaSchedule}</code>{:else}<span
            class="text-text-tertiary">none</span
          >{/if}
      </dd>
      <dt>Retention</dt>
      <dd>{chosenProfile.retentionDays} days · ≥ {chosenProfile.retentionMinFulls} fulls kept</dd>
      <dt>Compression</dt>
      <dd><code>{chosenProfile.compression}</code></dd>
    </dl>
  {/if}
</Modal>

<!-- Advisor rule catalogue -->
<Modal
  bind:open={helpOpen}
  title="Configuration advisor — rule catalogue"
  size="lg"
  hideConfirm
  cancelText="Close"
>
  {#if rulesLoading}
    <p class="text-sm text-text-tertiary">Loading rules…</p>
  {:else if advisorRules.length === 0}
    <p class="text-sm text-text-tertiary">No rules registered.</p>
  {:else}
    <p class="text-sm text-text-secondary" style="margin-bottom: 12px;">
      Every check the engine runs against this cluster's configuration. Severity prefixes: <strong
        >C</strong
      >
      = critical · <strong>W</strong> = important · <strong>N</strong> = suggestion ·
      <strong>I</strong> = info.
    </p>
    <ul class="rule-list">
      {#each advisorRules as r (r.code)}
        <li class="rule">
          <header class="rule-head">
            <TechBadge value={r.code} />
            <SeverityBadge severity={r.severity} />
            <span class="rule-title">{r.title}</span>
          </header>
          <p class="rule-desc text-text-secondary">{r.description}</p>
          {#if r.impact}
            <p class="rule-line">
              <span class="rule-label">Impact</span>
              <span class="text-text-secondary">{r.impact}</span>
            </p>
          {/if}
          {#if r.recommendation}
            <p class="rule-line">
              <span class="rule-label">Fix</span>
              <span class="text-text-secondary">{r.recommendation}</span>
            </p>
          {/if}
        </li>
      {/each}
    </ul>
  {/if}
</Modal>

<Modal
  open={ignoring !== null}
  title={`Ignore finding ${ignoring?.code ?? ''}`}
  confirmText="Ignore"
  loading={ignoringBusy}
  disabled={!justification.trim()}
  onConfirm={ignoreFinding}
  onCancel={() => {
    ignoring = null;
    justification = '';
  }}
>
  <p class="text-sm text-text-secondary">
    Critical findings cannot be ignored without justification. Document the reason for audit.
  </p>
  <textarea bind:value={justification} placeholder={configurationCopy.findings.ignoreJustification}
  ></textarea>
</Modal>

<!-- Edit Policy & retention -->
<Modal
  bind:open={editPolicyOpen}
  title="Edit policy & retention"
  loading={savingPolicy}
  confirmText="Save & apply"
  onConfirm={savePolicy}
>
  <div class="edit-form">
    <label class="edit-row">
      <span class="edit-label">Full schedule (cron)</span>
      <input class="edit-input" bind:value={policyDraft.fullSchedule} placeholder="0 2 * * *" />
    </label>
    <label class="edit-row">
      <span class="edit-label">Delta schedule (cron — empty = none)</span>
      <input class="edit-input" bind:value={policyDraft.deltaSchedule} placeholder="0 */2 * * *" />
    </label>
    <label class="edit-row">
      <span class="edit-label">Retention (days)</span>
      <input class="edit-input" type="number" bind:value={policyDraft.retentionDays} min="1" />
    </label>
    <label class="edit-row">
      <span class="edit-label">Min retained fulls</span>
      <input class="edit-input" type="number" bind:value={policyDraft.retentionMinFulls} min="1" />
    </label>
    <p class="edit-note">
      Saving creates a new policy version. The change is dry-run validated by the next scheduled
      backup; a regression triggers auto-rollback.
    </p>
  </div>
</Modal>

<!-- Edit WAL-G runtime -->
<Modal
  bind:open={editRuntimeOpen}
  title="Edit WAL-G runtime"
  loading={savingRuntime}
  confirmText="Save & apply"
  onConfirm={saveRuntime}
>
  <div class="edit-form">
    <label class="edit-row">
      <span class="edit-label">Compression</span>
      <select class="edit-input" bind:value={runtimeDraft.compression}>
        <option value="zstd">zstd (recommended)</option>
        <option value="lz4">lz4 (faster, larger output)</option>
        <option value="none">none</option>
      </select>
    </label>
    <label class="edit-row inline">
      <input type="checkbox" bind:checked={runtimeDraft.encryption} />
      <span>Encryption (libsodium key)</span>
    </label>
    <p class="edit-note">
      Compression and encryption changes apply to new backups only — existing WAL-G archives are not
      re-encoded.
    </p>
  </div>
</Modal>

<!-- Edit Targets -->
<Modal
  bind:open={editTargetsOpen}
  title="Edit RTO/RPO targets"
  loading={savingTargets}
  confirmText="Save"
  onConfirm={saveTargets}
>
  <div class="edit-form">
    <label class="edit-row">
      <span class="edit-label">RTO target (seconds)</span>
      <input class="edit-input" type="number" bind:value={targetsDraft.rtoTargetSeconds} min="60" />
    </label>
    <label class="edit-row">
      <span class="edit-label">RPO target (seconds)</span>
      <input class="edit-input" type="number" bind:value={targetsDraft.rpoTargetSeconds} min="1" />
    </label>
    <p class="edit-note">
      Targets are SLA inputs — changing them does not alter the backup cadence directly. They drive
      the dashboard health pill and SOC2 compliance evidence.
    </p>
  </div>
</Modal>

<!-- Raw JSON editor -->
<Modal
  bind:open={rawOpen}
  title="Edit raw configuration"
  loading={savingRaw}
  confirmText="Validate & apply"
  onConfirm={saveRaw}
>
  <p class="text-sm text-text-secondary">
    Advanced — edit the effective policy as JSON. All fields are validated before apply.
  </p>
  <textarea class="raw-editor" bind:value={rawText} spellcheck="false"></textarea>
  {#if rawError}<p class="raw-err">⚠ {rawError}</p>{/if}
</Modal>

<!-- Profile compare -->
{#if compareTarget && latestPolicy}
  {@const compareRows = [
    ['fullSchedule', latestPolicy.fullSchedule, compareTarget.fullSchedule],
    ['deltaSchedule', latestPolicy.deltaSchedule ?? '—', compareTarget.deltaSchedule ?? '—'],
    ['retentionDays', String(latestPolicy.retentionDays), String(compareTarget.retentionDays)],
    [
      'retentionMinFulls',
      String(latestPolicy.retentionMinFulls),
      String(compareTarget.retentionMinFulls),
    ],
    ['compression', latestPolicy.compression, compareTarget.compression],
  ]}
  <Modal
    open={true}
    title={`Compare ${compareTarget.name} with current`}
    confirmText="Apply this profile"
    cancelText="Close"
    onConfirm={() => {
      const p = compareTarget;
      compareTarget = null;
      if (p) startApply(p);
    }}
    onCancel={() => (compareTarget = null)}
  >
    <p class="text-sm text-text-secondary">
      Each row shows current → proposed. Differences are highlighted in accent.
    </p>
    <table class="compare">
      <thead>
        <tr><th>Field</th><th>Current</th><th>{compareTarget.name}</th></tr>
      </thead>
      <tbody>
        {#each compareRows as [field, cur, prop] (field)}
          <tr class:changed={cur !== prop}>
            <td>{field}</td>
            <td><code>{cur}</code></td>
            <td class={cur !== prop ? 'changed-cell' : ''}><code>{prop}</code></td>
          </tr>
        {/each}
      </tbody>
    </table>
  </Modal>
{/if}

<!-- Create custom profile -->
<Modal
  bind:open={createCustomOpen}
  title={editingProfileId ? 'Edit custom profile' : 'Create custom profile'}
  loading={savingCustom}
  confirmText={editingProfileId ? 'Save changes' : 'Create profile'}
  onConfirm={saveCustom}
>
  <div class="edit-form">
    {#if editingProfileId}
      <div class="edit-delete-row">
        <span class="text-xs text-text-tertiary">
          Editing custom profile · changes apply immediately to other operators via SSE.
        </span>
        <Button
          variant="danger"
          size="sm"
          loading={deletingCustom}
          disabled={savingCustom}
          on:click={deleteCustom}
        >
          Delete profile
        </Button>
      </div>
    {/if}
    <label class="edit-row">
      <span class="edit-label">Name</span>
      <input class="edit-input" bind:value={customDraft.name} placeholder="my-cluster-profile" />
    </label>
    <label class="edit-row">
      <span class="edit-label">Workload</span>
      <input
        class="edit-input"
        bind:value={customDraft.workload}
        placeholder="oltp / analytics / archive / …"
      />
    </label>
    <label class="edit-row">
      <span class="edit-label">Description</span>
      <input class="edit-input" bind:value={customDraft.description} />
    </label>
    <label class="edit-row">
      <span class="edit-label">Full schedule (cron)</span>
      <input class="edit-input" bind:value={customDraft.fullSchedule} />
    </label>
    <label class="edit-row">
      <span class="edit-label">Delta schedule (cron — empty = none)</span>
      <input class="edit-input" bind:value={customDraft.deltaSchedule} />
    </label>
    <div class="edit-row two-col">
      <label class="edit-row">
        <span class="edit-label">Retention (days)</span>
        <input class="edit-input" type="number" bind:value={customDraft.retentionDays} />
      </label>
      <label class="edit-row">
        <span class="edit-label">Min retained fulls</span>
        <input class="edit-input" type="number" bind:value={customDraft.retentionMinFulls} />
      </label>
    </div>
    <label class="edit-row">
      <span class="edit-label">Compression</span>
      <select class="edit-input" bind:value={customDraft.compression}>
        <option value="zstd">zstd</option>
        <option value="lz4">lz4</option>
        <option value="none">none</option>
      </select>
    </label>
  </div>
</Modal>

<!-- Destructive: delete custom profile -->
<Modal
  bind:open={deleteConfirmOpen}
  title="Delete custom profile?"
  variant="destructive"
  loading={deletingCustom}
  confirmText="Delete profile"
  cancelText="Keep it"
  onConfirm={confirmDeleteCustom}
>
  <p class="text-sm text-text-secondary">
    This will remove the custom profile
    <strong class="text-accent">{customDraft.name}</strong> for every operator on this console. Clusters
    that already applied it keep their current policy — only the template disappears from the catalogue.
  </p>
  <p class="text-xs text-text-tertiary">This action cannot be undone.</p>
</Modal>

<!-- Unenroll confirm — mirrors the destructive variant used elsewhere
     so the affordance feels familiar. -->
<Modal
  bind:open={unenrollOpen}
  title={`Unregister ${unenrollTarget?.hostname ?? ''}?`}
  variant="destructive"
  loading={unenrollBusy}
  confirmText="Unregister"
  cancelText="Keep it"
  onConfirm={confirmUnenroll}
>
  <p class="text-sm text-text-secondary">{configurationCopy.enroll.unenrollConfirm}</p>
</Modal>

<!-- Enroll modal — mints a fresh compound token for this cluster and
     surfaces the single-line install command. Same UX as the cluster-
     creation wizards step 4 so operators learn it once. -->
<Modal
  bind:open={enrollOpen}
  title={configurationCopy.enroll.modalTitle}
  size="lg"
  hideConfirm
  cancelText="Close"
>
  <BracketFrame padding="lg">
    <div class="enroll-form">
      {#if enrollMinting}
        <p class="text-sm text-text-tertiary">Minting token…</p>
      {:else if !enrollToken}
        <p class="text-sm text-danger">Token mint failed — check console logs.</p>
      {:else}
        <p class="enroll-intro text-sm text-text-secondary">
          {configurationCopy.enroll.modalIntro}
        </p>

        <fieldset class="enroll-section">
          <legend class="tracking-label text-xs text-text-secondary">Install command</legend>
          <div class="enroll-cmd">
            <code class="enroll-cmd-line">
              {enrollRevealed || !enrollCompound
                ? enrollCommand
                : enrollCommand.replace(enrollCompound, enrollCompound.slice(0, 16) + '…')}
            </code>
            <div class="enroll-cmd-actions">
              <Button variant="filled" size="sm" on:click={() => (enrollRevealed = !enrollRevealed)}
                >{enrollRevealed ? 'Hide' : 'Reveal'}</Button
              >
              <Button
                variant="filled"
                size="sm"
                on:click={async () => {
                  if (enrollCommand) {
                    await navigator.clipboard.writeText(enrollCommand);
                    toasts.success(commonCopy.actions.copied);
                  }
                }}
              >
                {commonCopy.actions.copy}
              </Button>
            </div>
          </div>
        </fieldset>

        <div class="enroll-meta">
          {#if enrollCaFingerprint}
            <span class="enroll-meta-row">
              <span class="enroll-meta-key">CA fingerprint</span>
              <span class="enroll-meta-val">{enrollCaFingerprint.slice(0, 16)}…</span>
            </span>
          {/if}
          {#if enrollExpires}
            <span class="enroll-meta-row">
              <span class="enroll-meta-key">Token TTL</span>
              <span class="enroll-meta-val">{formatDuration(enrollExpires)}</span>
            </span>
          {/if}
          <span class="enroll-meta-row">
            <span class="enroll-meta-key">Notes</span>
            <span class="enroll-meta-val">{configurationCopy.enroll.machineIdHelp}</span>
          </span>
        </div>
      {/if}
    </div>
  </BracketFrame>
</Modal>

<style>
  .subtabs {
    display: flex;
    gap: 4px;
    margin: 16px 0;
    border-bottom: 1px solid var(--border-subtle);
  }
  .subtab {
    background: transparent;
    border: 0;
    color: var(--text-secondary);
    font-family: var(--font-mono);
    font-size: var(--text-sm);
    padding: 8px 12px;
    cursor: pointer;
    border-bottom: 2px solid transparent;
    margin-bottom: -1px;
  }
  .subtab:hover {
    color: var(--text-primary);
  }
  .subtab.active {
    color: var(--accent);
    border-bottom-color: var(--accent);
  }
  .grid-overview {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
    gap: 16px;
    margin-bottom: 24px;
  }
  .walg-groups {
    display: flex;
    flex-direction: column;
    gap: 16px;
  }
  .walg-group {
    display: flex;
    flex-direction: column;
    gap: 6px;
  }
  .walg-group-title {
    font-size: var(--text-xs);
    text-transform: uppercase;
    letter-spacing: 0.08em;
    color: var(--text-tertiary);
    font-weight: 500;
  }
  .walg-kv {
    display: grid;
    grid-template-columns: 240px 1fr;
    gap: 6px 12px;
    margin: 0;
    font-size: var(--text-sm);
  }
  .walg-kv dt {
    color: var(--text-secondary);
    font-family: var(--font-mono);
  }
  .walg-kv dd {
    margin: 0;
    color: var(--text-primary);
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
  }
  .walg-note {
    font-size: var(--text-xs);
    color: var(--warning);
  }
  .walg-group-head {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 8px;
  }
  .walg-note-inline {
    font-size: var(--text-xs);
    color: var(--text-tertiary);
    font-style: italic;
  }
  .edit-form {
    display: flex;
    flex-direction: column;
    gap: 14px;
  }
  .edit-delete-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    padding: 8px 10px;
    border: 1px solid rgba(255, 85, 68, 0.25);
    border-radius: var(--radius-sm);
    background: rgba(255, 85, 68, 0.04);
  }
  .edit-row {
    display: flex;
    flex-direction: column;
    gap: 6px;
  }
  .edit-row.inline {
    flex-direction: row;
    align-items: center;
    gap: 8px;
  }
  .edit-label {
    font-size: var(--text-xs);
    color: var(--text-secondary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .edit-input {
    background: var(--bg-surface);
    border: 1px solid var(--border-default);
    color: var(--text-primary);
    padding: 8px 12px;
    font-family: var(--font-mono);
    font-size: var(--text-sm);
    border-radius: var(--radius-default);
    width: 100%;
  }
  .edit-input:focus {
    outline: none;
    border-color: var(--accent);
    box-shadow: 0 0 0 3px var(--accent-glow);
  }
  .edit-note {
    margin: 0;
    padding: 8px 12px;
    font-size: var(--text-xs);
    color: var(--text-secondary);
    background: var(--bg-base);
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-sm);
  }
  .raw-editor {
    width: 100%;
    min-height: 320px;
    background: var(--bg-base);
    border: 1px solid var(--border-default);
    color: var(--text-primary);
    padding: 12px;
    font-family: var(--font-mono);
    font-size: var(--text-xs);
    line-height: 1.55;
    border-radius: var(--radius-sm);
    resize: vertical;
  }
  .raw-editor:focus {
    outline: none;
    border-color: var(--accent);
    box-shadow: 0 0 0 3px var(--accent-glow);
  }
  .raw-err {
    margin: 8px 0 0;
    font-size: var(--text-sm);
    color: var(--danger);
  }
  .profile-grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(320px, 1fr));
    gap: 16px;
  }
  .profile-head {
    display: flex;
    justify-content: space-between;
    align-items: flex-start;
    gap: 8px;
  }
  .profile-badges {
    display: inline-flex;
    flex-wrap: wrap;
    gap: 4px;
  }
  .profile-badge {
    font-size: 9px;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    padding: 2px 8px;
    border-radius: var(--radius-sm);
    border: 1px solid var(--border-default);
    color: var(--text-secondary);
    font-weight: 600;
  }
  .profile-badge.active {
    color: var(--success);
    border-color: rgba(34, 197, 94, 0.4);
    background: rgba(34, 197, 94, 0.1);
  }
  .profile-badge.recommended {
    color: var(--accent);
    border-color: rgba(255, 85, 68, 0.4);
    background: rgba(255, 85, 68, 0.08);
  }
  .profile-badge.custom {
    color: var(--info);
    border-color: rgba(59, 130, 246, 0.4);
    background: rgba(59, 130, 246, 0.08);
  }
  .profile.is-current .profile-name {
    color: var(--success);
  }
  .profile-usage {
    margin: 0;
    font-size: var(--text-xs);
    color: var(--text-tertiary);
    padding-top: 8px;
    border-top: 1px solid var(--border-subtle);
  }
  .profile-usage strong {
    color: var(--text-primary);
    font-weight: 500;
  }
  .profile-actions {
    display: flex;
    gap: 8px;
    align-items: center;
    margin-top: 4px;
  }
  .profile-current-note {
    font-style: italic;
  }
  .profile-create {
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    gap: 8px;
    min-height: 240px;
    padding: 24px;
    background: transparent;
    border: 1px dashed var(--border-default);
    border-radius: var(--radius-default);
    cursor: pointer;
    color: var(--text-secondary);
    font-family: inherit;
    transition:
      color 120ms ease,
      border-color 120ms ease;
  }
  .profile-create:hover {
    color: var(--accent);
    border-color: var(--accent);
  }
  .profile-create-icon {
    font-size: 28px;
    line-height: 1;
  }
  .profile-create-title {
    font-size: var(--text-sm);
    font-weight: 500;
  }
  .compare {
    width: 100%;
    border-collapse: collapse;
    font-size: var(--text-xs);
    font-family: var(--font-mono);
    margin-top: 12px;
  }
  .compare th,
  .compare td {
    padding: 6px 8px;
    border-bottom: 1px solid var(--border-subtle);
    text-align: left;
  }
  .compare tr.changed {
    background: rgba(255, 85, 68, 0.06);
  }
  .compare .changed-cell {
    color: var(--accent);
  }
  .edit-row.two-col {
    flex-direction: row;
    gap: 12px;
  }
  .edit-row.two-col > .edit-row {
    flex: 1;
  }
  .profile {
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .profile-name {
    margin: 0;
    font-size: var(--text-md);
    font-weight: 500;
  }
  .profile-kv {
    display: grid;
    grid-template-columns: 100px 1fr;
    gap: 4px 12px;
    margin: 4px 0;
    font-size: var(--text-xs);
  }
  .profile-kv dt {
    color: var(--text-tertiary);
  }
  .profile-kv dd {
    margin: 0;
    color: var(--text-primary);
  }
  .findings-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    padding-bottom: 12px;
    margin-bottom: 12px;
    border-bottom: 1px solid var(--border-subtle);
  }
  .findings-actions {
    display: flex;
    gap: 8px;
  }
  .rule-list {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 12px;
    max-height: 60vh;
    overflow-y: auto;
  }
  .rule {
    padding: 12px;
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-default);
    background: var(--bg-base);
    display: flex;
    flex-direction: column;
    gap: 6px;
  }
  .rule-head {
    display: flex;
    align-items: center;
    gap: 10px;
    flex-wrap: wrap;
  }
  .rule-title {
    font-size: var(--text-sm);
    color: var(--text-primary);
    font-weight: 500;
  }
  .rule-desc {
    margin: 0;
    font-size: var(--text-xs);
    line-height: 1.5;
  }
  .rule-line {
    margin: 0;
    font-size: var(--text-xs);
    line-height: 1.5;
  }
  .rule-label {
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
    font-size: 10px;
    margin-right: 8px;
  }
  .t {
    width: 100%;
    border-collapse: collapse;
    font-size: var(--text-sm);
  }
  th {
    text-align: left;
    padding: 8px 12px;
    font-weight: 500;
    font-size: var(--text-xs);
    color: var(--text-secondary);
    border-bottom: 1px solid var(--border-subtle);
  }
  td {
    padding: 8px 12px;
    border-bottom: 1px solid var(--border-subtle);
    vertical-align: top;
  }
  tbody tr.resolved,
  tbody tr.ignored {
    opacity: 0.5;
  }
  .title-line {
    margin: 0;
    color: var(--text-primary);
  }
  .actions-cell {
    white-space: nowrap;
  }
  .actions-row {
    display: flex;
    gap: 8px;
    align-items: center;
  }
  .link {
    background: transparent;
    border: 0;
    color: var(--accent);
    cursor: pointer;
    padding: 0;
    font-size: var(--text-xs);
    line-height: 1.4;
    font-family: inherit;
  }
  .link:hover {
    text-decoration: underline;
  }
  .drift-list {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 12px;
  }
  .drift-item {
    display: flex;
    flex-direction: column;
    gap: 10px;
    padding: 12px 14px;
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-default);
  }
  .drift-head {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 12px;
  }
  .drift-meta {
    display: flex;
    flex-direction: column;
    gap: 4px;
    min-width: 0;
  }
  .drift-title {
    margin: 0;
    font-size: var(--text-sm);
    color: var(--text-primary);
    display: flex;
    align-items: center;
    gap: 6px;
    flex-wrap: wrap;
  }
  .hash {
    background: var(--bg-base);
    padding: 1px 5px;
    border-radius: var(--radius-sm);
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--text-tertiary);
  }
  .diff-section {
    border-top: 1px dashed var(--border-subtle);
    padding-top: 8px;
  }
  .diff-section-title {
    margin: 0 0 6px;
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
    font-size: 10px;
  }
  .diff-rows {
    display: grid;
    grid-template-columns: max-content 1fr;
    gap: 4px 12px;
    margin: 0;
    font-size: var(--text-xs);
  }
  .diff-rows dt {
    margin: 0;
  }
  .diff-rows dd {
    margin: 0;
    font-family: var(--font-mono);
    color: var(--text-primary);
    display: flex;
    align-items: center;
    gap: 6px;
    flex-wrap: wrap;
  }
  .diff-changed .from {
    color: var(--text-tertiary);
    text-decoration: line-through;
  }
  .diff-changed .to {
    color: var(--accent);
  }
  .diff-changed .arrow {
    color: var(--text-tertiary);
  }
  .diff-added {
    color: rgb(34, 197, 94);
  }
  .diff-removed {
    color: var(--text-tertiary);
    text-decoration: line-through;
  }
  .history {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .history li {
    display: flex;
    align-items: center;
    gap: 12px;
  }
  textarea {
    width: 100%;
    background: var(--bg-surface);
    border: 1px solid var(--border-default);
    color: var(--text-primary);
    padding: 8px 12px;
    border-radius: var(--radius-default);
    min-height: 80px;
    font-family: var(--font-mono);
    font-size: var(--text-sm);
    resize: vertical;
  }
  .apply-summary {
    display: grid;
    grid-template-columns: 140px 1fr;
    gap: 4px 12px;
    margin-top: 12px;
    font-size: var(--text-sm);
  }
  .apply-summary dt {
    color: var(--text-tertiary);
  }
  .apply-summary dd {
    margin: 0;
    color: var(--text-primary);
  }
  .apply-summary code {
    font-family: var(--font-mono);
  }

  .agent-grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(280px, 1fr));
    gap: 12px;
  }
  .agent-card {
    display: flex;
    flex-direction: column;
    gap: 10px;
    height: 100%;
  }
  .agent-head {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
  }
  .agent-host {
    font-size: var(--text-md);
    font-weight: 500;
    flex: 1;
    word-break: break-all;
  }
  .agent-kv {
    display: grid;
    grid-template-columns: 100px 1fr;
    gap: 4px 12px;
    margin: 0;
    font-size: var(--text-xs);
  }
  .agent-kv dt {
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .agent-kv dd {
    margin: 0;
    color: var(--text-primary);
    /* `min-width: 0` lets the 1fr column actually shrink below the
       intrinsic content size (browsers default grid items to
       `min-width: auto` which is the content size, so long timestamps
       and machine-ids overflow the card otherwise). `overflow-wrap`
       then breaks the long token at any character boundary. */
    min-width: 0;
    overflow-wrap: anywhere;
  }
  .agent-actions {
    display: flex;
    justify-content: flex-start;
    margin-top: auto;
  }
  /* Mirrors the "Add restore point" tile in
     routes/clusters/[id]/restore-points/+page.svelte so the two enrolment
     CTAs share the same visual language: dashed accent border, circled
     plus glyph, accent-coloured title, tertiary description. */
  .agent-add-card {
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    gap: 8px;
    min-height: 160px;
    background: transparent;
    border: 1px dashed var(--border-default);
    border-radius: var(--radius-sm);
    color: var(--accent);
    font-family: inherit;
    cursor: pointer;
    transition:
      border-color 120ms ease,
      background 120ms ease;
    padding: 20px;
  }
  .agent-add-card:hover {
    border-color: var(--accent);
    background: rgba(255, 85, 68, 0.04);
  }
  .agent-add-card .add-icon {
    width: 32px;
    height: 32px;
    border-radius: 50%;
    border: 1px solid currentColor;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    font-size: 20px;
    line-height: 1;
  }
  .agent-add-card .add-title {
    font-size: 13px;
    font-weight: 500;
  }
  .agent-add-card .add-meta {
    font-size: 11px;
    color: var(--text-tertiary);
    text-align: center;
  }

  .enroll-form {
    display: flex;
    flex-direction: column;
    gap: 16px;
  }
  .enroll-intro {
    margin: 0;
  }
  .enroll-section {
    border: 0;
    padding: 0;
    margin: 0;
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .enroll-cmd {
    display: flex;
    gap: 12px;
    align-items: center;
    flex-wrap: wrap;
  }
  .enroll-cmd-line {
    flex: 1;
    min-width: 280px;
    background: var(--bg-base);
    border: 1px solid var(--border-subtle);
    padding: 10px 12px;
    border-radius: var(--radius-sm);
    font-size: var(--text-xs);
    font-family: var(--font-mono);
    color: var(--text-primary);
    word-break: break-all;
    user-select: all;
  }
  .enroll-cmd-actions {
    display: flex;
    gap: 6px;
  }
  .enroll-meta {
    display: grid;
    grid-template-columns: max-content 1fr;
    gap: 4px 12px;
    padding: 10px 12px;
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-default);
    background: var(--bg-surface);
    font-size: var(--text-sm);
  }
  .enroll-meta-row {
    display: contents;
  }
  .enroll-meta-key {
    color: var(--text-tertiary);
  }
  .enroll-meta-val {
    color: var(--text-primary);
    font-family: var(--font-mono);
    word-break: break-all;
  }
  .danger-zone {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 16px;
    flex-wrap: wrap;
  }
  .danger-info {
    flex: 1;
    min-width: 280px;
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .danger-title {
    margin: 0;
    font-size: var(--text-sm);
    font-weight: 500;
    color: var(--text-primary);
  }
  .danger-desc {
    margin: 0;
    line-height: 1.5;
  }
  .reason-label {
    display: block;
    margin-top: 12px;
    margin-bottom: 4px;
    font-size: 11px;
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .reason-input {
    width: 100%;
    background: var(--bg-base);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-sm);
    color: var(--text-primary);
    font-family: inherit;
    font-size: var(--text-sm);
    padding: 8px 10px;
    resize: vertical;
  }
  .reason-input:focus {
    outline: none;
    border-color: var(--accent);
  }
</style>
