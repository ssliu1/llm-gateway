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

// ---- response types (mirror internal/admin) ----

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
  completion_tokens: number;
  cost_micros: number;
  cached: boolean;
  latency_ms: number;
  ttft_ms: number;
  status: number;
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
