# Vendor cost limits with tolerance — design

Date: 2026-12-05. Status: draft for approval. It builds on the vendor cost
display (PR #453, ADR-125/126,
`docs/architecture/cross-cutting/external-vendor-accounts.md` §5.6/§5.7).

## 1. Intent

Vendor requests now show a cost: a list price for api-key accounts, and an
estimated share of the plan fee for subscriptions. The user wants to cap that
cost. Because a subscription share is an estimate, the cap must not be a hard
cut at exactly the estimated value. It gets a **tolerance**: past the limit,
requests keep working with a warning for a while, and only past
limit + tolerance are they refused.

There are three kinds of limit. The user chose all three:

| # | Who sets it | What it caps |
|---|---|---|
| 1 | Owner of a vendor account (and its co-managers) | What **each other user** may spend **on this account** per period |
| 2 | Admin | What **one user or service** may spend on vendor cost **across all accounts** per period |
| 3 | Owner of a vendor account (and its co-managers) | The **account's total** per period, all users including the owner |

The strictest applicable limit wins.

## 2. Goals, non-goals, anti-goals

**Goals**
- Configure the three kinds, each with an amount, a currency (€/$), a period
  (day/week/month, default month) and a tolerance in percent (default 10 %).
- Enforcement per request, once the serving vendor account is known:
  - below 100 % of the limit the request is allowed;
  - from 100 % to 100 % + tolerance it is allowed with a warning;
  - above that it is refused with 429 and code `limit.vendor_cost_exceeded`.
- In an account group, an account that is over its limit (kind 1 or 3 for this
  principal) is skipped and the next member serves. The request is refused only
  when no member is left.
- Warnings and blocks show in the portal and in the Claude Code / Codex limit
  display, through the existing standing mechanism.

**Non-goals (v1)**
- Per-user overrides of the kind-1 cap: one value applies to every other user.
- Notifications (e-mail, push).
- Token or request quotas per vendor account.
- Limiting self-hosted energy cost: the existing `CostBudget` stays as it is.

**Anti-goals**
- A hard cut at exactly the estimated value. The tolerance is the point of the
  feature.
- A vendor-cost limit that blocks **self-hosted** use. Kind 2 applies only to
  requests a vendor account serves.
- An error message or display that reveals another user's spend to someone who
  may not see it. A mere user of a shared account learns only "your share on
  this account is used up" or "this account's limit is reached", not amounts of
  others.
- Displayed cost and limit drifting apart. The limit uses the same read-time
  pricing as the cost column (approach A below).

## 3. Approaches considered

- **A. Compute at check time, cached (chosen).** The check asks the same
  read-time pricing path that feeds Activity, tiles and the cost report
  (`usage.Store.VendorTokenSums` → `vendorPricer.priceBuckets`). It sums the
  period's spend for the relevant scope and caches the result for 30 s.
  - Limit and display always agree, including when a learned factor refines
    itself later.
  - Cost: a burst can overrun by up to one cache TTL of traffic, which the
    tolerance absorbs. A failure to compute fails open, like the energy budget.
- **B. Store a cost on each row at write time.** Rejected: it contradicts
  ADR-125/126 (cost is read-time only). Subscription estimates change as the
  factor is learned, so limit and display would drift.
- **C. In-memory running counters.** Rejected: they are lost on restart and
  wrong with more than one gateway instance, which is unfit for monthly
  periods.

## 4. Design

### 4.1 Data

- **Kind 2.** Extend `principal_limits` / `routing.LimitConfig` with:
  - `VendorCostBudget float64`;
  - `VendorCostBudgetCurrency` (`EUR`|`USD`);
  - `VendorCostBudgetPeriod` (same values as `CostBudgetPeriod`);
  - `VendorCostTolerancePct float64` (0–100).

  A zero budget means unset. The existing zero-config short-circuit stays true
  when all of them are zero.
- **Kinds 1 and 3.** A new table `vendor_account_cost_limits`, one row per
  (account, scope) with scope ∈ {`per_user`, `total`}: amount, currency,
  period, tolerance_pct, updated_at. Deleting the row removes the limit.
  Deleting the account cascades. Memory store mirrors it.
- One new migration (next free number), for SQLite and Postgres. Float columns
  are double precision.

### 4.2 Spend (what counts)

- **Spend** = the sum of the rows' vendor cost in the period, priced exactly as
  the cost column prices them:
  - api-key cost;
  - subscription share (learned, fallback_learned or manual);
  - credit-plan share.

  Rows with method `none` (no price, or no factor yet) count 0. Their
  API-equivalent is **not** counted (*my call*: an unpriced subscription has no
  cost to cap).
