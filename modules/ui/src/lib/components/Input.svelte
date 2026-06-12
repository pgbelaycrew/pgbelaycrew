<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import X from 'lucide-svelte/icons/x';
  import { iconRegistry } from './icons';

  export let value: string | number = '';
  export let type: 'text' | 'email' | 'password' | 'number' | 'search' | 'url' = 'text';
  export let ariaLabel: string | undefined = undefined;
  export let placeholder: string = '';
  export let label: string | undefined = undefined;
  export let helpText: string | undefined = undefined;
  export let error: string | undefined = undefined;
  export let disabled: boolean = false;
  export let required: boolean = false;
  export let iconLeft: string | undefined = undefined;
  export let clearable: boolean = false;
  export let id: string | undefined = undefined;
  export let name: string | undefined = undefined;
  export let autocomplete: string | undefined = undefined;
  export let monospace: boolean = true;

  let internalId = id ?? `in-${Math.random().toString(36).slice(2, 9)}`;
  $: helpId = `${internalId}-help`;

  $: LeftIcon = iconLeft ? (iconRegistry[iconLeft] ?? null) : null;

  function clear() {
    value = '';
  }

  function handleInput(e: Event) {
    const t = e.currentTarget as HTMLInputElement | null;
    if (!t) return;
    if (type === 'number') {
      value = t.value === '' ? '' : Number(t.value);
    } else {
      value = t.value;
    }
  }
</script>

<div class="field">
  {#if label}
    <label class="field-label tracking-label text-xs text-text-secondary" for={internalId}>
      {label}{required ? ' *' : ''}
    </label>
  {/if}
  <div class="input-shell" class:has-error={!!error}>
    {#if LeftIcon}
      <span class="input-icon-left"
        ><svelte:component this={LeftIcon} size={14} strokeWidth={1.5} /></span
      >
    {/if}
    <input
      id={internalId}
      class="input"
      class:mono={monospace}
      class:has-icon-left={!!LeftIcon}
      {type}
      {name}
      {placeholder}
      {disabled}
      {required}
      autocomplete={autocomplete ?? null}
      aria-invalid={!!error}
      aria-required={required}
      aria-label={ariaLabel}
      aria-describedby={helpText || error ? helpId : undefined}
      {value}
      on:input={handleInput}
      on:change
      on:blur
      on:focus
      on:keydown
    />
    {#if clearable && value}
      <button type="button" class="input-clear" on:click={clear} aria-label="Clear" tabindex="-1">
        <X size={14} strokeWidth={1.5} />
      </button>
    {/if}
  </div>
  {#if error}
    <p id={helpId} class="field-help text-xs text-danger" role="alert">{error}</p>
  {:else if helpText}
    <p id={helpId} class="field-help text-xs text-text-tertiary">{helpText}</p>
  {/if}
</div>

<style>
  .field {
    display: flex;
    flex-direction: column;
    gap: 4px;
    width: 100%;
  }
  .field-label {
    font-weight: 500;
  }
  .input-shell {
    position: relative;
    display: flex;
    align-items: center;
  }
  .input {
    flex: 1;
    background: var(--bg-surface);
    border: 1px solid var(--border-default);
    color: var(--text-primary);
    font-size: var(--text-base);
    padding: 8px 12px;
    border-radius: var(--radius-default);
    transition:
      border-color 120ms var(--transition-zerobyte),
      box-shadow 120ms var(--transition-zerobyte);
    outline: none;
    width: 100%;
  }
  .input.mono {
    font-family: var(--font-mono);
  }
  .input.has-icon-left {
    padding-left: 32px;
  }
  .input:focus {
    border-color: var(--accent);
    box-shadow: 0 0 0 3px var(--accent-glow);
  }
  .has-error .input,
  .has-error .input:focus {
    border-color: var(--danger);
    box-shadow: 0 0 0 3px rgba(239, 68, 68, 0.15);
  }
  .input:disabled {
    opacity: 0.5;
    cursor: not-allowed;
  }
  .input-icon-left {
    position: absolute;
    left: 10px;
    color: var(--text-tertiary);
    display: inline-flex;
    pointer-events: none;
  }
  .input-clear {
    position: absolute;
    right: 8px;
    background: transparent;
    border: 0;
    color: var(--text-tertiary);
    cursor: pointer;
    padding: 4px;
    display: inline-flex;
    border-radius: var(--radius-sm);
  }
  .input-clear:hover {
    color: var(--text-primary);
    background: var(--bg-surface-2);
  }
</style>
