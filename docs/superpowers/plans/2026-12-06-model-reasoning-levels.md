# Per-model reasoning levels — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A mapping carries reasoning levels (probed from llama.cpp `/props`, manually overridable). `/v1/models` publishes them. Requests to llama.cpp, vLLM and llama-swap map any requested effort onto them. The portal chat offers a selector, and gateway-connect's Codex catalog reads them.

**Architecture:** A pure domain unit `routing/reasoning.go` holds the canonical levels, the mapping rule and the intersection. A new table `model_mapping_reasoning` (migration 125) uses the same source and rank rule as the capability verdicts. The app-health `/props` probe writes it. The portal mapping API and `MappingForm` edit it. `ModelDTO` folds it fail-closed, and every listing reads it from there. The gateway resolves the routed mapping's setting per request and rewrites the effort on both the translate path and native passthrough. The token flag `claude_effort_compatibility` is retired to a no-op.

**Tech Stack:** Go (gateway/backend `op-ai-gateway`, gateway-connect `op-ai-gateway-connect`), SQLite + Postgres, React/TypeScript/MUI (gateway/frontend).

**Spec:** `docs/superpowers/specs/2026-12-06-model-reasoning-levels-design.md`

Abbreviations: BE = `gateway/backend/internal`, FE = `gateway/frontend/src`, GC = `gateway-connect/internal`.

## Global Constraints

- Canonical order: `off < minimal < low < medium < high < xhigh < max`. Input aliases are `none` → `off` and `disabled` → `off`. Any other unknown string means "no request".
- Mapping rule:
  - exact match is used as is;
  - `off` with no `off` in the list → the lowest level;
  - otherwise the nearest level by rank, excluding `off`; on a tie the higher one wins.
- Sending:
  - level ≠ off → `chat_template_kwargs.reasoning_effort=<level>` plus top-level `reasoning_effort`, and never `enable_thinking`;
  - off → `chat_template_kwargs.enable_thinking=false` only, with no `reasoning_effort` anywhere.
- Covered kinds: `llama_cpp`, `vllm`, `llama_swap`, including a `server_agent` whose `LiveProgressSpecType` is one of those (`targetUsesChatTemplateKwargs`). All other targets keep today's behaviour. On them the newly parsed sources (chat `reasoning_effort`, Anthropic `output_config.effort` and `thinking`) are cleared. Responses `reasoning.effort` keeps flowing.
- Sources are `manual` (rank 3) and `llama_cpp_props` (rank 1). A probe never overwrites a manual row. "automatisch" deletes the row; "kein Reasoning" is a manual row with empty levels.
- Validation: levels are canonical, unique and in canonical order; the default is in the levels; `off` must not be the only level; empty levels means an empty default.
- `/v1/models` and the LM Studio listing get `"reasoning":{"levels":[...],"default":"..."}`, present only when the levels are non-empty. Aggregation is fail-closed: an unknown or "none" covered mapping empties the set, uncovered mappings are ignored, and a group takes the intersection of its members.
- The aggregated default is the common default if all mappings agree; otherwise the intersection level nearest (by the mapping rule) to the default of the lowest-ID mapping.
- `claude_effort_compatibility`:
  - nothing reads it any more;
  - the column stays, and the API accepts and returns it as a deprecated no-op;
  - the UI toggles are removed.
- The gateway probes only on the gateway side (`cmd/gateway/app_health.go`). The server-agent duplicate `detectCapabilities` and agent ingest stay unchanged, so no agent `Version` bump.
- UI texts are German with English i18n. The German level labels are Aus, Minimal, Niedrig, Mittel, Hoch, Sehr hoch and Maximal. The default entry is "Standard des Modells (<label>)".
- Repo pitfalls:
  - golangci-lint `fmt --diff` and `run` per Go module;
  - frontend `npm run format:check`, no ES2023 library calls, no `toBeInstanceOf(Blob)`;
  - typed errors for capitalised German messages (staticcheck ST1005);
  - the Postgres store subtests need `OP_AI_GATEWAY_TEST_POSTGRES_DSN`; provision Postgres as CI does for Task 2.
- Commits are in English with substantive bodies and no Claude co-author trailer. `docs/implementation-status.md` is updated after each task.

## Review Focus

