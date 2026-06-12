<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { goto } from '$app/navigation';
  import { onMount } from 'svelte';
  import Button from '$lib/components/Button.svelte';
  import Input from '$lib/components/Input.svelte';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import PageHeader from '$lib/components/PageHeader.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import { apiClient } from '$lib/api';
  import { commonCopy } from '$lib/copy/common';
  import { canDo } from '$lib/auth/rbac';
  import { toasts } from '$lib/stores/toasts';
  import type { ConfigProfile, Criticality, StorageBackend } from '$lib/domain';

  type Step = 1 | 2 | 3 | 4 | 5;
  let step: Step = 1;

  // Step 1 — Profile
  let profiles: ConfigProfile[] = [];
  let chosenProfileId: string | null = null;
  let skipProfile = false;

  // Step 2 — Identity
  let name = '';
  let description = '';
  let criticality: Criticality = 'high';
  let nameError = '';
  let sizeEstimate: 'small' | 'medium' | 'large' | 'huge' = 'medium';
  let workloadHint: 'oltp' | 'analytics' | 'time-series' | 'mixed' = 'oltp';

  // Step 3 — Storage
  let storages: StorageBackend[] = [];
  let storageBackendId = '';
  let createNewStorage = false;
  let newStorageName = '';
  let newStorageBucket = '';
  let newStorageRegion = 'eu-west-1';

  // Computed RTO/RPO from profile + criticality
  let rtoTargetSeconds = 600;
  let rpoTargetSeconds = 60;
  const presets: Record<Criticality, { rto: number; rpo: number }> = {
    critical: { rto: 300, rpo: 60 },
    high: { rto: 900, rpo: 300 },
    medium: { rto: 1800, rpo: 3600 },
    low: { rto: 3600, rpo: 86400 },
  };

  // Step 4 — Enrollment
  let token = '';
  let compoundToken = '';
  let consoleUrl = '';
  let caFingerprint = '';
  let revealed = false;
  let createdClusterId = '';
  // [M3] Guards the multi-write step-3 against double-submit. `creating`
  // disables Next while the writes are in flight; once a cluster has been
  // created (createdClusterId set) we never re-run the create path on a
  // retry — we just advance — so a partial failure can't mint a duplicate.
  let creating = false;
  // The single line we expect operators to copy/paste. With a compound
  // token we show the self-describing form (no --console flag); the
  // legacy raw-secret form is the fallback when the backend hasn't
  // been configured with PGBC_AGENT_ENROLL_URL.
  $: enrollCommand = compoundToken
    ? `pgbelaycrew-agent enroll --token=${compoundToken}`
    : token
      ? `pgbelaycrew-agent enroll --token=${token} --console=${consoleUrl || '<console-url>'}`
      : '';

  // Step 5 — Pre-flight
  type CheckState = 'pending' | 'running' | 'ok' | 'warn' | 'fail';
  let checks: Array<{ key: string; label: string; state: CheckState; detail?: string }> = [];
  let preflightStarted = false;

  const critOptions: Criticality[] = ['critical', 'high', 'medium', 'low'];

  $: chosenProfile = profiles.find((p) => p.id === chosenProfileId) ?? null;

  // When criticality changes, re-derive default targets unless a profile already set them.
  $: if (criticality && !chosenProfileId) {
    const p = presets[criticality];
    rtoTargetSeconds = p.rto;
    rpoTargetSeconds = p.rpo;
  }

  // Heuristic profile recommendation based on the user's hint inputs
  $: recommendedProfileId = (() => {
    if (workloadHint === 'time-series') return 'cp-timeseries';
    if (workloadHint === 'analytics') return 'cp-warehouse';
    if (sizeEstimate === 'huge') return 'cp-very-large';
    if (criticality === 'critical') return 'cp-oltp';
    if (sizeEstimate === 'small' && (criticality === 'medium' || criticality === 'low'))
      return 'cp-small-critical';
    return 'cp-oltp';
  })();

  onMount(async () => {
    if (!canDo('cluster.create')) {
      toasts.error(commonCopy.errors.rbacBlocked);
      goto('/clusters');
      return;
    }
    [profiles, storages] = await Promise.all([
      apiClient.configuration.profiles(),
      apiClient.storageBackends.list(),
    ]);
    storageBackendId = storages[0]?.id ?? '';
  });

  function validateName(): boolean {
    if (!name.trim()) {
      nameError = 'Name is required';
      return false;
    }
    if (!/^[a-z0-9-]+$/.test(name)) {
      nameError = 'Lowercase, digits and dashes only';
      return false;
    }
    nameError = '';
    return true;
  }

  function applyProfileToTargets(p: ConfigProfile | null) {
    if (!p) return;
    // Profile-driven defaults — derive RTO/RPO from cadence + criticality
    if (p.id === 'cp-oltp') {
      rtoTargetSeconds = 600;
      rpoTargetSeconds = 60;
    } else if (p.id === 'cp-timeseries') {
      rtoTargetSeconds = 1800;
      rpoTargetSeconds = 600;
    } else if (p.id === 'cp-warehouse') {
      rtoTargetSeconds = 7200;
      rpoTargetSeconds = 86400;
    } else if (p.id === 'cp-small-critical') {
      rtoTargetSeconds = 300;
      rpoTargetSeconds = 60;
    } else if (p.id === 'cp-very-large') {
      rtoTargetSeconds = 7200;
      rpoTargetSeconds = 3600;
    }
  }

  async function next() {
    if (step === 1) {
      if (!skipProfile && !chosenProfileId) {
        toasts.error('Pick a profile or use Advanced to skip');
        return;
      }
      applyProfileToTargets(chosenProfile);
      step = 2;
      return;
    }
    if (step === 2) {
      if (!validateName()) return;
      step = 3;
      return;
    }
    if (step === 3) {
      // [M3] If the cluster was already created on a previous (partially
      // failed) attempt, never re-run the create path — just advance. This
      // is the dup-create guard.
      if (createdClusterId) {
        step = 4;
        return;
      }
      if (creating) return;
      if (createNewStorage && (!newStorageName.trim() || !newStorageBucket.trim())) {
        toasts.error('Storage name and bucket are required');
        return;
      }
      creating = true;
      try {
        if (createNewStorage) {
          const sb = await apiClient.storageBackends.create({
            name: newStorageName.trim(),
            type: 's3',
            // The wizard's region picker is currently AWS-only; richer provider
            // selection lives on /storage-backends/new.
            provider: 'aws',
            endpoint: `s3.${newStorageRegion}.amazonaws.com`,
            region: newStorageRegion,
            bucket: newStorageBucket.trim(),
            versioning: true,
            objectLock: false,
          });
          storageBackendId = sb.id;
          toasts.success(`Storage backend ${sb.name} created`);
        }
        // Now create the cluster.
        const c = await apiClient.clusters.create({
          name,
          description,
          criticality,
          rtoTargetSeconds,
          rpoTargetSeconds,
          storageBackendId,
        });
        // Mark the cluster as created immediately so any failure in the
        // dependent writes below can't lead to a second cluster on retry.
        createdClusterId = c.id;
        // [M3] Policy apply and enroll-token mint both depend only on the
        // freshly-created cluster id and are independent of each other, so
        // run them in parallel.
        const [, t] = await Promise.all([
          chosenProfile
            ? apiClient.policies.update(c.id, {
                fullSchedule: chosenProfile.fullSchedule,
                deltaSchedule: chosenProfile.deltaSchedule,
                retentionDays: chosenProfile.retentionDays,
                retentionMinFulls: chosenProfile.retentionMinFulls,
                compression: chosenProfile.compression,
              })
            : Promise.resolve(null),
          apiClient.clusters.enrollToken(c.id),
        ]);
        token = t.token;
        compoundToken = t.compoundToken;
        consoleUrl = t.consoleUrl;
        caFingerprint = t.caFingerprint;
        toasts.success(`Cluster ${c.name} created`);
        step = 4;
      } catch (e) {
        toasts.error(
          `Could not finish creating the cluster: ${e instanceof Error ? e.message : String(e)}`,
        );
      } finally {
        creating = false;
      }
      return;
    }
    if (step === 4) {
      step = 5;
      runPreflight();
      return;
    }
  }

  function back() {
    if (step > 1) step = (step - 1) as Step;
  }

  // runPreflight drives the post-create checks from REAL backend probes.
  // It used to play a hardcoded setTimeout scenario that always went green
  // regardless of the actual cluster/storage state. The storage checks now
  // hit the real probe endpoint; the PG/TLS checks read the cluster's
  // discovered state; and the checks that can only run once the agent has
  // attached + taken a first backup are marked honestly (warn) rather than
  // fabricated as passing.
  async function runPreflight() {
    if (preflightStarted) return;
    preflightStarted = true;
    checks = [
      { key: 'tls', label: 'Agent ↔ controller TLS handshake', state: 'pending' },
      { key: 'pg', label: 'PostgreSQL version compatibility (≥ 14)', state: 'pending' },
      { key: 'archive', label: 'archive_command write permission', state: 'pending' },
      { key: 'storage-head', label: 'Storage HEAD bucket', state: 'pending' },
      { key: 'storage-put', label: 'Storage PUT/GET round-trip', state: 'pending' },
      { key: 'versioning', label: 'Bucket versioning + Object Lock', state: 'pending' },
      { key: 'verify', label: 'First L1 verification', state: 'pending' },
    ];
    const set = (key: string, state: CheckState, detail?: string) => {
      checks = checks.map((c) =>
        c.key === key ? { ...c, state, ...(detail ? { detail } : {}) } : c,
      );
    };

    // Storage backend — real HEAD/PUT round-trip + versioning/Object-Lock.
    if (storageBackendId) {
      set('storage-head', 'running');
      set('storage-put', 'running');
      set('versioning', 'running');
      try {
        const p = await apiClient.storageBackends.testConnection(storageBackendId);
        set('storage-head', p.headOk ? 'ok' : 'fail');
        set(
          'storage-put',
          p.putOk ? 'ok' : 'fail',
          p.putOk ? `Round-trip ${p.latencyMs} ms` : undefined,
        );
        if (p.versioningOff || p.objectLockOff) {
          set(
            'versioning',
            'warn',
            p.versioningOff
              ? 'Versioning is OFF — recommended for production'
              : 'Object Lock is OFF — recommended for compliance',
          );
        } else {
          set('versioning', 'ok', 'Versioning + Object Lock enabled');
        }
      } catch {
        set('storage-head', 'fail', 'Probe failed');
        set('storage-put', 'fail');
        set('versioning', 'warn', 'Could not determine versioning state');
      }
    } else {
      set('storage-head', 'warn', 'No storage backend selected');
      set('storage-put', 'warn', 'No storage backend selected');
      set('versioning', 'warn', 'No storage backend selected');
    }

    // Cluster / agent / PostgreSQL version — reflects real discovery. The
    // enrollment token was just minted, so the agent may not have attached
    // yet; in that case we say so rather than claiming a green handshake.
    set('tls', 'running');
    set('pg', 'running');
    try {
      const c = createdClusterId ? await apiClient.clusters.get(createdClusterId) : null;
      if (c && c.pgVersion) {
        set('tls', 'ok');
        const major = parseInt(String(c.pgVersion).split('.')[0] ?? '', 10);
        if (!Number.isNaN(major) && major >= 14) {
          set('pg', 'ok', `PostgreSQL ${c.pgVersion} detected`);
        } else {
          set('pg', 'warn', `PostgreSQL ${c.pgVersion} detected — below 14 may be unsupported`);
        }
      } else {
        set('tls', 'warn', 'Agent not attached yet — runs on first heartbeat');
        set('pg', 'warn', 'Awaiting agent discovery');
      }
    } catch {
      set('tls', 'warn', 'Agent not attached yet — runs on first heartbeat');
      set('pg', 'warn', 'Awaiting agent discovery');
    }

    // These only run server-side once the agent is attached and has taken a
    // first backup. Mark them honestly instead of fabricating a pass.
    set('archive', 'warn', 'Verified on first backup after the agent attaches');
    set('verify', 'warn', 'First L1 verification runs after enrollment');
  }

  $: allChecksDone =
    checks.length > 0 && checks.every((c) => c.state !== 'pending' && c.state !== 'running');
  $: anyCheckFailed = checks.some((c) => c.state === 'fail');

  function done() {
    goto(`/clusters/${createdClusterId}`);
  }
