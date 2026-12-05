// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { type Fetcher, buildQueryString, request, subscribeSSE } from './transport';
import type { PortalRoute } from './models';

export type UsageEvent = {
  id: string;
  user_id: string;
  token_id: string;
  session_id?: string;
  session_source?: string;
  agent_id?: string;
  api_flavor: string;
  model: string;
  // The model the client originally requested, before a token model override (if
  // any) rewrote it to `model`. Equal to `model` when no override fired; "" for
  // rows recorded before this field shipped (unknown — must NOT fall back to
  // displaying `model`).
  requested_model: string;
  provider: string;
  host: string;
  input_tokens: number;
  output_tokens: number;
  total_tokens: number;
  cached_tokens: number;
  cache_write_tokens: number;
  latency_ms: number;
  prompt_per_second: number;
  tokens_per_second: number;
  status: 'success' | 'error';
  http_status: number;
  error_code?: string;
  content_type: string;
  req_path: string;
  provider_path: string;
  provider_model: string;
  stream: boolean;
  // True when a decision endpoint answered this request by emulation on a chat
  // model (#380): the answer is an estimate, not a native decision model's.
  decision_emulated?: boolean;
  token_name: string;
  server_name: string;
  // The vendor account (an external AI vendor such as OpenAI/Anthropic) that
  // served the request. A vendor row has an EMPTY server_name and host and a
  // `vendor_*` provider; account_id identifies the account and is always present
  // on such a row. account_name is resolved by the backend only for the account's
  // owner or an elevated system admin, and is absent for everyone else (and for a
  // deleted account) -- so render "account_id present, account_name empty" too.
  account_id?: string;
  account_name?: string;
  // The vendor account group that served the request (failover groups); absent
  // when it was served by a plain account or a server.
  vendor_group_id?: string;
  // ServiceID / ServiceName attribute the request to a Service Account (Phase 1
  // service accounts) when it was served by a service token; empty/absent for
  // ordinary user-token/session usage. Mirrors token_id/token_name.
  service_id?: string;
  service_name?: string;
  route_id?: string;
  user_name?: string;
  has_capture?: boolean;
  capture_locked?: boolean;
  // Additive P1 energy-attribution fields: no computation engine exists yet, so
  // every event today carries 0/0/"" (no-op invariant) — a later phase populates
  // them. energy_wh = attributed energy for the request (Wh), energy_marginal_wh
  // = marginal energy vs. an idle baseline (Wh), energy_source = how it was
  // derived (e.g. "measured"/"estimated"; "" = unknown).
  energy_wh?: number;
  energy_marginal_wh?: number;
  energy_source?: string;
  // The non-token billable measure, an XOR with the token fields: billing_unit
  // "" (or absent) means TOKEN-METERED and the token fields are the measure;
  // any other value means billing_quantity is the measure and every token field
  // is 0 because tokens do not APPLY -- which is why those cells render an em
  // dash rather than a number. No producer writes a unit yet.
  billing_unit?: string;
  billing_quantity?: number;
  // Additive P3 T1 field: a TRANSIENT, portal-computed display value — (energy_wh
  // / 1000) * the serving server's price_per_kwh (falling back to the system
  // default). Never a DB column; a store-returned event never carries it until the
  // portal layer sets it, so it is optional here too (0/undefined = unknown/unpriced).
  cost_eur?: number;
  // What the row would have cost at the compare model's API price (USD), when a
  // compare model is asked for; absent when the row has no token-metered cost.
  // compare_cost_estimated: the cache split behind it was simulated.
  compare_cost_usd?: number | null;
  compare_cost_estimated?: boolean;
  // Vendor-row pricing (read-time fields; absent on non-vendor rows).
  // api_equiv_usd = the API list price equivalent; vendor_cost = the cost in
  // vendor_cost_unit ("EUR" | "USD" | ""), null/absent when unpriced;
  // vendor_cost_method = how it was priced ("none" = unpriced vendor row).
  api_equiv_usd?: number | null;
  vendor_cost?: number | null;
  vendor_cost_unit?: 'EUR' | 'USD' | '';
  vendor_cost_method?: 'api_price' | 'learned' | 'fallback_learned' | 'manual' | 'none' | '';
  // The factor a learned/manual price used (window-% or credits per $1 API-equivalent)
  // and the USD of observed use it was learned from; null when none (list price rows,
  // a manual factor has no evidence).
  vendor_cost_factor?: number | null;
  vendor_cost_evidence_usd?: number | null;
  // The energy of each host that served a llama.cpp RPC cluster request, head
  // first, resolved at read time; absent for every other row. A member server
  // the viewer may not see has no server_name and no cost, only its number.
  energy_parts?: UsageEnergyPart[];
  created_at: string;
};

