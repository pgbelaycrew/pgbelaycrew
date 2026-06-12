<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { page } from '$app/stores';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import Button from '$lib/components/Button.svelte';
  import Modal from '$lib/components/Modal.svelte';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import { apiClient } from '$lib/api';
  import { canDo } from '$lib/auth/rbac';
  import { clustersCopy } from '$lib/copy/clusters';
  import { toasts } from '$lib/stores/toasts';
  import { formatDate, truncateMid } from '$lib/format';
  import type { Agent } from '$lib/domain';

  $: id = $page.params.id ?? '';
  let agents: Agent[] = [];
  let toRevoke: Agent | null = null;
  let revoking = false;
  let toConfigure: Agent | null = null;
  let configToml = '';
  let pushingConfig = false;

  async function load() {
    agents = await apiClient.agents.listForCluster(id);
  }
  // [M2] `$: if (id) load()` already runs on mount and on id changes; a
  // separate onMount(load) just double-fetched on entry.
  $: if (id) load();

  async function confirmRevoke() {
    if (!toRevoke) return;
    revoking = true;
    await apiClient.agents.revoke(toRevoke.id);
    revoking = false;
    toasts.success(`Certificate revoked for ${toRevoke.hostname}`);
    toRevoke = null;
    await load();
  }

  async function confirmPushConfig() {
    if (!toConfigure || !configToml.trim()) return;
    pushingConfig = true;
    try {
      await apiClient.agents.pushConfig(toConfigure.id, configToml);
      toasts.success(
        `agent.toml queued for ${toConfigure.hostname} — the agent validates and hot-reloads; failures appear in Agent events`,
      );
      toConfigure = null;
      configToml = '';
    } catch (e) {
      toasts.error(`Push failed: ${(e as Error).message ?? e}`);
    } finally {
      pushingConfig = false;
    }
  }
</script>

<section class="agents-page">
  <BracketFrame>
    <table class="agents">
      <thead>
        <tr>
          <th>Status</th>
          <th>Hostname</th>
          <th>Role</th>
          <th>Version</th>
          <th>Last seen</th>
          <th>Fingerprint</th>
          <th></th>
        </tr>
      </thead>
      <tbody>
        {#each agents as a (a.id)}
          <tr>
            <td>
              <StatusDot
                status={a.status === 'online'
                  ? 'online'
                  : a.status === 'offline'
                    ? 'offline'
                    : 'warning'}
                label={a.status}
              />
            </td>
            <td class="text-text-primary">{a.hostname}</td>
            <td><TechBadge value={a.role} /></td>
            <td class="text-text-secondary">{a.version}</td>
            <td class="text-text-tertiary">{formatDate(a.lastSeenAt, 'relative')}</td>
            <td><TechBadge value={truncateMid(a.fingerprint, 24)} tooltip={a.fingerprint} /></td>
            <td class="actions">
              {#if canDo('agent.revoke')}
                <Button variant="secondary" size="sm" on:click={() => (toConfigure = a)}
                  >Push config</Button
                >
                <Button variant="danger" size="sm" on:click={() => (toRevoke = a)}
                  >{clustersCopy.agents.revoke}</Button
                >
              {/if}
            </td>
          </tr>
        {/each}
      </tbody>
    </table>
  </BracketFrame>
</section>

<Modal
  open={toRevoke !== null}
  title={`${clustersCopy.agents.revoke}: ${toRevoke?.hostname ?? ''}`}
  variant="destructive"
  verbatim={toRevoke?.hostname}
  loading={revoking}
  confirmText={clustersCopy.agents.revoke}
  onConfirm={confirmRevoke}
  onCancel={() => (toRevoke = null)}
>
  <p>
    Revoking the certificate will disconnect this agent. The cluster will lose primary visibility
    until re-enrolled.
  </p>
</Modal>

<Modal
  open={toConfigure !== null}
  title={`Push agent.toml: ${toConfigure?.hostname ?? ''}`}
  loading={pushingConfig}
  confirmText="Push config"
  onConfirm={confirmPushConfig}
  onCancel={() => {
    toConfigure = null;
    configToml = '';
  }}
>
  <p class="config-hint text-text-secondary">
    Paste the full agent.toml content. The agent validates it (same checks as startup), keeps a
    rolling <code>agent.toml.bak</code>, installs it atomically and hot-reloads. A rejected file
    leaves the agent untouched — the failure shows up in Agent events.
  </p>
  <textarea
    class="config-editor"
    bind:value={configToml}
    rows="18"
    spellcheck="false"
    placeholder={'# agent.toml\n[postgres]\n# dsn = ""        # empty = auto-discover the local socket\n# data_dir = ""   # empty = use pg_settings.data_directory\n\n[walg]\n# ...'}
  ></textarea>
</Modal>

<style>
  .agents-page {
    padding-top: 16px;
  }
  table {
    width: 100%;
    border-collapse: collapse;
    font-size: var(--text-sm);
  }
  th {
    text-align: left;
    padding: 8px 12px;
    font-weight: 500;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    font-size: var(--text-xs);
    color: var(--text-secondary);
    border-bottom: 1px solid var(--border-subtle);
  }
  td {
    padding: 8px 12px;
    border-bottom: 1px solid var(--border-subtle);
    vertical-align: middle;
  }
  tbody tr:hover {
    background: var(--bg-surface-2);
  }
  .actions {
    display: flex;
    gap: 8px;
    justify-content: flex-end;
  }
  .config-hint {
    font-size: var(--text-sm);
    margin-bottom: 8px;
  }
  .config-editor {
    width: 100%;
    font-family: var(--font-mono);
    font-size: var(--text-sm);
    background: var(--bg-surface);
    color: var(--text-primary);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-default);
    padding: 8px 12px;
    resize: vertical;
  }
</style>
