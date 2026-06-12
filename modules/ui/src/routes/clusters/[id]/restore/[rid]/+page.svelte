<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { page } from '$app/stores';
  import { onDestroy, onMount } from 'svelte';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import LogStream from '$lib/components/LogStream.svelte';
  import Section from '$lib/components/Section.svelte';
  import Button from '$lib/components/Button.svelte';
  import Modal from '$lib/components/Modal.svelte';
  import Input from '$lib/components/Input.svelte';
  import PsqlShell from '$lib/components/PsqlShell.svelte';
  import { apiClient } from '$lib/api';
  import { events } from '$lib/stores/events';
  import { toasts } from '$lib/stores/toasts';
  import { clustersStore, ensureClustersLoaded } from '$lib/stores/clusters';
  import { formatBytes, formatDate } from '$lib/format';
  import type { RestoreRun } from '$lib/domain';

  // ----- Upgrade-test assertion display helpers -----------------------------
  //
  // The agent-side runner emits assertions with a tiny matcher language:
  //   "starts:18"  → "starts with 18" (used for server_version_num)
  //   "gt:0"       → "> 0"
  //   "<exact>"    → case-insensitive equality
  // These render as raw strings without help, so we humanize them here.
  // The same goes for the assertion's `name` (snake_case identifier) and
  // its `actual` value when we know how to format it.

  type AssertionInfo = { label: string; description?: string };

  /**
   * Map a known assertion id to a human label. Unknown ids fall back to
   * Title Case'ing the snake_case identifier so future assertions surface
   * reasonably without code changes.
   */
  function humanizeAssertion(name: string): AssertionInfo {
    const known: Record<string, AssertionInfo> = {
      server_version_matches_target: {
        label: 'Server version matches target',
        description: 'The upgraded cluster reports the requested PG major.',
      },
      non_empty_relation_set: {
        label: 'Non-empty relation set',
        description: 'pg_class has at least one user relation after upgrade.',
      },
      extensions_present: {
        label: 'Extensions present',
        description: 'pg_extension has at least one row.',
      },
    };
    const hit = known[name];
    if (hit) return hit;
    const label = name
      .split('_')
      .map((w) => (w ? w.charAt(0).toUpperCase() + w.slice(1) : ''))
      .join(' ');
    return { label };
  }

  /**
   * Decode the matcher syntax used in the `expected` column into a
   * readable form. Unknown shapes fall through unchanged.
   */
  function prettyExpected(expected: string): string {
    if (!expected) return '—';
    if (expected.startsWith('starts:')) return `starts with ${expected.slice(7)}`;
    if (expected.startsWith('gt:')) return `> ${expected.slice(3)}`;
    return expected;
  }

  /**
   * Format the actual value for assertions whose semantics we know.
   * server_version_num is a packed integer (major*10000 + minor) — split
   * into the conventional X.Y display so "180003" reads as "18.0.3".
   */
  function prettyActual(name: string, actual: string): string {
    if (!actual) return '—';
    if (name === 'server_version_matches_target') {
      const n = parseInt(actual, 10);
      if (!Number.isNaN(n) && n > 0) {
        const major = Math.floor(n / 10000);
        const rest = n % 10000;
        return `PG ${major}.${rest.toString().padStart(4, '0').replace(/^0+/, '') || '0'}`;
      }
    }
    return actual;
  }

  $: rid = $page.params.rid ?? '';
  // Resolve the cluster name from the loaded store so the metadata block
  // shows "cluster-a" rather than the raw UUID. Falls back to the UUID
  // while the store is still loading or if the cluster has been deleted.
  $: clusterName = run
    ? ($clustersStore.find((c) => c.id === run!.clusterId)?.name ?? run.clusterId)
    : '';
  let run: RestoreRun | null = null;
  // Sandbox liveness probe — the row's `sandbox_endpoint` says we *had* a
  // sandbox, but the container might be gone (TTL GC, manual rm, host
  // restart). We hit the backend probe before flipping the UI to "ready".
  // null = unknown / probing, true = SELECT 1 succeeded, false = either
  // never provisioned or unreachable.
  let sandboxReachable: boolean | null = null;
  let sandboxDetail: string = '';

  // Browse modal state — mirrors the wizard outcome-phase modal so
  // operators landing on the restore detail after the wizard closes
  // still have full sandbox access.
  let browseOpen = false;
  let browseLoading = false;
  let browseTables: Array<{ schema: string; name: string; rowCount: number; sizeBytes: number }> =
    [];
  let browseFilter = '';

  // Destroy-sandbox confirmation modal — themed (no native confirm()).
  let destroyOpen = false;
  let destroyBusy = false;

  function askDestroy() {
    destroyOpen = true;
  }
  async function confirmDestroy() {
    destroyBusy = true;
    try {
      await apiClient.restores.destroySandbox(rid);
      toasts.success('Sandbox destroyed');
      destroyOpen = false;
      await load();
    } catch (e) {
      toasts.error(`Destroy failed: ${(e as Error).message ?? e}`);
    } finally {
      destroyBusy = false;
    }
  }

  // psql shell modal — widget lives in `$lib/components/PsqlShell.svelte`
  // and owns its own state. We only track the open flag so the Sandbox
  // actions row can trigger it.
  let shellOpen = false;

  async function load() {
    run = await apiClient.restores.get(rid);
    if (run?.status === 'success' && run?.sandboxEndpoint) {
      const s = await apiClient.restores.sandboxStatus(rid);
      sandboxReachable = s.reachable;
      sandboxDetail = s.detail ?? '';
    } else {
      sandboxReachable = false;
      sandboxDetail = '';
    }
  }

  // Auto-refresh + SSE: pick up sandbox readiness, status flips, and the
  // sandbox going away (expired) without a manual refresh.
  let refreshTimer: ReturnType<typeof setInterval> | null = null;
  const sseUnsubs: (() => void)[] = [];

  onMount(() => {
    void ensureClustersLoaded();
    void load();
    refreshTimer = setInterval(() => {
      if (typeof document !== 'undefined' && document.hidden) return;
      void load();
    }, 60_000);
    const onAny = (data: Record<string, unknown>) => {
      if (data?.id === rid) void load();
    };
    sseUnsubs.push(
      events.on('restore.progress', onAny),
      events.on('restore.completed', onAny),
      events.on('restore.failed', onAny),
    );
  });
  onDestroy(() => {
    if (refreshTimer) clearInterval(refreshTimer);
    for (const off of sseUnsubs) off();
  });
  $: if (rid) load();

  async function openBrowse() {
    if (!run?.sandboxEndpoint) return;
    browseOpen = true;
    browseLoading = true;
    browseFilter = '';
    try {
      browseTables = await apiClient.restores.listSandboxTables(rid);
    } catch (e) {
      toasts.error(`Browse failed: ${(e as Error).message ?? e}`);
      browseTables = [];
    } finally {
      browseLoading = false;
    }
  }

  function exportTableSql(qualified: string) {
    const url = apiClient.restores.sandboxTableSqlURL(rid, qualified);
    const a = document.createElement('a');
    a.href = url;
    a.rel = 'noopener';
    a.click();
  }

  // Show the section whenever the backend recorded an endpoint — but the
  // "ready" affordances only light up when the probe confirmed the
  // sandbox is actually reachable.
  $: hasEndpoint =
    run?.status === 'success' && !!run?.sandboxEndpoint && run.sandboxEndpoint.length > 0;
