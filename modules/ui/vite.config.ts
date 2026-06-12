// SPDX-License-Identifier: AGPL-3.0-or-later
import { sveltekit } from '@sveltejs/kit/vite';
import { defineConfig, loadEnv } from 'vite';
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';

export default defineConfig(({ mode }) => {
  const env = loadEnv(mode, process.cwd(), '');
  // Backend default for `make compose-up` lives on :8080; override with
  // VITE_DEV_BACKEND_URL in `.env.local` when pointing at a remote console.
  const backendUrl = env.VITE_DEV_BACKEND_URL || 'http://localhost:8080';

  // Version is the single source of truth `scripts/bump-version.sh` writes
  // to `<module>/VERSION` — read once at config-load and inlined as a
  // compile-time constant. Falls back to `dev` when the file is missing
  // (fresh clone before first bump).
  let appVersion = 'dev';
  try {
    appVersion = readFileSync(resolve(process.cwd(), 'VERSION'), 'utf8').trim() || 'dev';
  } catch {
    // VERSION file missing — leave as 'dev'.
  }

  const isProd = mode === 'production';

  return {
    plugins: [sveltekit()],
    server: {
      port: 5173,
      strictPort: false,
      proxy: {
        // Forward every API + PKI + metrics path to the running console.
        // This keeps cookies same-origin, avoids CORS in dev, and lets the
        // SSE EventSource attach without quirks.
        '/api': { target: backendUrl, changeOrigin: true, ws: false },
        '/pki': { target: backendUrl, changeOrigin: true },
        '/metrics': { target: backendUrl, changeOrigin: true },
      },
    },
    build: {
      // Production builds must NOT ship sourcemaps. tsconfig.json has
      // `sourceMap: true` for the dev experience, but Vite is the
      // bundler and we explicitly disable map emission here so the
      // production console doesn't leak readable source / route
      // structure / store contents to anyone who opens devtools.
      // Dev mode keeps maps for the operator's own debugging.
      sourcemap: isProd ? false : true,
      // Drop console.* and debugger statements from prod bundles.
      // The audit team flagged a console.error in SealOverlay.svelte
      // that surfaced raw error objects; this is the right place to
      // strip those tree-wide.
      minify: isProd ? 'esbuild' : false,
    },
    esbuild: isProd
      ? ({
          drop: ['console', 'debugger'],
        } as const)
      : {},
    define: {
      __BUILD_ID__: JSON.stringify(`${Date.now()}`),
      __APP_VERSION__: JSON.stringify(appVersion),
    },
    test: {
      include: ['src/**/*.{spec,test}.{js,ts}', 'tests/unit/**/*.{spec,test}.{js,ts}'],
      environment: 'happy-dom',
      globals: true,
      setupFiles: ['./src/test-setup.ts'],
    },
  };
});
