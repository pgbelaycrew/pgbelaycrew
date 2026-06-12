<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { onMount } from 'svelte';
  import { page } from '$app/stores';
  import Logo from '$lib/components/Logo.svelte';
  import Button from '$lib/components/Button.svelte';

  let canvas: HTMLCanvasElement;

  function safeRedirect(raw: string | null): string {
    if (!raw) return '/dashboard';
    // `//host` and `/\host` are both treated as protocol-relative (open
    // redirect) by browsers — reject the backslash form too.
    if (!raw.startsWith('/') || raw.startsWith('//') || raw.startsWith('/\\')) return '/dashboard';
    return raw;
  }

  function ssoLogin() {
    const redirect = safeRedirect($page.url.searchParams.get('redirect'));
    const params = new URLSearchParams({ redirect_to: redirect });
    window.location.assign(`/api/v1/auth/login?${params.toString()}`);
  }

  // Constellation: a sparse field of slowly drifting stars connected by
  // hairline links. Each star carries its own twinkle phase so the field
  // breathes gently — no mouse interaction, just atmosphere.
  onMount(() => {
    const ctx = canvas.getContext('2d');
    if (!ctx) return;

    const reduced = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
    const dpr = Math.max(1, Math.min(2, window.devicePixelRatio || 1));

    type P = {
      x: number;
      y: number;
      vx: number;
      vy: number;
      r: number;
      phase: number;
      speed: number;
    };
    let particles: P[] = [];
    let width = 0;
    let height = 0;
    let raf = 0;
    let t0 = 0;

    const LINK = 150;
    const LINK2 = LINK * LINK;

    function seed() {
      const target = Math.round((width * height) / 14000);
      const count = Math.max(60, Math.min(140, target));
      particles = Array.from({ length: count }, () => ({
        x: Math.random() * width,
        y: Math.random() * height,
        vx: (Math.random() - 0.5) * 0.12,
        vy: (Math.random() - 0.5) * 0.12,
        r: 0.7 + Math.random() * 0.6,
        phase: Math.random() * Math.PI * 2,
        speed: 0.6 + Math.random() * 0.7,
      }));
    }

    function resize() {
      const rect = canvas.getBoundingClientRect();
      width = rect.width;
      height = rect.height;
      canvas.width = Math.round(width * dpr);
      canvas.height = Math.round(height * dpr);
      ctx!.setTransform(dpr, 0, 0, dpr, 0, 0);
      seed();
    }

    function drawStatic() {
      ctx!.clearRect(0, 0, width, height);
      ctx!.fillStyle = 'rgba(255, 85, 68, 0.55)';
      for (const p of particles) {
        ctx!.beginPath();
        ctx!.arc(p.x, p.y, p.r, 0, Math.PI * 2);
        ctx!.fill();
      }
    }

    function frame(now: number) {
      if (!t0) t0 = now;
      const t = (now - t0) / 1000;

      ctx!.clearRect(0, 0, width, height);

      for (const p of particles) {
        p.x += p.vx;
        p.y += p.vy;
        if (p.x < 0 || p.x > width) p.vx *= -1;
        if (p.y < 0 || p.y > height) p.vy *= -1;
      }

      // Crisp 1px links with low max alpha — silk threads, not cables.
      ctx!.lineWidth = 1;
      for (let i = 0; i < particles.length; i++) {
        const a = particles[i]!;
        for (let j = i + 1; j < particles.length; j++) {
          const b = particles[j]!;
          const dx = a.x - b.x;
          const dy = a.y - b.y;
          const d2 = dx * dx + dy * dy;
          if (d2 < LINK2) {
            const k = 1 - d2 / LINK2;
            const alpha = k * k * 0.16;
            ctx!.strokeStyle = `rgba(255, 85, 68, ${alpha})`;
            ctx!.beginPath();
            ctx!.moveTo(a.x, a.y);
            ctx!.lineTo(b.x, b.y);
            ctx!.stroke();
          }
        }
      }

      // Stars — each one twinkles on its own phase + speed.
      for (const p of particles) {
        const tw = 0.55 + 0.35 * Math.sin(p.phase + t * p.speed);
        ctx!.fillStyle = `rgba(255, 85, 68, ${tw})`;
        ctx!.beginPath();
        ctx!.arc(p.x, p.y, p.r, 0, Math.PI * 2);
        ctx!.fill();
      }

      raf = requestAnimationFrame(frame);
    }

    function onVisibility() {
      if (document.hidden) {
        cancelAnimationFrame(raf);
      } else if (!reduced) {
        t0 = 0;
        raf = requestAnimationFrame(frame);
      }
    }

    resize();

    if (reduced) {
      drawStatic();
      window.addEventListener('resize', resize);
      return () => window.removeEventListener('resize', resize);
    }

    raf = requestAnimationFrame(frame);
    window.addEventListener('resize', resize);
    document.addEventListener('visibilitychange', onVisibility);

    return () => {
      cancelAnimationFrame(raf);
      window.removeEventListener('resize', resize);
      document.removeEventListener('visibilitychange', onVisibility);
    };
  });
