<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { page } from '$app/stores';
  import { onMount } from 'svelte';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import Section from '$lib/components/Section.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import Button from '$lib/components/Button.svelte';
  import LogStream from '$lib/components/LogStream.svelte';
  import { apiClient } from '$lib/api';
  import { verificationsCopy } from '$lib/copy/verifications';
  import { formatDate, formatDuration } from '$lib/format';
  import { toasts } from '$lib/stores/toasts';
  import type { VerificationRun, Attestation } from '$lib/domain';

  $: id = $page.params.id ?? '';
  $: vid = $page.params.vid ?? '';
  let v: VerificationRun | null = null;
  let att: Attestation | null = null;

  async function load() {
    v = await apiClient.verifications.get(vid);
    if (v) att = await apiClient.verifications.attestation(v.id);
  }
  onMount(load);
  $: if (vid) load();

  function downloadAttestation() {
    if (!att || !v) return;
    const blob = new Blob([JSON.stringify(att, null, 2)], { type: 'application/json' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = `attestation-${v.id}.json`;
    a.click();
    URL.revokeObjectURL(url);
    toasts.success('Attestation downloaded');
  }
</script>

{#if v}
  <section class="detail" style="padding-top: 16px;">
    <a class="back-link text-xs text-text-secondary" href={`/clusters/${id}/verifications`}>
      ← {verificationsCopy.list.title}
    </a>
    <header class="head">
      <h2 class="title">Verification {v.id}</h2>
      <TechBadge value={v.level} />
      <StatusDot
        status={v.status === 'success' ? 'online' : v.status === 'failed' ? 'error' : 'warning'}
        label={v.status}
      />
      {#if att}
        <Button variant="secondary" iconLeft="download" on:click={downloadAttestation}
          >{verificationsCopy.detail.downloadAttestation}</Button
        >
      {/if}
    </header>

    <Section title="Metadata">
      <BracketFrame>
        <dl class="kv">
          <dt>cluster</dt>
          <dd><TechBadge value={v.clusterId} /></dd>
          <dt>backup</dt>
          <dd><TechBadge value={v.backupId} /></dd>
          <dt>{verificationsCopy.fields.sandboxDriver}</dt>
          <dd>{v.sandboxDriver}</dd>
          <dt>{verificationsCopy.scenarios.scenarioVersionLabel}</dt>
          <dd>
            {#if v.scenarioVersion !== null}
              <TechBadge value={`v${v.scenarioVersion}`} />
              <a class="scenario-link text-xs text-accent" href={`/clusters/${id}/verifications`}
                >{verificationsCopy.scenarios.editLink}</a
              >
            {:else}
              <span class="text-text-tertiary">— (L1 integrity check)</span>
            {/if}
          </dd>
          <dt>{verificationsCopy.fields.startedAt}</dt>
          <dd>{formatDate(v.startedAt, 'datetime')}</dd>
          <dt>{verificationsCopy.fields.duration}</dt>
          <dd>{v.durationSeconds !== null ? formatDuration(v.durationSeconds) : '—'}</dd>
          <dt>{verificationsCopy.fields.rtoMeasured}</dt>
          <dd>{v.rtoMeasuredSeconds !== null ? formatDuration(v.rtoMeasuredSeconds) : '—'}</dd>
        </dl>
      </BracketFrame>
    </Section>

    {#if v.assertionResults.length > 0}
      <Section title={verificationsCopy.detail.assertionResults}>
        <BracketFrame>
          <table class="t">
            <thead><tr><th>Name</th><th>Expected</th><th>Actual</th><th></th></tr></thead>
            <tbody>
              {#each v.assertionResults as a (a.name)}
                <tr>
                  <td><TechBadge value={a.name} /></td>
                  <td>{a.expected}</td>
                  <td>{a.actual}</td>
                  <td
                    ><StatusDot
                      status={a.passed ? 'online' : 'error'}
                      label={a.passed ? 'pass' : 'fail'}
                    /></td
                  >
                </tr>
              {/each}
            </tbody>
          </table>
        </BracketFrame>
      </Section>
    {/if}

    <Section title={verificationsCopy.detail.logsTitle}>
      <BracketFrame>
        <LogStream staticLines={v.logLines ?? []} height="320px" />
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
  .back-link {
    align-self: flex-start;
    text-decoration: none;
  }
  .back-link:hover {
    color: var(--accent);
  }
  .head {
    display: flex;
    align-items: center;
    gap: 12px;
    flex-wrap: wrap;
  }
  .title {
    margin: 0;
    font-size: var(--text-lg);
    font-weight: 500;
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
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
  }
  .scenario-link {
    margin-left: 4px;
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
</style>