1. **A Codex `medium` or Claude Code `max` request to Qwen 4 (`off, low, high, xhigh`)** succeeds with `high` / `xhigh` on both the translate path and native passthrough. Pinned by Task 6 `TestTranslatePathMapsUnknownLevelToNearest` and Task 7 `TestNativePassthroughRewritesClientEffortToMappedLevel`.
2. **Effort on a covered mapping without levels** (an older llama.cpp, or one never probed) is dropped from the upstream body, not forwarded. Pinned by Task 6 `TestTranslatePathDropsEffortWithoutLevels` and Task 7 `TestNativePassthroughStripsEffortWithoutLevels`.
3. **An operator's manual levels survive the next app-health probe** and a probe reporting different levels. Pinned by Task 3 `TestProbeDoesNotOverwriteManualReasoning`.
4. **A chat whose model is switched to one without levels, or one where the stored level is missing,** runs without error and without sending the stale level. Pinned by Task 9 `TestPrepareChatRunClearsUnofferedReasoningEffort`.
5. **Vendor routes cost and behaviour are unchanged.** An OpenAI chat request with `reasoning_effort` to an OpenAI-compatible vendor target, and an Anthropic request with `output_config.effort` to the Anthropic vendor, carry no effort upstream, exactly as before. Pinned by Task 6 `TestUncoveredTargetsKeepTodaysEffortBehaviour`.

---

### Task 1: Reasoning domain unit

**Files:**
- Create: `BE/routing/reasoning.go`, `BE/routing/reasoning_test.go`

**Interfaces:**
- Produces:
  - `type ReasoningSetting struct { Levels []string; Default string; Source string; CheckedAt time.Time }`. Empty `Levels` means "no reasoning".
  - `var ReasoningLevelOrder = []string{"off","minimal","low","medium","high","xhigh","max"}`
  - `func NormalizeReasoningLevel(s string) (string, bool)`: trims and lowercases, applies the aliases; returns false for unknown values.
  - `func ValidateReasoningSetting(rs ReasoningSetting) error`: German typed errors (`ErrReasoningLevelInvalid`, `ErrReasoningLevelOrder`, `ErrReasoningDefaultInvalid`, `ErrReasoningOffOnly`).
  - `func MapReasoningLevel(requested string, levels []string) (applied string, ok bool)`: ok=false when `levels` is empty or `requested` is unknown/empty.
  - `func ProbedReasoningDefault(levels []string, templateDefault string) string`: uses the template default if it is in `levels`; else the highest level ≤ `high`; else the lowest level.
  - `func IntersectReasoning(settings []ReasoningSetting) (ReasoningSetting, bool)`: settings are ordered by mapping ID (the caller sorts). Returns false if any entry has empty levels or the intersection is empty. Default rule as in Global Constraints.
  - `func SortReasoningLevels(levels []string) []string`: canonical order, deduplicated, unknown names dropped.

- [ ] **Step 1:** Write table tests:
  - `TestNormalizeReasoningLevel` (none/disabled/OFF/" High " → off/off/off/high; "turbo" → false).
  - `TestMapReasoningLevelQwen4`: levels `[off low high xhigh]`; medium→high, max→xhigh, minimal→low, none→off, high→high.
  - `TestMapReasoningLevelQwen38`: `[low medium xhigh]`; high→xhigh (tie medium/xhigh → higher), off→low, max→xhigh, minimal→low.
  - `TestMapReasoningLevelSingle`: `[high]`; everything → high, including off.
  - `TestMapReasoningLevelEmptyOrUnknown` → ok=false.
  - `TestValidateReasoningSetting`: rejects unknown names, wrong order, duplicates, a default not in the levels, levels `[off]`, and a non-empty default with empty levels.
  - `TestProbedReasoningDefault` (`[low high xhigh]` with "" → high; with "xhigh" → xhigh; `[xhigh max]` → xhigh; `[low medium]` → medium).
  - `TestIntersectReasoning`:
    - agreeing defaults;
    - differing defaults → nearest to the first entry's default;
    - one entry empty → false;
    - disjoint → false.
- [ ] **Step 2:** `cd gateway/backend && go test ./internal/routing/ -run Reasoning` → FAIL (undefined).
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Same command → PASS; `golangci-lint fmt --diff && golangci-lint run`.
- [ ] **Step 5:** Create `docs/implementation-status.md` (task list, Task 1 done). Commit `feat(routing): canonical reasoning levels and mapping rule`.

### Task 2: Storage (migration 125, both stores)

**Files:**
- Modify:
  - `BE/store/migrate.go` (list entry `{version: 125, name: "model_mapping_reasoning", up: migration125Up}` after line 159, and the function after `migration124Up`)
  - `BE/routing/store.go` (`MappingStore` interface near line 2811–2878)
  - `BE/routing/memory_store.go` (mirror + delete cascade list ~line 1113)
