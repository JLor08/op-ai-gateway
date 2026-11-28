# Decision emulation on self-hosted chat models — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development. Steps use checkbox (`- [ ]`) syntax.

**Goal:** Let an application or `server_agent` runtime spec opt an endpoint into `emulate`, so an opted-in token's decision requests are answered by a buffered chat completion with a JSON schema.

**Architecture:** `emulate` becomes a stored mode; the route functions return it for capable kinds; candidacy and listings additionally require the token opt-in; the gateway's existing emulated relay (part 1) runs against the self-hosted provider client, which now renders `OutputSchema`.

**Tech Stack:** Go (gateway/backend), React/TS (gateway/frontend).

**Spec:** `docs/superpowers/specs/2026-11-28-decision-emulation-self-hosted-design.md`. Part 1 is shipped on this branch; its behavior is described in `docs/architecture` (ADR-123; Compatibility §3.9/§3.10 "emulated route").

## Global Constraints

- New error codes exactly: `application.decision_emulation_unsupported` (400), `application.decision_emulation_conflict` (409), `runtime_spec.decision_emulation_unsupported` (400).
- Stored mode value exactly `emulate` (`routing.EndpointModeEmulate`); accepted by the `decisions_mode` and `systemone_mode` validators only, never by responses/messages modes.
- `response_format` shape exactly `{"type":"json_schema","json_schema":{"name":…,"schema":…,"strict":…}}`; Ollama: top-level `format` = the schema object.
- `reasoning_effort` is cleared for every non-subscription emulated target.
- Token opt-in `decisions_emulation` required on every admit/list path for an `emulate` route.
- Header `X-OP-Decision-Emulated: chat`; usage `decision_emulated = true`.
- `internal/provider` must not import `internal/compat`. No migration. No ServerAgent change.
- i18n German + English together. Repo text in English.

## Review Focus

- A token WITHOUT the opt-in asking a name served only by an emulate mapping: today's answer (`404 routing.model_not_capable` for an unprobed model), no upstream call. Test in Task 10 and Task 12.
- A name served by two mappings, one native (`decision: yes`, passthrough) and one emulate: a non-opted-in token always gets the native one; an opted-in token may get either. Test in Task 10.
- `decisions_mode: emulate` with `systemone_mode: passthrough` on one mapping: `/v1/systemone` stays native and needs its verdict; `/v1/decisions` emulates. Test in Task 12.
- A `server_agent` mapping whose spec says `emulate` but whose agent child is not loaded: the request starts it like any chat request (router ensure), no special casing; the probe never asks it. Test the probe skip in Task 10.
- An Ollama application: the `format` schema is sent and the JSON answer parses. Test in Task 9 and Task 12.

---

### Task 9: Provider rendering of `OutputSchema`

**Files:** `internal/provider/openai_compatible.go` (buffered `Complete` body ~:51-58; add a helper next to `openAISamplingFields` ~:471), `internal/provider/ollama.go` (`Complete` ~:31-50), `internal/inference/types.go` (update the `OutputSchema` doc ~:197-207), tests beside them.

- [ ] Failing tests: `TestOpenAICompatibleCompleteOutputSchema` (body carries the exact `response_format`; absent without schema); `TestOllamaCompleteOutputSchema` (`format` is the schema object; absent without).
- [ ] Implement; streaming bodies unchanged (the emulator is buffered only).
- [ ] `go test ./internal/provider/ ./internal/archtest/`; golangci-lint clean. Commit `feat(provider): JSON-schema output on the OpenAI-compatible and Ollama clients (#380)`.

### Task 10: Routing — stored `emulate`, candidacy with the token, probe skip

**Files:** `internal/routing/decisions_route.go` (`EffectiveDecisionsRoute` ~:47-51, `EffectiveSystemOneRoute` ~:91-93, `DecisionRouteExists` ~:118-129; add `DecisionEmulationCapableKind`), `internal/routing/endpoint_mode.go` (doc: now stored for the two decision modes), `internal/routing/resolver.go` (`filterCapable` ~:1788, `candidateCapable` ~:1818, `capabilityRowsSatisfy` ~:1855, `decisionRouteServes` ~:1839, `resolveServerOverride` ~:1658 + `Resolve` ~:866, `affinityCapabilityVerdict` ~:2055, `memberPool` ~:3137, `targetFrom` ~:3073), `internal/routing/served_flavors.go` (`MappingServesDecisionEndpoint` ~:187, `MappingServesAPIFlavor` ~:163), `cmd/gateway/app_health.go` (`systemOneCandidateFor` ~:2015, `openAIDecisionsInScope` ~:1998).

**Produces:** `routing.DecisionEmulationCapableKind(kind string) bool`; `Effective*Route(kind, EndpointModeEmulate, _, _) == (EndpointModeEmulate, DecisionEmulationCapableKind(kind))`; token-aware candidate filtering (`token auth.Token` threaded); `MappingServesDecisionEndpoint` gains a token (or a bool `emulationAllowed`) parameter — pick one shape and use it in Task 11.