- **Currency.** Each limit has its own currency. Costs are converted with
  `currency_usd_per_eur`. If the factor is unset, costs in the other currency
  cannot be compared. They count 0, and the portal shows a hint next to the
  limit ("Umrechnungsfaktor fehlt") (*my call*, fail-open like the rest).
- **Period.** Periods are calendar periods with the same boundaries as
  `CostBudgetPeriod` (the existing period-start helper), so a user's energy and
  vendor budgets roll over together.
- **Scopes:**
  - kind 1: rows with `account_id = A` and the principal (user id, or service
    id for a service token). The account owner is exempt from kind 1;
  - kind 2: rows with the principal, any account;
  - kind 3: rows with `account_id = A`, all principals.
- **Computation.** A new `portal.API` method, e.g.
  `VendorSpend(ctx, scope, periodStart) (VendorSpendResult, error)`, runs inside
  portal and bypasses `applyUsageScope`: it is an internal call, not a viewer
  read. It returns the sum in EUR and USD separately. The scope filter is set
  directly on the query:
  - kind 3: `ScopeAll = true` + `AccountID`;
  - a user principal: `ScopeAll = false` + `UserID`. Note that `ScopeAll` applies
    no user condition, and `FilterUserID` only works through `applyUsageScope`;
  - a service principal: `HasServiceFilter` + `ServiceID`. Service-token rows
    carry no `user_id`, so the two scopes never overlap.
- **One source for figures.** Every displayed limit figure (Limits panel,
  LimitsEditor usage, self view) reads through `VendorSpend` with the same UTC
  period as enforcement, never through the cost report's local-day ranges.
  - The gateway calls it (gateway → portal is an allowed edge). Routing must
    not import portal or usage, so any routing-side need goes through an
    injected interface, like `VendorAccountEnumerator`.
  - Cache: 30 s per (scope key, period start), single-flight per key.

### 4.3 Enforcement

- **Where.**
  - After `Resolve` picks a vendor account (`Target.VendorAccountID` set) and
    before the upstream call, on every path that can serve through a vendor
    account: chat completions, messages, responses, native passthrough, and any
    other path the builder finds that reaches a vendor account. Self-hosted
    targets skip the check entirely.
  - Admission (`PrincipalLimiter.Evaluate`) stays where it is and keeps the
    energy budget.
- **Evaluation.** For (principal, account A), read the applicable limits (kind 2
  of the principal; kinds 1 and 3 of A) and their spend. For each:
  `ratio = spend / limit`.
  - `ratio < 1`: ok.
  - `1 ≤ ratio < 1 + tol/100`: warning.
  - else: blocked.
