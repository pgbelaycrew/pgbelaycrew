// SPDX-License-Identifier: AGPL-3.0-or-later
// Low-level HTTP helpers used by http-client. RFC 7807 errors raised by the
// backend become typed exceptions; pagination wrappers (`{ data, next_cursor }`)
// are unwrapped where the consumer expects a plain array.

const API_BASE: string =
  (typeof import.meta !== 'undefined' &&
    (import.meta as unknown as { env?: Record<string, string> }).env?.VITE_API_BASE_URL) ||
  '';

export class ApiError extends Error {
  status: number;
  problem?: Problem;

  constructor(message: string, status: number, problem?: Problem) {
    super(message);
    this.status = status;
    if (problem) this.problem = problem;
  }
}

export interface Problem {
  type?: string;
  title?: string;
  status?: number;
  detail?: string;
  errors?: { pointer?: string; code?: string; detail?: string }[];
}

export interface Page<T> {
  data: T[];
  next_cursor?: string | null;
}

interface RequestOpts {
  query?: Record<string, string | number | boolean | undefined | null>;
  body?: unknown;
  idempotencyKey?: string;
  signal?: AbortSignal;
}

function buildURL(path: string, query?: RequestOpts['query']): string {
  const base = API_BASE.replace(/\/$/, '');
  const url = base + path;
  if (!query) return url;
  const params: string[] = [];
  for (const [k, v] of Object.entries(query)) {
    if (v === undefined || v === null || v === '') continue;
    params.push(`${encodeURIComponent(k)}=${encodeURIComponent(String(v))}`);
  }
  return params.length ? `${url}?${params.join('&')}` : url;
}

async function parseJSON(resp: Response): Promise<unknown> {
  // 204 No Content has no body by definition. For everything else, trust the
  // content-type: 202 Accepted often carries the resource being created (the
  // backend's `POST /clusters/{id}/backups` returns 202 + JSON), so we must
  // not discard it.
  if (resp.status === 204) return undefined;
  const ct = resp.headers.get('Content-Type') || '';
  if (ct === '') return undefined;
  if (ct.includes('application/json') || ct.includes('application/problem+json')) {
    return resp.json();
  }
  return resp.text();
}

// DEFAULT_TIMEOUT_MS bounds every request so a hung backend / dropped
// connection can't leave a fetch (and its UI spinner) pending forever (F-3).
const DEFAULT_TIMEOUT_MS = 30_000;

// handleUnauthorized centralises the 401 response (F-2): an expired/absent
// session sends the operator to the OIDC login flow exactly once, instead of
// every route having to catch 401 itself. Guarded so the auth/seal endpoints
// (which legitimately 401 before login) don't trigger a redirect loop.
function handleUnauthorized(path: string): void {
  if (typeof window === 'undefined') return;
  if (path.startsWith('/api/v1/auth/') || path.startsWith('/api/v1/seal/')) return;
  // Start the server-driven OIDC login; the callback returns the operator
  // to the app.
  window.location.assign(`${API_BASE.replace(/\/$/, '')}/api/v1/auth/login`);
}

async function request<T>(method: string, path: string, opts: RequestOpts = {}): Promise<T> {
  const headers: Record<string, string> = { Accept: 'application/json' };
  let body: BodyInit | undefined;
  if (opts.body !== undefined) {
    headers['Content-Type'] = 'application/json';
    body = JSON.stringify(opts.body);
  }
  if (opts.idempotencyKey) headers['Idempotency-Key'] = opts.idempotencyKey;

  const init: RequestInit = { method, headers, credentials: 'include' };
  if (body !== undefined) init.body = body;

  // Compose a timeout AbortController with any caller-supplied signal.
  const timer = new AbortController();
  const timeoutId = setTimeout(() => timer.abort(), DEFAULT_TIMEOUT_MS);
  if (opts.signal) {
    if (opts.signal.aborted) timer.abort();
    else opts.signal.addEventListener('abort', () => timer.abort(), { once: true });
  }
  init.signal = timer.signal;

  let resp: Response;
  try {
    resp = await fetch(buildURL(path, opts.query), init);
  } finally {
    clearTimeout(timeoutId);
  }

  if (resp.status === 401) {
    handleUnauthorized(path);
    // [K6] When handleUnauthorized started a redirect navigation, fall through
    // to throwing here would reject the in-flight promise — callers' `.catch`
    // then flash error toasts / error state for the split second before the
    // browser actually navigates away. Return a never-resolving promise so the
    // pending call simply hangs until navigation tears the page down. When no
    // redirect was triggered (auth/seal endpoints, or SSR), keep the normal
    // throw path so the 401 surfaces as an ApiError.
    if (
      typeof window !== 'undefined' &&
      !path.startsWith('/api/v1/auth/') &&
      !path.startsWith('/api/v1/seal/')
    ) {
      return new Promise<T>(() => {});
    }
  }

  if (!resp.ok) {
    const payload = (await parseJSON(resp)) as Problem | string | undefined;
    if (typeof payload === 'object' && payload !== null) {
      throw new ApiError(payload.detail || payload.title || resp.statusText, resp.status, payload);
    }
    throw new ApiError(typeof payload === 'string' ? payload : resp.statusText, resp.status);
  }

  return (await parseJSON(resp)) as T;
}

export const http = {
  get: <T>(path: string, opts?: RequestOpts) => request<T>('GET', path, opts),
  post: <T>(path: string, opts?: RequestOpts) => request<T>('POST', path, opts),
  put: <T>(path: string, opts?: RequestOpts) => request<T>('PUT', path, opts),
  patch: <T>(path: string, opts?: RequestOpts) => request<T>('PATCH', path, opts),
  delete: <T>(path: string, opts?: RequestOpts) => request<T>('DELETE', path, opts),
};

// unwrapPage extracts `.data` from a paginated response. The console always
// returns `{ data, next_cursor }` for list endpoints.
export function unwrapPage<T>(p: Page<T> | T[] | undefined | null): T[] {
  if (!p) return [];
  if (Array.isArray(p)) return p;
  return p.data || [];
}

// idem builds an Idempotency-Key from a stable seed. Keeps the value short
// and URL-safe for headers.
export function idem(seed: string): string {
  let h = 2166136261 >>> 0;
  for (let i = 0; i < seed.length; i++) {
    h = (h ^ seed.charCodeAt(i)) >>> 0;
    h = Math.imul(h, 16777619) >>> 0;
  }
  return `pgbc-${h.toString(16).padStart(8, '0')}-${Date.now().toString(36)}`;
}
