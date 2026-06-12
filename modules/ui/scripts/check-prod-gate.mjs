// SPDX-License-Identifier: AGPL-3.0-or-later
// Build prod gate.
// `build:prod` (--strict) refuses any mock-mode build:
//   - VITE_MOCK_AUTH=1   (legacy fixtures-driven login)
//   - VITE_USE_MOCK=1    (in-memory apiClient)
// Plain `npm run build` keeps the mockup deliverable usable.

const strict = process.argv.includes('--strict');
const mockAuth = process.env.VITE_MOCK_AUTH === '1';
const mockApi = process.env.VITE_USE_MOCK === '1' || process.env.VITE_USE_MOCK === 'true';

if (strict && (mockAuth || mockApi)) {
  console.error(
    `\n[build:prod] refused — mock client(s) still enabled:\n` +
      `  VITE_MOCK_AUTH=${process.env.VITE_MOCK_AUTH ?? '<unset>'}\n` +
      `  VITE_USE_MOCK=${process.env.VITE_USE_MOCK ?? '<unset>'}\n\n` +
      `Set both to 0 (or unset them) before running build:prod.\n`,
  );
  process.exit(1);
}

console.info(`[build-gate] strict=${strict} mockAuth=${mockAuth} mockApi=${mockApi} — ok`);
