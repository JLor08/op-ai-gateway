# Vendor Cost Limits Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Per-period vendor-cost limits with a tolerance band. There are three kinds:
1. owner → each other user on one account;
2. admin → one user or service across accounts;
3. owner → account total.

Enforcement happens after the serving vendor account is resolved.

**Architecture:**
- **Spend:** a new portal read `VendorSpend` prices a scope's period spend with the existing read-time pricer (`vendorPricer.priceBuckets`) and caches it for 30 s.
- **Gate:** the gateway's single resolve seam (`resolveTarget`, `internal/gateway/inference_resolve.go:55`) evaluates the applicable limits once `Target.VendorAccountID` is set.
  - It re-resolves inside the same group (kinds 1/3) or self-hosted only (kind 2).
  - Otherwise it returns a typed refusal, which every caller maps to 429.
- **Standing:** vendor readings are appended to the request's standing so the Claude Code and Codex renderers show warning and block.

**Tech Stack:**
- Go: `gateway/backend`, module `op-ai-gateway`, SQLite + Postgres, memory stores.
- React/TS: `gateway/frontend`, vitest.

**Spec:** `docs/superpowers/specs/2026-12-05-vendor-cost-limits-design.md`

## Global Constraints

**Limit fields**
- Kinds: 1 = owner per-user cap on an account, 2 = admin vendor budget per principal, 3 = owner total cap on an account. The strictest limit wins.
- Every limit has `amount > 0` (finite), currency `EUR`|`USD` (case-sensitive), period ∈ {`day`,`week`,`month`} (default `month`), and `tolerance_pct` ∈ [0,100] (default 10).
- Status of one limit: `ratio = spend/amount`.
  - `ok` if `ratio < 1`;
  - `warning` if `1 ≤ ratio < 1 + tol/100`;
  - `blocked` otherwise.

**Spend**
- Spend is the vendor cost exactly as the cost column prices it: api_price, learned, fallback_learned, manual and credit share.
- Rows with method `none` count 0. The API-equivalent never counts.
- Conversion uses `currency_usd_per_eur`. If it is unset, cost in the other currency counts 0, and the DTO carries `conversion_missing: true`.
- Periods: UTC calendar periods from `routing.PeriodStart` (`internal/routing/limit_period.go:51`), never local-day ranges.
- Scopes:
  - kind 1: `account_id = A` AND the principal. The owner is exempt from kind 1.
  - kind 2: the principal on any account.
  - kind 3: `account_id = A`.
  - A user principal uses `ScopeAll=false` + `UserID`. A service principal uses `HasServiceFilter=true` + `ServiceID`. Kind 3 uses `ScopeAll=true` + `AccountID`.

**Refusal**
- 429 with code `limit.vendor_cost_exceeded` and `X-Should-Retry: false`. A refused request writes no usage row.
- Messages (en; de in the frontend only where the portal shows them):
  - kind 2: "vendor cost budget exceeded; ask your gateway administrator to raise it";
  - kind 1: "your share of this vendor account is used up; ask the account owner to raise it";
  - kind 3: "this vendor account's cost limit is reached; ask the account owner to raise it".
  - No amounts of other users appear.

**Fallback (user decision)**
- Kinds 1/3 on a grouped account: only another member of the SAME group (exclusion re-resolve). Otherwise 429.
- Kinds 1/3 on a single account: 429, no fallback.
- Kind 2: re-resolve with vendor accounts skipped (self-hosted only). Otherwise 429.

**Fail-open:** a spend read error is a `Failed` reading, and the request is allowed.

**Visibility**
- Kind-3 figures go to a non-operator only when the account's `ShareUsageWithMembers` is true. Otherwise only status and reset.
- Kinds 1/2 figures are always the viewer's own.