- Create: `BE/store/sqlite_reasoning.go`, `BE/store/migration125_reasoning_test.go`
- Modify: `BE/store/routing_store_conformance_test.go`, `docs/architecture/reference/data-model.md` (row 125, count "125 migrations" and the heading anchor plus the links to it), `docs/architecture/cross-cutting/persistence.md:200`

**Interfaces:**
- Consumes: Task 1 `ReasoningSetting`, `ValidateReasoningSetting`, `CapabilitySourceRank`.
- Produces (on `routing.MappingStore`, SQL and memory):
  - `MappingReasoning(ctx context.Context, mappingID string) (ReasoningSetting, bool, error)`: bool=false when there is no row.
  - `MappingReasoningForMappings(ctx context.Context, ids []string) (map[string]ReasoningSetting, error)`: chunked like `capabilityBatchChunk`.
  - `UpsertMappingReasoning(ctx context.Context, mappingID string, rs ReasoningSetting) error`: rank-guarded in SQL like `capabilityRankCase` (incoming rank ≥ stored rank); validates with `ValidateReasoningSetting`.
  - `DeleteMappingReasoning(ctx context.Context, mappingID string) error`
- Table: `model_mapping_reasoning (mapping_id text primary key references model_mappings(id) on delete cascade, levels text not null, default_level text not null, source text not null, checked_at <dl.timestampType()> not null)`. `levels` is a JSON array.

- [ ] **Step 1:** Tests:
  - `TestMigration125CreatesReasoningTable` (`forEachDialectMigratedTo(t, 124, …)`, then migrate and insert/select).
  - Conformance cases:
    - `TestReasoningUpsertAndRead`
    - `TestReasoningProbeDoesNotOverwriteManual` (manual then llama_cpp_props → manual stays)
    - `TestReasoningManualOverwritesProbe`
    - `TestReasoningDeleteRestoresAuto`
    - `TestReasoningCascadesOnMappingDelete`
    - `TestReasoningBatchRead` (more than 1000 IDs)
    - `TestReasoningRejectsInvalidSetting`
  - Run against the memory store and SQL on both dialects.
- [ ] **Step 2:** Run with the Postgres DSN set (provision like CI, see AGENTS.md / `.github/workflows/ci.yml`): `cd gateway/backend && go test ./internal/store/ ./internal/routing/ -run 'Reasoning|Migration125'` → FAIL.
- [ ] **Step 3:** Implement migration, SQL store, memory store, interface.
- [ ] **Step 4:** Same command → PASS on SQLite and Postgres (the report must show the Postgres subtests ran, not skipped). Lint.
- [ ] **Step 5:** Data-model doc row and count. Commit `feat(store): model_mapping_reasoning table (migration 125)`.

### Task 3: `/props` probe writes reasoning

**Files:**
- Modify: `BE/provider/model_info.go` (`ModelInfo` line 20, `detectCapabilities` line 258, `capsAny` line 297, `PickModelCapabilities` line 367), `gateway/backend/cmd/gateway/app_health.go` (`applyCapabilityWrite` line 706, `probedCapabilityRows` line 782, `{model}` branch ~2632, single branch ~2640–2700)
- Test: `BE/provider/model_info_test.go`, the existing app-health test file for `applyCapabilityWrite`

**Interfaces:**
- Consumes: Tasks 1–2.
- Produces:
  - `provider.Capabilities` gains `ReasoningLevels []string` (canonical, via `SortReasoningLevels`), `ReasoningDefault string` and `ReasoningProbed bool` (true only when `chat_template_caps.reasoning_effort_levels` was present).
  - `detectCapabilities` reads `chat_template_caps.reasoning_effort_levels`, a template default effort and a thinking on/off toggle. For the exact field names, check current llama.cpp `tools/server/README.md`. If no toggle field exists, never add `off`. Unknown names are dropped and logged at debug level.
  - `applyCapabilityWrite` additionally upserts `ReasoningSetting{Levels, Default: ProbedReasoningDefault(...), Source: routing.CapabilitySourceLlamaCppProps}`, but only when `caps.ReasoningProbed` is true and the mapping's effective kind is covered. A manual row is never touched, through the rank guard.

- [ ] **Step 1:** Tests:
  - `TestDetectCapabilitiesReadsReasoningLevels`: fixture with `"chat_template_caps":{"supports_reasoning_effort":true,"reasoning_effort_levels":["low","high","xhigh"]}` → levels `[low high xhigh]`, probed true.
  - `TestDetectCapabilitiesWithoutReasoningField` → probed false.
  - `TestDetectCapabilitiesDropsUnknownLevel` (`["low","turbo"]` → `[low]`).
  - `TestDetectCapabilitiesThinkingToggleAddsOff` (if a toggle field exists; otherwise a test that `off` is never added).
  - `TestProbeWritesReasoningForCoveredKind`
  - `TestProbeSkipsReasoningForUncoveredKind` (e.g. an OpenAI-compatible generic kind)
  - `TestProbeDoesNotOverwriteManualReasoning` (Review Focus 3)
  - `TestProbeWithoutReasoningFieldLeavesRowUntouched`
