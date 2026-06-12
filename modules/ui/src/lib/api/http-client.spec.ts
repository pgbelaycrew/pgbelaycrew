// SPDX-License-Identifier: AGPL-3.0-or-later
/**
 * Smoke tests for the HTTP-backed apiClient. We don't run a real backend in
 * unit tests; instead we stub `fetch` so each test asserts the client emits
 * the right request shape (URL, method, body) and unwraps responses
 * correctly.
 */
import { describe, it, expect, beforeEach, vi } from 'vitest';
import { apiClient } from './http-client';
import { unwrapPage, idem } from './http';

type FetchSig = (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;

const calls: { url: string; init: RequestInit | undefined }[] = [];

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function stubFetch(handler: (url: string, init?: RequestInit) => Response | Promise<Response>) {
  calls.length = 0;
  const fn: FetchSig = async (input, init) => {
    const url = typeof input === 'string' ? input : input.toString();
    calls.push({ url, init });
    return handler(url, init);
  };
  vi.stubGlobal('fetch', fn);
}

describe('http-client', () => {
  beforeEach(() => {
    calls.length = 0;
    vi.unstubAllGlobals();
  });

  it('clusters.list unwraps {data, next_cursor}', async () => {
    stubFetch((url) => {
      expect(url).toContain('/api/v1/clusters');
      return jsonResponse({ data: [{ id: 'cl-1', name: 'app' }], next_cursor: null });
    });
    const out = await apiClient.clusters.list();
    expect(out).toHaveLength(1);
    expect(out[0]?.id).toBe('cl-1');
  });

  it('clusters.create POSTs JSON', async () => {
    stubFetch((url, init) => {
      expect(url).toBe('/api/v1/clusters');
      expect(init?.method).toBe('POST');
      const body = JSON.parse(String(init?.body ?? ''));
      expect(body).toMatchObject({ name: 'new', criticality: 'high' });
      return jsonResponse({ id: 'cl-99', name: 'new', criticality: 'high' });
    });
    const c = await apiClient.clusters.create({
      name: 'new',
      description: '',
      criticality: 'high',
      rtoTargetSeconds: 600,
      rpoTargetSeconds: 60,
      storageBackendId: 'sb-1',
    });
    expect(c.id).toBe('cl-99');
  });

  it('clusters.get returns null on 404', async () => {
    stubFetch(() => new Response(null, { status: 404 }));
    expect(await apiClient.clusters.get('missing')).toBeNull();
  });

  it('storageBackends.testConnection translates probe shape', async () => {
    stubFetch((url, init) => {
      expect(url).toBe('/api/v1/storage-backends/sb-1/probe');
      expect(init?.method).toBe('POST');
      return jsonResponse({
        status: 'connected',
        latencyMs: 42,
        versioning: true,
        objectLock: false,
      });
    });
    const r = await apiClient.storageBackends.testConnection('sb-1');
    expect(r).toMatchObject({
      headOk: true,
      putOk: true,
      latencyMs: 42,
      versioningOff: false,
      objectLockOff: true,
    });
  });

  it('compliance.waiveGap routes through the gap → control → waiver call', async () => {
    let step = 0;
    stubFetch((url, init) => {
      step++;
      if (step === 1) {
        expect(url).toContain('/compliance/gaps');
        return jsonResponse({ data: [{ id: 'g-1', controlId: 'SOC2-CC7.5' }] });
      }
      expect(url).toBe('/api/v1/compliance/controls/SOC2-CC7.5/waiver');
      expect(init?.method).toBe('POST');
      const body = JSON.parse(String(init?.body ?? ''));
      expect(body.reason).toBe('quarter freeze');
      expect(body.expiresAt).toBeTruthy();
      return jsonResponse({ ok: true }, 201);
    });
    const r = await apiClient.compliance.waiveGap('g-1', {
      reason: 'quarter freeze',
      grantedBy: 'admin@x',
      expiresInDays: 30,
    });
    expect(r.ok).toBe(true);
    expect(step).toBe(2);
  });

  it('team.inviteCreate maps backend response to TeamInvite shape', async () => {
    stubFetch(() => jsonResponse({ id: 'inv-1', token: 'abcdef0123456789', email: 'new@x' }, 201));
    const r = await apiClient.team.inviteCreate({
      email: 'new@x',
      role: 'operator',
      invitedBy: 'admin@x',
    });
    expect(r.ok).toBe(true);
    expect(r.invite?.email).toBe('new@x');
    expect(r.invite?.tokenMasked.endsWith('…')).toBe(true);
    expect(r.tokenOnce).toBe('abcdef0123456789');
  });

  it('errors propagate as ApiError with the problem detail', async () => {
    stubFetch(
      () =>
        new Response(
          JSON.stringify({ type: '...', title: 'Conflict', status: 409, detail: 'cluster exists' }),
          { status: 409, headers: { 'Content-Type': 'application/problem+json' } },
        ),
    );
    await expect(
      apiClient.clusters.create({
        name: 'dup',
        description: '',
        criticality: 'low',
        rtoTargetSeconds: 1,
        rpoTargetSeconds: 1,
        storageBackendId: 'x',
      }),
    ).rejects.toThrow(/cluster exists/);
  });

  it('idem produces date-bound keys', async () => {
    const a = idem('seed');
    await new Promise((r) => setTimeout(r, 5));
    const b = idem('seed');
    expect(a).not.toBe(b); // millisecond-resolution Date.now()
    expect(a.startsWith('pgbc-')).toBe(true);
  });

  it('unwrapPage handles plain arrays', () => {
    expect(unwrapPage([1, 2, 3])).toEqual([1, 2, 3]);
    expect(unwrapPage({ data: [4, 5] })).toEqual([4, 5]);
    expect(unwrapPage(null)).toEqual([]);
  });
});
