// SPDX-License-Identifier: AGPL-3.0-or-later
import { writable } from 'svelte/store';
import { browser } from '$app/environment';

export type EventName =
  | 'backup.progress'
  | 'backup.completed'
  | 'backup.failed'
  | 'verification.started'
  | 'verification.completed'
  | 'restore.progress'
  | 'restore.log'
  | 'restore.completed'
  | 'restore.failed'
  | 'config.drift_detected'
  | 'finding.new'
  | 'restore_point.created'
  | 'restore_point.consumed'
  | 'agent.online'
  | 'agent.offline'
  | 'agent.role.changed'
  | 'cluster.created'
  | 'cluster.updated'
  | 'cluster.deleted'
  | 'config_profile.created'
  | 'config_profile.updated'
  | 'config_profile.deleted'
  | 'agent.grpc.connected'
  | 'agent.grpc.disconnected'
  | 'agent.grpc.command_sent'
  | 'agent.grpc.command_failed'
  | 'agent.grpc.send_failed';

export interface SseEvent {
  event: EventName;
  data: Record<string, unknown>;
}

export type ConnectionStatus = 'connected' | 'reconnecting' | 'disconnected';

const handlers = new Map<EventName, Set<(data: Record<string, unknown>) => void>>();

export const connectionStatus = writable<ConnectionStatus>('disconnected');

let stopped = true;
let eventSource: EventSource | null = null;
let reconnectAttempt = 0;
let reconnectTimer: ReturnType<typeof setTimeout> | null = null;
const MAX_RECONNECT_DELAY_MS = 30_000;

function emit(e: SseEvent) {
  handlers.get(e.event)?.forEach((fn) => fn(e.data));
}

// reconnectDelay returns an exponential-backoff delay capped at 30s with
// 20% jitter. Without this, a dead backend produced a tight reconnect
// loop that hammered both the browser tab and the server. Caller is
// responsible for clearing reconnectTimer on stop().
function reconnectDelay(): number {
  reconnectAttempt += 1;
  const base = Math.min(MAX_RECONNECT_DELAY_MS, 500 * 2 ** Math.min(reconnectAttempt - 1, 6));
  const jitter = base * 0.2 * Math.random();
  return Math.floor(base + jitter);
}

function scheduleReconnect(): void {
  if (stopped) return;
  if (reconnectTimer) return;
  const delay = reconnectDelay();
  reconnectTimer = setTimeout(() => {
    reconnectTimer = null;
    if (stopped) return;
    if (eventSource) {
      eventSource.close();
      eventSource = null;
    }
    startSSE();
  }, delay);
}

function startSSE(): void {
  if (!browser || eventSource) return;
  const base =
    (typeof import.meta !== 'undefined' &&
      (import.meta as unknown as { env?: Record<string, string> }).env?.VITE_API_BASE_URL) ||
    '';
  const url = `${base.replace(/\/$/, '')}/api/v1/events`;
  try {
    eventSource = new EventSource(url, { withCredentials: true });
  } catch {
    connectionStatus.set('disconnected');
    scheduleReconnect();
    return;
  }
  eventSource.onopen = () => {
    reconnectAttempt = 0;
    connectionStatus.set('connected');
  };
  eventSource.onerror = () => {
    connectionStatus.set('reconnecting');
    // [K2] Only force-close + back off once the connection is actually
    // CLOSED. `onerror` also fires for transient blips while the socket is
    // still CONNECTING/OPEN — for those the browser's own reconnect handles
    // recovery without ratcheting our backoff toward 30s. Closing on every
    // error meant a single flaky link permanently degraded the stream.
    if (eventSource && eventSource.readyState === EventSource.CLOSED) {
      eventSource = null;
      scheduleReconnect();
    }
  };
  const types: EventName[] = [
    'backup.progress',
    'backup.completed',
    'backup.failed',
    'verification.started',
    'verification.completed',
    'restore.progress',
    'restore.log',
    'restore.completed',
    'restore.failed',
    'config.drift_detected',
    'finding.new',
    'restore_point.created',
    'restore_point.consumed',
    'agent.online',
    'agent.offline',
    'agent.role.changed',
    'cluster.created',
    'cluster.updated',
    'cluster.deleted',
    'config_profile.created',
    'config_profile.updated',
    'config_profile.deleted',
    'agent.grpc.connected',
    'agent.grpc.disconnected',
    'agent.grpc.command_sent',
    'agent.grpc.command_failed',
    'agent.grpc.send_failed',
  ];
  for (const t of types) {
    eventSource.addEventListener(t, (raw) => {
      let data: Record<string, unknown> = {};
      try {
        data = JSON.parse((raw as MessageEvent).data || '{}');
      } catch {
        data = {};
      }
      emit({ event: t, data });
    });
  }
}

function stopSSE(): void {
  if (reconnectTimer) {
    clearTimeout(reconnectTimer);
    reconnectTimer = null;
  }
  if (eventSource) {
    eventSource.close();
    eventSource = null;
  }
  reconnectAttempt = 0;
  connectionStatus.set('disconnected');
}

export const events = {
  start(): void {
    if (!browser) return;
    if (!stopped) return;
    stopped = false;
    startSSE();
  },
  stop(): void {
    stopped = true;
    stopSSE();
  },
  on<T = Record<string, unknown>>(event: EventName, fn: (data: T) => void): () => void {
    let set = handlers.get(event);
    if (!set) {
      set = new Set();
      handlers.set(event, set);
    }
    const wrapped = fn as unknown as (data: Record<string, unknown>) => void;
    set.add(wrapped);
    return () => set?.delete(wrapped);
  },
};
