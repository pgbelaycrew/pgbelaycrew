<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import Trash from 'lucide-svelte/icons/trash-2';
  import Plus from 'lucide-svelte/icons/plus';
  import type {
    VerificationScenario,
    VerificationAssertion,
    SandboxDriver,
    AssertionSeverity,
  } from '$lib/domain';

  export let scenario: VerificationScenario;

  const drivers: SandboxDriver[] = ['docker', 'k8s', 'ec2', 'host'];
  const severities: AssertionSeverity[] = ['critical', 'important', 'info'];

  function toSeverity(v: string): AssertionSeverity {
    return (severities as string[]).includes(v) ? (v as AssertionSeverity) : 'important';
  }

  function addAssertion() {
    const id = `a-new-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 6)}`;
    const fresh: VerificationAssertion = {
      id,
      name: 'new_assertion',
      sql: 'SELECT 1',
      expected: '1',
      severity: 'important',
    };
    scenario = { ...scenario, assertions: [...scenario.assertions, fresh] };
  }

  function removeAssertion(id: string) {
    scenario = {
      ...scenario,
      assertions: scenario.assertions.filter((a) => a.id !== id),
    };
  }

  // Edit a single assertion field immutably — rebuild the array (and the
  // edited row) rather than mutating the nested prop object in place, so the
  // same referential-identity contract as add/remove holds for parents.
  function updateAssertion<K extends keyof VerificationAssertion>(
    id: string,
    key: K,
    value: VerificationAssertion[K],
  ) {
    scenario = {
      ...scenario,
      assertions: scenario.assertions.map((a) => (a.id === id ? { ...a, [key]: value } : a)),
    };
  }
</script>

