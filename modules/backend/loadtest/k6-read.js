// SPDX-License-Identifier: AGPL-3.0-or-later
// k6 read-path scenario.
// Run: k6 run --vus 50 --duration 5m loadtest/k6-read.js
import http from 'k6/http';
import { check, sleep } from 'k6';

const BASE = __ENV.PGBC_BASE_URL || 'http://localhost:8080';
const COOKIE = __ENV.PGBC_SESSION || '';

export const options = {
  thresholds: {
    'http_req_duration{endpoint:list-clusters}': ['p(99)<200'],
    'http_req_duration{endpoint:get-cluster}':   ['p(99)<200'],
    'http_req_failed':                           ['rate<0.01'],
  },
};

const headers = {
  'Cookie': `pgbc_session=${COOKIE}`,
  'Accept': 'application/json',
};

export default function () {
  let r = http.get(`${BASE}/api/v1/clusters`, { headers, tags: { endpoint: 'list-clusters' } });
  check(r, { 'list 200': (x) => x.status === 200 });
  if (r.status === 200) {
    const body = r.json();
    if (body && Array.isArray(body.data) && body.data.length > 0) {
      const id = body.data[0].id;
      const r2 = http.get(`${BASE}/api/v1/clusters/${id}`, { headers, tags: { endpoint: 'get-cluster' } });
      check(r2, { 'get 200': (x) => x.status === 200 });
    }
  }
  sleep(0.1);
}
