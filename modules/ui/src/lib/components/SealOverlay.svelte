<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<!--
  Full-screen overlay rendered when the seal store reports
  `uninitialized` or `sealed`. Sits in the root layout above every
  other surface so the operator can never reach a workflow that would
  fail behind the scenes due to a sealed master key.

  - uninitialized: first-boot init flow. Operator chooses a password
    twice; backend generates a fresh master key and wraps it.
  - sealed: post-restart unseal flow. Operator types the existing
    password; backend unwraps every non-purged master_keys row.
-->
<script lang="ts">
  import { sealStore, sealOverlay, seal } from '$lib/stores/seal';
  import { session } from '$lib/auth/session';
  import { ApiError } from '$lib/api';
  import { browser } from '$app/environment';
  import Button from './Button.svelte';
  import Input from './Input.svelte';
  import Logo from './Logo.svelte';
  import TriangleAlert from 'lucide-svelte/icons/triangle-alert';

  let password = '';
  let confirm = '';
  let busy = false;
  let error = '';

  $: state = $sealStore.status.state;
  $: needsConfirm = state === 'uninitialized';
  // Even if the system is sealed we don't render this overlay until the
  // operator is logged in (otherwise the unseal POST would 401 anyway).
  // The /login route is the SPA's escape hatch.
  $: show = $sealOverlay && !!$session;

  // extractErrorMessage walks every shape we plausibly catch — ApiError
  // (which carries the parsed RFC 7807 problem in `.problem`), generic
  // Error, or anything else fetch-related — and returns a non-empty
  // string. Falls back to a stable default so the alert is never blank.
  function extractErrorMessage(e: unknown, action: 'init' | 'unseal'): string {
    const fallback = action === 'init' ? 'Initialisation failed.' : 'Unseal failed.';
    if (e instanceof ApiError) {
      // Prefer `detail` (server's human-readable copy) over the
      // ApiError.message which can fall back to resp.statusText.
      const detail = e.problem?.detail;
      if (detail) return detail;
      if (e.message) return `${e.message} (${e.status})`;
      return `${fallback} (${e.status})`;
    }
    if (e instanceof Error && e.message) return e.message;
    return fallback;
  }

  async function submit() {
    error = '';
    if (!password) {
      error = 'Password is required.';
      return;
    }
    if (needsConfirm && password !== confirm) {
      error = 'Passwords do not match.';
      return;
    }
    busy = true;
    try {
      if (needsConfirm) {
        await seal.init(password);
      } else {
        await seal.unseal(password);
      }
      password = '';
      confirm = '';
      // Every route component fetched its data while the system was
      // sealed (every encrypted-data API call returned 503). The
      // seal-state poll closes the overlay correctly, but routes that
      // already mounted with empty payloads stay empty until something
      // else triggers a re-fetch. A full SPA reload is the simplest,
      // foolproof "everything is fresh now" — the just-typed password
      // already lives in the unsealed master key on the backend, so the
      // reloaded SPA boots straight into a working state.
      if (browser) {
        // Tiny defer so Svelte gets a tick to commit the busy=false
        // state before the page disappears (avoids a flash of an
        // already-disabled spinner button).
        setTimeout(() => location.reload(), 50);
      }
    } catch (e) {
      error = extractErrorMessage(e, needsConfirm ? 'init' : 'unseal');
      // Surface the raw error in the dev console so an operator who
      // reports "no UI feedback" still has something to grep.
      // eslint-disable-next-line no-console
      console.error('[seal] submit failed:', e);
    } finally {
      busy = false;
    }
  }
</script>

{#if show}
  <div class="overlay" role="dialog" aria-modal="true" aria-labelledby="seal-title">
    <div class="card">
      <header class="head">
        <Logo />
        <div>
          <h1 id="seal-title">
            {needsConfirm ? 'Initialise master password' : 'Console is sealed'}
          </h1>
          <p class="subtitle">
            {#if needsConfirm}
              Choose a password that wraps this deployment's master encryption key.
              <strong>Save it in your corporate password manager — there is no recovery.</strong>
            {:else}
              Enter the master password to unwrap the encryption key. Until then, encrypted-data
              routes return 503 and agent operations are unavailable.
            {/if}
          </p>
        </div>
      </header>

      <form on:submit|preventDefault={submit}>
        <Input
          type="password"
          label={needsConfirm ? 'New master password' : 'Master password'}
          autocomplete="new-password"
          monospace={false}
          bind:value={password}
          required
        />
        {#if needsConfirm}
          <Input
            type="password"
            label="Confirm password"
            autocomplete="new-password"
            monospace={false}
            bind:value={confirm}
            required
          />
        {/if}
        {#if error}
          <div class="alert" role="alert" aria-live="polite">
            <TriangleAlert size={16} strokeWidth={1.75} />
            <span>{error}</span>
          </div>
        {/if}
        <div class="footer">
          <Button type="submit" variant="primary" loading={busy}>
            {needsConfirm ? 'Initialise & unseal' : 'Unseal'}
          </Button>
        </div>
      </form>

      <footer class="foot">
        <span>State: <code>{state}</code></span>
        {#if state === 'uninitialized'}
          <span class="hint"
            >Once initialised, set up a second admin so future rotate/revoke can be approved.</span
          >
        {/if}
      </footer>
    </div>
  </div>
{/if}

<style>
  .overlay {
    position: fixed;
    inset: 0;
    background: rgba(0, 0, 0, 0.85);
    z-index: 9999;
    display: grid;
    place-items: center;
    backdrop-filter: blur(4px);
  }
  .card {
    width: min(560px, calc(100vw - 32px));
    background: var(--bg-surface-2);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    padding: 24px;
    display: flex;
    flex-direction: column;
    gap: 20px;
  }
  .head {
    display: flex;
    gap: 16px;
    align-items: flex-start;
  }
  h1 {
    margin: 0;
    font-size: var(--text-lg);
    font-weight: 500;
    color: var(--text-primary);
  }
  .subtitle {
    margin: 4px 0 0;
    color: var(--text-secondary);
    font-size: var(--text-base);
    line-height: 1.5;
  }
  form {
    display: flex;
    flex-direction: column;
    gap: 12px;
  }
  .footer {
    display: flex;
    justify-content: flex-end;
    gap: 8px;
  }
  .alert {
    display: flex;
    align-items: flex-start;
    gap: 8px;
    padding: 10px 12px;
    border: 1px solid var(--danger);
    border-radius: var(--radius-sm);
    background: rgba(239, 68, 68, 0.08);
    color: var(--danger);
    font-size: var(--text-sm);
    line-height: 1.4;
  }
  .alert :global(svg) {
    flex-shrink: 0;
    margin-top: 1px;
  }
  .foot {
    border-top: 1px solid var(--border-default);
    padding-top: 12px;
    color: var(--text-tertiary);
    font-size: var(--text-xs);
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  code {
    font-family: var(--font-mono);
    color: var(--text-secondary);
  }
  .hint {
    color: var(--text-tertiary);
  }
</style>
