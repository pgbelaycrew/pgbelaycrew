// SPDX-License-Identifier: AGPL-3.0-or-later
import { browser } from '$app/environment';
import { writable } from 'svelte/store';

export type Density = 'dense' | 'comfortable';

const KEY = 'pgbelaycrew:density';

function read(): Density {
  if (!browser) return 'dense';
  const v = localStorage.getItem(KEY);
  return v === 'comfortable' ? 'comfortable' : 'dense';
}

export const density = writable<Density>(read());

if (browser) {
  density.subscribe((d) => {
    document.documentElement.dataset.density = d;
    localStorage.setItem(KEY, d);
  });
}

export function toggleDensity(): void {
  density.update((d) => (d === 'dense' ? 'comfortable' : 'dense'));
}
