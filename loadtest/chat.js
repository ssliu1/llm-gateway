// k6 load test for the gateway. Run it against cmd/mockprovider only (never a paid API).
//
//   docker run --rm -i --network llm-gateway_default -v $PWD/loadtest:/loadtest grafana/k6 run \
//     -e BASE_URLS=http://gateway:8080 -e API_KEY=sk-gw-dev-local-key /loadtest/chat.js
//
// Environment variables:
//   BASE_URLS  comma separated gateway URLs; requests are spread round-robin over them (several URLs = several instances)
//   API_KEY    gateway API key (API_KEYS: comma separated list, used round-robin)
//   MODE       rate (default): constant arrival rate of RATE requests/s for DURATION
//              burst: BURST_N requests fired as fast as possible by BURST_VUS concurrent users
//   KIND       chat (default) | embed
//   STREAM     "true" to request SSE streaming (chat only)
//   UNIQUE     "false" to send the same body every time (cache tests); default every body is different
//   TEMP0      "true" to send temperature 0 with unique bodies too: every request is cacheable but misses the exact
//              cache, so with the semantic cache on every request pays for a semantic lookup (and misses it)
//   MODEL      model alias, default chat-default / embed-default
// Results (command, machine, date) are recorded in loadtest/results.md. Do not quote numbers that were not measured.
import http from 'k6/http';
import { Counter } from 'k6/metrics';

const bases = (__ENV.BASE_URLS || 'http://localhost:8080').split(',');
// API_KEYS (comma separated) spreads load over several tenants; API_KEY is the single-key shortcut.
const keys = (__ENV.API_KEYS || __ENV.API_KEY || 'sk-gw-dev-local-key').split(',');
const stream = (__ENV.STREAM || 'false') === 'true';
const kind = __ENV.KIND || 'chat';
const unique = (__ENV.UNIQUE || 'true') === 'true';
const model = __ENV.MODEL || (kind === 'embed' ? 'embed-default' : 'chat-default');

// One counter per interesting status code, so the summary shows exactly how many requests ended how.
const statuses = {};
for (const s of [200, 400, 402, 403, 409, 429, 499, 500, 502, 503, 504]) statuses[s] = new Counter(`status_${s}`);
const other = new Counter('status_other');
const sent = new Counter('requests_sent');
// Which provider answered (X-Gateway-Provider header); lets routing changes be observed from the client side.
const servedBy = { 'mock-a': new Counter('served_mock_a'), 'mock-b': new Counter('served_mock_b') };
const servedOther = new Counter('served_other');
// How the response was served (X-Cache header): exact hit, semantic hit, or not from the cache.
const cacheHit = new Counter('cache_hit');
const cacheSemanticHit = new Counter('cache_semantic_hit');

const mode = __ENV.MODE || 'rate';
export const options = {
  discardResponseBodies: !stream,
  scenarios: {
    load: mode === 'burst'
      ? { executor: 'shared-iterations', vus: Number(__ENV.BURST_VUS || 200), iterations: Number(__ENV.BURST_N || 1000), maxDuration: __ENV.MAX_DURATION || '120s' }
      : { executor: 'constant-arrival-rate', rate: Number(__ENV.RATE || 100), timeUnit: '1s', duration: __ENV.DURATION || '30s',
          preAllocatedVUs: Number(__ENV.PRE_VUS || 100), maxVUs: Number(__ENV.MAX_VUS || 1000) },
  },
  // Do not abort on failures: the failure counts are the result in fault tests.
  thresholds: {},
};

let seq = 0;
export default function () {
  const n = `${__VU}-${__ITER}-${seq++}-${Date.now()}`;
  const base = bases[(__VU + __ITER) % bases.length];
  let path, body;
  if (kind === 'embed') {
    path = '/v1/embeddings';
    body = { model, input: unique ? `text ${n}` : 'the same text' };
  } else {
    path = '/v1/chat/completions';
    body = { model, stream, max_tokens: 16, messages: [{ role: 'user', content: unique ? `hello ${n}` : 'hello' }] };
    if (!unique || __ENV.TEMP0 === 'true') body.temperature = 0; // temperature 0 makes the response cacheable
  }
  const res = http.post(base + path, JSON.stringify(body), {
    headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${keys[(__VU * 7 + __ITER) % keys.length]}` },
    timeout: '30s',
  });
  sent.add(1);
  (statuses[res.status] || other).add(1);
  if (res.status === 200) (servedBy[res.headers['X-Gateway-Provider']] || servedOther).add(1);
  if (res.headers['X-Cache'] === 'HIT') cacheHit.add(1);
  if (res.headers['X-Cache'] === 'SEMANTIC-HIT') cacheSemanticHit.add(1);
}