<div class="form">
  <div class="grid">
    <label class="row">
      <span class="lbl">Sandbox driver</span>
      <select bind:value={scenario.sandboxDriver}>
        {#each drivers as d (d)}
          <option value={d}>{d}</option>
        {/each}
      </select>
    </label>
    <label class="row">
      <span class="lbl">Expected RTO (seconds)</span>
      <input type="number" min="1" bind:value={scenario.rtoTargetSeconds} />
    </label>
    <label class="row">
      <span class="lbl">Timeout (seconds)</span>
      <input type="number" min="1" bind:value={scenario.timeoutSeconds} />
    </label>
    <!-- Auto-trigger and cron are MUTUALLY EXCLUSIVE: a level fires
         either after every scheduled full backup, or on its own cron —
         never both. Toggling one clears the other so the form can never
         submit a row with both set. -->
    <label class="row toggle">
      <input
        type="checkbox"
        checked={scenario.autoTrigger}
        on:change={(ev) => {
          const checked = ev.currentTarget.checked;
          scenario = { ...scenario, autoTrigger: checked, cron: checked ? null : scenario.cron };
        }}
      />
      <span class="lbl">Auto-trigger after each <strong>scheduled</strong> full backup</span>
    </label>
    <label class="row" class:dim={scenario.autoTrigger}>
      <span class="lbl">Cron schedule</span>
      <input
        type="text"
        placeholder="0 3 * * *"
        disabled={scenario.autoTrigger}
        value={scenario.cron ?? ''}
        on:input={(ev) => {
          const target = ev.currentTarget;
          if (!target) return;
          const v = target.value.trim();
          // Setting a cron disables auto-trigger; clearing it leaves both
          // off (operator can re-enable auto-trigger above).
          scenario = {
            ...scenario,
            cron: v.length > 0 ? v : null,
            autoTrigger: v.length > 0 ? false : scenario.autoTrigger,
          };
        }}
      />
    </label>
    <p class="hint">
      Pick one trigger: <strong>auto-trigger</strong> runs after every cron-scheduled full backup;
      the <strong>cron schedule</strong> runs independently of the backup pipeline. They can't both be
      active.
    </p>
  </div>

  <section class="assertions">
    <header class="assertions-head">
      <h4 class="assertions-title">Assertions</h4>
      <button type="button" class="add-btn" on:click={addAssertion}>
        <Plus size={12} strokeWidth={2} />
        Add assertion
      </button>
    </header>
    {#if scenario.assertions.length === 0}
      <p class="empty">No assertions configured.</p>
    {:else}
      <ul class="assertion-list">
        {#each scenario.assertions as a (a.id)}
          <li class="assertion-row">
            <div class="assertion-grid">
              <label class="cell">
                <span class="lbl">Name</span>
                <input
                  type="text"
                  value={a.name}
                  on:input={(ev) => updateAssertion(a.id, 'name', ev.currentTarget.value)}
                />
              </label>
              <label class="cell">
                <span class="lbl">Severity</span>
                <select
                  value={a.severity}
                  on:change={(ev) =>
                    updateAssertion(a.id, 'severity', toSeverity(ev.currentTarget.value))}
                >
                  {#each severities as s (s)}
                    <option value={s}>{s}</option>
                  {/each}
                </select>
              </label>
              <label class="cell sql">
                <span class="lbl">SQL</span>
                <textarea
                  rows="2"
                  value={a.sql}
                  on:input={(ev) => updateAssertion(a.id, 'sql', ev.currentTarget.value)}
                ></textarea>
              </label>
              <label class="cell">
                <span class="lbl">Expected</span>
                <input
                  type="text"
                  value={a.expected}
                  on:input={(ev) => updateAssertion(a.id, 'expected', ev.currentTarget.value)}
                />
              </label>
            </div>
            <button
              type="button"
              class="remove-btn"
              on:click={() => removeAssertion(a.id)}
              aria-label={`Remove ${a.name}`}
            >
              <Trash size={14} strokeWidth={1.5} />
            </button>
          </li>
        {/each}
      </ul>
    {/if}
  </section>
</div>

<style>
  .form {
    display: flex;
    flex-direction: column;
    gap: 20px;
  }
  .grid {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 12px 16px;
  }
  .row {
    display: flex;
    flex-direction: column;
    gap: 4px;
    min-width: 0;
  }
  .row.toggle {
    grid-column: 1 / -1;
    flex-direction: row;
    align-items: center;
    gap: 8px;
  }
  .row.toggle .lbl {
    text-transform: none;
    letter-spacing: 0;
    color: var(--text-primary);
    font-size: var(--text-sm);
  }
  .lbl {
    font-size: 11px;
    color: var(--text-tertiary);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  input[type='text'],
  input[type='number'],
  textarea,
  select {
    background: var(--bg-base);
    border: 1px solid var(--border-default);
    color: var(--text-primary);
    padding: 6px 8px;
    font-family: var(--font-mono);
    font-size: var(--text-sm);
    border-radius: var(--radius-sm);
  }
  input:focus,
  textarea:focus,
  select:focus {
    outline: none;
    border-color: var(--accent);
  }
  textarea {
    resize: vertical;
    line-height: 1.4;
  }
  .assertions {
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .assertions-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
  }
  .assertions-title {
    margin: 0;
    font-size: var(--text-sm);
    color: var(--text-primary);
    font-weight: 500;
  }
  .add-btn {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    background: transparent;
    border: 1px solid var(--border-default);
    color: var(--accent);
    padding: 4px 8px;
    font-size: 11px;
    border-radius: var(--radius-sm);
    cursor: pointer;
    font-family: inherit;
  }
  .add-btn:hover {
    border-color: var(--accent);
    background: rgba(255, 85, 68, 0.04);
  }
  .hint {
    margin: 4px 0 0;
    font-size: 11px;
    color: var(--text-tertiary);
    line-height: 1.5;
  }
  .row.dim .lbl,
  .row.dim input {
    opacity: 0.5;
  }
  .empty {
    margin: 0;
    padding: 12px;
    text-align: center;
    color: var(--text-tertiary);
    font-size: var(--text-xs);
    border: 1px dashed var(--border-subtle);
    border-radius: var(--radius-sm);
  }
  .assertion-list {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .assertion-row {
    display: flex;
    align-items: flex-start;
    gap: 8px;
    padding: 10px;
    background: var(--bg-base);
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-sm);
  }
  .assertion-grid {
    flex: 1;
    display: grid;
    grid-template-columns: 2fr 1fr 1fr;
    gap: 8px 12px;
  }
  .assertion-grid .cell {
    display: flex;
    flex-direction: column;
    gap: 2px;
    min-width: 0;
  }
  .assertion-grid .cell.sql {
    grid-column: 1 / -1;
  }
  .remove-btn {
    background: transparent;
    border: 1px solid var(--border-default);
    color: var(--text-tertiary);
    width: 28px;
    height: 28px;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    cursor: pointer;
    border-radius: var(--radius-sm);
    flex-shrink: 0;
  }
  .remove-btn:hover {
    color: var(--danger);
    border-color: var(--danger);
  }
</style>
