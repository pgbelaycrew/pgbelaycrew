// SPDX-License-Identifier: AGPL-3.0-or-later
// Compile-time build identity. The values are inlined by Vite's `define`
// at config-load (see vite.config.ts), reading `<module>/VERSION` written
// by `scripts/bump-version.sh`.
//
// Re-exported through a TS module rather than referenced as a bare global
// in Svelte files, because svelte-check's scope analyzer doesn't follow
// the `declare global` in app.d.ts and would warn on every direct
// reference.

export const APP_VERSION: string = typeof __APP_VERSION__ !== 'undefined' ? __APP_VERSION__ : 'dev';

export const BUILD_ID: string = typeof __BUILD_ID__ !== 'undefined' ? __BUILD_ID__ : 'dev';
