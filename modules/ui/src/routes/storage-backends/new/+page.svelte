<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { goto } from '$app/navigation';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import Input from '$lib/components/Input.svelte';
  import Button from '$lib/components/Button.svelte';
  import { apiClient } from '$lib/api';
  import { storageCopy } from '$lib/copy/storage';
  import { toasts } from '$lib/stores/toasts';
  import type { StorageType, StorageProvider } from '$lib/domain';

  let name = '';
  let type: StorageType = 's3';
  let provider: StorageProvider = 'aws';
  let endpoint = 's3.amazonaws.com';
  let region = 'eu-west-1';
  let bucket = '';
  let accessKey = '';
  let secretKey = '';
  // Anonymous access: skip credentials altogether. Useful for public R2
  // buckets, MinIO with anonymous-allow policies, and read-only mirrors.
  let anonymous = false;
  let versioning = true;
  let objectLock = false;
  let saving = false;

  // S3-compatible providers we recognize. GCS / Azure pin their own provider.
  const s3Providers: { value: StorageProvider; label: string }[] = [
    { value: 'aws', label: 'AWS S3' },
    { value: 'scaleway', label: 'Scaleway Object Storage' },
    { value: 'ovh', label: 'OVHcloud Object Storage' },
    { value: 'minio', label: 'MinIO (self-hosted)' },
    { value: 'cloudflare-r2', label: 'Cloudflare R2' },
    { value: 'other', label: 'Other S3-compatible' },
  ];

  // Force `provider` to follow `type` when the user switches between S3 / GCS / Azure.
  $: if (type === 'gcs' && provider !== 'gcp') provider = 'gcp';
  $: if (type === 'azure' && provider !== 'azure') provider = 'azure';
  $: if (type === 's3' && (provider === 'gcp' || provider === 'azure')) provider = 'aws';

  async function submit() {
    if (!name || !bucket) {
      toasts.error('Name and bucket are required');
      return;
    }
    if (!anonymous && (!accessKey || !secretKey)) {
      toasts.error('Access key and secret key are required');
      return;
    }
    saving = true;
    try {
      const created = await apiClient.storageBackends.create({
        name,
        type,
        provider,
        endpoint,
        region,
        bucket,
        versioning,
        objectLock,
        accessKey: anonymous ? '' : accessKey,
        secretKey: anonymous ? '' : secretKey,
      });
      toasts.success(`Storage backend ${created.name} created`);
      goto(`/storage-backends/${created.id}`);
    } catch (e) {
      toasts.error((e as Error).message ?? 'Create failed');
    } finally {
      saving = false;
    }
  }
</script>

<section class="new" style="padding-top: 16px;">
  <h2 class="heading text-xl">{storageCopy.list.create}</h2>
  <BracketFrame padding="lg">
    <div class="form">
      <Input bind:value={name} label="Name" placeholder="my-bucket" />
      <label class="row">
        <span class="text-xs text-text-secondary">{storageCopy.fields.type}</span>
        <select bind:value={type}>
          <option value="s3">S3-compatible</option>
          <option value="gcs">GCS</option>
          <option value="azure">Azure</option>
        </select>
      </label>
      {#if type === 's3'}
        <label class="row">
          <span class="text-xs text-text-secondary">{storageCopy.fields.provider}</span>
          <select bind:value={provider}>
            {#each s3Providers as p (p.value)}
              <option value={p.value}>{p.label}</option>
            {/each}
          </select>
        </label>
      {/if}
      <Input bind:value={endpoint} label={storageCopy.fields.endpoint} />
      <Input bind:value={region} label={storageCopy.fields.region} />
      <Input bind:value={bucket} label={storageCopy.fields.bucket} />
      <label class="toggle">
        <input type="checkbox" bind:checked={anonymous} />
        Anonymous access (no credentials)
      </label>
      {#if !anonymous}
        <Input
          bind:value={accessKey}
          label="Access key"
          placeholder={type === 's3' ? 'AKIA…' : 'service-account-id'}
          autocomplete="off"
        />
        <Input
          bind:value={secretKey}
          label="Secret key"
          type="password"
          placeholder="••••••••"
          autocomplete="new-password"
        />
      {/if}
      <label class="toggle"
        ><input type="checkbox" bind:checked={versioning} /> {storageCopy.fields.versioning}</label
      >
      <label class="toggle"
        ><input type="checkbox" bind:checked={objectLock} /> {storageCopy.fields.objectLock}</label
      >
      <div class="actions">
        <Button variant="secondary" on:click={() => history.back()}>Cancel</Button>
        <Button variant="primary" loading={saving} on:click={submit}>Create</Button>
      </div>
    </div>
  </BracketFrame>
</section>

<style>
  .new {
    max-width: 720px;
    display: flex;
    flex-direction: column;
    gap: 12px;
  }
  .form {
    display: flex;
    flex-direction: column;
    gap: 12px;
  }
  .row {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  select {
    background: var(--bg-surface);
    border: 1px solid var(--border-default);
    color: var(--text-primary);
    padding: 8px 12px;
    border-radius: var(--radius-default);
    font-family: var(--font-mono);
    font-size: var(--text-base);
  }
  .toggle {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    font-size: var(--text-sm);
  }
  .actions {
    display: flex;
    justify-content: flex-end;
    gap: 8px;
  }
</style>
