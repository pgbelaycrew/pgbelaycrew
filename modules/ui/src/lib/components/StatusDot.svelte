<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { statusColor } from '$lib/status';

  export let status: string = 'online';
  export let label: string = status;
  export let size: number = 8;
  // Optional hover tooltip — surfaces the *why* behind the colour
  // (e.g. "warning: at least one agent is degraded"). Falls back to
  // the existing `label` when omitted, so callers that don't pass a
  // tooltip get the previous behaviour.
  export let tooltip: string = '';

  // Background colour comes from the shared status→token map (L7). The
  // structural extras keyed on the class below — `online`'s glow,
  // `running`'s pulse — stay in CSS since they're not just a colour.
  $: color = statusColor(status);
</script>

<span
  class="status-dot status-{status}"
  role="status"
  aria-label={label}
  title={tooltip || label}
  style="width: {size}px; height: {size}px; background: {color};"
></span>

<style>
  .status-dot {
    display: inline-block;
    border-radius: 50%;
    flex-shrink: 0;
  }
  .status-online {
    box-shadow: 0 0 8px var(--success);
  }
  .status-running {
    animation: pulse-dot 1.4s ease-in-out infinite;
  }
  @media (prefers-reduced-motion: reduce) {
    .status-running {
      animation: none;
    }
  }
</style>
