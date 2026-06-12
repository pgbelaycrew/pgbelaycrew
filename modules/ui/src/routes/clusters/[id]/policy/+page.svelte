<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { page } from '$app/stores';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import Section from '$lib/components/Section.svelte';
  import Input from '$lib/components/Input.svelte';
  import Button from '$lib/components/Button.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import Modal from '$lib/components/Modal.svelte';
  import { apiClient } from '$lib/api';
  import { canDo } from '$lib/auth/rbac';
  import { backupsCopy } from '$lib/copy/backups';
  import { commonCopy } from '$lib/copy/common';
  import { toasts } from '$lib/stores/toasts';
  import { formatDate } from '$lib/format';
  import type { Policy } from '$lib/domain';

  $: id = $page.params.id ?? '';
  let history: Policy[] = [];
  let current: Policy | null = null;
  let draft: Policy | null = null;
  let cronError = '';
  let saving = false;
  let rollbackOpen = false;
  let rollbackTarget: Policy | null = null;
  let viewDiff: { a: Policy; b: Policy } | null = null;

  async function load() {
    history = await apiClient.policies.history(id);
    current = history[0] ?? null;
    draft = current ? { ...current } : null;
  }
  // [M2] `$: if (id) load()` covers mount and id changes; the separate
  // onMount(load) just double-fetched on entry.
  $: if (id) load();

  function isValidCron(s: string): boolean {
    if (!s) return true;
    return /^([0-9*/,-]+\s+){4}[0-9*/,-]+$/.test(s.trim());
  }

  function previewCron(s: string): string {
    if (!s) return 'No schedule';
    const parts = s.split(' ');
    if (parts.length !== 5) return s;
    const [m, h, dom, mon, dow] = parts;
    if (m === '0' && h === '2' && dom === '*' && mon === '*' && dow === '*')
      return 'Every day at 02:00 UTC';
    if (m === '0' && h === '3' && dom === '*' && mon === '*' && dow === '0')
      return 'Every Sunday at 03:00 UTC';
    return `Cron: ${s}`;
  }

  async function save() {
    if (!draft) return;
    if (!isValidCron(draft.fullSchedule)) {
      cronError = 'Invalid full schedule cron';
      return;
    }
    if (draft.deltaSchedule && !isValidCron(draft.deltaSchedule)) {
      cronError = 'Invalid delta schedule cron';
      return;
    }
    cronError = '';
    saving = true;
    await apiClient.policies.update(id, draft);
    saving = false;
    toasts.success('Policy updated');
    await load();
  }

  function startDiff(p: Policy) {
    if (!current) return;
    viewDiff = { a: current, b: p };
  }

  async function confirmRollback() {
    if (!rollbackTarget) return;
    saving = true;
    await apiClient.policies.update(id, {
      fullSchedule: rollbackTarget.fullSchedule,
      deltaSchedule: rollbackTarget.deltaSchedule,
      retentionDays: rollbackTarget.retentionDays,
      retentionMinFulls: rollbackTarget.retentionMinFulls,
      compression: rollbackTarget.compression,
      encryption: rollbackTarget.encryption,
    });
    saving = false;
    rollbackOpen = false;
    rollbackTarget = null;
    toasts.success('Rolled back to previous version');
    await load();
  }

  function diffField<K extends keyof Policy>(a: Policy, b: Policy, k: K): boolean {
    return a[k] !== b[k];
  }

  function onDeltaInput(e: Event) {
    if (!draft) return;
    const t = e.currentTarget as HTMLInputElement | null;
    if (!t) return;
    draft.deltaSchedule = t.value ? t.value : null;
  }

  const diffKeys: Array<keyof Policy> = [
    'fullSchedule',
    'deltaSchedule',
    'retentionDays',
    'retentionMinFulls',
    'compression',
    'encryption',
  ];
</script>