// One host's energy part of a cluster request (UsageEvent.energy_parts).
export type UsageEnergyPart = {
  role: 'head' | 'member';
  server_name?: string;
  // 1-based number of a member within its request; absent for the head.
  member?: number;
  energy_wh: number;
  // The host's draw above its idle draw (its whole draw when none is known);
  // the parts' marginal_wh sum to the row's energy_marginal_wh.
  marginal_wh: number;
  energy_source: string;
  cost?: number;
};

export type ActivityQuery = {
  page?: number;
  limit?: number;
  sort?: string;
  order?: 'asc' | 'desc';
  model?: string;
  server?: string;
  status?: 'success' | 'error' | '';
  q?: string;
  range?: '24h' | '7d' | '30d' | 'all';
  scope?: 'own' | 'all' | 'user';
  owner?: string;
  // Filter by a specific user (admin-only; honored server-side) and/or a specific
  // API token. token_id carries the "__none__" sentinel for the chat/no-token pseudo.
  user_id?: string;
  token_id?: string;
  time_from?: string;
  time_to?: string;
  // Substring text filters (server-side LIKE).
  req_path?: string;
  content_type?: string;
  provider_model?: string;
  provider_path?: string;
  // Tri-state stream filter: "true" | "false" | "" (unset).
  stream?: string;
  // Price-table model id to price every row and group with ("" = off).
  compare_model?: string;
  // Per-column numeric range params, keyed `<column>_min` / `<column>_max`
  // (e.g. total_tokens_min, latency_ms_max). Filtered server-side.
  [key: string]: string | number | undefined;
};

// One model of the effective price table the Activity view can compare its cost
// with (GET /api/portal/pricing/models). The *_per_mtok figures are the
// effective USD prices per 1M tokens (a missing cache price is the input price);
// has_cache_* says whether the table has a price of its own for it.
export type CompareModel = {
  id: string;
  has_cache_read: boolean;
  has_cache_write: boolean;
  input_per_mtok: number;
  output_per_mtok: number;
  cache_read_per_mtok: number;
  cache_write_per_mtok: number;
};

// UsagePage.data mirrors Go's UsageRow (usage.Event + user_name). Since user_name is
// already optional on UsageEvent above, the frontend reuses UsageEvent for rows.
export type UsagePage = {
  data: UsageEvent[];
  page: number;
  limit: number;
  total: number;
  total_pages: number;
};

// One aggregate row of the grouped-activity view. Mirrors the Go UsageGroupRow
// JSON (snake_case) returned by GET /api/portal/usage/groups. `key` is the raw
// group value (server name / session id / user id / token id / model); `key_label`
// is a display label the backend resolves (e.g. a user's name), falling back to
// the raw key when unresolved. All the numeric fields are aggregate sums over the
// group's member requests within the same filtered range.
export type UsageGroupRow = {
  key: string;
  key_label: string;
  count: number;
  error_count: number;
  // How many of `count` are not token-metered. 0 = all token-metered,
  // == count = none, in between = a mixed population whose token sums are
  // correct for the token-metered subset only.
  non_token_requests: number;
  input_tokens: number;
  output_tokens: number;
  total_tokens: number;
  cached_tokens: number;
  cache_write_tokens: number;
  energy_wh: number;
  cost_eur: number;
  // Vendor cost aggregates (optional: an older response omits them).
  api_equiv_usd?: number;
  vendor_cost_eur?: number;
  vendor_cost_usd?: number;
  vendor_unpriced_requests?: number;
  // True when the vendor cost holds a subscription share (an estimate, "≈").
  vendor_cost_estimated?: boolean;
  // The group's cost at the compare model's API price (USD); absent without a
  // token-metered request. compare_cost_estimated marks a simulated cache split.
  compare_cost_usd?: number | null;
  compare_cost_estimated?: boolean;
  first_at: string;
  last_at: string;
};