- [ ] **Step 2:** `go test ./internal/provider/ ./cmd/gateway/ -run 'Reasoning|DetectCapabilities'` → FAIL.
- [ ] **Step 3:** Implement. The covered-kind check uses the same kind set as `targetUsesChatTemplateKwargs`. Extract a shared `routing.KindUsesChatTemplateKwargs(kind string) bool` in this task and make `targetUsesChatTemplateKwargs` call it, adding `ProviderLlamaSwap`. Rewrite that function's doc comment (lines 8–31) and update `TestChatTemplateKwargsKindsShareOneStringAcrossBothVocabularies`.
- [ ] **Step 4:** PASS; lint.
- [ ] **Step 5:** Commit `feat(gateway): probe reasoning levels from llama.cpp /props`.

### Task 4: Mapping API and MappingForm

**Files:**
- Modify:
  - `BE/portal/service_applications.go` (`CreateMappingRequest` line 2374, `UpdateMappingRequest` line 2425, `ModelMappingDTO` line 2278, `mappingDTO` line 3542, create ~2588/2662, update ~2757/2936)
  - `docs/architecture/reference/openapi.yaml` (mapping schemas)
  - `FE/api/models.ts` (`PortalModelMapping` line 212, `CreateMappingRequest` 301, `UpdateMappingRequest` 333)
  - `FE/components/MappingForm.tsx` (values line 38, seeds ~333–378, submit ~502–568, field near the capability block ~725–815)
  - `FE/i18n.ts` (de + en)
- Test: the portal mapping tests in `BE/portal/`, `FE/components/MappingForm.test.tsx`

**Interfaces:**
- Consumes: Tasks 1–3.
- Produces:
  - Request field `Reasoning *MappingReasoningInput \`json:"reasoning,omitempty"\``, where `MappingReasoningInput{Mode string; Levels []string; Default string}` and Mode is `auto`, `levels` or `none`. Absent means unchanged on update.
  - Read DTO `Reasoning *MappingReasoningDTO \`json:"reasoning,omitempty"\`` with `{Levels []string; Default string; Source string; CheckedAt *time.Time}`, nil when there is no row.
  - Mode `levels` → manual upsert after `ValidateReasoningSetting`; `none` → manual upsert with empty levels; `auto` → `DeleteMappingReasoning`.
  - A reasoning input on an uncovered-kind mapping → 400 `mapping.reasoning_unsupported_kind`.
  - Sentinel errors map to 400 `mapping.reasoning_invalid` with the German message.
  - TS: `reasoning?: {mode:'auto'|'levels'|'none'; levels?: string[]; default?: string}` on requests; `reasoning?: {levels: string[]; default: string; source: string; checked_at?: string}` on `PortalModelMapping`.
  - Form field "Reasoning-Stufen":
    - select automatisch / Stufen festlegen / kein Reasoning;
    - for "Stufen festlegen", a checkbox per canonical level and a default select limited to the checked levels;
    - hint `automatisch erkannt (llama.cpp) · geprüft am <date>`, or `manuell`, from the read DTO;
    - hidden for uncovered kinds, using the same kind detection the form already has for capability visibility, or the server type.
  - Only send `reasoning` when it changed from the seed, like the `capability_verdicts` diff.

- [ ] **Step 1:** Backend tests:
  - `TestCreateMappingWithManualReasoning`
  - `TestUpdateMappingReasoningAutoDeletesRow`
  - `TestUpdateMappingReasoningNoneStoresEmpty`
  - `TestMappingReasoningInvalidRejected` (order, default, off-only)
  - `TestMappingReasoningUncoveredKindRejected`
  - `TestMappingDTOShowsReasoningSource`
  
  Frontend tests:
  - `shows detected levels with source hint`
  - `submits manual levels and default`
  - `default select only offers checked levels`
  - `switching to automatisch sends mode auto`
  - `hides reasoning field for vendor servers`
  - `sends no reasoning when unchanged`
- [ ] **Step 2:** Run → FAIL.
- [ ] **Step 3:** Implement and add the openapi entry.
- [ ] **Step 4:** `go test ./internal/portal/ -run Reasoning` and `npx vitest run src/components/MappingForm.test.tsx` → PASS. Lint and format.
- [ ] **Step 5:** Commit `feat(portal): edit a mapping's reasoning levels`.

