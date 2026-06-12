// SPDX-License-Identifier: AGPL-3.0-or-later
// k6 SSE scenario — measures connection stability and event-arrival latency.
import { SSEClient } from 'k6/x/sse';
import { check } from 'k6';

const BASE = __ENV.PGBC_BASE_URL || 'http://localhost:8080';
const COOKIE = __ENV.PGBC_SESSION || '';

export const options = {
  scenarios: {
    sse: {
      executor: 'constant-vus',
      vus: 200,
      duration: '5m',
    },
  },
  thresholds: {
    'sse_event_latency': ['p(99)<1000'],
  },
};

export default function () {
  const url = `${BASE}/api/v1/events`;
  const headers = { 'Cookie': `pgbc_session=${COOKIE}` };
  const client = new SSEClient(url, { headers });
  client.on('event', (event) => {
    check(event, { 'has type': (e) => e.event !== undefined });
  });
  client.run();
}
