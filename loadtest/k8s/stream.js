// k6: a constant arrival rate of streaming chat requests, each checked for completeness. Used for the rolling-update
// experiment on kind (loadtest/k8s/README in results.md). Run against cmd/mockprovider only, never a paid API.
//
// Environment: BASE_URL (default http://gateway:8080), API_KEY, RATE (new streams per second), DURATION,
// MAX_TOKENS (stream length in tokens; with the mock at tokens_per_sec=1 that is the length in seconds).
//
// Every request ends in exactly one of these counters:
//   stream_complete  200 and the body ends with "data: [DONE]"
//   stream_broken    200 but no [DONE]: the stream ended early without a connection error
//   stream_cut       the connection closed in the middle of the body (k6 reports status 0, "unexpected EOF")
//   request_failed   anything else without a 200: connection refused or timed out, or an error status
import http from 'k6/http';
import { Counter } from 'k6/metrics';

const base = __ENV.BASE_URL || 'http://gateway:8080';
const key = __ENV.API_KEY || 'sk-gw-dev-local-key';
const maxTokens = Number(__ENV.MAX_TOKENS || 16);

const complete = new Counter('stream_complete');
const broken = new Counter('stream_broken');
const cut = new Counter('stream_cut');
const failed = new Counter('request_failed');
const sent = new Counter('requests_sent');

export const options = {
  scenarios: {
    streams: { executor: 'constant-arrival-rate', rate: Number(__ENV.RATE || 5), timeUnit: '1s',
      duration: __ENV.DURATION || '120s', preAllocatedVUs: 200, maxVUs: 1000 },
  },
  thresholds: {},
};

export default function () {
  const body = { model: 'chat-default', stream: true, max_tokens: maxTokens,
    messages: [{ role: 'user', content: `hello ${__VU}-${__ITER}-${Date.now()}` }] };
  const res = http.post(`${base}/v1/chat/completions`, JSON.stringify(body), {
    headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${key}` }, timeout: '120s',
  });
  sent.add(1);
  if (res.status === 200 && res.body && res.body.trimEnd().endsWith('data: [DONE]')) {
    complete.add(1);
  } else if (res.status === 200) {
    broken.add(1);
    console.log(`broken stream: error=${res.error} code=${res.error_code} bytes=${res.body ? res.body.length : 0}`);
  } else if (res.status === 0 && String(res.error).includes('unexpected EOF')) {
    cut.add(1);
  } else {
    failed.add(1);
    console.log(`failed request: status=${res.status} error=${res.error} code=${res.error_code}`);
  }
}