### Task 5: Aggregation and model listings

**Files:**
- Modify:
  - `BE/portal/service.go` (`ModelDTO` line 1534, `modelsResponse` line 3109: batch read next to line 3132, fold next to lines 3177–3192, group intersection next to lines 3383–3440, assignment next to 3607)
  - `BE/gateway/server.go` (`handleOpenAIModels` ~2060, `lmStudioV1ModelsFromDTOs` line 2130)
  - `FE/api/models.ts` (`ModelOption` line 528)
  - openapi (`/v1/models` schema)
- Test: `BE/portal/` models tests, `BE/gateway/` models handler tests

**Interfaces:**
- Consumes: Tasks 1–2 (`MappingReasoningForMappings`, `IntersectReasoning`, `KindUsesChatTemplateKwargs`).
- Produces:
  - `ModelDTO.Reasoning *ModelReasoningDTO \`json:"reasoning,omitempty"\`` with `ModelReasoningDTO{Levels []string \`json:"levels"\`; Default string \`json:"default"\`}`, nil when there are no levels.
  - Fold: for each name, collect the settings of covered-kind views sorted by mapping ID. A covered view without a row counts as empty, which makes the fold fail-closed. Uncovered views are skipped. A name with no covered view gets no reasoning. Groups intersect their `OrderedOfferableMembers`' results.
  - `/v1/models` item `reasoning: {levels, default}` when non-nil; the LM Studio listing likewise.
  - TS `ModelOption.reasoning?: {levels: string[]; default: string}`.

- [ ] **Step 1:** Tests:
  - `TestModelsReasoningSingleMapping`
  - `TestModelsReasoningIntersectsMappings`
  - `TestModelsReasoningFailClosedOnUnknownMapping`
  - `TestModelsReasoningIgnoresVendorMapping`
  - `TestModelsReasoningGroupIntersectsMembers`
  - `TestOpenAIModelsCarriesReasoning`: exact JSON `{"levels":["off","low","high","xhigh"],"default":"high"}`; the key is absent when nil.
  - `TestLMStudioModelsCarriesReasoning`
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS (`go test ./internal/portal/ ./internal/gateway/ -run 'Reasoning|Models'`). Lint.
- [ ] **Step 5:** Commit `feat(gateway): publish reasoning levels in the model listings`.

### Task 6: Translate path

**Files:**
- Modify:
  - `BE/compat/openai.go` (`openAIChatRequest` line 27, `ParseOpenAIChatCompletions` ~82)
  - `BE/compat/anthropic.go` (`AnthropicMessagesRequest` line 28: add `Thinking json.RawMessage`; read `output_config.effort` and `thinking.type=="disabled"` unconditionally; keep `ParseAnthropicOptions` as an empty struct or remove its use, with all callers compiling)
  - `BE/gateway/inference_handlers.go:196`
  - `BE/inference/types.go` (line 292, 321)
  - `BE/gateway/chat_template_effort_policy.go:37`
  - `BE/gateway/inference_complete.go:185-194`
  - `BE/provider/openai_compatible.go` (478–510)
- Create: `BE/gateway/reasoning_resolve.go` (+ test)

**Interfaces:**
- Consumes: Tasks 1–3.
- Produces:
  - `inference.Request` gains `ReasoningEffortSource string \`json:"-"\``, one of `"chat"`, `"responses"`, `"anthropic"` or `""`. It is set by each parser that sets `ReasoningEffort`. `ReasoningThinkingOff bool \`json:"-"\`` is replaced by an applied level `"off"`. The provider writes `enable_thinking:false` when `ReasoningEffortViaTemplateKwargs && ReasoningEffort == "off"`.
  - `func (s *Server) reasoningFor(ctx context.Context, target routing.Target) (routing.ReasoningSetting, bool)`: reads by `target.RouteID`. The builder chooses the caching, for example a short TTL around `MappingReasoning`, and states it in the report.
  - `applyChatTemplateEffortPolicy(target, req)` becomes `(s *Server) applyReasoningPolicy(ctx, target routing.Target, req *inference.Request)`:
    - Uncovered kind: clear the effort when the source is `chat` or `anthropic`; keep `responses`.
    - Covered kind, setting has levels: `MapReasoningLevel`. If ok, set `ReasoningEffort=applied`, `ReasoningEffortViaTemplateKwargs=true`, and debug-log when applied ≠ requested. If not ok (unknown request), clear.
    - Covered kind without levels: clear.
  - `openAISamplingFields`: never write top-level `reasoning_effort` when it is `"off"`.
  - `openAIChatTemplateReasoningEffort`: `off` → `chat_template_kwargs.enable_thinking=false` and no `reasoning_effort` key; any other level → `reasoning_effort`.
  - The decision-emulation constant `low` goes through the same policy.