**Engineering rules**
- New import edges must be listed in `internal/archtest` `allowedDeps`. Run `go test ./internal/archtest/ -count=1` yourself after any import change.
- Store changes run the Postgres leg: `OP_AI_GATEWAY_TEST_POSTGRES_DSN=postgres://postgres:postgres@127.0.0.1:55432/op_test?sslmode=disable`. Start the container `opgw-vendorcost-pg` (postgres:17-alpine, port 55432) only if it is absent and Docker is already running. Never start Docker Desktop.
- Commit messages: conventional commits, English, with a substantive body. NO "Co-Authored-By: Claude" or any Claude attribution.
- Frontend: all strings de + en. Run `npm run format:check`. The TS lib predates ES2023 (no `findLast`).

## Review Focus

1. A principal over kind 2 requesting a model that is also served self-hosted → it goes self-hosted. A purely self-hosted request is never checked. (Task 4)
2. A group where every member is over kind 1/3 → 429, never the earliest-free fallback. A blocked single account never lands on the user's own api-key account. (Task 4)
3. The limit currency differs from the cost currency and there is no factor → no crash, the cost counts 0, and `conversion_missing` is set. (Task 2)
4. The owner on their own account with a kind-1 cap → not limited by kind 1; kind 3 still applies. (Task 2)
5. A spend read error → the request is allowed. The failed vendor reading is not shown, and the energy reading still is. (Tasks 2, 5)

---

### Task 1: Storage for vendor cost limits

**Files:**
- Modify:
  - `internal/routing/store.go`: `LimitConfig` gets fields; new type and methods.
  - `internal/routing/memory_store.go`.
  - `internal/store/migrate.go`: migration 123 `vendor_cost_limits`.
  - `internal/store/sqlite_principal_limits.go`.
  - New `internal/store/sqlite_vendor_cost_limits.go`.
  - `internal/tracing/routingstore_gen.go`: regenerate or extend in the generated style.
- Test: the store conformance tests next to the existing principal-limits conformance test (find it with `grep -rn PrincipalLimits internal/store/*_test.go`).

**Interfaces — produces:**
```go
// routing.LimitConfig additions (zero = unset; IsZero stays true when all are zero)
VendorCostBudget         float64
VendorCostBudgetCurrency string  // "EUR" | "USD"
VendorCostBudgetPeriod   string  // routing.LimitPeriod*
VendorCostTolerancePct   float64

type VendorCostLimitScope string
const (
    VendorCostLimitPerUser VendorCostLimitScope = "per_user"
    VendorCostLimitTotal   VendorCostLimitScope = "total"
)
type VendorAccountCostLimit struct {
    AccountID    string
    Scope        VendorCostLimitScope
    Amount       float64
    Currency     string
    Period       string
    TolerancePct float64
    UpdatedAt    time.Time
}
// routing.Store
VendorAccountCostLimits(ctx context.Context, accountID string) ([]VendorAccountCostLimit, error) // 0..2 rows, ordered per_user, total
SetVendorAccountCostLimit(ctx context.Context, l VendorAccountCostLimit) error                    // upsert on (account_id, scope)
DeleteVendorAccountCostLimit(ctx context.Context, accountID string, scope VendorCostLimitScope) error // missing row = nil
```
Migration 123:
- `principal_limits` gets `vendor_cost_budget` (double precision, default 0), `vendor_cost_budget_currency` (text, default ''), `vendor_cost_budget_period` (text, default '') and `vendor_cost_tolerance_pct` (double precision, default 0).
- New table `vendor_account_cost_limits`:
  - columns `account_id` (FK `vendor_accounts(id)` ON DELETE CASCADE), `scope`, `amount`, `currency`, `period`, `tolerance_pct` and `updated_at`;
  - PK `(account_id, scope)`.
- Check how vendor-account deletion cascades today. If FKs are off in SQLite, delete the rows explicitly in the account delete path, as migration 122's tables do.

- [ ] **Step 1: Failing tests (SQLite + Postgres + memory via the conformance harness):**
  - `TestConformancePrincipalLimitsVendorBudget`: a set with all 4 new fields round-trips; a config with only vendor fields is not zero; all-zero is still zero.
  - `TestConformanceVendorAccountCostLimits`:
    - set `per_user` and `total` → both read back in that order;
    - a second set of `total` replaces it;
    - delete `per_user` → one row left;
    - delete a missing scope → nil;
    - deleting the account removes the rows.
