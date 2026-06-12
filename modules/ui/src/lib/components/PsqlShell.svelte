<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import Modal from './Modal.svelte';
  import Button from './Button.svelte';
  import { apiClient } from '$lib/api';

  // Restore run ID — every sandbox endpoint is keyed by it.
  export let rid: string;
  // Two-way bound from the parent so the trigger button lives where the
  // user expects it (Sandbox actions row), while the modal stays self-
  // contained.
  export let open = false;

  let sql = `SELECT current_database(), version();`;
  let database = 'postgres';
  let running = false;
  let result: {
    columns: string[];
    rows: unknown[][];
    rowCount: number;
    truncated: boolean;
    durationMs: number;
  } | null = null;
  let error = '';
  // Database list — populated from the sandbox tables endpoint the first
  // time we open against a given rid. `postgres` is always offered as a
  // fallback even when the fetch fails.
  let databases: string[] = [];
  let loadedFor = '';
  let lastOpen = false;
  $: {
    if (open && !lastOpen) {
      result = null;
      error = '';
      if (rid && loadedFor !== rid) {
        loadedFor = rid;
        void loadDatabases();
      }
    }
    lastOpen = open;
  }

  async function loadDatabases() {
    try {
      const tables = await apiClient.restores.listSandboxTables(rid);
      databases = Array.from(
        new Set(tables.map((t) => t.schema.split('.')[0]).filter((d): d is string => !!d)),
      );
    } catch {
      // postgres remains as fallback
    }
  }

  async function runQuery() {
    if (!sql.trim() || !rid) return;
    running = true;
    error = '';
    result = null;
    try {
      result = await apiClient.restores.sandboxQuery(rid, sql, database);
    } catch (e) {
      error = (e as Error).message ?? String(e);
    } finally {
      running = false;
    }
  }
</script>

<Modal bind:open title="Sandbox psql shell" size="xl" hideConfirm cancelText="Close">
  <div class="shell">
    <p class="shell-banner text-xs text-text-tertiary">
      Read-only · statement_timeout 5s · lock_timeout 500ms · 500-row cap. Writes / DDL are rejected
      by the backend (BEGIN READ ONLY).
    </p>
    <div class="shell-controls">
      <label class="shell-row">
        <span class="shell-label text-xs text-text-tertiary">Database</span>
        <select class="shell-input" bind:value={database}>
          <option value="postgres">postgres</option>
          {#each databases.filter((d) => d !== 'postgres') as d (d)}
            <option value={d}>{d}</option>
          {/each}
        </select>
      </label>
      <Button variant="primary" size="sm" iconLeft="play" loading={running} on:click={runQuery}>
        Run
      </Button>
    </div>
    <textarea
      class="shell-sql"
      rows="10"
      bind:value={sql}
      placeholder="SELECT * FROM public.users LIMIT 50"
      spellcheck="false"
    ></textarea>
    {#if error}
      <pre class="shell-error">{error}</pre>
    {/if}
    {#if result}
      <div class="shell-meta text-xs text-text-tertiary">
        {result.rowCount} row{result.rowCount === 1 ? '' : 's'} ·
        {result.durationMs} ms
        {#if result.truncated}· truncated at 500 rows{/if}
      </div>
      {#if result.columns.length > 0}
        <div class="shell-table-wrap">
          <table class="shell-table">
            <thead>
              <tr>
                {#each result.columns as col, i (col + i)}
                  <th>{col}</th>
                {/each}
              </tr>
            </thead>
            <tbody>
              {#each result.rows as row, ri (ri)}
                <tr>
                  {#each row as cell, ci (ci)}
                    <td><code>{cell === null ? 'NULL' : String(cell)}</code></td>
                  {/each}
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      {/if}
    {/if}
  </div>
</Modal>

<style>
  .shell {
    display: flex;
    flex-direction: column;
    gap: 10px;
  }
  .shell-banner {
    margin: 0;
    padding: 6px 10px;
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-sm);
    background: var(--bg-base);
  }
  .shell-controls {
    display: flex;
    align-items: end;
    gap: 12px;
  }
  .shell-row {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .shell-label {
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .shell-input {
    background: var(--bg-base);
    border: 1px solid var(--border-default);
    color: var(--text-primary);
    font-family: var(--font-mono);
    font-size: var(--text-sm);
    padding: 6px 8px;
    border-radius: var(--radius-sm);
  }
  .shell-sql {
    width: 100%;
    background: var(--bg-base);
    border: 1px solid var(--border-default);
    color: var(--text-primary);
    font-family: var(--font-mono);
    font-size: var(--text-sm);
    padding: 8px 10px;
    border-radius: var(--radius-sm);
    resize: vertical;
  }
  .shell-error {
    margin: 0;
    padding: 8px 10px;
    border: 1px solid rgba(255, 85, 68, 0.3);
    border-radius: var(--radius-sm);
    background: rgba(255, 85, 68, 0.06);
    color: var(--danger);
    font-family: var(--font-mono);
    font-size: var(--text-xs);
    white-space: pre-wrap;
    word-break: break-word;
  }
  .shell-meta {
    margin: 4px 0 0;
  }
  .shell-table-wrap {
    max-height: 320px;
    overflow: auto;
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-sm);
  }
  .shell-table {
    width: 100%;
    border-collapse: collapse;
    font-size: var(--text-xs);
  }
  .shell-table th,
  .shell-table td {
    padding: 4px 8px;
    border-bottom: 1px solid var(--border-subtle);
    text-align: left;
    vertical-align: top;
  }
  .shell-table th {
    background: var(--bg-surface-2);
    font-weight: 500;
    position: sticky;
    top: 0;
  }
</style>