- [ ] **Step 1:** Tests:
  - `TestParseChatCompletionsReadsReasoningEffort`
  - `TestParseAnthropicReadsEffortWithoutTokenFlag`
  - `TestParseAnthropicThinkingDisabledIsOff`
  - `TestParseAnthropicOutputConfigWinsOverThinking`
  - `TestTranslatePathSendsLevelInKwargs` (exact upstream JSON)
  - `TestTranslatePathMapsUnknownLevelToNearest` (Review Focus 1, Qwen 4, medium → high)
  - `TestTranslatePathOffSendsEnableThinkingOnly` (exact JSON: no `reasoning_effort` key at top level or in the kwargs)
  - `TestTranslatePathDropsEffortWithoutLevels` (Review Focus 2)
  - `TestTranslatePathNoRequestSendsNothing`
  - `TestUncoveredTargetsKeepTodaysEffortBehaviour` (Review Focus 5: chat and anthropic cleared on a generic OpenAI-compatible target and on the Anthropic vendor; Responses keeps `reasoning.effort` to the OpenAI Responses provider)
  - `TestLlamaSwapTargetIsCovered`
  - `TestTokenFlagNoLongerChangesBehaviour` (flag on and off give an identical upstream body)
  - Existing `anthropic_effort_test.go` and `chat_template_effort*_test.go` are updated to the new rules. Record each changed expectation in the report.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** `go test ./internal/compat/ ./internal/provider/ ./internal/gateway/ -run 'Reasoning|Effort|Parse'` PASS; then the full `go test ./...` in gateway/backend (known load flakes: re-run in isolation). Lint.
- [ ] **Step 5:** Commit `feat(gateway): map requested reasoning effort onto the mapping's levels`.

### Task 7: Native passthrough

**Files:**
- Modify: `BE/gateway/native_effort_injection.go` (57–61, 116+), `BE/gateway/native_passthrough.go` (811–818, debug log ~900)
- Test: `BE/gateway/native_effort_injection_test.go`

**Interfaces:**
- Consumes: Task 6 `reasoningFor`, Task 1 `MapReasoningLevel`, `KindUsesChatTemplateKwargs`.
- Produces:
  - `wantsChatTemplateEffort(target routing.Target) bool`: no token or flavor parameter; covered kind only.
  - `rewriteNativeReasoningEffort(raw []byte, setting routing.ReasoningSetting, hasSetting bool) (out []byte, requested, applied string, err error)`:
    - Read the requested level from Responses `reasoning.effort`, Anthropic `output_config.effort` / `thinking.type=="disabled"`, top-level `reasoning_effort` and a client `chat_template_kwargs.reasoning_effort`.
    - The existing conflict errors stay (`errReasoningEffortConflict` when two client fields disagree after normalisation; `errChatTemplateKwargsNotObject`; `errOutputConfigEffortNotString`).
    - Remove all of those effort fields from the body. Keep the rest of `output_config` / `reasoning` objects, dropping only the `effort` key, and drop an object that becomes empty.
    - Write the mapped result:
      - level → `chat_template_kwargs.reasoning_effort`;
      - off → `chat_template_kwargs.enable_thinking=false`;
      - no setting or no levels → nothing.
    - A client-supplied `chat_template_kwargs.enable_thinking` → return the body unchanged with applied="".
  - Call site: for covered targets with a JSON content type, always call it; on error, keep `s.rejectInvalidOutputConfig`.

- [ ] **Step 1:** Tests:
  - `TestNativePassthroughRewritesClientEffortToMappedLevel` (Review Focus 1: Responses `reasoning.effort:"medium"` → body without `reasoning.effort`, kwargs `high`; Anthropic `output_config.effort:"max"` → `xhigh`, and the `output_config` without `effort` is dropped when empty)
  - `TestNativePassthroughOffWritesEnableThinkingOnly`
  - `TestNativePassthroughStripsEffortWithoutLevels` (Review Focus 2)
  - `TestNativePassthroughConflictStill400`
  - `TestNativePassthroughKeepsClientEnableThinking`
  - `TestNativePassthroughUncoveredTargetUntouched`
  - `TestNativePassthroughIgnoresTokenFlag`
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS; lint.
- [ ] **Step 5:** Commit `feat(gateway): rewrite native passthrough effort onto the mapping's levels`.

