// Thin typed client for the gateway admin API. All calls go through request(), which adds the bearer token and
// turns non-2xx answers into ApiError so pages can show the server's message.

const TOKEN_KEY = "llmgw.token";
const NAME_KEY = "llmgw.admin";

export class ApiError extends Error {
  status: number;
  constructor(status: number, message: string) {
    super(message);
    this.status = status;
  }
}

export const session = {
  token: () => localStorage.getItem(TOKEN_KEY),
  name: () => localStorage.getItem(NAME_KEY) ?? "",
  save(token: string, name: string) {
    localStorage.setItem(TOKEN_KEY, token);
    localStorage.setItem(NAME_KEY, name);
  },
  clear() {
    localStorage.removeItem(TOKEN_KEY);
    localStorage.removeItem(NAME_KEY);
  },
};

// Pages register a callback so an expired token sends the user back to the login page.
let onUnauthorized: () => void = () => {};
export function setUnauthorizedHandler(fn: () => void) {
  onUnauthorized = fn;
}

async function request<T>(method: string, path: string, body?: unknown): Promise<T> {
  const headers: Record<string, string> = {};
  const token = session.token();
  if (token) headers["Authorization"] = `Bearer ${token}`;
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const resp = await fetch(`/admin/api${path}`, {
    method,
    headers,
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (resp.status === 401 && path !== "/login") {
    session.clear();
    onUnauthorized();
  }
  const text = await resp.text();
  const data = text ? JSON.parse(text) : null;
  if (!resp.ok) throw new ApiError(resp.status, data?.error?.message ?? resp.statusText);
  return data as T;
}

export const get = <T>(path: string) => request<T>("GET", path);
export const post = <T>(path: string, body?: unknown) => request<T>("POST", path, body ?? {});
export const patch = <T>(path: string, body: unknown) => request<T>("PATCH", path, body);
export const put = <T>(path: string, body: unknown) => request<T>("PUT", path, body);

// Downloads a CSV through fetch (a plain link could not send the Authorization header).
export async function downloadCsv(path: string, filename: string) {
  const resp = await fetch(`/admin/api${path}`, { headers: { Authorization: `Bearer ${session.token()}` } });
  if (!resp.ok) throw new ApiError(resp.status, "export failed");
  const url = URL.createObjectURL(await resp.blob());
  const a = document.createElement("a");
  a.href = url;
  a.download = filename;
  a.click();
  URL.revokeObjectURL(url);
}

// Reads a Server-Sent Events stream with fetch (EventSource cannot send the Authorization header).
// onData receives the JSON payload of every "data:" line. It resolves when the stream ends and rejects on errors;
// aborting the signal ends it quietly.
export async function streamEvents<T>(path: string, onData: (v: T) => void, signal: AbortSignal) {
  const resp = await fetch(`/admin/api${path}`, { headers: { Authorization: `Bearer ${session.token()}` }, signal });
  if (resp.status === 401) {
    session.clear();
    onUnauthorized();
  }
  if (!resp.ok || !resp.body) throw new ApiError(resp.status, resp.statusText || "stream failed");
  await readSSE(resp.body, (d) => onData(JSON.parse(d) as T));
}

// Parses a Server-Sent Events body, calling onData with the raw payload of every "data:" line. Resolves at the end.
export async function readSSE(body: NonNullable<Response["body"]>, onData: (data: string) => void) {
  const reader = body.pipeThrough(new TextDecoderStream()).getReader();
  let buf = "";
  for (;;) {
    const { value, done } = await reader.read();
    if (done) return;
    buf += value;
    let end: number;
    while ((end = buf.indexOf("\n\n")) >= 0) {
      const block = buf.slice(0, end);
      buf = buf.slice(end + 2);
      const data = block
        .split("\n")
        .filter((l) => l.startsWith("data:"))
        .map((l) => l.slice(5).trimStart())
        .join("\n");
      if (data) onData(data);
    }
  }
}

// ---- response types (mirror internal/admin) ----

export interface LiveStage {
  name: string;
  start_ms: number;
  dur_ms: number;
}
export interface LiveEvent {
  seq: number;
  time: string;
  request_id: string;
  trace_id?: string;
  key_id: number;
  key_prefix: string;
  org_id: number;
  model: string;
  provider: string;
  upstream_model?: string;
  status: number;
  error_code?: string;
  cached: boolean;
  stream: boolean;
  latency_ms: number;
  ttft_ms: number;
  prompt_tokens: number;
  cached_prompt_tokens: number;
  completion_tokens: number;
  cost_micros: number;
  stages: LiveStage[] | null;
}
export interface Meta {
  live: boolean;
  jaeger_url: string;
  chaos: boolean;
  demo_key: string;
}
export interface TopologyProvider extends Provider {
  requests_60s: number;
  errors_60s: number;
  rps_5s: number;
  errors_5s: number;
}
export interface Topology {
  providers: TopologyProvider[];
  cache: { requests_60s: number; rps_5s: number };
  gateway: { requests_60s: number; errors_60s: number; client_errors_60s: number; rps_5s: number };
  timeline: { bucket_sec: number; end: string; counts: Record<string, number[]> };
  breaker_events: { time: string; provider: string; from: string; to: string }[];
}
export interface Faults {
  first_token_delay_ms: number;
  tokens_per_sec: number;
  error_rate: number;
  error_status: number;
  down: boolean;
  hang: boolean;
  break_stream_after: number;
}
export interface ChaosTarget {
  base_url: string;
  providers: string[];
  reachable: boolean;
  faults: Faults | null;
}

export interface Org {
  id: number;
  name: string;
  created_at: string;
  balance_micros: number;
  frozen_micros: number;
  projects: number;
}
export interface Project {
  id: number;
  org_id: number;
  org_name: string;
  name: string;
  keys: number;
}
export interface ApiKey {
  id: number;
  project_id: number;
  project_name: string;
  org_id: number;
  org_name: string;
  prefix: string;
  rpm: number;
  tpm: number;
  max_concurrency: number;
  run_budget_micros: number;
  daily_budget_micros: number;
  monthly_budget_micros: number;
  model_allowlist: string[];
  disabled: boolean;
  created_at: string;
}
export interface Provider {
  id: number;
  name: string;
  kind: string;
  base_url: string;
  has_secret: boolean;
  enabled: boolean;
  breaker: string;
  probe_ok: boolean | null;
  probe_latency_ms: number | null;
  probe_error?: string;
  probed_at: string | null;
}
export interface Route {
  id: number;
  provider_id: number;
  provider_name: string;
  upstream_model: string;
  priority: number;
  weight: number;
  enabled: boolean;
}
export interface Model {
  id: number;
  alias: string;
  description: string;
  routes: Route[];
}
export interface Price {
  id: number;
  provider_id: number;
  provider_name: string;
  upstream_model: string;
  input_per_mtok_micros: number;
  cached_input_per_mtok_micros: number | null; // null: same as input
  output_per_mtok_micros: number;
  effective_from: string;
}
export interface Txn {
  id: number;
  request_id: string;
  type: string;
  amount_micros: number;
  created_at: string;
}
export interface HourPoint {
  hour: string;
  requests: number;
  errors: number;
  cost_micros: number;
  avg_latency_ms: number;
}
export interface Overview {
  hours: number;
  bucket: "hour" | "minute";
  totals: {
    requests: number;
    errors: number;
    error_rate: number;
    cost_micros: number;
    tokens_in: number;
    tokens_out: number;
    cache_hit_rate: number;
    avg_latency_ms: number;
    p50_latency_ms: number;
    p99_latency_ms: number;
  };
  previous: { requests: number; errors: number; error_rate: number; cost_micros: number; avg_latency_ms: number };
  series: HourPoint[];
  by_model: { model: string; requests: number; cost_micros: number }[];
}
export interface SummaryRow {
  group: string;
  label: string;
  requests: number;
  cached_requests: number;
  tokens_in: number;
  tokens_in_cached: number;
  tokens_out: number;
  cost_micros: number;
  errors: number;
  avg_latency_ms: number;
}
export interface UsageEvent {
  request_id: string;
  created_at: string;
  key_prefix: string;
  model: string;
  provider: string;
  upstream_model: string;
  prompt_tokens: number;
  cached_prompt_tokens: number;
  completion_tokens: number;
  cost_micros: number;
  cached: boolean;
  latency_ms: number;
  ttft_ms: number;
  status: number;
}
export interface Task {
  run_id: string;
  key_id: number;
  key_prefix: string;
  started_at: string;
  last_at: string;
  requests: number;
  tokens_in: number;
  tokens_in_cached: number;
  tokens_out: number;
  cost_micros: number;
  cap_micros: number; // 0: none
  stopped: boolean;
}
export interface AuditEntry {
  id: number;
  admin: string;
  action: string;
  target: string;
  before: string | null;
  after: string | null;
  created_at: string;
}
export interface Page<T> {
  total: number;
  items: T[];
}
