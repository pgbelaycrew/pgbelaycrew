<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { page } from '$app/stores';
  import { onMount } from 'svelte';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import Section from '$lib/components/Section.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import Check from 'lucide-svelte/icons/check';
  import OctagonX from 'lucide-svelte/icons/octagon-x';
  import { apiClient } from '$lib/api';
  import { auditCopy } from '$lib/copy/audit';
  import { formatDate, truncateMid } from '$lib/format';
  import type { AuditEntry } from '$lib/domain';

  $: entryId = $page.params.entryId ?? '';
  let entry: AuditEntry | null = null;
  let allEntries: AuditEntry[] = [];
  let chainOk = true;
  let chainBreakAt: number | null = null;
  let loading = true;

  async function load() {
    loading = true;
    try {
      allEntries = await apiClient.compliance.auditLog();
      // The API returns `id` as a number (`106`); the URL param is a
      // string (`"106"`). Coerce both sides through String() before
      // comparing — `1 === "1"` is false and the page would otherwise
      // render blank.
      entry = allEntries.find((e) => String(e.id) === String(entryId)) ?? null;
      // Real chain check: walk the loaded slice in id order and verify
      // each row's previousHash equals the prior row's hash. The
      // backend returns rows in `id DESC` order, so sort ascending
      // first. The very first row (lowest id in the window) is
      // exempt: its previousHash anchors against an entry that may sit
      // outside the 200-row window.
      const ordered = allEntries.slice().sort((a, b) => Number(a.id) - Number(b.id));
      chainOk = true;
      chainBreakAt = null;
      for (let i = 1; i < ordered.length; i++) {
        const cur = ordered[i];
        const prev = ordered[i - 1];
        if (!cur || !prev) continue;
        if (cur.previousHash !== prev.hash) {
          chainOk = false;
          chainBreakAt = Number(cur.id);
          break;
        }
      }
    } finally {
      loading = false;
    }
  }
  onMount(load);
  $: if (entryId) load();
</script>

{#if loading}
  <p class="text-sm text-text-tertiary" style="padding-top: 16px;">Loading audit entry…</p>
{:else if !entry}
  <section class="detail" style="padding-top: 16px;">
    <header class="head">
      <h2 class="title">Audit entry {entryId}</h2>
    </header>
    <p class="text-sm text-text-secondary">
      This entry isn't in the recent {allEntries.length}-row window. The audit list endpoint only
      returns the most recent 200 events.
    </p>
  </section>
{:else}
  <section class="detail" style="padding-top: 16px;">
    <header class="head">
      <h2 class="title">Audit entry {entry.id}</h2>
      <span class="status-pill status-{entry.status}">
        <StatusDot
          status={entry.status === 'success'
            ? 'online'
            : entry.status === 'failure'
              ? 'error'
              : 'offline'}
          label={entry.status}
        />
        <span class="status-label">
          {entry.status === 'success' ? 'Success' : entry.status === 'failure' ? 'Failure' : 'Info'}
        </span>
      </span>
    </header>

    <Section title="Hash chain">
      <BracketFrame>
        <div class="chain">
          <!-- [M12] This badge reflects the integrity of the WHOLE loaded
               window (the most recent ~200 rows the list endpoint returns),
               not a per-entry verification of just this row. The wording and
               the caption below make that scope explicit so a green badge
               isn't mistaken for "this specific entry was cryptographically
               verified in isolation". -->
          <span class={`chain-badge ${chainOk ? 'ok' : 'bad'}`}>
            {#if chainOk}
              <Check size={14} strokeWidth={1.5} /> Window chain intact ({allEntries.length} rows)
            {:else}
              <OctagonX size={14} strokeWidth={1.5} /> Chain break at row {chainBreakAt ?? '?'}
            {/if}
          </span>
        </div>
        <p class="chain-note text-xs text-text-tertiary">
          Verifies the hash chain across the most recent {allEntries.length} loaded rows, not this entry
          alone.
        </p>
        <dl class="kv">
          <dt>{auditCopy.detail.previousHash}</dt>
          <dd>
            <TechBadge value={truncateMid(entry.previousHash, 32)} tooltip={entry.previousHash} />
          </dd>
          <dt>{auditCopy.detail.hash}</dt>
          <dd><TechBadge value={truncateMid(entry.hash, 32)} tooltip={entry.hash} copyable /></dd>
        </dl>
      </BracketFrame>
    </Section>

    <Section title={auditCopy.detail.details}>
      <BracketFrame>
        <dl class="kv">
          <dt>{auditCopy.list.timestamp}</dt>
          <dd>{formatDate(entry.timestamp, 'datetime')}</dd>
          <dt>{auditCopy.list.actor}</dt>
          <dd class="text-text-secondary">{entry.actor}</dd>
          <dt>{auditCopy.list.action}</dt>
          <dd><TechBadge value={entry.action} /></dd>
          <dt>{auditCopy.list.resource}</dt>
          <dd class="text-text-secondary">{entry.resourceType}/{entry.resourceId}</dd>
        </dl>
        <pre class="raw">{JSON.stringify(entry.details, null, 2)}</pre>
      </BracketFrame>
    </Section>
  </section>
{/if}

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
  .chain {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    margin-bottom: 12px;
  }
  .chain-note {
    margin: 0 0 12px;
  }
  .status-pill {
    display: inline-flex;
    align-items: center;
    gap: 6px;
  }
  .status-label {
    font-size: var(--text-xs);
    color: var(--text-secondary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .status-success .status-label {
    color: var(--success);
  }
  .status-failure .status-label {
    color: var(--danger);
  }
  .chain-badge {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    padding: 4px 10px;
    border-radius: var(--radius-default);
    font-size: var(--text-sm);
  }
  .chain-badge.ok {
    color: var(--success);
    background: rgba(34, 197, 94, 0.08);
    border: 1px solid var(--success-dim);
  }
  .chain-badge.bad {
    color: var(--danger);
    background: rgba(239, 68, 68, 0.08);
    border: 1px solid var(--danger-dim);
  }
  .kv {
    display: grid;
    grid-template-columns: 200px 1fr;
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
  .raw {
    background: var(--bg-base);
    border: 1px solid var(--border-subtle);
    padding: 12px;
    font-size: var(--text-xs);
    border-radius: var(--radius-sm);
    margin-top: 12px;
    overflow-x: auto;
  }
</style>