{#if draft}
  <section class="policy" style="padding-top: 16px;">
    <Section title={backupsCopy.policy.title}>
      <BracketFrame>
        <div class="grid">
          <div class="field">
            <Input
              label={backupsCopy.policy.fullSchedule}
              bind:value={draft.fullSchedule}
              error={cronError && !isValidCron(draft.fullSchedule) ? cronError : ''}
            />
            <p class="text-xs text-text-tertiary">{previewCron(draft.fullSchedule)}</p>
          </div>
          <div class="field">
            <Input
              label={backupsCopy.policy.deltaSchedule}
              value={draft.deltaSchedule ?? ''}
              on:input={onDeltaInput}
            />
            <p class="text-xs text-text-tertiary">
              {previewCron(draft.deltaSchedule ?? '')}
            </p>
          </div>
          <Input
            label={backupsCopy.policy.retentionDays}
            type="number"
            bind:value={draft.retentionDays}
          />
          <Input
            label={backupsCopy.policy.retentionMinFulls}
            type="number"
            bind:value={draft.retentionMinFulls}
          />
          <label class="row">
            <span class="text-xs text-text-secondary">{backupsCopy.policy.compression}</span>
            <select bind:value={draft.compression}>
              <option value="zstd">zstd</option>
              <option value="lz4">lz4</option>
              <option value="none">none</option>
            </select>
          </label>
          <label class="row toggle">
            <input type="checkbox" bind:checked={draft.encryption} />
            <span>{backupsCopy.policy.encryption}</span>
          </label>
        </div>
        <footer class="footer">
          {#if canDo('policy.update')}
            <Button variant="primary" loading={saving} on:click={save}
              >{commonCopy.actions.save}</Button
            >
          {/if}
        </footer>
      </BracketFrame>
    </Section>

    <Section title={backupsCopy.policy.history}>
      <BracketFrame>
        <table class="t">
          <thead>
            <tr>
              <th>Version</th>
              <th>{backupsCopy.policy.appliedAt}</th>
              <th>{backupsCopy.policy.appliedBy}</th>
              <th>Schedule</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            {#each history as p (p.version)}
              <tr>
                <td><TechBadge value={`v${p.version}`} /></td>
                <td>{formatDate(p.appliedAt, 'datetime')}</td>
                <td class="text-text-secondary">{p.appliedBy}</td>
                <td><TechBadge value={p.fullSchedule} /></td>
                <td class="actions-cell">
                  {#if current && p.version !== current.version}
                    <button type="button" class="link" on:click={() => startDiff(p)}>diff</button>
                    {#if canDo('policy.update')}
                      <button
                        type="button"
                        class="link"
                        on:click={() => {
                          rollbackTarget = p;
                          rollbackOpen = true;
                        }}>{backupsCopy.policy.rollback}</button
                      >
                    {/if}
                  {/if}
                </td>
              </tr>
            {/each}
          </tbody>
        </table>
      </BracketFrame>
    </Section>
  </section>
{/if}

{#if viewDiff}
  <Modal
    open={true}
    title={`Diff v${viewDiff.b.version} → v${viewDiff.a.version}`}
    confirmText={commonCopy.actions.close}
    onConfirm={() => {
      viewDiff = null;
    }}
    onCancel={() => {
      viewDiff = null;
    }}
  >
    <table class="diff">
      <thead>
        <tr><th>Field</th><th>v{viewDiff.b.version}</th><th>v{viewDiff.a.version}</th></tr>
      </thead>
      <tbody>
        {#each diffKeys as key (key)}
          <tr class:changed={diffField(viewDiff.a, viewDiff.b, key)}>
            <td>{key}</td>
            <td><code>{String(viewDiff.b[key])}</code></td>
            <td class={diffField(viewDiff.a, viewDiff.b, key) ? 'text-accent' : ''}
              ><code>{String(viewDiff.a[key])}</code></td
            >
          </tr>
        {/each}
      </tbody>
    </table>
  </Modal>
{/if}

<Modal
  bind:open={rollbackOpen}
  variant="destructive"
  title="Rollback policy"
  verbatim={`v${rollbackTarget?.version ?? ''}`}
  loading={saving}
  confirmText={backupsCopy.policy.rollback}
  onConfirm={confirmRollback}
>
  <p>
    This creates a new version that mirrors the selected one. Type the version (e.g. <code>v1</code
    >) to confirm.
  </p>
</Modal>

<style>
  .grid {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 16px;
  }
  .field {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .row {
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
    font-size: var(--text-base);
    border-radius: var(--radius-default);
  }
  .toggle {
    flex-direction: row;
    align-items: center;
    gap: 8px;
  }
  .footer {
    margin-top: 16px;
    display: flex;
    justify-content: flex-end;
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
  }
  .link {
    background: transparent;
    border: 0;
    color: var(--accent);
    cursor: pointer;
    padding: 0 6px;
    font-size: var(--text-xs);
  }
  .actions-cell {
    display: flex;
    gap: 6px;
  }
  .diff {
    width: 100%;
    border-collapse: collapse;
    font-size: var(--text-xs);
    font-family: var(--font-mono);
  }
  .diff th,
  .diff td {
    padding: 6px 8px;
    border-bottom: 1px solid var(--border-subtle);
  }
  .diff tr.changed {
    background: rgba(255, 85, 68, 0.06);
  }
  @media (max-width: 1024px) {
    .grid {
      grid-template-columns: 1fr;
    }
  }
</style>
