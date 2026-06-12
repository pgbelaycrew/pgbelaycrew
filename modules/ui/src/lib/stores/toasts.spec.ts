// SPDX-License-Identifier: AGPL-3.0-or-later
import { describe, it, expect, beforeEach } from 'vitest';
import { get } from 'svelte/store';
import { toasts } from './toasts';

describe('toasts store', () => {
  beforeEach(() => toasts.clearAll());

  it('emits success/info/warning/error', () => {
    toasts.success('done');
    toasts.warning('careful');
    toasts.error('oops');
    toasts.info('fyi');
    const list = get({ subscribe: toasts.subscribe });
    expect(list).toHaveLength(4);
    expect(list[0]?.type).toBe('success');
  });

  it('caps at 4 visible (queue extras)', () => {
    for (let i = 0; i < 7; i++) toasts.info(`t-${i}`, { duration: 0 });
    const list = get({ subscribe: toasts.subscribe });
    expect(list).toHaveLength(4);
  });

  it('dismiss removes by id', () => {
    const id = toasts.success('hello', { duration: 0 });
    toasts.dismiss(id);
    const list = get({ subscribe: toasts.subscribe });
    expect(list.find((t) => t.id === id)).toBeUndefined();
  });
});
