# Vendor cost display (API-equivalent + subscription share) — design

Date: 2026-12-04 · Branch: `feat/vendor-cost-display` · Status: draft for approval

## 1. Intent

Requests served by an external vendor account ("Anbieter": OpenAI, Anthropic and
the OpenAI-compatible presets) are recorded today with **cost 0**: the gateway's
only cost is energy × €/kWh for self-hosted servers, and there is no price table
for vendor models (external-vendor-accounts §4.2 "Api-key Decisions", telemetry
§8.4.5). The user wants to **see what vendor requests cost**:

- **Subscriptions (first):** the user enters what the subscription costs per month.
  The gateway estimates each request's share of that price from how far the
  request moved the vendor's **weekly usage window** (a full weekly window =
  one week's worth of the monthly price). Credit-based plans (Codex Business
  spend control) use the consumed share of the monthly credit allowance.
- **API keys (also wanted):** the real per-token list-price cost, the way
  [ccusage](https://github.com/ccusage/ccusage) computes it (token counts × the
  LiteLLM price table, cache read/write priced separately).

The per-request subscription share is an **estimate**, and is labelled as one.

## 2. Goals, non-goals, anti-goals

**Goals**
- G1. A per-model **price table** (embedded LiteLLM snapshot + admin overrides) and
  an **API-equivalent cost (USD)** for every token-metered vendor request whose
  model is priced.
- G2. **API-key accounts:** API-equivalent = the request's cost, shown in the
  portal's currency unit.
- G3. **Subscription accounts:** an owner-entered monthly price and a per-request
  **subscription share (EUR)** via a **learned per-account factor** (approach 2, §4).
- G4. Credit-plan accounts (spend control known) priced from consumed credits.
- G5. Display: Activity rows, Activity groups/stat totals, a ccusage-like cost
  report on the vendor account (day / week / month, per model), and the dashboard
  vendor card.

**Non-goals (this change)**
- Enforcing anything: vendor cost does **not** enter `CostBudget`,
  `UsageAggregateSince` or the client-facing limit headers. Display only.
- A later **soft limit with tolerance** on estimated vendor cost is a follow-up;
  the design only must not block it (§9).
- Service-tier pricing (batch / flex / priority), long-context price tiers beyond
  what the LiteLLM entry itself expresses, the 1-hour Anthropic cache-write rate
  (cache writes are priced at the 5-minute rate; the token row carries no TTL).
- Non-token billing units (image, audio) on vendor rows.

**Anti-goals (would be a failure even if it works)**
- Presenting the subscription share as exact: every such figure must read as an
  estimate (≈ marker + tooltip naming the method).
- Breaking on-prem operation: no mandatory network fetch for prices.
- Changing the meaning of the existing `cost_eur` (energy cost) or the documented
  invariant that `CostBudget` matches the displayed energy cost.
- Polling the vendor on an idle timer: the only new vendor call is the
  **traffic-coupled** usage pull of §5.8 (user decision), never a background loop.

## 3. Constraints

- On-prem / no mandatory internet (constraints doc): the price table is embedded
  (`go:embed`), LiteLLM is MIT → add to `THIRD-PARTY-NOTICES.md`.
- Cost is a **read-time** figure, never stored (telemetry §8.4.5). Vendor cost
  follows the same rule; only its **inputs** are stored (window readings,
  calibration aggregates, prices).
- Header shapes are VERIFY-LIVE (external-vendor-accounts §5.1, §10); granularity
  of the weekly figure is unconfirmed (Anthropic sends a 0..1 fraction, Codex a
  0..100 percent, possibly integers). The method must work with 1-point steps.
- Both SQLite and Postgres (postgres leg for store/migration changes).
- Usage scope rules apply unchanged in the Activity list: a non-admin sees the cost
  of their own requests. The account cost panel (§5.7) is a separate, gated
  aggregate read.

## 4. Approaches (decided)

