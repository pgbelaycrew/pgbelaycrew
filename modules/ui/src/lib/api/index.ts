// SPDX-License-Identifier: AGPL-3.0-or-later
// Public API surface — HTTP-only.
//
// The UI talks to the backend exclusively through the typed `apiClient`
// (see ./http-client). The previous `fixtures` / `onMockProgress` /
// `stateSnapshot` / `configHealthScore` / `auditEntriesByCluster`
// helpers were dev-mode shims left over from the mock-API era; they were
// kept as no-op stubs through the cutover but are now removed. Live
// data comes from `apiClient.*`; live progress comes from the SSE event
// bus in `$lib/stores/events`.

export { apiClient } from './http-client';
export type { StorageUsageReport, ConfigHealthScore } from './http-client';
export { ApiError } from './http';