- **Where a blocked request may go (decided by the user).** Today, in
  `vendor_first` mode, a request that finds no vendor account falls through to
  the next matching target. That can be another own or shared account (first in
  id order), or a self-hosted model of the same name. A vendor-cost block must
  not use that path silently.
  - **Kind 1 or 3, account in a group:** the request may move only to another
    member of the **same group**, like the existing 429 failover
    (`vendor_group_failover.go`): re-resolve with the blocked account in
    `ExcludeVendorAccountIDs`, accept only a target in the same group. If no
    member is free, refuse with 429. It never falls through to another account
    or to a self-hosted model.
  - **Kind 1 or 3, single account (no group):** refuse with 429. There is no
    fallback.
  - **Kind 2 (the principal's own vendor budget is used up):** if the same model
    is served self-hosted, the request goes there; the budget caps vendor cost,
    not use. Otherwise refuse with 429. It never goes to another vendor
    account.
  - Excluded members must not come back through the group's
    "all blocked → earliest-free" fallback. That fallback is already off when
    exclusions are set.
  - The single-account loop does not honour `ExcludeVendorAccountIDs` today
    (`inference/types.go:339`, `resolver.go:1222-1237`). With the rules above, a
    single account blocked by kind 1 or 3 is refused without re-resolving, so
    the loop needs no exclusion support for this feature. Kind 2's self-hosted
    route needs a resolve that skips vendor accounts entirely. The builder adds
    that as a request flag, e.g. `Request.SkipVendorAccounts`.
- **Refusal.**
  - Status 429, code `limit.vendor_cost_exceeded`, `X-Should-Retry: false`.
  - The message names the kind: "your vendor cost budget", "your share on this
    vendor account", or "this vendor account's limit". It gives no amounts of
    other users.
  - Anthropic and Responses flavors with `SendUsageLimits` use the existing
    `writeLimitBlocked` / `writeCodexLimitBlocked` writers with the vendor
    reading.
  - A refused request writes no usage row, the same as an admission denial.
- **Standing (client display).**
  - Each applicable vendor limit becomes a `LimitReading` (new kind
    `vendor_cost`, Used/Cap in the limit's currency, Period, Reset) that is
    appended to the request's standing after the check. `Fullest()` then picks
    across energy and vendor readings.
  - Readings carry the tolerance so the renderers can show the warning band.
    Today both success writers clamp utilization to 0–99 %. Claude Code already
    shows `allowed_warning` from 75 %. Codex skips the gateway's reading under
    subscription `x-codex-*` headers below 75 %. The renderers change so that:
    - Claude Code: in the warning band the status is `allowed_warning` and the
      utilization is shown as ≥ 100 % if the client accepts it, otherwise 99 %;
    - Codex: the warning band shows as the primary window at 100 % **only if** a
      stub check (memory: Codex CLI client behaviour via stub) shows the CLI
      keeps sending requests. Otherwise it shows 99 % (*my call*: keeping the
      band usable beats the exact figure).
  - `breached()` for vendor readings means past the tolerance.
  - A failed spend read gives a `Failed` reading. Today `Fullest()` returns
    nothing when **any** reading failed, which would also hide the energy
    budget. Change it so a failed **vendor** reading is skipped and the other
    readings still show (the energy behaviour stays as it is).
  - Refusal texts are per kind. The existing sentence "ask your gateway
    administrator" fits kind 2 only. Kinds 1 and 3 say "ask the account owner".
    The blocked writers run on the Messages and Responses flavors regardless of
    `SendUsageLimits`, as today.
  - **Kind-3 visibility for non-operators.** This follows the existing owner
    opt-in `share_usage_with_members` (vendor doc §1.3):
    - opt-in on: the user's client display and self view carry the account's
      figures (percentage, used/cap);
    - opt-in off: a non-operator gets kind 3 only as status (warning or
      blocked) and reset. Its reading never becomes `Fullest()`'s percentage
      source, and the self view omits the amounts.

    Kind 1 (the user's own share) and kind 2 are always the user's own figures.
- **Realtime.** If `/v1/realtime` can be served by a vendor account, the session
  start runs the same check. The minute re-check (`PrincipalLimiter.Check`)
  includes it. Otherwise it is out of scope; the builder states which applies.

### 4.4 Configuration and display (portal)

- **Kind 2 (admin).**
  - `LimitsEditor` (Users and Services views) gets a "Anbieter-Kostenbudget"
    group: amount, € / $, period, tolerance %.
  - The usage display shows the current spend and status (ok / warning /
    blocked). The DTOs extend `LimitConfigDTO` / `LimitUsageDTO`.
- **Kinds 1 and 3 (owner and co-managers, operate gate as for the price).**
  - A "Limits" panel in the vendor account detail sets the per-user cap and the
    total cap, each with amount, € / $, period and tolerance.
  - It shows the current total against the total cap, and per user the current
    spend against the per-user cap with status (reusing the cost report's
    by-user breakdown).
  - Routes: `GET|PUT /api/portal/vendor-accounts/{id}/limits`.
- **User self view.** A new read for the signed-in user returns the readings
  that apply to them: their kind-2 budget, and kinds 1 and 3 for each vendor
  account they can route to.
  - For kind 3, a non-operator gets only status and reset unless the owner
    enabled `share_usage_with_members` (§4.3).
  - The dashboard vendor card shows a warning line when any reading is in the
    warning band or blocked.
  - The read-only vendor account detail shows the user's own per-user status.
- **i18n:** de and en for all new strings.

### 4.5 Docs

- A new ADR: vendor cost limits computed at read time, with tolerance;
  enforcement after resolve; group skip.
- External vendor accounts: new §5.8 Limits.
- Telemetry §8.4.5: budgets are no longer energy-only. `CostBudget` stays energy;
  the new vendor budgets use the read-time vendor cost.
- Security §12 / vendor §8: who may set which limit.
- API surface and OpenAPI; data model (migration, table); glossary
  ("Toleranz" / tolerance band).

## 5. Left to the builder

- The exact hook point(s) after resolve, per handler, and a shared helper so
  every vendor path runs the same check.
- The `VendorSpend` signature and the cache implementation (an existing
  ttlcache).
- How the warning state maps onto each client renderer, within the rule above.
- Column and DTO names, and the migration number.

## 6. Review focus (inputs most likely to bite)

1. A request whose principal is over kind 2 but targets a **self-hosted** model:
   it must pass. The same model name offered both self-hosted and by a vendor
   account must go self-hosted.
2. A group where **every** member is over its kind-1/3 limit: 429, not the
   earliest-free fallback. A blocked single account must never silently land on
   the user's own api-key account.
3. The limit currency differs from the cost currency with **no conversion
   factor**: no crash, costs count 0, and a hint is shown.
4. The **owner** using their own account with a kind-1 cap set: not limited by
   kind 1; kind 3 still applies.
5. A **pricing failure** (store error) during the check: fail open, with a
   Failed reading that is not reported to the client.