</script>

<section class="login">
  <canvas bind:this={canvas} class="constellation" aria-hidden="true"></canvas>

  <p class="signal" aria-hidden="true">
    <span class="signal-dot"></span>
    <span class="signal-text">console online · awaiting credentials</span>
  </p>

  <article class="card" aria-labelledby="login-title">
    <span class="bracket bracket-tl"></span>
    <span class="bracket bracket-tr"></span>
    <span class="bracket bracket-bl"></span>
    <span class="bracket bracket-br"></span>

    <header class="card-header">
      <div class="logo-halo">
        <span class="halo-ring" aria-hidden="true"></span>
        <Logo size={40} />
      </div>
      <h1 id="login-title" class="title heading" aria-label="Welcome to pgBelayCrew">
        <span class="t-pg">pg</span><span class="t-belay">Belay</span><span class="t-crew"
          >Crew</span
        ><span class="t-cursor" aria-hidden="true"></span>
      </h1>
      <p class="hook">
        A control plane for PostgreSQL backups —
        <span class="hook-em">measurable</span>,
        <span class="hook-em">repeatable</span>,
        <span class="hook-em">auditable</span>.
      </p>
    </header>

    <div class="cta">
      <Button variant="primary" fullWidth on:click={ssoLogin}>Sign in with SSO</Button>
    </div>

    <footer class="stats" aria-label="Product capabilities">
      <span class="stat">Backup</span>
      <span class="stat-sep" aria-hidden="true"></span>
      <span class="stat">Verification</span>
      <span class="stat-sep" aria-hidden="true"></span>
      <span class="stat">Restore</span>
    </footer>
  </article>

  <p class="meta">
    &ldquo;There are two kinds of sysadmins: those who test backups, and those who will.&rdquo;
  </p>
</section>

