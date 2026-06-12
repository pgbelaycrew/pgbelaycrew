<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { onDestroy, tick } from 'svelte';
  import Button from './Button.svelte';
  import { commonCopy } from '$lib/copy/common';
  import { toasts } from '$lib/stores/toasts';
  import { apiClient } from '$lib/api';
  import { events } from '$lib/stores/events';
  import type { RestoreLogLine } from '$lib/domain';

  // When `runId` is set, the stream fetches real logs from
  // `/api/v1/restores/{runId}/logs` and tails via the `restore.log`
  // SSE event. When omitted, the component is decorative — used by
  // legacy callers that haven't been wired yet — and stays empty.
  export let runId: string | null = null;
  // `live` keeps the SSE/polling loop running even after the run
  // terminates (a run that finishes a tick before this mounts still
  // gets its trailing log lines pulled in).
  export let live: boolean = false;
  export let height: string = '320px';
  // Optional filter — when set, only lines matching this stage are
  // shown. The data we keep in memory still spans every stage so the
  // user can flip filters without refetching.
  export let stageFilter: string | null = null;
  // Static buffer fed by the parent when no runId is plumbed (e.g. the
  // verification detail page reads the simulated buffer off the run
  // itself). When set, fetching/SSE/polling are all skipped — the
  // component renders exactly what was passed in.
  export let staticLines: RestoreLogLine[] | null = null;

  let lines: RestoreLogLine[] = [];
  // [L6] Incremental dedupe set: maintained as lines are appended rather than
  // rebuilt from the whole buffer on every fetch/SSE line (was O(n²) over the
  // lifetime of a long stream).
  let seenSeqs = new Set<number>();
  let cursor = 0;
  let viewport: HTMLDivElement | null = null;
  let autoScroll = true;
  let pollTimer: ReturnType<typeof setInterval> | null = null;
  let unsubscribeSse: (() => void) | null = null;
  let loading = false;

  // staticLines bypass fetching: render what the parent gave us. Done
  // reactively so a parent that hydrates the prop late (e.g. after an
  // async page load) still ends up populating the buffer.
  $: if (staticLines) {
    lines = staticLines;
  }

  // Filter view derives off `lines` so toggling stage doesn't need a
  // refetch, and search stays cheap on a multi-thousand-line buffer.
  $: visibleLines = stageFilter ? lines.filter((l) => l.stage === stageFilter) : lines;

  async function fetchTail() {
    if (!runId) return;
    loading = true;
    try {
      const r = await apiClient.restores.logs(runId, cursor);
      if (r.data.length === 0) return;
      // Dedupe by seq against the incrementally-maintained set. Two fetches
      // can race (a poll tick overlapping an SSE-triggered refetch) and
      // Svelte's `{#each ... (line.seq)}` throws on duplicate keys — which
      // freezes DOM updates downstream and the page looks stalled. Keeping
      // the merge idempotent makes any race harmless.
      const novel = r.data.filter((l) => !seenSeqs.has(l.seq));
      if (novel.length === 0) {
        // Even with no new rows, advance the cursor so subsequent calls
        // don't replay the same page.
        cursor = r.nextCursor;
        return;
      }
      for (const l of novel) seenSeqs.add(l.seq);
      lines = [...lines, ...novel];
      cursor = r.nextCursor;
      await scroll();
    } finally {
      loading = false;
    }
  }

  // SSE handler: append the line if it belongs to our run AND its seq
  // advances the cursor. The server publishes one event per line, so the
  // common case is `seq === cursor + 1` and we append directly. If we
  // missed any (network blip, late subscription) we fall back to a HTTP
  // tail fetch to fill the gap rather than risk leaving holes.
  function onSseLog(data: Record<string, unknown>) {
    if (!runId) return;
    if (data.id !== runId) return;
    const seq = Number(data.seq);
    if (!Number.isFinite(seq)) return;
    if (seq <= cursor) return; // duplicate / out-of-order — ignore.
    if (seq > cursor + 1) {
      // Gap detected; pull the missing range over HTTP.
      void fetchTail();
      return;
    }
    const next: RestoreLogLine = {
      seq,
      ts: typeof data.ts === 'string' ? data.ts : new Date().toISOString(),
      stage: typeof data.stage === 'string' ? data.stage : '',
      level: (data.level as RestoreLogLine['level']) || 'info',
      line: typeof data.line === 'string' ? data.line : '',
    };
    seenSeqs.add(seq);
    lines = [...lines, next];
    cursor = seq;
    void scroll();
  }

  // [L4] The live tail (SSE subscription + catch-up poll) is wired
  // reactively rather than only in onMount: `runId`/`live` can both
  // arrive after mount (a run that starts once this is already on the
  // page), and a parent can swap `runId` (wizard tab switch). We tear
  // down the previous subscription/timer before (re)wiring so we never
  // leak a stale subscription or double-poll. The seen-seq dedupe Set is
  // reset in the fetch block below, not here.
  function teardownLive() {
    if (pollTimer) {
      clearInterval(pollTimer);
      pollTimer = null;
    }
    if (unsubscribeSse) {
      unsubscribeSse();
      unsubscribeSse = null;
    }
  }

  $: {
    // Re-run whenever runId/live/staticLines change. Always tear down the
    // previous wiring first, then re-establish only when live tailing
    // applies.
    teardownLive();
    if (!staticLines && runId && live) {
      unsubscribeSse = events.on('restore.log', onSseLog);
      // Belt-and-braces: even with SSE wired, a slow poll catches lines
      // emitted while the tab was hidden (browsers throttle EventSource
      // aggressively). 5s is short enough that the UI feels live and long
      // enough that an idle tab isn't chatty.
      pollTimer = setInterval(() => {
        if (typeof document !== 'undefined' && document.hidden) return;
        void fetchTail();
      }, 5_000);
    }
  }

  onDestroy(() => {
    teardownLive();
  });

  // Single source of truth for fetching: clear the buffer + cursor and
  // pull the full page when runId is set (initial mount) or changes
  // (e.g. wizard tab switch). fetchTail itself is now idempotent so a
  // stray double-call is harmless, but having one fetch path also keeps
  // the network panel readable.
  $: if (runId && !staticLines) {
    lines = [];
    seenSeqs = new Set();
    cursor = 0;
    void fetchTail();
  }

  async function scroll() {
    if (!autoScroll || !viewport) return;
    await tick();
    viewport.scrollTop = viewport.scrollHeight;
  }

  function onScroll() {
    if (!viewport) return;
    const atBottom = viewport.scrollHeight - viewport.scrollTop - viewport.clientHeight < 24;
    autoScroll = atBottom;
  }

  function fmtTs(ts: string): string {
    // `ts` is RFC 3339 from the backend; render only HH:MM:SS to stay
    // narrow and consistent with the prior mock format.
    const d = new Date(ts);
    if (Number.isNaN(d.getTime())) return ts;
    return d.toISOString().slice(11, 19);
  }

  async function copy() {
    const txt = visibleLines
      .map((l) => `${fmtTs(l.ts)} ${l.level.toUpperCase().padEnd(5)} [${l.stage || '-'}] ${l.line}`)
      .join('\n');
    await navigator.clipboard.writeText(txt);
    toasts.success(commonCopy.actions.copied);
  }
