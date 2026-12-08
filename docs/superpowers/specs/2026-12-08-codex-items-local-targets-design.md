# Codex-only Responses items on local targets

Branch-local working file (removed before the PR; durable content goes to
`docs/architecture/cross-cutting/compatibility-and-inference.md`).

## Problem

A Codex CLI session that ran on an OpenAI model (ChatGPT subscription) and then
switches to a local model replays its history through the native
`/v1/responses` passthrough. That history contains item types only OpenAI
understands. The local servers reject the whole request:

- vLLM: `400 Unsupported input item type: additional_tools (parameter=input)`
- llama.cpp: `400 Cannot determine type of 'item'`

The session is unusable after the switch. #405 handled the same situation for
reasoning items only; `switch_history.go` deliberately leaves all other item
types untouched.

## Evidence (live probes, 2026-12-08, through the gateway)

One shape added at a time to a minimal valid request, against
`qwen3.8-27b-bf16-mtp` (vLLM) and `qwen3.8-27b-llama-mtp` (llama.cpp).
Both servers behave the same.

Rejected (400) as top-level `input` items:

| Item | Seen in Codex history as |
|---|---|
| `additional_tools` | tool definitions Codex injects after compaction / model switch (`role: developer`, `tools: [...]`) |
| `custom_tool_call` | freeform tool call (`name`, `input` string, `call_id`, `id`, `status`) |
| `custom_tool_call_output` | its result (`call_id`, `output` string or content-part list) |
| `web_search_call` | hosted web search call |
| `item_reference` | reference to a server-stored item |

Accepted (200): `phase` on assistant messages, developer messages,
`function_call` / `function_call_output`, `include`, `client_metadata`,
`prompt_cache_key`, top-level `tools` entries of type `custom`, `namespace`,
`web_search` (whether those tools are usable is not verified and is out of
scope).

Rewrite target accepted (200) on both servers: `function_call` with extra
`id`, `status` and `namespace` fields; `function_call_output` with an `id`
field and with `output` as a content-part list.

## Design

### Native passthrough, local class (`switch_history.go`)

For `flavor == openai_responses && class == switchClassLocal`, in addition to
the existing reasoning rules, top-level `input` items are edited:

- `additional_tools`: dropped. The request's own `tools` define what the local
  model can call; historical tool definitions add nothing it can use.
- `web_search_call`: dropped (a hosted-tool record the local server cannot
  replay and the model cannot act on).
- `item_reference`: dropped (it points at an item stored at the vendor; the
  local server cannot resolve it).
- `custom_tool_call`: converted to `function_call`. `type` becomes
  `"function_call"`, the `input` string is removed and `arguments` is set to the
  JSON string of `{"input": <input>}` (chat templates parse `arguments` as an
  object, so the freeform text must be wrapped). All other fields (`id`,
  `call_id`, `name`, `status`, unknown fields) stay as they are. A non-string
  `input` is wrapped as its raw JSON value (`{"input": <raw value>}`); a
  missing `input` becomes `{"input": ""}`. No data is lost and the call/output
  pairing survives.
- `custom_tool_call_output`: converted to `function_call_output` (only `type`
  changes; `output` in either form stays).

Conversion keeps the call/output pairing and the conversation history the
model needs to continue the work; dropping would leave the model blind to what
it already did.

Counting: `sanitizeSwitchHistory` gains a third count, `converted`, so the
debug log reports drops, strips and conversions separately. The call site log
message becomes generic ("edited replayed history for the target") with the
three counts.

Gate: the existing local gate (non-empty `encrypted_content`) is ORed with
`hasKeyWithValue(raw, "\"type\"", "\"additional_tools\"", "\"custom_tool_call\"",
"\"custom_tool_call_output\"", "\"web_search_call\"", "\"item_reference\"")`.
An unswitched local session (none of those values) is still not parsed; the
parse counter test proves it. Top-level tool types (`custom`, `namespace`,
`web_search`) must not trip the gate.

Only top-level `input` items are edited. No other flavor or class changes.

### Translate path (`compat/openai.go`)

`parseOpenAIResponsesInputArray` currently skips `custom_tool_call` and
`custom_tool_call_output` silently (tolerant default branch), so a translated
local target loses that part of the history. For parity with the passthrough:

- `custom_tool_call` is handled like `function_call`, with
  `Arguments` = JSON of `{"input": <input>}`, merging into a preceding
  assistant tool-call message the same way.
- `custom_tool_call_output` is handled like `function_call_output`.

`additional_tools`, `web_search_call`, `item_reference` keep being skipped.

## Out of scope

- Making Codex's namespaced/custom top-level tools callable on local targets.
- Vendor targets (they accept these items).
- `/v1/messages` and chat completions flavors.

## Acceptance

- Unit tests for each rule, the gate (hit and no-hit, no parse), same-slice
  no-op, number/unknown-field preservation, translate-path conversion.
- Live: the original failing request shape (an `additional_tools` item plus a
  `custom_tool_call` pair) returns 200 on both local servers through a gateway
  running the branch build (or, if no branch deployment is available, the
  sanitized body produced by the branch code returns 200 when sent directly to
  the deployed gateway).