### Task 8: Retire the token switch

**Files:**
- Modify:
  - `FE/components/TokenList.tsx` (173, 309, 349, 389, 428, 815–822)
  - `FE/components/ServiceTokensSection.tsx` (108, 180, 235, 265, 324–325, 364, 655–662)
  - `FE/api/tokens.ts` (100, 152, 197)
  - `FE/api/services.ts` (115, 147, 166)
  - `FE/i18n.ts` (remove `tokenClaudeEffort`, `tokenClaudeEffortHint`)
  - their tests
  - `docs/architecture/reference/openapi.yaml` (mark the field `deprecated: true` with the description "No effect since per-model reasoning levels; accepted for compatibility")
  - `BE/portal/service.go` / `service_services.go` (comments only: keep storing and returning the field)
- Test: `TokenList.test.tsx`, `ServicesView.test.tsx`, a backend test `TestTokenEffortFieldAcceptedAsNoOp`

**Interfaces:**
- Consumes: Tasks 6–7 (nothing reads the flag any more; verify with `grep -rn ClaudeEffortCompatibility gateway/backend/internal --include=*.go | grep -v _test` showing only store, DTO and authz plumbing).
- Produces: no UI for the flag. The API still round-trips it, and `portal/authz.go:60` stays, so setting it still requires the right.

- [ ] **Step 1:** Tests:
  - frontend: `token form has no effort toggle` (both components);
  - backend: `TestTokenEffortFieldAcceptedAsNoOp` (create with true → 200, the field is returned, an inference request behaves the same as with false).
  - Remove or adjust the existing toggle tests.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** `npm run format:check && npm run lint && npm run build && npx vitest run src/components/TokenList.test.tsx src/components/ServicesView.test.tsx`; `go test ./internal/portal/ ./internal/gateway/ -run Effort` PASS.
- [ ] **Step 5:** Commit `refactor(portal): retire the Claude Code effort token switch`.

### Task 9: Portal chat

**Files:**
- Modify:
  - `BE/portal/service_chats.go` (`ChatRunSettings` line 386, self-heal ~756–790)
  - `BE/gateway/chat_runs.go` (`buildChatCompletionsBody` line 1418, next to 1429–1434)
  - `FE/api/chat.ts` (`ChatSettings` line 169)
  - `FE/components/chat/ChatStore.tsx` (state ~730, refs ~1137/1441, restore ~1474, payload ~1568, context type ~290, exposure ~3179)
  - `FE/components/Chat.tsx` (next to the temperature/max-tokens controls ~432–480)
  - `FE/i18n.ts`
- Test: `BE/portal/` chat tests, `BE/gateway/` chat run body test, `FE/components/Chat.test.tsx` (or the existing chat settings test file)

**Interfaces:**
- Consumes: Task 5 `ModelDTO.Reasoning` and `ModelOption.reasoning`.
- Produces:
  - `ChatRunSettings.ReasoningEffort string \`json:"reasoning_effort,omitempty"\``.
  - Self-heal: if the chat model's `ModelDTO.Reasoning` is nil, or does not contain the stored value, clear it and persist (same pattern as `ServerOverride`).
  - Body: `payload["reasoning_effort"] = settings.ReasoningEffort` when non-empty.
  - Frontend:
    - `ChatSettings.reasoning_effort?: string`;
    - a select "Reasoning" shown only when the selected `ModelOption.reasoning` exists, with entries "Standard des Modells (<label of default>)" (value "") plus the model's levels with German labels;
    - the value resets to "" when the model changes to one that doesn't offer it.

- [ ] **Step 1:** Tests:
  - `TestPrepareChatRunClearsUnofferedReasoningEffort` (Review Focus 4)
  - `TestPrepareChatRunKeepsOfferedReasoningEffort`
  - `TestChatRunBodyCarriesReasoningEffort` (absent when empty)
  - Frontend:
    - `shows reasoning select only for models with levels`
    - `default entry names the model default`
    - `persists the chosen level in the chat settings`
    - `resets the level when switching to a model without it`
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS (Go + vitest + format/lint/build).
- [ ] **Step 5:** Commit `feat(portal): choose the reasoning level in the chat`.

### Task 10: gateway-connect reads reasoning

**Files:**
- Modify:
  - `GC/target/codex/catalog.go` (`qwenLevels` 34–40, `qwenReasoningLevels` 456, `setQwenDefaults` 723–730 and its call at 700, `remoteModel` 330–334, `validateRow` 353)
  - `GC/target/claudecode/descriptions.go` (39–45), `settings.go` (~215)
  - `GC/version/version.go` (`0.1.0` → `0.2.0`)
  - `gateway-connect/README.md` (replace the Qwen 3.8 table with data-driven levels)
