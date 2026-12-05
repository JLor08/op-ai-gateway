# Activity Compare Cost Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** a "would have cost" column in the Activity list and group view. It prices every token-metered request with an API model the user picks, using a cache split simulated per conversation.

**Architecture:**
- **Store:** a new usage-store read, `CompareTokenSums`, returns token buckets with the simulated read/write split, keyed by group key (or by event id for the flat list) and by long-context tier. SQL computes it with window functions over conversation chains. The memory store mirrors it in Go.
- **Pricing:** the portal prices the buckets with the chosen model from the effective price table and attaches `compare_cost_usd` to rows and groups.
- **Frontend:** a searchable model select in the toolbar drives a new column.

**Tech Stack:**
- Go (`gateway/backend`, module `op-ai-gateway`), SQLite + Postgres (one shared `SQLStore`), the memory `usage.Recorder`.
- React/TS/MUI (`gateway/frontend`), vitest.

**Spec:** `docs/superpowers/specs/2026-12-05-activity-compare-cost-design.md`

## Global Constraints

### Split rule per row

The prompt is `P = input_tokens + cached_tokens + cache_write_tokens`. In every case, input = P − read − write, and output is as recorded.

| Row | read | write | estimated |
|---|---|---|---|
| `billing_unit <> ''` (image/audio) | excluded entirely, so its compare value is null | — | — |
| Vendor row (`account_id <> ''`) with `cache_write_tokens > 0` | recorded `cached_tokens` | recorded `cache_write_tokens` | no |
| Other vendor row (`account_id <> ''`) | `cached_tokens` | P − read | yes |
| Self-hosted row in a chain | simulated (below) | P − read | yes |
| Any other row ("no chain") | 0 | 0 | no |

### Chains

- A chain is the rows with `account_id = ''`, `session_id <> ''`, `billing_unit = ''`, a prompt above 0 (`input_tokens + cached_tokens + cache_write_tokens > 0`; a failed request without usage does not touch the API cache) and `session_source` ∈ {`claude-code`, `codex`, `chat`, `header`}.
- They are partitioned by (`user_id`, `session_id`, `agent_id`, `COALESCE(NULLIF(requested_model,''), model)`).
- They are ordered by start = `created_at − latency_ms` (ms), with `id` as the tie-break.

### Simulation for chained row n

- With no predecessor: read 0.
- Otherwise read = P_{n−1} when both hold:
  - (start_n − created_at_{n−1}) ≤ 300 s;
  - P_n ≥ P_{n−1}.
- Otherwise read 0: the prompt shrank (compaction or full context), or the TTL expired.

### Window

- The window runs over the whole chain, not over the filtered rows. A predecessor outside the time range or page still counts.
- The filter (`usageWhere`) applies only to which rows are returned and summed.

### Pricing

- Long-context tier: `pricing.LongContext` on {input, read, write}, which equals P > 200000. The tier is per row.
- Cost: `Price.CostUSDTier(Tokens{Input, Output, CacheRead, CacheWrite}, long)`. A cache price of 0 already falls back to input.
- The model is resolved with `priceTable(ctx).Lookup("", model, "")`. If it is not found → 400 `usage.compare_model_unknown`.
- Values are in USD.

### API

- `GET /api/portal/usage` and `/api/portal/usage/groups` take the param `compare_model`.
- Rows and groups gain `compare_cost_usd` (number, null when there is no token-metered row) and `compare_cost_estimated` (bool, omitempty).
- New route `GET /api/portal/pricing/models` (`scopeGatewayUse`) returns `{data: [{id, has_cache_read, has_cache_write}]}`.
  - It lists the effective table: snapshot models with a usable price plus override names.
  - Entries with input 0 and output 0 are left out.
  - It is sorted by id.

### Engineering

- Run `go test ./internal/archtest/ -count=1` after any import change.
- Store changes run the Postgres leg with `OP_AI_GATEWAY_TEST_POSTGRES_DSN=postgres://postgres:postgres@127.0.0.1:55432/op_test?sslmode=disable`.
  - Start the container `opgw-compare-pg` (postgres:17-alpine, port 55432) only if it is absent AND Docker is already running.
  - Never start Docker Desktop.
- Commits: conventional, in English, with a substantive body. No "Co-Authored-By: Claude" and no Claude attribution.
- Frontend:
  - every string in de + en;
  - run `npm run format:check`;
  - the TS lib predates ES2023 (no `findLast`);
  - never `toBeInstanceOf(Blob)`.
- `golangci-lint fmt --diff` + `golangci-lint run` stay clean, which means gofumpt and gocritic.

## Review Focus