- [ ] **Step 2: Run** `go test ./internal/store/ ./internal/routing/ -run 'VendorBudget|VendorAccountCostLimits' -count=1` (with DSN). Expect FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the same command plus `go test ./internal/archtest/ -count=1`. Expect PASS.
- [ ] **Step 5: Commit** `feat(store): vendor cost limits and the admin vendor budget`.

### Task 2: Vendor spend and limit evaluation (portal)

**Files:**
- Create `internal/portal/service_vendor_spend.go` (+ `_test.go`).
- Modify:
  - `internal/portal/api.go`, `api_tracing_gen.go`;
  - `internal/portal/service.go` (cache field);
  - `internal/usage` only if `VendorTokenSums` cannot filter by service id today. Check `HasServiceFilter` in the store's `VendorTokenSums` WHERE builder; add it if missing.

**Interfaces — consumes:**
- Task 1 types.
- `vendorPricer.priceBuckets(q, groupBy, buckets)` and `vendorCostSums` (`service_vendor_cost.go`).
- `routing.PeriodStart`.
- `CurrencyUsdPerEur`.

**Interfaces — produces:**
```go
type VendorLimitKind string
const (
    VendorLimitBudget  VendorLimitKind = "budget"   // kind 2
    VendorLimitPerUser VendorLimitKind = "per_user" // kind 1
    VendorLimitTotal   VendorLimitKind = "total"    // kind 3
)
type VendorLimitStatus string // "ok" | "warning" | "blocked"
type VendorLimitReading struct {
    Kind      VendorLimitKind
    AccountID string            // "" for budget
    Spend     float64           // in Currency
    Amount    float64
    Currency  string
    Period    string
    Reset     time.Time         // next period start
    TolerancePct float64
    Status    VendorLimitStatus
    ConversionMissing bool
    Failed    bool              // spend read error; Status "ok"
}
// VendorLimitsFor returns every limit that applies to principal on account
// (budget of the principal, per_user of the account unless principal is its
// owner, total of the account), in the order budget, per_user, total.
VendorLimitsFor(ctx context.Context, principal auth.Token, accountID string) ([]VendorLimitReading, error)
func vendorLimitStatus(spend, amount, tolPct float64) VendorLimitStatus
```
- Spend comes from `VendorTokenSums` over `[PeriodStart(period, now), now]` with the scope filter (Global Constraints), priced by `newVendorPricer(ctx).priceBuckets`, with `CostEUR`/`CostUSD` converted into the limit's currency.
- Cache: `ttlcache` at 30 s, keyed `kind|accountID|principalType|principalID|periodStart|currency`, single-flight per key.
- The principal of a service token is its service (`HasServiceFilter`); otherwise it is its user.
- The method is on `portal.API` so the gateway can call it.

- [ ] **Step 1: Failing tests:**
  - `TestVendorLimitStatus`: amount 100, tol 10 → 99.99 ok, 100 warning, 109.99 warning, 110 blocked. Tol 0 → 100 blocked.
  - `TestVendorLimitsForScopes`: two users on one account (an api-key account, so cost = list price):
    - per_user 1 € counts only the caller's rows;
    - total counts both;
    - budget counts the caller's rows on a second account too.
  - `TestVendorLimitsForOwnerExemptFromPerUser`: the owner gets budget + total readings, no per_user.
  - `TestVendorLimitsForServicePrincipal`: service-token rows count for the service and not for a user.
  - `TestVendorLimitsForCurrencyNoFactor`: a USD api-key cost with an EUR limit and no factor → spend 0, `ConversionMissing` true. With factor 1.25 → `spend_usd/1.25`.
  - `TestVendorLimitsForUnpricedCountsZero`: a subscription row with method none → spend 0.
  - `TestVendorLimitsForPeriodUTC`: a row 1 s before the UTC month start is not counted.
  - `TestVendorLimitsForReadErrorFailsOpen`: the store error stub → reading `Failed`, status ok, no error.
  - `TestVendorLimitsForCached`: a second call within 30 s does not read the store.