- Test: `GC/target/codex/catalog_test.go` (incl. the golden fixtures: regenerate them deliberately and explain the diff in the report), `GC/target/claudecode/settings_test.go`

**Interfaces:**
- Consumes: Task 5's `/v1/models` `reasoning` shape.
- Produces:
  - `remoteModel.reasoning *remoteReasoning{levels []string; def string}`. It is validated: levels are strings; unknown names are dropped; a default not in the levels → the first level ≥ `high`, else the last level.
  - Catalog entry with reasoning:
    - `supported_reasoning_levels` = one `{effort, description}` object per level, with `off` written as `none`;
    - `default_reasoning_level` = default (`off` → `none`);
    - `supports_reasoning_effort_updates: true`.
  - Generic German descriptions per level: none „Kein Reasoning; direkte Antwort“, minimal „Minimaler Reasoning-Aufwand“, low „Weniger Reasoning-Aufwand“, medium „Mittlerer Reasoning-Aufwand“, high „Hoher Reasoning-Aufwand“, xhigh „Sehr hoher Reasoning-Aufwand“, max „Maximaler Reasoning-Aufwand“.
  - Without `reasoning`: the entry keeps its existing levels and default.
  - All Qwen-specific code is removed.
  - Claude Code: a description gains the label `Reasoning` after the capability labels when `reasoning` exists, respecting the 100-character trim.

- [ ] **Step 1:** Tests:
  - `TestCatalogTakesReasoningFromGateway`
  - `TestCatalogMapsOffToNone`
  - `TestCatalogKeepsExistingLevelsWithoutReasoning`
  - `TestCatalogHasNoQwenRule` (a slug containing "qwen3.8" without `reasoning` gets no injected levels)
  - `TestCatalogRejectsMalformedReasoning` (non-array levels → German error, no write)
  - `TestDescriptionAddsReasoningLabel`
  - Update the golden fixture.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** `cd gateway-connect && golangci-lint fmt --diff && golangci-lint run && go test -race ./... && GOOS=windows go vet ./... && GOOS=darwin go vet ./...` PASS. Also run the Codex integration tests against the real app-bundled Codex with temp `HOME`/`CODEX_HOME`, never `~/.codex`.
- [ ] **Step 5:** Commit `feat(gateway-connect): take reasoning levels from the gateway`.

### Task 11: Architecture docs, verification, cleanup

**Files:**
- Modify:
  - `docs/architecture/cross-cutting/compatibility-and-inference.md` (§9.2 lines 4033–4193 rewritten as "Per-model reasoning levels"; keep the anchor or update the forward reference at line 315)
  - `docs/architecture/09-architecture-decisions.md` (ADR-059 status "superseded by ADR-129"; new ADR-129 with the approaches from the spec)
  - `docs/architecture/05-building-block-view.md` (routing reasoning unit, probe)
  - `docs/architecture/11-risks-and-technical-debt.md` (backends without `/props` levels need manual entry; stale probe after a backend upgrade until the next app-health cycle; the effort risk row updated)
  - `docs/architecture/12-glossary.md:81` (term replaced by "Reasoning-Stufen")
  - `cross-cutting/security-auth-rbac.md`, `reference/api-surface.md` and `cross-cutting/routing-and-model-selection.md` mentions of the token flag
  - `reference/data-model.md` (`api_tokens` column marked deprecated)
  - README feature list if it mentions effort
- Delete: `docs/superpowers/`, `docs/implementation-status.md` (last step, after the final review)

- [ ] **Step 1:** Write the docs; `make lint-docs` → OK apart from the branch-local link failures, with no new ones.
- [ ] **Step 2:** Full verification:
  - gateway/backend with the Postgres DSN: `golangci-lint fmt --diff && golangci-lint run && go test ./...`;
  - server-agent: `go test ./...` (unchanged, sanity);
  - gateway-connect as in Task 10;
  - frontend `npm run format:check && npm run lint && npm run build && npm test`;
  - Sonar (`make sonar-up`, coverage, `make sonar-scan`, `sonar-findings` with revision == HEAD, `sonar-branch-findings` → 0 attributed).
- [ ] **Step 3:** Commit `docs: per-model reasoning levels in the architecture docs`. After the final whole-branch review: `git rm -r docs/superpowers docs/implementation-status.md` and confirm with `git diff --name-only origin/main...HEAD | grep -E '^docs/(superpowers|implementation-status)'` (no output).