</script>

<div class="log-stream" style="height: {height};" bind:this={viewport} on:scroll={onScroll}>
  {#if visibleLines.length === 0}
    <div class="empty">
      {#if staticLines}
        No log lines for this run.
      {:else if !runId}
        No log source.
      {:else if loading}
        Loading logs…
      {:else}
        Waiting for the agent to emit log lines…
      {/if}
    </div>
  {/if}
  {#each visibleLines as line (line.seq)}
    <div class={`log-line log-${line.level}`}>
      <span class="ts">{fmtTs(line.ts)}</span>
      {#if !stageFilter && line.stage}
        <span class="stage">[{line.stage}]</span>
      {/if}
      <span class="text">{line.line}</span>
    </div>
  {/each}
</div>
<div class="actions">
  <Button variant="secondary" size="sm" on:click={copy}>copy</Button>
  <label class="auto"><input type="checkbox" bind:checked={autoScroll} /> auto-scroll</label>
  <span class="meta">{visibleLines.length} lines</span>
</div>

<style>
  .log-stream {
    background: #000;
    border: 1px solid var(--border-default);
    font-family: var(--font-mono);
    font-size: 11px;
    line-height: 1.5;
    padding: 12px;
    overflow-y: auto;
    border-radius: var(--radius-sm);
  }
  .empty {
    color: var(--text-tertiary);
    font-style: italic;
  }
  .log-line {
    white-space: pre-wrap;
    display: flex;
    gap: 12px;
  }
  .log-line .ts {
    color: var(--text-tertiary);
    user-select: none;
    flex-shrink: 0;
  }
  .log-line .stage {
    color: var(--text-tertiary);
    user-select: none;
    flex-shrink: 0;
    min-width: 96px;
  }
  .log-line.log-info {
    color: var(--text-secondary);
  }
  .log-line.log-warn {
    color: var(--warning);
  }
  .log-line.log-error {
    color: var(--danger);
  }
  .log-line.log-success {
    color: var(--success);
  }
  .actions {
    display: flex;
    align-items: center;
    gap: 12px;
    margin-top: 8px;
    font-size: var(--text-xs);
    color: var(--text-secondary);
  }
  .auto {
    display: inline-flex;
    align-items: center;
    gap: 4px;
  }
  .meta {
    margin-left: auto;
    color: var(--text-tertiary);
    font-family: var(--font-mono);
  }
</style>