1. **Period allocation** — per week, (weekly-% rise) × weekly price, split over
   that week's gateway requests by API-equivalent. Exact weekly sum, but a
   request's figure is only final at week end, and usage outside the gateway
   (e.g. Claude Code used directly on the same subscription) is charged entirely
   to gateway requests.
2. **Learned factor per account — CHOSEN.** Learn "weekly-% per USD of
   API-equivalent" from weekly-% jumps between closely spaced gateway responses,
   rejecting outliers; price every request immediately; approach 1's weekly total
   is shown as a control figure; fall back to a manual factor when the headers are
   missing. Closest to the user's description, robust against outside usage.
3. **API-equivalent × fixed discount** — simplest, ignores the window; not really
   "share of my subscription". Survives only as the manual fallback inside 2.

Rollout in two phases: **Phase 1** price table + API-equivalent + API-key cost
(all UI surfaces); **Phase 2** subscription share + credit plans + report columns.

## 5. Design

### 5.1 Price table (Phase 1)

- New package (e.g. `internal/pricing`) with an embedded, **filtered** LiteLLM
  snapshot (`model_prices_and_context_window.json`, only chat-mode entries of the
  providers the gateway serves: openai, anthropic, gemini, xai, openrouter).
  Fields used: `input_cost_per_token`, `output_cost_per_token`,
  `cache_read_input_token_cost`, `cache_creation_input_token_cost`, and the
  `*_above_200k_tokens` variants when present. All USD.
- A `make` target / script regenerates the snapshot; the snapshot's LiteLLM
  revision and date are exposed read-only (shown next to the table in settings).
- **Overrides:** a system setting (admin) holding per-model prices that win over
  the snapshot; editable in the system settings UI as a small table (model, input,
  output, cache read, cache write, per 1M tokens, USD).
- **Lookup** by the request's `provider_model` (fall back to `model`): exact,
  then provider-prefixed key (`anthropic/…`, `openai/…`, …), then with a trailing
  date suffix stripped (`-2025-04-14`, `-20250514`), then with the account's
  model prefix stripped. Unknown → no price (`api_equiv_usd` null, UI "—" with a
  tooltip "no price for model X — add an override"). Matching rules beyond these
  are the builder's call; every rule needs a table test.
- **Formula:** `input×in + output×out + cached×cache_read + cache_write×cache_write`
  (the four disjoint columns of `usage.Event`). A missing cache price falls back
  to the input price.

### 5.1a Admin-managed price list (Phase 1, user decision)

The embedded snapshot is the fallback; an admin can replace it from the system
settings, in two ways:

- **From a URL:** a stored setting `pricing_source_url` (default: LiteLLM's raw
  `model_prices_and_context_window.json` on GitHub; any http(s) URL, e.g. an
  internal mirror). A button "Load now" fetches it **on demand only** — no
  schedule, so on-prem deployments without internet are unaffected.
- **Upload:** the admin uploads the same JSON format as a file.

Either way the gateway applies the same filter as the snapshot generator
(chat-mode entries of the served providers, price fields only), validates that at
least one model parses, and stores the filtered table in the database as the
**active price list** with its source (`url` / `upload`), the URL or file name,
the load time and the model count. The active list replaces the embedded
snapshot; "Reset to built-in" deletes it. Overrides still win over either.
`Table.Version()` includes the active list's identity, so cost caches refresh.
Limits: response/upload ≤ 20 MB, fetch timeout 30 s, redirects followed within
http(s) only; a failed load leaves the active list unchanged and reports the
error. Admin only (system settings gate).

### 5.2 API-equivalent and API-key cost (Phase 1)

- Read-time, in the portal layer next to `attachUsageCost`: each vendor row
  (`account_id != ""`, token-metered) gets transient `api_equiv_usd`.
- For an **api_key** account: `vendor_cost_eur = api_equiv_usd / currency_usd_per_eur`.
  If `currency_usd_per_eur` is not set (≤ 0) the EUR figure is unavailable and the
  UI shows the USD figure only.
