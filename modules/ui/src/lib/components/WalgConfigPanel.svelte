<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<!--
  WalgConfigPanel — exposes who owns /etc/pgbelaycrew/walg.json for a
  cluster and lets the operator preview / re-push the rendered file.

  Two modes:
   - console: dispatcher renders the whole file (storage creds + policy
     knobs) on every policy.apply; agent overwrites verbatim. Preview
     pane + "Push now" button live here.
   - operator: legacy mode. File is host-managed; the console only merges
     policy-level WALG_* keys. Preview / push are hidden.

  Flipping the toggle PATCHes the cluster; the new mode kicks in on the
  next policy.apply. We don't auto-dispatch on toggle to keep the
  side-effects explicit — operators flipping by mistake should see the
  effect only when they hit "Push now".
-->
<script lang="ts">
  import { apiClient } from '$lib/api';
  import { toasts } from '$lib/stores/toasts';
  import { ApiError } from '$lib/api/http';
  import Button from './Button.svelte';
  import Section from './Section.svelte';
  import BracketFrame from './BracketFrame.svelte';
  import type { Cluster } from '$lib/domain';

  export let cluster: Cluster;
  export let canEdit = true;

  type Mode = 'console' | 'operator';
  $: mode = (cluster.walgManagedBy ?? 'console') as Mode;

  let preview: Record<string, string> | null = null;
  let previewError = '';
  let previewLoading = false;
  let switching = false;
  let dispatching = false;

  async function loadPreview() {
    if (mode !== 'console') {
      preview = null;
      previewError = '';
      return;
    }
    previewLoading = true;
    previewError = '';
    try {
      preview = await apiClient.policies.walgPreview(cluster.id);
    } catch (e) {
      preview = null;
      // 422 from the renderer means a missing piece — surface the
      // server's message verbatim so the operator can fix it.
      previewError = e instanceof ApiError ? e.message : (e as Error).message;
    } finally {
      previewLoading = false;
    }
  }

  // Reload preview whenever the cluster's mode flips back into console.
  $: if (mode === 'console' && cluster.id) {
    loadPreview();
  }

  async function setMode(next: Mode) {
    if (next === mode || switching) return;
    switching = true;
    try {
      const updated = await apiClient.clusters.update(cluster.id, {
        walgManagedBy: next,
      });
      if (updated) cluster = updated;
      toasts.success(
        next === 'console'
          ? 'walg.json is now console-managed — push to apply on the agent.'
          : 'walg.json reverted to operator-managed.',
      );
    } catch (e) {
      toasts.error(e instanceof ApiError ? e.message : (e as Error).message);
    } finally {
      switching = false;
    }
  }

  async function pushNow() {
    if (dispatching) return;
    dispatching = true;
    try {
      await apiClient.policies.dispatch(cluster.id);
      toasts.success('policy.apply dispatched — agent should overwrite walg.json within seconds.');
      // Refresh the preview so the displayed content reflects whatever
      // the dispatcher just sent.
      await loadPreview();
    } catch (e) {
      toasts.error(e instanceof ApiError ? e.message : (e as Error).message);
    } finally {
      dispatching = false;
    }
  }

  // Render the redacted JSON sorted by key so the visual order is stable
  // across reloads (the renderer already sorts keys, but the API returns
  // a plain JSON object whose key order is JS-implementation-defined).
  $: previewEntries = preview ? Object.entries(preview).sort(([a], [b]) => a.localeCompare(b)) : [];
</script>