- [ ] **Step 2: Run** `go test ./internal/portal/ -run 'VendorLimit' -count=1`. Expect FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the same, plus `go test ./internal/portal/ ./internal/archtest/ -count=1`. Expect PASS.
- [ ] **Step 5: Commit** `feat(portal): vendor spend per limit scope with tolerance status`.

### Task 3: Limit configuration APIs (portal + HTTP)

**Files:**
- Modify:
  - `internal/portal/limits.go`: `LimitConfigDTO`/`LimitUsageDTO`/`validateLimitConfig`/`limitUsage`;
  - `internal/portal/service_user_limits.go`, `service_services.go` (service limits carry the new fields);
  - `internal/portal/api.go`, `api_tracing_gen.go`;
  - `internal/gateway/portal_vendor_account_endpoints.go` and the router where `/api/portal/...` routes are registered;
  - `docs/architecture/reference/openapi` only in Task 7.
- Create `internal/portal/service_vendor_cost_limits.go` (+ `_test.go`) and gateway endpoint tests.

**Interfaces — produces:**
```go
// LimitConfigDTO additions (json): vendor_cost_budget, vendor_cost_budget_currency,
// vendor_cost_budget_period, vendor_cost_tolerance_pct
// LimitUsageDTO addition: vendor_cost *VendorLimitReadingDTO (nil when no budget)
type VendorLimitReadingDTO struct {
    Kind string `json:"kind"`; AccountID string `json:"account_id,omitempty"`
    Spend *float64 `json:"spend,omitempty"`; Amount *float64 `json:"amount,omitempty"`
    Currency string `json:"currency"`; Period string `json:"period"`; Reset string `json:"reset"`
    TolerancePct float64 `json:"tolerance_pct"`; Status string `json:"status"`
    ConversionMissing bool `json:"conversion_missing,omitempty"`
}
type VendorAccountLimitsDTO struct {
    PerUser *VendorCostLimitDTO `json:"per_user"`; Total *VendorCostLimitDTO `json:"total"`
    TotalReading *VendorLimitReadingDTO `json:"total_reading,omitempty"`
    Users []VendorUserLimitRowDTO `json:"users"` // per non-owner principal with spend in the period
}
type VendorCostLimitDTO struct { Amount float64; Currency, Period string; TolerancePct float64 } // json snake_case
type VendorUserLimitRowDTO struct { Key, Label string; Kind string /* user|service */; Deleted bool; Spend float64; Currency, Status string }
VendorAccountLimits(ctx, principal auth.Token, id string) (VendorAccountLimitsDTO, error)
SetVendorAccountLimits(ctx, principal auth.Token, id string, in VendorAccountLimitsInput) (VendorAccountLimitsDTO, error) // nil field = delete that scope
MyVendorLimits(ctx, principal auth.Token) ([]VendorLimitReadingDTO, error)
```
- **Routes:**
  - `GET|PUT /api/portal/vendor-accounts/{id}/limits`, gate: `authorizeVendorAccountPrice` (read + operate).
  - `GET /api/portal/me/vendor-limits`, any authenticated portal user.
- **Validation:** Global Constraints; error code `vendor_limit.invalid`, HTTP 400.
- **Per-user rows:**
  - Read through the same scope rules as Task 2: one `VendorTokenSums` grouped by user and service over the UTC period. Never the cost report's local-day range.
  - Labels follow the cost report rules: display name, service name, deleted flag, no e-mail.
- **`MyVendorLimits`:** for each vendor account the principal can route to (the grant enumerator `VendorAccountsForRouting`), plus the principal's budget.
  - Kind-3 `Spend`/`Amount` are nil for a non-operator when `ShareUsageWithMembers` is false.
  - Only readings with a limit set are returned.