- OpenRouter / Kilo / Custom: OpenRouter models are covered by LiteLLM's
  `openrouter/` entries; Custom and Kilo only via overrides.

### 5.3 Subscription price (Phase 2)

- New table `vendor_account_prices` (`account_id`, `valid_from`, `monthly_price`,
  `currency` `EUR|USD`, `manual_factor` nullable). Append-only history: a price
  change writes a new row, so past requests keep the price valid at their time.
- **The price form has a currency selector (€ / $)** next to the amount, because
  subscriptions are billed in either (user requirement). The chosen currency is
  stored with the price row and shown back as entered; it never gets converted
  on save. Default selection: € (the gateway's base unit). Converting a $ price
  to EUR uses the system `currency_usd_per_eur` at read time; when that factor
  is unset, the account's costs are shown in $ only, and the form says so.
- Read and written under the **operate** gate of the vendor matrix (vendor doc
  §8.1: the owner, or a co-manager at `shared` or `full`). It is not a credential,
  so the credential gate does not apply. Shown only to those who pass that gate; a
  requester sees the resulting per-request cost (same reasoning as energy price,
  telemetry §8.4.5).
- `window_price(t) = monthly_price × window_minutes / (30.4375 × 1440)` in the
  price's own currency (converted to EUR by `currency_usd_per_eur` at read time;
  no factor → display in the price's currency only). `window_minutes` comes from
  the vendor (§5.4); a 7-day window is 10080 minutes.

### 5.4 Recording window readings (Phase 2)

At the `recordUsage` choke point the header scrape already parses the weekly
window (§5.1 vendor doc); today it runs **after** `Record`
(`inference_complete.go` ~897/908), so the parse moves before it. The event
additionally stores, for subscription accounts only (new `usage_events` columns,
default −1/null; non-vendor rows untouched):
- `vendor_window_pct` (float, −1 unknown) — the long-window utilization the
  response headers reported;
- `vendor_window_reset_at` (nullable) — identifies the window;
- `vendor_window_minutes` (int, 0 unknown) — the window length. Codex sends
  `x-codex-secondary-window-minutes` (seen values 1440 / 10080 / 43200, see
  compatibility doc §9.5/9.6), which the scrape does not read yet and now must;
  Anthropic's `-7d-` window is 10080 by definition.

Only the **default** limit family is recorded (Codex `x-codex-secondary-*`,
Anthropic `unified-7d`). A Codex response that also carries a model-specific
family (`x-codex-<id>-*`, `codex_window_cache.go`) marks the row
`vendor_window_family_other = true`: such rows are **excluded from calibration**
(their usage may not move the default window) but are priced with the default
window's factor like any other row — an accepted approximation (designer's call).

**VERIFY-LIVE first step of Phase 2:** whether the header reading includes the
request that carries it. For a streamed response the headers arrive before any
output, so the reading most likely reflects the state at request **start**. The
builder confirms against a live account (or, without one, assumes "start") and
the calibration orders by the matching time: start time = `created_at −
latency_ms` when the reading is a start-reading, `created_at` otherwise. The
choice is one constant so a later live finding flips it.

### 5.5 Learning the factor (Phase 2)

Unit: **k = window-percentage-points per USD of API-equivalent**, per account, per
window (keyed by `vendor_window_reset_at`).

- Order an account's subscription rows (excluding `family_other` rows) by the
  reading time chosen in §5.4. A **segment** is a pair of consecutive rows *with
  known readings in the same window* whose gap is ≤ `G` (default 10 min). Segment
  Δ% = pct₂ − pct₁ (clamped ≥ 0). Segment USD = the API-equivalent that the
  window rise between the two readings reflects: with start-readings, the rows
  whose start lies in [t₁, t₂) (the request at t₁ is in it, the one at t₂ is
  not); with end-readings, the rows completed in (t₁, t₂]. Rows with unpriced
  models break the chain (their USD is unknown).