<Section title="walg.json management" subtitle="who owns /etc/pgbelaycrew/walg.json on the agent">
  <BracketFrame>
    <div class="mode-row">
      <fieldset class="mode-fieldset" disabled={!canEdit || switching}>
        <legend class="mode-legend">Source of truth</legend>
        <label class="mode-option" class:active={mode === 'console'}>
          <input
            type="radio"
            name="walgmode"
            value="console"
            checked={mode === 'console'}
            on:change={() => setMode('console')}
          />
          <span class="mode-label">
            <span class="mode-title">Console</span>
            <span class="mode-desc">
              Dispatcher renders the whole file from storage credentials, policy, and encryption
              key. Agent overwrites on every policy.apply.
            </span>
          </span>
        </label>
        <label class="mode-option" class:active={mode === 'operator'}>
          <input
            type="radio"
            name="walgmode"
            value="operator"
            checked={mode === 'operator'}
            on:change={() => setMode('operator')}
          />
          <span class="mode-label">
            <span class="mode-title">Operator</span>
            <span class="mode-desc">
              File lives on the host and is managed out of band (ansible, manual). The console only
              merges policy-level <code>WALG_*</code> keys.
            </span>
          </span>
        </label>
      </fieldset>
      {#if mode === 'console'}
        <div class="actions">
          <Button on:click={pushNow} disabled={!canEdit || dispatching}>
            {dispatching ? 'Pushing…' : 'Push now'}
          </Button>
        </div>
      {/if}
    </div>

    {#if mode === 'console'}
      <div class="preview">
        <header class="preview-head">
          <span class="preview-title">Effective walg.json (redacted)</span>
          <span class="preview-meta">
            Secrets are shown as <code>sha256:…</code> digests — matches what the agent reports back in
            its config snapshot.
          </span>
        </header>
        {#if previewLoading}
          <p class="preview-state">Loading…</p>
        {:else if previewError}
          <p class="preview-state preview-error">
            Cannot render preview: {previewError}
          </p>
        {:else if previewEntries.length === 0}
          <p class="preview-state">No keys to render yet.</p>
        {:else}
          <dl class="preview-grid">
            {#each previewEntries as [k, v] (k)}
              <dt><code>{k}</code></dt>
              <dd><code>{v}</code></dd>
            {/each}
          </dl>
        {/if}
      </div>
    {/if}
  </BracketFrame>
</Section>

<style>
  .mode-row {
    display: flex;
    align-items: flex-start;
    gap: var(--space-6);
    flex-wrap: wrap;
  }
  .mode-fieldset {
    border: none;
    padding: 0;
    margin: 0;
    display: flex;
    gap: var(--space-3);
    flex: 1 1 auto;
    min-width: 280px;
  }
  .mode-legend {
    font-size: 11px;
    color: var(--text-tertiary);
    margin-bottom: 6px;
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .mode-option {
    display: flex;
    align-items: flex-start;
    gap: 10px;
    padding: 12px 14px;
    border: 1px solid var(--border-subtle, rgba(255, 255, 255, 0.08));
    border-radius: 6px;
    cursor: pointer;
    flex: 1 1 0;
    min-width: 220px;
    background: var(--bg-elevated, rgba(255, 255, 255, 0.02));
    transition:
      border-color 0.15s,
      background 0.15s;
  }
  .mode-option.active {
    border-color: var(--accent, #6aa9ff);
    background: var(--bg-active, rgba(106, 169, 255, 0.08));
  }
  .mode-option input {
    margin-top: 3px;
    flex-shrink: 0;
  }
  .mode-label {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .mode-title {
    font-size: 13px;
    font-weight: 600;
    color: var(--text-primary);
  }
  .mode-desc {
    font-size: 12px;
    color: var(--text-secondary);
    line-height: 1.45;
  }
  .actions {
    align-self: center;
    flex-shrink: 0;
  }
  .preview {
    margin-top: var(--space-4);
    border-top: 1px solid var(--border-subtle, rgba(255, 255, 255, 0.08));
    padding-top: var(--space-4);
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .preview-head {
    display: flex;
    flex-direction: column;
    gap: 2px;
  }
  .preview-title {
    font-size: 12px;
    font-weight: 600;
    color: var(--text-primary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .preview-meta {
    font-size: 11px;
    color: var(--text-tertiary);
  }
  .preview-state {
    font-size: 12px;
    color: var(--text-secondary);
    margin: 0;
  }
  .preview-error {
    color: var(--severity-warning, #d6b04a);
  }
  .preview-grid {
    display: grid;
    grid-template-columns: minmax(180px, max-content) 1fr;
    gap: 4px 16px;
    margin: 0;
    font-size: 12px;
  }
  .preview-grid dt {
    color: var(--text-secondary);
    font-weight: 500;
  }
  .preview-grid dt code,
  .preview-grid dd code {
    font-family: var(--font-mono, ui-monospace, SFMono-Regular, Menlo, monospace);
    font-size: 11px;
    word-break: break-all;
  }
  .preview-grid dd {
    margin: 0;
    color: var(--text-primary);
  }
</style>