export type ActiveRequest = {
  id: string;
  user_id: string;
  user_name: string;
  token_id: string;
  token_name: string;
  // ServiceID / ServiceName attribute the in-flight request to a Service
  // Account (Phase 1 service accounts) when it was served by a service token;
  // empty for ordinary user-token/session usage. Mirrors token_id/token_name.
  service_id?: string;
  service_name?: string;
  model: string;
  // The model the client asked for, before a token model override rewrote
  // `model`; equal to `model` when no override fired. Mirrors the usage row's
  // requested_model so the live view and the completed row agree.
  requested_model: string;
  server_name: string;
  api_flavor: string;
  req_path: string;
  provider_path: string;
  provider_model: string;
  session_id?: string;
  session_source?: string;
  agent_id?: string;
  stream: boolean;
  started_at: string;
  // Live per-request progress. `output_tokens` is the upstream's own cumulative
  // count of tokens GENERATED so far (0 = none reported) — never a count of what
  // this client has received and never a gateway estimate. For anthropic_messages
  // it is message_delta's usage.output_tokens; for openai_responses it is
  // llama.cpp's `timings.predicted_n` off whatever partial carries a `timings`
  // object, and then the terminal frame's own response.usage.output_tokens — so
  // the Responses figure climbs in jumps (partials without a `timings` object
  // skip values) and can sit a token or two below what the finished request
  // records. `tokens_per_second` is 0 when not measured, and
  // `tokens_per_second_source` says how it was obtained: 'upstream' (reported by
  // the inference server), 'gateway' (computed here from the upstream's exact
  // count), or '' (not measured). `ttft_ms` is 0 when not measured.
  output_tokens: number;
  tokens_per_second: number;
  tokens_per_second_source: string;
  ttft_ms: number;
  // The non-token billable unit this request will be billed in ("image",
  // "audio_second"), or "" when it is token-metered (chat). The in-flight twin
  // of the completed row's `UsageEvent.billing_unit`: both say whether the
  // token columns apply at all. Always present on the real wire DTO; optional
  // here so existing fixtures, and a gateway older than the field, read as
  // token-metered (isTokenMetered treats absent like empty).
  billing_unit?: string;
};

export type CaptureDetail = {
  id: string;
  api_flavor: string;
  http_status: number;
  created_at: string;
  req_headers: Record<string, string[]>;
  req_body: string;
  resp_headers: Record<string, string[]>;
  resp_body: string;
  truncated: boolean;
  // Present only when the built-in translation ran: the request the gateway sent to
  // the Chat-Completions upstream + the raw upstream response (bodies + headers).
  translated_req_headers?: Record<string, string[]>;
  translated_req_body?: string;
  translated_resp_headers?: Record<string, string[]>;
  translated_resp_body?: string;
  secret: boolean;
  can_toggle_secret: boolean;
};

// A single time-bucket of the activity time-series. Field names mirror the Go
// usage.TimeSeriesPoint JSON exactly (snake_case). `t` is the RFC3339 bucket
// start; the throughput fields are already divided by the bucket width.
export type TimeSeriesPoint = {
  t: string;
  connections: number;
  concurrency: number;
  prompt_tokens_per_second: number;
  completion_tokens_per_second: number;
  // Additive P3 T1 field: sum(energy_wh) of the bucket's attributed events, in
  // watt-hours (a total per bucket, NOT divided by bucket width — mirrors
  // `connections` rather than the per-second throughput fields above).
  energy_wh?: number;
};

// Bucketed activity time-series (usage.TimeSeries). `points` is never null.
export type TimeSeries = {
  points: TimeSeriesPoint[];
  bucket_seconds: number;
  from: string;
  to: string;
};

export type HistogramBin = { x0: number; x1: number; count: number };

export type Histogram = {
  bins: HistogramBin[];
  min: number;
  max: number;
  bin_size: number;
  p50: number;
  p95: number;
  p99: number;
};

