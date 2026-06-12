<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { page } from '$app/stores';
  import { goto } from '$app/navigation';
  import { onMount } from 'svelte';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import Button from '$lib/components/Button.svelte';
  import Modal from '$lib/components/Modal.svelte';
  import Section from '$lib/components/Section.svelte';
  import { apiClient } from '$lib/api';
  import { canDo } from '$lib/auth/rbac';
  import { restorePointsCopy } from '$lib/copy/restore-points';
  import { commonCopy } from '$lib/copy/common';
  import { toasts } from '$lib/stores/toasts';
  import { formatDate, formatDuration, formatBytes, truncateMid } from '$lib/format';
  import type { RestorePoint } from '$lib/domain';

  $: id = $page.params.id ?? '';
  $: rpid = $page.params.rpid ?? '';
  let rp: RestorePoint | null = null;
  let deleteOpen = false;
  let extending = false;
  let busy = false;
  // Pre-state diff: backend re-probes the cluster's current state at
  // request time and compares to the snapshot stored on the RP. The
  // payload may carry a `note` if the live probe failed (cluster
  // unreachable etc.) — we render whatever's available.
  let diff: Awaited<ReturnType<typeof apiClient.restorePoints.diff>> | null = null;
  let diffLoading = false;

  async function load() {
    rp = await apiClient.restorePoints.get(rpid);
    diffLoading = true;
    try {
      diff = await apiClient.restorePoints.diff(rpid);
    } catch {
      diff = null;
    } finally {
      diffLoading = false;
    }
  }
  onMount(load);
  $: if (rpid) load();

  async function extend() {
    if (!rp) return;
    extending = true;
    await apiClient.restorePoints.extend(rp.id, 7);
    extending = false;
    toasts.success('TTL extended by 7 days');
    await load();
  }

  function openRestoreWizard(intent: 'sandbox' | 'recover-data' | 'restore-cluster', extra = '') {
    if (!rp) return;
    const params = new URLSearchParams({ intent, targetName: rp.name });
    goto(`/clusters/${id}/restore/new?${params.toString()}${extra}`);
  }

  async function confirmDelete() {
    if (!rp) return;
    busy = true;
    await apiClient.restorePoints.delete(rp.id);
    busy = false;
    deleteOpen = false;
    toasts.success('Restore point deleted');
    goto(`/clusters/${id}/restore-points`);
  }
</script>

