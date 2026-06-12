<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  // Compact inline trend chart sized to sit under a KPI value. Renders a
  // polyline + final-point dot. Empty / single-point series degrade to a
  // dashed mid-line so the slot height stays stable across KPI tiles.

  export let values: number[] = [];
  export let width: number = 96;
  export let height: number = 22;
  export let status: 'success' | 'warning' | 'danger' | 'info' | 'neutral' = 'neutral';
  export let ariaLabel: string | undefined = undefined;
  // Lock the y-axis range. When omitted, scales to the data extents with a
  // small padding so flat-ish series don't visually jump on every refresh.
  export let min: number | undefined = undefined;
  export let max: number | undefined = undefined;

  $: clean = values.filter((v) => Number.isFinite(v));
  $: dataMin = clean.length ? Math.min(...clean) : 0;
  $: dataMax = clean.length ? Math.max(...clean) : 0;
  $: lo = min ?? dataMin;
  $: hi = max ?? dataMax;
  // Keep the line vertically centred when the series is flat.
  $: span = hi - lo === 0 ? 1 : hi - lo;
  $: padX = 1;
  $: padY = 2;
  $: stepX = clean.length > 1 ? (width - padX * 2) / (clean.length - 1) : 0;
  $: points = clean.map((v, i) => {
    const x = padX + i * stepX;
    const y = padY + (height - padY * 2) * (1 - (v - lo) / span);
    return { x, y };
  });
  $: pointStr = points.map((p) => `${p.x.toFixed(1)},${p.y.toFixed(1)}`).join(' ');
  $: areaStr =
    points.length >= 2
      ? `${padX},${height - padY} ${pointStr} ${(width - padX).toFixed(1)},${height - padY}`
      : '';
  $: last = points.length > 0 ? points[points.length - 1] : null;
</script>

<svg
  class="sparkline status-{status}"
  viewBox="0 0 {width} {height}"
  {width}
  {height}
  role="img"
  aria-label={ariaLabel ?? `${clean.length}-point trend`}
  preserveAspectRatio="none"
>
  {#if points.length >= 2 && last}
    <polygon class="area" points={areaStr} />
    <polyline class="line" points={pointStr} />
    <circle class="dot" cx={last.x} cy={last.y} r="1.6" />
  {:else if points.length === 1 && last}
    <circle class="dot" cx={last.x} cy={last.y} r="1.6" />
  {:else}
    <line class="empty-line" x1={padX} x2={width - padX} y1={height / 2} y2={height / 2} />
  {/if}
</svg>

<style>
  .sparkline {
    display: block;
    color: var(--text-tertiary);
  }
  .sparkline.status-success {
    color: var(--success);
  }
  .sparkline.status-warning {
    color: var(--warning);
  }
  .sparkline.status-danger {
    color: var(--danger);
  }
  .sparkline.status-info {
    color: var(--info);
  }
  .line {
    fill: none;
    stroke: currentColor;
    stroke-width: 1.25;
    stroke-linejoin: round;
    stroke-linecap: round;
  }
  .area {
    fill: currentColor;
    opacity: 0.12;
  }
  .dot {
    fill: currentColor;
  }
  .empty-line {
    stroke: currentColor;
    stroke-width: 1;
    stroke-dasharray: 2 2;
    opacity: 0.5;
  }
</style>
