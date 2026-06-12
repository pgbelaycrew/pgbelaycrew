<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<!--
  Settings → Security → Master key.

  - Lists every master_keys row (active / retired / compromised / purged)
    with creation metadata. Never shows key bytes.
  - Operator-driven actions: Rotate (graceful), Revoke (forced; flags
    old version compromised). Both open a two-of-N approval. After
    approval a follow-up Execute button collects the new password and
    runs the re-encryption job.
  - Live progress bar reads master_key_rotations (polled every 2s while
    a rotation is `running`).
  - One-shot Backfill button rewrites legacy unversioned ciphertexts
    to the versioned envelope under the active key.
-->
<script lang="ts">
  import { onMount, onDestroy } from 'svelte';
  import PageHeader from '$lib/components/PageHeader.svelte';
  import Section from '$lib/components/Section.svelte';
  import Button from '$lib/components/Button.svelte';
  import Input from '$lib/components/Input.svelte';
  import Modal from '$lib/components/Modal.svelte';
  import ProgressBar from '$lib/components/ProgressBar.svelte';
  import { sealStore, seal, type SealVersion } from '$lib/stores/seal';
  import { apiClient } from '$lib/api';
  import type { CARotation } from '$lib/api/http-client';
  import { session } from '$lib/auth/session';

  // ui-routes-b S-1: the Security page manages master-key rotation / forensic
  // revoke and CA rollover — admin-only. Guard the whole page client-side so
  // non-admins see an access-denied panel rather than the live controls. (The
  // backend already enforces system:manage on these endpoints; this stops the
  // UI from rendering buttons that would only 403.)
  $: isAdmin = $session?.role === 'admin';

  type Rotation = Awaited<ReturnType<typeof apiClient.seal.getRotation>>;
  type CARow = Awaited<ReturnType<typeof apiClient.pkiCA.list>>[number];

  let versions: SealVersion[] = [];
  let rotations: Rotation[] = [];
  let cas: CARow[] = [];
  let caRotations: CARotation[] = [];
  let loading = false;
  let error = '';

  // CA begin-dialog state
  let caBeginOpen = false;
  let caBeginKind: 'rollover' | 'revoke' = 'rollover';
  let caBeginReason = '';
  let caBeginBusy = false;

  // CA execute-dialog state
  let caExecOpen = false;
  let caExecTarget: CARotation | null = null;
  let caExecTrustHours = 24 * 14;
  let caExecBusy = false;
  let caExecError = '';

  // CA cancel-dialog state
  let caCancelOpen = false;
  let caCancelTarget: CARotation | null = null;
  let caCancelReason = '';
  let caCancelBusy = false;

  // begin-dialog state
  let beginOpen = false;
  let beginKind: 'rotate' | 'revoke' = 'rotate';
  let beginReason = '';
  let beginBusy = false;

  // execute-dialog state
  let execOpen = false;
  let execTarget: Rotation | null = null;
  let execPassword = '';
  let execPasswordConfirm = '';
  let execBusy = false;
  let execError = '';

  let pollHandle: ReturnType<typeof setInterval> | null = null;

  $: versions = $sealStore.status.versions;
  $: anyInFlight =
    rotations.some((r) => ['pending', 'approved', 'running'].includes(r.state)) ||
    caRotations.some((r) =>
      ['pending', 'approved', 'minted', 'propagating', 'flipped', 'reissuing'].includes(r.state),
    );

  async function loadRotations() {
    try {
      rotations = (await apiClient.seal.listRotations()) as Rotation[];
    } catch (e) {
      error = (e as Error).message;
    }
  }

  async function loadCAs() {
    try {
      [cas, caRotations] = await Promise.all([
        apiClient.pkiCA.list(),
        apiClient.pkiCA.listRotations(),
      ]);
    } catch (e) {
      error = (e as Error).message;
    }
  }

  function openCABegin(kind: 'rollover' | 'revoke') {
    caBeginKind = kind;
    caBeginReason = '';
    caBeginOpen = true;
  }

  async function submitCABegin() {
    if (!caBeginReason.trim()) return;
    caBeginBusy = true;
    try {
      if (caBeginKind === 'rollover') {
        await apiClient.pkiCA.beginRollover(caBeginReason);
      } else {
        await apiClient.pkiCA.beginRevoke(caBeginReason);
      }
      caBeginOpen = false;
      await loadCAs();
    } catch (e) {
      error = (e as Error).message;
    } finally {
      caBeginBusy = false;
    }
  }

  function openCAExecute(rot: CARotation) {
    caExecTarget = rot;
    caExecError = '';
    caExecTrustHours = rot.kind === 'revoke' ? 1 : 24 * 14;
    caExecOpen = true;
  }

  async function submitCAExecute() {
    caExecError = '';
    if (!caExecTarget) return;
    caExecBusy = true;
    try {
      const seconds = Math.max(0, Math.round(caExecTrustHours * 3600));
      await apiClient.pkiCA.executeRotation(caExecTarget.id, seconds);
      caExecOpen = false;
      await loadCAs();
    } catch (e) {
      caExecError = (e as Error).message;
    } finally {
      caExecBusy = false;
    }
  }

  function openCACancel(rot: CARotation) {
    caCancelTarget = rot;
    caCancelReason = '';
    caCancelOpen = true;
  }

  async function submitCACancel() {
    if (!caCancelTarget) return;
    caCancelBusy = true;
    try {
      await apiClient.pkiCA.cancelRotation(
        caCancelTarget.id,
        caCancelReason || 'operator cancelled',
      );
      caCancelOpen = false;
      await loadCAs();
    } catch (e) {
      error = (e as Error).message;
    } finally {
      caCancelBusy = false;
    }
  }

  function startPoll() {
    stopPoll();
    pollHandle = setInterval(() => {
      void loadRotations();
      void loadCAs();
    }, 2_000);
  }
  function stopPoll() {
    if (pollHandle) clearInterval(pollHandle);
    pollHandle = null;
  }

  $: if (anyInFlight && !pollHandle) startPoll();
  $: if (!anyInFlight && pollHandle) stopPoll();

  async function refreshAll() {
    loading = true;
    error = '';
    try {
      await seal.refresh();
      await Promise.all([loadRotations(), loadCAs()]);
    } catch (e) {
      error = (e as Error).message;
    } finally {
      loading = false;
    }
  }

  function openBegin(kind: 'rotate' | 'revoke') {
    beginKind = kind;
    beginReason = '';
    beginOpen = true;
  }

  async function submitBegin() {
    if (!beginReason.trim()) return;
    beginBusy = true;
    try {
      if (beginKind === 'rotate') {
        await apiClient.seal.beginRotate(beginReason);
      } else {
        await apiClient.seal.beginRevoke(beginReason);
      }
      beginOpen = false;
      await loadRotations();
    } catch (e) {
      error = (e as Error).message;
    } finally {
      beginBusy = false;
    }
  }

  function openExecute(rot: Rotation) {
    execTarget = rot;
    execPassword = '';
    execPasswordConfirm = '';
    execError = '';
    execOpen = true;
  }

  // M8: the master password is the most sensitive secret in the app. Wipe
  // both fields whenever the modal closes without a successful execute
  // (Cancel / Escape / backdrop) so it never lingers in reactive state.
  function clearExecSecrets() {
    execPassword = '';
    execPasswordConfirm = '';
  }

  async function submitExecute() {
    execError = '';
    if (!execTarget) return;
    if (!execPassword) {
      execError = 'Password is required.';
      return;
    }
    if (execPassword !== execPasswordConfirm) {
      execError = 'Passwords do not match.';
      return;
    }
    execBusy = true;
    try {
      await apiClient.seal.executeRotation(execTarget.id, execPassword);
      execOpen = false;
      execPassword = '';
      execPasswordConfirm = '';
      await refreshAll();
    } catch (e) {
      // M8: clear the secrets on the error path too — not only on success.
      clearExecSecrets();
      execError = (e as Error).message;
    } finally {
      execBusy = false;
    }
  }

  onMount(() => {
    void refreshAll();
  });
  onDestroy(stopPoll);