<style>
  :global(body) {
    /* Keep the underlying grid; we layer atmospherics on top of it. */
    background-image:
      linear-gradient(var(--bg-grid) 1px, transparent 1px),
      linear-gradient(90deg, var(--bg-grid) 1px, transparent 1px);
  }

  .login {
    position: relative;
    min-height: 100vh;
    width: 100%;
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    gap: 24px;
    padding: 48px 24px;
    overflow: hidden;
    isolation: isolate;
  }

  /* --- Constellation backdrop ----------------------------------------- */
  .constellation {
    position: absolute;
    inset: 0;
    width: 100%;
    height: 100%;
    z-index: -1;
    pointer-events: none;
    /* The canvas itself is transparent — the body grid shows through. A
       very faint coral wash sits underneath the points to give the
       constellation a glowing seabed. */
    background: radial-gradient(ellipse at 50% 50%, rgba(255, 85, 68, 0.06) 0%, transparent 70%);
  }

  /* --- Status signal -------------------------------------------------- */
  .signal {
    margin: 0;
    display: inline-flex;
    align-items: center;
    gap: 8px;
    padding: 6px 12px;
    background: rgba(34, 197, 94, 0.06);
    border: 1px solid rgba(34, 197, 94, 0.25);
    border-radius: 999px;
    font-family: var(--font-mono);
    font-size: 10px;
    letter-spacing: 0.08em;
    text-transform: uppercase;
    color: var(--success);
    animation: fade-up 600ms var(--transition-zerobyte) both;
  }
  .signal-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--success);
    box-shadow: 0 0 8px var(--success);
    animation: pulse-dot 1.6s ease-in-out infinite;
  }

  /* --- Card with bracket frame ---------------------------------------- */
  .card {
    position: relative;
    width: 100%;
    max-width: 460px;
    padding: 48px 40px 32px;
    background: linear-gradient(180deg, rgba(22, 22, 22, 0.78), rgba(17, 17, 17, 0.92));
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-default);
    backdrop-filter: blur(8px);
    -webkit-backdrop-filter: blur(8px);
    box-shadow:
      0 1px 0 rgba(255, 255, 255, 0.03) inset,
      0 30px 80px -20px rgba(255, 85, 68, 0.07),
      0 0 0 1px rgba(255, 85, 68, 0.02);
    animation: fade-up 700ms var(--transition-zerobyte) 80ms both;
  }
  .bracket {
    position: absolute;
    width: 18px;
    height: 18px;
    border: 1.5px solid var(--accent);
    pointer-events: none;
  }
  .bracket-tl {
    top: -1px;
    left: -1px;
    border-right: none;
    border-bottom: none;
  }
  .bracket-tr {
    top: -1px;
    right: -1px;
    border-left: none;
    border-bottom: none;
  }
  .bracket-bl {
    bottom: -1px;
    left: -1px;
    border-right: none;
    border-top: none;
  }
  .bracket-br {
    bottom: -1px;
    right: -1px;
    border-left: none;
    border-top: none;
  }

  /* --- Header --------------------------------------------------------- */
  .card-header {
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 16px;
    margin-bottom: 32px;
  }
  .logo-halo {
    position: relative;
    width: 64px;
    height: 64px;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    color: var(--accent);
    filter: drop-shadow(0 0 12px var(--accent-glow));
    animation: float 6s ease-in-out infinite;
  }
  .halo-ring {
    position: absolute;
    inset: 0;
    border-radius: 50%;
    border: 1px solid var(--accent);
    opacity: 0.3;
    animation: halo-pulse 2.4s ease-out infinite;
  }
  .title {
    margin: 0;
    font-family: var(--font-display);
    font-size: 32px;
    font-weight: 600;
    letter-spacing: -0.02em;
    display: inline-flex;
    align-items: baseline;
    line-height: 1;
  }
  .t-pg {
    color: var(--text-tertiary);
    font-weight: 500;
  }
  .t-belay {
    color: var(--text-primary);
  }
  .t-crew {
    color: var(--accent);
    text-shadow: 0 0 18px rgba(255, 85, 68, 0.6);
    animation: glow-breathe 3.2s ease-in-out infinite;
  }
  .t-cursor {
    display: inline-block;
    width: 10px;
    height: 22px;
    margin-left: 4px;
    background: var(--accent);
    transform: translateY(2px);
    animation: cursor-blink 1.05s steps(1) infinite;
  }
  .hook {
    margin: 0;
    text-align: center;
    color: var(--text-secondary);
    font-size: var(--text-sm);
    line-height: 1.6;
    max-width: 36ch;
  }
  .hook-em {
    color: var(--text-primary);
    font-weight: 500;
  }

  /* --- CTA ------------------------------------------------------------ */
  .cta {
    margin-bottom: 28px;
  }

  /* --- Stats row ------------------------------------------------------ */
  .stats {
    display: flex;
    align-items: center;
    justify-content: center;
    gap: 16px;
    padding-top: 20px;
    border-top: 1px dashed var(--border-default);
  }
  .stat {
    font-family: var(--font-mono);
    font-size: 11px;
    font-weight: 500;
    text-transform: uppercase;
    letter-spacing: 0.12em;
    color: var(--accent);
  }
  .stat-sep {
    width: 4px;
    height: 4px;
    border-radius: 50%;
    background: var(--border-strong);
  }

  /* --- Footer meta ---------------------------------------------------- */
  .meta {
    margin: 0;
    max-width: 44ch;
    text-align: center;
    font-family: var(--font-mono);
    font-size: 11px;
    font-style: italic;
    line-height: 1.5;
    color: var(--text-tertiary);
    animation: fade-up 800ms var(--transition-zerobyte) 240ms both;
  }

  /* --- Animations ----------------------------------------------------- */
  @keyframes fade-up {
    from {
      opacity: 0;
      transform: translateY(12px);
    }
    to {
      opacity: 1;
      transform: translateY(0);
    }
  }
  @keyframes glow-breathe {
    0%,
    100% {
      text-shadow: 0 0 14px rgba(255, 85, 68, 0.45);
    }
    50% {
      text-shadow: 0 0 24px rgba(255, 85, 68, 0.85);
    }
  }
  @keyframes cursor-blink {
    0%,
    50% {
      opacity: 1;
    }
    51%,
    100% {
      opacity: 0;
    }
  }
  @keyframes float {
    0%,
    100% {
      transform: translateY(0);
    }
    50% {
      transform: translateY(-3px);
    }
  }
  @keyframes halo-pulse {
    0% {
      transform: scale(0.85);
      opacity: 0.5;
    }
    100% {
      transform: scale(1.6);
      opacity: 0;
    }
  }

  @media (prefers-reduced-motion: reduce) {
    .signal-dot,
    .logo-halo,
    .halo-ring,
    .t-crew,
    .t-cursor,
    .signal,
    .card,
    .meta {
      animation: none !important;
    }
    .t-cursor {
      opacity: 1;
    }
  }

  @media (max-width: 520px) {
    .card {
      padding: 36px 24px 24px;
    }
    .title {
      font-size: 26px;
    }
    .t-cursor {
      width: 8px;
      height: 18px;
    }
    .stats {
      gap: 12px;
    }
  }
</style>