- [ ] **Step 1: Failing tests:**
  - **Admin:**
    - `TestSetUserLimitsVendorBudget`: a round-trip; currency `eur` → 400; tolerance 101 → 400; period `hour` → 400 (hour is not offered for vendor budgets).
    - Usage carries the `vendor_cost` reading.
  - **Owner:**
    - `TestVendorAccountLimitsOwnerSetAndRead`.
    - `TestVendorAccountLimitsCoManagerShared` → allowed; a mere user → 403; a stranger → 404 (the same as the price route).
    - `TestVendorAccountLimitsUserRowsUTC`: a user row's spend equals `VendorLimitsFor`'s per_user spend.
  - **Self:**
    - `TestMyVendorLimitsHidesTotalFiguresWithoutShareUsage`; with `ShareUsageWithMembers` true → figures present.
    - `TestMyVendorLimitsOwnerSeesTotalFigures`.
  - **HTTP:** gateway endpoint tests for the three routes (200/400/403).
- [ ] **Step 2: Run** `go test ./internal/portal/ ./internal/gateway/ -run 'VendorBudget|VendorAccountLimits|MyVendorLimits' -count=1`. Expect FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run.** Expect PASS, plus archtest.
- [ ] **Step 5: Commit** `feat: configure vendor cost limits for accounts, users and services`.

### Task 4: Enforcement after resolve

**Files:**
- Modify:
  - `internal/gateway/inference_resolve.go` (`resolveTarget`);
  - `internal/inference/types.go` (`Request.SkipVendorAccounts bool`, `json:"-"`);
  - `internal/routing/resolver.go` (honour `SkipVendorAccounts`: no `resolveVendorAccount`, straight to `resolveStandard`);
  - `internal/gateway/inference_handlers.go` (refusal mapping);
  - `principal_limit_headers.go`, `codex_principal_limit_headers.go` (per-kind blocked text).
- Create `internal/gateway/vendor_cost_gate.go` (+ `_test.go`).
- Also modify every caller of `resolveTarget` / `resolveTranslateTarget` whose resolve-failure branch must map the new error. Find them with `grep -n "resolveTarget\|resolveTranslateTarget\|step.resolve" internal/gateway/*.go`.

**Interfaces — consumes:** `portal.API.VendorLimitsFor` (Task 2), `withExcludedVendorAccount` (`vendor_group_failover.go:110`).

**Interfaces — produces:**
```go
// ErrVendorCostLimit is returned by resolveTarget when no allowed target is left.
type VendorCostLimitError struct{ Kind portal.VendorLimitKind; Reading portal.VendorLimitReading }
func (e *VendorCostLimitError) Error() string
// vendorCostGate runs after Resolve when target.VendorAccountID != "".
func (s *Server) vendorCostGate(ctx context.Context, token *auth.Token, req inference.Request, target routing.Target) (routing.Target, []portal.VendorLimitReading, error)
```

**Rules:**
- A target without `VendorAccountID` → no check, no read.
- Evaluate `VendorLimitsFor`. Ignore readings with `Failed`.
- **A `budget` reading is blocked:**
  - re-resolve with `SkipVendorAccounts = true`;
  - if that yields a target without a vendor account → serve it;
  - else → `VendorCostLimitError{Kind: budget}`.
- **A `per_user`/`total` reading is blocked:**
  - if `target.VendorGroupID != ""`: re-resolve with the account excluded (`withExcludedVendorAccount`) and accept only a target with the same `VendorGroupID` whose account is not excluded; re-check that target. The loop is bounded by the group size;
  - otherwise → `VendorCostLimitError` with the blocking kind. When several are blocked, the first in the order budget, per_user, total wins.
- Readings of the served target (warning or ok) are returned for Task 5.
- **Refusal mapping:**
  - `VendorCostLimitError` → 429, code `limit.vendor_cost_exceeded`, `X-Should-Retry: false`, per-kind message (Global Constraints).
  - The Messages/Responses flavors use `writeLimitBlocked` / `writeCodexLimitBlocked` with a per-kind sentence.
  - No usage row.

