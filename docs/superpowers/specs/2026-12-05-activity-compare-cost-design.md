# Activity: compare cost with an API model — design

Date: 2026-12-05. Status: draft for approval. This builds on the vendor cost
display (#453, ADR-125/126) and the vendor cost limits (#454, ADR-127).

## 1. Intent

The user wants to see how much the self-hosted models and the vendor
subscriptions save. Above the Activity list, they pick an API model from a
dropdown. A new column next to the cost column then shows what each request
**would have cost** at that model's API list price. In the grouped view, the
column is summed per group, the same way the cost column is.

## 2. Goals, non-goals, anti-goals

**Goals**
- A model dropdown in the Activity toolbar. The default is "Off", which shows
  no column.
- One column, "Would have cost (‹model›)". It appears per row in the flat
  list, per group at every group level, and per member row inside an open
  group.
- It covers every token-metered row: self-hosted rows, vendor subscription
  rows and api-key rows.
- It is priced with the same price table as the cost column: the embedded
  LiteLLM snapshot or the loaded list, plus admin overrides. Prices are read
  at view time.
- The cache split is estimated realistically, including cache writes for
  rows whose source reports none (§4.3).

**Non-goals**
- No savings column and no period total. The user chose the plain
  "would have cost" column (option A).
- No comparison for image or audio rows, which are not token-metered. Their
  cell stays empty.
- No comparison against several models at once.
- No change to the cost column, the vendor limits, or anything that is
  stored.

**Anti-goals**
- A group sum that differs from the sum of its rows. Rows and groups must
  come from one computation.
- A figure that looks exact when it is an estimate. A comparison that rests
  on an estimated cache split carries the same "≈" mark as an estimated
  subscription share.
- Exposing anything a user cannot already infer. The comparison uses the
  effective price table, admin overrides included, as the cost column's
  API-equivalent does. Any user can already see that API-equivalent, so the
  per-token prices in the tooltip disclose nothing new (*my call*).

## 3. Approaches considered

- **A. Compute on the server (chosen).** The Activity endpoints
  (`/api/portal/usage` and `/api/portal/usage/groups`) take an optional
  comparison model. The server prices each row with that model and sums the
  same per-row values into the groups. Only the server sees the per-request
  data the estimate needs: neighbouring requests of a session and the
  per-request long-context tier.
- **B. Compute in the browser.** Rejected. Groups arrive already summed, so
  the browser cannot apply the per-request tier or the session-based cache
  estimate to a group. Group sums would drift from their rows.
- **C. Store a figure on each row at write time.** Rejected. The comparison
  model is chosen at view time, and prices are read-time by ADR-125.

## 4. Design

### 4.1 Dropdown and preference

- A new read-only endpoint lists the comparison models:
  `GET /api/portal/pricing/models`, available to any signed-in portal user.
  - It returns model id, display name (the id), and whether the model has a
    cache-read and a cache-write price. It returns no other figures; the
    tooltip of a cell shows the per-token prices the row was priced with.
  - Its source is the effective price table (`Service.priceTable`), including
    overrides.
  - The `pricing.Table` needs a public accessor that lists its models; today
    `models` is private.
  - It lists only models with a usable price. The 13 snapshot entries priced
    0/0, which `Table.Lookup` treats as unpriced, are left out.
  - Ids are listed as the table stores them, including provider-prefixed ones
    (`gemini/…`). An override name absent from the snapshot is listed too.
- The toolbar gets a searchable select: "Vergleich mit API-Modell" /
  "Compare with API model". It has an "Aus" / "Off" entry, and the list has
  about 245 entries, so it needs search.
- The choice is a per-user preference stored like `activity.groupByChain`.
  A stored model that is no longer in the table falls back to Off.

### 4.2 Pricing a row

For a row with `BillingUnit` = tokens (or empty) and the chosen model M:

```
cost_usd = input × p_in + cache_read × p_read + cache_write × p_write + output × p_out
```

- The long-context tier applies per request, exactly as `CostUSDTier` does
  today: input + cache read + cache write above 200k tokens.
- When M has no cache-read price, cache-read tokens are priced as input.
  When M has no cache-write price, cache-write tokens are priced as input.
  OpenAI models fall in the second case.
- The token split (input / cache read / cache write) comes from §4.3. Output
  tokens are taken as recorded; reasoning tokens are already part of output.
- The result is in USD. The frontend shows it in the user's cost unit with
  `currency_usd_per_eur`, and in `$` when no factor is set, like the vendor
  cost.
- M must resolve to a usable price through `Table.Lookup`, otherwise the
  request answers 400 (§4.5). This can happen for a stale preference, or for
  an override removed after the page loaded. A row that is not token-metered
  gets no value (null), not 0.

### 4.3 The cache split: simulate the API's cache per conversation

The recorded split depends on where a request ran.
- Self-hosted servers report cache reads from their own KV cache, which
  behaves differently from an API's prompt cache: a single slot, eviction by
  other sessions, no TTL. They never report cache writes.
- OpenAI reports reads but never writes.
- Only Anthropic sources report both.

So for the comparison, the split is **simulated** as the target API would
have produced it. The recorded local cache read is not reused.

**Base rule.** The model is an API that caches automatically up to the end of
each prompt, which is how Claude Code places its breakpoint. Every prompt
token that is not read from the cache is therefore written:
`write_n = P_n − read_n`. Only `read_n` needs deciding. Here
`P_n = input_tokens + cached_tokens + cache_write_tokens`, the whole prompt
as recorded. There is no stored prompt column; it is this expression.

**Where `read_n` comes from, by row kind:**

| Row | `read_n` | `write_n` | "≈" |
|---|---|---|---|
| Vendor row with a recorded cache write (an Anthropic source) | recorded `cached_tokens` | recorded `cache_write_tokens` | no |
| Other vendor row (`account_id` set, e.g. OpenAI/Codex) | recorded `cached_tokens` (a real API cache read) | `P_n − read_n` | yes |
| Self-hosted row in a chain | simulated (below) | `P_n − read_n` | yes |
| Row in no chain | 0 | 0 (all input) | no |

- **No chain.** A row with no chain is priced as plain uncached input.
  Without a conversation, nothing indicates that the client would have used
  prompt caching (*my call*).
- **The simulation for a self-hosted row n in a chain:**
  - **No predecessor:** `read_n = 0`.
  - **Continuation:** n starts no later than the TTL after its predecessor
    n−1 finished, and the prompt did not shrink (`P_n ≥ P_{n−1}`). Then
    `read_n = P_{n−1}`.
  - **Prompt shrank** (`P_n < P_{n−1}`): the conversation was compacted, or
    the client restarted from a summary because the context window was full.
    The old prefix is gone, so `read_n = 0`.
  - **Gap exceeded the TTL:** the cache expired, so `read_n = 0`.
- **Conversation chain.** Requests belong to one chain when they share
  `session_id`, `agent_id` and the model. The model is
  `COALESCE(NULLIF(requested_model, ''), model)`, because rows before
  migration 61 have no requested model.
  - Only conversation-scoped session sources form chains: `claude-code`,
    `codex`, `chat` and `header`. The fallbacks of `session_extract.go` (the
    body `user` field, `metadata.user_id` from other clients,
    `prompt_cache_key`) can join interleaved conversations, so their rows
    count as "no chain" (*my call*).
  - `agent_id` separates Claude Code sub-agents. It is read only on
    `/v1/messages`, so Codex/OpenAI chains have no sub-agent separation (a
    documented limit).
  - The model separates side calls, such as title generation on a small
    model, that share the session id.
- **Time.** `created_at` is when a request **finished**, and there is no
  start column. The start is `created_at − latency_ms`, as elsewhere in the
  code.
  - Chains are ordered by start.
  - The gap compared with the TTL is `start_n − created_at_{n−1}`.
  - Requests that overlap in time are treated as a continuation (a
    documented limit).
- **TTL:** 5 minutes, the API default for Anthropic and OpenAI. It is a
  constant in the pricing code, not a setting.
- **Writes only matter where M charges them.** When M has no cache-write
  price, written tokens are priced as input (§4.2), so for an OpenAI target
  only the reads change the figure.
- **Estimate mark.** A value is marked estimated ("≈") when its split was
  simulated or derived (the "≈" rows of the table). The tooltip says the
  cache split was estimated from the session.

Why this handles the user's two cases:
- **Compaction:** the prompt shrinks, so the old prefix counts as lost and
  the compacted prompt is written anew.
- **A full cache or context:** the client compacts or restarts, so the prompt
  shrinks. A full local KV cache, or eviction by another session, no longer
  matters, because the local cache figures are not used.

Limits of the estimate, stated in the docs:
- Parallel sub-agents that share an `agent_id` look like one chain, and on
  Codex/OpenAI there is no `agent_id` at all.
- Requests in one chain that overlap in time are treated as a continuation.
- An API cache breakpoint not at the end of the prompt would cache less.
- Requests inside one chain that branch (an edit, then a retry) are treated
  as a continuation.

### 4.4 Server computation

- The simulation needs each self-hosted chained row's predecessor. Compute it
  in the usage store with window functions over the chain partition:
  - `LAG` of the prompt expression and of `created_at`;
  - partitioned by `user_id`, `session_id`, `agent_id` and the model expression;
  - ordered by the start expression;
  - restricted to the chain-forming session sources.

  SQLite (3.25+) and Postgres both support window functions.
- `usage_events` has no index on `session_id`. A migration adds
  `(session_id, created_at)` so the chain window stays cheap.
- **Flat list:** the page query returns the predecessor fields per row. The
  window must run over the whole chain, not only the page, so the window is
  evaluated before paging or filtering. The query computes it over a
  subquery restricted to the sessions that appear on the page.
- **Groups:** group sums cannot be priced from token sums, because of the
  per-request tier and the per-request split. The store returns, per group,
  token buckets of the simulated split keyed by long-context tier. That is
  four sums per tier: input, read, write and output. The server prices each
  bucket with M and adds them up.
  - This mirrors `VendorTokenBucket` and `priceBuckets`, with the simulated
    split instead of the recorded one.
  - It also returns whether any row of the group was estimated, to set "≈"
    on the group.
- **Memory store:** it mirrors the same computation in Go, for tests and for
  the memory backend.
- **Cost:** the extra work runs only when a comparison model is set. Without
  one, the queries are unchanged.

### 4.5 API

- `GET /api/portal/usage` and `GET /api/portal/usage/groups` accept
  `compare_model=<id>`. An unknown id returns 400 `usage.compare_model_unknown`.
- Each row gets `compare_cost_usd` (number or null) and
  `compare_cost_estimated` (bool, omitempty).
- Each group gets `compare_cost_usd` and `compare_cost_estimated`.
- The scope rules are those of the endpoints today. The comparison adds
  almost no data the viewer could not already see. One exception: where a
  project membership widens the view, a visible row's chain predecessor can
  be the same user's row under another project's token, which the viewer
  cannot see, and the value then reveals that hidden request's prompt size
  (documented in ADR-128 and telemetry §8.4.6).

### 4.6 Frontend

- **Toolbar:** the searchable model select, with the preference.
- **Flat table:** a new column "Hätte gekostet (‹model›)" / "Would have cost
  (‹model›)". It is shown only while a model is selected, sits next to
  `cost_eur`, and is formatted with the cost unit.
  - The tooltip shows the token split used (input / cache read / cache write
    / output), the model's per-million prices, and the estimate note.
- **Group view:** the same column per group, and in member rows.
- **i18n:** de and en for every new string.

### 4.7 Docs

- **Telemetry:** a new subsection in
  `docs/architecture/cross-cutting/telemetry-usage-observability.md` (next to
  the vendor cost §8.4.x) on the comparison and the cache simulation, with
  its limits.
- **API surface and OpenAPI:** the new endpoint, the parameter, the fields and
  the error code.
- **ADR-128:** the comparison is read-time on the server, and the cache split
  is simulated per conversation chain.
- **Glossary:** "Vergleichskosten" / "comparison cost".

## 5. Left to the builder

- The exact SQL shape: a window over the session subset for pages, and
  buckets for groups.
- The DTO field names, within the shape above.
- The select component: reuse an existing searchable select if the frontend
  has one.

## 6. Review focus

1. A group's comparison cost equals the sum of its member rows' values, for
   every group level.
2. A compaction (shrinking prompt) mid-session prices the next request as a
   full write, not a read.
3. An OpenAI target never charges cache writes, and an Anthropic target
   charges them at its write price.
4. A session that spans a page boundary gets the same values on both pages
   as in the group view.
5. A row without a session id, and an image or audio row: recorded split
   for the first, and an empty cell, not 0, for the second.
