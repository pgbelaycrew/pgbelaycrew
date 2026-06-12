// SPDX-License-Identifier: AGPL-3.0-or-later
import { writable, get } from 'svelte/store';

export type ToastType = 'success' | 'warning' | 'error' | 'info';

export interface ToastAction {
  label: string;
  onClick: () => void;
}

export interface Toast {
  id: string;
  type: ToastType;
  message: string;
  duration: number;
  action?: ToastAction;
}

interface ToastInput {
  duration?: number;
  action?: ToastAction;
}

const MAX_VISIBLE = 4;
// [K8] Hard cap on the backlog so a burst of (especially action) toasts
// can't grow `queue` without bound. Once full we drop the oldest queued
// toast to make room for the newest.
const MAX_QUEUE = 20;
// [K8] Action-toasts previously never auto-dismissed. Four actionable
// errors would then occupy every visible slot forever and soft-lock the
// toast UI (nothing from the queue could ever surface). Give them a finite,
// generous TTL so they eventually clear even if the user never clicks.
const ACTION_TTL = 15_000;
const DEFAULT_DURATION: Record<ToastType, number> = {
  success: 5000,
  info: 5000,
  warning: 8000,
  error: 8000,
};

const visible = writable<Toast[]>([]);
const queue: Toast[] = [];

function uid(): string {
  if (typeof crypto !== 'undefined' && 'randomUUID' in crypto) return crypto.randomUUID();
  return `t-${Date.now()}-${Math.random().toString(36).slice(2, 9)}`;
}

function schedule(toast: Toast): void {
  // duration <= 0 means "sticky" (used by tests / deliberate sticky toasts).
  if (toast.duration <= 0) return;
  // [K8] Action-toasts still auto-dismiss, just on a longer floor so the
  // operator has time to act without permanently occupying a visible slot.
  const ttl = toast.action ? Math.max(toast.duration, ACTION_TTL) : toast.duration;
  setTimeout(() => dismiss(toast.id), ttl);
}

function emit(type: ToastType, message: string, opts: ToastInput = {}): string {
  const toast: Toast = {
    id: uid(),
    type,
    message,
    duration: opts.duration ?? DEFAULT_DURATION[type],
    ...(opts.action ? { action: opts.action } : {}),
  };
  const v = get(visible);
  if (v.length >= MAX_VISIBLE) {
    // [K8] Bound the backlog: drop the oldest queued toast when full.
    if (queue.length >= MAX_QUEUE) queue.shift();
    queue.push(toast);
  } else {
    visible.update((arr) => [...arr, toast]);
    schedule(toast);
  }
  return toast.id;
}

function dismiss(id: string): void {
  visible.update((arr) => arr.filter((t) => t.id !== id));
  if (queue.length > 0) {
    const next = queue.shift();
    if (next) {
      visible.update((arr) => [...arr, next]);
      schedule(next);
    }
  }
}

export const toasts = {
  subscribe: visible.subscribe,
  success(message: string, opts?: ToastInput) {
    return emit('success', message, opts);
  },
  warning(message: string, opts?: ToastInput) {
    return emit('warning', message, opts);
  },
  error(message: string, opts?: ToastInput) {
    return emit('error', message, opts);
  },
  info(message: string, opts?: ToastInput) {
    return emit('info', message, opts);
  },
  dismiss,
  // Used by tests to reset state between cases (toasts.spec.ts).
  clearAll() {
    visible.set([]);
    queue.length = 0;
  },
};