- [ ] **Step 1: Failing tests** (fake portal with canned readings, fake resolver):
  - `TestVendorGateSelfHostedNotChecked`: a self-hosted target → zero `VendorLimitsFor` calls.
  - `TestVendorGateBudgetFallsBackToSelfHosted`: kind-2 blocked and a self-hosted route exists → that target is served.
  - `TestVendorGateBudgetNoSelfHosted429`.
  - `TestVendorGateGroupSkipsBlockedMember`: A blocked by total → B in the same group is served.
  - `TestVendorGateGroupAllBlocked429`: every member blocked → 429, and no earliest-free fallback (fallback is off with exclusions; asserted via the resolver stub).
  - `TestVendorGateSingleAccountNoFallback`: a single account blocked by per_user while the user's own api-key account also matches → 429.
  - `TestVendorGateWarningServes`: a warning reading → served, reading returned.
  - `TestVendorGateFailedReadingAllows`.
  - HTTP-level: `/v1/chat/completions` → 429 JSON code `limit.vendor_cost_exceeded`; `/v1/messages` → the Anthropic blocked shape with the owner sentence for per_user; no usage row recorded.
  - Routing: `TestResolveSkipVendorAccounts` in `internal/routing`.
- [ ] **Step 2: Run** `go test ./internal/gateway/ ./internal/routing/ -run 'VendorGate|SkipVendorAccounts' -count=1`. Expect FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run.** Expect PASS. Then run the full `go test ./internal/gateway/ ./internal/routing/ -count=1` and archtest.
- [ ] **Step 5: Commit** `feat(gateway): enforce vendor cost limits after the account is resolved`.

### Task 5: Standing and client display

**Files:**
- Modify:
  - `internal/gateway/principal_limit_standing.go`;
  - `principal_limit_headers.go`, `codex_principal_limit_headers.go`;
  - the context plumbing of `withLimitStanding` / `limitStandingFrom`;
  - `internal/gateway/inference_resolve.go` (append after the gate);
  - `realtime_ws.go` only if a realtime session can be served by a vendor account. Check `Target.VendorAccountID` on the realtime resolve path. If it can't, write that in the report and skip it.

**Interfaces — produces:**
```go
const LimitKindVendorCost LimitKind = "vendor_cost"
// LimitReading additions
TolerancePct float64 // vendor readings only
HideFigures  bool    // kind-3 reading for a non-operator without share_usage_with_members
// The standing on the request context becomes appendable:
func appendLimitStanding(ctx context.Context, readings ...LimitReading)
```

**Rules:**
- Each vendor reading of the served target becomes a `LimitReading{Kind: vendor_cost, Used: Spend, Cap: Amount, ...}`.
- `breached()` for vendor_cost means `ratio ≥ 1 + tol/100`.
- `Fullest()`:
  - skips Failed **vendor_cost** readings, and skips readings with `HideFigures` as a percentage source;
  - keeps today's all-or-nothing rule for energy readings.
- **Claude Code:** in the warning band → `anthropic-ratelimit-unified-status: allowed_warning`. The utilization header shows the true ratio if Claude Code accepts > 99 % on a success response; verify with the stub method (memory: Claude Code client behaviour via stub). Otherwise it is clamped to 99.
- **Codex:** the warning band → the primary window at 100 % only if the stub check (memory: Codex CLI client behaviour via stub) shows the CLI still sends the next request; otherwise 99. Record the stub result in the report.
- A hidden kind-3 warning or block sets the status only.

- [ ] **Step 1: Failing tests:**
  - `TestFullestSkipsFailedVendorReading`: the energy reading is still returned.
  - `TestVendorReadingBreachedHonoursTolerance`.
  - `TestClaudeHeadersVendorWarningBand`.
  - `TestCodexHeadersVendorWarningBand` (values per the stub result).
  - `TestHiddenTotalReadingNoPercentage`.
  - `TestStandingAppendedAfterGate`: a vendor-served request's response headers reflect the vendor reading.
- [ ] **Step 2: Run** `go test ./internal/gateway/ -run 'Fullest|VendorReading|VendorWarningBand|HiddenTotal|StandingAppended' -count=1`. Expect FAIL.
- [ ] **Step 3: Implement**, including both stub checks.
- [ ] **Step 4: Run.** Expect PASS, plus the full `internal/gateway` suite.
- [ ] **Step 5: Commit** `feat(gateway): show vendor cost limits in the Claude Code and Codex display`.

