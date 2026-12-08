# Plan: Codex-only Responses items on local targets

Spec: `docs/superpowers/specs/2026-12-08-codex-items-local-targets-design.md`.
Branch `fix/codex-items-local-targets`. TDD per phase: tests first (RED), then
code (GREEN). Phases A and B touch disjoint files.

## Phase A: native passthrough sanitizer (gateway package)

Files: `gateway/backend/internal/gateway/switch_history.go`,
`switch_history_test.go`, call site in `native_passthrough.go` (around the
`sanitizeSwitchHistory` call, ~line 766), and any other caller of
`sanitizeSwitchHistory` (grep).

1. Tests (RED) in `switch_history_test.go`:
   - each drop rule (`additional_tools`, `web_search_call`, `item_reference`)
     for class local, counted in `dropped`;
   - `custom_tool_call` -> `function_call` with `arguments` == JSON string of
     `{"input":"..."}`, `input` key gone, `id`/`call_id`/`name`/`status`/an
     unknown field kept; non-string and missing `input` cases;
   - `custom_tool_call_output` -> `function_call_output`, string and list
     `output` kept byte-equal (as JSON);
   - counted in the new `converted` count;
   - a body mixing all of these plus a foreign reasoning item: every rule
     applies, item order otherwise preserved, large numbers preserved;
   - gate: an unswitched local Codex body (messages, function calls, own
     reasoning items with empty `encrypted_content`, top-level `tools` with
     `custom`/`namespace`/`web_search` types) returns the SAME slice and does
     not increment `switchHistoryParses`;
   - gate tolerates whitespace around the colon for the new type values;
   - OpenAI vendor class and Anthropic flavors are unchanged by these items
     (same slice for an OpenAI-class body containing them).
2. Code (GREEN): extend `sanitizeSwitchHistory` (third return `converted`),
   the local gate, and `sanitizeResponsesItems` (or a local-only helper);
   update all callers and the debug log at the call site to report the three
   counts with a generic message.
3. Verify: `go test ./internal/gateway/ -run 'SwitchHistory|ProxyNative|Switch'`
   then the whole package, `go vet`, `golangci-lint fmt --diff` and
   `golangci-lint run` for the module (from `gateway/backend`).

## Phase B: translate path (compat package)

Files: `gateway/backend/internal/compat/openai.go` and its tests.

1. Tests (RED): `parseOpenAIResponsesInputArray` (via the existing public
   entry used by tests) turns `custom_tool_call` into an assistant tool call
   with `Arguments` = `{"input":"..."}` and `custom_tool_call_output` into a
   tool message with the output text; consecutive custom/function calls merge
   into one assistant message like function calls do; reasoning threading
   works the same as for `function_call`.
2. Code (GREEN): add the two cases, reusing the `function_call` /
   `function_call_output` code paths.
3. Verify: `go test ./internal/compat/`, vet, lint as above.

## Phase C: docs and live check (main session)

- Fold the spec's durable content into
  `docs/architecture/cross-cutting/compatibility-and-inference.md` (provider
  switch section: replace "Item types other than reasoning/thinking ... are
  not touched", add probe rows).
- Live check of the sanitized original request shape on both local servers.
- Delete `docs/superpowers/` before the PR.
