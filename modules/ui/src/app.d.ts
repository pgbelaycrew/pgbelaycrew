// SPDX-License-Identifier: AGPL-3.0-or-later
// See https://kit.svelte.dev/docs/types#app
declare global {
  namespace App {
    interface Locals {}
    interface PageData {
      session?: import('$lib/auth/session').Session | null;
    }
    interface Error {}
    interface Platform {}
  }
  const __BUILD_ID__: string;
  const __APP_VERSION__: string;
}

export {};