export type StatTotals = {
  total_requests: number;
  // How many of `total_requests` are NOT token-metered (non-empty billing_unit).
  // It is what lets a tile tell a not-applicable from a measured zero: 0 = the
  // whole population is token-metered, == total_requests = none of it is, in
  // between = mixed, where the token sums are correct for the token-metered
  // SUBSET only. Optional like the sibling additive aggregates below (an older
  // response omits it); treat as 0 when absent.
  non_token_requests?: number;
  error_count: number;
  cached_tokens: number;
  cache_write_tokens: number;
  input_tokens: number;
  output_tokens: number;
  // Additive P3 T1 aggregates: a plain SUM(energy_wh) over the filtered set, and
  // the per-server-price-weighted EUR cost derived from it (portal-computed;
  // never a DB column). Optional/undefined mirrors the sibling energy fields on
  // UsageEvent above; treat as 0 when absent.
  total_energy_wh?: number;
  total_cost_eur?: number;
  // Vendor cost totals (EUR and USD kept apart; optional on older responses).
  total_api_equiv_usd?: number;
  total_vendor_cost_eur?: number;
  total_vendor_cost_usd?: number;
  vendor_unpriced_requests?: number;
  // True when the vendor cost holds a subscription share (an estimate, "≈").
  total_vendor_cost_estimated?: boolean;
};

export type UsageStats = {
  totals: StatTotals;
  prompt_per_second: Histogram;
  tokens_per_second: Histogram;
};

export type DashboardResponse = {
  metrics: {
    requests_24h: number;
    tokens_24h: number;
    // How many of `requests_24h` are NOT token-metered. Note the `_24h` suffix:
    // the dashboard payload names this field differently from the group/stat
    // surfaces. Optional (an older response omits it); treat as 0 when absent.
    non_token_requests_24h?: number;
    healthy_hosts: string;
    latency_p95_ms: number;
  };
  routes: PortalRoute[];
};

export function usageApi(fetcher: Fetcher) {
  return {
    dashboard: () => request<DashboardResponse>(fetcher, '/api/portal/dashboard'),
    activity: (query: ActivityQuery = {}) =>
      request<UsagePage>(fetcher, `/api/portal/usage${buildQueryString(query)}`),
    compareModels: () => request<{ data: CompareModel[] }>(fetcher, '/api/portal/pricing/models'),
    activityStats: (query: ActivityQuery = {}) =>
      request<UsageStats>(fetcher, `/api/portal/usage/stats${buildQueryString(query)}`),
    usageGroups: (query: ActivityQuery = {}) =>
      request<{ data: UsageGroupRow[]; group_by: string }>(
        fetcher,
        `/api/portal/usage/groups${buildQueryString(query)}`,
      ),
    activeRequests: (
      scope: 'own' | 'all' | 'user',
      params?: { user_id?: string; token_id?: string },
    ) =>
      request<{ data: ActiveRequest[] }>(
        fetcher,
        `/api/portal/usage/active${buildQueryString({ scope, user_id: params?.user_id, token_id: params?.token_id })}`,
      ),
    // window/bucket are validated against the shared whitelists at the call site
    // (TsWindow/TsBucket in activityColumns.ts) and again on the backend; the API
    // layer stays string/number so it need not import the component-level unions.
    usageTimeSeries: (p: {
      window: string;
      bucket: number;
      scope: 'own' | 'all' | 'user';
      user_id?: string;
      token_id?: string;
      server?: string;
      server_exact?: string;
    }) =>
      request<TimeSeries>(
        fetcher,
        `/api/portal/usage/timeseries${buildQueryString({
          window: p.window,
          bucket: p.bucket,
          scope: p.scope,
          user_id: p.user_id,
          token_id: p.token_id,
          server: p.server,
          server_exact: p.server_exact,
        })}`,
      ),
    captureDetail: (id: string) =>
      request<CaptureDetail>(fetcher, `/api/portal/usage/captures/${encodeURIComponent(id)}`),
    deleteCapture: (id: string) =>
      request<{ ok: boolean }>(fetcher, `/api/portal/usage/captures/${encodeURIComponent(id)}`, {
        method: 'DELETE',
      }),
    setCaptureSecret: (id: string, secret: boolean) =>
      request<{ ok: boolean }>(fetcher, `/api/portal/usage/captures/${encodeURIComponent(id)}`, {
        method: 'PATCH',
        body: { secret },
      }),
    subscribeActivity: (
      onActivity: () => void,
      onReconnect?: () => void,
      onStatus?: (status: 'open' | 'error') => void,
    ): (() => void) =>
      subscribeSSE(
        '/api/portal/usage/events',
        { activity: () => onActivity() },
        {
          onOpen: (reconnected) => {
            onStatus?.('open');
            // Only a re-open after a prior connection is a reconnect; the very
            // first open is not. Let the caller resync after the gap.
            if (reconnected) onReconnect?.();
          },
          onError: () => onStatus?.('error'),
        },
      ),
  };
}
