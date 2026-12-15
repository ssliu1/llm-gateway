// Basic k6 load test for the gateway, run against cmd/mockprovider only (never a paid API).
//
//   docker compose -f deploy/docker-compose.yml up --build -d
//   k6 run -e BASE_URL=http://localhost:8080 -e API_KEY=sk-gw-dev-local-key loadtest/chat.js
//
// Record results (command, machine, date) in loadtest/results.md. Do not quote numbers that were not measured.
import http from 'k6/http';
import { check } from 'k6';

export const options = {
  scenarios: {
    steady: { executor: 'constant-arrival-rate', rate: Number(__ENV.RATE || 100), timeUnit: '1s', duration: __ENV.DURATION || '30s', preAllocatedVUs: 50, maxVUs: 500 },
  },
};

const base = __ENV.BASE_URL || 'http://localhost:8080';
const key = __ENV.API_KEY || 'sk-gw-dev-local-key';
const stream = (__ENV.STREAM || 'false') === 'true';

export default function () {
  const res = http.post(`${base}/v1/chat/completions`,
    JSON.stringify({ model: 'chat-default', stream, max_tokens: 16, messages: [{ role: 'user', content: 'hello' }] }),
    { headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${key}` } });
  check(res, { 'status is 200': (r) => r.status === 200 });
}