- [ ] Failing tests (table): ordinary app vllm, mode emulate, no verdict rows → candidate for opted-in token on that endpoint, not for a non-opted-in token (`ErrModelNotCapable`); incapable kind (`vllm_sr`) with a stale stored emulate → not a candidate; server_agent with spec mode emulate (spec type vllm) → candidate for opted-in token; server_agent with spec passthrough and no verdict → still not a candidate for an opted-in token; native + emulate siblings (Review Focus 2); server override and group pool honour the same rule; probe skips a mapping with both modes in {emulate, disabled} and still probes one with a native endpoint.
- [ ] Implement (read the spec at candidacy for server_agent if the store allows; otherwise document the fallback in the report).
- [ ] `go test ./internal/routing/ ./cmd/gateway/ ./internal/archtest/`; lint clean. Commit `feat(routing): stored emulate mode for self-hosted decision endpoints (#380)`.

### Task 11: Portal — validators, save guards, listings, mapping DTO

**Files:** `internal/portal/service_applications.go` (`validDecisionsMode` ~:2053, `validSystemOneMode` ~:2064, `createDecisionModes` ~:2102, update ~:1070/1172/1178-1189/1438-1447, `refuseIncapableDecisionModes` ~:2114, mapping DTO `mappingDecisionRoute` ~:3518), `internal/portal/service_runtime.go` (`runtimeSpecDecisionModes` ~:1815, guard ~:1562), `internal/portal/service.go` folds (`decisionFlagsByName` ~:3688, `viewServesSystemOne` ~:3716, `anyDecisionFlagsByName` ~:3757, callers ~:3155), `internal/portal/service_model_offering.go` (`capabilityFlagsByName` ~:463), `internal/gateway/portal_application_endpoints.go` (~:220-253) and `portal_runtime_endpoints.go` (~:225) error rows.

- [ ] Failing tests: create/update accept `emulate` on both decision modes for a capable type and reject it on responses/messages modes; the three new codes on incapable types (create, update-with-type, stored-type conflict, spec); retype resets emulate to auto; mapping DTO route `"emulate"`; `Models(ctx, token)` lists the emulate mapping's decision flags and systemone flavor only for an opted-in token; redirect hint likewise.
- [ ] Implement.
- [ ] `go test ./internal/portal/ ./internal/gateway/ ./internal/archtest/`; lint clean. Commit `feat(portal): emulate decision mode on applications and runtime specs (#380)`.

### Task 12: Gateway — the emulate route for self-hosted targets

**Files:** `internal/gateway/decisions_handler.go` (`decisionsRoute` ~:182), `internal/gateway/systemone_handler.go` (`systemOneRoute` ~:304), `internal/gateway/decisions_emulation.go` (clear `ReasoningEffort` unless `target.Subscription`; log fields for a self-hosted target), `internal/gateway/native_passthrough.go` (`upstreamPath` ~:289: self-hosted emulated target → the chat path the client posts to), tests.

- [ ] Failing tests against a real `httptest` OpenAI-compatible upstream behind an ordinary vllm application with `decisions_mode: emulate`: `/v1/decisions` 200 with header and usage mark, upstream saw `response_format` and no `reasoning_effort`, provider_path the chat path; `/v1/systemone` with `systemone_mode: emulate`; mixed modes (Review Focus 3); non-opted-in token → no upstream call; Ollama app variant (upstream `/api/chat` with `format`); a `server_agent` target whose spec mode is emulate.
- [ ] Implement.
- [ ] `go test ./internal/gateway/` (known load flakes: re-run in isolation); lint clean. Commit `feat(gateway): emulated decision route on self-hosted chat models (#380)`.

### Task 13: Frontend

**Files:** `src/api/models.ts` (`DecisionsMode` ~:420, `SystemOneMode` ~:427, route types ~:418/:430), `src/components/shared/decisionsModes.ts` (add `decisionEmulationOffered(kind)` mirroring the backend set), `src/components/shared/ApiVariantControls.tsx` (options ~:52-66, selects ~:186-215), `src/components/MappingForm.tsx` (route label ~:114-125), `src/components/shared/format.ts` (error map ~:83-95), `src/i18n.ts`, tests beside them.

- [ ] Failing tests: emulate offered for vllm/ollama/server_agent-with-vllm-spec, not for vllm_sr/strata; selecting it sends `emulate`; route label shows Emulated; the three error codes have texts; i18n parity.
- [ ] Implement; `npm test`, `npm run build`, `npm run lint`, `npm run format:check`. Commit `feat(portal-ui): emulate decision mode (#380)`.

### Task 14: Docs

**Files:** ADR-123 (extend: self-hosted part, stored mode, kinds, token gate, probe skip, reasoning-effort clearing), Compatibility §3.9 item 11 and §3.10 item 3 route tables (new `emulate` row) and the emulated-route items, Routing & Model Selection capability-gate section, `reference/api-surface.md`, `reference/openapi.yaml` (mode enums, error codes), `reference/data-model.md` (mode values), External Vendor Accounts §4.2 subsection cross-link, risks.

- [ ] Write; `make lint-docs` (only the docs/superpowers reference may fail). Commit `docs: decision emulation on self-hosted chat models (#380)`.