1. **Group sum vs. rows:** a group's `compare_cost_usd` equals the sum of its member rows' values, at every group level, for the same filter. (Task 2 tests this.)
2. **Compaction mid-session:** the next request is a full write (read 0), not a read. (Task 1 tests this.)
3. **Write pricing by target:**
   - an OpenAI-style model without a cache-write price prices writes as input;
   - an Anthropic-style model charges its write price. (Task 2 tests this.)
4. **Predecessor outside the filter:** a chained row whose predecessor lies outside the time filter or page gets the same split as when both are visible. (Task 1 tests this.)
5. **Rows without a value:** an image row has a null compare value, not 0. A group of only image rows has null. (Tasks 1 and 2 test this.)

---

### Task 1: Store: simulated compare buckets

**Files:**
- Modify:
  - `internal/usage/query.go`: Query fields and new types;
  - `internal/usage/recorder.go`: the interface method and the memory impl;
  - `internal/store/sqlite_usage.go`: the SQL impl;
  - `internal/store/migrate.go`: migration 124 `usage_events_session_index`.
- Create:
  - `internal/usage/compare.go`: the pure split function and constants;
  - `internal/usage/compare_test.go`, `internal/usage/recorder_compare_test.go`, `internal/store/usage_compare_test.go`.

**Interfaces — produces:**
```go
// usage
const CompareTTL = 5 * time.Minute
var CompareChainSources = []string{"claude-code", "codex", "chat", "header"}
const CompareGroupByEvent = "__event__" // groupBy value: one bucket per event id (Key = event id)

// Query additions
IDs []string // when non-empty, restricts returned/summed rows to these event ids (on top of usageWhere)

type CompareBucket struct {
    Key         string
    LongContext bool
    Requests    int64 // token-metered rows summed
    Estimated   int64 // rows whose split was simulated/derived
    InputTokens, CacheReadTokens, CacheWriteTokens, OutputTokens int64
}
// CompareSplit is the per-row rule of Global Constraints. prev is nil without a predecessor.
type CompareRowTokens struct { AccountID, BillingUnit string; Input, Cached, CacheWrite, Output int64; Chained bool }
type ComparePrev struct { Prompt int64; FinishedAt time.Time }
func CompareSplit(r CompareRowTokens, start time.Time, prev *ComparePrev) (input, read, write int64, estimated, ok bool) // ok=false for non-token rows
// usage.Store
CompareTokenSums(ctx context.Context, q Query, groupBy string) ([]CompareBucket, error)
```
- `groupBy` accepts "" (one bucket per tier), any `knownUsageGroupBy` key (the same columns as `usageGroupColumn`), or `CompareGroupByEvent`.
- **Migration 124:** `create index if not exists idx_usage_events_session on usage_events(session_id, created_at)`.
- **SQL:**
  - A CTE computes the window over the chain-eligible rows of the sessions that occur in the filtered set (`session_id in (select e.session_id from usage_events e <usageWhere>)`).
  - It is joined back to the filtered rows.
  - The query groups by (key, long context).
  - Time arithmetic goes through dialect methods. Add `durationSecondsExpr` (or similar) to both dialects if none exists.

- [ ] **Step 1: Failing tests.**
  - **`TestCompareSplit`** (pure) covers:
    - vendor with write;
    - vendor without write;
    - chained with no prev;
    - chained continuation (P 1500 after 1000, gap 60 s → read 1000, write 500, input 0);
    - shrink (P 400 after 1500 → read 0, write 400);
    - gap 301 s → read 0;
    - no chain (P 800 → input 800, read 0, write 0, estimated false);
    - an image row → ok false.
  - **`TestConformanceCompareTokenSums`** (SQLite + Postgres) and **`TestRecorderCompareTokenSums`** (memory). Both use the same fixture and expected buckets:
    - session S (`claude-code`, user u, model m), self-hosted:
      - r1: P 1000, end t0, latency 1 s;
      - r2: P 1500 (input 200, cached 1300), start t0+60 s;
      - r3: P 400, start t0+120 s;
      - r4: P 600, start = r3 end + 6 min.
    - r5: no session, input 800.
    - r6: vendor, input 700, cached 300.
    - r7: vendor, input 100, cached 500, write 400.
    - r8: image row.
    - r9: `session_source` `openai`, session S2, P 900.
    - r10: P 250000, a continuation of r4 within 60 s → LongContext bucket.
    - Assert, for groupBy "":
      - the sums of input/read/write/output across both tiers;
      - the Requests count, which excludes r8;
      - the Estimated count.
    - Assert, for groupBy `session`: per-session buckets.
    - Assert, for `CompareGroupByEvent` with `IDs: [r2]` and `TimeFrom` after r1: r2 still gets read 1000.