- **Ratio of sums**, not a per-segment median, because 1-point quantization makes
  single segments mostly 0 or 1: `k_week = Σ Δ% / Σ USD` over accepted segments.
- **Outlier rejection** (outside usage): a segment whose Δ% exceeds
  `max(1 point, R × k_prev × USD)` (R default 3, `k_prev` the previous window's
  factor) is dropped and counted as "unexplained".
- **Minimum evidence:** a window's factor is *established* once Σ USD ≥ `U_min`
  (default $5) and Σ Δ% ≥ 3 points. Until then rows use the most recent
  established factor of the account; failing that the account's `manual_factor`;
  failing that no subscription share (API-equivalent only).
- **The factor is computed on the read path, from `usage_events` alone** — the
  rows already carry the readings (§5.4) and the tokens, so nothing is
  accumulated on the record path and the record path needs no price table.
  Consequence: k is always learned with **today's** prices, so a price-table or
  override change re-prices API-key rows *and* re-learns k consistently
  (subscription shares do not drift by the price ratio). Past API-key rows
  re-price on an override change — the same rule the energy price follows.
- A per-(account, window) **cache** of the computed calibration (`sum_delta_pct`,
  `sum_usd`, `dropped_delta_pct`, `first_pct`, `last_pct`, `total_usd`) keeps
  reads cheap: closed windows are computed once, the open window is recomputed
  on a short TTL. The cache is a cache, never the source of truth: it is keyed
  additionally by a price-table version (snapshot revision + override hash) and
  is dropped when that changes. In-process or a table is the builder's call.
- `G`, `R`, `U_min` are constants (not settings) in v1.

**Per-request cost:** `vendor_cost = api_equiv_usd × k/100 × window_price`
with the k of the row's own window (or the fallback above). A row's figure can
therefore still move until its window's factor is established — accepted, labelled
"estimate".

**Control figure (approach 1):** per window, `(last_pct − first_pct)/100 ×
window_price` = what the window's observed rise is worth, shown next to the
summed per-request estimates; the difference is labelled "not explained by gateway
requests (outside use or estimation error)".

The short window (5-hour / Codex primary) is not used for cost. An account that
never reports a long window uses `manual_factor` or shows API-equivalent only.

### 5.6 Credit plans (Phase 2)

When the account's snapshot has spend control (`spend_limit` known, unit credits)
the credit figure is the billing quantity. With the traffic-coupled pull of §5.8
the gateway gets a credit reading about every 10 minutes while the account is in
use, so credit plans are learned like the window method:

- Every successful pull (automatic, on-view, manual, models refresh) appends a
  **credit reading** (`at`, `spend_used`, `spend_limit`, `spend_reset_at`) to a new
  table, kept 90 days.
- Factor unit: **credits per USD of API-equivalent**, per credit period (keyed by
  `spend_reset_at`). Segments are consecutive readings ≤ `G_credit` (default
  20 min) apart; segment USD = API-equivalent of the account's rows created in
  (t₁, t₂]. Same ratio-of-sums, outlier rule (R = 3) and fallback chain
  (previous period → `manual_factor` → none); established at Σ USD ≥ $5 and
  Σ Δ ≥ 3 credits.