{#if rp}
  <section class="detail" style="padding-top: 16px;">
    <header class="head">
      <h2 class="title text-accent">{rp.displayName}</h2>
      <StatusDot
        status={rp.status === 'valid'
          ? 'online'
          : rp.status === 'creating'
            ? 'running'
            : rp.status === 'incomplete'
              ? 'warning'
              : 'offline'}
        label={rp.status}
      />
    </header>

    <Section title="Metadata">
      <BracketFrame>
        <dl class="kv">
          <dt>{restorePointsCopy.fields.name}</dt>
          <dd><TechBadge value={rp.name} /></dd>
          <dt>mode</dt>
          <dd><TechBadge value={rp.mode.toUpperCase()} /></dd>
          <dt>{restorePointsCopy.fields.createdBy}</dt>
          <dd class="text-text-secondary">{rp.createdBy}</dd>
          <dt>{restorePointsCopy.fields.createdAt}</dt>
          <dd>{formatDate(rp.createdAt, 'datetime')}</dd>
          <dt>{restorePointsCopy.fields.expiresIn}</dt>
          <dd>
            {formatDuration(Math.max(0, (new Date(rp.expiresAt).getTime() - Date.now()) / 1000))}
          </dd>
          <dt>LSN</dt>
          <dd><TechBadge value={rp.lsn} /></dd>
          <dt>{restorePointsCopy.fields.size}</dt>
          <dd>{formatBytes(rp.sizeBytes)}</dd>
          <dt>{restorePointsCopy.fields.schemaHash}</dt>
          <dd>
            <TechBadge value={truncateMid(rp.schemaHash, 32)} tooltip={rp.schemaHash} copyable />
          </dd>
          <dt>tables</dt>
          <dd>{rp.tableCount}</dd>
          {#if rp.mode === 'paranoid'}
            <dt>verification</dt>
            <dd>
              {#if rp.verificationId}
                <a href={`/clusters/${id}/verifications/${rp.verificationId}`} class="text-accent">
                  <TechBadge value={rp.verificationId} />
                </a>
              {:else}
                <span class="text-xs text-text-tertiary">pending</span>
              {/if}
            </dd>
          {/if}
          <dt>tags</dt>
          <dd>
            {#each rp.tags as t (t)}<TechBadge value={t} />{/each}
          </dd>
        </dl>
      </BracketFrame>
    </Section>

    <Section title="Pre-state diff" subtitle="cluster now vs. marker">
      <BracketFrame>
        {#if diffLoading}
          <p class="text-sm text-text-tertiary">Probing cluster…</p>
        {:else if !diff}
          <p class="text-sm text-text-tertiary">Diff unavailable.</p>
        {:else if diff.note && !diff.current}
          <p class="text-sm text-text-tertiary">{diff.note}</p>
        {:else if diff.current && diff.delta}
          <p class="text-sm text-text-secondary">
            Compares the snapshot taken at the marker (LSN <code>{rp.lsn}</code>) with the cluster's
            current pre-state. Reverting drops everything written since.
          </p>
          <dl class="diff-table">
            <dt>Size</dt>
            <dd>
              <code>{formatBytes(diff.point.sizeBytes)}</code>
              <span class="diff-arrow">→</span>
              <code>{formatBytes(diff.current.sizeBytes)}</code>
              <span
                class={`diff-delta ${diff.delta.sizeBytes > 0 ? 'pos' : diff.delta.sizeBytes < 0 ? 'neg' : ''}`}
              >
                {diff.delta.sizeBytes > 0 ? '+' : ''}{formatBytes(Math.abs(diff.delta.sizeBytes))}
              </span>
            </dd>
            <dt>Tables</dt>
            <dd>
              <code>{diff.point.tableCount}</code>
              <span class="diff-arrow">→</span>
              <code>{diff.current.tableCount}</code>
              <span
                class={`diff-delta ${diff.delta.tableCount > 0 ? 'pos' : diff.delta.tableCount < 0 ? 'neg' : ''}`}
              >
                {diff.delta.tableCount > 0 ? '+' : ''}{diff.delta.tableCount}
              </span>
            </dd>
            <dt>Schema</dt>
            <dd>
              {#if diff.delta.schemaChanged}
                <span class="schema-badge changed">~ changed</span>
                <code class="text-text-tertiary">{rp.schemaHash.slice(0, 8)}…</code>
                <span class="diff-arrow">→</span>
                <code>{(diff.current.schemaHash ?? '').slice(0, 8)}…</code>
              {:else}
                <span class="schema-badge unchanged">✓ unchanged</span>
                <code class="text-text-tertiary">{rp.schemaHash.slice(0, 8)}…</code>
              {/if}
            </dd>
            <dt>Captured</dt>
            <dd class="text-text-tertiary">
              {formatDate(diff.capturedAt, 'datetime')}
              {#if diff.currentAt}
                · probed {formatDate(diff.currentAt, 'relative')}
              {/if}
            </dd>
          </dl>
        {/if}
      </BracketFrame>
    </Section>

    <Section title="Actions">
      <BracketFrame>
        <div class="actions">
          <span title="Open the restore wizard in sandbox mode">
            <Button variant="secondary" on:click={() => openRestoreWizard('sandbox')}
              >{restorePointsCopy.actions.explore}</Button
            >
          </span>
          <span title="Open the restore wizard in recover-data mode">
            <Button variant="secondary" on:click={() => openRestoreWizard('recover-data')}
              >Recover data</Button
            >
          </span>
          {#if canDo('restore.cluster.real')}
            <span title="Restore cluster · real (approval required)">
              <Button
                variant="danger"
                on:click={() => openRestoreWizard('restore-cluster', '&clusterMode=real')}
                >{restorePointsCopy.actions.revert}</Button
              >
            </span>
          {/if}
          <Button variant="secondary" on:click={extend} loading={extending}
            >{restorePointsCopy.actions.extendTtl}</Button
          >
          {#if canDo('restore-point.delete')}
            <Button variant="danger" on:click={() => (deleteOpen = true)}
              >{commonCopy.actions.delete}</Button
            >
          {/if}
        </div>
      </BracketFrame>
    </Section>
  </section>
{/if}

<Modal
  bind:open={deleteOpen}
  variant="destructive"
  title="Delete restore point"
  verbatim={rp?.name ?? ''}
  loading={busy}
  confirmText={commonCopy.actions.delete}
  onConfirm={confirmDelete}
>
  <p>This permanently removes the restore point. Cannot be undone.</p>
</Modal>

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
    font-size: var(--text-xl);
    font-weight: 500;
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
    display: flex;
    gap: 4px;
    flex-wrap: wrap;
  }
  .diff-table {
    display: grid;
    grid-template-columns: 100px 1fr;
    gap: 6px 12px;
    margin: 12px 0 0;
    font-size: var(--text-sm);
  }
  .diff-table dt {
    color: var(--text-tertiary);
  }
  .diff-table dd {
    margin: 0;
    color: var(--text-primary);
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
  }
  .diff-table code {
    font-family: var(--font-mono);
    background: var(--bg-base);
    padding: 1px 6px;
    border-radius: 2px;
  }
  .diff-arrow {
    color: var(--text-tertiary);
  }
  .diff-delta {
    font-family: var(--font-mono);
    font-size: var(--text-xs);
    padding: 1px 8px;
    border-radius: var(--radius-sm);
    background: var(--bg-base);
    color: var(--text-tertiary);
  }
  .diff-delta.pos {
    color: var(--warning);
    background: rgba(255, 170, 0, 0.08);
  }
  .diff-delta.neg {
    color: var(--success);
    background: rgba(0, 200, 100, 0.08);
  }
  .schema-badge {
    font-size: var(--text-xs);
    padding: 1px 8px;
    border-radius: var(--radius-sm);
    font-family: var(--font-mono);
  }
  .schema-badge.changed {
    color: var(--warning);
    background: rgba(255, 170, 0, 0.08);
  }
  .schema-badge.unchanged {
    color: var(--success);
    background: rgba(0, 200, 100, 0.08);
  }
  .actions {
    display: flex;
    gap: 8px;
    flex-wrap: wrap;
  }
</style>
