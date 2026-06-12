<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<script lang="ts">
  import { page } from '$app/stores';
  import { goto } from '$app/navigation';
  import BracketFrame from '$lib/components/BracketFrame.svelte';
  import Section from '$lib/components/Section.svelte';
  import TechBadge from '$lib/components/TechBadge.svelte';
  import StatusDot from '$lib/components/StatusDot.svelte';
  import Button from '$lib/components/Button.svelte';
  import Modal from '$lib/components/Modal.svelte';
  import { apiClient } from '$lib/api';
  import { canDo } from '$lib/auth/rbac';
  import { storageCopy } from '$lib/copy/storage';
  import { toasts } from '$lib/stores/toasts';
  import { formatDate, formatBytes } from '$lib/format';
  import type { StorageBackend, Cluster, LibsodiumKeyMeta } from '$lib/domain';
  import type { S3ListResult } from '$lib/api/http-client';
  import ChevronRight from 'lucide-svelte/icons/chevron-right';
  import FolderClosed from 'lucide-svelte/icons/folder-closed';
  import FileIcon from 'lucide-svelte/icons/file';

  $: id = $page.params.id ?? '';
  let backend: StorageBackend | null = null;
  let testing = false;
  let testResult: {
    headOk: boolean;
    putOk: boolean;
    versioningOff: boolean;
    objectLockOff: boolean;
    latencyMs: number;
  } | null = null;

  // Map of cluster id → name, fetched alongside the backend so the
  // "Clusters using this backend" list can render real names rather than
  // raw UUIDs. Refreshed on every navigation since clusters can be
  // renamed independently of the backend.
  let clusterNames = new Map<string, string>();
  // Libsodium key state — null while loading; null after load means
  // "no key configured" (backend returned 404). Backups against this
  // bucket are unencrypted until the operator generates one.
  let libsodiumKey: LibsodiumKeyMeta | null = null;
  let libsodiumBusy = false;
  let libsodiumGenerateOpen = false;
  let libsodiumDeleteOpen = false;
  async function load() {
    const [b, clusters, key] = await Promise.all([
      apiClient.storageBackends.get(id),
      apiClient.clusters.list().catch(() => [] as Cluster[]),
      apiClient.storageBackends.getLibsodiumKey(id).catch(() => null),
    ]);
    backend = b;
    clusterNames = new Map(clusters.map((c) => [c.id, c.name]));
    libsodiumKey = key;
  }
  async function generateLibsodiumKey() {
    libsodiumBusy = true;
    try {
      libsodiumKey = await apiClient.storageBackends.generateLibsodiumKey(id);
      toasts.success(
        libsodiumKey.rotatedAt
          ? 'Libsodium key rotated — previous backups are now unrestorable from the console.'
          : 'Libsodium key generated. Encryption is now active for backups on policies that enable it.',
      );
    } catch (e) {
      toasts.error((e as Error)?.message ?? 'Key generation failed');
    } finally {
      libsodiumBusy = false;
      libsodiumGenerateOpen = false;
    }
  }
  async function deleteLibsodiumKey() {
    libsodiumBusy = true;
    try {
      await apiClient.storageBackends.deleteLibsodiumKey(id);
      libsodiumKey = null;
      toasts.success('Libsodium key removed. New backups will not be encrypted.');
    } catch (e) {
      toasts.error((e as Error)?.message ?? 'Key removal failed');
    } finally {
      libsodiumBusy = false;
      libsodiumDeleteOpen = false;
    }
  }
  // [M2] `$: if (id) load()` already runs on mount and on id changes; the
  // separate onMount(load) just double-fetched on entry.
  $: if (id) load();

  async function test() {
    testing = true;
    testResult = await apiClient.storageBackends.testConnection(id);
    testing = false;
    toasts.success('Connection test complete');
  }

  // ---- Delete -----------------------------------------------------------
  // The backend refuses if any cluster still references the row (returns
  // ok:false with a reason). We pre-disable the button when the local
  // copy already shows attached clusters, but still surface the server's
  // reason as the source of truth in case state is stale.
  let deleteOpen = false;
  let deleteBusy = false;
  $: hasAttachedClusters = (backend?.clustersUsing?.length ?? 0) > 0;

  async function confirmDelete() {
    if (!backend) return;
    deleteBusy = true;
    const r = await apiClient.storageBackends.delete(id);
    deleteBusy = false;
    if (!r.ok) {
      toasts.error(r.reason ?? 'Delete failed');
      return;
    }
    deleteOpen = false;
    toasts.success(`Storage backend ${backend.name} deleted`);
    goto('/storage-backends');
  }

  // ---- Bucket explorer --------------------------------------------------
  // Lists the bucket using S3 ListObjectsV2 with `delimiter=/`. Folders =
  // commonPrefixes; clicking one drills in by setting `prefix`. Crumbs let
  // the operator jump back to any ancestor. Read-only — no upload/delete.
  //
  // Pagination: S3 only supports a forward continuation token, so we keep
  // a stack of tokens we've used so "Prev" can re-issue the request that
  // led to the current page. The empty-string sentinel (`''`) at the
  // bottom of the stack represents page 1 (no token).
  let listing: S3ListResult | null = null;
  let listLoading = false;
  let listError: string | null = null;
  let prefix = '';
  let tokenStack: string[] = [''];
  $: pageIndex = tokenStack.length - 1;
  $: hasPrev = tokenStack.length > 1;
  $: hasNext = !!listing?.isTruncated && !!listing?.nextContinuationToken;

  async function loadObjects(token = '') {
    listLoading = true;
    listError = null;
    try {
      listing = await apiClient.storageBackends.listObjects(id, { prefix, token });
    } catch (e) {
      listError = (e as Error).message ?? String(e);
      listing = null;
    } finally {
      listLoading = false;
    }
  }

  function openPrefix(p: string) {
    prefix = p;
    tokenStack = [''];
    void loadObjects();
  }
  function navigateToCrumb(idx: number) {
    const parts = prefix.replace(/\/$/, '').split('/').filter(Boolean);
    prefix = idx < 0 ? '' : parts.slice(0, idx + 1).join('/') + '/';
    tokenStack = [''];
    void loadObjects();
  }
  function nextPage() {
    if (!listing?.nextContinuationToken) return;
    tokenStack = [...tokenStack, listing.nextContinuationToken];
    void loadObjects(listing.nextContinuationToken);
  }
  function prevPage() {
    if (tokenStack.length <= 1) return;
    tokenStack = tokenStack.slice(0, -1);
    const t = tokenStack[tokenStack.length - 1] ?? '';
    void loadObjects(t);
  }

  $: crumbs = prefix ? prefix.replace(/\/$/, '').split('/').filter(Boolean) : [];
  // Reset + reload when the backend id changes; without resetting prefix,
  // navigation between two backends would carry a stale folder path.
  let lastLoadedId = '';
  $: if (id && id !== lastLoadedId && backend?.type === 's3') {
    lastLoadedId = id;
    prefix = '';
    tokenStack = [''];
    listing = null;
    void loadObjects();
  }

  function leafName(key: string): string {
    const trimmed = key.replace(/\/$/, '');
    const i = trimmed.lastIndexOf('/');
    return i >= 0 ? trimmed.slice(i + 1) + (key.endsWith('/') ? '/' : '') : trimmed;
  }