- Per-request cost = `api_equiv_usd × k_credit × monthly_price / spend_limit`.
- **Account total (exact):** `spend_used / spend_limit × monthly_price` for the
  current period, shown in the costs panel, with the period dates. Assumes the
  credit period equals the billing month (designer's call).
- A credit plan that also reports a long window uses the credit method (credits
  are what it is billed in).

### 5.7 Where it shows (Phase 1 + 2)

**One "Cost" column for everything (user decision).** The Activity list already
has a cost column, today filled with energy cost. It becomes the general cost of
a request: energy cost for a self-hosted row, vendor cost for a vendor row (a
vendor row has no energy, so the two never mix within one row).

Wire shape: `cost_eur` keeps its meaning (energy cost) for API compatibility and
for the `CostBudget` invariant; new **transient** fields `api_equiv_usd`,
`vendor_cost` + `vendor_cost_unit` (`EUR`, or `USD` when it cannot be converted,
§10) and `vendor_cost_method` (`api_price` | `learned` | `fallback_learned` |
`manual` | `none`). The **frontend** shows energy cost + vendor cost in the one
column.

- **Activity table:** the cost cell of a vendor row shows the vendor cost in the
  user's currency unit; subscription methods prefixed with "≈". Tooltip:
  API-equivalent in USD, method, the window's factor and evidence (Σ USD).
- **Activity groups and stat tiles:** the cost figures become the sum of energy
  and vendor cost, with a tooltip/breakdown "energy X · providers ≈ Y". Totals
  over many rows use the same per-row rule (per window factor), so the builder
  needs an aggregate path that groups by (account, window) rather than re-pricing
  row by row in Go for large ranges. Figures that cannot be converted to EUR are
  shown as a separate "+ X $" rather than summed.
- **Budgets stay energy-only** (display only, §2). The documented invariant
  "`CostBudget` matches every displayed cost" therefore no longer holds for
  totals that include vendor cost; the docs state this until the soft-limit
  follow-up brings vendor cost into limits.
- **Scope (user decision):** unchanged rules. Everyone sees the cost of their
  **own** requests, whatever account served them (own or someone else's
  subscription, api key); admins see other users' requests through the existing
  Activity user filter.
- **Vendor account detail — "Costs" panel** (under "Usage & limits"):
  ccusage-like table, switchable day / week / month, columns: requests, input /
  output / cache read / cache write tokens, API-equivalent (USD), cost (≈ for
  subscriptions); a per-model breakdown toggle; for subscriptions a line
  "Subscription value <month>: API-equivalent X $ at price Y € → Z×" and the
  per-window control figure (§5.5).
  - **Who sees it:** the account's owner and its co-managers (operate gate). The
    figures cover **all** requests on the account, whoever sent them.
  - **Per-user breakdown (user decision):** a "by user" toggle shows each user's
    totals on this account (name, requests, tokens, API-equivalent, cost) to the
    owner. Totals only — no individual requests, prompts or timestamps of other
    users. Service-token requests appear under the service's name.
  - A user who only *uses* someone else's shared account does not get the panel
    there; they see their own requests' costs in the Activity list.
  - This is a new, narrow read: an aggregate over `usage_events` filtered by
    `account_id`, gated by the vendor matrix, not a widening of the Activity
    scope.
- **Dashboard vendor card:** "<month>: ≈ X € · API-equivalent Y $" (same
  account-wide figures, same audience as the panel).
- i18n de/en for every new string; the "≈"/estimate wording must be present in
  both.

### 5.8 Traffic-coupled usage pull (Phase 2, user decision)

Today the active usage pull (vendor doc §5.2, §5.5) runs only when someone opens
or refreshes the account view; a background refresher was deliberately not built
because the endpoint is reverse-engineered and ToS-restricted. Cost needs fresh
credit figures, so the pull becomes **coupled to the account's own traffic**:

- After a request served by an account with an active pull (OpenAI or Anthropic
  subscription, OpenRouter or Kilo key) **and** the account's switch "Fetch usage
  automatically" on, the gateway starts **one background pull** if the last
  active pull (the existing in-memory per-account time of §5.5) is older than
  **10 minutes**. Single-flight per account; best-effort; never delays or faults
  the request; Debug log only.
- No traffic → no pull. No timer, no loop.
- The pull is the existing `RefreshVendorAccountUsage` path minus the principal
  gate (it runs as the system on behalf of the request that just used the
  account; token renewal follows the same rules the serving path already uses).
- **The switch:** a per-account flag (`vendor_accounts.auto_usage_refresh`,
  default off for every existing account). Saving the **first** subscription
  price turns it on (the form says so); the owner or a co-manager (operate gate)
  can turn it off. Shown with the price form.
- Docs: the "background refresher is deliberately not built" passage in the
  vendor doc §5.4/§5.5 is rewritten to describe this opt-in, traffic-coupled pull
  and its reasoning (no idle polling, frequency bounded by the TTL).

## 6. API surface (outline; exact shapes are the builder's)

- Usage rows / groups / stats DTOs: the new transient fields (§5.7).
- `GET /api/portal/vendor-accounts/{id}/costs?period=day|week|month&from&to&by=model|user`
- `GET|PUT /api/portal/vendor-accounts/{id}/price` (history read, append on PUT).
- System settings: price overrides (admin), snapshot revision (read-only).

## 7. Testing

- Price lookup and formula: table tests incl. date suffix, prefixed names, missing
  cache prices, unknown model.
- Calibration: synthetic sequences with 1-point quantization, concurrent
  completions, window reset, outside-use spikes (rejected), too little evidence
  (fallback chain), credit pull intervals.
- Store: migrations on SQLite and Postgres.
- Portal: DTO fields, scope (shared user sees own rows only), price visibility.
- Frontend: Activity cell/tooltip, costs panel, dashboard card, settings override
  table; `format:check`.

## 8. Phases

- **Phase 1:** §5.1, §5.2, §5.7 for API-equivalent + api_key cost, settings UI for
  overrides, docs.
- **Phase 2:** §5.3–§5.6, subscription columns in §5.7, vendor price UI, docs.

Each phase is shippable on its own (one PR each, or one PR with both — builder's
call with the user).

## 9. Left open / follow-ups

- Soft limits with tolerance on estimated vendor cost (needs a store-side aggregate
  like `UsageAggregateSince` that applies the per-window factor; v1 keeps all
  pricing inputs queryable to allow it).
- A scheduled price-list refresh (v1 loads only when an admin clicks).
- Service tiers, 1-hour cache writes, non-token vendor units.
- Durable docs: fold this into `docs/architecture/cross-cutting/external-vendor-accounts.md`
  §5, telemetry §8.4.5, data-model, api-surface, an ADR for "vendor cost is a
  read-time estimate from a learned factor", and glossary entries.

## 10. Calls made by the designer (not discussed with the user)

- `cost_eur` stays energy cost on the wire; the UI sums energy and vendor cost
  into the one cost column (the user decided one column).
- Co-managers see the account cost panel like the owner; per-user figures are
  totals only.
- Long window only (not 5-hour), its length from the vendor (`window-minutes`);
  30.4375 days per month.
- Factor per window, computed on the read path from `usage_events` with a
  versioned cache; fallback chain previous-window → manual → none. Price changes
  re-price history (API-key rows and the learned k alike).
- Rows on a model-specific Codex limit family are excluded from calibration and
  priced with the default window's factor.
- Header reading assumed to reflect the request start until verified live.
- Constants G = 10 min, R = 3, U_min = $5 / 3 points.
- Credit plans: credit readings from every pull (90 days kept), learned per
  credit period with G_credit = 20 min; exact account total per period.
- Auto pull: 10-minute minimum spacing, switch on with the first price.
- Price history table; price read/written under the operate gate, visible only
  to those who pass it; € / $ selector, default €.
- Embedded filtered LiteLLM snapshot as fallback; admin can load a replacement from a stored URL or by upload (on demand only, 20 MB / 30 s limits); overrides win over both.
- Cache writes priced at the 5-minute rate.
- When a figure cannot be converted to EUR (USD price or API-equivalent without
  `currency_usd_per_eur`), the DTO carries it with its unit and the UI formats it
  in that unit (the frontend's USD units exist only with the factor today, so the
  builder adds a plain-USD formatter).