- [ ] **Step 2: Run** `go test ./internal/usage/ ./internal/store/ -run 'Compare' -count=1` (with DSN). Expect FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the same, plus `go test ./internal/store/ ./internal/usage/ ./internal/archtest/ -count=1`. Expect PASS.
- [ ] **Step 5: Commit** `feat(usage): compare token buckets with a cache split simulated per conversation`.

### Task 2: Portal + HTTP: price the buckets with the chosen model

**Files:**
- Modify:
  - `internal/pricing/pricing.go` or `lookup.go`: `Table.Models()`;
  - `internal/usage/query.go`: `Query.CompareModel string`;
  - `internal/usage/query.go` `Row`: `CompareCostUSD *float64 json:"compare_cost_usd,omitempty"`, `CompareCostEstimated bool json:"compare_cost_estimated,omitempty"`;
  - `internal/portal/service.go` (`Usage`);
  - `internal/portal/service_usage_groups.go` (`UsageGroups`, `UsageGroupDTO`);
  - `internal/portal/api.go`, `api_tracing_gen.go` (regenerate with the file's `go:generate` directive);
  - `internal/gateway/usage_activity.go` (`parseUsageQuery`: `compare_model`; the groups handler error mapping);
  - `internal/gateway/portal_usage_endpoints.go` (usage handler error mapping);
  - `internal/gateway/server.go` (route).
- Create:
  - `internal/portal/service_compare_cost.go` (+ `_test.go`);
  - a gateway endpoint test file.

**Interfaces:**
- Consumes: Task 1's `CompareTokenSums`, `CompareBucket`, `CompareGroupByEvent`, `Query.IDs`.
- Produces:

```go
// pricing
type ModelEntry struct { ID string; Price Price }
func (t *Table) Models() []ModelEntry // overrides + snapshot models with input or output price > 0, deduplicated (override wins), sorted by ID
// portal
var ErrCompareModelUnknown = errors.New("compare model unknown")
type CompareModelDTO struct { ID string `json:"id"`; HasCacheRead bool `json:"has_cache_read"`; HasCacheWrite bool `json:"has_cache_write"` }
func (s *Service) CompareModels(ctx context.Context) ([]CompareModelDTO, error) // on API
// UsageGroupDTO additions: CompareCostUSD *float64 `json:"compare_cost_usd,omitempty"`; CompareCostEstimated bool `json:"compare_cost_estimated,omitempty"`
func priceCompareBuckets(p pricing.Price, buckets []usage.CompareBucket) map[string]compareSum // key → {usd, estimated, any}
```

- `Usage` with `CompareModel` set does the following:
  - It resolves the price first, before running the page query. If the price is not found, it returns `ErrCompareModelUnknown`.
  - It runs the page query, then calls `CompareTokenSums` with `IDs` = the page row ids and groupBy `CompareGroupByEvent`, on the same scoped query.
  - It sets the row fields.
- `UsageGroups` does the same with its groupBy, after `applyUsageScope`.
- A group or row with no token-metered request keeps nil.
- Handlers map `ErrCompareModelUnknown` to 400 `usage.compare_model_unknown`.
- Route: `GET /api/portal/pricing/models`, `requireMethod` GET + `requireWebScope(scopeGatewayUse)`.

- [ ] **Step 1: Failing tests.**
  - **`TestTableModels`:** overrides are included; zero entries are excluded; the list is sorted; an override replaces the snapshot entry of the same id.
  - **`TestUsageCompareCostRows`:** memory store with the Task 1 fixture, comparing with an override model {input 1e-6, output 2e-6, read 1e-7, write 1.25e-6} per token. Assert:
    - r2's `compare_cost_usd` = 1000×1e-7 + 500×1.25e-6 + output×2e-6 (its output as seeded);
    - r8 is nil;
    - r5 is not estimated, and r2 is estimated.
  - **`TestUsageCompareCostWritesAsInputWithoutWritePrice`:** a model with write price 0 prices r2's 500 written tokens at the input price.
  - **`TestUsageGroupsCompareCostEqualsRowSum`:** grouped by session, each group's value equals the sum of `Usage` row values for that session's exact filter, within 1e-12.
  - **`TestUsageCompareModelUnknown`:** `ErrCompareModelUnknown` from both `Usage` and `UsageGroups`.
  - **`TestUsageCompareImageOnlyGroupNil`.**
  - **`TestCompareModels`:** the list comes from the effective table, including an override.
  - **HTTP tests:**
    - `/api/portal/usage?compare_model=x` returns 200 with the field;
    - an unknown model returns 400 `usage.compare_model_unknown` on both routes;
    - `/api/portal/pricing/models` returns 200 for a `gateway:use` token and 401 without auth.
- [ ] **Step 2: Run** `go test ./internal/pricing/ ./internal/portal/ ./internal/gateway/ -run 'TableModels|Compare' -count=1`. Expect FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the same, plus `go test ./internal/pricing/ ./internal/portal/ ./internal/gateway/ ./internal/archtest/ -count=1`. Expect PASS.
- [ ] **Step 5: Commit** `feat(portal): price activity rows and groups with a chosen API model`.

### Task 3: Frontend: model select and the compare column

**Files:**
- Modify:
  - `src/api/usage.ts`: `ActivityQuery.compare_model`, `UsageEvent` and `UsageGroupRow` gain `compare_cost_usd?` and `compare_cost_estimated?`, plus `compareModels()`;
  - `src/components/Activity.tsx`: the preference `activity.compareModel` (string, '' = off), passed into the query;
  - `src/components/ActivityToolbar.tsx`: the select;
  - `src/components/activityColumns.ts`: column `compare_cost`;
  - `src/components/ActivityTable.tsx`, `src/components/ActivityGroups.tsx`: the cells;
  - `src/components/useActivityData.ts`: the query includes `compare_model`;
  - `src/vendorCost.ts`: format and tooltip helpers;
  - `src/i18n.ts`.
- Create `src/components/CompareModelSelect.tsx` (+ tests).

**Interfaces:**
- Consumes the Task 2 routes and fields.
- `CompareModelSelect` is a MUI `Autocomplete` (the pattern in `SpeechVoiceField.tsx`) with props `{value: string; onChange: (id: string) => void; models: CompareModel[]}`.
  - It has an "Aus" / "Off" option.
  - Its label is "Vergleich mit API-Modell" / "Compare with API model".
- A stored preference that is not in the loaded list falls back to off and is cleared.

**Column behaviour:**
- Header: "Hätte gekostet (‹id›)" / "Would have cost (‹id›)".
- Visible only while a model is set (in the table, in the group view and in member rows), next to `cost_eur`.
- Values: USD converted by `formatCost(usd / factor, unit, factor)` when the factor is > 0, otherwise `formatUsd`. A "≈" prefix (via `markEstimate`) when estimated. "—" for null.
- Tooltip: the model id; the note "Cache-Aufteilung aus der Sitzung geschätzt" / "Cache split estimated from the session" when estimated; "Preise pro 1 Mio. Token aus der Preistabelle" / "Prices per 1M tokens from the price table".
- Changing the model refetches the list and the groups.

- [ ] **Step 1: Failing tests.**
  - The select lists the models, Off clears, and the choice persists via the preference.
  - The table shows the column only with a model, renders "≈" when estimated, renders "—" for null, and converts to EUR with a factor.
  - The groups show the column, and a member row shows it.
  - An unknown stored model falls back to off.
  - The de and en strings exist.
- [ ] **Step 2: Run** `npx vitest run <new/changed test files>`. Expect FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `npm test -- --run`, `npm run build`, `npm run lint` and `npm run format:check`. Expect PASS.
- [ ] **Step 5: Commit** `feat(portal): compare activity cost with an API model`.

### Task 4: Docs and gates

**Files:**
- `docs/architecture/09-architecture-decisions.md`: ADR-128. It covers comparison cost at read time on the server, the cache split simulated per conversation chain (rules, TTL, compaction), the chain sources, and the limits.
- `docs/architecture/cross-cutting/telemetry-usage-observability.md`: a new subsection next to the vendor cost subsection (§8.4.x). It holds the split table, the chain rule, the limits (no `agent_id` on Codex/OpenAI, overlapping requests, parallel sub-agents) and the tooltip text.
- `docs/architecture/reference/api-surface.md` and the OpenAPI document: the param, the fields, the new route, and the error code `usage.compare_model_unknown`.
- `docs/architecture/reference/data-model.md`: migration 124 (index). Bump every "123 migrations" anchor to 124 (`grep -rn "123 migrations" docs`).
- `docs/architecture/12-glossary.md`: "Vergleichskosten (Aktivität)" / comparison cost.

- [ ] **Step 1:** Write the docs. Run `make lint-docs`; only check 6 (the branch-local `docs/superpowers`) may fail.
- [ ] **Step 2:** Run the full gates:
  - `go test ./... -count=1` (with the DSN) in `gateway/backend`;
  - `golangci-lint fmt --diff` and `run`;
  - frontend test, build, lint and format:check.
- [ ] **Step 3: Commit** `docs: comparison cost in the activity view`.