</script>

<PageHeader title="Security" subtitle="Master key envelope, rotation, and forensic revoke." />

{#if !isAdmin}
  <Section title="Master keys" subtitle="Administrator access required.">
    <p class="error">
      You do not have permission to manage the master-key envelope or internal CA. These operations
      require the administrator role.
    </p>
  </Section>
{:else}
  <Section title="Master keys" subtitle="One row per generation; only one is active at a time.">
    <div slot="actions" class="actions">
      <Button variant="secondary" on:click={refreshAll} disabled={loading}>Refresh</Button>
      <Button variant="primary" on:click={() => openBegin('rotate')}>Rotate…</Button>
      <Button variant="danger" on:click={() => openBegin('revoke')}>Revoke…</Button>
    </div>

    {#if error}<p class="error">{error}</p>{/if}

    <table class="table">
      <thead>
        <tr>
          <th>Version</th>
          <th>Status</th>
          <th>Created</th>
          <th>By</th>
          <th>Reason</th>
        </tr>
      </thead>
      <tbody>
        {#each versions as v}
          <tr class:purged={v.status === 'purged'}>
            <td><code>v{v.version}</code></td>
            <td><span class="pill pill-{v.status}">{v.status}</span></td>
            <td>{new Date(v.createdAt).toLocaleString()}</td>
            <td>{v.createdBy ?? '—'}</td>
            <td class="reason">{v.reason ?? ''}</td>
          </tr>
        {/each}
        {#if versions.length === 0}
          <tr>
            <td colspan="5" class="empty">No versions yet — initialise via the unseal modal.</td>
          </tr>
        {/if}
      </tbody>
    </table>
  </Section>

  <Section title="Rotations" subtitle="Pending approvals + recent re-encryption jobs.">
    {#if rotations.length === 0}
      <p class="empty-block">No rotations recorded yet.</p>
    {:else}
      <ul class="rotation-list">
        {#each rotations as rot}
          <li class="rot">
            <div class="rot-head">
              <span class="rot-kind kind-{rot.kind}">{rot.kind}</span>
              <code>v{rot.fromVersion}{rot.toVersion ? ` → v${rot.toVersion}` : ''}</code>
              <span class="state state-{rot.state}">{rot.state}</span>
              <span class="rot-meta">started {new Date(rot.startedAt).toLocaleString()}</span>
            </div>
            {#if rot.reason}<p class="rot-reason">{rot.reason}</p>{/if}
            {#if rot.state === 'running' && rot.totalBlobs > 0}
              <ProgressBar
                value={(rot.doneBlobs / rot.totalBlobs) * 100}
                ariaLabel={`${rot.doneBlobs} / ${rot.totalBlobs} blobs re-encrypted`}
                showLabel
              />
              <p class="hint">{rot.doneBlobs} / {rot.totalBlobs} blobs re-encrypted</p>
            {/if}
            {#if rot.state === 'failed' && rot.lastError}
              <p class="rot-err">Failed: {rot.lastError}</p>
            {/if}
            {#if rot.state === 'approved'}
              <div class="rot-actions">
                <Button variant="primary" on:click={() => openExecute(rot)}>Execute…</Button>
                <span class="hint">
                  Approved. Provide the new master password to start re-encryption.
                </span>
              </div>
            {/if}
            {#if rot.state === 'pending'}
              <p class="hint">
                Awaiting approval from another admin — go to <a href="/approvals">Approvals</a>.
              </p>
            {/if}
          </li>
        {/each}
      </ul>
    {/if}
  </Section>

  <Modal
    bind:open={beginOpen}
    title={beginKind === 'rotate' ? 'Rotate master key' : 'Revoke master key (force)'}
    variant={beginKind === 'revoke' ? 'destructive' : 'neutral'}
    verbatim={beginKind === 'revoke' ? 'REVOKE' : undefined}
    confirmText={beginKind === 'rotate' ? 'Begin rotation' : 'Begin revoke'}
    loading={beginBusy}
    disabled={!beginReason.trim()}
    onConfirm={submitBegin}
  >
    <p>
      {#if beginKind === 'rotate'}
        Generates a new master key, demotes the previous one to <code>retired</code>, and
        re-encrypts every wrapped blob in the database. Old version stays decryptable until
        re-encryption finishes.
      {:else}
        Treats the previous master key as compromised. The same re-encryption walk runs, then the
        old version is forensically purged (<code>wrapped_key</code> overwritten with empty bytes,
        status flipped to <code>purged</code>).
      {/if}
    </p>
    <p class="hint">
      Another admin must approve before the rotation can be executed. The new password is collected
      at execute-time, not now — it never lives in the approval row.
    </p>
    <Input
      label="Reason"
      monospace={false}
      placeholder="e.g. quarterly rotation / suspected leak…"
      bind:value={beginReason}
      required
    />
  </Modal>

  <Section title="Internal CA" subtitle="Issuing root for the agent fleet's mTLS plane.">
    <div slot="actions" class="actions">
      <Button variant="primary" on:click={() => openCABegin('rollover')}>Rotate CA…</Button>
      <Button variant="danger" on:click={() => openCABegin('revoke')}>Revoke CA…</Button>
    </div>

    <table class="table">
      <thead>
        <tr>
          <th>Status</th>
          <th>Subject</th>
          <th>Fingerprint (SPKI)</th>
          <th>Not After</th>
          <th>Created</th>
        </tr>
      </thead>
      <tbody>
        {#each cas as ca}
          <tr class:purged={ca.status === 'purged' || ca.status === 'retired'}>
            <td><span class="pill pill-{ca.status}">{ca.status}</span></td>
            <td>{ca.subjectCn ?? '—'}</td>
            <td><code class="fp">{(ca.fingerprint ?? '').slice(0, 16)}…</code></td>
            <td>{ca.notAfter ? new Date(ca.notAfter).toLocaleDateString() : '—'}</td>
            <td>{new Date(ca.createdAt).toLocaleString()}</td>
          </tr>
        {/each}
        {#if cas.length === 0}
          <tr>
            <td colspan="5" class="empty"> No CA loaded yet — system is sealed. </td>
          </tr>
        {/if}
      </tbody>
    </table>
  </Section>

  <Section title="CA rotations" subtitle="Rollover / revoke jobs and propagation progress.">
    {#if caRotations.length === 0}
      <p class="empty-block">No CA rotations recorded yet.</p>
    {:else}
      <ul class="rotation-list">
        {#each caRotations as rot}
          <li class="rot">
            <div class="rot-head">
              <span class="rot-kind kind-{rot.kind}">{rot.kind}</span>
              <span class="state state-{rot.state}">{rot.state}</span>
              <span class="rot-meta">
                started {new Date(rot.startedAt).toLocaleString()}
              </span>
            </div>
            {#if rot.reason}<p class="rot-reason">{rot.reason}</p>{/if}
            {#if rot.totalAgents > 0 && (rot.state === 'propagating' || rot.state === 'minted')}
              <ProgressBar
                value={(rot.propagatedAgents / rot.totalAgents) * 100}
                ariaLabel={`${rot.propagatedAgents} / ${rot.totalAgents} agents trust the new CA`}
                showLabel
              />
              <p class="hint">
                Trust propagation: {rot.propagatedAgents} / {rot.totalAgents}
                agents acknowledged the new CA.
              </p>
            {/if}
            {#if rot.totalAgents > 0 && (rot.state === 'flipped' || rot.state === 'reissuing')}
              <ProgressBar
                value={(rot.reissuedAgents / rot.totalAgents) * 100}
                ariaLabel={`${rot.reissuedAgents} / ${rot.totalAgents} agent leaves re-issued`}
                showLabel
              />
              <p class="hint">
                Leaf re-issuance: {rot.reissuedAgents} / {rot.totalAgents} agents already rolled. Trust
                window
                {#if rot.trustWindowUntil}
                  ends {new Date(rot.trustWindowUntil).toLocaleString()}.
                {/if}
              </p>
            {/if}
            {#if rot.state === 'failed' && rot.lastError}
              <p class="rot-err">Failed: {rot.lastError}</p>
            {/if}
            {#if rot.state === 'approved'}
              <div class="rot-actions">
                <Button variant="primary" on:click={() => openCAExecute(rot)}>Execute…</Button>
                <Button variant="secondary" on:click={() => openCACancel(rot)}>Cancel</Button>
                <span class="hint">
                  Approved. Execute to mint the new CA and start trust propagation.
                </span>
              </div>
            {/if}
            {#if ['minted', 'propagating', 'flipped', 'reissuing'].includes(rot.state)}
              <div class="rot-actions">
                <Button variant="secondary" on:click={() => openCACancel(rot)}>Cancel</Button>
                <span class="hint">
                  {#if rot.state === 'flipped' || rot.state === 'reissuing'}
                    Cancellation past flip leaves agents on the new CA; pending leaf rotations stop
                    being forced.
                  {:else}
                    Cancellation rolls back the new CA to <code>retired</code>.
                  {/if}
                </span>
              </div>
            {/if}
            {#if rot.state === 'pending'}
              <p class="hint">
                Awaiting approval from another admin — go to
                <a href="/approvals">Approvals</a>.
              </p>
            {/if}
          </li>
        {/each}
      </ul>
    {/if}
  </Section>

  <Modal
    bind:open={caBeginOpen}
    title={caBeginKind === 'rollover' ? 'Rotate internal CA' : 'Revoke internal CA (force)'}
    variant={caBeginKind === 'revoke' ? 'destructive' : 'neutral'}
    verbatim={caBeginKind === 'revoke' ? 'REVOKE-CA' : undefined}
    confirmText={caBeginKind === 'rollover' ? 'Begin rollover' : 'Begin revoke'}
    loading={caBeginBusy}
    disabled={!caBeginReason.trim()}
    onConfirm={submitCABegin}
  >
    <p>
      {#if caBeginKind === 'rollover'}
        Mints a new CA in <code>pending</code>, broadcasts the new cert to every agent, and once the
        trust update propagates, flips active to the new CA. Old CA stays trusted as
        <code>retiring</code> until the trust window elapses so existing agent leaves keep working.
      {:else}
        Treats the existing CA as compromised. Trust is yanked as fast as the fleet allows, the old
        private key is forensically purged, and any agent that doesn't reissue under the new CA
        inside the (short) trust window must re-enroll from scratch.
      {/if}
    </p>
    <p class="hint">
      Another admin must approve before the rotation can be executed. The actual new-CA mint happens
      at execute-time, not now.
    </p>
    <Input
      label="Reason"
      monospace={false}
      placeholder="e.g. annual rotation / suspected leak…"
      bind:value={caBeginReason}
      required
    />
  </Modal>

  <Modal
    bind:open={caExecOpen}
    title={`Execute CA ${caExecTarget?.kind ?? ''}`}
    variant={caExecTarget?.kind === 'revoke' ? 'destructive' : 'neutral'}
    confirmText="Mint and propagate"
    loading={caExecBusy}
    onConfirm={submitCAExecute}
  >
    <p>
      The new CA is generated and pushed to every agent. Trust propagation is best-effort — once it
      finishes (or the deadline passes), the rotation flips to the new CA and agent leaves are
      re-issued during the trust window.
    </p>
    <Input
      type="number"
      label="Trust window (hours)"
      monospace={false}
      bind:value={caExecTrustHours}
    />
    <p class="hint">
      Default: 14 days for rollover / 1 hour for revoke. After the window closes, agents whose leaf
      is still under the old CA are flagged for re-enrollment.
    </p>
    {#if caExecError}<p class="error">{caExecError}</p>{/if}
  </Modal>

  <Modal
    bind:open={caCancelOpen}
    title={`Cancel CA ${caCancelTarget?.kind ?? ''}`}
    variant="neutral"
    confirmText="Cancel rotation"
    loading={caCancelBusy}
    onConfirm={submitCACancel}
  >
    <p>
      Cancellation is best-effort. Before the flip, the new CA is rolled back to <code>retired</code
      >. After the flip, the active pointer stays on the new CA and only forced leaf re-issuances
      stop.
    </p>
    <Input
      label="Reason (optional)"
      monospace={false}
      placeholder="e.g. wrong CN, redo with corrected metadata…"
      bind:value={caCancelReason}
    />
  </Modal>

  <Modal
    bind:open={execOpen}
    title={`Execute ${execTarget?.kind ?? ''} of v${execTarget?.fromVersion ?? '?'}`}
    variant={execTarget?.kind === 'revoke' ? 'destructive' : 'neutral'}
    confirmText="Execute now"
    loading={execBusy}
    onConfirm={submitExecute}
    onCancel={clearExecSecrets}
  >
    <p>
      Provide the new master password. The system derives the wrapping KEK and runs re-encryption
      synchronously. Save this password in your password manager — it cannot be recovered.
    </p>
    <Input
      type="password"
      label="New master password"
      monospace={false}
      autocomplete="new-password"
      bind:value={execPassword}
      required
    />
    <Input
      type="password"
      label="Confirm password"
      monospace={false}
      autocomplete="new-password"
      bind:value={execPasswordConfirm}
      required
    />
    {#if execError}<p class="error">{execError}</p>{/if}
  </Modal>
{/if}

<style>
  .actions {
    display: flex;
    gap: 8px;
    flex-wrap: wrap;
  }
  .table {
    width: 100%;
    border-collapse: collapse;
    font-size: var(--text-sm);
  }
  .table th,
  .table td {
    text-align: left;
    padding: 8px 12px;
    border-bottom: 1px solid var(--border-default);
  }
  .table th {
    font-weight: 500;
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.04em;
    font-size: var(--text-xs);
  }
  .table .reason {
    color: var(--text-secondary);
  }
  .table .empty {
    color: var(--text-tertiary);
    text-align: center;
    padding: 24px;
  }
  tr.purged {
    opacity: 0.6;
  }
  .pill {
    display: inline-block;
    padding: 2px 8px;
    border-radius: var(--radius-sm);
    font-size: var(--text-xs);
    text-transform: uppercase;
    letter-spacing: 0.04em;
    border: 1px solid transparent;
  }
  .pill-active {
    color: var(--success);
    border-color: var(--success);
  }
  .pill-retired {
    color: var(--text-tertiary);
    border-color: var(--border-default);
  }
  .pill-compromised {
    color: var(--danger);
    border-color: var(--danger);
  }
  .pill-purged {
    color: var(--text-tertiary);
    border-color: var(--border-default);
    background: var(--bg-surface);
  }
  .pill-pending {
    color: var(--accent);
    border-color: var(--accent);
  }
  .pill-retiring {
    color: var(--text-secondary);
    border-color: var(--border-default);
  }
  .fp {
    font-size: var(--text-xs);
    color: var(--text-secondary);
  }
  .empty-block {
    color: var(--text-tertiary);
    font-size: var(--text-sm);
  }
  .rotation-list {
    list-style: none;
    padding: 0;
    margin: 0;
    display: flex;
    flex-direction: column;
    gap: 12px;
  }
  .rot {
    border: 1px solid var(--border-default);
    border-radius: var(--radius-sm);
    padding: 12px 16px;
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .rot-head {
    display: flex;
    gap: 12px;
    align-items: center;
    flex-wrap: wrap;
  }
  .rot-kind {
    font-size: var(--text-xs);
    text-transform: uppercase;
    letter-spacing: 0.04em;
    padding: 2px 8px;
    border-radius: var(--radius-sm);
  }
  .kind-rotate {
    color: var(--accent);
    border: 1px solid var(--accent);
  }
  .kind-revoke {
    color: var(--danger);
    border: 1px solid var(--danger);
  }
  .state {
    font-size: var(--text-xs);
    color: var(--text-tertiary);
  }
  .state-running {
    color: var(--accent);
  }
  .state-completed {
    color: var(--success);
  }
  .state-failed {
    color: var(--danger);
  }
  .rot-meta {
    color: var(--text-tertiary);
    font-size: var(--text-xs);
    margin-left: auto;
  }
  .rot-reason {
    margin: 0;
    color: var(--text-secondary);
    font-size: var(--text-sm);
  }
  .rot-err {
    color: var(--danger);
    font-size: var(--text-sm);
  }
  .rot-actions {
    display: flex;
    align-items: center;
    gap: 12px;
  }
  .hint {
    color: var(--text-tertiary);
    font-size: var(--text-xs);
  }
  .error {
    color: var(--danger);
    font-size: var(--text-sm);
  }
</style>
