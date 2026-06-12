<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import type { FindingSeverity } from '$lib/domain';
  import { statusColor } from '$lib/status';

  export let severity: FindingSeverity;

  const labels: Record<FindingSeverity, string> = {
    critical: 'Critical',
    important: 'Important',
    suggestion: 'Suggestion',
    info: 'Info',
  };

  $: color = statusColor(severity);
</script>

<span class="sev" role="img" aria-label="Severity {labels[severity]}" style="color: {color};">
  <span class="dot" aria-hidden="true" style="background: {color};"></span>
  {labels[severity]}
</span>

<style>
  .sev {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-size: var(--text-xs);
    font-family: var(--font-mono);
  }
  .dot {
    width: 8px;
    height: 8px;
    border-radius: 50%;
  }
</style>