</script>

<PageHeader
  title="Create cluster"
  subtitle="5 steps — profile, identity, storage, enrollment, pre-flight checks"
/>

<div class="wizard">
  <ol class="steps" aria-label="Wizard steps">
    <li class:active={step === 1} class:done={step > 1}>1. Profile</li>
    <li class:active={step === 2} class:done={step > 2}>2. Identity</li>
    <li class:active={step === 3} class:done={step > 3}>3. Storage</li>
    <li class:active={step === 4} class:done={step > 4}>4. Enrollment</li>
    <li class:active={step === 5}>5. Pre-flight</li>
  </ol>

  <BracketFrame padding="lg">
    <div class="step">
      {#if step === 1}
        <p class="text-sm text-text-secondary">
          Pick a profile to pre-fill backup cadence + retention. You can override individual fields
          later.
        </p>
        <div class="hints">
          <label class="hint-row">
            <span class="hint-label">Workload</span>
            <select bind:value={workloadHint}>
              <option value="oltp">OLTP — orders, payments, sessions</option>
              <option value="analytics">Analytics — reporting, warehouse</option>
              <option value="time-series">Time-series — telemetry, metrics</option>
              <option value="mixed">Mixed</option>
            </select>
          </label>
          <label class="hint-row">
            <span class="hint-label">Estimated size</span>
            <select bind:value={sizeEstimate}>
              <option value="small">&lt; 100 GB</option>
              <option value="medium">100 GB – 1 TB</option>
              <option value="large">1 – 5 TB</option>
              <option value="huge">&gt; 5 TB</option>
            </select>
          </label>
        </div>
        <div class="profile-pick-grid">
          {#each profiles as p (p.id)}
            <label class="profile-pick" class:active={chosenProfileId === p.id}>
              <input type="radio" bind:group={chosenProfileId} value={p.id} name="profile" />
              <div class="profile-pick-head">
                <span class="profile-pick-name text-accent">{p.name}</span>
                {#if p.id === recommendedProfileId}
                  <span class="profile-pick-badge">★ Recommended</span>
                {/if}
              </div>
              <p class="text-xs text-text-secondary">{p.description}</p>
              <dl class="profile-pick-kv">
                <dt>full</dt>
                <dd><TechBadge value={p.fullSchedule} variant="success" /></dd>
                <dt>delta</dt>
                <dd>
                  {#if p.deltaSchedule}<TechBadge value={p.deltaSchedule} variant="delta" />{:else}
                    —
                  {/if}
                </dd>
                <dt>retention</dt>
                <dd>{p.retentionDays}d</dd>
              </dl>
            </label>
          {/each}
        </div>
        <label class="advanced">
          <input type="checkbox" bind:checked={skipProfile} />
          <span class="text-xs text-text-secondary"
            >Advanced — skip profile, configure manually after creation</span
          >
        </label>
      {:else if step === 2}
        <Input
          label="Name"
          bind:value={name}
          placeholder="my-cluster"
          helpText="Lowercase, digits and dashes only"
          error={nameError}
          required
        />
        <Input label="Description" bind:value={description} />
        <fieldset class="crit">
          <legend class="hint-label">Criticality</legend>
          <div class="crit-grid">
            {#each critOptions as c (c)}
              <label class="crit-card" class:active={criticality === c}>
                <input type="radio" bind:group={criticality} value={c} name="crit" />
                <span class="crit-name">{c}</span>
                <span class="text-xs text-text-secondary"
                  >RTO {presets[c].rto}s · RPO {presets[c].rpo}s</span
                >
              </label>
            {/each}
          </div>
        </fieldset>
        {#if chosenProfile}
          <p class="text-xs text-text-tertiary">
            Profile <strong>{chosenProfile.name}</strong> sets RTO {rtoTargetSeconds}s · RPO
            {rpoTargetSeconds}s — override below if your SLA differs.
          </p>
        {/if}
        <div class="targets-row">
          <Input label="RTO target (seconds)" type="number" bind:value={rtoTargetSeconds} />
          <Input label="RPO target (seconds)" type="number" bind:value={rpoTargetSeconds} />
        </div>
      {:else if step === 3}
        <p class="text-sm text-text-secondary">
          Pick an existing storage backend or create a new one. The cluster will write its WAL-G
          archives here.
        </p>
        <div class="storage-toggle" role="tablist">
          <button
            type="button"
            class="storage-tab"
            class:active={!createNewStorage}
            on:click={() => (createNewStorage = false)}
            role="tab"
            aria-selected={!createNewStorage}>Use existing</button
          >
          <button
            type="button"
            class="storage-tab"
            class:active={createNewStorage}
            on:click={() => (createNewStorage = true)}
            role="tab"
            aria-selected={createNewStorage}>Create new</button
          >
        </div>
        {#if !createNewStorage}
          <label class="hint-row">
            <span class="hint-label">Storage backend</span>
            <select bind:value={storageBackendId}>
              {#each storages as s (s.id)}
                <option value={s.id}>{s.name} — {s.type}/{s.region} · {s.bucket}</option>
              {/each}
            </select>
          </label>
        {:else}
          <Input label="Backend name" bind:value={newStorageName} placeholder="prod-eu-west" />
          <Input label="Bucket" bind:value={newStorageBucket} placeholder="pgbelaycrew-prod-2" />
          <label class="hint-row">
            <span class="hint-label">Region</span>
            <select bind:value={newStorageRegion}>
              <option value="eu-west-1">eu-west-1 (Ireland)</option>
              <option value="eu-west-3">eu-west-3 (Paris)</option>
              <option value="us-east-1">us-east-1 (N. Virginia)</option>
              <option value="us-west-2">us-west-2 (Oregon)</option>
              <option value="fr-par">fr-par (Scaleway Paris)</option>
            </select>
          </label>
          <p class="text-xs text-text-tertiary">
            Versioning will be enabled by default. You can enable Object Lock from the storage
            backend page after enrollment.
          </p>
        {/if}
      {:else if step === 4}
        <p class="text-sm text-text-secondary">
          Cluster <strong class="text-accent">{name}</strong> is registered. Install the agent on
          the target host, then run the command below — TTL is 1 hour.
          {#if compoundToken}
            The token bundles the console URL and a CA fingerprint that the agent pins during the
            TLS handshake; no separate <code>--console</code> flag is needed.
          {/if}
        </p>
        <BracketFrame>
          <div class="enroll-cmd">
            <code class="enroll-cmd-line">
              {revealed || !compoundToken
                ? enrollCommand
                : enrollCommand.replace(compoundToken, compoundToken.slice(0, 16) + '…')}
            </code>
            <div class="enroll-cmd-actions">
              <Button variant="filled" size="sm" on:click={() => (revealed = !revealed)}
                >{revealed ? 'Hide' : 'Reveal'}</Button
              >
              <Button
                variant="filled"
                size="sm"
                on:click={async () => {
                  if (enrollCommand) {
                    await navigator.clipboard.writeText(enrollCommand);
                    toasts.success(commonCopy.actions.copied);
                  }
                }}>{commonCopy.actions.copy}</Button
              >
            </div>
          </div>
        </BracketFrame>
        {#if caFingerprint}
          <p class="text-xs text-text-tertiary">
            CA fingerprint pinned in token: <code>{caFingerprint.slice(0, 16)}…</code>
          </p>
        {/if}
        <div class="install-grid">
          <BracketFrame>
            <div class="install">
              <p class="install-title">.deb / .rpm</p>
              <code>sudo apt install pgbelaycrew-agent && {enrollCommand}</code>
            </div>
          </BracketFrame>
          <BracketFrame>
            <div class="install">
              <p class="install-title">Docker</p>
              <code
                >docker run --rm pgbelaycrew/agent:latest {enrollCommand.replace(
                  'pgbelaycrew-agent ',
                  '',
                )}</code
              >
            </div>
          </BracketFrame>
          <BracketFrame>
            <div class="install">
              <p class="install-title">Homebrew (macOS)</p>
              <code>brew install pgbelaycrew && {enrollCommand}</code>
            </div>
          </BracketFrame>
        </div>
      {:else if step === 5}
        <p class="text-sm text-text-secondary">
          Pre-flight checks — the controller validates the cluster ↔ storage triangle before going
          live.
        </p>
        <ul class="checks">
          {#each checks as c (c.key)}
            <li class={`check check-${c.state}`}>
              <span class="check-state" aria-hidden="true">
                {#if c.state === 'pending'}…{:else if c.state === 'running'}<StatusDot
                    status="running"
                    label="running"
                  />{:else if c.state === 'ok'}✓{:else if c.state === 'warn'}⚠{:else}✗{/if}
              </span>
              <span class="check-label">{c.label}</span>
              {#if c.detail}<span class="check-detail">{c.detail}</span>{/if}
            </li>
          {/each}
        </ul>
        {#if !preflightStarted}
          <p class="text-xs text-text-tertiary">Preparing checks…</p>
        {:else if !allChecksDone}
          <p class="text-xs text-text-tertiary">Running pre-flight…</p>
        {:else if anyCheckFailed}
          <p class="text-xs text-danger">⚠ Pre-flight failed — fix issues before going live.</p>
        {:else}
          <p class="text-xs text-success">All checks passed — cluster ready.</p>
        {/if}
      {/if}
    </div>
  </BracketFrame>

  <footer class="wizard-footer">
    <Button variant="secondary" on:click={back} disabled={step === 1}
      >{commonCopy.actions.back}</Button
    >
    {#if step < 5}
      <Button variant="primary" on:click={next} disabled={creating} loading={creating}
        >{commonCopy.actions.next}</Button
      >
    {:else}
      <Button variant="primary" disabled={!allChecksDone || anyCheckFailed} on:click={done}
        >{commonCopy.actions.done}</Button
      >
    {/if}
  </footer>
</div>

<style>
  .wizard {
    display: grid;
    grid-template-columns: 220px 1fr;
    gap: 24px;
    align-items: start;
  }
  .steps {
    display: flex;
    flex-direction: column;
    gap: 12px;
    list-style: none;
    margin: 0;
    padding: 0;
    font-size: var(--text-sm);
  }
  .steps li {
    color: var(--text-tertiary);
    padding-left: 12px;
    border-left: 2px solid var(--border-default);
  }
  .steps li.active {
    color: var(--accent);
    border-left-color: var(--accent);
  }
  .steps li.done {
    color: var(--text-secondary);
  }
  .step {
    min-height: 360px;
    display: flex;
    flex-direction: column;
    gap: 16px;
  }

  .hint-label {
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.08em;
    color: var(--text-tertiary);
  }
  .hints {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 12px;
  }
  .hint-row {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  select {
    background: var(--bg-surface);
    border: 1px solid var(--border-default);
    color: var(--text-primary);
    padding: 8px 12px;
    font-family: var(--font-mono);
    font-size: var(--text-sm);
    border-radius: var(--radius-default);
  }

  .profile-pick-grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(260px, 1fr));
    gap: 12px;
  }
  .profile-pick {
    display: flex;
    flex-direction: column;
    gap: 6px;
    padding: 12px;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-default);
    background: var(--bg-surface);
    cursor: pointer;
  }
  .profile-pick.active {
    border-color: var(--accent);
    background: rgba(255, 85, 68, 0.04);
  }
  .profile-pick input {
    display: none;
  }
  .profile-pick-head {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 8px;
  }
  .profile-pick-name {
    font-size: var(--text-sm);
    font-weight: 500;
  }
  .profile-pick-badge {
    font-size: 9px;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    padding: 1px 6px;
    border-radius: var(--radius-sm);
    color: var(--accent);
    border: 1px solid rgba(255, 85, 68, 0.4);
    background: rgba(255, 85, 68, 0.08);
    font-weight: 600;
  }
  .profile-pick-kv {
    display: grid;
    grid-template-columns: 80px 1fr;
    gap: 4px 8px;
    margin: 0;
    font-size: var(--text-xs);
  }
  .profile-pick-kv dt {
    color: var(--text-tertiary);
  }
  .profile-pick-kv dd {
    margin: 0;
  }
  .advanced {
    display: inline-flex;
    align-items: center;
    gap: 8px;
  }

  .crit {
    border: 0;
    padding: 0;
  }
  .crit-grid {
    display: grid;
    grid-template-columns: repeat(2, 1fr);
    gap: 8px;
    margin-top: 8px;
  }
  .crit-card {
    display: flex;
    flex-direction: column;
    gap: 4px;
    padding: 12px;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-default);
    background: var(--bg-surface);
    cursor: pointer;
  }
  .crit-card input {
    display: none;
  }
  .crit-card.active {
    border-color: var(--accent);
  }
  .crit-name {
    font-size: var(--text-sm);
    color: var(--text-primary);
  }
  .targets-row {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 12px;
  }

  .storage-toggle {
    display: inline-flex;
    border: 1px solid var(--border-default);
    border-radius: 4px;
    overflow: hidden;
    align-self: flex-start;
  }
  .storage-tab {
    background: transparent;
    border: 0;
    padding: 6px 14px;
    font-family: inherit;
    font-size: var(--text-sm);
    color: var(--text-secondary);
    cursor: pointer;
  }
  .storage-tab + .storage-tab {
    border-left: 1px solid var(--border-default);
  }
  .storage-tab.active {
    color: var(--accent);
    background: rgba(255, 85, 68, 0.08);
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
  .install-grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(280px, 1fr));
    gap: 12px;
  }
  .install {
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .install-title {
    margin: 0;
    color: var(--accent);
    font-size: var(--text-sm);
  }
  .install code {
    background: var(--bg-base);
    border: 1px solid var(--border-subtle);
    padding: 8px 12px;
    border-radius: var(--radius-sm);
    font-size: var(--text-xs);
    word-break: break-all;
  }

  .checks {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .check {
    display: grid;
    grid-template-columns: 24px 1fr auto;
    gap: 12px;
    align-items: center;
    padding: 8px 12px;
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-default);
    background: var(--bg-surface);
    font-size: var(--text-sm);
  }
  .check-state {
    text-align: center;
    font-family: var(--font-mono);
    font-weight: 600;
  }
  .check.check-pending {
    color: var(--text-tertiary);
  }
  .check.check-running .check-state {
    color: var(--accent);
  }
  .check.check-ok .check-state {
    color: var(--success);
  }
  .check.check-warn {
    border-color: var(--warning-dim);
    background: rgba(234, 179, 8, 0.04);
  }
  .check.check-warn .check-state {
    color: var(--warning);
  }
  .check.check-fail {
    border-color: var(--danger-dim);
    background: rgba(239, 68, 68, 0.04);
  }
  .check.check-fail .check-state {
    color: var(--danger);
  }
  .check-detail {
    color: var(--text-tertiary);
    font-size: var(--text-xs);
    grid-column: 2 / 4;
  }

  .wizard-footer {
    grid-column: 1 / -1;
    display: flex;
    justify-content: flex-end;
    gap: 8px;
  }
  @media (max-width: 1024px) {
    .wizard {
      grid-template-columns: 1fr;
    }
    .hints,
    .targets-row {
      grid-template-columns: 1fr;
    }
  }
</style>