</script>

{#if run}
  <section class="detail" style="padding-top: 16px;">
    <header class="head">
      <h2 class="title">Restore {run.id}</h2>
      <TechBadge
        value={run.intent === 'restore-cluster'
          ? `restore-cluster·${run.clusterMode ?? 'drill'}`
          : run.intent}
      />
      {#if run.isUpgradeTest && run.targetPgVersion}
        <TechBadge value={`upgrade-test → PG ${run.targetPgVersion}`} />
      {/if}
      <StatusDot
        status={run.status === 'success'
          ? 'online'
          : run.status === 'running'
            ? 'running'
            : run.status === 'failed' || run.status === 'aborted'
              ? 'error'
              : 'warning'}
        label={run.status}
      />
    </header>

    {#if run.isUpgradeTest}
      <Section title="Upgrade test">
        <BracketFrame>
          <dl class="kv">
            <dt>method</dt>
            <dd>{run.upgradeMethod ?? 'dump-restore'}</dd>
            <dt>target PG version</dt>
            <dd>{run.targetPgVersion ?? '—'}</dd>
            {#if run.upgradePreflight}
              <dt>source PG version</dt>
              <dd>{run.upgradePreflight.sourcePgVersion}</dd>
              <dt>missing extensions</dt>
              <dd>
                {#if run.upgradePreflight.missingExtensions?.length}
                  <span class="text-warning">
                    {run.upgradePreflight.missingExtensions.join(', ')}
                  </span>
                {:else}
                  <span class="text-success">none</span>
                {/if}
              </dd>
            {/if}
          </dl>
          {#if run.upgradeAssertions?.length}
            {@const passedCount = run.upgradeAssertions.filter((a) => a.passed).length}
            {@const failedCount = run.upgradeAssertions.length - passedCount}
            <header class="assertions-head">
              <h4 class="assertions-title">Post-upgrade assertions</h4>
              <span class="assertions-summary">
                <span class="text-success">{passedCount} passed</span>
                {#if failedCount > 0}
                  · <span class="text-error">{failedCount} failed</span>
                {/if}
              </span>
            </header>
            <table class="assertions-table">
              <thead>
                <tr>
                  <th>Check</th>
                  <th>Severity</th>
                  <th>Expected</th>
                  <th>Actual</th>
                  <th class="r">Result</th>
                </tr>
              </thead>
              <tbody>
                {#each run.upgradeAssertions as a (a.name)}
                  {@const labelInfo = humanizeAssertion(a.name)}
                  <tr class:row-fail={!a.passed}>
                    <td>
                      <div class="check-name">{labelInfo.label}</div>
                      <code class="check-id text-text-tertiary">{a.name}</code>
                    </td>
                    <td>
                      <span class="sev-pill sev-{a.severity}">
                        {a.severity}
                      </span>
                    </td>
                    <td><code>{prettyExpected(a.expected ?? '')}</code></td>
                    <td>
                      <code>{prettyActual(a.name, a.actual ?? '')}</code>
                      {#if a.detail}
                        <div class="check-detail text-xs text-text-tertiary">{a.detail}</div>
                      {/if}
                    </td>
                    <td class="r">
                      <span
                        class="result-pill"
                        class:result-pass={a.passed}
                        class:result-fail={!a.passed}
                      >
                        {a.passed ? '✓ pass' : '✗ fail'}
                      </span>
                    </td>
                  </tr>
                {/each}
              </tbody>
            </table>
          {/if}
        </BracketFrame>
      </Section>
    {/if}

    {#if hasEndpoint}
      <Section title="Sandbox">
        <BracketFrame>
          <div class="sandbox-block">
            <header class="sandbox-head">
              {#if sandboxReachable === true}
                <span class="sandbox-title text-success">Sandbox ready</span>
              {:else if sandboxReachable === false}
                <span class="sandbox-title text-warning">Sandbox unreachable</span>
              {:else}
                <span class="sandbox-title text-text-secondary">Probing sandbox…</span>
              {/if}
              {#if run.expiresAt}
                <span class="sandbox-meta text-xs text-text-tertiary">
                  Expires
                  <strong class="text-text-secondary"
                    >{formatDate(run.expiresAt, 'datetime')}</strong
                  >
                </span>
              {/if}
            </header>
            <dl class="kv">
              <dt>endpoint</dt>
              <dd>
                <TechBadge value={run.sandboxEndpoint ?? '—'} copyable />
              </dd>
              <dt>driver</dt>
              <dd>{run.sandboxDriver ?? '—'}</dd>
              <dt>psql DSN</dt>
              <dd>
                <!-- [M7] Do not fabricate sandbox credentials client-side: the
                     old hardcoded `postgres:postgres@` was wrong for any
                     non-default sandbox. Show only the host/port the backend
                     reports; the role + password are issued out-of-band by the
                     agent. Replace `<user>:<password>` with the credentials
                     printed in the run's logs. -->
                <code class="text-text-secondary">
                  postgres://&lt;user&gt;:&lt;password&gt;@{run.sandboxEndpoint ?? '—'}/postgres
                </code>
                <span class="text-xs text-text-tertiary"
                  >Credentials are issued by the agent — see the run log.</span
                >
              </dd>
            </dl>
            {#if sandboxReachable === false && sandboxDetail}
              <p class="sandbox-warn text-xs text-warning">
                Container did not answer SELECT 1 — it may have been GC'd or its TTL expired.
                Detail: <code>{sandboxDetail}</code>
              </p>
            {/if}
            <div class="sandbox-actions">
              <Button
                variant="secondary"
                iconLeft="terminal-square"
                disabled={sandboxReachable !== true}
                on:click={openBrowse}>Browse tables</Button
              >
              <Button
                variant="secondary"
                iconLeft="download"
                disabled={sandboxReachable !== true}
                on:click={openBrowse}>Export table → SQL</Button
              >
              <Button
                variant="secondary"
                iconLeft="square-terminal"
                disabled={sandboxReachable !== true}
                on:click={() => (shellOpen = true)}>psql shell (read-only)</Button
              >
              <Button
                variant="danger"
                iconLeft="trash"
                disabled={sandboxReachable !== true}
                on:click={askDestroy}>Destroy sandbox</Button
              >
            </div>
          </div>
        </BracketFrame>
      </Section>
    {/if}

    <Section title="Metadata">
      <BracketFrame>
        <dl class="kv">
          <dt>cluster</dt>
          <dd><TechBadge value={clusterName} /></dd>
          <dt>started</dt>
          <dd>{formatDate(run.startedAt, 'datetime')}</dd>
          <dt>completed</dt>
          <dd>{run.completedAt ? formatDate(run.completedAt, 'datetime') : '—'}</dd>
          <dt>target LSN</dt>
          <dd>
            {run.targetLsn ? '' : '—'}{#if run.targetLsn}<TechBadge value={run.targetLsn} />{/if}
          </dd>
          <dt>sandbox</dt>
          <dd>{run.sandboxDriver ?? '—'}</dd>
          <dt>endpoint</dt>
          <dd class="text-text-secondary">{run.sandboxEndpoint ?? '—'}</dd>
          <dt>requested by</dt>
          <dd class="text-text-secondary">{run.requestedBy}</dd>
          {#if run.approvedBy || run.approvals.length > 0 || run.status === 'awaiting-approval'}
            <dt>approved by</dt>
            <dd class="text-text-secondary">{run.approvedBy ?? 'pending'}</dd>
          {/if}
        </dl>
      </BracketFrame>
    </Section>

    <Section title="Logs">
      <BracketFrame>
        <LogStream runId={run.id} live={run.status === 'running'} height="280px" />
      </BracketFrame>
    </Section>
  </section>
{/if}

<!-- Browse / Export tables in the sandbox PG -->
<Modal
  bind:open={browseOpen}
  title="Browse sandbox tables"
  size="lg"
  hideConfirm
  cancelText="Close"
>
  <div class="browse">
    <div class="browse-head">
      <Input
        bind:value={browseFilter}
        placeholder="Filter by schema or table name"
        ariaLabel="Filter tables"
      />
      <span class="browse-meta text-xs text-text-tertiary">
        Sandbox endpoint <code>{run?.sandboxEndpoint ?? '—'}</code>
      </span>
    </div>
    {#if browseLoading}
      <p class="text-sm text-text-tertiary">Loading tables…</p>
    {:else if browseTables.length === 0}
      <p class="text-sm text-text-tertiary">No tables visible in the sandbox.</p>
    {:else}
      {@const filtered = browseTables.filter(
        (t) =>
          !browseFilter ||
          (t.schema + '.' + t.name).toLowerCase().includes(browseFilter.toLowerCase()),
      )}
      <table class="browse-table">
        <thead>
          <tr>
            <th>Schema.table</th>
            <th class="num">Rows (est.)</th>
            <th class="num">Size</th>
            <th></th>
          </tr>
        </thead>
        <tbody>
          {#each filtered as t (t.schema + '.' + t.name)}
            <tr>
              <td><code>{t.schema}.{t.name}</code></td>
              <td class="num">{t.rowCount.toLocaleString('en-US')}</td>
              <td class="num">{formatBytes(t.sizeBytes)}</td>
              <td>
                <Button
                  variant="secondary"
                  size="sm"
                  iconLeft="download"
                  on:click={() => exportTableSql(`${t.schema}.${t.name}`)}
                >
                  Export → SQL
                </Button>
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
    {/if}
  </div>
</Modal>

<!-- Destructive: destroy sandbox -->
<Modal
  bind:open={destroyOpen}
  title="Destroy sandbox?"
  variant="destructive"
  loading={destroyBusy}
  confirmText="Destroy sandbox"
  cancelText="Keep it"
  onConfirm={confirmDestroy}
>
  <p class="text-sm text-text-secondary">
    This will stop and remove the sandbox container
    <strong class="text-accent">pgbc-sandbox-{rid.slice(0, 8)}</strong> and delete its volume. Any open
    psql shells or pending exports will fail immediately. The restore run row stays in history.
  </p>
  <p class="text-xs text-text-tertiary">This action cannot be undone.</p>
</Modal>

<PsqlShell {rid} bind:open={shellOpen} />

<style>
  .detail {
    display: flex;
    flex-direction: column;
    gap: 16px;
  }
  .head {
    display: flex;
    align-items: center;
    gap: 12px;
  }
  .title {
    margin: 0;
    font-size: var(--text-lg);
  }
  .kv {
    display: grid;
    grid-template-columns: 160px 1fr;
    gap: 6px 12px;
    margin: 0;
    font-size: var(--text-sm);
  }
  .kv dt {
    color: var(--text-tertiary);
  }
  .kv dd {
    margin: 0;
    color: var(--text-primary);
  }
  .sandbox-block {
    display: flex;
    flex-direction: column;
    gap: 10px;
  }
  .sandbox-head {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 12px;
  }
  .sandbox-title {
    font-size: var(--text-md);
    font-weight: 500;
  }
  .sandbox-actions {
    display: flex;
    gap: 8px;
    flex-wrap: wrap;
  }
  .sandbox-warn {
    margin: 0;
    padding: 6px 10px;
    border: 1px solid rgba(255, 170, 0, 0.3);
    border-radius: var(--radius-sm);
    background: rgba(255, 170, 0, 0.06);
  }
  .sandbox-warn code {
    color: var(--text-secondary);
  }
  .browse {
    display: flex;
    flex-direction: column;
    gap: 12px;
  }
  .browse-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
  }
  .browse-meta code {
    color: var(--text-secondary);
  }
  .browse-table {
    width: 100%;
    border-collapse: collapse;
    font-size: var(--text-sm);
  }
  .browse-table th,
  .browse-table td {
    padding: 6px 10px;
    border-bottom: 1px solid var(--border-subtle);
    text-align: left;
  }
  .browse-table th.num,
  .browse-table td.num {
    text-align: right;
    font-family: var(--font-mono);
  }
  .browse-table tbody tr:hover {
    background: var(--bg-surface-2);
  }

  /* Post-upgrade assertions table -------------------------------------- */
  .assertions-head {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 12px;
    margin: 16px 0 8px 0;
  }
  .assertions-title {
    margin: 0;
    font-size: var(--text-md);
    font-weight: 500;
  }
  .assertions-summary {
    font-size: var(--text-sm);
    color: var(--text-tertiary);
  }
  .assertions-table {
    width: 100%;
    border-collapse: collapse;
    font-size: var(--text-sm);
  }
  .assertions-table th,
  .assertions-table td {
    padding: 8px 10px;
    border-bottom: 1px solid var(--border-subtle);
    text-align: left;
    vertical-align: top;
  }
  .assertions-table th {
    font-weight: 500;
    color: var(--text-tertiary);
    text-transform: uppercase;
    font-size: var(--text-xs);
    letter-spacing: 0.04em;
  }
  .assertions-table th.r,
  .assertions-table td.r {
    text-align: right;
  }
  .assertions-table tbody tr:last-child td {
    border-bottom: none;
  }
  .assertions-table tbody tr.row-fail {
    background: rgba(255, 70, 70, 0.04);
  }
  .check-name {
    font-weight: 500;
    color: var(--text-primary);
  }
  .check-id {
    display: block;
    margin-top: 2px;
    font-size: var(--text-xs);
    font-family: var(--font-mono);
  }
  .check-detail {
    margin-top: 4px;
  }

  /* Pills ----------------------------------------------------------------- */
  .sev-pill,
  .result-pill {
    display: inline-flex;
    align-items: center;
    padding: 2px 8px;
    border-radius: 999px;
    font-size: var(--text-xs);
    font-weight: 500;
    line-height: 1.4;
    border: 1px solid transparent;
    text-transform: uppercase;
    letter-spacing: 0.03em;
  }
  .sev-error {
    color: #ef6c6c;
    background: rgba(239, 108, 108, 0.1);
    border-color: rgba(239, 108, 108, 0.3);
  }
  .sev-warn {
    color: #e0a93b;
    background: rgba(224, 169, 59, 0.1);
    border-color: rgba(224, 169, 59, 0.3);
  }
  .sev-info {
    color: var(--text-secondary);
    background: var(--bg-surface-2);
    border-color: var(--border-subtle);
  }
  .result-pass {
    color: #4ade80;
    background: rgba(74, 222, 128, 0.08);
    border-color: rgba(74, 222, 128, 0.28);
  }
  .result-fail {
    color: #ef6c6c;
    background: rgba(239, 108, 108, 0.1);
    border-color: rgba(239, 108, 108, 0.3);
  }
</style>