### Task 6: Frontend

**Files:**
- Modify:
  - `src/components/shared/LimitsEditor.tsx`, `src/api/users.ts`, `src/api/services.ts`;
  - `src/components/VendorAccountsView.tsx` (mount the panel after `VendorAccountPricePanel`);
  - `src/components/VendorAccountReadOnlyDetail.tsx`;
  - `src/components/DashboardVendorUsage.tsx`;
  - `src/api/vendorAccounts.ts`;
  - `src/i18n.ts`.
- Create `src/components/VendorAccountLimitsPanel.tsx` (+ tests).

**Interfaces — consumes:** the Task 3 DTOs and routes.

**Behaviour:**
- **LimitsEditor:** a group "Anbieter-Kostenbudget" / "Vendor cost budget" with amount, € / $ select, period (day/week/month) and tolerance %. The usage line shows spend / amount, status and reset, plus a "Umrechnungsfaktor fehlt" hint when `conversion_missing`.
- **VendorAccountLimitsPanel** (operators only, the same `canOperate` flag as the price panel):
  - two rows, "Pro Mitnutzer" / "Konto gesamt", each with amount, currency, period, tolerance and a remove button;
  - the total reading;
  - a per-user table (label, spend, status).
- **Read-only detail:** the viewer's own per_user/total status from `GET /api/portal/me/vendor-limits` for that account. Figures only when present.
- **Dashboard vendor card:** a warning line when any reading has status warning or blocked, e.g. "Anbieter-Limit erreicht (Toleranz läuft)" / "Anbieter-Limit überschritten – Anfragen gesperrt".
- Status badges: ok / Warnung / Gesperrt.

- [ ] **Step 1: Failing tests:**
  - LimitsEditor renders and sends the four fields;
  - the panel shows only for operators, PUT with null removes a scope, and rows render statuses;
  - the read-only detail hides absent figures;
  - the dashboard line appears for warning and blocked, and is absent for ok;
  - de + en strings exist.
- [ ] **Step 2: Run** `npx vitest run <the new/changed test files>`. Expect FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `npm test -- --run`, `npm run build`, `npm run lint` and `npm run format:check`. Expect PASS.
- [ ] **Step 5: Commit** `feat(portal): vendor cost limits in the limits editor, account detail and dashboard`.

### Task 7: Docs and gates

**Files:**
- `docs/architecture/09-architecture-decisions.md`: ADR-127, vendor cost limits computed at read time with a tolerance band, enforced after resolve, same-group-only fallback, kind 2 → self-hosted.
- `docs/architecture/cross-cutting/external-vendor-accounts.md`: new §5.8 "Limits", and the §8 matrix for who sets what.
- `docs/architecture/cross-cutting/telemetry-usage-observability.md` §8.4.5: budgets are no longer energy-only; `CostBudget` stays energy and the vendor budgets use read-time vendor cost; fail-open; 30 s cache.
- `docs/architecture/cross-cutting/security-auth-rbac.md` §12: who may set which limit.
- `docs/architecture/cross-cutting/compatibility-and-inference.md` §9.4/§9.6: the vendor reading in the Claude Code / Codex display, with the stub results from Task 5.
- `docs/architecture/reference/api-surface.md` and the OpenAPI document: three routes, DTO fields, error codes `vendor_limit.invalid` and `limit.vendor_cost_exceeded`.
- `docs/architecture/reference/data-model.md`: migration 123, bump the migration-count anchors to 123 across docs (`grep -rn "122 migrations"`).
- `docs/architecture/12-glossary.md`: "Toleranz (Anbieter-Limit)".

- [ ] **Step 1:** Write the docs and run `make lint-docs`. Only check 6 (branch-local `docs/superpowers`) may fail.
- [ ] **Step 2:** Run the full gates:
  - `go test ./... -count=1` (with the DSN) in `gateway/backend`;
  - `golangci-lint fmt --diff` and `golangci-lint run` for the backend module;
  - frontend test, build, lint and format:check.
- [ ] **Step 3: Commit** `docs: vendor cost limits with tolerance`.