</script>

{#if backend}
  <section class="detail" style="padding-top: 16px;">
    <header class="head">
      <h2 class="title text-accent">{backend.name}</h2>
      <StatusDot
        status={backend.status === 'connected'
          ? 'online'
          : backend.status === 'degraded'
            ? 'warning'
            : 'error'}
        label={backend.status}
      />
      <span class="head-spacer"></span>
      {#if canDo('storage.delete')}
        <Button
          variant="danger"
          iconLeft="trash-2"
          disabled={hasAttachedClusters}
          ariaLabel={hasAttachedClusters
            ? 'Detach all clusters before deleting this backend'
            : 'Delete backend'}
          on:click={() => (deleteOpen = true)}
        >
          Delete
        </Button>
      {/if}
    </header>

    <Section title="Connection">
      <BracketFrame>
        <dl class="kv">
          <dt>{storageCopy.fields.type}</dt>
          <dd><TechBadge value={backend.type} /></dd>
          <dt>{storageCopy.fields.provider}</dt>
          <dd><TechBadge value={backend.provider} /></dd>
          <dt>{storageCopy.fields.endpoint}</dt>
          <dd>{backend.endpoint}</dd>
          <dt>{storageCopy.fields.region}</dt>
          <dd>{backend.region}</dd>
          <dt>{storageCopy.fields.bucket}</dt>
          <dd><TechBadge value={backend.bucket} /></dd>
          <dt>{storageCopy.fields.lastChecked}</dt>
          <dd class="text-text-tertiary">{formatDate(backend.lastCheckedAt, 'datetime')}</dd>
        </dl>
        {#if canDo('storage.test')}
          <div class="actions">
            <Button variant="secondary" loading={testing} on:click={test}
              >{storageCopy.test.label}</Button
            >
          </div>
        {/if}
      </BracketFrame>
    </Section>

    {#if testResult}
      <Section title="Test result">
        <BracketFrame>
          <ul class="checks">
            <li>{testResult.headOk ? '✓' : '✗'} {storageCopy.test.headOk}</li>
            <li>{testResult.putOk ? '✓' : '✗'} {storageCopy.test.putOk}</li>
            <li class={testResult.versioningOff ? 'warn' : ''}>
              {testResult.versioningOff ? '⚠' : '✓'}
              {testResult.versioningOff
                ? storageCopy.test.versioningOff
                : storageCopy.test.versioningOn}
            </li>
            <li class={testResult.objectLockOff ? 'warn' : ''}>
              {testResult.objectLockOff ? '⚠' : '✓'}
              {testResult.objectLockOff
                ? storageCopy.test.objectLockOff
                : storageCopy.test.objectLockOn}
            </li>
            <li>latency {testResult.latencyMs} ms</li>
          </ul>
        </BracketFrame>
      </Section>
    {/if}

    <Section title="Backup encryption (libsodium)">
      <BracketFrame>
        {#if libsodiumKey}
          <dl class="kv">
            <dt>Status</dt>
            <dd>✓ Encryption key configured</dd>
            <dt>Fingerprint</dt>
            <dd class="text-text-tertiary" style="font-family: var(--font-mono);">
              {libsodiumKey.fingerprint.slice(0, 16)}…
            </dd>
            <dt>Set</dt>
            <dd class="text-text-tertiary">{formatDate(libsodiumKey.createdAt, 'datetime')}</dd>
            {#if libsodiumKey.rotatedAt}
              <dt>Last rotated</dt>
              <dd class="text-text-tertiary">{formatDate(libsodiumKey.rotatedAt, 'datetime')}</dd>
            {/if}
          </dl>
          <p class="text-sm text-text-tertiary" style="margin-top: 0.75rem;">
            Backups taken under this key are encrypted at rest in the bucket. Policies with
            <code>encryption=true</code> will use it on their next push.
          </p>
          <div class="actions">
            <Button
              variant="secondary"
              loading={libsodiumBusy}
              on:click={() => (libsodiumGenerateOpen = true)}
            >
              Rotate key
            </Button>
            <Button
              variant="danger"
              loading={libsodiumBusy}
              on:click={() => (libsodiumDeleteOpen = true)}
            >
              Remove key
            </Button>
          </div>
        {:else}
          <p>
            No encryption key configured for this bucket. Backups are stored unencrypted unless the
            bucket itself enforces server-side encryption.
          </p>
          <p class="text-sm text-text-tertiary" style="margin-top: 0.5rem;">
            Generate a 32-byte libsodium key here. The console seals it under the master key and
            pushes it to agents whenever a policy with <code>encryption=true</code> is applied.
          </p>
          <div class="actions">
            <Button
              variant="primary"
              loading={libsodiumBusy}
              on:click={() => (libsodiumGenerateOpen = true)}
            >
              Generate libsodium key
            </Button>
          </div>
        {/if}
      </BracketFrame>
    </Section>

    <Section title="Clusters using this backend">
      <BracketFrame>
        <ul class="clusters">
          {#each backend.clustersUsing as cid (cid)}
            <li>
              <a href={`/clusters/${cid}`} class="text-accent">
                {clusterNames.get(cid) ?? cid}
              </a>
            </li>
          {:else}
            <li class="text-text-tertiary">No clusters</li>
          {/each}
        </ul>
      </BracketFrame>
    </Section>

    {#if backend.type === 's3'}
      <Section title="Bucket explorer">
        <BracketFrame>
          <nav class="crumbs" aria-label="Bucket path">
            <button type="button" class="crumb root" on:click={() => navigateToCrumb(-1)}>
              {backend.bucket}
            </button>
            {#each crumbs as part, i (i)}
              <ChevronRight size={12} class="crumb-sep" />
              <button type="button" class="crumb" on:click={() => navigateToCrumb(i)}>{part}</button
              >
            {/each}
          </nav>

          {#if listLoading}
            <p class="text-sm text-text-tertiary">Loading objects…</p>
          {:else if listError}
            <p class="text-sm text-danger">{listError}</p>
            <div class="actions">
              <Button variant="secondary" size="sm" on:click={() => loadObjects()}>Retry</Button>
            </div>
          {:else if listing}
            {#if listing.commonPrefixes.length === 0 && listing.objects.length === 0}
              <p class="text-sm text-text-tertiary">No objects under this prefix.</p>
            {:else}
              <table class="explorer">
                <thead>
                  <tr>
                    <th>Name</th>
                    <th class="num">Size</th>
                    <th>Last modified</th>
                  </tr>
                </thead>
                <tbody>
                  {#each listing.commonPrefixes as cp (cp)}
                    <tr class="row folder" on:click={() => openPrefix(cp)}>
                      <td class="name">
                        <FolderClosed size={14} strokeWidth={1.5} />
                        <span>{leafName(cp)}</span>
                      </td>
                      <td class="num text-text-tertiary">—</td>
                      <td class="text-text-tertiary">—</td>
                    </tr>
                  {/each}
                  {#each listing.objects as o (o.key)}
                    <tr class="row">
                      <td class="name">
                        <FileIcon size={14} strokeWidth={1.5} />
                        <span class="key">{leafName(o.key)}</span>
                      </td>
                      <td class="num">{formatBytes(o.size)}</td>
                      <td>{formatDate(o.lastModified, 'datetime')}</td>
                    </tr>
                  {/each}
                </tbody>
              </table>
              <div class="pager">
                <span class="pager-meta text-xs text-text-tertiary">
                  {listing.keyCount} entries · page {pageIndex + 1}
                </span>
                <div class="pager-actions">
                  <Button
                    variant="secondary"
                    size="sm"
                    disabled={!hasPrev || listLoading}
                    on:click={prevPage}
                  >
                    ← Prev
                  </Button>
                  <Button
                    variant="secondary"
                    size="sm"
                    disabled={!hasNext || listLoading}
                    on:click={nextPage}
                  >
                    Next →
                  </Button>
                </div>
              </div>
            {/if}
          {/if}
        </BracketFrame>
      </Section>
    {/if}
  </section>

  <Modal
    bind:open={deleteOpen}
    title="Delete storage backend?"
    variant="destructive"
    loading={deleteBusy}
    confirmText="Delete backend"
    cancelText="Keep it"
    onConfirm={confirmDelete}
  >
    <p class="text-sm text-text-secondary">
      This soft-deletes <strong class="text-accent">{backend.name}</strong>
      ({backend.bucket}). Stored credentials are dropped. Existing backups in the bucket are not
      touched.
    </p>
    {#if hasAttachedClusters}
      <p class="text-sm text-warning">
        ⚠ {backend.clustersUsing.length} cluster(s) still reference this backend — the API will refuse
        the delete.
      </p>
    {/if}
    <p class="text-xs text-text-tertiary">This action cannot be undone.</p>
  </Modal>

  <Modal
    bind:open={libsodiumGenerateOpen}
    title={libsodiumKey ? 'Rotate libsodium key?' : 'Generate libsodium key?'}
    variant={libsodiumKey ? 'destructive' : 'neutral'}
    loading={libsodiumBusy}
    confirmText={libsodiumKey ? 'Rotate key' : 'Generate key'}
    cancelText="Cancel"
    onConfirm={generateLibsodiumKey}
  >
    {#if libsodiumKey}
      <p class="text-sm text-text-secondary">
        Rotating replaces the key on this bucket with a fresh 32 random bytes. Backups taken under
        the previous key become <strong class="text-warning">unrestorable</strong> through this console
        — wal-g restore requires the original key bytes, and the old key is overwritten in place.
      </p>
      <p class="text-sm text-warning">
        ⚠ Keep an off-band copy of the current key if you need access to historical backups after
        this rotation.
      </p>
    {:else}
      <p class="text-sm text-text-secondary">
        Generates a fresh 32-byte libsodium key, seals it under the master key, and persists it on
        this storage backend. The agent receives it on the next policy push whose
        <code>encryption</code> flag is on.
      </p>
    {/if}
  </Modal>

  <Modal
    bind:open={libsodiumDeleteOpen}
    title="Remove libsodium key?"
    variant="destructive"
    loading={libsodiumBusy}
    confirmText="Remove key"
    cancelText="Keep it"
    onConfirm={deleteLibsodiumKey}
  >
    <p class="text-sm text-text-secondary">
      Removes the encryption key from this storage backend. Any policy still set with
      <code>encryption=true</code> will fail at wal-g invocation (<em
        >encryption is enabled but no key</em
      >) until either a new key is generated or the policy flag is cleared.
    </p>
    <p class="text-sm text-warning">
      ⚠ Existing encrypted backups in this bucket remain readable only with the key you are about to
      delete. Make sure you have an off-band copy if you might need them.
    </p>
  </Modal>
{/if}

<style>
  .detail {
    display: flex;
    flex-direction: column;
    gap: 16px;
  }
  .head {
    display: flex;
    align-items: center;
    gap: 12px;
  }
  .head-spacer {
    flex: 1;
  }
  .title {
    margin: 0;
    font-size: var(--text-xl);
  }
  .kv {
    display: grid;
    grid-template-columns: 160px 1fr;
    gap: 6px 12px;
    margin: 0 0 12px;
    font-size: var(--text-sm);
  }
  .kv dt {
    color: var(--text-tertiary);
  }
  .kv dd {
    margin: 0;
    color: var(--text-primary);
  }
  .actions {
    display: flex;
    gap: 8px;
    justify-content: flex-end;
  }
  .checks {
    list-style: none;
    margin: 0;
    padding: 0;
    font-family: var(--font-mono);
    font-size: var(--text-sm);
  }
  .checks li {
    padding: 4px 0;
  }
  .checks li.warn {
    color: var(--warning);
  }
  .clusters {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .crumbs {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 4px;
    padding-bottom: 10px;
    margin-bottom: 10px;
    border-bottom: 1px solid var(--border-subtle);
    font-size: var(--text-sm);
  }
  .crumb {
    background: transparent;
    border: 0;
    color: var(--text-secondary);
    font-family: var(--font-mono);
    font-size: var(--text-sm);
    cursor: pointer;
    padding: 2px 6px;
    border-radius: var(--radius-sm);
  }
  .crumb:hover {
    color: var(--accent);
    background: rgba(255, 85, 68, 0.05);
  }
  .crumb.root {
    color: var(--text-primary);
  }
  :global(.crumb-sep) {
    color: var(--text-tertiary);
  }
  .explorer {
    width: 100%;
    border-collapse: collapse;
    font-size: var(--text-sm);
  }
  .explorer th,
  .explorer td {
    padding: 6px 10px;
    border-bottom: 1px solid var(--border-subtle);
    text-align: left;
  }
  .explorer th {
    color: var(--text-tertiary);
    font-weight: 500;
    font-size: var(--text-xs);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .explorer th.num,
  .explorer td.num {
    text-align: right;
    font-family: var(--font-mono);
  }
  .explorer .row.folder {
    cursor: pointer;
  }
  .explorer .row.folder:hover {
    background: var(--bg-surface-2);
  }
  .explorer .row.folder .name {
    color: var(--text-primary);
  }
  .explorer .name {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    color: var(--text-secondary);
  }
  .explorer .key {
    font-family: var(--font-mono);
    font-size: var(--text-xs);
    word-break: break-all;
  }
  .pager {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 12px;
    margin-top: 10px;
  }
  .pager-actions {
    display: flex;
    gap: 8px;
  }
</style>
