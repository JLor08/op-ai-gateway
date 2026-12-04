# Vendor Cost Display Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Show what vendor-account requests cost: the list-price API-equivalent for every priced vendor request (real cost for api-key accounts), and an estimated share of the monthly subscription price for subscription accounts, learned per account from the vendor's long usage window.

**Architecture:** A new leaf package `internal/pricing` holds an embedded, filtered LiteLLM price snapshot plus admin overrides and prices a token tuple. The portal layer prices vendor rows and aggregates **at read time**, the way it prices energy today; cost is never stored. Phase 2 stores the vendor's long-window reading on each `usage_events` row, a per-account price history and a credit reading per usage pull; a traffic-coupled background pull keeps credit figures fresh; the portal learns a per-window (or per-credit-period) factor from those readings, behind a versioned cache.

**Tech Stack:** Go (SQLite + Postgres through `internal/store`'s dialect), React + TypeScript + vitest (`gateway/frontend`), `go:embed`.

**Spec:** `docs/superpowers/specs/2026-12-04-vendor-cost-display-design.md` — read it before any task; section references (§) below point into it.

## Global Constraints

- Every new source file starts with the two SPDX lines used repo-wide (`// SPDX-License-Identifier: AGPL-3.0-only` / `// Copyright (C) 2026 OnPrem AI Gateway contributors`; `<!-- … -->` in Markdown).
- No idle polling of vendors: the only new vendor call is the traffic-coupled usage pull (Task 9), spaced >= 10 minutes per account and only after a served request.
- Display only: vendor cost must NOT enter `CostBudget`, `UsageAggregateSince`, `PrincipalLimiter` or any client-facing limit header.
- `cost_eur` on every DTO keeps its meaning (energy cost). Vendor cost travels in new transient fields; the frontend adds the two into the one cost column.
- No mandatory network access: prices come from the embedded snapshot, an admin-loaded price list (URL fetch only on an admin's click, or upload) and the overrides.
- Every user-visible string in both `de` and `en` (`gateway/frontend/src/i18n.ts`); a subscription-derived figure is always marked as an estimate ("≈").
- New internal import edges go into `gateway/backend/internal/archtest/arch_test.go` `allowedDeps` in the same commit (run `go test ./internal/archtest/` yourself).
- Store changes run against SQLite AND Postgres: set `OP_AI_GATEWAY_TEST_POSTGRES_DSN` like CI, otherwise the Postgres subtests skip silently.
- Next migration numbers are **121** (Task 2b) and **122** (Task 7) — re-check `migrations` in `internal/store/migrate.go` against `origin/main` before the PR and renumber if main moved.
- Frontend gates before every push: `npm run test`, `npm run build`, `npm run lint`, `npm run format:check` (in `gateway/frontend`). No ES2023 lib calls (`findLast` etc.).
- Go gates: `golangci-lint fmt --diff` and `golangci-lint run` per module, `go test ./...` in `gateway/backend`.
- Commits, PR text and repo docs in English. Never commit to `main`; work stays on `feat/vendor-cost-display`.
- `docs/superpowers/**` must be folded into `docs/architecture/` and deleted before the PR (Task 15).

## Review Focus

1. **Subscription account with no price set** — rows show the API-equivalent only, no € figure, method `none`; nothing renders as 0 €.
2. **Model the table does not know** (new model, Custom/Kilo vendor without override) — row shows "—" with the "add an override" hint; aggregates leave it out of the USD/€ sums and report an `unpriced_requests` count instead of silently undercounting.
3. **`currency_usd_per_eur` unset** — USD figures (API-key cost, USD-priced subscriptions) stay in USD, are never summed into € totals, and render as a separate "+ $ x".
4. **Window reset or a falling percentage mid-sequence** — a new `reset_at` starts a new window; a negative Δ% never produces a negative cost or a negative factor.
5. **Shared account access to the cost report** — a user who only uses someone else's account gets 403 from `/costs` and `/price`; the owner's by-user breakdown includes service-token rows (under the service name) and rows of deleted users (stable placeholder name).

---

## Phase 1 — Price table, API-equivalent, API-key cost

### Task 1: `internal/pricing` — embedded table, lookup, cost formula

**Files:**
- Create: `gateway/backend/internal/pricing/pricing.go`, `gateway/backend/internal/pricing/lookup.go`, `gateway/backend/internal/pricing/litellm_snapshot.json`, `gateway/backend/internal/pricing/pricing_test.go`
- Create: `scripts/update-model-prices.sh` (curl + jq: fetch LiteLLM `model_prices_and_context_window.json` at a pinned commit, keep entries with `mode == "chat"` and `litellm_provider` in `openai, anthropic, gemini, xai, openrouter`, keep only the price fields below, write sorted JSON with a top-level `"_meta": {"source_commit", "fetched_at"}`)
- Modify: `Makefile` (target `update-model-prices` running the script), `THIRD-PARTY-NOTICES.md` (LiteLLM price data, MIT), `gateway/backend/internal/archtest/arch_test.go` (`"internal/pricing": {}`)

**Interfaces:**
- Produces:
  ```go
  type Price struct {
      InputPerToken, OutputPerToken, CacheReadPerToken, CacheWritePerToken float64 // USD
      InputPerTokenAbove200k, OutputPerTokenAbove200k float64                   // 0 = no tier
  }
  type Tokens struct{ Input, Output, CacheRead, CacheWrite int64 }
  type Table struct{ /* unexported */ }
  func Embedded() *Table
  func (t *Table) WithOverrides(o map[string]Price) *Table   // returns a new table; overrides win
  func (t *Table) Lookup(vendor, model, accountPrefix string) (Price, bool)
  func (t *Table) Version() string                          // snapshot source_commit + ":" + hex sha256 of canonical overrides ("" overrides → "-")
  func (t *Table) SnapshotInfo() (commit string, fetchedAt string)
  func (p Price) CostUSD(tk Tokens) float64
  func LongContext(tk Tokens) bool                          // Input+CacheRead+CacheWrite > 200000
  func ParseOverrides(raw string) (map[string]Price, error)  // JSON {"<model>": {"input","output","cache_read","cache_write"}} in USD per 1M tokens
  func FormatOverrides(o map[string]Price) string            // inverse, stable key order
  ```

- [ ] **Step 1: Generate the snapshot** — run `make update-model-prices`; commit the resulting JSON (expect well under 1 MB; if larger, tighten the filter).
- [ ] **Step 2: Write the failing tests** in `pricing_test.go`:
  - `TestCostUSDFourColumns`: `Price{1e-6, 2e-6, 0.1e-6, 1.25e-6, 0, 0}.CostUSD(Tokens{1000, 500, 10000, 2000})` == `0.001 + 0.001 + 0.001 + 0.0025` (within 1e-12).
  - `TestCostUSDMissingCachePricesFallBackToInput`: cache prices 0 → cache tokens billed at `InputPerToken`.
  - `TestCostUSDAbove200kTier`: with tier prices set and `Input+CacheRead+CacheWrite = 200001`, input and output use the tier prices; at exactly 200000 they do not.
  - `TestLookupRules` (table test, using a small table built from a test JSON via an unexported constructor): exact `claude-sonnet-4-5` hits; `anthropic/claude-sonnet-4-5` key hit for vendor `anthropic`; dated `gpt-4.1-2025-04-14` and `claude-opus-4-1-20250805` fall back to the undated key; `myprefix-gpt-4.1` with accountPrefix `myprefix` hits `gpt-4.1`; `openrouter/anthropic/claude-sonnet-4-5` hits for vendor `openrouter`; unknown → `false`.
  - `TestOverridesWin`: an override for a model present in the snapshot replaces its price; an override for an unknown model makes it priced.
  - `TestParseOverridesRejects`: negative price, non-JSON, empty model key → error; per-1M input `3` parses to `InputPerToken == 3e-6`.
  - `TestVersionChangesWithOverrides`: two different override maps → different `Version()`; same map in different insertion order → same.
  - `TestEmbeddedHasCoreModels`: `Embedded().Lookup("anthropic", "claude-sonnet-4-5", "")` and `("openai", "gpt-4.1", "")` are found (pick two model ids present in the generated snapshot).
- [ ] **Step 3: Run** `cd gateway/backend && go test ./internal/pricing/` — expect FAIL (undefined).
- [ ] **Step 4: Implement.** Lookup order (stop at first hit): exact `model`; `<litellm_provider>/<model>` for the vendor's provider name (`openai`, `anthropic`, `gemini` for `google`/`google_native`, `xai`, `openrouter`); `model` with `accountPrefix + "-"` stripped, then the two previous rules on it; then each of those with a trailing date suffix (`-\d{4}-\d{2}-\d{2}` or `-\d{8}`) stripped. Overrides are matched by exact model name before the snapshot.
- [ ] **Step 5: Run** `go test ./internal/pricing/ ./internal/archtest/` — PASS.
- [ ] **Step 6: Commit** `feat(pricing): embedded LiteLLM price table and token cost`.

### Task 2: Price overrides as a system setting + settings UI

**Files:**
- Modify: `gateway/backend/internal/portal/service_system_settings.go` (key `vendor_model_price_overrides`; validate with `pricing.ParseOverrides` on save; expose read-only `pricing_snapshot_commit` / `pricing_snapshot_fetched_at` in the settings read DTO), its test file
- Create: `gateway/backend/internal/portal/service_vendor_pricing.go` — `func (s *Service) priceTable(ctx context.Context) *pricing.Table` (embedded + overrides from settings; a read or parse error logs once and returns `pricing.Embedded()`; memoised per settings revision is optional)
- Modify: `gateway/backend/internal/archtest/arch_test.go` (`internal/portal` → `internal/pricing`)
- Modify: `gateway/frontend/src/api/system.ts`, `gateway/frontend/src/components/SystemSettings.tsx` (+ test), `gateway/frontend/src/i18n.ts`

**Interfaces:**
- Consumes: Task 1 `ParseOverrides`, `FormatOverrides`, `Embedded`, `WithOverrides`, `SnapshotInfo`.
- Produces: `(*portal.Service).priceTable(ctx) *pricing.Table` used by Tasks 3, 4, 10, 12.

- [ ] **Step 1: Failing backend tests:** saving `vendor_model_price_overrides` with a negative price → the settings save returns a validation error (same error type the other settings validations use); a valid value round-trips; `priceTable` with a stored override for `x-model` finds `x-model`; with a corrupt stored value returns a table where `x-model` is not found and the embedded models still are.
- [ ] **Step 2: Run** `go test ./internal/portal/ -run 'PriceOverride|PriceTable'` — FAIL.
- [ ] **Step 3: Implement** following how `energy_default_price_per_kwh` / `currency_usd_per_eur` are read and validated in the same file.
- [ ] **Step 4: Failing frontend test** in `SystemSettings.test.tsx`: an admin sees a "Model prices (USD per 1M tokens)" table (`de`: "Modellpreise (USD pro 1 Mio. Token)"), can add a row (model, input, output, cache read, cache write), save sends `vendor_model_price_overrides` as the JSON above; the snapshot line reads "Price list: LiteLLM <commit>, <date>".
- [ ] **Step 5: Implement**, run `npx vitest run src/components/SystemSettings.test.tsx` — PASS; run backend tests — PASS.
- [ ] **Step 6: Commit** `feat: admin price overrides for vendor models`.

### Task 2b: Admin-managed price list (stored URL or upload)

**Files:**
- Modify: `gateway/backend/internal/pricing/pricing.go` (+ test): `FilterLiteLLM(raw []byte) ([]byte, int, error)` — the same filter `scripts/update-model-prices.sh` applies (chat mode, providers openai/anthropic/gemini/xai/openrouter, price fields only), returning the filtered JSON and the model count; error when zero models parse; `FromJSON(filtered []byte, source string) (*Table, error)` builds a table whose `Version()` includes `source`
- Modify: `gateway/backend/internal/store/migrate.go` — migration **121** `pricing_price_list`: table `pricing_price_list(id integer primary key check (id = 1), source text not null, source_ref text not null, loaded_at timestamp not null, model_count integer not null, body text not null)` (single row). **Task 7's migration becomes 122** (Ruling R2).
- Create: `gateway/backend/internal/store/sqlite_pricing.go` (+ test): `ActivePriceList(ctx) (PriceList, bool, error)`, `SetActivePriceList(ctx, PriceList) error`, `ClearActivePriceList(ctx) error`; memory equivalent wherever the settings store has one
- Modify: `gateway/backend/internal/portal/service_vendor_pricing.go` (+ test): `priceTable` uses the active list (when present) instead of `pricing.Embedded()`, then overrides; new methods `PriceListStatus(ctx, principal) (PriceListStatusDTO, error)`, `LoadPriceListFromURL(ctx, principal) (PriceListStatusDTO, error)` (URL from setting `pricing_source_url`, default `https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json`), `UploadPriceList(ctx, principal, filename string, body io.Reader) (PriceListStatusDTO, error)`, `ResetPriceList(ctx, principal) (PriceListStatusDTO, error)`; all admin-only (the gate the system settings use)
- Modify: `gateway/backend/internal/portal/api.go`, `api_tracing_gen.go`, the system-settings HTTP handler file in `gateway/backend/internal/gateway/` (routes `GET /api/portal/system/price-list`, `POST /api/portal/system/price-list/load`, `POST /api/portal/system/price-list/upload` (multipart, field `file`), `DELETE /api/portal/system/price-list`; follow the existing system-settings route naming if it differs and note the final paths in the report)
- Modify: `gateway/frontend/src/api/system.ts`, `gateway/frontend/src/components/SystemSettings.tsx` (+ test), `gateway/frontend/src/i18n.ts`

**Interfaces:**
- Consumes: Task 1 table, Task 2 `priceTable` and settings.
- Produces:
  ```go
  type PriceListStatusDTO struct {
      Source     string `json:"source"`      // "builtin" | "url" | "upload"
      SourceRef  string `json:"source_ref"`  // URL, file name, or the snapshot commit for builtin
      LoadedAt   string `json:"loaded_at"`   // RFC 3339; snapshot fetched_at for builtin
      ModelCount int    `json:"model_count"`
      SourceURL  string `json:"source_url"`  // the stored pricing_source_url (default applied)
  }
  const priceListMaxBytes = 20 << 20
  const priceListFetchTimeout = 30 * time.Second
  ```
  Fetch rules: only `http`/`https`, redirects only to http(s), body read through `io.LimitReader(priceListMaxBytes+1)` (more → error `price_list.too_large`), non-2xx → `price_list.fetch_failed`, zero parsable models → `price_list.invalid`. A failed load or upload leaves the stored list untouched. Errors use the repo's `apierror` style and map to 400 (invalid/too large) or 502 (fetch failed).

- [ ] **Step 1: Failing tests:** `FilterLiteLLM` keeps a chat-mode anthropic entry with its four price fields and drops an `embedding`-mode entry and an unknown provider; zero models → error. Store (both dialects): set/get/clear round-trip, a second set replaces the row. Portal (with an `httptest` server): load from URL stores the list and `priceTable` now finds a model only that list has; a 404 → `price_list.fetch_failed` and the previous list stays; a body of 20 MB + 1 → `price_list.too_large`; `ftp://` URL → invalid; upload of a valid file → source `upload` with the file name; reset → source `builtin`; a non-admin gets 403 on all four; `Version()` changes after a load. Frontend: the settings section "Preisliste" / "Price list" shows source, date and model count, an editable "Quell-URL" / "Source URL" with "Jetzt laden" / "Load now", "Datei hochladen" / "Upload file", "Auf eingebaute zurücksetzen" / "Reset to built-in", and shows the backend error text on failure.
- [ ] **Step 2: Run** `go test ./internal/pricing/ ./internal/store/ ./internal/portal/ ./internal/gateway/ -run 'PriceList|FilterLiteLLM'` (Postgres DSN set) and `npx vitest run src/components/SystemSettings.test.tsx` — FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** — PASS; `go test ./internal/archtest/`.
- [ ] **Step 5: Commit** `feat: admin-managed price list from a stored URL or upload`.

### Task 3: API-equivalent and API-key cost on Activity rows

**Files:**
- Modify: `gateway/backend/internal/usage/query.go` (`Row` transient fields)
- Create: `gateway/backend/internal/portal/service_vendor_cost.go`, `gateway/backend/internal/portal/service_vendor_cost_test.go`
- Modify: `gateway/backend/internal/portal/service.go` (call `attachVendorCost` right after `attachUsageCost` wherever rows are returned)

**Interfaces:**
- Consumes: Task 2 `priceTable`; `routing.VendorAccount` (`Vendor`, `AuthType`, `ModelPrefix`) via `s.routes.VendorAccountByID` (or the existing accessor), resolved once per distinct account id.
- Produces:
  ```go
  // on usage.Row — transient, never selected or stored:
  APIEquivUSD      *float64 `json:"api_equiv_usd,omitempty"`
  VendorCost       *float64 `json:"vendor_cost,omitempty"`
  VendorCostUnit   string   `json:"vendor_cost_unit,omitempty"`   // "EUR" | "USD"
  VendorCostMethod string   `json:"vendor_cost_method,omitempty"` // api_price|learned|fallback_learned|manual|none
  // in portal:
  type vendorCostMethod string // constants for the five values above
  func (s *Service) attachVendorCost(ctx context.Context, rows []usage.Row)
  func vendorTokens(e usage.Event) pricing.Tokens // InputTokens, OutputTokens, CachedTokens, CacheWriteTokens
  func toEURIfPossible(amount float64, currency string, usdPerEUR float64) (float64, string)
  ```

- [ ] **Step 1: Failing tests** in `service_vendor_cost_test.go` (memory stores, as the neighbouring portal tests build them):
  - `TestAttachVendorCostAPIKey`: api-key OpenAI account, row with model priced at input 2e-6/output 8e-6, 1000/1000 tokens, `currency_usd_per_eur = 1.10` → `APIEquivUSD == 0.010`, `VendorCost ≈ 0.009091`, unit `EUR`, method `api_price`.
  - `TestAttachVendorCostNoFactor`: same, factor unset → `VendorCost == 0.010`, unit `USD`.
  - `TestAttachVendorCostUnknownModel`: `APIEquivUSD == nil`, `VendorCost == nil`, method `none`.
  - `TestAttachVendorCostSubscriptionPhase1`: subscription account → `APIEquivUSD` set, `VendorCost == nil`, method `none`.
  - `TestAttachVendorCostSkipsNonVendorAndNonTokenRows`: `AccountID == ""` or `BillingUnit != ""` → all four fields zero/nil.
  - `TestAttachVendorCostDeletedAccount`: account lookup not found → `APIEquivUSD` from `Lookup("", provider_model, "")` when that finds the model, `VendorCost == nil`, method `none`.
- [ ] **Step 2: Run** `go test ./internal/portal/ -run AttachVendorCost` — FAIL.
- [ ] **Step 3: Implement.** Model for lookup: `ProviderModel`, falling back to `Model`. Leave `cost_eur` untouched.
- [ ] **Step 4: Run** the tests — PASS; `go test ./internal/portal/ ./internal/usage/` — PASS.
- [ ] **Step 5: Commit** `feat: price vendor rows at read time (API-equivalent, api-key cost)`.

### Task 4: Vendor token aggregates for stats and groups

**Files:**
- Modify: `gateway/backend/internal/usage/query.go` (`Query.AccountID` exact filter; `VendorTokenBucket`; `StatTotals` fields), `gateway/backend/internal/usage/recorder.go` (interface + memory implementation)
- Modify: `gateway/backend/internal/store/sqlite_usage.go` (`usageWhere` honours `AccountID`; new `VendorTokenSums`)
- Modify: `gateway/backend/internal/portal/service.go` (`UsageStats`), `gateway/backend/internal/portal/service_usage_groups.go` (`UsageGroupDTO` + fold)
- Test: `gateway/backend/internal/store/` conformance-style test next to the existing usage-groups tests; `gateway/backend/internal/usage/` recorder test; portal tests for stats/groups.

**Interfaces:**
- Produces:
  ```go
  type VendorTokenBucket struct {
      Key           string     // group value; "" when groupBy == ""
      AccountID     string
      ProviderModel string
      LongContext   bool       // input+cached+write > 200000 on the row (pricing.LongContext)
      WindowResetAt *time.Time // Phase 2 (Task 7); always nil before migration 122
      Requests      int
      InputTokens, OutputTokens, CachedTokens, CacheWriteTokens int64
  }
  // usage.Store:
  VendorTokenSums(ctx context.Context, q Query, groupBy string) ([]VendorTokenBucket, error)
  // StatTotals additions (JSON):
  TotalAPIEquivUSD     float64 `json:"total_api_equiv_usd"`
  TotalVendorCostEUR   float64 `json:"total_vendor_cost_eur"`
  TotalVendorCostUSD   float64 `json:"total_vendor_cost_usd"`   // the part that could not be converted
  VendorUnpricedRequests int   `json:"vendor_unpriced_requests"`
  // UsageGroupDTO: the same four fields, snake_case without the "total_" prefix.
  // portal:
  func (s *Service) priceVendorBuckets(ctx context.Context, buckets []usage.VendorTokenBucket) map[string]vendorCostSums // keyed by Key
  type vendorCostSums struct{ APIEquivUSD, CostEUR, CostUSD float64; Unpriced int }
  ```
  `VendorTokenSums` filters `account_id <> '' AND billing_unit = ''` on top of the same `usageWhere` (scope and filters identical to `Stats`), groups by `(groupBy column, account_id, provider_model, long_context)`; `groupBy` uses `usageGroupColumn`. Phase 1 has no window column; Task 7 adds it to the GROUP BY.

- [ ] **Step 1: Failing store test** (`forEachDialect` pattern): three vendor rows on two models and one self-hosted row → two buckets with summed tokens; a row with 250000 input tokens lands in a separate `LongContext` bucket; `Query{AccountID: "acc-1"}` limits rows to that account (also in `Query`/`Stats`); a non-admin scope sees only their rows.
- [ ] **Step 2: Failing recorder test** with the same expectations against `usage.Recorder`.
- [ ] **Step 3: Failing portal tests:** `UsageStats` with one api-key row (0.010 USD, factor 1.10) → `TotalVendorCostEUR ≈ 0.009091`, `TotalAPIEquivUSD == 0.010`, `TotalCostEUR` unchanged (energy only); with an unknown-model row → `VendorUnpricedRequests == 1`; `UsageGroups(groupBy "model")` carries the same per group.
- [ ] **Step 4: Run** `go test ./internal/store/ ./internal/usage/ ./internal/portal/ -run 'VendorTokenSums|UsageStats|UsageGroups'` — FAIL.
- [ ] **Step 5: Implement**; pricing per bucket via `priceTable().Lookup` and `CostUSD` with `LongContext` deciding the tier (build `Tokens` so `LongContext` reproduces the flag: put the tier decision on the flag, not on the summed tokens). Subscription buckets: API-equivalent only in Phase 1.
- [ ] **Step 6: Run** the tests with the Postgres DSN set — PASS.
- [ ] **Step 7: Commit** `feat: vendor cost totals in usage stats and groups`.

### Task 5: Frontend — one cost column, totals breakdown

**Files:**
- Modify: `gateway/frontend/src/api/usage.ts` (row, group, stats types), `gateway/frontend/src/currency.ts` (+ test: `formatUsd(usd: number | undefined): string` → `"$ 0.0100"`, em dash for 0/undefined), `gateway/frontend/src/components/ActivityTable.tsx`, `ActivityGroups.tsx`, `StatTiles.tsx` (+ their tests), `gateway/frontend/src/i18n.ts`
- Create: `gateway/frontend/src/vendorCost.ts` (+ `vendorCost.test.ts`)

**Interfaces:**
- Consumes: Task 3/4 JSON fields.
- Produces:
  ```ts
  export function combinedCostEur(energyEur: number | undefined, vendorCost?: number, vendorUnit?: string): number
  export function formatCombinedCost(row: { cost_eur?: number; vendor_cost?: number; vendor_cost_unit?: string; vendor_cost_method?: string },
                                     unit: CurrencyUnit, factor: number): string // "≈ " prefix for learned|fallback_learned|manual; USD-unit vendor cost → formatUsd
  export function vendorCostTooltip(row: …, t: TFunction): string | undefined // API-equivalent $, method label; undefined for non-vendor rows
  ```

- [ ] **Step 1: Failing tests:** `vendorCost.test.ts` — energy 0.5 + vendor 0.2 EUR → 0.7; vendor USD unit → energy only in `combinedCostEur` and `formatCombinedCost` renders the USD part with `formatUsd`; method `learned` → output starts with "≈ ". `ActivityTable.test.tsx` — a vendor row with `vendor_cost` 0.009091 EUR renders "€ 0.0091" in the cost column and its tooltip shows "API-equivalent: $ 0.0100"/"API-Gegenwert: $ 0.0100"; an unpriced vendor row renders "—" with tooltip "No price for model <m> — add an override in the system settings" / "Kein Preis für Modell <m> — Override in den Systemeinstellungen anlegen". `StatTiles.test.tsx` — cost tile = energy + vendor EUR, tooltip "Energy € x · Providers ≈ € y" / "Strom € x · Anbieter ≈ € y", and a "+ $ z" suffix when `total_vendor_cost_usd > 0`. `ActivityGroups.test.tsx` — group cost cell uses the same combination.
- [ ] **Step 2: Run** `npx vitest run src/vendorCost.test.ts src/components/ActivityTable.test.tsx src/components/StatTiles.test.tsx src/components/ActivityGroups.test.tsx src/currency.test.ts` — FAIL.
- [ ] **Step 3: Implement.** Column ids stay `cost_eur` (no saved-layout migration); only the cell content changes.
- [ ] **Step 4: Run** the tests, then `npm run build && npm run lint && npm run format:check` — PASS.
- [ ] **Step 5: Commit** `feat(portal): one cost column for energy and vendor cost`.

### Task 6: Phase 1 docs

**Files:** `docs/architecture/cross-cutting/external-vendor-accounts.md` (new §5.6 "Cost: price table and API-equivalent"; update the "Deferred" paragraph in §5.4 and the "cost is 0" sentences in §4.2), `docs/architecture/cross-cutting/telemetry-usage-observability.md` §8.4.5 (vendor cost is read-time, separate field, budgets stay energy-only, the invariant now covers `cost_eur`, not the combined display), `docs/architecture/reference/api-surface.md` (new DTO fields, the four price-list routes of Task 2b), `docs/architecture/reference/data-model.md` (migration 121 `pricing_price_list`), `docs/architecture/reference/config-env.md` or the settings reference (`vendor_model_price_overrides`, `pricing_source_url`; the admin price list: built-in snapshot, URL load on click, upload, reset), `docs/architecture/09-architecture-decisions.md` (ADR: embedded LiteLLM snapshot + overrides, read-time vendor cost), `docs/architecture/12-glossary.md` ("API-equivalent"), `docs/architecture/05-building-block-view.md` (`internal/pricing`).

- [ ] **Step 1:** Write the sections; run `make lint-docs` — PASS.
- [ ] **Step 2: Commit** `docs: vendor price table and API-equivalent cost`.

---

## Phase 2 — Subscription share

### Task 7: Migration 122 — window readings, price history, credit readings, auto-pull switch

**Files:**
- Modify: `gateway/backend/internal/store/migrate.go` (`{version: 122, name: "vendor_cost", up: migration122Up}`)
- Create: `gateway/backend/internal/store/migration122_vendor_cost_test.go`
- Modify: `gateway/backend/internal/usage/recorder.go` (`Event` fields), `gateway/backend/internal/store/sqlite_usage.go` (`Record`, `scanUsageEvents`, `VendorTokenSums` GROUP BY adds `vendor_window_reset_at`), `gateway/backend/internal/routing/store.go` (types + interface), `gateway/backend/internal/routing/` memory store, `gateway/backend/internal/store/sqlite_vendor_accounts.go` (price methods; delete prices with the account)

**Interfaces:**
- Produces:
  ```go
  // usage.Event (stored):
  VendorWindowPct         float64    `json:"vendor_window_pct"`          // -1 unknown
  VendorWindowResetAt     *time.Time `json:"vendor_window_reset_at,omitempty"`
  VendorWindowMinutes     int        `json:"vendor_window_minutes"`      // 0 unknown
  VendorWindowFamilyOther bool       `json:"vendor_window_family_other"`
  // routing:
  type VendorAccountPrice struct {
      ID, AccountID string; ValidFrom time.Time
      MonthlyPrice float64; Currency string // "EUR" | "USD"
      ManualFactor *float64                 // window-% per USD; nil = none
      CreatedAt time.Time; CreatedBy string
  }
  VendorAccountPrices(ctx context.Context, accountID string) ([]VendorAccountPrice, error) // ValidFrom ascending
  AddVendorAccountPrice(ctx context.Context, p VendorAccountPrice) error
  // usage.Store:
  VendorAccountEvents(ctx context.Context, accountID string, from, to time.Time) ([]Event, error) // token-metered rows of the account, created_at in [from, to], ascending
  // routing (credit readings + switch):
  // VendorAccount gains AutoUsageRefresh bool (column vendor_accounts.auto_usage_refresh)
  type VendorCreditReading struct {
      AccountID string; At time.Time
      SpendUsed, SpendLimit float64; SpendResetAt *time.Time
  }
  AppendVendorCreditReading(ctx context.Context, r VendorCreditReading) error
  VendorCreditReadings(ctx context.Context, accountID string, from, to time.Time) ([]VendorCreditReading, error) // At ascending
  PruneVendorCreditReadings(ctx context.Context, before time.Time) error
  SetVendorAccountAutoUsageRefresh(ctx context.Context, accountID string, on bool) error
  ```
  Columns: `usage_events.vendor_window_pct real not null default -1`, `vendor_window_reset_at` (same type/dialect handling as other nullable timestamps in `usage_events`), `vendor_window_minutes integer not null default 0`, `vendor_window_family_other integer not null default 0`; index on `(account_id, created_at)` if none exists. Table `vendor_account_prices(id text pk, account_id text not null references vendor_accounts(id) on delete cascade, valid_from timestamp not null, monthly_price real not null, currency text not null, manual_factor real null, created_at timestamp not null, created_by text not null default '')` + index `(account_id, valid_from)`. `vendor_accounts.auto_usage_refresh integer not null default 0`. Table `vendor_account_credit_readings(account_id text not null references vendor_accounts(id) on delete cascade, at timestamp not null, spend_used real not null, spend_limit real not null, spend_reset_at timestamp null, primary key(account_id, at))`.

- [ ] **Step 1: Failing tests:** migration test (both dialects): pre-existing row reads back `-1/nil/0/false`; new row round-trips all four; prices insert/read ordered; credit readings append/read ordered and prune by time; an existing account reads `AutoUsageRefresh == false` and the setter round-trips; deleting the account deletes its prices and credit readings; `VendorAccountEvents` returns only that account's token rows in range, ascending; memory routing store and `usage.Recorder` pass the same expectations.
- [ ] **Step 2: Run** `go test ./internal/store/ ./internal/routing/ ./internal/usage/` with the Postgres DSN — FAIL.
- [ ] **Step 3: Implement** with `addColumnIfMissing` like migration 120.
- [ ] **Step 4: Run** — PASS. Also `go test ./internal/archtest/`.
- [ ] **Step 5: Commit** `feat(store): vendor window readings, price history, credit readings`.

### Task 8: Record the long-window reading on each vendor row

**Files:**
- Modify: `gateway/backend/internal/gateway/vendor_usage_scrape.go` (+ test), `gateway/backend/internal/gateway/inference_complete.go` (`recordUsage`)

**Interfaces:**
- Consumes: Task 7 `Event` fields; `collectCodexHeaders`, `codexDefaultFamily` from `codex_window_cache.go`.
- Produces:
  ```go
  type vendorWindowReading struct { Pct float64; ResetAt *time.Time; Minutes int; FamilyOther bool }
  func parseVendorWindowReading(provider string, h http.Header) (vendorWindowReading, bool)
  const hdrCodexSecondaryMinutes = "x-codex-secondary-window-minutes"
  ```

- [ ] **Step 1: Failing tests:** Anthropic `-7d-utilization: 0.4237`, `-7d-reset: <epoch>` → `Pct 42.37`, reset parsed, `Minutes 10080`; Codex `secondary-used-percent: 61`, `secondary-reset-at`, `secondary-window-minutes: 43200` → `Pct 61`, `Minutes 43200`; Codex without `window-minutes` → `Minutes 0`; Codex response that also carries `x-codex-gpt-6-luna-primary-used-percent` → `FamilyOther true`; no headers → `false`. In the `recordUsage` test harness used by the existing scrape tests: a vendor row recorded with those headers carries the four fields; a self-hosted row keeps `-1/nil/0/false`.
- [ ] **Step 2: Run** `go test ./internal/gateway/ -run 'VendorWindowReading|RecordUsage'` — FAIL.
- [ ] **Step 3: Implement.** Parse before building `event` (only when `target.VendorAccountID != ""` and `upstreamHeaders != nil`); reuse `parseScaledPercent` / `parseEpochSeconds`. The existing scrape stays where it is.
- [ ] **Step 4: Run** — PASS.
- [ ] **Step 5: VERIFY-LIVE note:** add a code comment and a line in the vendor doc (Task 15) that the reading is assumed to reflect the request **start** (headers precede a stream's output); the constant `windowReadingAtStart = true` lives in Task 10's file.
- [ ] **Step 6: Commit** `feat(gateway): store the vendor long-window reading on usage rows`.

### Task 9: Traffic-coupled usage pull and credit readings

**Files:**
- Modify: `gateway/backend/internal/portal/service_vendor_usage_refresh.go` (+ test), `gateway/backend/internal/portal/api.go`, `api_tracing_gen.go`, `gateway/backend/internal/gateway/inference_complete.go` (+ test), the snapshot write path of every pull (`storeVendorUsageSnapshot` in `service_vendor_discovery.go` and the Anthropic / api-key equivalents) to append a credit reading
- Create: `gateway/backend/internal/portal/vendor_usage_autopull.go` (+ test)

**Interfaces:**
- Consumes: Task 7 `AutoUsageRefresh`, `AppendVendorCreditReading`, `PruneVendorCreditReadings`; the existing `vendorUsagePullTracker` (`within`, `record`), `hasActiveVendorUsagePull`.
- Produces:
  ```go
  const vendorUsageAutoPullInterval = 10 * time.Minute
  const vendorCreditReadingRetention = 90 * 24 * time.Hour
  // portal.API:
  AutoRefreshVendorAccountUsage(accountID string) // non-blocking; never errors
  func (s *Service) pullVendorAccountUsage(ctx context.Context, acc routing.VendorAccount) (status, detail string) // RefreshVendorAccountUsage's pull body without the principal gate; RefreshVendorAccountUsage calls it after its gate
  func (s *Service) recordCreditReading(ctx context.Context, snap routing.VendorAccountUsage) // appends when SpendUsed and SpendLimit parse as decimals; prunes older than retention at most once per hour
  ```
  `AutoRefreshVendorAccountUsage` returns at once when: master flag off, account unknown, `!AutoUsageRefresh`, `!hasActiveVendorUsagePull`, `tracker.within(id, now, vendorUsageAutoPullInterval)`, or a pull for this account is already in flight (single-flight set). Otherwise it starts one goroutine with a 15 s context that calls `pullVendorAccountUsage`; failures are Debug-logged with the account id only. `recordUsage` calls `s.Portal.AutoRefreshVendorAccountUsage(target.VendorAccountID)` after the scrape, for vendor targets only, when `s.Portal != nil`.

- [ ] **Step 1: Failing tests:** with a fake vendor fetcher counting calls: switch off -> no call; switch on, last pull 11 min ago -> exactly one call; 100 concurrent `AutoRefreshVendorAccountUsage` calls -> one call (single-flight); last pull 3 min ago -> none; a fetcher that blocks does not block the caller (returns within 50 ms); a pull whose snapshot carries `spend_used "42.5"`, `spend_limit "6000"` appends one credit reading, a snapshot without spend control appends none; the manual `RefreshVendorAccountUsage` still enforces the operate gate (existing tests stay green). Gateway test: a served vendor request invokes the portal hook once; a self-hosted request does not.
- [ ] **Step 2: Run** `go test ./internal/portal/ ./internal/gateway/ -run 'AutoRefresh|CreditReading|RefreshVendorAccountUsage|RecordUsage'` — FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** — PASS, plus `go test -race ./internal/portal/ -run AutoRefresh`.
- [ ] **Step 5: Commit** `feat: traffic-coupled vendor usage pull and credit readings`.

### Task 10: Calibration engine (pure)

**Files:**
- Create: `gateway/backend/internal/portal/vendor_cost_calibration.go`, `gateway/backend/internal/portal/vendor_cost_calibration_test.go`

**Interfaces:**
- Produces:
  ```go
  const (
      windowReadingAtStart = true            // VERIFY-LIVE (spec §5.4)
      calibrationGap       = 10 * time.Minute
      calibrationOutlierR  = 3.0
      calibrationMinUSD    = 5.0
      calibrationMinDelta  = 3.0             // percentage points (window) or credits (credit plans)
      creditCalibrationGap = 20 * time.Minute
  )
  type calibrationReading struct{ At time.Time; Value float64 }
  type calibrationRow struct {
      Start, End  time.Time // Start = End - latency
      USD         float64
      Priced      bool
      HasReading  bool
      Pct         float64
      FamilyOther bool
  }
  type windowCalibration struct {
      SumDeltaPct, SumUSD, DroppedDeltaPct float64
      FirstPct, LastPct, TotalUSD          float64
      Established                          bool
  }
  func (c windowCalibration) Factor() float64 // SumDeltaPct / SumUSD; 0 when SumUSD == 0
  func calibrateWindow(rows []calibrationRow, kPrev float64) windowCalibration // readings taken from rows (HasReading && !FamilyOther), gap calibrationGap
  func calibrateReadings(readings []calibrationReading, rows []calibrationRow, kPrev float64, gap time.Duration, readingAtStart bool) windowCalibration // the shared core; credit plans pass pull readings, gap creditCalibrationGap, readingAtStart false
  ```

  Algorithm (the tests do not fully pin it):
  ```
  t(row) = Start if windowReadingAtStart else End
  sort rows by t
  readings = rows with HasReading && !FamilyOther
  FirstPct/LastPct = first/last reading's Pct; TotalUSD = Σ USD of priced rows
  for each consecutive pair (a, b) in readings:
      if t(b) - t(a) > calibrationGap: continue
      seg = rows (any, incl. FamilyOther and reading-less) with t in [t(a), t(b)) if atStart, else (t(a), t(b)]
      if any row in seg is !Priced: continue
      usd = Σ seg.USD; d = max(0, b.Pct - a.Pct)
      if usd == 0 && d == 0: continue
      if kPrev > 0 && d > max(1, calibrationOutlierR * kPrev * usd): DroppedDeltaPct += d; continue
      if usd == 0: DroppedDeltaPct += d; continue      // rise with no gateway spend = outside use
      SumDeltaPct += d; SumUSD += usd
  Established = SumUSD >= calibrationMinUSD && SumDeltaPct >= calibrationMinDelta
  ```

- [ ] **Step 1: Failing tests:**
  - `TestCalibrateCreditReadings`: readings every 10 min, 0.5 credits per $1 of rows created between them -> factor 0.5; a row created exactly at t2 belongs to (t1, t2].
  - `TestCalibrateQuantized`: 200 requests of $0.10 each, 2 s apart, pct rising 1 point every 5 requests (integer steps) → `Factor()` within 5 % of `2.0` (1 point per $0.50), `Established`.
  - `TestCalibrateOutsideUseDropped`: same plus one segment with a +6 point jump over $0.10 and `kPrev = 2` → jump counted in `DroppedDeltaPct`, factor still ≈ 2.
  - `TestCalibrateGapBreaksSegment`: two readings 30 min apart contribute nothing.
  - `TestCalibrateUnpricedBreaksSegment`.
  - `TestCalibrateFallingPctNoNegative`: pct goes 40 → 38 → 39 → `SumDeltaPct >= 0`, factor never negative.
  - `TestCalibrateTooLittleEvidence`: $2 total → `Established == false`.
  - `TestCalibrateStartOrdering`: two overlapping long requests — the USD of the request whose **start** precedes reading b is attributed to segment (a, b).
  - `TestCalibrateFamilyOtherExcludedFromReadings` but its USD is in the segment.
- [ ] **Step 2: Run** `go test ./internal/portal/ -run Calibrate` — FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** — PASS.
- [ ] **Step 5: Commit** `feat(portal): learn the subscription window factor from usage rows`.

### Task 11: Subscription cost resolver (rows and aggregates)

**Files:**
- Create: `gateway/backend/internal/portal/vendor_cost_resolver.go`, `gateway/backend/internal/portal/vendor_cost_resolver_test.go`
- Modify: `gateway/backend/internal/portal/service_vendor_cost.go` (Task 3) and the bucket pricing of Task 4 to use the resolver for subscription accounts; `gateway/backend/internal/portal/service.go` (resolver field on `Service`, a `ttlcache` instance)

**Interfaces:**
- Consumes: Task 7 store methods, Task 10 `calibrateWindow` and `calibrateReadings` and `calibrateReadings`, Task 2 `priceTable` (+ `Version()` for cache keys), `routing.VendorAccountUsage` (credit snapshot).
- Produces:
  ```go
  type windowKey struct{ AccountID string; ResetAt time.Time }
  type windowCost struct {
      Method       vendorCostMethod // learned | fallback_learned | manual | none
      Factor       float64          // window-% per USD
      WindowPrice  float64          // in Currency
      Currency     string
      Calibration  windowCalibration
  }
  func (s *Service) resolveWindowCost(ctx context.Context, acc routing.VendorAccount, resetAt *time.Time, minutes int, at time.Time) windowCost
  func windowPrice(monthly float64, minutes int) float64 // monthly * minutes / (30.4375 * 1440)
  func priceAt(prices []routing.VendorAccountPrice, at time.Time) (routing.VendorAccountPrice, bool) // latest ValidFrom <= at
  ```
  Rules: price = `priceAt(prices, windowStart)` where `windowStart = resetAt - minutes` (a row without a window uses its own `CreatedAt`); no price → `none`. Minutes unknown (0) → `none` unless `ManualFactor` set, in which case 10080 is assumed and method `manual`. Factor: this window's calibration if `Established` → `learned`; else the most recent earlier `Established` window of the account (look back at most 8 windows) → `fallback_learned`; else `ManualFactor` → `manual`; else `none`. Calibration input = `VendorAccountEvents(acc, windowStart - calibrationGap, resetAt)` mapped to `calibrationRow` with `USD` from the price table. Cache key `account|resetAt|table.Version()|priceRowID`; TTL 24 h for a window whose `resetAt` is in the past, 60 s otherwise. Per-row cost = `APIEquivUSD × Factor / 100 × WindowPrice`, converted with `toEURIfPossible`.
  **Credit plans** (snapshot has spend control and `SpendLimit` parses): the resolver uses `calibrateReadings` over `VendorCreditReadings` of the credit period (keyed by `SpendResetAt`; period start = the first reading with that reset, else 31 days before the reset) and the account's rows in that range; per-row cost = `APIEquivUSD × Factor × MonthlyPrice / SpendLimit`; same fallback chain and cache rules (key uses the period's reset).

- [ ] **Step 1: Failing tests:**
  - `TestWindowPrice`: 100 € monthly, 10080 min → `22.997…` (100 × 7 / 30.4375).
  - `TestResolveLearned`: seeded established window (factor 2, 100 €/month) → a $0.80 row costs `0.80 × 2 / 100 × 22.9979 ≈ 0.3680` EUR, method `learned`.
  - `TestResolveFallbackChain`: current window not established → previous window's factor, `fallback_learned`; none earlier and manual factor 1.5 → `manual`; neither → `none` (API-equivalent still set).
  - `TestResolvePriceHistory`: price changed mid-month → rows in a window that started before the change use the old price.
  - `TestResolveUSDPriceNoFactor`: USD price, factor unset → unit `USD`.
  - `TestResolveCacheInvalidatedByOverride`: changing `vendor_model_price_overrides` changes the result without waiting for the TTL.
  - `TestResolveCreditPlan`: established credit factor 0.5 credits/$, limit 6000, 100 €/month -> a $2 row costs `2 × 0.5 × 100 / 6000 ≈ 0.01667` €, method `learned`.
  - Stats/groups test: two subscription rows in two windows with different factors → total = per-window sum.
- [ ] **Step 2: Run** `go test ./internal/portal/ -run 'Resolve|WindowPrice|UsageStats|UsageGroups|AttachVendorCost'` — FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** — PASS (and the full `go test ./internal/portal/`).
- [ ] **Step 5: Commit** `feat(portal): subscription share per request and in totals`.

### Task 12: Price API (operate gate)

**Files:**
- Modify: `gateway/backend/internal/portal/api.go` (two methods), `gateway/backend/internal/portal/api_tracing_gen.go` (regenerate with the `go:generate` line in that file, or hand-edit to match), `gateway/backend/internal/gateway/portal_vendor_account_endpoints.go` (+ test)
- Create: `gateway/backend/internal/portal/service_vendor_price.go` (+ test)

**Interfaces:**
- Produces:
  ```go
  type VendorAccountPriceDTO struct {
      Current *VendorAccountPriceEntryDTO   `json:"current"`
      History []VendorAccountPriceEntryDTO  `json:"history"`
      USDConvertible bool                   `json:"usd_convertible"` // currency_usd_per_eur > 0
      AutoUsageRefresh bool                 `json:"auto_usage_refresh"`
  }
  type VendorAccountPriceEntryDTO struct {
      ValidFrom string `json:"valid_from"`; MonthlyPrice float64 `json:"monthly_price"`
      Currency string `json:"currency"`; ManualFactor *float64 `json:"manual_factor"`
  }
  type VendorAccountPriceInput struct {
      MonthlyPrice float64 `json:"monthly_price"`; Currency string `json:"currency"`
      ManualFactor *float64 `json:"manual_factor"`; ValidFrom *string `json:"valid_from"` // nil = now
      AutoUsageRefresh *bool `json:"auto_usage_refresh"` // nil = keep; the FIRST price stored turns it on unless explicitly false
  }
  VendorAccountPrice(ctx context.Context, principal auth.Token, id string) (VendorAccountPriceDTO, error)
  SetVendorAccountPrice(ctx context.Context, principal auth.Token, id string, in VendorAccountPriceInput) (VendorAccountPriceDTO, error)
  // routes: GET|PUT /api/portal/vendor-accounts/{id}/price
  ```
  Gate: `authorizeVendorAccountRead` then `authorizeVendorAccountOperate` for both verbs. Validation: `MonthlyPrice > 0`, `Currency ∈ {EUR, USD}`, `ManualFactor` nil or `> 0`, `ValidFrom` RFC 3339 and not more than 1 year in the future → 400 with the repo's error-code style (`vendor_price.invalid`).

- [ ] **Step 1: Failing tests:** owner PUT then GET round-trips; co-manager at `shared` may PUT; a user with only usage access gets 403 on GET and PUT; invalid currency `CHF` → 400; second PUT appends (history length 2, `current` = latest valid); the first PUT without `auto_usage_refresh` turns the switch on, a later PUT with `false` turns it off and a following PUT without the field keeps it off.
- [ ] **Step 2: Run** `go test ./internal/portal/ ./internal/gateway/ -run VendorAccountPrice` — FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** — PASS.
- [ ] **Step 5: Commit** `feat: subscription price per vendor account`.

### Task 13: Cost report API (account-wide, by model / by user)

**Files:**
- Modify: `gateway/backend/internal/portal/api.go`, `api_tracing_gen.go`, `gateway/backend/internal/gateway/portal_vendor_account_endpoints.go` (+ test)
- Create: `gateway/backend/internal/portal/service_vendor_cost_report.go` (+ test)
- Modify: `gateway/backend/internal/usage/query.go`, `recorder.go`, `gateway/backend/internal/store/sqlite_usage.go` (`VendorTokenSums` accepts groupBy `"day"`, bucketed by the local day for `Query.TZOffsetMinutes`; add that field if `Query` has none)

**Interfaces:**
- Produces:
  ```go
  type VendorCostQuery struct {
      Period string // day | week | month
      From, To time.Time
      By string     // "" | model | user
      TZOffsetMinutes int
  }
  type VendorCostReportDTO struct {
      Rows         []VendorCostRowDTO        `json:"rows"`
      Breakdown    []VendorCostBreakdownDTO  `json:"breakdown,omitempty"` // when By != ""
      Subscription *VendorSubscriptionValueDTO `json:"subscription,omitempty"`
      Windows      []VendorWindowControlDTO  `json:"windows,omitempty"`
      Credits      *VendorCreditPeriodDTO    `json:"credits,omitempty"`
  }
  type VendorCostRowDTO struct {
      PeriodStart string `json:"period_start"`; Requests int `json:"requests"`
      InputTokens, OutputTokens, CachedTokens, CacheWriteTokens int64 // json snake_case
      APIEquivUSD float64 `json:"api_equiv_usd"`; Cost float64 `json:"cost"`; CostUnit string `json:"cost_unit"`
      Estimated bool `json:"estimated"`; UnpricedRequests int `json:"unpriced_requests"`
  }
  type VendorCostBreakdownDTO struct { Key, Label string; /* same numeric fields as a row */ }
  type VendorSubscriptionValueDTO struct {
      Month string; APIEquivUSD, MonthlyPrice float64; Currency string; Ratio float64 // api_equiv converted / price; 0 when not convertible
  }
  type VendorWindowControlDTO struct {
      ResetAt string; Minutes int; ObservedPctRise float64
      ObservedCost, GatewayCost, UnexplainedCost float64; Currency string; FactorEstablished bool
  }
  type VendorCreditPeriodDTO struct { PeriodEnd string; Used, Limit string; Cost float64; Currency string }
  VendorAccountCosts(ctx context.Context, principal auth.Token, id string, q VendorCostQuery) (VendorCostReportDTO, error)
  // route: GET /api/portal/vendor-accounts/{id}/costs?period=&from=&to=&by=&tz_offset=
  ```
  Gate: read + operate (owner and co-managers). The query is built with `ScopeAll = true` and `AccountID = id` **inside the service** after the gate — it is not routed through `applyUsageScope`. By-user labels: user display name; service-token rows grouped by `service_id` under the service name; a deleted user → `"Deleted user (<first 8 of id>)"` / de `"Gelöschter Benutzer (…)"` resolved in the frontend from a `deleted: true` flag on the breakdown DTO. Day buckets are folded to ISO weeks (Monday) and calendar months in Go. Control figure per window in range: `ObservedCost = (LastPct − FirstPct)/100 × WindowPrice`, `GatewayCost` = Σ per-row cost in that window, `UnexplainedCost = max(0, Observed − Gateway)`. Credits block only when the account snapshot has spend control: `Cost = SpendUsed/SpendLimit × monthly price` (both parsed as decimals; unparsable → block omitted).

- [ ] **Step 1: Failing tests:** owner sees rows of two users with `by=user` (two breakdown entries, correct sums); a non-manager user gets 403; `period=week` folds 9 days into two ISO weeks; subscription block ratio = API-equivalent (converted) / monthly price; window control with 61 → 75 % on a 100 €/month weekly window = `0.14 × 22.9979 ≈ 3.22` observed; service-token rows appear under the service name; credit block `42.5/6000` at 100 € → `0.7083`.
- [ ] **Step 2: Run** `go test ./internal/portal/ ./internal/gateway/ ./internal/store/ -run 'VendorAccountCosts|VendorTokenSums'` (Postgres DSN set) — FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** — PASS.
- [ ] **Step 5: Commit** `feat: account cost report for vendor accounts`.

### Task 14: Frontend — price form, costs panel, dashboard line

**Files:**
- Modify: `gateway/frontend/src/api/vendorAccounts.ts` (+ test), `gateway/frontend/src/components/VendorAccountsView.tsx` (mount the two panels under `VendorAccountUsageSection` for viewers with operate rights — the same flag the share panel uses), `gateway/frontend/src/components/DashboardVendorUsage.tsx` (+ `Dashboard.vendorUsage.test.tsx`), `gateway/frontend/src/i18n.ts`
- Create: `gateway/frontend/src/components/VendorAccountPricePanel.tsx` (+ test), `gateway/frontend/src/components/VendorAccountCostsPanel.tsx` (+ test)

**Interfaces:**
- Consumes: Task 12 and 13 endpoints; Task 5 `formatUsd`, `formatCost`.
- Produces: `getVendorAccountPrice(id)`, `setVendorAccountPrice(id, input)`, `getVendorAccountCosts(id, params)` in `api/vendorAccounts.ts`.

UI copy (de / en):
- Price panel title "Abo-Preis" / "Subscription price"; fields "Preis pro Monat" / "Price per month" with a currency select "€" / "$" (default €), "Fester Faktor (optional)" / "Fixed factor (optional)" with help "Wochen-% pro 1 $ API-Gegenwert, wird genutzt solange kein Faktor gelernt ist" / "Window-% per $1 API-equivalent, used until a factor has been learned"; switch "Nutzung automatisch abrufen" / "Fetch usage automatically" with help "Fragt die Nutzung beim Anbieter ab, solange über dieses Konto gearbeitet wird, höchstens alle 10 Minuten" / "Asks the provider for usage while this account is in use, at most every 10 minutes" (shown only for accounts with an active pull); note when `usd_convertible` is false and $ is selected: "Ohne Umrechnungskurs werden die Kosten dieses Kontos in $ angezeigt." / "Without an exchange rate this account's costs are shown in $."
- Costs panel title "Kosten" / "Costs"; period switch "Tag | Woche | Monat" / "Day | Week | Month"; toggles "nach Modell" / "by model", "nach Benutzer" / "by user"; subscription line "Abo-Wert <Monat>: API-Gegenwert <x> $ bei <y> Abo-Preis → <z>×" / "Subscription value <month>: API-equivalent $<x> at <y> price → <z>×"; window line "Fenster bis <date>: <p> % verbraucht ≈ <a>, davon über Gateway ≈ <b>" / "Window until <date>: <p>% used ≈ <a>, via gateway ≈ <b>"; estimate footnote "≈ geschätzt aus dem Nutzungsfenster des Anbieters" / "≈ estimated from the provider's usage window".
- Dashboard card line "<Monat>: ≈ <x> · API-Gegenwert <y> $" / "<month>: ≈ <x> · API-equivalent $<y>" — only for accounts the viewer may operate (the card already reads the list; fetch `/costs?period=month` per qualifying card, once per minute at most, alongside the existing poll).

- [ ] **Step 1: Failing tests:** price panel saves `{monthly_price: 100, currency: "USD", manual_factor: null}` after choosing "$"; toggling the switch sends `auto_usage_refresh`; shows the no-rate note when `usd_convertible` false and $ chosen; costs panel renders day rows, switches to week, shows by-user breakdown with a deleted user label, shows "≈" for estimated rows and the subscription value line; panels absent for a non-operator viewer; dashboard card shows the month line.
- [ ] **Step 2: Run** `npx vitest run src/components/VendorAccountPricePanel.test.tsx src/components/VendorAccountCostsPanel.test.tsx src/components/Dashboard.vendorUsage.test.tsx src/api/vendorAccounts.test.ts` — FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the tests, then `npm run test && npm run build && npm run lint && npm run format:check` — PASS.
- [ ] **Step 5: Commit** `feat(portal): vendor price form, costs panel and dashboard line`.

### Task 15: Phase 2 docs, cleanup, PR readiness

**Files:** `docs/architecture/cross-cutting/external-vendor-accounts.md` (§5.6 extended: subscription share, factor learning, VERIFY-LIVE start-reading assumption, credit plans and credit readings, cost panel and its gate, by-user totals; §5.4/§5.5: replace "a background refresher is deliberately not built" with the opt-in traffic-coupled pull and its reasoning), `docs/architecture/cross-cutting/telemetry-usage-observability.md` (§8.4.1 new event columns), `docs/architecture/reference/data-model.md` (migration 122), `docs/architecture/reference/api-surface.md` (`/price`, `/costs`), `docs/architecture/09-architecture-decisions.md` (ADR: subscription share is a read-time estimate from a learned per-window factor), `docs/architecture/11-risks-and-technical-debt.md` (estimate quality, outside use, header shapes), `docs/architecture/12-glossary.md` ("subscription share", "window factor"). Then delete `docs/superpowers/`.

- [ ] **Step 1:** Write the sections; `make lint-docs` — PASS.
- [ ] **Step 2:** `git rm -r docs/superpowers` and check `git diff --name-only main...HEAD | grep -E 'docs/superpowers|implementation-status'` prints nothing.
- [ ] **Step 3:** Full gates: `make test`, `golangci-lint fmt --diff` + `run` per module, frontend `format:check`, `go test ./internal/archtest/`, store tests with the Postgres DSN, `make sonar-gate` (judge by branch findings).
- [ ] **Step 4: Commit** `docs: subscription share for vendor accounts`.
