# API Compatibility & Inference

How OnPrem AI Gateway speaks three client protocols (OpenAI, OpenAI Responses,
Anthropic Messages) and two upstream dialects (Ollama, OpenAI-compatible) through
one provider-neutral internal model, and how streaming, tool-calling, multimodal
bodies, and model discovery are kept consistent across all of them.

## 1. The provider-neutral inference model

Every client request — regardless of which wire protocol it arrived on — is
parsed into one Go type before anything else happens: `inference.Request`
(`internal/inference/types.go`). It is the sole boundary between "edge" code
(protocol parsing/rendering) and "provider" code (upstream HTTP dialects); no
provider client ever sees a raw client body, and no edge handler ever builds an
upstream HTTP request directly.

| Field | Purpose |
|---|---|
| `APIFlavor` | fine-grained source protocol: `openai_chat_completions`, `openai_responses`, `anthropic_messages` |
| `Model` | the gateway model name the request is actually routed under — after the token's model-override rules, catch-all, and unknown-model redirect (see [Routing & Model Selection §2.1](routing-and-model-selection.md)) |
| `RequestedModel` | the client's original model name, before any of that; recorded on the usage event |
| `Messages []Message` | role + `[]ContentPart` (text/image/tool_result) + optional `ToolCalls`/`ToolCallID`/`Reasoning` |
| `Tools []Tool`, `ToolChoice any` | tool definitions; `ToolChoice` is forwarded upstream verbatim |
| `Stream`, `IncludeUsage` | streaming flag; OpenAI `stream_options.include_usage` |
| `MaxTokens`, `Temperature`, `Stop`, `ReasoningEffort` | sampling parameters, forwarded when set |
| `ClientSessionID`, `SessionSource`, `AgentID` | best-effort session continuity signal (§4) |
| `ServerOverrideID`, `ServerOverrideForceUnreachable` | pins routing to one AI-server (re-authorized per request; see [Routing & Model Selection](routing-and-model-selection.md)) |

`Message.Content` is `[]ContentPart{Type: text|tool_result|image, ...}` — a
message can carry text, one or more images, and (on a tool-result message) is
keyed by `ToolCallID`. `ToolCall.Arguments` is always the **raw JSON string**
exactly as produced by the model or sent by the client — every edge round-trips
it as a string rather than re-parsing, so no argument payload is ever mangled by
re-serialization.

The response side is the mirror: `provider.Response{Text, Usage, ToolCalls,
Reasoning, FinishReason}` (`internal/provider/mock.go`) for a buffered call, or a
sequence of `inference.StreamEvent{Type: text_delta|tool_call|completed|error,
...}` for a streamed one. `inference.Usage` normalizes token accounting to
OpenAI semantics: `InputTokens` **includes** the cached subset;
`CachedTokens`/`CacheWriteTokens` break out the Anthropic-only cache read/write
counts as a subset — `compat.AnthropicInputTokens` (`internal/compat/anthropic.go`)
is the one place that inverts this back to Anthropic's own (cache-exclusive)
convention.

## 2. Edge → translate/native → provider dispatch

```mermaid
flowchart TD
    subgraph Edges["Edge (internal/gateway)"]
        Chat["POST /v1/chat/completions<br/>/openai/v1/chat/completions"]
        Resp["POST /v1/responses<br/>/openai/v1/responses"]
        Msg["POST /v1/messages<br/>/anthropic/v1/messages"]
        CT["POST /v1/messages/count_tokens"]
        Img["POST /v1/images/generations<br/>/openai/v1/images/generations"]
        ImgEdit["POST /v1/images/edits (multipart)<br/>/openai/v1/images/edits"]
        Speech["POST /v1/audio/speech<br/>/openai/v1/audio/speech"]
        Transcribe["POST /v1/audio/transcriptions (multipart)<br/>/openai/v1/audio/transcriptions"]
        TranscribeD["POST /v1/audio/transcriptions/details (multipart, one-shot)<br/>/openai/v1/audio/transcriptions/details"]
        SysOne["POST /v1/systemone<br/>(bearer only, no /openai alias)"]
    end

    Chat --> ParseChat["compat.ParseOpenAIChatCompletions"]
    Resp --> NativeGate{"endpointModeFor(target,<br/>openai_responses)"}
    Msg --> NativeGate2{"endpointModeFor(target,<br/>anthropic_messages)"}
    CT --> CountTok["compat.CountAnthropicTokens<br/>(word-count estimate, no upstream call)"]
    Img --> CapGate{"Resolve with<br/>RequiredCapabilities=[image]"}
    CapGate -->|refused| Reject3["404 routing.model_not_capable"]
    CapGate -->|target| Native3["relayImages -> proxyNative:<br/>forward raw body<br/>to upstream /v1/images/generations"]
    ImgEdit --> CapGateE{"Resolve with<br/>RequiredCapabilities=[image_edit]"}
    CapGateE -->|refused| Reject4["404 routing.model_not_capable /<br/>images.edit_unavailable"]
    CapGateE -->|target| Native4["relayImageEdit -> proxyNative:<br/>multipart body verbatim (or rebuilt once)<br/>to upstream /v1/images/edits"]
    Speech --> CapGateS{"Resolve with<br/>RequiredCapabilities=[speech]"}
    CapGateS -->|refused| Reject5["404 routing.model_not_capable"]
    CapGateS -->|target| Native5["relaySpeech -> proxyNative:<br/>JSON body to upstream /v1/audio/speech,<br/>binary audio/wav streamed back"]
    Transcribe --> CapGateT{"Resolve with<br/>RequiredCapabilities=[transcription]"}
    TranscribeD --> CapGateT
    CapGateT -->|refused| Reject6["404 routing.model_not_capable /<br/>transcription.unavailable"]
    CapGateT -->|target| Native6["relayTranscription -> proxyNative:<br/>multipart body verbatim (or rebuilt once)<br/>to upstream /v1/audio/transcriptions<br/>(or /details for the one-shot twin),<br/>JSON response buffered, metered, written"]

    SysOne --> CapGateD{"Resolve with<br/>RequiredCapabilities=[decision]"}
    CapGateD -->|refused| Reject7["404 routing.model_not_capable /<br/>routing.no_model_route"]
    CapGateD -->|target| Native7["relaySystemOne -> proxyNative:<br/>JSON body, model rewritten,<br/>to upstream /v1/systemone,<br/>answer relayed verbatim, metered in tokens"]

    NativeGate -->|passthrough| Native["proxyNative:<br/>forward raw body (model rewritten,<br/>unreadable reasoning and<br/>Codex-only items edited, §6)<br/>to upstream /v1/responses"]
    NativeGate -->|translate| ParseResp["compat.ParseOpenAIResponses"]
    NativeGate -->|disabled| Reject1["404 responses.endpoint_disabled"]
    NativeGate2 -->|passthrough| Native2["proxyNative:<br/>forward raw body (model rewritten,<br/>unreadable thinking removed, §6)<br/>to upstream /v1/messages"]
    NativeGate2 -->|translate| ParseMsg["compat.ParseAnthropicMessages"]
    NativeGate2 -->|disabled| Reject2["404 messages.endpoint_disabled"]

    ParseChat --> Req["inference.Request"]
    ParseResp --> Req
    ParseMsg --> Req

    Req --> Resolve["routing.Resolver.Resolve<br/>(model+flavor → Target)"]
    Resolve --> Mux["provider.Multiplexer<br/>(dispatch by target.Provider)"]
    Native --> ProxyMux["provider.Multiplexer.ProxyNative<br/>(dispatch by target.Provider)"]
    Native2 --> ProxyMux
    Native3 --> ProxyMux
    Native4 --> ProxyMux
    Native5 --> ProxyMux
    Native6 --> ProxyMux
    Native7 --> ProxyMux

    Mux --> Ollama["OllamaClient<br/>/api/chat"]
    Mux --> OAIC["OpenAICompatibleClient<br/>{prefix}/chat/completions (default /v1)"]
    Mux --> Mock["Mock (dev/test)"]
    ProxyMux --> OAIC

    Ollama --> RenderChat["compat.OpenAIChatResponse"]
    OAIC --> RenderChat
    Mock --> RenderChat
    RenderChat -.->|or Responses/Anthropic render<br/>per originating edge| Client["client"]
```

Each of the three POST inference edges (chat completions, Responses, Messages)
funnels into exactly one `inference.Request`, one `Resolver.Resolve` call, and
one `provider.Multiplexer` dispatch — the multiplexing is entirely by
`target.Provider` (`internal/provider/multiplexer.go`), never by the client's
`APIFlavor`. That is what makes every upstream (Ollama, vLLM, llama.cpp,
llama-swap, LiteLLM) reachable from every client protocol: a Claude Code session
can be served by an Ollama-backed mapping, and a Codex session by a vLLM one,
with no special-casing.

`routing.NormalizeAPIFlavor` (`internal/routing/resolver.go`) reduces the fine-grained `APIFlavor` strings (`openai_chat_completions`, `openai_responses`,
`anthropic_messages`, `openai_images`, `openai_audio`, `decisions`) to the five coarse buckets
(`openai`, `anthropic`, `openai_images`, `openai_audio`, `decisions`) that a `model_mapping`'s
application declares
support for (§6) — see
[Routing & Model Selection](routing-and-model-selection.md) for how a mapping is
selected. **The Codex/generic-OpenAI split is by ENDPOINT, not by flavor**:
`/v1/chat/completions` and `/v1/responses` both normalize to `openai`, but they
are two distinct handlers (`handleOpenAIChat` / `handleOpenAIResponses`,
`internal/gateway/inference_handlers.go`) reachable at two distinct paths, and the session
extractor (§4) discriminates them by `sessionEndpoint`
(`internal/gateway/session_extract.go`) for exactly this reason.

## 3. Endpoints

| Client protocol | Endpoint(s) | Handler | Auth | Native passthrough |
|---|---|---|---|---|
| OpenAI Chat Completions | `/v1/chat/completions`, `/openai/v1/chat/completions` | `handleOpenAIChat` | `requireWebAnyScope` (session cookie **or** bearer) | none — always translated |
| OpenAI Responses (Codex) | `/v1/responses`, `/openai/v1/responses` | `handleOpenAIResponses` | `requireAnyScope` (bearer only) | `Target.ResponsesMode` (§6) |
| Anthropic Messages (Claude Code) | `/v1/messages`, `/anthropic/v1/messages` | `handleAnthropicMessages` | `requireAnyScope` (bearer only) | `Target.MessagesMode` (§6) |
| OpenAI Images generations | `/v1/images/generations`, `/openai/v1/images/generations` | `handleOpenAIImages` | `requireInternalOrBearerAnyScope` (bearer or internal loopback — never a session cookie) | **always** — there is no translate path (§3.4) |
| OpenAI Images edits (multipart) | `/v1/images/edits`, `/openai/v1/images/edits` | `handleOpenAIImagesEdit` | `requireInternalOrBearerAnyScope` (as generations) | **always** — a multipart relay, no translate path (§3.5) |
| OpenAI audio speech | `/v1/audio/speech`, `/openai/v1/audio/speech` | `handleOpenAISpeech` | `requireInternalOrBearerAnyScope` (as generations) | **always** — a binary-response relay, no translate path (§3.6) |
| OpenAI audio transcriptions (multipart) | `/v1/audio/transcriptions`, `/openai/v1/audio/transcriptions` | `handleOpenAITranscription` | `requireInternalOrBearerAnyScope` (as generations) | **always** — a multipart-in, JSON-out relay, no translate path (§3.7) |
| Diarized transcription (multipart, one-shot) | `/v1/audio/transcriptions/details`, `/openai/v1/audio/transcriptions/details` | `handleOpenAITranscriptionDetails` (the same `serveTranscription` as the row above) | `requireInternalOrBearerAnyScope` (as generations) | **always** — the transcription relay's one-shot second route, never streamed (§3.7 item 12) |
| System One decisions | `/v1/systemone` (no `/openai` alias) | `handleSystemOne` | `requireAnyScope` (bearer only — never a session cookie or the internal loopback) | **always** — a JSON relay; since Phase 4 the route is passthrough or a translate to the upstream's `/v1/decisions`, settled after the resolve from `Target.SystemOneMode` and the verdicts (`systemOneRoute`, §3.9 item 11, §6) |
| OpenAI Decisions | `/v1/decisions`, `/openai/v1/decisions` | `handleOpenAIDecisions` | `requireAnyScope` (bearer only — never a session cookie or the internal loopback) | `Target.DecisionsMode` (§6): **passthrough** to the upstream's `/v1/decisions`, or **translate** to and from System One, chosen after the resolve (§3.10) |
| System One model discovery | `/v1/systemone/models` | `handleSystemOneModels` | `requireAnyScope` (bearer only) | n/a (§3.9) |
| Anthropic token count | `/v1/messages/count_tokens`, `/anthropic/v1/messages/count_tokens` | `handleAnthropicCountTokens` | `requireAnyScope` (bearer only) | n/a — never calls an upstream |
| OpenAI model discovery | `/v1/models`, `/openai/v1/models` | `handleOpenAIModels` | `requireAnyScope` | n/a |
| Anthropic model discovery | `/anthropic/v1/models` | `handleAnthropicModels` | `requireScope("gateway:use")` | n/a |
| LM Studio v2 model discovery | `/api/v1/models`, `/openai/api/v1/models` | `handleLMStudioV1Models` | `requireAnyScope` (bearer only) | n/a |

`requireAnyScope` accepts **either** a normal `gateway:use` principal **or** a
service token's sole `llm:invoke` scope (service accounts); `requireWebAnyScope`
additionally accepts the portal session cookie (+ CSRF header on state-changing
methods) — `/v1/chat/completions` is deliberately the one inference endpoint
reachable that way (§9). Every body but the two multipart ones (the image edits
and the audio transcriptions) is read with `readRawJSONUnlimited` (§7); those two
bodies are `multipart/form-data` and each is read by its own capped reader (§3.5,
§3.7, §10). All eight POST handlers (the transcription one serves its plain and its `/details` route) call `liftInferenceDeadlines` before reading
the body (§6); the bearer live-transcription endpoint of §3.8, a ninth POST, lifts them as well, after its own gate, and so does the portal's `POST /api/portal/voice-chat-ticket` ([ADR-078](../09-architecture-decisions.md#adr-078--voice-chat-one-orchestration-websocket-composes-the-three-v1-cores-as-a-server-side-state-machine-with-a-pause-tolerant-continuation-window-a-deferred-commit-and-a-playout-aware-half-duplex-gate)): its co-load gate cold-starts up to three models for as long as `OP_AI_GATEWAY_VOICE_COLOAD_TIMEOUT` (default 120 s), which outlives the 30 s write deadline, so it lifts them once it has read the body and the chat and before the gate runs. The portal's section re-synthesis `POST /api/portal/voice-chat-synth` (issue #324, §3.6 item 12) lifts them too, right after its auth and before it reads the body, as the speech endpoint it fronts does, because a synthesis (a cold model's first one included) can outlive them.

### 3.1 OpenAI Chat Completions

`compat.ParseOpenAIChatCompletions` (`internal/compat/openai.go`) handles the
standard `messages` array (string or typed-block content, `image_url` blocks)
plus the **tool-call replay shape** a coding agent (e.g. opencode) sends on
turn 2+: an assistant message with `content: null` and a `tool_calls` array,
followed by a `role:"tool"` result message keyed by `tool_call_id`. Content is
required on every message *except* such a tool-call turn or a tool-result
message (`parseChatMessageContent`'s `contentOptional`).

**Inline images only for `sglang_omni`, no host paths for `sglang` ([ADR-103](../09-architecture-decisions.md#adr-103--sglang-and-sglang-omni-runtime-spec-types-duration-fallbacks-for-non-audiocpp-audio-and-inline-only-media-for-sglang-omni)).** When the resolved target's effective runtime spec type is
`sglang_omni`, every `image_url.url` must be a `data:` URL, whether the request arrived as chat completions or was
translated from Responses or Anthropic Messages. When it is `sglang`, it must be a `data:`, `http://` or `https://` URL
(the scheme case-insensitive). Otherwise the request is refused after routing as **400 `chat.media_url_unsupported`**
(`mediaURLsRefused`; the message says what the target accepts), logged at Warn and recorded as a usage row without an
upstream call. sglang-omni v0.2.0 reads a bare path from the model host and fetches any URL, and its chat image connector
allows private addresses; SGLang v0.5.23 reads a reference that starts with `/` or `file://` from its host
(`get_image_bytes`), and http(s) stays allowed for it, as for vLLM. A `passthrough` Responses or Messages mode is served as
translate for an `sglang_omni` target (§6), so neither body reaches it raw; the Responses translation keeps text only, so
no image reaches sglang-omni from `/v1/responses`. The top-level chat fields `audios`, `images` and `videos` never reach
the provider, which rebuilds the body from the fields it knows, and no chat audio reaches it either: an `input_audio` part
is refused at parse (`openai.content_unsupported`) and `modalities`/`audio` are dropped, so sglang-omni chat receives text
and inline images only. Not guarded: a spec whose type is misdeclared (an explicit `custom`), a static application fronting
an sglang-omni server, and a raw Responses or Messages passthrough to an `sglang` target (switching those modes to translate
closes it). Every other target is unchanged.

**No host paths for Strata, on the translate path and in the raw passthrough body
([ADR-111](../09-architecture-decisions.md#adr-111--strata-one-type-string-for-an-application-and-a-runtime-spec-a-main-last-gpu-placeholder-and-an-opt-in-windows-job-object-process-tree)).** Strata
(`Niko1221/Strata@c6f6427`) resolves an image reference in `Vision.load`: `data:` is decoded,
`http://`/`https://` is fetched, and anything else is read as a path on the model host
(`file://` stripped first), all with case-sensitive `startswith` checks; its only guard
concerns a browser `Origin`, which a gateway request never carries. So for a target whose
effective kind is `strata` — a `strata` application or a `server_agent` spec of type `strata`
(`Target.EffectiveKind`) — every image reference must start with lowercase `data:`, `http://`
or `https://` (`strataImageRefAllowed`; `HTTP://x` would land in Strata's path branch, so it is
refused). On the translate path `mediaURLsRefused` checks it, as for `sglang`. Because a Strata
application and template keep `responses_mode` and `messages_mode` at `passthrough`, the raw
body is checked as well, before it is relayed (`strataPassthroughMediaRefused`, called from
`relayPassthroughTarget`): a recursive walk over every object at any depth (so blocks inside
`tool_result` content and Responses function-call outputs are covered) refuses an Anthropic
`image` or `document` block whose `source` names a reference that fails the rule
(`source.url`, `source.path` or a string source; a `url`/`path` source without either key is
refused too). The `url` and `path` keys are checked whenever present, a `base64` source
included: Strata's `_image_source` reads only the data of a `base64` source today, but a stray
reference beside it is refused so a later Strata that reads it first cannot reach a host file.
It also refuses an `input_image` or `image_url` part whose `image_url` (a string or
`{"url": …}`) fails it. Malformed JSON is left to the relay's own handling. Either refusal is
**400 `chat.media_url_unsupported`**, logged at Warn and recorded as a usage row with no upstream
call. `/v1/messages/count_tokens` is counted locally and never relayed, so it needs no scan.
**http(s) stays allowed**: Strata fetches the URL from the model host, the same accepted
posture as SGLang and vLLM, because blocking it breaks ordinary vision use.

### 3.2 OpenAI Responses — Codex continuity

`compat.ParseOpenAIResponses` accepts both the simple string `input` and the
full Responses `input` array: `message`, `function_call`,
`function_call_output`, and `reasoning` items, tolerantly skipping item types it
does not model (built-in tool items, images inside message content, …) rather
than rejecting the request. Two behaviors are specific to Codex continuity:

- **Reasoning replay.** A replayed `reasoning` item (Codex echoing the model's
  prior chain-of-thought) is buffered and attached to the assistant output it
  precedes (`function_call` or `message`) as `Message.Reasoning`, which the
  OpenAI-compatible provider client threads to the upstream as
  `reasoning_content` — this is how a reasoning model (llama.cpp / harmony)
  keeps continuity across a multi-turn agent loop.
- **Parallel tool calls.** Consecutive `function_call` items are merged into
  one assistant message with a `ToolCalls` array (not one message per call), so
  the upstream chat history is always the strict
  `assistant(tool_calls…) → tool… → user` shape a Chat Completions upstream
  expects.
- **Foreign reasoning on the native passthrough.** The client replays its whole
  history on every request, so after a change of target in the middle of a session
  (local model to vendor, vendor to local model, vendor to vendor) the history
  holds `reasoning` items the new target did not produce and cannot read. The
  passthrough is otherwise verbatim, so `proxyNative` removes them in one central
  place, three steps, **dropping and never converting** them (a target cannot use
  another target's reasoning, and a text conversion would change the
  conversation). The mechanism is shared with the Anthropic Messages flavor and
  specified in §6 (*Provider-switch history sanitizing*); for this flavor:
  step 1 (stateless shape rules) drops, for an OpenAI vendor target
  (`vendor_openai_subscription`, `vendor_openai`), a `reasoning` item whose
  `encrypted_content` is empty, missing or not a string (a gateway-minted item
  carries `reasoning_text` and an empty blob) and strips a non-empty `content`
  array from the remaining ones (the backend allows length 0); for a local target
  it acts only on a body with a non-empty `encrypted_content` string (a vendor
  blob; the target's own items carry `""` or `null` and are never parsed), then
  drops a `reasoning` item with no non-empty `text` in `content` or `summary` and
  strips a non-empty `encrypted_content` from the rest. Step 2 retries once without every
  opaque blob after a 400 with error `code` `invalid_encrypted_content`.

Rendering the non-stream reply (`compat.OpenAIResponsesResponse`) emits, in
order: a `reasoning` output item (if the model reasoned), then a `message`
item (if there is text, or always when there are no tool calls), then one
`function_call` item per tool call.

### 3.3 Anthropic Messages — Claude Code thinking, stop_reason, cache

`compat.ParseAnthropicMessages` (`internal/compat/anthropic.go`) handles
Claude Code's full multi-turn shape: string-or-array `system`, `text` /
`image` / `tool_use` / `tool_result` / `thinking` content blocks, flat `tools`
(`input_schema`, not `parameters`), and `tool_choice`
(`auto`→`"auto"`, `any`→`"required"`, `none`→`"none"`,
`tool`→`{"type":"function","function":{"name":…}}`). A `tool_result` block
(which Anthropic nests inside a `user` message) is split out into its own
`tool`-role message emitted *before* the parent message, matching the
Chat-Completions-canonical `assistant(tool_calls) → tool(result) → user(text)`
ordering. An image block's `source` becomes a `data:<mime>;base64,…` URI (or is
passed through for a `url` source).

**Thinking.** A replayed `thinking` block's text becomes `Message.Reasoning`
(the same field Codex reasoning replay uses) — the Anthropic analog of the
Responses reasoning path. `thinking.signature` is read but never validated on
this path (the gateway never mints a real signature; only `api.anthropic.com`
does, and it is never reached here).

**Thinking on the native passthrough.** The translate path above never forwards a
signature. On the passthrough (`vendor_anthropic`, api-key or subscription) a
client replays `thinking` blocks signed by another target or minted by the
gateway (empty `signature`), which Anthropic refuses (``Invalid `signature` in
`thinking` block``). `proxyNative` drops an assistant `thinking` block with an
empty or missing `signature` before the first send (step 1), and after a 400 with
that message it records the `signature` of every `thinking` block and the `data`
of every `redacted_thinking` block of the history and retries once without them
(steps 2 and 3, §6). An assistant turn left without a content block is removed and
the two user turns that then meet are merged, so strict alternation holds. A
local target needs nothing: it accepts a signed `thinking` and a
`redacted_thinking` block.

**stop_reason.** `compat.AnthropicStopReason` maps the upstream OpenAI
`finish_reason`: any tool call present (or `finish_reason:"tool_calls"`) →
`tool_use`; `"length"` → `max_tokens`; everything else → `end_turn`.
Anthropic's `stop_sequence` reason is **never produced** on the translate path
— over a generic Chat Completions upstream a stop-sequence match is
indistinguishable from a natural stop (`finish_reason:"stop"`); recovering it
requires native passthrough.

**Cache usage.** `AnthropicUsage.CacheReadInputTokens` is populated from
`inference.Usage.CachedTokens`; `AnthropicInputTokens(usage)` subtracts that
subset from the OpenAI-canonical `InputTokens` so the two numbers never
double-count.

**Effort.** Claude Code's `output_config.effort` (and `thinking: {"type":"disabled"}`,
read as `off`) is always read into the neutral `ReasoningEffort`, with no token
switch. After resolution it is mapped onto the routed mapping's reasoning levels
and delivered to a llama.cpp, vLLM or llama-swap target as
`chat_template_kwargs` (to a Strata target as the top-level `reasoning_effort`
plus the kwargs, `off` as `enable_thinking=false`), and cleared for every other
translate target
([§9.2](#92-per-model-reasoning-levels)).

Rendering (`compat.AnthropicMessageResponse`) emits content blocks in
Anthropic's required order: `thinking` (if any) → `text` (if any, or always
when there are no tool calls) → one `tool_use` block per tool call, each with
`input` reconstructed as a JSON **object** from the internal string arguments.

### 3.4 OpenAI Images generations

`POST /v1/images/generations` (`handleOpenAIImages`,
`internal/gateway/images_handler.go`) relays to a natively OpenAI-shaped image
backend — `sd-server` from `leejet/stable-diffusion.cpp`, registered either as
an external application of type `stable_diffusion_cpp`
([Routing & Model Selection §1](routing-and-model-selection.md#1-data-model))
or launched by the agent under the runtime spec type of the same name
([Agent-Managed Model Runtime
§3.4](agent-runtime-manager.md#a-worked-sd-server-launch-under-stable_diffusion_cpp)).
Four things separate it from every other endpoint in §3.

**1. There is NO translate path, and two gates make that honest.** The
gateway proxies image requests; it does not synthesize them. So unlike
`/v1/responses` and `/v1/messages` — where `translate` is the safe fallback for
a backend that cannot speak the native shape (§6) — an application that does
not serve this shape must simply not be a candidate. The first gate is the
**application's**: the request's coarse flavor is `openai_images`, and only an
application that lists that flavor is a candidate (§6 has the two stages, and
the images relay's own post-resolve check for an agent-launched child). The
second is the **model's**: the request declares
`RequiredCapabilities = ["image"]`, and `Resolver.Resolve` refuses a model that
carries no `yes` verdict for it: 404 `routing.model_not_capable` ([Routing &
Model Selection §2.3](routing-and-model-selection.md#23-the-capability-gate)).
Neither refusal needs a gate of its own here — the handler consumes the shared
`inferencePreflight` like every other endpoint, and adds **no** second
`admitPrincipal` call site (there is exactly one in the package, deliberately).
Consequently
`endpointModeFor` has **no case** for this flavor — there is no `images_mode`
column to read — and `upstreamPath` answers the images path directly, before the
mode lookup and provider fallbacks that only chat, Responses and Messages need.
`upstreamPath(target, apiFlavor, endpoint)` is **endpoint-aware**: the images
flavor answers `/v1/images/generations` for every endpoint but
`endpointImagesEdit`, for which it answers `/v1/images/edits` (§3.5), and every
other flavor ignores the endpoint. The same endpoint reaches `recordUsage`
(`usageMeta.Endpoint`, whose zero value is the generations path), because the
usage row recomputes its `provider_path` from the flavor, not from the relay's
path, and would otherwise record the generations path for an edit.

**2. It validates its own shape and never calls
`inference.Request.Validate()`.** That validator requires `len(Messages) > 0`,
and an images request has no messages at all, so calling it would reject every
one of them. `validateImagesRequest` requires a non-empty `prompt`
(`images.prompt_required`) and a non-empty `model`
(`images.model_required`, resolved by the same tolerant `sniffRoutingModel`
probe the other native endpoints use — `sd-server` itself **ignores** the
`model` field, since one process serves one model, so the value is purely the
gateway's routing input). Every other field is the client's own business and
reaches the upstream unexamined, with two exceptions — and both are type-checked
rather than decoded straight into a Go string/bool, because a struct decode that
discards its type error (which this validator does, deliberately, being as
tolerant as `sniffRoutingModel` about everything it does not own) would leave a
non-string `response_format` such as `["url"]` at its zero value and walk past
the very check below.

**3. `response_format` accepts only `b64_json` or an absent value; anything
else is 400 `images.response_format_unsupported`.** The reason is what happens
*after* the relay, not OpenAI conformance: `sd-server` cannot host a URL for
output it generates in-process, and the billable-quantity counter is built
against the `b64_json` key (§13, and [Telemetry, Usage Analytics &
Observability §8.4.1](telemetry-usage-observability.md#841-the-usage-event)),
so a `url`-format request could only ever relay a shape this path does not
expect while billing every image in it as zero produced. Rejecting up front
turns that into a 400 the client can act on instead of a usage row that quietly
under-bills a response that streamed just fine.

**The compatibility cost is real and is stated here rather than discovered.**
`b64_json` is **not** OpenAI's default: the OpenAI Images API defaults
`response_format` to `url` for `dall-e-2`/`dall-e-3`, and `gpt-image-1` does
not accept the parameter at all. So a strict OpenAI client that explicitly
sends the documented OpenAI default now receives a 400 rather than an image.
That is the accepted trade — relaying a base64 body to a client that asked for
URLs is a silent wire-contract violation, and a 400 is the only answer that is
neither wrong nor silent — but a client-side `response_format` of `b64_json`
(or its omission) is a **precondition** for using this endpoint, not a
preference.

**`stream` is the second exception, refused by the same argument: `stream: true`
is 400 `images.stream_unsupported`.** The gateway has pinned this endpoint to
the buffered path — `Stream` is `false` in the request `proxyNative` builds, with
the deadline consequence spelled out below — so relaying the flag unexamined
sends the upstream a `"stream": true` the gateway then ignores and hands the
client a single `application/json` body where it asked for a stream. That is the
same silent wire-contract violation the `response_format` rule exists to
prevent, so it gets the same non-silent answer and its own code. `stream: false`
and an absent `stream` describe what the endpoint already does and are accepted,
which is what makes this a refusal of the *value* rather than of the field. The
case is reachable rather than theoretical: OpenAI's `gpt-image-1` accepts
`stream`/`partial_images`, so a real client has a reason to send it.

**4. A non-2xx upstream response is normalised, and the classification is the
gateway's own.** `sd-server` answers `{"error": "<plain string>"}`; OpenAI
clients expect `{"error": {message, type, code}}`.
`normalizeImagesUpstreamError` converts the first into the second with
`type: "upstream_error"` and `code: "images.upstream_error"` — **ours, not the
backend's**, because `sd-server` states neither and nothing downstream may read
them as an upstream statement. Three branches, and the fall-through matters: a
body that is *already* OpenAI-shaped passes through untouched (re-normalising
would overwrite an attested type/code with a gateway-authored one), a
plain-string body is converted, and a body matching **neither** shape is
relayed byte-unchanged rather than guessed at. The two fixed values are
deliberately independent of the upstream's HTTP status, since a plain string
carries no more information than itself. This normalisation is gated strictly
to this flavor: a non-2xx `/v1/responses` or `/v1/messages` passthrough body
still reaches the client byte-for-byte as before. The error body is read
bounded by `captureMaxBytes`, not by a wider cap.

**Two consequences of the relay's shape, both load-bearing.**

- **`Stream` is pinned `false` (and a client asking otherwise is refused up
  front, above), so this endpoint always takes `proxyNative`'s
  buffered-deadline branch — a *total* timeout, with no idle watchdog.** That
  total is `target.Timeout`, i.e. the serving application's `timeout_ms`.
  The `stable_diffusion_cpp` and `server_agent` types both default it to
  600000 ms (§7.1); on an application of any other type it is the stock
  30000, a value tuned for chat, and **an operator must raise it** before
  that application serves images: a diffusion request producing several
  images at high step counts can exceed a chat-shaped timeout while working
  perfectly, and because there are no frames,
  `OP_AI_GATEWAY_STREAM_IDLE_TIMEOUT` (§7) does not apply and cannot rescue
  it. The pinning is correct for a single-JSON
  backend — there is nothing to stream, and a buffered response gets no live
  TTFT or tokens/sec row either (§6) — but it means the whole generation is
  governed by one number, and that number is the application's.
- **Resolving an image request writes the token's last-used-model marker,
  and an image request is redirected only onto an image-capable model.**
  `relayImages` goes
  through the shared `resolveImagesTarget` (which `relayImageEdit` shares, §3.5)
  and so through `resolveTarget`, so an image model becomes the marker a
  **later chat request**'s unknown-model redirect tries first under
  `UnknownModelRedirect` ([Routing & Model Selection
  §2.1](routing-and-model-selection.md#21-per-token-model-resolution)). That
  redirect asks the `openai` offering, whose `Callable` holds a name only when
  its application declares `openai` and its effective flavors are neither
  images-only nor audio-only
  ([ADR-045](../09-architecture-decisions.md#adr-045--a-model-listing-advertises-what-dispatch-serves-one-flavor-rule-read-from-the-spec)):
  an application declaring only `openai_images` (the `stable_diffusion_cpp`
  default) keeps the image model out, and so does an agent-managed child whose
  spec is images-only (or audio-only), under a parent that declares `openai` for its text
  children. What it can still pick is an image model whose effective flavors
  also carry a text flavor; nothing on the chat path requires a capability, so
  the chat request is sent to that upstream. The images request's own redirect
  asks the `openai_images` offering together with the request's required
  capability, and takes a `LastUsedModel` or fallback only when that name
  carries `image` by the portal listing's own image fold
  (`ModelOffering.Capable`, [Routing & Model Selection
  §2.2](routing-and-model-selection.md#22-callable-existing--and-why-the-listing-is-neither)).
  A candidate without it is skipped, so a client that hardcodes `dall-e-3`
  against a token whose fallback generates images is served by the fallback,
  and one whose candidates are all text models gets 404
  `routing.no_model_route` for its own name — never a `model_not_capable`
  about a model it did not send. A requested name is redirected by the narrow
  default when every one of its mappings fails the `openai_images` flavor half
  — the text children of a mixed application, whose specs lack the flavor
  while the application declares it, or a group of only such names — because
  it is then not in `Existing(openai_images)`, like a name whose application
  lacks the flavor; without the redirect it answers 404
  `routing.no_model_route`, or `routing.model_not_capable` when it has no
  verdict.

**Session and affinity.** The endpoint has its own `sessionEndpoint` case and
that case is deliberately empty: an OpenAI images request carries no
`prompt_cache_key`, no `user` and no `metadata`, so there is no session signal
to extract. Image requests also take **no** affinity pin at all, by an explicit
write guard on every capability-carrying request. Their affinity key could not
collide with a chat client's anyway — the key hashes the coarse flavor, and
`openai_images` is its own — so for images the guard only keeps image traffic
pin-free; it exists for a future capability-carrying endpoint that shares a
coarse flavor with a text one ([Routing & Model Selection
§4](routing-and-model-selection.md#4-route-affinity)).

**Payload capture is clipped in practice on this endpoint.** A base64 image
inflates its raw bytes by roughly a third, so a single modest PNG already
occupies hundreds of KB and an `n > 1` response is a multiple of that —
routinely past `OP_AI_GATEWAY_CAPTURE_MAX_BYTES` (default 1 MiB), which stores
the body truncated with its `truncated` flag set ([Security, Authentication &
Authorization §14](security-auth-rbac.md#14-capture-redaction-of-sensitive-headers)).
The cap was **not** widened for this endpoint. The billable image count is
unaffected, because it is scanned off the full byte stream rather than read
back off the capped capture buffer — that independence is the whole reason the
counter exists, and it is documented with the usage event
([§8.4.1](telemetry-usage-observability.md#841-the-usage-event)).

**Per-model option discovery: what the portal composer may offer for an image
model.** The relay above forwards every native knob opaquely, so nothing on the
inference path knows which sampler names, output formats or sizes a given
`sd-server` accepts. The portal composer (§12) learns that from one read-only
endpoint, `GET /api/portal/model-image-options?name=<model>`
(`handlePortalModelImageOptions`, `internal/gateway/portal_model_endpoints.go`;
[API Surface](../reference/api-surface.md#models-servers-applications-mappings)),
which answers what the `sd-server`(s) behind a gateway model state, so the
composer can narrow its advanced dropdowns from the static sd-cpp superset to the
picked model's own options and show the server's defaults. It is a portal
endpoint beside `model-servers`, not part of the inference surface, and it
changes nothing about how a run is sent
([ADR-055](../09-architecture-decisions.md#adr-055--per-model-sd-server-image-options-are-read-live-on-pick-from-two-volatile-caches-and-never-stored)).

- **The source is the document the `image` verdict already reads.**
  `sd-server`'s `GET /sdcpp/v1/capabilities` states `samplers`, `schedulers`,
  `output_formats_by_mode.img_gen`, `limits.{min_width, max_width, min_height,
  max_height, max_batch_count}` and `defaults_by_mode.img_gen`, whose sampling
  defaults are nested under `sample_params` (`sample_method` is the sampler,
  `sample_steps` the step count, `scheduler`, `guidance.txt_cfg` the CFG scale)
  while `clip_skip`, `seed`, `negative_prompt`, `width`, `height` and
  `output_format` sit directly in it (names verified against
  stable-diffusion.cpp's `make_capabilities_json`).
- **Two in-memory caches, one per deployment shape, and nothing durable.**
  An **external** `stable_diffusion_cpp` application is read by the gateway's
  health loop: `probeSdcppCapabilities` (`cmd/gateway/app_health.go`) reads the
  document a second time per tick (skipped when the verdict probe already found
  the server unreachable), through `provider.ProbeSdcppImageOptions` (the
  verdict probe's own transport, credential and 1 MiB bound), and writes the
  decoded options to `AppImageOptionsRegistry` keyed by application id. A failed
  read keeps the last good entry; deleting the application evicts it.
  An **agent-launched** `server_agent` child sits behind the agent's router,
  which the health loop cannot reach, so the agent reads the same document
  itself and carries the decoded options on its telemetry sample as
  `runtimes[].image_options`, cached per (pid, type, model) generation like the
  verdict beside it and behind the same `capability_source_sdcpp` gate; the
  gateway mirrors it into `RuntimeStatusDTO.ImageOptions` in the volatile
  runtime-status registry (keyed by server and spec id, tagged `json:"-"` — it
  is an in-process hand-off and never rides the runtime-status SSE frame). This
  is the established "health loop writes, portal reads" split
  (`AppHealthRegistry`): the portal GET **never probes upstream**, so an
  unreachable server cannot slow or fail it.
- **The options decode is lenient and SEPARATE from the verdict decode.**
  `parseSdcppImageOptions` (`internal/provider/sdcpp_image_options.go`, with a
  verbatim twin in `server-agent/internal/collector/`, pinned by one case table
  duplicated in both modules' tests) reads what it can and leaves everything it
  cannot at zero, which uniformly means *unknown*; only a body that is not JSON
  at all is an error. The strict, fail-closed `parseSdcppCapabilities` that
  answers the routing `image` verdict is untouched, so a malformed options
  document yields partial or empty options and can **never** suppress or alter
  the verdict the images gate depends on.
- **Visibility is decided in the portal layer, before any cache is read.**
  `portal.Service.ModelImageOptionViews` applies the same suppression
  (`model_settings` visibility `hidden`/`locked` for a non-admin, fail-closed on
  a read error) and resource-group filtering as `model-servers`, then keeps only
  the sd-server mappings: an external `stable_diffusion_cpp` application, or a
  `server_agent` mapping whose spec's effective type is `stable_diffusion_cpp`.
  A model the token cannot route to has no views, touches no cache and answers
  `{"data":{}}`, exactly like an unknown model — it neither leaks nor 404s.
- **Aggregation answers "what every backing server can do"**
  (`aggregateImageOptions`, `internal/gateway/model_image_options_aggregate.go`),
  because a request may land on any server behind the model, including one
  external and one agent-launched sd-server in a single set. `samplers`,
  `schedulers` and `output_formats` are the **intersection** of the lists the
  servers state, in the first stated list's order. Size limits are the
  **tightest envelope** per axis (largest stated minimum, smallest stated
  maximum), and `max_batch_count` the smallest positive value; a non-positive
  limit is unknown and never becomes a bound, and an axis whose resulting
  minimum exceeds its maximum is dropped whole, so any emitted bound pair
  satisfies `min <= max` with no negatives. A default is emitted only when
  every server that states it agrees; `clip_skip` and `seed` carry the
  servers' own `-1` ("model default" / "random") faithfully.
- **Fail-open: an absent or empty field is UNKNOWN, never "none supported".**
  Every field of the response is `omitempty`, and a server that has not been
  read, whose probe failed, or whose document states nothing for a field
  contributes nothing to it. Where the aggregate ends up without a value for a
  field, the **client falls back to the static sd-cpp superset** for that field
  (§12). That includes the case a reader would otherwise take for a statement:
  two backing servers whose sampler sets are **disjoint** intersect to the empty
  set, which is omitted and read as unknown, not as "this model supports no
  sampler". The consequence is deliberate: an option the composer offers may be
  one a given build ignores (the gateway forwards every pick opaquely, as
  above), whereas a fail-closed reading would leave an unread model with an
  empty dropdown and no way to set a knob that works.
- **Freshness and the restart warm-up gap are accepted, not hidden.** The caches
  are volatile, so a gateway restart starts them cold. An agent-launched child's
  options reappear on the next telemetry sample (about a second); an external
  application's reappear on its next health tick, which can be up to the
  application's longest probe interval away. Until then the composer shows the
  static superset, which is the fail-open answer above. The endpoint is
  best-effort throughout: it answers `200` whatever the caches hold, and the
  only failure it reports is its own visibility read (`500`
  `model.image_options_failed`).

### 3.5 OpenAI Images edits

`POST /v1/images/edits` (`handleOpenAIImagesEdit`,
`internal/gateway/images_edit_handler.go`) edits an image on the same upstream,
under the same auth, flavor gate and metering as §3.4, and is the gateway's
**first multipart request path**
([ADR-057](../09-architecture-decisions.md#adr-057--image-edit-a-derived-image_edit-capability-a-multipart-passthrough-and-the-attached-image-as-the-edit-affordance)
records why each piece is shaped as it is). Both the public bearer endpoint and
the portal chat (server-side, over the loopback pair, §12) use this one handler.
What differs from §3.4:

**1. The body is `multipart/form-data`, and only a few fields are the gateway's
business.** `model` and `prompt` are required (400 `images.model_required` /
`images.prompt_required`) and at least one **non-empty** part must arrive under
`image` **or** `image[]`, the two spellings OpenAI's clients use (400
`images.image_required`). `response_format` must be `b64_json` or absent (400
`images.response_format_unsupported`) and `stream` may only be false or absent
(400 `images.stream_unsupported`), for the reasons §3.4 gives. `mask` is the one
part with a meaning of its own (below). Everything else — `n`, `size`,
`output_format`, `output_compression`, any other field — reaches the upstream
unexamined. The edit route of `sd-server` produces **png and jpeg** only (a
generation also produces webp); `size`, when absent, is derived from the source
image. **`strength` is not a form field**: `sd-server`'s edit route reads no such
field, and takes the value from the `<sd_cpp_extra_args>{"strength":…}</sd_cpp_extra_args>`
block at the end of `prompt` (the same block §12 describes for the native knobs),
otherwise using its own default of 0.75 — a weak edit for models that edit with
reference images, which want a higher value.

**2. The form is read once, bounded, before anything is admitted.**
`readImageEditBody` reads the whole body into memory, capped by
`OP_AI_GATEWAY_MAX_IMAGE_EDIT_BODY_BYTES` (default 32 MiB, §10; `413
request.body_too_large`, from a declared `Content-Length` without reading a byte
or from `http.MaxBytesReader` when none was declared). `parseImageEditForm` then
walks it **once** with `mime/multipart` and the request's own boundary — never
`ParseMultipartForm`, which spills to temp files and consumes the body this
handler still has to relay — reading `model`, `prompt`, `response_format` and
`stream` (each a single value of at most 1 MiB; a **repeated** one is 400
`request.invalid`, because two `model` fields would be two answers to "which
model" and the agent's router reads it again), counting the image parts, and
reading **every** part to its end (`mime/multipart` swallows the read error of a
part it merely steps over, so a truncated tail would otherwise fail later, after
admission). A body that is not multipart, has no boundary or is malformed is 400
`request.invalid`. All of this, and the mask conversion below, runs **before**
`inferencePreflight`, so a refused request spends no admission.

**3. The model gate is a derived capability, and the target is checked twice
more.** The handler sets `RequiredCapabilities = ["image_edit"]` from its own
identity, never from the body. `image_edit` is **derived** — a mapping with an
`image: yes` verdict is edit-capable unless an operator set `image_edit: no` — and
the one function that says so is read by the gate, by the unknown-model redirect
and by the portal listing alike ([Routing & Model Selection
§2.3](routing-and-model-selection.md#23-the-capability-gate)), so an unknown
edit model is redirected to an edit-capable fallback like an unknown image model
is, and an opted-out one answers 404 `routing.model_not_capable` while the same
model still generates. The candidate must also declare the `openai_images`
flavor, and `resolveImagesTarget` — the resolve and the post-resolve served-flavor
conjunct (§6), **extracted** from `relayImages` so the two relays share one copy —
refuses an agent-launched child whose spec lists only text with 404
`routing.no_model_route`. Then, for a `server_agent` target only, the relay
checks that its agent has **declared `multipart_proxy`**
(`AgentFeatures.Has(serverID, "multipart_proxy")`,
[Agent-Managed Model Runtime
§7](agent-runtime-manager.md#7-feature-negotiation)): an agent that predates it
would answer the multipart body `404 runtime.model_not_managed`, the same answer
it gives an unmanaged model, so trying the route could not tell the two apart. A
target that fails the check is refused **before anything is relayed** with
**404 `images.edit_unavailable`**, recorded as one error row with
`billing_unit: image` and no upstream. The check is fail-closed by construction
— the registry is in memory, so it is also false for an agent that **has not
reported since the gateway restarted**, and for one that was just upgraded until
its first telemetry sample under the new version — and its message names both
causes (an agent older than 0.9.0, or one that has not reported yet), so the
operator is not told to update an agent that is already current. 404, not 409 or a 5xx, because the OpenAI SDKs
retry 408/409/429 and every 5xx and a refusal only a different agent build can
change must not be retried. It gates the **edit** only (generations are JSON,
which every router serves), does not apply to an external target (no agent in
front of it), and, like the conjunct, is **not retried against another
application** that could have served the model.

**4. The relay carries the form's own Content-Type, and rebuilds the body only
when something in it must change.** `provider.NativeProxyClient.ProxyNative`
takes the request's `Content-Type` as a parameter (§8) and `nativeRelay` gains an
optional `upstreamBody`, so the relay can send the **client's bytes verbatim**
(boundary included) or a body built for the upstream. It is **rebuilt once**
(`rebuildImageEditBody`: every part copied with its headers, bytes and position,
a fresh boundary) when one of these holds: the **`model` field must carry the mapping's
own model name** (`Target.ProviderModel`) and the form's differs — for **every**
target, since the JSON generations relay rewrites it for every provider too, an
agent's router keys the child on that name, and a model-routing upstream would
otherwise route on the gateway's name; the comparison is against the *form's*
value, because a token override or a redirect can land on a mapping whose two
names are equal — the form carries a **mask**, which is always a rebuild — or the
target is `sglang_omni` (below). A no-mask edit whose model needs no rewrite is
relayed verbatim to every other target. `nativeRelay.raw`
stays the client's bytes either way, which is what capture records. The usage row
records `/v1/images/edits` as its `provider_path`. A body bound for
an agent-launched target is checked against **the agent's own 32 MiB** *after*
the rebuild (§10); one over it is refused `413 request.body_too_large` and
recorded rather than sent.

*An uploaded source only, for `sglang_omni` ([ADR-103](../09-architecture-decisions.md#adr-103--sglang-and-sglang-omni-runtime-spec-types-duration-fallbacks-for-non-audiocpp-audio-and-inline-only-media-for-sglang-omni)).* sglang-omni v0.2.0 takes the source from
`image`, `image[]`, `url` or `url[]` and resolves a source that is no uploaded file as a model-host path or a URL it
fetches. For a target of effective type `sglang_omni` the form is checked after routing (`sglangOmniEditSourceRefusal`)
and refused **400 `images.source_unsupported`**, logged at Warn and recorded as a usage row, when a part does not carry
exactly one `Content-Disposition` that parses and is `form-data` (Starlette keeps a part's last one, Go reads the first, and
a duplicated parameter fails the parse), when it carries a `url` or `url[]` part, or when an `image` or `image[]` part has
no filename (Starlette makes a part an uploaded file only by its filename). The message names the field, never a value.
Every form it accepts is rebuilt, each part with headers the gateway wrote (`sglangOmniEditPartHeader`: a `form-data`
Content-Disposition with the name and filename it read, plus the part's Content-Type). python-multipart splits a
disposition's parameters with a copy of CPython's `email.message._parseparam`, which counts quotes as
`count('"') - count('\\"')`, so a quoted value ending in a backslash misparses and can smuggle a parameter (a part Go saw as
an unknown file field becomes the text field `url` upstream). The rebuild is therefore only trusted inside a charset: every
relayed part's name must match `^[A-Za-z0-9_.\[\]-]+$` and its filename, when present, must hold no `\`, `"`, `;`, CR, LF
or other control character, else the same 400 (the message names the Content-Disposition header, never the value). Inside it
the quoting the gateway writes reads back identically, so the upstream reads what the gateway checked.

**5. The mask: alpha in, luminance out.** An OpenAI edit marks the region to
regenerate by **transparency** (an RGBA PNG whose transparent pixels are the
edit); `sd-server` reads the `mask` field as **luminance** — white regenerates,
black keeps — and drops the alpha channel, so a mask forwarded as sent would edit
the opposite region. The gateway converts it (`convertImageEditMask`,
`internal/gateway/images_edit_mask.go`):

| Mask pixel | Sent to `sd-server` | Meaning |
|---|---|---|
| fully transparent | white (255) | regenerate |
| fully opaque, whatever its colour | black (0) | keep |
| partly transparent | grey, `255 − alpha` | a soft edge stays soft |

The result is an 8-bit grayscale PNG file part named `mask.png` (the field needs a
filename to be read as a file, and a client's own name may not be ASCII).
Everything is checked from the image headers **before** a pixel is decoded, and
each refusal is a 400 of its own: **`images.mask_invalid`** — the mask's size is
not the **first** source image's (the first `image[]` part when there is one,
else the first `image`, as `sd-server` picks; further `image[]` parts are
references and may be any size), the mask is past **16 megapixels** (4096 × 4096,
`sd-server`'s own edge limit; a PNG is a few bytes of header for any pixel count,
so the body cap does not bound a decode's memory), or it has **no transparent
pixel** (it selects nothing to edit — an opaque mask, or an sd-style luminance
mask sent to this endpoint, would otherwise be a silent "edit nothing" that still
costs a full diffusion run); and **`images.edit_unsupported_format`** — a mask that
is not a readable PNG (a JPEG has no alpha) or has cut-off pixel data, or, **when a
mask is sent**, a source that is not a readable PNG or JPEG (all `sd-server`'s edit
route reads, and all the size check can read; with no mask nothing is decoded and
the source's type is the upstream's business). Two `mask` parts are 400
`request.invalid`, and an empty mask part is no mask.

**6. The response, the usage row and the capture are the generations
endpoint's, with three differences.** The upstream answers the same
`{created, output_format, data:[{b64_json}]}` document, so the non-2xx
normalisation (`images.upstream_error`), the `b64_json` counter and the buffered,
`target.Timeout`-bounded relay of §3.4 apply unchanged, and the request takes **no
affinity pin** and has **no session signal** (its own empty `sessionEndpoint`
case). The differences: billing counts **output** images only — the source and
the mask are **unmetered**, so a two-input edit bills like a zero-input generation
([Telemetry §8.4.1](telemetry-usage-observability.md#841-the-usage-event));
the usage row's path is the edits path; and a multipart **request** is not stored
as bytes by capture — the envelope holds a JSON summary of the form with the
text fields and each file part `redacted`
([Security §14](security-auth-rbac.md#14-capture-redaction-of-sensitive-headers)).

### 3.6 OpenAI audio speech

`POST /v1/audio/speech` (`handleOpenAISpeech`, `internal/gateway/speech_handler.go`)
relays to a natively OpenAI-shaped speech backend: audio.cpp's `audiocpp_server`,
registered as an application of type `audio_cpp` (a static, operator-run server; the
agent-launched counterpart, the runtime spec kind of the same name, is described in
[Agent-Managed Model Runtime
§3.4](agent-runtime-manager.md#34-runtime-server-kind-and-per-kind-probe-path-derivation),
and its automatic verdict is deferred). It is the images endpoint's twin and keeps
all of §3.4's structure: **no translate path**, two gates (the application's coarse
`openai_audio` flavor, §6, and the model's `speech` capability,
`RequiredCapabilities = ["speech"]`, [Routing & Model Selection
§2.3](routing-and-model-selection.md#23-the-capability-gate)), a handler that
validates its own shape and never calls `inference.Request.Validate()`, `upstreamPath`
answering `/v1/audio/speech` directly (`endpointModeFor` has no case for the flavor),
an empty `sessionEndpoint` case (a speech request carries no session signal), and
**no affinity pin**. What follows is what speech decides differently
([ADR-061](../09-architecture-decisions.md#adr-061--speech-is-the-second-endpoint-on-the-capability-gate-a-distinct-speech-capability-a-coarse-openai_audio-flavor-the-audio_cpp-kind-and-a-binary-relay-that-serves-wav-only)).

**1. The request.** The handler checks the method, authenticates a bearer token **or**
the internal loopback pair (never the session cookie, the same third user of that leg
as the two image endpoints, [Security
§1](security-auth-rbac.md#1-overview-authentication-surfaces-at-a-glance)), lifts the
connection deadlines, reads the body with `readRawJSONUnlimited`, and then validates it
**before** the run-as block and the preflight that makes the one admission call.
`validateSpeechRequest` requires a non-empty `model` (`speech.model_required`, resolved
by the same tolerant `sniffRoutingModel` probe as every native endpoint) and a
non-empty string `input` (`speech.input_required`), and answers those as a gateway 400
rather than relaying them, because audio.cpp answers a missing `input` or an unknown
model with **HTTP 500**, which the gateway would otherwise hand on as a server
failure. Every other field (`voice`, `instructions`, `speed`, `language`, ...) is the client's own
business and reaches the upstream unexamined, with the exceptions below. (`voice` is
additionally **read**, never changed, as a routing preference: item 8. `language` is a top-level
audio.cpp field that sets the transcript language per model and that audio.cpp silently drops for a
model that takes none, so the gateway neither reads nor gates on it: item 11.)
`response_format`, `stream` and `stream_format` are type-checked rather than decoded
straight into Go types, for the reason `validateImagesRequest` gives: a struct decode
that discards its type error would leave a non-string `response_format` such as
`["mp3"]` at its zero value and walk it past the very check below. A JSON `null` is an
absent value throughout.

**2. For a request that does not stream, `response_format` accepts `wav`, `pcm` or an absent
value; everything else is 400 `speech.response_format_unsupported`** (a streamed request
asks `pcm` or nothing, item 3; `pcm` on a one-shot request is item 2a).

| `response_format` sent | The gateway | Why |
|---|---|---|
| absent, `null`, `""` or `"wav"` | relays | audio.cpp answers a real `audio/wav` body with `Content-Length` and the metering headers |
| `pcm` (without a stream) | relays **the WAV's `data` chunk**, headerless, as `application/octet-stream` (item 2a) | the WAV audio.cpp answers is signed 16-bit little-endian mono PCM in a 44-byte header, so stripping the header yields the raw samples with no re-encoding |
| `mp3`, `opus`, `flac`, `aac` | 400 | audio.cpp has **no encoder** (re-verified live, 2026-10-22: it answers **raw WAV, still labelled `audio/wav`**, for every one of them), so a client that asked for `mp3` would be handed WAV without being told; compressed output needs a transcoder, issue #264 |
| `json`, `b64_json` | 400 | not OpenAI speech formats, and audio.cpp's JSON answer (base64 WAV) carries **none** of the metering headers, so a relayed one would be billed as zero seconds on every success |
| a non-string value | 400 | the same refusal, with the received value in the message |

**The compatibility cost is real and is stated here rather than discovered.** An
absent `response_format` means `wav` on this endpoint, **not** OpenAI's default of
`mp3`: the body is honestly labelled `audio/wav`, so a client that decodes by
`Content-Type` plays it, but a client that hard-codes an `mp3` decoder, or that sends
`mp3` explicitly, does not work against this gateway. The 400 is the only answer that
is neither wrong nor silent. Lifting the restriction for `json` and `b64_json` later
means decoding the clip's RIFF header for its duration, because the upstream's header
is absent on those responses.

**2a. A one-shot `pcm` request is a WAV-header strip, not a transcode**
([ADR-069](../09-architecture-decisions.md#adr-069--non-stream-speech-pcm-is-a-wav-header-strip-not-a-transcode-the-gateway-relays-the-data-chunk-of-a-16-bit-mono-wav-as-headerless-pcm-refuses-any-other-clip-after-synthesis-and-leaves-mp3opusflacaac-to-264), issue #253 part 1). A live re-verification on 2026-10-22 found audio.cpp v0.9.1 still
answering a plain 44100 Hz mono 16-bit WAV for `mp3`, `opus`, `flac`, `aac` and `pcm` alike,
metering headers included, so the backend has no encoder and metering was never the blocker.
What the gateway can serve without one is the raw PCM inside that WAV. For a request that
does not stream and names `pcm` (`sniffSpeechResponseFormat`), `relaySpeech` forces the
**upstream** `response_format` to `wav` (`speechPCMUpstreamBody`, every other field as
written) and marks the relay `speechPCMStrip`; `proxyNative`'s 2xx path reads the WAV header
with `wavStripToData` (the chunk walker of `wavduration.go`, stopped at the first `data`
byte) **before** the client's headers are written, and relays exactly the `data` chunk's
declared size through the ordinary copier as `Content-Type: application/octet-stream` with
`Content-Length` set to the data size (the upstream's full-WAV length is not forwarded). There
is no decode, resample or codec, so ADR-063/ADR-064's "never converts or re-encodes" holds. The
clip is served only when it **conforms**: `isMono16PCM` (integer PCM, one channel, 16 bits), a
usable upstream `Content-Length`, and header bytes plus the declared data size within it.
Otherwise the answer is **502 `speech.pcm_unavailable`**, an OpenAI-shaped error written in the
copier's place (the gate lets no non-conforming or over-declared clip start), recorded as an error row billed
`(audio_second, 0)`; it is a post-synthesis code because the format is known only once audio.cpp
has answered, so `validateSpeechRequest` never returns it. The answer is **headerless by
contract**: the sample rate is the model's native one (44100 Hz for the probed model, not the
24 kHz OpenAI documents for its own `pcm`) and the client learns it out of band, as for
`stream_format=audio`. The strip is keyed on the client's own stream intent: a `stream: true`
request answered buffered by item 3 stays a one-shot `audio/wav`, whatever `response_format` it
named. Metering and capture are unchanged (item 6): `audio_second` from the upstream's
duration header, and the octet-stream body redacted by the binary-speech backstop.

**3. Streaming is served for a `mode=streaming` model: the stream is headerless PCM, and the
gateway meters it by counting the bytes it relays**
([ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives), issues #253 and #263; it lifts ADR-061 (e)'s refusal). `stream: true`
is admitted, and whether it is *relayed as a stream* is decided up front from the resolved
route's **`speech_streaming`** verdict (`mappingStreamsSpeech`, a keyed `MappingCapabilities`
read in the handler, `transcription_streaming`'s twin, [ADR-065](../09-architecture-decisions.md#adr-065--streaming-transcription-the-gateway-relays-the-sse-for-a-streaming-model-gated-by-a-transcription_streaming-verdict-with-a-retry-buffered-on-500-safety-net-bills-the-streamed-call-from-the-wav-header-and-the-portal-chat-run-streams-the-transcript)
(b)). The verdict is `yes` for a `mode=streaming` `tts` or `clon` model, `no` for `offline`
and absent when unprobed; the gateway's health loop writes it for a static `audio_cpp`
application and the ServerAgent (0.11.1) for an agent-launched child ([Routing & Model
Selection §2.3](routing-and-model-selection.md#23-the-capability-gate)). A **`yes`** relays
audio.cpp's own stream; a **`no`, an absent verdict or a failed read** answers the buffered
one-shot WAV instead: the body is sent without `stream`, `stream_format` and `response_format`
(`speechBufferedBody`), one upstream call, so a client that asked for a stream and `pcm` from a
route that does not stream is handed `audio/wav`, never an error. audio.cpp streams only as
PCM, so the request surface of a streamed request is:

| Field | On a request with `stream: true` |
|---|---|
| `stream` | a JSON boolean; a non-boolean value is 400 `speech.stream_unsupported` |
| `response_format` | `pcm` or absent; **`wav` is 400 `speech.stream_unsupported`** (audio.cpp 500s a wav stream, so the gateway refuses it up front), any other value 400 `speech.response_format_unsupported` |
| `stream_format` | `sse` (audio.cpp's default) or `audio`, relayed as written with nothing translated (to an `sglang_omni` target, whose own default is `audio`, an unstated one is sent as `sse`, below); any other value, and a `stream_format` on a request that does not stream, is 400 `speech.stream_unsupported`; `null` is absent |

The streamed answer is `text/event-stream` — `speech.audio.delta` frames (base64 PCM in
`audio`, signed 16-bit little-endian mono, **headerless: no sample rate and no duration on the
wire**) → `speech.audio.done` (only `timing.ttft_ms`) → `[DONE]` — or, for
`stream_format=audio`, raw `application/octet-stream` PCM. Either is relayed chunked and byte
for byte through the native copier (§7); an `sglang_omni` target's request is told `pcm` and its
event stream is ended with a gateway-written `[DONE]` (item 6). If the gateway streamed on a **stale** `yes` and
audio.cpp answers `500 "speech streaming requires a model configured with mode=streaming"`,
the request is **re-sent once buffered** (nothing of the failed stream was written, and the
refused attempt records nothing), ADR-065 (b)'s safety net with the speech endpoint's own
sentence; any other upstream error is relayed as item 5 says.

**4. The relay is binary, sized and unbuffered.** `proxyNative` relays the upstream
`Content-Type` verbatim and streams the body through the shared copier, 32 KiB at a
time with a flush per chunk, so a clip is never held whole. Two things are specific to
speech. The upstream's declared **`Content-Length` is forwarded** (speech only: images,
chat, Responses and Messages keep relaying chunked; a one-shot `pcm` answer carries the
data chunk's length instead, item 2a), so a player can show a duration
and a download its progress, while the per-chunk flush keeps the bytes streaming; an
upstream that declared no length stays chunked. The length is read off the upstream's
header, which is sound because Go's client drops that header for a chunked or
auto-decompressed response, so a surviving value is exactly the length the copier
writes. And the **usage scanner is nil** (`newUsageScanner` answers nil for
`apiFlavorSpeech`, as for images): a binary body has no chat usage in it, and scanning
it would split the audio on newlines and retain it per in-flight request to find that
out. A **one-shot** request never sets `Stream`, so it takes `proxyNative`'s buffered-deadline
branch: the application's `timeout_ms` is the one **total** deadline, with no idle
watchdog (§7), and a long synthesis can occupy the whole of it. The `audio_cpp`
application type defaults it to 600000 ms; an application of any other type that serves
speech has the stock 30000 and needs it raised by hand (§7.1). A **streamed** answer differs
in three ways (item 3): the request sets `Stream`, so the idle watchdog governs once audio
flows, with a first-byte grace (§7); **no `Content-Length` is set** (a chunked stream has none;
a stream request answered with a plain `audio/wav` keeps the forwarded length); and the copier
tees nothing for capture (the capture of a streamed response is the redacted summary of
item 6, built from the byte count the copier keeps).

**5. A non-2xx upstream response is normalised, and the classification is the
gateway's own where the upstream gave none.** `relaySpeechUpstreamError` (behind
`needsSpeechErrorRelay`, exactly as narrow as the images gate: the speech flavor and a
non-2xx status, so a 2xx WAV still streams and no other flavor's error handling
changes) reads the error body, bounded by `captureMaxBytes`, and
`normalizeSpeechUpstreamError` treats it in this order. A body that is **already an
OpenAI error object** (an `error.message` is what identifies one) passes through byte
for byte, because audio.cpp answers `{"error":{"message":...,"type":"server_error"}}`
and re-normalising it would overwrite the upstream's attested type. A
**plain-string** `{"error":"..."}` is wrapped into an OpenAI object whose message is
that string, with `type: "upstream_error"` and `code: "speech.upstream_error"`, the
gateway's own, because the upstream stated neither. A body matching **neither** shape
(audio, HTML from an intermediary, an empty body) is relayed unchanged under its own
`Content-Type`. The upstream's **HTTP status is relayed as it came**; correcting
audio.cpp's 500 for a client error is done up front by the validation in step 1, never
here. A refused or failed request is one `error`-status usage row billed as
`audio_second` with quantity `0`, since no clip was produced.

**6. A speech request bills in seconds (a streamed call, before its byte rate is known, in
bytes) and its capture holds metadata.** The usage row of a one-shot call carries
`billing_unit = audio_second` and a quantity read from the upstream's
`X-AudioCPP-Audio-Duration-Ms` header ([Telemetry
§8.4.1](telemetry-usage-observability.md#841-the-usage-event)); a one-shot `pcm` answer is
billed the same way, since the strip leaves the upstream WAV's headers untouched
(item 2a). The upstream's
`X-AudioCPP-*` metering headers are **not** forwarded to the client. A **streamed** call has no
such header, so the relay **counts the PCM it relays** (`speechStreamScan`: the decoded
`speech.audio.delta` payloads, or the raw body bytes) and, **on a clean completion only**
(`speech.audio.done` then `[DONE]`, or a raw body the upstream closed cleanly), bills
`audio_second` = bytes ÷ the mapping's cached **output byte rate** (item 10) — the same number
audio.cpp's own header would have stated — or, while no rate is cached, `audio_bytes` = the byte
count. Every other outcome (an error status, a copy error, an idle timeout, a client that went
away, a stream that ended without its terminal events or with a count that could not be made
whole, a stream with no audio) is `(audio_second, 0)`: the quantity is never a partial count.
`audio_bytes` is unpriceable in Tier 3 until a coefficient declares that unit. A payload capture
stores the request JSON as usual, since it carries the `input` text the opt-in exists
for, and stores a **metadata summary instead of the audio bytes** (content type, size,
the metering headers), gated on the response's own `Content-Type`; a streamed response is
`text/event-stream`, `application/octet-stream` or `audio/pcm` and is still that redacted summary, because
the capture's endpoint is stamped speech
([Security §14](security-auth-rbac.md#14-capture-redaction-of-sensitive-headers)).

*Targets that are not audio.cpp ([ADR-103](../09-architecture-decisions.md#adr-103--sglang-and-sglang-omni-runtime-spec-types-duration-fallbacks-for-non-audiocpp-audio-and-inline-only-media-for-sglang-omni)).* An `sglang_omni` target (sglang-omni v0.2.0) sends no
`X-AudioCPP-Audio-Duration-Ms` header, so a one-shot call falls back to measuring the audio it relayed, and **only when
audio.cpp's signal is absent**: no header, or an empty one. A header that is present but unusable (zero, negative, not a
number) is audio.cpp's own broken statement and stays the Error log and quantity `0` of ADR-041, and a present
header always wins, so audio.cpp's billing and logging are unchanged. The duration is the audio data bytes the relay
actually forwarded, divided by the byte rate of the WAV's `fmt ` chunk (`speechWavTally`). The header's `data` size field
is not trusted, because a streaming WAV writer leaves `0` or `0xFFFFFFFF` there: a declared size is used only when it is
smaller than what followed (trailing metadata chunks are not audio). A `pcm` answer, which the gateway derives from the
upstream WAV, is tallied the same way, from the bytes of the stripped stream and the byte rate of the header it
stripped. A body that is no WAV, or one with no audio bytes, keeps the logged zero.

A **streamed** call to a target of effective kind `sglang_omni` (reachable only when the route's `speech_streaming` verdict is
a manual yes) is adapted in three places, because sglang-omni's stream differs from audio.cpp's:

- **The request states `pcm` and `sse`.** sglang-omni refuses `stream=true` with a 400 unless `response_format` is `pcm`, and
  its own default is `wav`; its `stream_format` defaults to raw `audio`, where the gateway documents `sse` as a stream's default
  shape. So `relaySpeech` writes `"response_format":"pcm"` onto the upstream body of a stream whose body has no key named
  exactly `response_format` holding the string `pcm`, and `"stream_format":"sse"` onto one whose body has no key named exactly
  `stream_format` holding `sse` or `audio`: the key absent, `null` or `""`, or spelled in another case
  (`sglangOmniSpeechStreamBody`; Go's decoder folds the case of a key, sglang-omni's request model does not, so pcm under
  `Response_Format` is no pcm to it and the exact key is added beside the client's). Both are one rewrite; every other field is
  relayed as written, an exact `audio` or `sse` stays as the client sent it, and a body that already states both exactly is
  relayed byte for byte. The buffered retry (`speechBufferedBody`) is built from the client's body and still drops both fields.
- **The gateway ends the event stream.** sglang-omni ends a successful `sse` stream after `speech.audio.done` with no `[DONE]`
  (a failure sends an `error` event in place of the done event). When the upstream closes the body cleanly after
  `speech.audio.done`, with no error frame, no `[DONE]` of its own anywhere and nothing lost, the copier writes
  `data: [DONE]` itself (`speechStreamScan.endFrame`), through the path the upstream's chunks take, so it is flushed and fed
  to the scan. It is prefixed only by the newlines the relayed bytes lack of a blank line (two after an unterminated line,
  one after a single newline, none after a whole frame, a CRLF counting as one), so it is always an event of its own and an
  sglang-omni stream ends in exactly the frame audio.cpp's does. The stream is then billed by the rule above, unchanged, and
  the portal voice-chat TTS leg (`chat_runs_audio_stream.go`), whose reader needs the `[DONE]`, reads it unchanged. An error
  frame is judged by the audio benchmark's rule (`isSSEErrorEvent`, shared with `sseStreamError`): an event of type `error`, or
  an event with no type whose `error` member is stated and not `null`, which is the agent router's `{"error":{...}}` frame when
  the child fails after the stream was committed and can follow even the done event. A failed write of the sentinel is the
  copy's error: an error row (`provider.client_disconnected`, or `provider.stream_copy_error` on
  a live request context) that bills zero. An audio.cpp stream, the raw shape and every other kind are relayed byte for byte,
  with no sentinel.
- **The format headers give a byte rate.** sglang-omni states the PCM format of both shapes in the response headers
  `X-Sample-Rate`, `X-Channels` and `X-Bit-Depth`. The streamed bill is `audio_second` over the mapping's cached output byte
  rate, else over the header rate (sample rate × channels × bit depth / 8), else `audio_bytes`. Each header must be stated
  exactly once as a plain decimal positive integer, the bit depth a whole number of bytes, and the product a usable rate by
  `routing.ParseOutputByteRate`'s rule (positive, within a uint32); anything else gives no rate, never a guessed one. A format
  header that is present but unusable, stated twice, or missing beside the other two is logged at Warn, naming it, when the
  header rate would have been used (no cached rate); three usable headers whose product is no usable rate are logged the same
  way, naming all three. An answer with none of the three states no format and logs nothing. The capture's summary keeps the
  three headers among the metering headers (`speechMeteringHeaders`), so a bill over the header rate can be audited.

sglang-omni's raw stream counts as the raw shape: a client that asks for `stream_format` `audio` gets it, labelled `audio/pcm`
rather than `application/octet-stream`, so `newSpeechStreamScan` takes either as raw PCM, billed from the bytes on a body
closed cleanly.

*Inline voice references for `sglang_omni` ([ADR-103](../09-architecture-decisions.md#adr-103--sglang-and-sglang-omni-runtime-spec-types-duration-fallbacks-for-non-audiocpp-audio-and-inline-only-media-for-sglang-omni)).* sglang-omni reads a bare `ref_audio` path from the model
host and fetches a URL, and authenticates nothing, so the gateway relays only inline voice references to a target whose
effective runtime spec type is `sglang_omni`: `ref_audio` and every `references[]` `audio_path`, `ref_audio` and `audio`
must be `data:` URLs (the scheme is case-insensitive). Keys are matched case-insensitively, because the JSON decoder
in Go and the Python upstream disagree on duplicate and differently cased keys, and a `references` value that cannot be
read as objects is refused, as is a body that does not decode as one JSON object (named `body`; `validateSpeechRequest`
refuses such a body first, and the guard does not rely on it). The refusal is **400 `speech.reference_audio_unsupported`**, decided after the route is
resolved, answered before any upstream call, logged at Warn (the field name, never the value) and recorded as one
`error` usage row of quantity `0`. Every other target is relayed unchanged.

**7. Resolving a speech request writes the token's last-used-model marker, and the
redirect only takes a speech-capable model.** Like the image relays, `relaySpeech`
resolves through `resolveTarget`, so a speech model becomes the marker a later request's
unknown-model redirect tries first. A later **chat** request is not redirected onto it:
the `openai` offering's `Callable` holds a name only when its effective flavors are
neither images-only nor audio-only
([ADR-045](../09-architecture-decisions.md#adr-045--a-model-listing-advertises-what-dispatch-serves-one-flavor-rule-read-from-the-spec)),
so neither an application that declares only `openai_audio` nor an agent child whose
spec is audio-only, under a parent that declares `openai`, is one. A speech request's own redirect
asks the `openai_audio` offering together with the required capability and takes a
`LastUsedModel` or fallback only when that name carries `speech` by the portal's own
speech fold (`ModelOffering.Capable`, [Routing & Model Selection
§2.2](routing-and-model-selection.md#22-callable-existing--and-why-the-listing-is-neither)),
so a candidate without the verdict is skipped rather than turned into a
`model_not_capable` about a model the client never named.

**8. `GET /v1/audio/voices` is served from a cache, not proxied, and a requested `voice`
is a fail-open routing preference.** The voices listing is an audio.cpp and llama-swap
convention, not an OpenAI endpoint, and audio.cpp lists voices only for the model it has
**loaded** (and ignores a `?model=` query), so the gateway does not proxy it. It reads
what the health loop cached while the model was loaded: the persistent per-mapping
`model_mapping_cache` table ([ADR-067](../09-architecture-decisions.md#adr-067--a-persistent-per-mapping-cache-first-used-for-tts-voices-fetched-while-the-model-is-loaded-change-detected-and-read-by-a-picker-and-a-fail-open-routing-filter),
[Data Model](../reference/data-model.md#the-per-mapping-cache-table)), filled by a gateway
lister for a static `audio_cpp` server and through the agent router's voices route for an
agent-launched child ([Agent-Managed Model
Runtime §4.1](agent-runtime-manager.md#41-control-routes)), for every loaded speech model: a
**voice-clone model with configured presets is fetched too** ([ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred), issue #301), because
audio.cpp's listing names a model's `voice_presets` whatever its task; a clone model without presets
caches an empty list.

- **`GET /v1/audio/voices?model=<gateway model name>`** (alias
  `/openai/v1/audio/voices`; `handleAudioVoices`) takes the speech endpoints' auth: a bearer
  token with `gateway:use` or `llm:invoke`, **or** the internal loopback pair, never the
  session cookie. It is a **read of the cache only**: no model is loaded and no upstream is
  contacted, so a model that is not loaded is answered from what was recorded while it was.
  The response is `{"model": "<name as asked>", "voices": ["..."]}`, the deduped, sorted
  union over everything the name resolves to (a group name is expanded to its members).
  `?model=` picks the cache rows to read; audio.cpp's own parameter is moot. Visibility is
  **routing-consistent**: the token's model override, then a service token's allowlist,
  then exactly the mappings a speech dispatch for this token could reach
  (`Resolver.ReachableCandidates`: the group and locked rule, resource-group provisioning),
  then only mappings that are **offerable now** (`routing.CapabilityRowsOfferableTTS`:
  `(speech, yes)` and either not `(speech_clone, yes)` or a non-empty cached list, read at request
  time, so a cached list that outlived a flip to a clone model without presets offers nothing; a
  clone model **with** presets lists its preset names, where this answered `[]` for every clone model
  before [ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred)). **No-leak:** every "nothing to show" case (an unknown name,
  one the token cannot route to or is not allowed, a non-speech model or a clone model without
  presets, nothing cached) is the same `200` with `"voices": []`; a missing or blank `model` is `400`
  `model.name_required`; a store failure is `500` `model.voices_failed`, never an empty
  answer. Voices are not part of `/v1/models`.
- **`GET /api/portal/model-voices?name=<gateway model name>`** is the browser's route to the
  same cache (`handlePortalModelVoices`, session cookie, `gateway:use`; the public endpoint
  refuses the cookie). It answers `{"voices": [...]}` and applies the **portal's**
  visibility rule rather than the routing-consistent one. **The gate, precisely:**
  hidden/locked suppression applies to the **requested name only** (a non-admin asking for a
  hidden or locked model gets the empty answer, an admin bypasses it), and **the members of
  a group are filtered by provisioning only**, so a locked member's voices are still listed
  through its group (a hidden or locked model is a full member of a group). Both routes
  share one union core, `cachedVoicesForMappings`, and differ only in who may see which
  mapping.
- **A requested `voice` steers routing, and fails open** ([Routing & Model Selection
  §2.5](routing-and-model-selection.md#25-the-voice-filter-speech-only-fail-open)). The
  handler sniffs the body's `voice` (`sniffSpeechVoice`: a non-blank JSON string, exactly as
  sent, else none) into `inference.Request.RequiredVoice`. It **excludes only the candidates
  known (from their cached voices row) to lack the voice**; candidates that list it and
  candidates of unknown/uncached voice status stay eligible (**unknown is not absent**, fail
  open), so an existing client that sends a free-text voice, and a healthy same-model server
  not yet voice-cached, are both unaffected, and the upstream stays the authority (audio.cpp
  answers an unknown voice with **HTTP 500**, relayed like any other speech error). When no
  candidate is known-absent — and also when **every** candidate is known-absent (nothing is
  known to offer the voice, fail open) — the request routes exactly as it did before voices
  were routable. Only a MIX narrows: if the voice excluded at least one known-absent candidate
  while an eligible one remained and no eligible host is usable, the answer is `503`
  `routing.voice_unavailable` (§13) instead of the generic no-healthy-host.

The portal chat's speech composer reads the cache through the portal route (§12), so its
`voice` field is a combobox over that list and still takes free text.

**9. The portal chat is a caller of this endpoint.** A chat thread of kind `speech`
reaches `POST /v1/audio/speech` through the run executor, over the internal loopback pair
with the run-as header, which is the leg this endpoint admits instead of a session
cookie. The endpoint, its validation, its relay and its billing are the public endpoint's
own; the chat takes the whole WAV (a buffered run) or the assembled stream (item 3), stores it
as a chat blob (several ordered blobs for a long answer, [ADR-070](../09-architecture-decisions.md#adr-070--long-speech-is-stored-as-multiple-ordered-wav-blobs-under-a-total-audio-cap-positional-order-with-no-migration-one-atomic-commit-an-honest-audio-too-large-error-that-still-bills-the-delivered-call-named-commit-failure-codes-and-a-gapless-client-side-stitch)) and plays it back
([§12](#12-in-portal-chat-playground),
[ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs),
[ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives)).

**10. The output byte rate is learned by the speech benchmark, never assumed.** A stream states
no sample rate, so the constant that turns its bytes into seconds (the PCM **format** rate,
`sampleRate × channels × bytesPerSample`, 88200 B/s for a 44.1 kHz mono 16-bit model — not a
throughput) is observed once per mapping. The speech benchmark (`POST …/benchmark?mode=speech`,
[HTTP API Surface](../reference/api-surface.md#1-inference--compatibility-endpoints))
synthesizes one short non-stream clip **directly** through the provider's native relay on a
plain text-to-speech mapping (not through the gateway's own loopback: the run holds the
server's reservation, which excludes the server from routing, a scheduled or health-loop run
has no principal, and the relay forwards none of audio.cpp's `X-AudioCPP-*` headers), reads the
byte rate from the WAV `fmt` chunk and caches it in the generic per-mapping cache
(`output_byte_rate`, a plain decimal; [Data
Model](../reference/data-model.md#the-per-mapping-cache-table)). A **configured clone model that lists preset
voices** is benchmarked too, with its first cached preset named in the request's `voice`
([ADR-076](../09-architecture-decisions.md#adr-076--a-configured-preset-clone-streams-in-the-portal-the-speech-benchmark-names-a-cached-preset-voice-both-exclusion-layers-relax-for-a-clone-model-with-presets-only-and-the-output-byte-rate-is-assumed-voice-independent)); the rate is the model's output format, not the voice's, so the one rate cached per mapping
is **assumed the same for every preset**. Only a **mono, 16-bit integer
PCM** WAV is cached, because a byte rate alone cannot say what format it belongs to and a
stream is played and stored as exactly that, so `sampleRate = byteRate ÷ 2` wherever a rate
exists; a non-conforming model stays on `audio_bytes` and plays buffered. The design assumes
the **streamed rate equals the buffered WAV's** (verified for the probed model, and required
for any client to play headerless PCM). The rate is a property of the **model**, so a companion
row (`output_byte_rate_model`) records the loaded-model identity it was measured under, and the
health loop retires the rate and re-runs the benchmark when the identity changes. The health
loop starts the benchmark for a loaded mapping that is plain tts, or a clone model with cached presets
(`CapabilityRowsOfferableTTS`; the loop reads the voices cache for a streaming clone alone), whose
`speech_streaming` verdict is `yes` and that has no usable rate (an agent-launched child only while it is running, so a cold
child is never started); a run that was started leaves the mapping alone for five minutes. A
**reference-only** clone model, which lists no preset, is skipped (its synthesis needs a server-side reference WAV and its
text, which a `{model, input}` request cannot carry) and bills `audio_bytes`; a preset clone is rate-cached and bills
seconds like a plain model. A voices cache that cannot be read is neither "has presets" nor "has none": the loop does
nothing that tick, and a mapping-scope run answers `500 benchmark.request_failed`. The run also records a `kind=speech` history row with `ttft_ms`, `wall_ms` and
`rtf` (migration 95): `ttft_ms` is the time to the first byte of a **non-stream** answer, so it
is roughly synthesis plus any model cold start, not a streamed time to first audio.

**11. A `language` is the client's own field; the gateway only learns whether a model takes
one** ([ADR-074](../09-architecture-decisions.md#adr-074--portal-speech-language-a-per-thread-composer-control-injected-as-a-top-level-language-gated-by-a-cached-include_params-fact-with-a-fail-closed-agent-v1models-passthrough), issue #282). audio.cpp accepts `language` as a
**top-level** field of `POST /v1/audio/speech`, uses it as the transcript language (the authority for
the text frontend), applies it **per model** and **silently drops** it for a model that does not take
it, so a client may send it unconditionally and the relay passes it byte for byte like every other
field (it is not in the portal's reserved set either, so an Advanced-passthrough `language` still
works). Why it matters: a model whose default is a fixed code speaks the wrong language for other
text (German through `confucius4_tts`, default `zh`, comes out with a Chinese frontend), while a
model whose default is `auto` (`qwen3_tts`) detects it. What the gateway adds is the **fact**, not a
filter: whether the model behind a mapping declares a `language` request param and the default it
states, read from `GET /v1/models?include_params=true`, cached as the `speech_language` row of
`model_mapping_cache` while the model is observed loaded (a configured clone model included), for a static `audio_cpp` server and, through
the agent router's `/upstream/{model}/v1/models` passthrough (agent 0.13.0, `runtime_model_params`),
for an agent-launched child ([Routing & Model Selection
§2.6](routing-and-model-selection.md#26-the-speech-language-fact-a-composer-gate-not-a-routing-filter)).
The portal's composer reads it through `GET /api/portal/model-speech-language` (§12). The audio.cpp
`params` array states only the **default**, never the accepted values, so the gateway validates no
language: the control is free text and an unsupported value is dropped by audio.cpp.

**12. The portal has one session-cookie door onto this relay, and it commits nothing**
([ADR-080](../09-architecture-decisions.md#adr-080--voice-chat-phase-3-several-ordered-spoken-sections-each-its-own-speech-leg-relayed-in-document-order-with-playback-and-microphone-controls-and-a-combined-system-prompt), issue #324). `POST /api/portal/voice-chat-synth`
(`handlePortalVoiceChatSynth`, `voice_chat_synth_endpoint.go`) speaks one spoken section of a Voice Chat answer again, for the replay
of a section whose stored audio is gone. It is not a second speech implementation: after its own auth (`requireWebScope(gateway:use)`,
CSRF on a cookie, as the Voice Chat ticket's, [Security §1](security-auth-rbac.md#1-overview-authentication-surfaces-at-a-glance)), the
lifted deadlines and a body read under 256 KiB, it builds the item-1 body `{model, input, voice?, language?}` itself (a blank `voice` or
`language` is not sent, so the upstream keeps its own default), applies `validateSpeechRequest` to it (so a blank model is
`speech.model_required` and blank text `speech.input_required`, the model first, before any gate), gates the model as the Voice Chat
ticket gates its speech leg (`resolveVoiceTTS`: the `speech` capability, a `speech_streaming = yes` verdict, an offerable model;
refusal `400 portal.voice_chat_tts_unavailable`, no cause in the body), and then runs the **same** `inferencePreflight` and
`relaySpeech` as `handleOpenAISpeech`, so admission, the relay's `Content-Type`, an upstream failure's status and code (items 4 and 5)
and the one `audio_second` usage row (item 6) are this endpoint's own. The request is a one-shot one (no `stream`, no `response_format`),
so the answer is the upstream's WAV. What it does **not** do is the point: the body names no chat, so there is no run, no assistant turn
and no `chat_blobs` row, the clip goes to the caller alone, and replaying a section twice is two syntheses (nothing is cached or stored).
The portal sends the thread's current Voice Chat speech model and voice, because a stored turn records neither
([Runtime View §6.1.6](../06-runtime-view.md#616-voice-chat-browser-websocket-per-chunk-live-asr-speculative-llm-deferred-commit-streamed-tts)).

### 3.7 OpenAI audio transcriptions

`POST /v1/audio/transcriptions` (`handleOpenAITranscription`,
`internal/gateway/transcription_handler.go`) relays a multipart audio upload to a
natively OpenAI-shaped speech-to-text backend: the same audio.cpp `audiocpp_server`,
registered as the same `audio_cpp` application type, and under the same `openai_audio`
flavor, as §3.6. It is **speech's twin on the gate and the image edit's twin on the
request**, and it keeps all of §3.4's structure: **no translate path**, two gates (the
application's coarse `openai_audio` flavor, §6, and the model's `transcription`
capability, `RequiredCapabilities = ["transcription"]`, [Routing & Model Selection
§2.3](routing-and-model-selection.md#23-the-capability-gate)), a handler that
validates its own shape and never calls `inference.Request.Validate()`, `upstreamPath`
answering `/v1/audio/transcriptions` directly, an empty `sessionEndpoint` case (OpenAI's
transcription request has no session field, and its body is multipart), and **no
affinity pin**. A second, one-shot route, `/v1/audio/transcriptions/details`, relays audio.cpp's diarized document through
the same handler (item 12). What follows is what transcription decides differently
([ADR-062](../09-architecture-decisions.md#adr-062--transcription-is-multipart-in-and-json-out-on-the-shared-openai_audio-flavor-a-distinct-transcription-capability-billing-read-from-the-response-body-and-every-divergence-from-speech-keyed-on-the-endpoint)).

**1. The flavor is speech's, so every difference is keyed on the endpoint.** Both
endpoints carry the `openai_audio` flavor string, which therefore cannot say which of
them a request is. The upstream path (answered **before** speech's flavor branch), the
source of the billing quantity, the upstream-error relay and the capture predicate are
keyed on the transcription endpoint (`endpoint == endpointTranscription`, and `isTranscriptionEndpoint`, which also
admits the one-shot `/details` route of item 12, for the response-side checks), and the speech-side guards
(`setSpeechBillingQuantity`, `needsSpeechErrorRelay`, `isBinarySpeechResponse`) each
skip a transcription **and nothing else**, so a speech call site built without an
endpoint is still speech. The flavor-keyed behavior that remains, the `audio_second`
unit and the nil usage scanner, is right for both. A transcription never reaches the
speech-shaped streaming copier or its speech-only `Content-Length` forwarding.

**2. The request is `multipart/form-data`, read once and bounded.** The handler checks
the method, authenticates a bearer token **or** the internal loopback pair (never the
session cookie, a fourth user of that leg, [Security
§1](security-auth-rbac.md#1-overview-authentication-surfaces-at-a-glance)), lifts the
connection deadlines, and reads the whole body with `readTranscriptionBody`, capped by
`OP_AI_GATEWAY_MAX_AUDIO_TRANSCRIPTION_BODY_BYTES` (default 32 MiB, §10; `413
request.body_too_large`, from a declared `Content-Length` without a read or from
`http.MaxBytesReader` when none was declared). `parseTranscriptionForm` then walks it
**once** with `mime/multipart` and the request's own boundary, never `ParseMultipartForm`
(which spills to temp files and consumes a body the relay still needs), reading `model`,
`language`, `prompt`, `response_format`, `stream` and `stream_format` (each a single
value of at most 1 MiB; a **repeated** one is 400 `transcription.invalid`), counting the
`file` parts, and reading **every** part to its end, so a truncated tail fails here and
not after admission. A body that is not multipart, has no boundary or is malformed is
400 `transcription.invalid`; **a JSON body is refused the same way**, although audio.cpp
would take one, because OpenAI's contract is multipart. The **model is read exactly as
the agent router reads it** (`peekMultipartModel`): a single-use part whose form-data
name is `model`, with the whole body walked, because the gateway allowlists the name it
read and the router then starts a process on the name it read, and a parity test holds
this parser to the image edit's. All of it runs **before** the run-as block and the
preflight that makes the one admission call, so a refused request spends no admission
and is not recorded.

**3. Exactly one non-empty `file`, and only `file`.** `validateTranscriptionRequest`
requires a non-empty `model` (`transcription.model_required`) and **exactly one
non-empty part named `file`**: none is `transcription.file_required`, and more than one
is `transcription.invalid`, since a form with two audio files is two answers to "which
audio". audio.cpp reads the upload from `file` alone, so the image edit's `image[]`
spelling has no twin here and a `file[]`-only form has no file. An **empty** `file` part
is not a file (it does not count, and one beside the real upload is accepted), but it is
stripped before the relay (item 6). Every other field (`temperature`,
`timestamp_granularities[]`, and `language` and `prompt`, which are read but not
checked) reaches the upstream unexamined. **The audio itself is not examined either**, and
audio.cpp's transcription endpoint reads **WAV only** (a live probe: a `webm`, `ogg`,
`m4a` or `mp3` upload is answered 400, "only WAV audio uploads are currently supported for
transcription; MP3 support is planned"): an API client has to send WAV, and a refusal of
anything else is the upstream's own, relayed with its status and normalised by item 8. The
portal chat is such a client and never sends anything else, because its composer converts
every clip to WAV in the browser (§12).

**4. `response_format` accepts only `json` or an absent value; everything else is 400
`transcription.response_format_unsupported`.**

| `response_format` sent | The gateway | Why |
|---|---|---|
| absent, empty or `json` | relays | the one shape audio.cpp produces, `{"text", "timing"}` |
| `verbose_json` | 400 | audio.cpp ignores the field and answers the same plain document, with none of the `segments` or `language` the format promises |
| `text`, `srt`, `vtt` | 400 | audio.cpp ignores the field and answers JSON, so the client would be handed JSON where it asked for text, and a non-JSON answer would carry no duration to bill from |
| any other value | 400 | no transcription format at all |

The match is exact after trimming whitespace, and case-sensitive as OpenAI's is. **The
compatibility cost is stated rather than discovered.** OpenAI's default is `json`, so a
client that sends nothing is served, but one that needs timestamps, a language, plain
text or subtitles is refused, and the 400 is the only answer that is neither wrong nor
silent. Lifting it later means a real `verbose_json` shape, or honoring `text`, `srt` and
`vtt`, which is a translation this project does not do.

**5. Streaming is relayed for a `mode=streaming` model, and refused only for a non-boolean
`stream` or any `stream_format`.** When the mapped model's `transcription_streaming`
verdict is `yes` and the client asked `stream=true`, the gateway sends `stream=true`
upstream and relays audio.cpp's event stream **unbuffered** (item 11); otherwise — a `no`,
absent or unreadable verdict — it drops `stream` and serves the buffered one-shot of items
6–9, so a client that asks `stream=true` against an offline or unprobed model gets a valid
buffered answer, never an error. A **non-boolean** `stream` and **any** `stream_format` are
still 400 `transcription.stream_unsupported` (a typo is a client error, not a silent
fallback; audio.cpp emits its own SSE shape and the gateway translates no `stream_format`).
`stream: false` and an absent or empty `stream` describe the buffered path and are accepted.
This lifted ADR-062's blanket refusal
([ADR-065](../09-architecture-decisions.md#adr-065--streaming-transcription-the-gateway-relays-the-sse-for-a-streaming-model-gated-by-a-transcription_streaming-verdict-with-a-retry-buffered-on-500-safety-net-bills-the-streamed-call-from-the-wav-header-and-the-portal-chat-run-streams-the-transcript),
issue #262) for the plain route alone: the one-shot `/details` route of item 12 never streams.

**6. The upload is relayed verbatim only when nothing in it must change.** The relay
sends the **client's bytes and its own `Content-Type`**, boundary included, unless the
form needs one of two changes, in which case it is **rebuilt once**
(`rebuildTranscriptionBody`: every other part copied with its headers, bytes and
position, a fresh boundary). The first is the **`model` value**: when the mapping's own
name for the model (`Target.ProviderModel`) differs from the form's, for **every** target,
because an agent's router keys the child on that name and an external upstream is handed
it as the JSON relay hands it; the comparison is against the form's value, since a token
override or a redirect can land on a mapping whose two names are equal. The second is
**an empty `file` part**, which is **dropped**: validation ignores it, but audio.cpp
reads the upload from `file` and, handed two parts of that name, could take the empty
one. So a form with any empty `file` part is rebuilt even when its model needs no
rewrite, and this relay is **not purely verbatim**. `nativeRelay.raw` stays the client's
bytes, which is what capture records, and the usage row's `provider_path` is
`/v1/audio/transcriptions`. For a `server_agent` target only, the relay checks that its
agent has **declared `multipart_proxy`**, the image edit's check on the same feature
([Agent-Managed Model Runtime
§7](agent-runtime-manager.md#7-feature-negotiation)): without it the agent's router would
answer the multipart body 404 `runtime.model_not_managed`, the answer it gives an
unmanaged model. A target that fails it is refused **before anything is relayed** with
**404 `transcription.unavailable`**, recorded as one error row billed as `audio_second`
and with no upstream; the check is fail-closed (also false for an agent that has not
reported since the gateway restarted), its message names both causes, it does not apply
to an external target, and, like the served-flavor conjunct (`resolveTranscriptionTarget`,
speech's `resolveSpeechTarget` twin), it is **not retried against another application**.
The body finally handed to an agent-launched target is checked against **the agent's own
32 MiB** *after* the rebuild (§10), and one over it is `413 request.body_too_large`,
recorded, not sent. **No agent change was needed**: the router reads the model from the
form whatever the path and relays the response untouched, so the agent version did not
move.

**7. On the buffered path, the response is buffered, metered from its body and written verbatim.** audio.cpp
answers `application/json`: `{"text": "...", "timing": {"wall_ms": ..., "audio_duration_ms":
..., "rtf": ...}}`. The `timing` block comes **after** the text, so the billable duration
is unknown until the body has been read to its end, and the gateway must not have sent a
byte by then, or an unreadable or oversized body could not become an error. This is the
one success in `proxyNative` that cannot stream. `relayTranscriptionResponse` reads
the whole body up to the transcription body cap, through a `LimitReader` of `limit + 1`
so that exceeding the cap is **detected, not clipped**, then writes it **verbatim**: the
upstream's status and `Content-Type`, an exact `Content-Length`, and the `timing`
extension **kept** (the gateway proxies a natively shaped backend and does not
translate; OpenAI clients ignore unknown fields). A response **over the cap**, or one
that **breaks off mid-read**, is **HTTP 502 `transcription.upstream_error`** (an OpenAI
error object of `type: upstream_error`, the gateway's own, since there is no upstream
status worth relaying): **nothing of the body is written**, and the row is an error
row with quantity `0`. The bound is the body cap and **not** `captureMaxBytes`, which
is for error bodies and would hand the client a truncated success. 32 MiB is orders of
magnitude above a real transcript (a 32 MiB upload transcribes to a few MB of text at
most), and the memory held per in-flight request is bounded by it. On this buffered path
`Stream` is not set, so there is no idle watchdog and no usage scanner: the application's
`timeout_ms` is the one **total** deadline (§7), `audio_cpp` defaults it to 600000 ms,
an application of any other type that serves transcription has the stock 30000 and
needs it raised by hand (§7.1), and the first call after a model load pays a warm-up of
several seconds inside it.

**8. A non-2xx upstream response is normalised, as speech's is.**
`relayTranscriptionUpstreamError` (behind `needsTranscriptionErrorRelay`: the
transcription endpoint and a non-2xx status) reads the error body, bounded by
`captureMaxBytes`, and `normalizeTranscriptionUpstreamError` treats it in speech's
order. A body that is **already an OpenAI error object** (an `error.message` identifies
one) passes through byte for byte, because audio.cpp answers `{"error":{"message":...,
"type":"server_error"}}` and re-normalising it would overwrite the upstream's attested
type. A **plain-string** `{"error":"..."}` is wrapped into an OpenAI object whose message
is that string, with `type: "upstream_error"` and `code: "transcription.upstream_error"`,
the gateway's own. Anything else (HTML from an intermediary, an empty body) is relayed
unchanged under its own `Content-Type`. The upstream's **HTTP status is relayed as it
came**. audio.cpp answers **500 for a client error** (a missing file, an unknown model),
which is why items 2, 3 and 4 validate up front instead of handing a client's own mistake
back as a server failure. A refused or failed request is one `error`-status usage row
billed as `audio_second` with quantity `0`.

**9. On the buffered path a transcription bills in seconds read from the response body, and its capture holds
the form and the transcript.** The usage row carries `billing_unit = audio_second` and a
quantity of `timing.audio_duration_ms / 1000`, **from the body and not from a header**
as speech's is, because audio.cpp sends no `X-AudioCPP-*` header on this endpoint (a
**streamed** call, which has no response `audio_duration_ms` at all, bills from the uploaded
WAV header instead, or from the `usage` its done event states — item 11)
([Telemetry §8.4.1](telemetry-usage-observability.md#841-the-usage-event)). A payload
capture stores the multipart **request** as a JSON summary, the text fields kept and the
`file` part redacted, and stores the **response** transcript as an ordinary text body:
the transcript is the user's spoken content, **output-sensitive**, captured like any
response under the opt-in and clipped, like any, at the capture cap
([Security §14](security-auth-rbac.md#14-capture-redaction-of-sensitive-headers)).

*Targets that are not audio.cpp ([ADR-103](../09-architecture-decisions.md#adr-103--sglang-and-sglang-omni-runtime-spec-types-duration-fallbacks-for-non-audiocpp-audio-and-inline-only-media-for-sglang-omni)).* sglang-omni returns no `timing` block. When the response body states no duration
at all, that is, has no `timing` object or none with an `audio_duration_ms` key (any value under the key, a `null` or a
`0` included, is a statement), the quantity falls back to the duration of the **uploaded** WAV file part, measured with
`wavDurationFromReader`, the measurement a streamed transcription is billed by (item 11). When that measures nothing — an
upload that is no WAV (an mp3, say), or a WAV whose header cannot be believed (the `0xFFFFFFFF` data size a streaming writer
leaves) — the quantity is sglang-omni's own statement, `usage` `{"type":"duration","seconds":N}`
(`transcriptionUsageSeconds`), read only when the type is exactly `duration` and `N` a positive finite number; sglang-omni
measures the audio it decoded and rounds up to whole seconds. audio.cpp's statement always wins, and a present but unusable
value stays the Error log and quantity `0`. Anything else (no measurable WAV and no such statement) also stays the logged
zero: a duration is never guessed (ADR-041). A **streamed** transcription has the same second measure: sglang-omni ends its
stream with a `transcript.text.done` event carrying that `usage`, then `[DONE]`, and the relay bills it when the uploaded WAV
measures nothing (item 11).

**10. Resolving a transcription writes the token's last-used-model marker, and the
redirect takes a transcription candidate.** `relayTranscription` resolves through
`resolveTarget`, so a transcription model becomes the marker a later request's
unknown-model redirect tries first, and a later **chat** request is not redirected onto
it (an audio-only model is not in the `openai` offering's `Callable`, the rule §3.6
gives). The redirect for a **transcription** request asks the `openai_audio`
offering together with the required capability, and `transcription` has its **own portal
fold** (`hasCapabilityFold` now admits it; `transcriptionFlagsByName`, `speechFlagsByName`'s
twin): `ModelOffering.Capable` carries every transcription-capable name, so a token with
the redirect on and a transcription-capable `LastUsedModel` or fallback is redirected to
it exactly as a speech request is, and the gate still refuses a model without the verdict.
The fold also backs the `transcription` listing flag (`ModelDTO.Transcription`), which the
portal chat reads to switch its composer; only the shared Models-view "Available via"
column stays ungated, on purpose ([Routing & Model Selection
§2.2](routing-and-model-selection.md#22-callable-existing--and-why-the-listing-is-neither),
[Risks §11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances),
[ADR-064](../09-architecture-decisions.md#adr-064--transcription-in-the-portal-chat-is-the-fourth-run-kind-the-model-is-the-affordance-the-audio-input-lives-in-chat_blobs-and-is-relayed-multipart-over-loopback-and-the-reply-is-the-ordinary-text-turn)).

**11. Streaming transcription relays the SSE unbuffered, decided up front by a
`transcription_streaming` verdict and billed from the WAV header
([ADR-065](../09-architecture-decisions.md#adr-065--streaming-transcription-the-gateway-relays-the-sse-for-a-streaming-model-gated-by-a-transcription_streaming-verdict-with-a-retry-buffered-on-500-safety-net-bills-the-streamed-call-from-the-wav-header-and-the-portal-chat-run-streams-the-transcript),
issue #262).** audio.cpp streams transcription on the same endpoint for a model **loaded
with `mode=streaming`** (an offline model answers `500 "requires a model configured with
mode=streaming"`): the wire shape is OpenAI-style SSE, `transcript.text.delta` (incremental)
→ `transcript.text.done` (the full `text` plus `timing.ttft_ms`, **no `audio_duration_ms`**)
→ `[DONE]`. The gateway captures that model's `mode` as the per-mapping capability verdict
`transcription_streaming` (`yes` = streaming, `no` = offline, absent = unknown; written only
for an ASR model, [Routing & Model Selection
§1](routing-and-model-selection.md#1-data-model)) and reads it keyed on the resolved route
(`MappingCapabilities(ctx, target.RouteID)`): a **`yes`** with the client's `stream=true`
streams the SSE through byte for byte (the one transcription success that is **not**
read-decide-write of item 7); a **`no`, absent or unreadable** verdict drops `stream` and
serves the buffered one-shot. **Retry-buffered-on-500 safety-net:** when the gateway
streamed on a `yes` that had gone stale (the model swapped or unloaded in audio.cpp's UI)
and the upstream answers the mode-mismatch 500, it **re-sends the same buffered request once
with `stream` dropped** — the upload is already held whole (item 2), nothing of the failed
stream reached the client — so a stale verdict degrades to a correct buffered answer and
self-heals at the next probe. **Billing** cannot read a response `audio_duration_ms` that is
not there, so a streamed call bills `audio_second` from the **uploaded WAV header** (the
`data` chunk bytes over the byte-rate), set only on a clean `transcript.text.done` + `[DONE]`
completion. When the upload measures nothing (no WAV, or a WAV whose header cannot be believed)
the quantity is the `usage` `{"type":"duration","seconds":N}` of the **last** `transcript.text.done`,
sglang-omni's statement, held to the one-shot rule of item 9 (`transcriptionUsage`: `type`
exactly `duration`, `N` positive finite; a done event after `[DONE]` is not read, a delta's
`usage` never). That is keyed on the stream, not the target type, and audio.cpp's done event
states no usage, so its billing is unchanged. Anything else is a **loud zero** (a cut stream that
otherwise ended `success`, or an upload that measures nothing beside a done event whose usage is
absent or unusable, the log saying which), with a forged-header guard that bounds under-billing
from both directions — the uploaded bytes may not exceed the header's declared `data` size by
more than about 16 KiB (audio hidden behind a small or zero `data` chunk is a loud zero), and
the `fmt` chunk must be self-consistent (`byteRate == sampleRate * blockAlign`) so an inflated
byte-rate cannot shrink the duration ([Telemetry
§8.4.1](telemetry-usage-observability.md#841-the-usage-event)); the non-streaming path still
bills from the response body (item 9). **Capture** stamps the transcription endpoint on the
streamed path too, so the assembled transcript is stored as text, not caught by the
binary-speech backstop ([Security
§14](security-auth-rbac.md#14-capture-redaction-of-sensitive-headers)). The streamed relay
is given a **first-byte deadline grace** so a cold `mode=streaming` model's time-to-first-token
is not cut by a short idle watchdog (its budget is the larger of the application `timeout_ms`
and the idle timeout; when the idle timeout is disabled the relay is left unbounded and the
portal run's own deadline bounds that path, [Risks
§11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)). For an
agent-launched child the `transcription_streaming` verdict is **reported by the ServerAgent**
(0.9.2), riding the existing `capability_source_audiocpp` wire with no new feature flag
(§6, [Agent-Managed Model Runtime §7](agent-runtime-manager.md#7-feature-negotiation)).

**12. A diarized transcription is a one-shot second route, `POST /v1/audio/transcriptions/details`, relayed verbatim
and never streamed ([ADR-082](../09-architecture-decisions.md#adr-082--diarized-transcription-a-one-shot-v1audiotranscriptionsdetails-relay-a-result-driven-speaker-view-with-no-capability-verdict-and-a-speaker_transcript-content-part),
issue #295).** For a diarizing ASR model audio.cpp serves a second route whose answer is the plain document plus **who
spoke when**: `{"text", "segments", "speaker_turns": [{"start_sample", "end_sample", "speaker_id", "confidence", "text"}],
"sample_rate", "timing"}`, where `speaker_id` is a **string** and the offsets are in **samples** of `sample_rate`, not
seconds. The gateway serves it as the transcription relay's **second route** (`handleOpenAITranscriptionDetails`, with an
`/openai/v1/audio/transcriptions/details` alias), through the **same** `serveTranscription` as the plain one, so items 2 to
4 and 6 to 10 hold for it unchanged: the same auth leg, the same body cap and form checks (a `model` and exactly one
non-empty `file`, `response_format` `json` or absent; the upstream reads WAV only, which the gateway does not check), the
same `transcription` gate, `multipart_proxy` check and model-name rewrite, the same buffered read of the response up to the cap, the same error normalisation, the same
capture (the form, and the transcript) and the same `audio_second` billing from the document's own
`timing.audio_duration_ms`. What differs:

- **The upstream path** is `/v1/audio/transcriptions/details`, which is also the usage row's `provider_path`
  (`upstreamPath` keys on `endpointTranscriptionDetails`).
- **It is one-shot and refuses a stream.** audio.cpp refuses `stream=true` on this route, and so does the gateway: a
  `stream` that reads as true is `400 transcription.stream_unsupported`, answered with the other form errors (before any
  admission, not recorded; `validateTranscriptionDetailsRequest`). A `stream` that is false, absent or empty is accepted, and
  a non-boolean `stream` and any `stream_format` are refused by the shared check as item 5 says. The relay takes **no**
  stream decision for it: no `transcription_streaming` verdict is read, no `stream` part is restated, no buffered retry is
  built and it is never marked a stream, so the idle watchdog stays off and the application's `timeout_ms` is the total
  deadline. `isStreamedTranscription` still matches the plain endpoint alone, while the checks that only separate a
  transcription from speech (the buffered relay, the billing quantity, the upstream-error relay, the capture's
  binary-speech carve-out) ask `isTranscriptionEndpoint`.
- **The document is relayed verbatim, and there is no `diarization` verdict.** The gateway does not parse `speaker_turns`,
  converts no offsets and adds no capability. The gate is the plain `transcription` verdict, because the model listing the
  gateway reads (`id`, `family`, `task`, `mode`, `loaded`, `path`, `params`) carries no diarization capability to build a
  verdict from. A model that cannot diarize answers the same route with a document that has **no `speaker_turns`**, which is a
  valid `200`, billed as any transcription, and **not an error**; the caller decides what the answer means (the portal run
  shows speakers only for two or more, §12).
- **Diarization is for file uploads only.** There is no live or streaming diarization, because audio.cpp has none: the
  streamed transcription of item 11 and the live transcription of §3.8 carry no speakers.
- **No agent change.** The agent's multipart proxy is path-blind, so the route reaches an agent-launched child unchanged and
  no `ServerAgent` version moved.

### 3.8 Live transcription: the bearer `/v1` endpoint and the portal WebSocket

Live transcription is the **live-input** sibling of §3.7 item 11: text appears **while the user is
still speaking**, where a streamed transcription (item 11) streams the deltas of a clip that was
already uploaded whole. It has **two client surfaces over one relay**
([ADR-072](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input), issue #266; [ADR-073](../09-architecture-decisions.md#adr-073--portal-live-transcription-loops-back-through-the-public-v1audiotranscriptionslive-one-canonical-relay-that-resolves-admits-guards-and-bills-once)):

- **`POST /v1/audio/transcriptions/live`** (and `/openai/v1/audio/transcriptions/live`) is the **canonical
  relay**: a chunked, full-duplex HTTP request that mirrors audio.cpp's own native `/live`, for programmatic
  clients (item 1).
- **`GET /api/portal/transcription-live`** is the **portal's WebSocket**, a thin adapter that **loops back** to
  the first one (items 2 and 3). A browser cannot drive a chunked, full-duplex POST (a streaming `fetch()` body
  needs HTTP/2 and is half-duplex) and a WebSocket cannot carry `X-OP-CSRF`, hence a ticket and a WebSocket
  for the browser. Using live transcription in the portal therefore also exercises, and tests, the public endpoint.

```
bearer client --(raw PCM, chunked, bearer token)------------------------------------+
                                                                                     v
browser --(WebSocket: PCM frames, {"type":"end"})--> portal adapter --(loopback POST)--> POST /v1/audio/transcriptions/live
browser <--(JSON delta / partial / done / error)---- portal adapter <-------(SSE)------- (the one relay: resolve, gate, admit once,
                                                                                          per-instance slot, billing)
                                                         (chunked PCM, full-duplex POST) |  ^  (SSE, flushed)
                                                                                         v  |
                                                      agent POST /live/{model} --> audio.cpp /v1/audio/transcriptions/live
```

The sequence is [Runtime View §6.1.5](../06-runtime-view.md#615-live-transcription-browser-websocket-gateway-loopback-agent-live-audiocpp).

**1. The canonical relay: `POST /v1/audio/transcriptions/live`.** `handleBearerLiveTranscription`
(`internal/gateway/live_transcription_bearer.go`). The request is chunked HTTP/1.1: the body is raw interleaved
PCM, the parameters ride the **query string** (`model`, `sample_rate`, `channels`, `sample_format`,
`language`), and the response is the upstream's own SSE (`transcript.text.delta`, then
`transcript.text.done`, then `data: [DONE]`, plus `transcript.text.partial` for a revisable-hypothesis model and an
`error` event), relayed **verbatim** and flushed per write. The response headers are flushed **before** any body
byte, as audio.cpp's own `/live` does: a full-duplex client waits for them before it starts sending audio, and
the first SSE frame is itself downstream of that audio. The client ends the session by **finishing its chunked
body** (the terminating chunk): there is no WebSocket framing, no `{"type":"end"}` and no ticket. Auth is
`requireInternalOrBearerAnyScope` (scope `gateway:use` or `llm:invoke`): a **bearer token** (a user's or a
service's) or the **internal trusted-loopback pair**, **never** the portal session cookie, so there is **no
CSRF** step (nothing ambient to forge). The order, each step a refusal before the next:

| Step | Refusal |
|---|---|
| method | `405` for anything but `POST` |
| authentication and scope | `401` (no or invalid bearer, and a session cookie alone), `403 auth.insufficient_scope` |
| `model` (trimmed, non-empty) | `400 transcription.model_required` |
| the params: `sample_rate` 1000 to 384000, `channels` 1 to 16, `sample_format` `s16le` or `f32le`, `language` empty or `[A-Za-z0-9_-]` up to 64 characters (an absent or non-integer number is out of range) | `400 transcription.live_params_invalid` |
| the buffered transcription's own gate (§3.7: the token's model and server overrides, the allowlist, then the principal's **one** rate, quota and budget admission) | `403 model.not_allowed` or `server_override.forbidden`, `429 limit.rate_limited` (with `Retry-After`), `limit.request_quota_exceeded` or `limit.token_quota_exceeded`, `402 limit.cost_budget_exceeded` |
| the resolve: the user's reachable servers, the `transcription` capability, the effective-flavor rule | `404 routing.no_model_route` or `routing.model_not_capable` (so no new way to probe which models exist), `503 routing.no_healthy_host` or `routing.admission_queue_timeout`/`_full` |
| a stored `transcription_streaming = yes` verdict | `409 transcription.live_not_streaming` |
| for a `server_agent` target, positive evidence the agent declared `fullduplex_proxy` (fail-closed like `multipart_proxy`'s gate in §3.7 item 6, [Agent-Managed Model Runtime §7](agent-runtime-manager.md#7-feature-negotiation); a direct `audio_cpp` target has no agent in front and is exempt) | `409 transcription.live_agent_unsupported` |
| the **per-route session slot** (audio.cpp serves one `/live` per model) | `503 transcription.live_busy`, before a byte moves, no usage row |

Past the slot, `liftInferenceDeadlines` removes the 30 s control-plane deadlines and `EnableFullDuplex` lets the
gateway read the client's body while it writes the SSE. A dial failure is the mapped provider error; a **non-2xx
upstream** (the agent's `404 runtime.model_not_managed` or `503 runtime.admission_blocked`, a child error) is relayed
under **the upstream's own status** with its bounded body, and records an `error` row. The gate (the table from
`model` on) is the one function the portal's ticket also runs, `resolveLiveTarget`, so a model is admitted by
the bearer endpoint exactly when the portal's gate admits it. `inferencePreflight` was split into `inferenceGate`
(everything but the admission) and `admitPrincipal` so the ticket can run the gate alone (item 2).

**2. The portal's gate and ticket.** The composer offers its **live** record mode only when
`GET /api/portal/model-transcription-streaming?name=<model>` answers `{"streaming": true}`
(`handlePortalModelTranscriptionStreaming`, `internal/gateway/chat_runs_audio_stream.go`; scope `gateway:use`, the
speech-streaming gate's twin without a sample rate): true only when the model has at least one portal-visible
mapping with a `transcription` verdict of `yes` and **every** such mapping also carries
`transcription_streaming = yes` (fail-closed). It is **no-leak**: an unknown, hidden, locked, restricted,
non-transcription, offline or not-yet-probed model is the same `200 {"streaming": false}`; a blank `name` is `400
model.name_required`; a failed read is `500 model.transcription_streaming_failed`, never read as `false`. The
gate is advisory (it reads the stores, loads nothing, contacts nothing); the ticket decides again.

`POST /api/portal/transcription-live-ticket` (`handlePortalLiveTranscriptionTicket`,
`internal/gateway/live_transcription.go`) is the portal's own authentication (scope `gateway:use`; a session cookie
also needs `X-OP-CSRF`, a bearer does not), because the upgrade that follows cannot carry that header. The
body is `{model, sample_rate, channels, sample_format, language?}`. It **validates first** (a blank model is
`400 model.name_required`, the params are `400 transcription.live_params_invalid`), then runs the **same
`resolveLiveTarget` as item 1, without the admission** (`admit=false`): the buffered transcription's gate and
resolve, the streaming verdict (`409 transcription.live_not_streaming`) and the agent flag (`409
transcription.live_agent_unsupported`), with the refusals listed in item 1. It is a **gate, not a relay**: **no admission**,
no usage row, no capture, no upstream contact. The point of running it at all is a fast, plain HTTP error for the
browser (an unknown or non-streaming model) before it opens a microphone session; **the session's one admission is
spent once, later, at `/v1/audio/transcriptions/live`** ([ADR-073](../09-architecture-decisions.md#adr-073--portal-live-transcription-loops-back-through-the-public-v1audiotranscriptionslive-one-canonical-relay-that-resolves-admits-guards-and-bills-once)). It answers `200 {"ticket": "..."}`; a failed
mint is `500 portal.live_transcription_ticket_failed`.

The ticket is the server's decision, sealed. It lives about **30 seconds**, is **single-use**, and is
**AES-256-GCM encrypted** under a random per-process key (additional authenticated data bound to its purpose; a
tampered, truncated, foreign or non-canonical token fails to open), not merely signed, because its claims
carry the resolved `routing.Target` (the internal upstream endpoint, the sealed upstream credential,
upstream headers), the **one validated `(sample_rate, channels, sample_format, language)` set** and the
`UserID` (with the `TokenID`, service and project as a record that billing does not read). The WebSocket
handler therefore never takes a model, a route or a billing rate from the client; the loopback consumes the
model name, the params and the `UserID`. The token is a valid `Sec-WebSocket-Protocol` value (URL-safe base64, no
padding). A ticket opens only on the process that minted it (the key is per process, and single-use is an
in-memory set), which suits one instance and a 30 s TTL; sharing both across instances is issue #285
([ADR-072](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input), [Risks & Technical Debt §11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)). The bearer
endpoint uses no ticket.

**3. The portal WebSocket: origin-checked, then a loopback adapter.** `GET /api/portal/transcription-live`
(`handleLiveTranscription`, `internal/gateway/live_transcription_ws.go`) reads the ticket from
`Sec-WebSocket-Protocol` (the browser calls `new WebSocket(url, ["op-live-transcription", <ticket>])`;
**never** a `?ticket=` query, which would land in access logs and `Referer`) and redeems it **before**
`websocket.Accept`: an absent, expired, replayed or foreign ticket is a plain **`401` with no upgrade**. The
handshake selects the fixed `op-live-transcription` subprotocol, so the opaque ticket never becomes the
negotiated one. `Accept` uses coder/websocket's **default same-origin check** (no `InsecureSkipVerify`, no
`OriginPatterns`), so a cross-origin upgrade is refused `403` by the library; that check plus a ticket a foreign page
cannot obtain are the CSRF defense of a handshake that cannot carry `X-OP-CSRF`. **Operationally**, that check
compares the request's `Origin` host **and port** with its `Host`, so a reverse proxy in front of the gateway must forward
the original `Host` with its port (the bundled nginx uses `$http_host` on this location, [Networking & Mesh §10](networking-mesh.md#10-agentgateway-websocket-transport)), or the upgrade is refused `403`.

After the upgrade, `relayLiveTranscription` is the **adapter**: it opens an internal **full-duplex loopback**
`POST {selfBaseURL}/v1/audio/transcriptions/live?model=...&sample_rate=...&channels=...&sample_format=...[&language=...]`,
built from what the ticket sealed, with the trusted-loopback header pair (the per-process secret and the
ticket's `UserID`), as a portal chat run loops back to `/v1/chat/completions` (§12): `loopbackPrincipal` resolves it
to a token-less session principal of that user. The browser's PCM is pumped into the loopback request body
through an `io.Pipe`; the loopback's SSE comes back through the shared `transcriptionStreamScan` and
`decodeTranscriptionEvent` as typed WebSocket frames. The request carries **`Expect: 100-continue`**: `/v1` may refuse
(`409`, `429`/`402`, `503`) before it reads a byte of the open body, and the Go client would otherwise not surface that
response until the body ended, which for a microphone is never; with it the client holds the body until `/v1` sends
`100 Continue` (on its first body read, after every refusal) or answers a final status; the relay also writes an explicit
`100 Continue` right before its SSE `200`, so the `200` can never overtake it and make the client abort the body (#333). A non-2xx loopback answer
(an admission denial, `transcription.live_busy`, anything past the mint's gate) reaches the browser as one
`{"type":"error"}` frame after the upgrade, carrying the loopback's `code` and `message` from a bounded (64 KiB)
read of its body (a generic message only when neither parses; the status is logged, not forwarded); the composer
maps a busy or unsupported code to a specific sentence and any other, a `429` rate limit among them, to a generic
one. The `StatusTryAgainLater` (1013) close of phase 1 is no longer sent. The adapter has **no** admission, **no** session
slot, **no** upstream call and **no** usage row of its own.

**4. The portal WebSocket's wire.**

| Direction | Frame | Meaning |
|---|---|---|
| Up | binary | Raw interleaved PCM, in the `sample_rate`/`channels`/`sample_format` the ticket was minted for. At most **1 MiB** per frame (a contract the portal's capture worklet frames against: one byte over closes the socket `1009`). The gateway counts the **payload bytes only**. |
| Up | text `{"type":"end"}` | The explicit **end-of-input**. Any other text frame is ignored. |
| Down | text `{"type":"delta","text":"..."}` | An increment to **append**. |
| Down | text `{"type":"partial","text":"..."}` | A whole provisional transcript to **replace** (a revisable-hypothesis model). |
| Down | text `{"type":"done","text":"..."}` | The final transcript (an empty text is a valid statement: keep what you have). If audio.cpp emits `done` **per utterance, mid-stream**, which is unconfirmed, a `done` is not necessarily the last message ([ADR-072](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input)). |
| Down | text `{"type":"error","message":"..."}` | A failure, terminal: an upstream SSE `error` event, an unreachable upstream, a non-2xx upstream or loopback answer. |

The upstream SSE is parsed by the **same** `transcriptionStreamScan` and `decodeTranscriptionEvent` the
streamed relay of §3.7 item 11 uses; the live path adds only the `partial` and `error` event types.

**5. The upstream request.** The relay (item 1) forwards the validated params as the query (`sample_rate`, `channels`,
`sample_format`, `language` when set), POSTed **chunked** through `NativeDuplexProxyClient.ProxyNativeDuplex`
(`internal/provider/proxy.go`), an optional provider interface beside the unchanged `NativeProxyClient`, which
applies **no `target.Timeout`**. A `server_agent` target is addressed at the agent router's `/live/{model}` (the
agent adds `model` to the child query), a direct `audio_cpp` target at `/v1/audio/transcriptions/live` with
`model=<provider model>`. The upstream request carries the target's own per-mapping credential
(`target.APIToken` and `APITokenHeader`, attached by `upstreamAuthCtx` exactly as the buffered native path does), so
a child that needs a token is reachable live; the relay forwards no client header, and a token-less target
sends none.

**6. The lifecycle.** Both relays own **one context**, cancelled on any exit. On the **WebSocket adapter**: the
context tears down the read loop, the loopback request and the PCM pump together; **one goroutine owns every
WebSocket write** (transcript frames, the 30 s ping, 10 s to answer, and the close), so a second writer can
never make a write "succeed" while its frame is lost; a read loop pumps PCM through an `io.Pipe` into the loopback
body. **End-of-input is explicit:** `{"type":"end"}` closes the pipe cleanly, the loopback body ends, `/v1`
sends the **terminating chunk** upstream, and only then does audio.cpp emit `transcript.text.done` and `[DONE]`;
a WebSocket **close without it** aborts the loopback body and so the upstream one (no terminating chunk), a
**truncated** session that bills a loud zero, so the portal's Stop sends `end` and does not close the socket.
On the **`/v1` relay**: the live slot of the instance the session was routed to is acquired before anything else
and released exactly once (`liveSessionRegistry`, keyed by the gateway instance key, so a mapping without instances has
one slot and a replicable spec one per running instance; a missing registry fails closed; a session that loses the slot
to another between its selection and the acquire is selected again,
[Routing & Model Selection §10.5](routing-and-model-selection.md#105-live-slots-per-instance-and-failover-onto-a-sibling)); a copy goroutine pumps the client's body into the
upstream request through an `io.Pipe`, latching a clean EOF (the terminating chunk) versus a truncated body (any
other read error, which aborts the upstream body and cancels the context). The teardown of both is **deferred**, so a
panic cannot skip it: it unblocks the pipe from both sides, expires the request read deadline (`/v1` only, the one
thing that unblocks a copy goroutine still reading the client's body), cancels the context, joins, and
**`/v1` records the usage row exactly once, then releases the slot**. Live-versus-**non-live** contention on a single-slot model is not
guarded: audio.cpp's one-at-a-time behavior surfaces as an upstream error, an honest loud zero. The WebSocket close
**handshake** is deliberately not used on this path (it would stall about 5 s on the read lock the read loop
holds): the writer flushes queued frames and closes abruptly, after the browser already has every transcript frame.

**7. Deadlines and the idle watchdog.** The WebSocket upgrade **hijacks** the connection, which detaches it from the
server's default 30 s read and write deadlines (§7), so the adapter calls no `liftInferenceDeadlines`; its session is
bounded by the client (a stop, a drop) and the ping/pong keepalive. The **`/v1` relay** calls `liftInferenceDeadlines`
and guards the SSE leg like every streamed relay (§7): the streamed-transcription copier (`nativeCopier`) with the
**idle watchdog** (`OP_AI_GATEWAY_STREAM_IDLE_TIMEOUT`, default 120 s) and the per-chunk **write deadline**. The first frame gets the
cold-start budget (the larger of the target's `timeout_ms` and the idle timeout), every frame re-arms the watchdog,
and a client that keeps streaming PCM but stops **reading** the SSE is cut by the write deadline after the idle timeout; the
watchdog cancels the context, the relay tears down, the **instance's live slot is released** (a non-reading client cannot
hold the instance's one live slot and deny every later session) and the session bills the **loud zero**. A
genuine dictation pause is not cut: with no PCM the upstream emits no SSE, and audio.cpp's own idle timeout ends the
stream first, a clean end billed normally. With the idle timeout disabled there is no watchdog. Because the portal's
session passes through this relay, the guard covers it too. The upstream SSE line is bounded at 1 MiB, past which the
read fails and the relay ends, billing a loud zero.

**8. Billing is the input PCM the gateway received over the byte rate it told the backend to decode at, and it happens at
`/v1/audio/transcriptions/live`.** On a clean end only (end-of-input requested, `transcript.text.done` then `[DONE]`, a
positive rate), the row is `(audio_second, pcmBytes ÷ (sample_rate × channels × bytes_per_sample))`, where the rate is
recomputed from the **same validated params forwarded upstream** (the billing-rate ≡ forwarded-rate invariant), `s16le`
is 2 bytes and `f32le` 4; every other end, **an idle-reaped session included**, is `(audio_second, 0)` with one `Error`
log line ([Telemetry §8.4.1](telemetry-usage-observability.md#841-the-usage-event), [ADR-041](../09-architecture-decisions.md#adr-041--a-billable-measure-is-a-unit-quantity-pair-never-a-scalar)). A dial failure or a non-2xx upstream is an `error` row (`upstream.<status>` or the mapped code); a
truncated session and a mid-stream `error` after a `200` stay `success` with the loud zero. The completion
check is a latch the end-of-input does not reset, so if `done` + `[DONE]` can appear per utterance (unconfirmed), an upstream
that fails after the client sent `end` could still bill clean for the PCM it sent. The row's attribution depends on the
caller: a **bearer** session is attributed to its token (`UserID`, `TokenID` and, for a service token, `ServiceID` and
`ProjectID`, as a buffered transcription is), a **portal** session to the **loopback user** (`UserID` only, like a portal
chat run's loopback call). Only `/v1` writes a row; the portal adapter and the ticket mint write none.

**9. The portal client.** The composer's record-mode switch (**file**, **record**, **live**) offers *live* only when
the gate of item 2 is true for the effective transcription model, in a transcription thread
(`ChatStore.transcriptionStreaming`, `api.modelTranscriptionStreaming`, fail-closed). Under it
(`gateway/frontend/src/components/chat/`):

- **Capture** (`captureWorklet.ts`, `livePcm.ts`): an `AudioWorkletProcessor` on the page's `AudioContext` takes the
  microphone as one channel (the browser mixes it to mono), resamples the context's rate (usually 48 kHz) to **16 kHz** by linear
  interpolation and posts **s16le** PCM in ~100 ms batches (3200 bytes, transferred, far below the 1 MiB frame cap) that
  the page sends as binary frames. The audio captured while the ticket and the handshake are in flight is kept
  (up to 100 batches) so the first words are not lost.
- **Session** (`liveTranscription.ts`, `createLiveSession`): everything up to the first `await` runs inside the user's
  gesture (the microphone and the audio context need it); the ticket is minted only **after** the microphone is granted (it is
  single-use and good for 30 s); `stop()` asks the worklet for its last batch, sends `{"type":"end"}` and waits up to 10 s for
  `done`; `abort()` closes without `end`. The client fixes `16000` Hz, mono, `s16le`.
- **Transcript** (`liveSession.ts`): `delta` appends, `partial` **replaces** the current session's whole transcript, `done`
  finalizes (an empty `done` keeps what there is). The text of earlier sessions of a recording is kept apart (`base`) so a
  reconnected session's partial cannot wipe it.
- **Recording and reconnect** (`useLiveTranscription.ts`): a recording outlives its connections. On an **unexpected drop while the
  user is still recording** the hook starts a **new session** (a fresh ticket, a new backend session, no audio resent) after a
  bounded backoff of **1 s, 2 s, 4 s**, at most **3 attempts in a row** (a session that transcribes something gives them
  back), carrying the transcript so far across; what is said while the connection is down is lost, and the reconnecting
  state says so. A **refusal** (an `error` frame, a busy or unsupported model), a **denied microphone** and a **browser
  without `AudioWorklet`/`getUserMedia`** are never retried.
- **Commit** (`ChatStore.tsx`): on a finished recording the transcript is appended as **one completed turn written directly**, **not a chat
  run** (the live endpoint has already done, and billed, the work): a user marker for the recording (there is no clip) and an
  assistant message `status: 'complete'` in the same shape a buffered transcription answer has, so it renders, auto-titles the chat and
  saves like one. It is refused while a run is in flight; a failure that left a transcript keeps it (`keepLiveTranscript` commits it).
  The text is in German and English.

**10. Limits worth knowing.** Full duplex is enabled on **both** ways into the agent's router, the in-process
path and the dialed fallback, and before any response, so a refusal or a non-2xx from the agent or the child
reaches the client promptly rather than after it has streamed audio into the void
([Agent-Managed Model Runtime §4.7](agent-runtime-manager.md#47-the-router-has-two-ways-in-and-only-one-of-them-is-a-socket)). The one
timing note is that the gateway's chunked upstream request sends its headers up front, so the upstream
exchange begins as soon as the request is dispatched (the first PCM frame follows immediately in the real
microphone flow). A ticket opens only on the gateway process that minted it (issue #285). A refused portal
session shows the loopback's own error: a busy or unsupported code maps to a specific message, a rate-limit or other code to the generic one (item 3). **Through a Kubernetes Ingress** the portal
WebSocket works, but the bearer endpoint is **not** streamed full-duplex by the shipped `ingress.yaml`, because
ingress-nginx buffers request bodies per Ingress and not per path; a dedicated Ingress for the two live paths is
the follow-up ([Deployment View §7.3](../07-deployment-view.md#73-kubernetes), [Networking & Mesh §10](networking-mesh.md#10-agentgateway-websocket-transport)). The path is verified against mock backends and a real agent proxy and router on
both paths, **not yet against a real audio.cpp `/live`** ([ADR-072](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input)).

**A second loopback client: Voice Chat.** The portal's hands-free spoken conversation ([ADR-078](../09-architecture-decisions.md#adr-078--voice-chat-one-orchestration-websocket-composes-the-three-v1-cores-as-a-server-side-state-machine-with-a-pause-tolerant-continuation-window-a-deferred-commit-and-a-playout-aware-half-duplex-gate), [Runtime View §6.1.6](../06-runtime-view.md#616-voice-chat-browser-websocket-per-chunk-live-asr-speculative-llm-deferred-commit-streamed-tts)) is a further client of this endpoint, not a new relay: its WebSocket state machine opens a **fresh** loopback live relay for each chunk of the user's speech (on the first mic frame its half-duplex gate admits, closed with the end-of-input at the chunk end, so each chunk is admitted, takes the per-route slot, and bills one `audio_second` row on its own) and never holds one for the whole session. A relay does exist whenever the mic gate is open (while listening and through the continuation window, reopening about 100 ms after each chunk end), so the route's one live slot is held then and free only while the answer is spoken or the session is idle (or, since issue #335, after a sustained microphone mute has torn the relay down, unless the operator chose keepalive), and a second session on the route meets `transcription.live_busy` (one `error` frame) continuously while the first one's mic is open and live. Its ticket carries three targets instead of one and is minted by `POST /api/portal/voice-chat-ticket`, which also runs the co-load gate; everything this section says about the relay itself holds unchanged. (The portal's section re-synthesis, `POST /api/portal/voice-chat-synth`, issue #324, is not part of this loop: it touches the speech relay alone, one-shot, and no live relay, WebSocket or ticket, [§3.6](#36-openai-audio-speech) item 12.)

### 3.9 System One decisions

`POST /v1/systemone` (`handleSystemOne`, `internal/gateway/systemone_handler.go`) relays a
**System One decision request**, `{model, state, questions}`, to a model that answers
decisions, and hands the upstream's own answer, `{model, answers, usage}`, back
([ADR-097](../09-architecture-decisions.md#adr-097--system-one-decisions-a-third-non-text-flavor-a-probe-written-decision-capability-and-a-value-for-value-relay-phase-1-of-373), Phase 1 of issue #373). It is the images and speech twin in structure and keeps
§3.4's shape: two gates (the application's coarse `decisions`
flavor, §6, and the model's derived `any_decision` requirement,
`RequiredCapabilities = ["any_decision"]`, satisfied by a `decision` **or** a `decision_openai` verdict,
[Routing & Model Selection
§2.3](routing-and-model-selection.md#23-the-capability-gate)), a handler that validates
its own shape and never calls `inference.Request.Validate()` (which requires `messages`),
an empty `sessionEndpoint`
case (a decision request is a one-shot verdict with no session signal), and **no
affinity pin**. Since Phase 4 ([ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373)) it also has the **route** its
twin `/v1/decisions` has: `systemone_mode` is `auto` | `passthrough` | `translate` | `disabled`, and a request is
either **passed through** to the upstream's `/v1/systemone` or **translated** to OpenAI Decisions and back
(items 11 and 12). `apiFlavorSystemOne` is `routing.APIFlavorDecisions` and has no `EndpointMode` in the
native-relay tables, so `upstreamPath` answers from the route the handler stored on its copy of the target
(`/v1/decisions` under translate, else `/v1/systemone`). What it decides differently:

**1. Auth: bearer only.** `requireAnyScope` accepts a `gateway:use` principal or a service
token's `llm:invoke`, and **nothing else**: a portal session cookie and the internal
loopback are no way in (the images and audio endpoints accept the loopback for the portal composer; this one has no portal client in Phase 1). There is
no `/openai` alias, since no OpenAI client speaks this protocol. The run-as block
(`runAsPrincipal`) applies as everywhere.

**2. The request.** The handler reads the body with `readRawJSONLimit` under
`decisionsBodyLimit()`: `OP_AI_GATEWAY_MAX_DECISIONS_BODY_BYTES`, default 32 MiB, which
equals the agent router's JSON buffer; over it is `413 request.body_too_large` (§10). The
two caps are equal but not one check: the gateway counts the client's bytes, the router
the relayed ones, and the shared model rewrite (item 3) re-encodes the body with HTML
escaping (`<`, `>` and `&` become six-byte `\u003c`-style escapes) and a different model
name, so a body close to the cap can grow past the router's buffer and draw the router's
own 413, relayed like any upstream error (item 4). A System One state can be a
whole document, which is why this endpoint, unlike a chat body, is capped at all.
`validateSystemOneRequest` decodes each field as `json.RawMessage` and type-checks it, so
a wrongly typed field is never silently zeroed, and answers a gateway 400 before the
preflight: a non-blank string `model` (`systemone.model_required`; the routing name is
read by the same tolerant `sniffRoutingModel` probe as every native endpoint), a non-empty
JSON object `questions` (`systemone.questions_required`), and no streaming
(`systemone.stream_unsupported`): `stream` must be absent, `null` or `false`. A JSON `null`
counts as "not set" (so `"stream": null` is accepted), as in the speech validator. `state`, the
questions' contents and every other field are the upstream's business and reach it
unexamined **on the passthrough route**; the translate route (item 12) validates them itself.

**3. The gates and the relay.** `inferencePreflight` runs once with
`systemOneInferenceShape`: the coarse flavor, the endpoint and the one required
capability, the derived `any_decision` (Phase 4; Phase 1 required `decision`). A model with neither a
`(decision, yes)` nor a `(decision_openai, yes)` verdict, an unprobed one included, is
refused `404 routing.model_not_capable`; which verdict the request then needs is the route (item 11); a name no application that declares `decisions`
offers is `404 routing.no_model_route`. The gate holds on the two paths that bypass
ordinary candidacy: a session pin under the request's key is not honoured for a mapping
without the verdict (`404 routing.model_not_capable`, the pin left in place), and a
token's server override runs the same capability filter over the pinned server's own
pool, so a model there without the verdict is answered as one that server does not offer
(`404 server_override.model_unavailable`). Neither path calls the upstream. The capability list also decides the **vendor-account path**, which declines a
capability-carrying request while a vendor model is matched by name and never by flavor:
dropping the list would skip the gate **and** make a decision routable to a hosted vendor model of
the same name. Since Phase 4 the exact list `[any_decision]` on the decisions flavor is the **one** list the
vendor path admits, and for it only an OpenAI api-key account's decision model (`gpt-6-luna`) is considered
(item 13), or, when the account and the token both opted in, an OpenAI subscription account's (the emulated route, item 15); every other list, and a decisions-flavor request without it, stays off that path. For a `server_agent`
mapping the resolved runtime spec is the authority for its flavors
(`resolveDecisionsTarget`, shared with `/v1/decisions`, applies `targetServesFlavor` after the resolve), so a spec that
leaves `decisions` out is `404 routing.no_model_route`. `relaySystemOne` then settles the route (item 11) and hands the
request to `proxyNative`: every resolve failure is terminal and
recorded as a routing-failure usage row (`recordDecisionsRoutingFailure`), and the
instance re-selection of a gone sibling (`relayAgain`) works as on the other native
relays. **The body is relayed value for value, not byte for byte:** the shared JSON model
rewrite that `proxyNative` applies on every native relay re-serializes it, replacing
`model` (the client's gateway name) with the mapping's own application model name. No other
field is changed on purpose, but whitespace and key order are not preserved.

**4. Usage and errors (the passthrough route; the translate route's are in item 12).** The answer's `usage` object, `{input_tokens, output_tokens}`,
is read in the Responses spelling: by `mergePassthroughUsage` on the streaming copier, and
by `compat.ParseDecisionsUsage` on the buffered path a confidence-normalizing token takes
(§3.10 item 8); the call is **token-metered**
(`billing_unit` empty, the default unit), and an answer without a usage object records
zero tokens. An upstream non-2xx is relayed verbatim, body and status, and recorded as
`upstream.<status>`; the gateway adds no envelope to an answer the upstream wrote.

**5. Model discovery.** `GET /v1/systemone/models` (`handleSystemOneModels`, bearer only)
answers `{"object":"list","data":[{"id","object":"model","api":"systemone"}]}`, `data` an
empty array rather than `null` when nothing qualifies. A model is listed when it carries
the `decisions` flavor (`modelDTOsOnFlavor`) **and** its folded `ModelDTO.Decision` is
true: every mapping has a **System One route**, that is `routing.EffectiveSystemOneRoute`
over its `decision` and `decision_openai` verdicts and its effective `systemone_mode`
(the spec's mode for a `server_agent` mapping with a spec) returns a route that is not `disabled`
(`decisionFlagsByName`, with `viewServesSystemOne`; `decision_openai` counts only on a
`DecisionsPassthroughCapableKind`), so a model the gate or the mode would refuse is never
offered. A decision model of an OpenAI api-key vendor account is listed too (item 13), and so is an emulating subscription
account's, for a token that opted in (item 15); a self-hosted mapping whose effective `systemone_mode` is `emulate` counts as a route
only for a token with `decisions_emulation` (`decisionFlagsByName(..., emulationAllowed)`, `viewServesSystemOne`; §3.10 item 14). The `decisions` flavor alone does not qualify a model here: in every listing it
means "at least one decision endpoint is served" (§6), so a model whose only served
decision endpoint is `/v1/decisions` keeps it and is still left out. Visibility **mirrors `GET /v1/models` exactly** (`Portal.Models`):
unfiltered by a service token's own allowlist, because the allowlist restricts
*invocation*, not discovery (§9), and filtered by resource-group provisioning, aliases and
hidden models included.

**6. The decisions-only rule.** A mapping whose effective flavors name `decisions` and
neither text flavor (`routing.FlavorsAreDecisionsOnly`) is not a chat model, and every
path that would send it a chat prompt leaves it alone: the three chat listings, the text
translate dispatch (404 `routing.no_model_route`), the model warmer, manual and scheduled
benchmarks and Load (`409 benchmark.decisions_only`, the skip reason `decisions_only`;
a Load of a `server_agent` mapping whose agent declares `runtime_ensure` is allowed and
starts it through the router's ensure route without generating), the context probe, the
swap sibling and the speech-rate trigger. The VRAM probe treats it like an images-only or
audio-only agent target: it ensure-starts it, and refuses with `vramEnsureUnsupported`
when the agent lacks `runtime_ensure`. The full
inventory is in [Routing & Model
Selection §1](routing-and-model-selection.md#1-data-model). The flavor is **opt-in**
like `openai_audio`: an empty list still saves as `[openai, anthropic]`, and the portal's
mapping form offers it as an unticked checkbox that a new runtime spec does not inherit.

**7. The verdict probe.** No agent reports a `decision` verdict and Phase 1 reads no model listing for one, so the gateway's health loop establishes
it by asking: `probeSystemOne` (`cmd/gateway/app_health.go`) asks, for every active
application that declares `decisions`, each of its mappings whose **effective** flavors
include it, **except** a mapping whose effective `decisions_mode` and `systemone_mode` are each `emulate` or `disabled`
(`decisionEndpointsEmulatedOrOff` in `systemOneCandidateFor`, [ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380) part 2 (j)): neither endpoint needs a verdict
there, so asking a chat model the probe would only cost an inference; a mapping with one native endpoint is asked both probes as
before, and a mode changed back to a native one is asked on the next pass. The provider half is
`provider.SystemOneProber` / `probeSystemOne` (`internal/provider/systemone_probe.go`),
one `POST {endpoint}/v1/systemone` with the exact body

```json
{"model":"<app_model_name>","state":"ok","questions":{"probe":{"type":"noul","instructions":"Is the state non-empty?"}}}
```

- **Detached from the health cycle.** `probeServer` starts the pass
  (`startSystemOnePasses`) after its probes and outside the cycle's wait group, one
  goroutine per application, **at most one in flight per application**
  (`systemOneInFlight`): a decision probe is a real inference with a 30 s timeout, asked
  of an application's mappings one after another, so a blackholed host or a stuck model
  would otherwise hold every server's health derivation and the next cycle for 30 s per
  unsettled mapping. A tick that finds the application's pass still running starts none
  (and leaves its cadence unstamped, so the first due tick after it ends starts the
  next). An application whose **last observed reachability is false** (this cycle's
  probe, or the one a not-yet-due application reuses; an off-mesh server under
  `netbird_only` included) is not asked at all. The pass keeps the application's own
  cadence key, `systemone:<id>`.
- **The verdict.** A 2xx whose JSON `answers.probe` is an object is `decision: yes`. A
  `404` or a `501` is `decision: no`: no such route, or a model the server cannot read. A
  `404` that carries the agent router's own `{"error":{"code":"runtime.…"}}` envelope is
  **not** a no, because the router answers it before any child was asked
  (`runtime.model_not_managed` for a model whose spec it no longer holds); it says
  nothing about the model, so it states **no verdict**. Everything else (a transport
  failure, a timeout, a 400, a 401/403, any other 5xx, a 2xx without the answer or not JSON)
  is no verdict too: nothing is written and the pass backs off, so an upstream that
  cannot answer costs one tiny POST per window, not one per health tick. A 401/403 is
  logged as a token problem.
- **Two back-offs.** An answer that can pass on its own (a timeout, a 408, a 429, a 5xx,
  a router 404) waits `decisionProbeRetryBackoff` (5 min). A **refusal** that will not, a
  `400`, `405` or `422` (`provider.ErrSystemOneProbeRefused`), doubles the window with
  each refusal of the same identity in a row, 5, 10, 20, 40 min, then
  `decisionProbeRefusedBackoffCap` (1 h) (`settleSystemOne`, `escalatingBackoff`), so a
  loaded model that refuses the probe is not re-POSTed, and kept resident, every 5
  minutes forever. A verdict, or a new identity behind the mapping, starts the streak
  over.
- **Its own timeout.** `systemOneProbeTimeout` is 30 s, not the 3 s `probeTimeout` of a
  reachability probe: the answer is a real inference, which a slow model would never
  finish inside a few seconds, so the verdict would never settle and each retry would
  refresh an agent child's idle timer.
- **Two probes, one after the other.** A mapping is asked for both verdicts, the System One
  `decision` probe and then the OpenAI Decisions `decision_openai` probe, sequentially, each with
  its own 30 s timeout (`decisionProbeRetryBackoff` and `decisionProbeRefusedBackoffCap` apply
  per probe). On an unreachable host that can hold one detached pass for up to 60 s per
  unsettled mapping; that is intended and harmless, since the pass is off the health cycle
  and at most one runs per application.
- **Who is asked, how often.** An **external** application is asked at its endpoint with
  its own credential, once per (mapping, app model name). A **`server_agent`** mapping is
  asked through the agent router at the same endpoint with its runtime spec's credential
  (`routing.SpecUpstreamAuth`), once per (mapping, `agentSpecIdentity`), and **only while
  the agent reports the model loaded** (`LoadedAppModels`): the router starts a child for
  any request naming it and refreshes its idle timer on each, so the pass never wakes an
  unloaded model. The loaded set is a snapshot, so a model that unloads within its
  staleness can still be started once. A settled key (`systemOneSettled`) is not asked
  again in this process **while the mapping still has a `decision` row on file**: an
  operator who clears the verdict in the portal deletes the row, and the next pass asks
  again (`systemOneDue`), so the portal's "the probe detects it automatically" holds
  without a restart; a **gateway restart re-probes once**. A model that leaves the
  loaded set has its back-off cleared, so a reload is asked at once; and a verdict the
  store failed to take (`writeCapabilityRows` returning false) is **not** remembered as
  settled but backed off. A failed runtime-spec read asks none of the application's
  mappings that pass.
- **External applications have no loaded-only guard.** Nothing tells the gateway
  whether an external upstream holds a model, so an upstream that routes `/v1/systemone`
  by model and loads models on demand (llama-server in router mode, say) can cold-load
  each mapping of an application that lists `decisions` once for its probe, a model that
  cannot answer it included (it then states its 404/501 `no` and is not asked again in
  this process). Operator guidance: list `decisions` only on an application whose mapped
  models are decision models, or set the verdict by hand (a manual `yes` is honoured and
  never overwritten; a mapping that should not answer simply leaves the flavor off).
- **Unmetered, and the source.** The probe goes straight through the prober, not the
  relay, so it leaves no usage row and no capture. Its rows carry the source
  `systemone_probe` (`routing.CapabilitySourceSystemOneProbe`, rank 1): an operator's
  `manual` `yes` outranks it, and `(decision, no)` is reserved from manual edits so this
  source alone can state a `no`.
- **Checked against the upstream sources, not yet against a live model.** The probe
  contract was read off the two servers' sources: vLLM v0.33.0
  (`vllm/entrypoints/generate/structured_decisions`) keys its answers by question id,
  reports usage as `input_tokens`/`output_tokens`, and answers a model that cannot serve
  decisions with `NotImplementedError`, a `501`; llama.cpp `tools/server` at `2cbe0ec4`
  answers a non-decision model with `501 not_supported_error`, and its `noul` question
  needs `instructions`, which the probe sends. A run against a real decision model is
  still an operator step.

**8. Two deliberate Phase 1 deviations from issue #373** (rejected alternatives in
[ADR-097](../09-architecture-decisions.md#adr-097--system-one-decisions-a-third-non-text-flavor-a-probe-written-decision-capability-and-a-value-for-value-relay-phase-1-of-373)): there was **no `systemone_mode` column** in Phase 1 (the flavor and the verdict already
answered "is this model served?"), and the verdict comes from **one uniform POST probe** rather than from reading llama.cpp's
`/v1/models` `output_modalities` (no agent change, and it works for llama.cpp, vLLM and
vllm-sr alike). Phase 2 added the column with `decisions_mode` (migration 107,
[ADR-098](../09-architecture-decisions.md#adr-098--openai-decisions-a-request-flavor-decision-modes-a-probe-written-decision_openai-capability-and-a-system-one-translator-phase-2-of-373), §3.10 and §6):
`systemone_mode` was `passthrough` (the default, Phase 1's behavior) or `disabled`, and
that was all it did. Phase 4 ([ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373)) widens it to `auto` | `passthrough` | `translate` | `disabled`
(item 11), with no migration.

**9. Phase 2 effects on this endpoint** (§3.10 has the full account; item 11 supersedes the
"passthrough or disabled" wording). A resolved
`server_agent` target whose spec has `systemone_mode: disabled` is `404
systemone.endpoint_disabled` (an ordinary application with the mode disabled is no
candidate, so `404 routing.no_model_route` when nothing else serves the model). A token with
`decisions_confidence_normalize` gets the **buffered** relay instead of the copier: a 2xx
JSON answer has the `confidence` of every choice and score answer that carries a `type` and
usable probabilities recomputed as `max(p) / Σp` (item 8 of §3.10), everything else (a
non-2xx, a body that is not JSON) is relayed as the copier would, and the gateway's own
`502 systemone.upstream_error` answers a body over the buffer bound or broken off. Other
tokens keep the streaming relay byte for byte.

**10. vllm-sr as a backend (Phase 3, [ADR-099](../09-architecture-decisions.md#adr-099--vllm-semantic-router-an-engine-mode-application-type-and-an-agent-launched-vllm-srun-runtime-spec-type-the-gateway-warns-on-an-unsupported-api_version-and-never-refuses-phase-3-of-373)).** The vLLM Semantic
Router serves this endpoint, and `vllm_sr` is a type on both sides. As an **application
type** (`routing.ProviderVllmSR`) it is an operator-run router in **Engine** mode
(`vllm-sr serve <model> --engine`; Router mode is not supported): a static application
with no runtime spec, served by the shared OpenAI-compatible client, whose model discovery
is `GET /v1/systemone/models` (a fixed, unprefixed path, `modelDiscoveryFor`, decoded as an
OpenAI list) and whose health check defaults to that same path, because the router's
`/health` lives on the container's management port (127.0.0.1:8080), which the gateway
cannot reach. As a **runtime spec type** it is the agent-launched worker `vllm-srun`
([Agent-Managed Model Runtime
§3.4](agent-runtime-manager.md#34-runtime-server-kind-and-per-kind-probe-path-derivation)).
Both are probed for the `decision` verdict like any application that declares `decisions`
(the probe of item 7 asks both), and the portal defaults the form to flavors `decisions`,
both coding-agent modes `disabled` and, since Phase 4, `systemone_mode: auto` (it was `passthrough`; `auto` passes System One through for a `decision: yes` model). What an operator must
know of the **Engine listener**: a model must be granted under
`listeners[].apis.systemone.models`, or the listing omits it and a request is a 404
(`systemone_not_published`, recorded by the probe as `no`, as for any 404); the application's
API key is the listener's `api_keys` entry, sent as a Bearer; and the listener applies a
**30 s default deadline**, answering `504 systemone_deadline_exceeded`, unless the client sends
`options.deadline_ms`. The gateway changes none of it: the application's own `timeout_ms`
defaults to 600000 ms, but the listener's deadline is the shorter bound.

**11. Modes and the System One route (Phase 4, [ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373)).** `systemone_mode` is
`auto` | `passthrough` | `translate` | `emulate` | `disabled` (§6; `emulate` since [ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380) part 2), on applications and `server_agent` runtime specs, with the same effective-value rule
as `decisions_mode` (a resolved spec over its application). **New** application and spec rows of every type default to `auto`; an
existing row keeps the `passthrough` it stored, so the change **needs no migration**
(the `systemone_mode` column is plain text), and the route-aware candidate filter below keeps such a row's routing
what it was in Phase 1 for an ordinary application. The route is settled after the resolve, as for `/v1/decisions`, by one pure
function, `routing.EffectiveSystemOneRoute(kind, mode, decision, decisionOpenAI)` (`kind` is the effective upstream kind, as
for `EffectiveDecisionsRoute`; a blank mode behaves as `auto`):

| Effective mode | Route taken | Needs | Without it |
|---|---|---|---|
| `disabled` | none | none | `404 systemone.endpoint_disabled` |
| `passthrough` | passthrough to the upstream's `/v1/systemone` | `decision: yes` | `404 routing.model_not_capable` |
| `translate` | translate: the OpenAI Decisions body goes to the upstream's `/v1/decisions` | `decision_openai: yes` on a passthrough-capable kind | `404 routing.model_not_capable` |
| `auto` (or blank) | **passthrough** when `decision: yes`, else **translate** when `decision_openai: yes` on a capable kind | either | `404 routing.model_not_capable` |
| `emulate` | emulation on the mapping's chat model (§3.10 item 14) | no verdict; a `routing.DecisionEmulationCapableKind` and a token with `decisions_emulation` | `404 routing.model_not_capable` |

`emulate` (`routing.EndpointModeEmulate`) is a **stored** mode since [ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380) part 2: `EffectiveSystemOneRoute` answers
`(emulate, DecisionEmulationCapableKind(kind))` with the verdicts ignored, and stays token-free; the token gate is the candidate filter's
and the listings' (below), rechecked after the resolve (`settleSelfHostedEmulation`). `auto` never picks it. The resolver also sets it, as a
route value, on the target of an emulating OpenAI subscription account (item 15), which the handler takes as it is without reading verdicts.

`routing.DecisionsPassthroughCapableKind` (false for `llama_cpp`, `vllm_sr` and `strata`, §3.10 item 11) is the
"has an OpenAI `/v1/decisions`" test, so for those two kinds a `decision_openai` verdict is ignored (a stale or manual `yes`
never sends a translated body to an upstream that cannot parse it). `translate` is therefore **refused at save** for them:
`400 application.systemone_translate_unsupported` (the request set `systemone_mode`, on create or on an update
that sends `type`), `409 application.systemone_translate_conflict` (the incapable type is the stored one),
`400 runtime_spec.systemone_translate_unsupported` (a runtime spec of that effective type); a stored `translate` is
reset to `auto` when an application is retyped to one of them. `emulate` has guards of its own, for a kind that is not
`DecisionEmulationCapableKind`: `400 application.decision_emulation_unsupported`, `409 application.decision_emulation_conflict` and
`400 runtime_spec.decision_emulation_unsupported` (§6).

**The candidate filter is route-aware for an ordinary application.** `[any_decision]` admits a mapping with either verdict,
but an ordinary application's mode is its own, so the resolver's capability filter (`filterCapable`, through
`candidateCapable`; the session-pin check, the server-override filter and the group walk share it) also requires the
route: on `/v1/systemone` `routing.EffectiveSystemOneRoute` over the application's `systemone_mode`, on `/v1/decisions`
`routing.EffectiveDecisionsRoute` over its `decisions_mode`, each over the mapping's two verdicts (`decisionRouteServes`).
A mapping on an application with the stored `passthrough` and only a `decision_openai` verdict is therefore no `/v1/systemone`
candidate, and a sibling with a `decision` verdict is chosen, as Phase 1's `[decision]` gate chose it; a name whose
candidates all lack a route is `404 routing.model_not_capable`. **An `emulate` mode** (the candidate's effective one) needs
no verdict: `candidateCapable` keeps the candidate iff the token has `decisions_emulation`, the effective kind is
`DecisionEmulationCapableKind` and the rows satisfy every required capability other than `any_decision`; a token without the
opt-in never gets it, so a native sibling of the name serves the request. A `server_agent` candidate of a decision request has its
runtime spec read at candidacy (`decisionFieldsFor`, `store.RuntimeSpecByMapping`; a failing read refuses as a failing capability read
does), so the spec's effective kind and modes decide the emulate case before the resolve; for any other spec mode it keeps the plain
`any_decision` check and the post-resolve route decides. The handler takes the route from `systemOneRoute`
(`settleDecisionRoute`, shared with `decisionsRoute`: it reads the verdicts, applies the route function with the
effective kind, and answers a disabled endpoint `404 systemone.endpoint_disabled` and a missing route `404
routing.model_not_capable`; each refusal is recorded as a usage row that carries the resolved target's server, route and `provider_path`, see §3.10 item 3); the route is stored on
the handler's copy of the target's `SystemOneMode`, which `upstreamPath` and the row's `provider_path` read. As on
`/v1/decisions`, the check **does not re-select another candidate** (§3.10 item 3); after the route-aware filter only a
`server_agent` target can reach it without a route. Every listing surface judges by the same route, not by
the verdict alone: the per-model fold behind `ModelDTO.Decision` and the `decisions` flavor, `GET /v1/systemone/models`, the
`/v1/systemone` unknown-model redirect, and the portal's mapping DTO, which carries
`systemone_route` (`"passthrough"`, `"translate"`, `"emulate"`, `"disabled"`, or `""` when the effective flavors do not list `decisions` or no route exists; `"emulate"` is token-free),
`decisions_route`'s twin. **The unknown-model redirect hint is route-aware** (`anyDecisionFlagsByName`, which
`ModelOffering.Capable` reads for both decision endpoints): besides a verdict and the decisions flavor half, every mapping of a name must have a route for the
endpoint asked, `routing.DecisionRouteExists(requestFlavor, kind, systemone_mode, decisions_mode, decision, decision_openai)`, the rule the resolver's candidate
filter (`decisionRouteServes`) shares, plus the token gate for an `emulate` endpoint mode (`anyDecisionFlagsByName(..., requestFlavor,
emulationAllowed)`: no verdict, but the opt-in and a capable kind). An ordinary mapping is judged by its own modes, a `server_agent` mapping by its runtime spec's effective kind and
modes (the portal knows the spec where the resolver does not until after the resolve), so the hint names only a model the resolver would accept; vendor
candidates are unchanged. The verdict-free half, `routing.MappingServesDecisionEndpoint`, asks the route with both verdicts assumed `yes`,
so a disabled mode, a `translate` row on a kind with no `/v1/decisions`, and an `emulate` mode on a kind that cannot emulate are not
"served"; an `emulate` route counts only with `emulationAllowed` (the token's `decisions_emulation`; a listing without a token passes
`false`). It judges both endpoints by the **effective kind** (`EffectiveSpecFields.Kind`: the spec type of a `server_agent` mapping with
a spec, else the application type), the kind the post-resolve route reads. A gone instance re-runs the whole path
(`relayAgain`), route and translation included.

**12. The reverse translator: System One to OpenAI Decisions (matrix B).** On the translate route
`compat.TranslateSystemOneRequest(raw, upstreamModel)` (`internal/compat/decisions_reverse.go`) builds the OpenAI Decisions body and a
`SystemOneAnswerTable` (per question, in request order: the System One key, the type, the choice keys, the level labels), the body goes
to `{endpoint}/v1/decisions` with the mapping's upstream model, and `compat.TranslateOpenAIDecisionsResponse` turns the answer back
(`reverseDecisionsRewrite`). Like matrix A it is pure and **refuses what OpenAI Decisions cannot express rather than guessing**: a refusal is a
`400` with the translator's own code before any upstream call, recorded like the other gateway refusals. The translated route always takes the
buffered answer path (§3.10 item 7). Matrix B, as shipped:

Request side (System One to OpenAI Decisions):

| System One | OpenAI Decisions |
|---|---|
| `model` | `model`: the mapping's own upstream model name |
| `state` string, no images | `input` string |
| `state` string with `images` | `input`: **one** user message (`type:"message"`, `role:"user"`) whose content is an `input_text` part with the state, then one `input_image` part per image, in order |
| `state` object, or array of objects | `input`: one user message whose content is an `input_json` part carrying the value as is, then the `input_image` parts |
| `images[]` strings | `input_image` parts with `image_url` set to the string (any URL; the gateway fetches nothing). An absent, `null` or `[]` value is no images |
| `questions` object | `questions` array in the object's **key order** (hand-decoded, never a Go map) |
| a question's key | `name` |
| `noul` | `predicate`; the present `criteria.true` / `criteria.false` descriptions are **folded into `instructions`** (emulated): the instructions, then a blank line and `Answer yes if: <true>`, then a blank line and `Answer no if: <false>`. A `null` description adds nothing |
| `choice`, `criteria {option: description or null}` | `choice` with `choices[{value: option, description}]` in key order; a `null` description is left out |
| `score`, `criteria [level, ...]` | `score` with `levels[{label}]` in order; a number is accepted as its literal text (System One `str()`s its items) |
| `instructions` (a question's, a string or absent) | `instructions`; absent is `""` |
| any other question `type` | **refused** `400 systemone.question_type_unsupported` (only `noul`, `choice` and `score` are mapped) |
| a top-level `instructions`, `assets`, `audio`, `videos`, `roles`, `options`, `preset`, `states`, `joint`, `chat_template_kwargs`, `cache_salt`, `priority` that is present with a value other than its default | **refused** `400 systemone.field_unsupported`: OpenAI Decisions has no counterpart. A **default value counts as absent** and is dropped: `null` for every field; `false`, a zero number (`0`, `0.0` and `-0` alike; a literal that is zero only by underflow, such as `1e-400`, is not zero and is refused), `[]` and `{}` for `joint`, `priority`, `assets`, `audio`, `videos`, `options`, `states`, `roles` and `chat_template_kwargs`; `""` for `cache_salt` and the top-level `instructions`. `preset` has no default other than `null` |
| `request_id` | dropped silently whatever its value (a correlation id; emulated) |
| a missing, `null` or scalar `state` other than a string; a `state` array with a non-object element; an `images` value that is not an array of strings, or an entry that is `null` or `""`; a duplicate question key; a `null` or non-object question; instructions that are not a string; `noul` criteria that are not an object of `true`/`false` keys (an extra key, a duplicate key, or a description that is neither a string nor `null`); `choice` criteria that are not a non-empty object (a duplicate option, a bad description); `score` criteria that are not a non-empty array of strings or numbers | **refused** `400 systemone.field_unsupported` with a message naming the question |
| any other top-level field (`stream`, a missing model and a missing or empty `questions` object are refused earlier, item 2) | dropped (emulated; not relayed) |

Response side (OpenAI Decisions to System One):

| OpenAI Decisions | System One |
|---|---|
| `answers[]` | `answers{}` keyed by question key in **request order**. An answer is matched **by `name` first**; one the name does not find is taken **by position** when the answer there is unnamed or carries a name no question owns |
| `predicate` `{probability}` | `{type:"noul", noul: p, probabilities:{yes: p, no: 1-p}, confidence: max(p, 1-p)}`; `probability` must lie in [0, 1]. The computed `no` and `confidence` are **rounded to 12 decimals** (`1 - 0.8` would otherwise print as `0.19999999999999996`) |
| `choice`, `probabilities[{value, probability}]` | `{type:"choice", choice, probabilities{option: p}, confidence}`; `choice` and every `value` must be one of the asked options (the empty string is a present key, distinct from an absent one); `confidence` is the upstream's when it sends one, else the largest probability |
| `score`, `probabilities[{value: i, probability}]` | `{type:"score", score, legend{"0": label, ...}, probabilities{"i": p}, confidence}`; the legend is built from the **asked** levels (index = position, zero-based); a value must be an integral JSON number (`1` and `1.0` both name level 1; a string or a fraction is not a level) in range |
| a `refusal` answer | the whole request is a **`422 systemone.refused`** naming every refused key (below) |
| a wrong `type`, a missing answer, a missing probability or score, a chosen option or level that was not asked, an answer that is not an object, a body with no `answers` array or that is not JSON | `502 systemone.upstream_error` with a message naming the question; nothing is relayed |
| `usage` | `{input_tokens, output_tokens}`; the cached and cache-write token counts are **not** shown to the client but are recorded (item 9 of §3.10) |
| `model` | the **client's** requested name |
| `id`, `object`, `created`, `diagnostics` and every other field | dropped (emulated) |

**A refusal takes precedence over a malformed sibling.** OpenAI Decisions can refuse a question (a `refusal` answer in place of a verdict), which
System One cannot represent. If any answer is a refusal, the gateway answers `422` with
`{"error":{"code":"systemone.refused","message":"the upstream refused to answer: <keys>","type":"upstream_error"}}`, even when another answer is missing or
malformed (the first non-refusal problem is reported only when nothing was refused). The row is recorded as a failed relay with the **tokens the
upstream reported** (it answered, and is paid for). A missing answer or an unusable body is the gateway's own `502 systemone.upstream_error`
(no tokens). A non-2xx upstream answer becomes the gateway envelope under the **upstream's status**:
`{"error":{"code":"systemone.upstream_error","message":"the OpenAI Decisions upstream answered <status>: <upstream message>","type":"upstream_error"}}`,
the message read from an OpenAI error object or FastAPI's `detail`, as in §3.10 item 6; a `501` adds `the model does not answer OpenAI Decisions
on this upstream`. A token with `decisions_confidence_normalize` has its confidences recomputed after the translation, in the System One shape
(§3.10 item 8).

**13. OpenAI api-key vendor accounts serve this endpoint ([ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373)).** A decision model of an OpenAI **api-key** vendor account
(`routing.IsOpenAIDecisionModel`, a fixed allowlist, today `gpt-6-luna`; the ChatGPT subscription has no Decisions endpoint, its opt-in
emulation is item 15) is reachable by name
through both decision endpoints without an application, a mapping or a probe. The resolver's vendor path admits exactly the derived `[any_decision]` list
on the decisions flavor and considers only those accounts and rows; the target carries `decisions` in its flavors, `DecisionsMode: passthrough` and
`SystemOneMode: translate`, and its verdicts are **synthesized** (`decision: no`, `decision_openai: yes`, no store read, `decisionVerdicts`), so
`/v1/decisions` passes through to `https://api.openai.com/v1/decisions` and `/v1/systemone` is **translated** to it with the matrix above, both
authenticated with the account's sealed key as `Authorization: Bearer`. The usage row carries the serving account and the cached tokens; its cost is 0
(no per-model pricing). §11 per-token vendor access and the model prefix are unchanged. The account side is
[External Vendor Accounts §4.2](external-vendor-accounts.md#42-openai) (*Api-key Decisions*) and §6.

**14. Checked against the sources, not yet live (Phase 4).** The reverse translation was built from the openai-python v3.49.0 SDK types and OpenAI's
public Decisions API reference and guide. **Not verified:** a real OpenAI api-key account with `gpt-6-luna` through both `/v1/decisions` and `/v1/systemone`; the official SDK
against the vendor route; OpenAI's real error envelope on `/v1/decisions`; whether the api-key `/v1/models` lists `gpt-6-luna` (a refresh keeps the row either way); and
the zero-based score index the response translation assumes for a `score` answer's `probabilities[].value`.

**15. The emulated route on `/v1/systemone` ([ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380)).** A token with `decisions_emulation` routed to an OpenAI
subscription account with `decision_emulation` for `gpt-6-luna` takes the emulated route of §3.10 item 13; on this endpoint
`relaySystemOneEmulation` wraps it in matrix B. `systemOneRoute` sets `SystemOneMode` to `emulate` on a `Target.DecisionEmulated`
target without reading verdicts; `compat.TranslateSystemOneRequest` turns the body into OpenAI Decisions (its refusals unchanged,
`400 systemone.question_type_unsupported` / `systemone.field_unsupported`), the emulator builds and reads the call on that body, and
`compat.TranslateOpenAIDecisionsResponse` turns the emulated answer back (item 12's response side; a predicate answer gets its computed
`no` and `confidence`). The emulator's own input rules then apply to the translated body, so an image URL that is neither `data:` nor
`http(s)` is refused with **`400 decisions.input_unsupported`**, a `decisions.*` code on this endpoint. An answer that cannot be read
or translated back is `502 systemone.upstream_error`; a provider error keeps the chat path's status, and its generic
`provider.unavailable` becomes `systemone.upstream_error`. Every answer once the route settled carries `X-OP-Decision-Emulated: chat`,
and every row `decision_emulated`. `GET /v1/systemone/models` lists the model for an opted-in token only (item 5). A self-hosted
mapping whose effective `systemone_mode` is `emulate` takes the same relay (§3.10 item 14): `systemOneRoute` settles `emulate` and
`settleSelfHostedEmulation` marks the target's copy `DecisionEmulated`.

### 3.10 OpenAI Decisions

`POST /v1/decisions` and `POST /openai/v1/decisions` (`handleOpenAIDecisions`,
`internal/gateway/decisions_handler.go`) serve **OpenAI's Decisions API**:
`{model, input, questions}` in, `{answers, model, usage}` out, one verdict per question, no
streaming ([ADR-098](../09-architecture-decisions.md#adr-098--openai-decisions-a-request-flavor-decision-modes-a-probe-written-decision_openai-capability-and-a-system-one-translator-phase-2-of-373),
Phase 2 of issue #373). It is the second decision endpoint beside System One (§3.9) and
shares its gate, its body cap and its relay, but unlike System One it has a real **translate**
path: a model that only speaks System One answers it through a request and response
translation (`internal/compat/decisions.go`), and a model that speaks the OpenAI shape
natively (vLLM) gets the client's body passed through. Which one a request takes is the
**decisions mode** and the mapping's two verdicts (item 3). What it decides:

**1. Auth, validation and the body cap.** Bearer only, as §3.9: `requireAnyScope` accepts
`gateway:use` or a service token's `llm:invoke`, never a session cookie or the internal
loopback; the `/openai` alias exists (OpenAI clients speak this shape). The body is read
under the **same** `OP_AI_GATEWAY_MAX_DECISIONS_BODY_BYTES` (default 32 MiB; `413
request.body_too_large`), which also bounds the answer the gateway buffers (item 7).
`validateDecisionsRequest` answers a gateway 400 before the preflight: a non-blank string
`model` (`decisions.model_required`), a **non-empty JSON array** `questions`
(`decisions.questions_required`; System One's object form is refused here), and no
streaming (`decisions.stream_unsupported`: `stream` absent, `null` or `false` is accepted).
`input` and the questions' contents are the translator's or the upstream's business.

**2. The flavor and the gate.** The request carries the **fine** flavor `openai_decisions`
(`routing.APIFlavorOpenAIDecisions`, request side only, never stored), which
`NormalizeAPIFlavor` folds onto the coarse `decisions`, so candidacy admits exactly the
applications that declare `decisions` (one opt-in per application, as §3.9 item 6). The
capability requirement is the **derived** `any_decision`
(`decisionsInferenceShape`): satisfied when the mapping has `(decision, yes)` **or**
`(decision_openai, yes)`; it is never a row name, and an operator row of that name is
refused (`mapping.capability_reserved`, the refusal a reserved verdict draws). Like System One's list (§3.9 item 3), it is the **one** capability list the vendor-account path admits
([ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373)): an OpenAI api-key account's decision model answers it by passthrough (§3.9 item 13), and, with both opt-ins, an OpenAI subscription account's chat model answers it by
emulation (item 13). For a `server_agent` candidate `any_decision` is all the pre-resolve gate knows unless its runtime spec's
mode for the endpoint is `emulate` (the spec is read at candidacy for a decision request, item 14): which other route a request needs
is settled once a target is chosen; for an ordinary application the filter also requires the route under the application's own mode
(item 3). An `emulate` endpoint mode replaces `any_decision` with the token's `decisions_emulation` and a capable kind (item 14). A name no application that declares `decisions` offers is `404
routing.no_model_route`; a model with neither verdict (an unprobed one included) is `404
routing.model_not_capable`; a session pin and a token's server override are held to the
same gate as for System One (§3.9 item 3).

**3. Modes and the effective route.** Each application and each `server_agent` runtime spec
carries `decisions_mode` (`auto` | `translate` | `passthrough` | `emulate` | `disabled`, default `auto`)
for this endpoint and `systemone_mode` (`auto` | `passthrough` | `translate` | `emulate` | `disabled`; default `passthrough` in Phase 2,
**`auto` for new rows since Phase 4**, §3.9 item 11) for `/v1/systemone` (§6). The mode half of the effective-served rule is applied in two
places, because the mode and the verdicts are only known together after the resolve:

- **Candidacy.** `applicationServesEndpoint` removes an **ordinary** application whose
  mode for the request's flavor is `disabled` (`openai_decisions` reads `decisions_mode`,
  the coarse `decisions` of `/v1/systemone` reads `systemone_mode`), so another
  application serving the model still gets the request, and a model with no other route is
  `404 routing.no_model_route`. A `server_agent` application is never removed there: its
  resolved runtime spec is the authority.
- **After the resolve.** `resolveDecisionsTarget` applies the flavor half
  (`targetServesFlavor`, else `404 routing.no_model_route`), and `decisionsRoute` hands the
  target's effective `decisions_mode` and the mapping's two verdicts to
  `routing.EffectiveDecisionsRoute` (with the effective kind: for `llama_cpp`, `vllm_sr` and `strata`, which have no native `/v1/decisions` route, a `decision_openai` verdict is ignored, so `auto` translates and a stale forced `passthrough` is `404 routing.model_not_capable`):

| Effective mode | Route taken | Needs | Without it |
|---|---|---|---|
| `disabled` | none | none | `404 decisions.endpoint_disabled` |
| `auto` (or blank) | **passthrough** when `decision_openai: yes`, else **translate** when `decision: yes` | either | `404 routing.model_not_capable` |
| `translate` | translate | `decision: yes` | `404 routing.model_not_capable` |
| `passthrough` | passthrough | `decision_openai: yes` | `404 routing.model_not_capable` |
| `emulate` | emulation on the mapping's chat model (item 14) | no verdict; a `routing.DecisionEmulationCapableKind` and a token with `decisions_emulation` | `404 routing.model_not_capable` |

  `emulate` is a stored mode since [ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380) part 2 (item 14): `EffectiveDecisionsRoute` answers
  `(emulate, DecisionEmulationCapableKind(kind))` with the verdicts ignored, `auto` never picks it, and the token gate is applied at
  candidacy and rechecked after the resolve (`settleSelfHostedEmulation`). An emulating OpenAI subscription account's target carries
  it as a route value only (item 13).

  `systemone.endpoint_disabled` (`404`) is the System One twin, answered by
  `relaySystemOne` for a resolved `server_agent` target whose spec disables System One;
  for an ordinary application the disabled mode already removed it at candidacy. Every
  refusal here is recorded as a usage row (see *Refusal rows* below).

  **For an ordinary application the candidate filter applies the route already**
  ([ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373),
  §3.9 item 11): its mode is its own, so a forced mode that lacks its verdict makes the
  mapping no candidate, and another application serving the name gets the request.
  **The post-resolve check does not re-select another candidate**, and only a
  `server_agent` target, whose mode lives on its runtime spec and is unknown before the
  resolve, can reach it without a route: when one model name is served by two such
  applications and a *forced* spec mode lacks its verdict on the one the resolver picked,
  the request is answered `404 routing.model_not_capable` although the other application
  could have served it, and a later request may land on the other one: an intermittent 404
  that is an operator configuration issue (set the same mode on both, or use `auto`).

  **Refusal rows.** A decision request refused **after** the target is resolved records that
  target on its usage row (server, route and `provider_path`; still no tokens and no upstream
  call): a `*.endpoint_disabled` from a `server_agent` spec, the post-resolve
  `routing.model_not_capable`, the flavor-mismatch `routing.no_model_route` (the resolved
  target's effective flavors exclude the decision endpoint), a translator refusal
  (`decisions.input_unsupported`, `decisions.question_invalid`, `systemone.field_unsupported`,
  ...) and a failed verdict read, so Activity shows which server's configuration refused. On a
  refusal that fires before the route settles, `provider_path` is the path `upstreamPath`
  derives from the target's unsettled mode, and no upstream call was made. A refusal
  **before** the resolve (the resolver's own routing errors) keeps an empty target.

  The route taken is visible on the usage row's `provider_path`: `/v1/systemone` for a
  translate, `/v1/decisions` for a passthrough, the chat path for the emulated route (`/responses` for item 13's subscription,
  `/v1/chat/completions` or Ollama's `/api/chat` for item 14; `upstreamPath` answers the route the
  handler stored on its copy of the target's `DecisionsMode`). There is no usage column
  for the mode. A gone instance re-runs the whole path (`relayAgain`) as on the other
  native relays, the route and the translation included.

**4. Passthrough.** The client's body is relayed through `proxyNative` to the upstream's
`/v1/decisions` with `model` rewritten to the mapping's own name (value for value, as
§3.9 item 3). The upstream's status and body come back verbatim, a non-2xx included
(recorded `upstream.<status>`), and the answer streams back through the same copier as every
native relay, **unless the token opted into confidence normalization** (item 6).

**5. Translate.** `compat.TranslateDecisionsRequest(raw, upstreamModel)` builds a System
One body and a `DecisionsAnswerTable` (per question: the System One key, the original name,
the type, the typed choice values with their keys, the original level labels); the body goes
to the upstream's `/v1/systemone` and `compat.TranslateSystemOneResponse` turns the answer
back. The translator is pure (no I/O) and **refuses what System One cannot express rather
than guessing**; a refusal is a `400` before any upstream call, recorded like the other
gateway refusals. The mapping is matrix A, as shipped.

Request side (OpenAI to System One):

| OpenAI | System One |
|---|---|
| `model` | `model`: the mapping's own name |
| `input` string | `state` string (`""` is accepted) |
| `input` items: `type:"message"` (or no `type`) with `role:"user"`, content a string or parts | `state`: text parts and string contents joined with a blank line (`"\n\n"`) in order (emulated when more than one) |
| `input_json` part | kept as a JSON value: a lone `input_json` becomes `state` itself; mixed with text it makes `state` an **array of the pieces in order** (text pieces as strings) (emulated) |
| `input_image` part with a `data:` `image_url` | `images[]` in order, `detail` dropped |
| `input_image` with any other URL, or a `file_id` | **refused** `decisions.input_unsupported`: the gateway fetches no image |
| roles `developer`, `system`, `assistant`; item types other than `message`; an `input` that is neither string nor array; an `input_text` part without `text` (`an input_text part has no text`, also in `instructions` parts), an `input_json` part without `data`, any other part type | **refused** `decisions.input_unsupported` |
| an `input` array that is empty, or whose messages carry no parts at all (empty `content` arrays; no text or JSON piece, no image) | **refused** `decisions.input_unsupported`, `input carries no content`; `input: ""` is not refused, and a message with empty-string `content` still yields a (blank) piece |
| `prompt_cache_key`, `prompt_cache_options`, `prompt_cache_breakpoint`, `safety_identifier`, any other top-level field | dropped (emulated; tolerated, not relayed) |
| `questions[i]` order | the System One `questions` object **written in request order** (hand-built JSON, never a Go map) |
| `questions[i].name` | the key; a missing or `null` name, or `""`, becomes `q<i>` (zero-based); a key already used gets `-<n>` (n from 2) until unique. The **original** name is restored on the answer: absent or `null` stays `null`, `""` stays `""` |
| `predicate` | `noul`, no `criteria` |
| `choice` with `choices[{value, description}]` | `choice` with `criteria {key: description or null}`; the key is the string value, or `"true"`/`"false"` for a boolean value; an empty or absent description is `null`; a description that is not a string is refused (`choice N description must be a string`) |
| `score` with `levels[{label, description}]` | `score` with `criteria [..]` in level order; a level **with** a description is sent as `"label: description"` (emulated) |
| `instructions` string, or an array of `input_text` parts | `instructions`, parts joined with a blank line |
| `instructions` parts of any other type | **refused** `decisions.input_unsupported` |
| an unknown question `type`, a choice question with no choices, a score question with no levels, a choice or level that is not an object (a level without a `label`), a choice `value` that is neither string nor boolean or is the empty string `""`, a choice `description` that is not a string, a `name` that is not a string, malformed instructions, two choices that map to one key (`"true"` and `true`) | **refused** `decisions.question_invalid` |
| the OpenAI limits (400 questions, 255 choices, 10 levels) | not pre-validated; the upstream's own 400 comes back through the error rule below |

Response side (System One to OpenAI):

| System One | OpenAI |
|---|---|
| `answers{}` | `answers[]` in **request order**, each with the original `name` |
| `noul` | `{type:"predicate", name, probability}` |
| `choice`, `probabilities` | `{type:"choice", name, choice, confidence, probabilities:[{value, probability}]}`: `choice` and every `value` are the **original typed** value (a boolean round-trips as a boolean) in the request's choice order; `probabilities` is accepted as a map by key or an array of numbers or of `{value\|name, probability}`; an entry the upstream left out is `0` |
| `score`, `probabilities` | `{type:"score", name, score, confidence, probabilities:[{value:i, label, probability}]}` for each level `i`; `label` is the **original label** (never the folded `"label: description"`); `probabilities` as above, keyed by the index string for a map |
| `confidence` absent | `0` (the SDK requires the field) (emulated) |
| an answer **without** a `type` | accepted as the asked type (a System One server may omit it) |
| an answer whose `type` differs from the asked one, a missing answer, a missing `noul` or `score` number, a chosen option that was not asked, an answer object that is not JSON | the whole translation fails: `502 decisions.upstream_error` with a message naming the question; nothing is relayed and the row records the failure with no tokens |
| `usage{input_tokens, output_tokens}` | `{input_tokens, input_tokens_details{cached_tokens:0, cache_write_tokens:0}, output_tokens, output_tokens_details{reasoning_tokens:0}, total_tokens}`: the details are **zero-filled** (System One reports none); a missing usage object is all zeros |
| `model` | the **client's** requested name |
| `id`, `object`, `created`, `legend`, `diagnostics`, `joint`, `meta` | dropped (emulated) |
| a refusal | never produced: System One has none, and an upstream error stays an error |

**6. Errors on the translate route.** A translated request's non-2xx System One answer
becomes the gateway's own envelope under the **upstream's status**:
`{"error":{"code":"decisions.upstream_error","message":"the System One upstream answered <status>: <upstream message>","type":"upstream_error"}}`,
the upstream's message extracted from an OpenAI error object (`error.message`) or FastAPI's
`detail` (a string, or a validation list joined with `; `); a `501` adds guidance that the
model does not answer System One decisions on this upstream (both vLLM decision endpoints
answer `501` for a model without a read strategy). A **passthrough** non-2xx is relayed
verbatim; the gateway maps no upstream error to a refusal or to another status. The
gateway's own `502`, `decisions.upstream_error` (`systemone.upstream_error` on
`/v1/systemone`), is for an answer it cannot relay at all: over the buffer bound (the
body cap above), broken off, or untranslatable.

**7. The buffered answer path.** A decisions answer that must be rewritten is read whole,
under `decisionsBodyLimit()` through `io.LimitReader(limit+1)` (`relayDecisionsResponse`),
decided, then written with its `Content-Length` and recorded once, the capture holding the
bytes the client received. This is the one exception to the relay's streaming copier (a
decision never streams, so no stream watchdog is armed; the total timeout bounds the
read), and the memory it costs is that bound per in-flight request, paid **only** by a
translated request and by a token that opted into normalization (item 8). Every other
decisions relay stays on the copier byte for byte.

**8. Confidence normalization.** The per-token flag `decisions_confidence_normalize`
(`api_tokens`, migration 108; default off; writable on create and update of a portal token
and on create of a service token; **ungated**: no admin scope needed, unlike
`claude_effort_compatibility`) makes the gateway recompute `confidence` on both decision
endpoints and in **every** mode, so a client gets one comparable figure whatever the model reports. `compat.NormalizeDecisionsConfidence` sets
`confidence = max(p) / Σp` over the answer's `probabilities` for every **choice** and
**score** answer that carries a `type` and parseable probabilities with a positive sum;
predicate answers, answers without usable probabilities and every other field are left
value for value. It reads the OpenAI shape (`answers` an array) on `/v1/decisions`, the
System One shape (`answers` an object) on `/v1/systemone`, on the translate route after
the translation. On a **passthrough** `/v1/decisions` relay and on `/v1/systemone`, only an opted-in token takes the buffered path (item 7; a translated `/v1/decisions` request is always buffered, whatever the token); a **2xx body
that is not JSON is relayed unchanged** under the upstream's `Content-Type`, and a
non-2xx is relayed as the copier would. A JSON body the normalization left byte for byte
(nothing to recompute) also keeps the upstream's `Content-Type`; only a rewritten body is
sent as `application/json`.

**9. Usage.** The call is token-metered. A translated call records the System One tokens
(`usage.input_tokens`/`output_tokens`) read before the translation; a malformed `usage`
(not an object, or counts that are not integers) records zero tokens and does not fail the
answer set. A passthrough call reads the Responses-shaped `usage` of the answer: by
`mergePassthroughUsage` (for the `openai_decisions` flavor) on the streaming copier, and by
`compat.ParseDecisionsUsage` on the buffered path (item 8), and lifts
`input_tokens_details.cached_tokens` and `input_tokens_details.cache_write_tokens` into
the row's cached and cache-write columns (`input_tokens` includes both subsets, as in
OpenAI's Responses, and `recordUsage` splits them). The route is `provider_path` (item 3).
The request body is not a session signal: its `prompt_cache_key` is a cache hint, not a
conversation, so `endpointDecisions` has no session extraction and no affinity pin, as
System One.

**10. The `decision_openai` probe.** The same detached health pass as §3.9 item 7 asks a
second question of a narrower set of mappings. `openAIDecisionsInScope`
(`cmd/gateway/app_health.go`) admits an **external `vllm` application** and a
`server_agent` mapping whose runtime spec type is `vllm` or `custom` (a `server_agent`
mapping with **no** spec is not probed, and no other application type ever receives the
request). `provider.DecisionsProber` / `probeOpenAIDecisions`
(`internal/provider/decisions_probe.go`) sends one `POST {endpoint}/v1/decisions` with the
exact body

```json
{"model":"<app_model_name>","input":"ok","questions":[{"type":"predicate","name":"probe","instructions":"Is the input non-empty?"}]}
```

(the question's `name` is a string because vLLM rejects `null`). The verdict rules are
System One's: a 2xx whose `answers` is a non-empty array with an object first is
`decision_openai: yes`; a `404` or `501` is `no`, except the agent router's own `runtime.*`
404 (no verdict); a `400`, `405` or `422` is a refusal that backs off with the doubling
window; everything else is no verdict. It keeps **separate** settled and back-off state
(`decisionsSettled`, `decisionsBackoff`, `decisionsRefusals`, key
`decisions:<mapping>:<identity>`) from the System One probe, so one settling does not
suppress the other; it is **loaded-only** for an agent mapping, asked at most once per
settled identity, with its own **30 s** timeout, and **unmetered** (no usage row, no
capture). Its rows carry the source `decisions_probe` (`routing.CapabilitySourceDecisionsProbe`,
rank 1, the same as `systemone_probe`): an operator's manual `yes` outranks it, `(decision_openai, no)` is
reserved from manual edits so the probe alone states a `no`, and an agent may not report
the name. `decision` and `decision_openai` are **orthogonal**: a model may answer either,
both or neither.

**11. vllm-sr serves only System One, so its modes never pass through
([ADR-099](../09-architecture-decisions.md#adr-099--vllm-semantic-router-an-engine-mode-application-type-and-an-agent-launched-vllm-srun-runtime-spec-type-the-gateway-warns-on-an-unsupported-api_version-and-never-refuses-phase-3-of-373)).** vllm-sr's `/v1/decisions` is the router's alias of its System One
endpoint (the body is System One's, not OpenAI's), so a passthrough would hand an OpenAI
client a System One answer. `routing.DecisionsPassthroughCapableKind` is therefore false
for `vllm_sr` exactly as for `llama_cpp`, and the save refuses `passthrough` for both (§6: the three refusal codes, and a
stored `passthrough` is reset to `auto` when an application is retyped to `vllm_sr`), and the
`decision_openai` probe never targets it (`openAIDecisionsInScope` admits `vllm` applications
and `vllm`/`custom` specs only), while the System One probe does. The route settles on the **effective kind** too:
`routing.EffectiveDecisionsRoute(kind, mode, decision, decisionOpenAI)` ignores a
`decision_openai` verdict for an incapable kind (a manual `yes`, or one left from a retype), so
`auto` translates when `decision: yes` (else `404 routing.model_not_capable`), and a stale forced
`passthrough` is `404 routing.model_not_capable` rather than sent to an upstream that cannot parse
it. The handler (`Target.EffectiveKind`) and the portal's `decisions_route` share the function, so
they cannot disagree. The same rule closes the gap that existed for `llama_cpp` since Phase 2. The
pre-resolve `any_decision` gate reads it too: the resolver's candidate filter does not count a
`decision_openai` verdict for an incapable application type (`capabilityRowsForKind`), so such a
candidate is not selected only to be refused, and cannot win over a servable candidate of the same
name; the portal's `decision_openai` flag and `any_decision` offering fold do the same on the
effective kind, the spec type included. A `server_agent` candidate's spec type is not known before
the resolve, so there only the post-resolve refusal applies (the probe never writes the verdict for
those spec types; a manual `yes` or a row left from a retype can still reach it). An Engine listener answers a model it does not grant with `404
systemone_not_published`, which the System One probe records as `decision: no`; if the operator grants
the model later, clear the verdict in the portal (or restart the gateway) so it is probed again. The 5.0 runtime
changed its `/v1/systemone` error envelope: it carries `detail` (a string, or a list on a 422)
plus flat `code`/`question`/`reason` fields, has **no `error` key**, and uses `529` for overload.
The translate error normalizer of item 6 already reads `detail` in both shapes and relays the
upstream's status, so a `422 question_failed` (a test pins the flat 5.0 body) and a `529`
(a test pins the status, with an `{error:{...}}` body, not the flat envelope) surface as
`decisions.upstream_error` under their own status; a `501` never comes from vllm-sr (an unsupported question
type is a 422). Nothing here is a gateway code path of its own.

**12. Checked against the sources, not yet live.** The wire contract was read off the
openai-python v3.49.0 SDK types and the vLLM v0.33.0 sources (vLLM answers a model without a read strategy with a `501` on both of its decision routes). **Not verified against a running model:** a live translate run against a real
System One model (the score index base in particular), a vLLM Qwen3 passthrough, and the
official OpenAI SDK against either route; those remain operator steps. The vllm-sr contract was read off
`vllm-project/semantic-router@4ec449f358ce7805228fb341bdc55ea5211707fd` (runtime api_version 5.0.0, 2026-11-12);
**not verified against a running instance:** an Engine-mode router end to end (discovery, health, the
`/v1/systemone` relay and a `/v1/decisions` translate) and an agent-launched `vllm-srun`
through both endpoints.

**13. The emulated route: an OpenAI subscription's chat model answers ([ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380), issue #380).** A ChatGPT subscription has no
Decisions endpoint (§3.9 item 13), so an opted-in subscription account answers a decision request through its **chat model**, by
structured output. Both opt-ins are needed: the vendor account's owner-set `decision_emulation` (OpenAI subscription accounts only) and the
token's `decisions_emulation` (ungated, default off); either off and nothing here applies (the account is no decision candidate). The account
side, admission and the model condition are [External Vendor Accounts §4.2](external-vendor-accounts.md#subscription-decision-emulation)
(*Subscription decision emulation*); what the endpoint does:

- **The route.** The target is `Target.DecisionEmulated` with both decision modes `emulate` (here a route value, not the stored
  mode of item 14). `decisionsRoute`
  takes it as it is, without reading verdicts, and `relayDecisions` hands the client's body to `relayDecisionEmulation`
  (`internal/gateway/decisions_emulation.go`); `/v1/systemone` goes through the same function after matrix B (§3.9 item 15).
- **The request** (`compat.BuildDecisionEmulation(raw, upstreamModel)`, `internal/compat/decisions_emulation.go`, pure). Matrix A's input
  and question rules and codes (item 5) apply, with two differences: an `input_image` with an `http://` or `https://` `image_url` is
  **accepted** besides `data:` (the vendor fetches it, the gateway does not), and a request with **no questions** is refused
  `400 decisions.question_invalid`. A refusal is a `400` with no provider call, recorded like the other translator refusals. The neutral
  request has `Stream: false`, `ReasoningEffort: "low"`, a fixed system instruction (estimate a probability for every option, reply with
  only the schema's JSON) and **one** user message: the input pieces in order (text as text, `input_json` pretty-printed as text, an image
  as an image part), then a numbered question list naming each question's schema key, type, name, instructions and options (`o<j>`,
  with the typed value and description) or levels (`l<k>`, with the label and description). All questions go into **one** call.
- **The schema** (`inference.Request.OutputSchema`, `json:"-"`; only the emulator sets it; the subscription Responses client renders
  it as `text: {format: {type: "json_schema", name: "decisions", schema, strict: true}}`, and the self-hosted clients of item 14 as
  their own structured-output field). `{answers: {q<i>: ...}}` with `q<i>` the
  zero-based question index (a client's names can be anything, so they are not keys): a predicate `{yes: number}`, a choice
  `{probabilities: {o<j>: number, ...}}`, a score `{probabilities: {l<k>: number, ...}}`. Every object is `additionalProperties: false` with
  every property required.
- **The call** is the provider client's buffered `Complete` (`completeProvider`), with the subscription auth context, the payload
  capture sink a chat call gets (`completeCaptureContext`) and the target's timeout, and it is registered as an active request.
- **The answer** (`compat.ParseDecisionEmulation(text, table, clientModel, usage)`). One surrounding code fence is tolerated; anything else
  must be the JSON object. **Every verdict is derived from the numbers**: a predicate's `yes` is clamped to [0, 1] and is the
  `probability`; a choice's or score's values must all be present, are **floored at 0 and renormalized** to sum 1 (no upper clamp; a sum of 0
  is unusable), the argmax is the verdict (ties go to the first in request order) and `confidence` is its normalized probability; every derived
  number is rounded to 12 decimals. The body is OpenAI's, in request order with the original `name` (absent or `null` comes back `null`, `""`
  as `""`, as matrix A restores it): `{type:"predicate", name, probability}`, `{type:"choice", name, choice, confidence,
  probabilities:[{value, probability}]}` with the **original typed** values, `{type:"score", name, score, confidence,
  probabilities:[{value:i, label, probability}]}` with the zero-based level index; `model` is the client's name; `usage` is in the Responses
  spelling (`input_tokens`, `input_tokens_details{cached_tokens, cache_write_tokens}`, `output_tokens`,
  `output_tokens_details{reasoning_tokens}`, always `0` there, since the neutral usage has no such count, and `total_tokens`). A
  token with `decisions_confidence_normalize` has the result normalized as on every other route (item 8). The probabilities are the
  model's **uncalibrated self-estimates**: a threshold tuned on a native decision model does not carry over.
- **Errors.** An answer that is not the schema's JSON, or misses a question or an option, is `502 decisions.upstream_error`
  (`systemone.upstream_error` on `/v1/systemone`), recorded **with the tokens** the vendor reported (it answered and is paid). A provider
  error is answered with the chat path's status (`completionHTTPStatus`) and code (`completionErrorCode`, `provider.timeout` say); only the
  generic `provider.unavailable` becomes the endpoint's `*.upstream_error` with type `upstream_error`, while the row keeps the chat path's
  code. There is **no vendor-group failover** on this route: a limit error from a group member is answered, not moved to the next member,
  but the member's cooldown is set, so the next request goes to another member
  ([External Vendor Accounts §12.4](external-vendor-accounts.md#124-failover-on-vendor-limit-errors)).
- **The mark.** Every answer written once the route settled, success or error (a refusal of the emulator or of matrix B included), carries
  **`X-OP-Decision-Emulated: chat`** (`markDecisionEmulated`); a request that never reaches the route (one without both opt-ins gets the
  `404` it got before) carries none. There is **no body field**, so a strict SDK response model still parses the answer.
- **Usage.** Token-metered from the Responses usage, cached tokens included (`recordUsage` splits them off), on the serving `AccountID`,
  `provider_path` `/responses` (`upstreamPath`, either endpoint), cost 0, and `decision_emulated = true`, read off the target, so every row of an
  emulated request carries it and no other row does ([Telemetry §8.4.1](telemetry-usage-observability.md#841-the-usage-event)).
- **Listings.** The model is offered on the decision endpoints (the `decisions` flavor, `ModelDTO.Decision`, the preflight offering and
  `GET /v1/systemone/models`) for an opted-in token only, through the same predicate the resolver uses (`routing.IsVendorDecisionEmulationModel`).
- **Not verified live:** the Codex backend accepting `text.format` `json_schema` for `gpt-6-luna`, the shape of the answer text under it, and
  the token accounting ([External Vendor Accounts §10](external-vendor-accounts.md#10-tos-experimental-status-and-verify-live)).

**14. The emulated route on self-hosted chat models: a stored `emulate` mode ([ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380) part 2, issue #380).** An
application or `server_agent` runtime spec may store `emulate` as its `decisions_mode`, its `systemone_mode`, or both (each endpoint
opts in on its own); the endpoint is then answered by the mapping's **chat model** through item 13's emulator, request, schema, answer
parsing, errors, mark and usage column included. What differs from item 13:

- **Which kinds.** `routing.DecisionEmulationCapableKind` on the effective kind (the spec type for a `server_agent` mapping with a
  spec, else the application type): `vllm`, `llama_cpp`, `llama_swap`, `litellm`, `ollama`, `sglang`, `tgi`, `custom`. Not `vllm_sr`,
  `strata`, `stable_diffusion_cpp`, `audio_cpp`, `sglang_omni`, `mock`, a vendor type or the `server_agent` application type itself (a
  mapping without a spec names no engine). The save guards are in §6; a stale `emulate` on an incapable kind has no route
  (`404 routing.model_not_capable`, no upstream call).
- **The one opt-in left is the token's.** There is no account switch: the operator's stored mode is the server side's opt-in, and the
  token's `decisions_emulation` is still required. **No verdict is needed** (an unprobed chat model is a candidate), and `auto` never
  picks `emulate`.
- **Candidacy** (`candidateCapable`, shared by `filterCapable`, the session pin, the server override and the group member pool): a
  candidate whose effective mode for the endpoint is `emulate` is kept iff the token opted in, its kind can emulate and its rows satisfy
  every required capability other than `any_decision`. A token without the opt-in never gets it, so a native sibling of the same name
  serves the request, or the name is `404 routing.model_not_capable`. A `server_agent` candidate's spec is read for this
  (`decisionFieldsFor`: one `RuntimeSpecByMapping` per `server_agent` candidate, on the decision endpoints only), and a failing read
  refuses (fail closed). A native and an emulating sibling of one name compete by the ordinary scoring.
- **After the resolve.** `settleDecisionRoute` skips the verdict read for an `emulate` mode, the route function answers `emulate`, and
  `settleSelfHostedEmulation` (the last step of `decisionsRoute` and `systemOneRoute`) re-checks the token's opt-in: without it the
  request is `404 routing.model_not_capable`, recorded with the resolved target like the other post-resolve refusals; with it the
  handler's copy of the target is marked `DecisionEmulated` and takes `relayDecisionEmulation` (on `/v1/systemone` through
  `relaySystemOneEmulation`, matrix B around it, §3.9 item 15). The two endpoints of one mapping are independent: `decisions_mode:
  emulate` with `systemone_mode: passthrough` emulates `/v1/decisions` and passes `/v1/systemone` through on its `decision` verdict.
- **The upstream call** is the provider client's buffered `Complete` with the upstream's own auth. The OpenAI-compatible client renders
  `OutputSchema` as `response_format: {"type": "json_schema", "json_schema": {"name", "schema", "strict"}}` (`openAIResponseFormat`),
  the Ollama client as `format` (the schema object); streaming bodies are unchanged. The emulator's `ReasoningEffort: "low"` is
  **cleared** for every target that is not a subscription (`target.Subscription`), before `upstreamRequest`, so no `reasoning_effort`
  and no `chat_template_kwargs` effort reaches a self-hosted server.
- **`provider_path`** is the chat path the client posts to (`chatProviderPath`, `upstreamPath`'s fallback for the text flavors):
  `/api/chat` for Ollama, the OpenAI-compatible prefix plus `/chat/completions` otherwise, which is `/v1/chat/completions` for every
  self-hosted target, a `server_agent` one included; an application's path suffix is in `Target.Endpoint`, as on every chat row. The
  row is on the serving server and route, token-metered from the chat usage, with `decision_emulated = true`.
- **A gone instance is re-selected once.** An agent-launched instance that turns out gone (`reselectsLostInstance`) is removed from
  the active set, the not-yet-written mark is dropped, and the whole decision path is run again with the client's own body and the
  instance excluded (`relayDecisionCallAgain`, `withLostInstance`), as the native relays do through `relayAgain`; the lost attempt
  records no row.
- **Listings.** `MappingServesDecisionEndpoint`, `MappingServesAPIFlavor`, the portal folds behind the `decisions` flavor,
  `ModelDTO.Decision`, `GET /v1/systemone/models`, the Claude aliases and the unknown-model redirect (`ModelOffering.Callable` and
  `Capable`) count an `emulate` route only for an opted-in token. `ModelDTO.DecisionOpenAI` stays the native verdict (false here); the
  mapping DTO's `decisions_route` / `systemone_route` report `"emulate"` whatever the token.
- **The probe** skips a mapping whose two decision modes are each `emulate` or `disabled` (§3.9 item 7). The decisions-only rule
  (§3.9 item 6) is unchanged: an emulating chat model keeps serving chat only while its text flavors stay on.
- **Not verified live:** `response_format` `json_schema` on each engine and Ollama's `format` with a schema. An engine that ignores the
  schema answers text the parser refuses as `502 decisions.upstream_error` / `systemone.upstream_error`.

### 3.11 Realtime: the WebSocket relay

`GET /v1/realtime` (and `/openai/v1/realtime`) is an OpenAI Realtime-style **WebSocket** to an sglang-omni
model started with `--enable-realtime`, relayed through the agent's router
([ADR-104](../09-architecture-decisions.md#adr-104--v1realtime-a-websocket-relayed-through-a-new-agent-realtimemodel-route-that-holds-the-spec-admitted-for-the-session-meters-one-usage-row-and-is-served-only-by-an-agent-that-declared-realtime_proxy), [Agent-Managed Model Runtime §4.5](agent-runtime-manager.md#45-one-protocol-upgrade-the-realtime-websocket--and-what-the-rest-costs)).
The gateway translates nothing: messages cross byte for byte with their type kept, and are read only to count
what the session is billed for. Unlike the live transcription of §3.8 it has no HTTP form and no portal
adapter.

1. **Auth runs before the upgrade, and is bearer-only.** A Bearer token with `gateway:use` or `llm:invoke` (or
   the internal loopback pair), never the session cookie. A client that cannot set a header, a browser
   WebSocket, may offer the subprotocols `realtime` and `openai-insecure-api-key.<key>` (OpenAI's convention):
   the key then authenticates as a bearer would. A Bearer header wins over a subprotocol key, the **first** key
   offered wins, and only `realtime` is ever selected as the subprotocol. The key is never logged and never
   forwarded: the agent is dialed with a header of the gateway's own. The `Origin` check is skipped
   (`InsecureSkipVerify`) because the endpoint accepts no ambient credential a cross-site page could ride.
2. **`model` is the query's `model`, required** (`400 realtime.model_required`). A request that is no
   WebSocket handshake the gateway can accept is `426` or `400 realtime.upgrade_required`, before anything is spent.
3. **Admission runs once per session**: the model and server override, the allowlist and the rate, quota and budget
   gate, the same as the other audio endpoints. What can change while the session runs is **re-checked every
   minute** instead, on a goroutine of the session's own that never blocks the relay (each check under a 10 s timeout):
   - **the credential**, by re-running the leg that admitted it against the same request (a subprotocol key too). A
     bearer key must still resolve, not revoked, active and unexpired (for a service token, its service present and
     enabled), to the same token with `gateway:use` or `llm:invoke`. The token is re-read through
     `auth.BearerRechecker.RecheckBearer`, which the SQL and in-memory stores implement: no `last_used_at` write, every
     query under the check's context (so a hung read ends with the check's timeout or the session's cancel), and a
     definite refusal (`auth.ErrBearerRefused`) told apart from a failed read; a store without it falls back to
     `LookupBearer`, whose miss is taken as definite. The loopback leg fails only for a user that is gone or disabled.
     On either leg any other read error is transient, logged and retried on the next tick, so a store hiccup never
     cuts a session;
   - **the token quota and the cost budget**, through `PrincipalLimiter.Check`, `Admit`'s two spend checks alone, which
     fails open on a store error. The rate limit and the request quota are not re-checked: a check would spend the
     rate bucket, and the request quota governs admitting requests, which the session already was. Nor are a token's
     allowed models and model override: of the credential, only its validity, identity and scopes are re-checked, so a
     changed allowlist or override does not affect a session that was admitted for its model.

   The session's own running consumption is not in the aggregate the check reads until its row is written when it
   ends, so one session can overrun a limit by what it consumes meanwhile; the maximum lifetime (item 5) bounds that.
4. **The target** needs the `openai_audio` flavor, a **manual `realtime: yes`** verdict (the capability `realtime`,
   which no probe writes; an agent's report of it is dropped at ingest) and a `server_agent` provider whose agent
   reports `realtime_proxy` (fail closed, also for an agent that has not reported since the gateway started). The
   resolver cannot see agent features, so a target that fails the agent test is excluded by its instance key and
   the resolve runs again, up to 8 tries; a model with no serving target is `404 routing.no_model_route`. Every
   other provider is refused the same way, since there is no direct realtime dial.
5. **The relay.** The session is registered in Active Requests before the agent is dialed, and the client's
   socket is accepted only after the dial succeeded, so a failed dial is a plain `502`/`503`. The dial is
   forced to HTTP/1.1 (the production CA-pool transport offers `http/1.1` alone for it, since HTTP/2 cannot carry
   an upgrade) and sends no `Origin` and no client subprotocol. The session ends at the first of:
   - a side's close frame, whose code and reason are mirrored to the other side;
   - 15 minutes with no message in either direction: 1008 `idle_timeout`;
   - the **maximum lifetime**, however busy the session is (`OP_AI_GATEWAY_REALTIME_MAX_SESSION`, default 60
     minutes, `0` for no bound, timed from the start of the relay): 1008 `max_session_duration`;
   - a **failed re-check** (item 3): 1008 `token_invalid`, `token_quota_exceeded` or `cost_budget_exceeded`;
   - the shutdown, which waits at most 6 s for open sessions to close (1001) and answers a new handshake
     `503 realtime.shutting_down`.

   An end the gateway decides closes both hops with the same code and reason, so the agent's router releases the
   spec as on any close.
6. **Usage: one row per session**, `http_status` 101, in this order of preference:
   - **`audio_second`**, when the client appended any audio, from its `input_audio_buffer.append` frames: the count of base64
     alphabet characters of `audio`, times 3/4, divided by 32000 bytes per second. The frame is read as the
     upstream reads it: `type` and `audio` are matched exactly (case-sensitive, the last duplicate wins), and the
     bare literals `NaN`, `Infinity` and `-Infinity` are tolerated as Python's `json` does. The count can only
     over-count, never under-count. Audio comes first, whatever usage the upstream reports: sglang-omni's
     legacy session sends `usage: null` for a cancelled turn and runs a transcription pass that is never billed,
     so token precedence would under-count an audio session and let a key holder get free transcription after
     one normal turn. Every sglang-omni flavor takes audio input;
   - otherwise **tokens**, for a session that appended no audio, summed from the upstream's `response.done`
     `response.usage` (prompt or input tokens and completion or output tokens);
   - otherwise a **logged zero** (`audio_second` 0 with an `Error` log line).
   A session the gateway ended on its lifetime or a re-check is an `error` row with a code of its own:
   `realtime.max_session_duration`, `realtime.token_invalid`, or the spend limit's admission code,
   `limit.token_quota_exceeded` or `limit.cost_budget_exceeded`. Otherwise a close code of 1000, 1001 or 1005 is a
   `success`, and any other code is the error `realtime.close_<code>` (`realtime.close_1008` for the idle limit and a
   peer's own 1008). However a session ends, it is billed for everything it relayed. A session whose upstream dial fails records its one row with the error status of the refusal (`502` or `503`), and one whose client handshake cannot be accepted after a successful dial records `500` with the error code `realtime.accept_failed`; `http_status` 101 is a session that upgraded. A
   request refused before a target is chosen records no row, as the live bearer endpoint's gate does.
7. **Residuals.** A gone instance `m#k` with k ≥ 1 is not re-selected on the dial. A peer that
   freezes mid-frame during a close handshake is unbounded in `coder/websocket`. `/v1/realtime/` with a trailing
   slash is not upgraded by nginx. A reverse proxy must carry the upgrade on both exact paths with long
   timeouts ([Deployment View §7](../07-deployment-view.md)).

## 4. Session / continuity signals

`extractClientSession` (`internal/gateway/session_extract.go`) derives a
best-effort session id per request, gated by `sessionEndpoint` — **the
endpoint, not the `APIFlavor`**, since Codex (`/v1/responses`) and generic
OpenAI (`/v1/chat/completions`) share the flavor `openai`:

| Priority | Signal | Endpoint(s) |
|---|---|---|
| 1 | `X-OP-AI-Gateway-Session-ID` header (explicit override; portal chat loopback sets it to the chat id) | all |
| 2 | `session_id` header | `/v1/responses` (Codex) |
| 2 | `x-claude-code-session-id` header | `/v1/messages` (Claude Code) |
| 3 | `prompt_cache_key` body field | `/v1/responses` |
| 3 | `prompt_cache_key`, then `user`, body field | `/v1/chat/completions` |
| 3 | `metadata.user_id` body field | `/v1/messages` |
| — | `x-claude-code-agent-id` header → `AgentID` | `/v1/messages` only |

The result populates `ClientSessionID`/`SessionSource` (`header`, `chat`,
`codex`, `claude-code`, `openai`, or `anthropic`) on `inference.Request`,
which drives `client_session`-mode route affinity (see [Routing & Model
Selection §4](routing-and-model-selection.md)) and is shown in Activity/live
requests. `AgentID` is the Claude Code **subagent** id, carried separately
because one Claude Code session can fan out into several subagents sharing the
same `ClientSessionID`.

## 5. Tool-calling across edges

| Edge | Non-stream | Stream | Native passthrough |
|---|---|---|---|
| Chat Completions | `tool_calls` array on the assistant message | incremental `tool_calls` deltas (opening id/name delta, then a full-arguments delta) per OpenAI SDK accumulation shape | n/a (never native) |
| Responses (Codex) | `function_call` output item(s) | `response.output_item.added` → `response.function_call_arguments.delta`/`.done` → `response.output_item.done` per call | raw upstream `/v1/responses` body forwarded as the upstream sent it (the response is never rewritten) |
| Anthropic Messages (Claude Code) | `tool_use` content block(s), `input` as a JSON object | `content_block_start` (type `tool_use`) → one `input_json_delta` (whole-argument fragment) → `content_block_stop` | raw upstream `/v1/messages` body forwarded as the upstream sent it (the response is never rewritten) |

**Replay** (turn 2+ of a multi-turn tool loop) is handled per-edge: Chat
Completions replays the OpenAI shape (§3.1); Responses replays
`function_call`/`function_call_output` items, merging consecutive calls into
one assistant message (§3.2); Anthropic replays `tool_use`/`tool_result`
blocks split into separate messages (§3.3). Argument JSON is never re-parsed
or re-serialized on the way through — `ToolCall.Arguments` stays the original
string end to end, so a client's exact formatting (key order, whitespace)
survives a round trip.

**opencode.** As an OpenAI-compatible coding agent, opencode drives the plain
Chat Completions edge, and the null-content tool-call-replay shape (§3.1) is
modelled on what such an agent sends (a parser fixture pins it; nothing here is
tested against opencode itself). The gateway also reports each model's context
window for it, which is metadata only (chat always flows over
`/v1/chat/completions`) and is served on two listings (§9), both for exactly the
models offered under `openai` (the names `/v1/models` lists). A current
opencode's LM Studio provider is understood to
learn a model's window from the LM Studio v2 listing `GET /api/v1/models`
(`handleLMStudioV1Models`, `internal/gateway/server.go`), which reports it as
`max_context_length` (that is issue #171's reading of opencode's source; it is
not verified against opencode here); the standard OpenAI-style `GET /v1/models`
carries the same number as `context_length`, the place a generic
OpenAI-compatible client reads a model's window. No released opencode is known
to read that `/v1/models` field yet, and a hand-written `openai-compatible`
provider in `opencode.json` is understood to discover nothing on its own, which
is why
`scripts/gen-opencode-config.sh` reads `context_length` from `/v1/models` and
writes the limits into the file it generates
([Development & Quality §5](development-and-quality.md#5-continuous-integration)). LM Studio's earlier v0
listing, `/api/v0/models`, has no known current client and is retired: it
answers 404 ([ADR-045](../09-architecture-decisions.md#adr-045--a-model-listing-advertises-what-dispatch-serves-one-flavor-rule-read-from-the-spec)
(h)).

## 6. Endpoint modes and native passthrough

For Codex and Claude Code, translation is inherently lossy (it can represent
only text + simple tool calls). Each of these two coding-agent endpoints is
governed by a three-state `routing.EndpointMode`
(`internal/routing/endpoint_mode.go`), replacing the two booleans
`Application.NativeResponses`/`NativeMessages` this design superseded
(`true`→`passthrough`, `false`→`translate`, per the migration backfill in
[Data Model §4](../reference/data-model.md)):

| Mode | Meaning |
|---|---|
| `disabled` | the endpoint is not served — a client gets a stable 404 (below) |
| `translate` | the client body is translated to `/v1/chat/completions`, exactly the lossy compat path described in §1–§5 |
| `passthrough` | the gateway proxies the **raw client body** to the upstream's own native endpoint and streams the raw response back unmodified |

An absent or blank mode defaults to `passthrough`
(`routing.EndpointModePassthrough`) — substituted at write time by the portal
service, on an application's create and on every runtime-spec write
(`writeRuntimeSpec`) — for every application type, because every supported
upstream now serves both native endpoints (see [Agent-Managed Model
Runtime](agent-runtime-manager.md) for the researched matrix and rationale).

**Response headers on the Messages passthrough.** Of the upstream's other response
headers, only an allowlist is relayed, and only for the `anthropic_messages` flavor
(`forwardRateLimitHeaders`, `ratelimit_headers.go`): `retry-after` and `x-should-retry`
always, and the unified rate-limit family (`anthropic-ratelimit-unified-*`, every value)
only when the caller's token has `send_usage_limits` (default off, [§9.3](#93-claude-code-usage-limit-display);
[ADR-110](../09-architecture-decisions.md#adr-110--usage-limit-signals-leave-the-gateway-only-for-tokens-that-opt-in-and-what-stops-a-retry-survives-without-it)) **and** the caller is entitled to the routed account's figures
(`rateLimitFiguresEntitled`). The switch is checked first, so a token without it never triggers the
entitlement lookup. On inference the figures reach the account owner, a
community manager of a `shared`/`full` account, or anyone when the owner opted in
(`share_usage_with_members`); an inference token never carries system scope, which
matches what the same principal sees in the portal without elevation. A self-hosted
target is always entitled. The portal answer (`VendorAccountUsageManager`) is cached
60 s per principal and account, bounded to 2 s per lookup, and a portal error or
timeout is not entitled (cached 5 s); a response with no unified header skips the
lookup entirely. The headers are copied from the final upstream response only, at the
point the status line is written, so a discarded re-selection attempt contributes none.
Request ids, organization ids and the `anthropic-ratelimit-requests-*` /
`anthropic-ratelimit-tokens-*` headers are never forwarded, and neither is anything
of the unified family on the Responses flavor (it has its own allowlist, below). A success from a target that reports no unified figures of its own
carries the caller's last subscription windows instead; see [§9.3](#93-claude-code-usage-limit-display).
A token without `send_usage_limits` gets nothing of the unified family, relayed or cached, on any path;
`retry-after` and `x-should-retry` still reach it.

**Response headers on the Responses passthrough.** The `openai_responses` flavor relays the same kind of allowlist
(`forwardRateLimitHeaders`): `retry-after` and `x-should-retry` always, and the Codex rate-limit family
(`isCodexRateLimitHeader`: `x-codex-` names ending with one of `used-percent`, `window-minutes`, `reset-at` or `limit-name` (after a dash), plus
`x-codex-credits-has-credits`, `x-codex-credits-unlimited`, `x-codex-credits-balance`, `x-codex-active-limit`,
`x-codex-rate-limit-reached-type` and `x-codex-promo-message`; every value) only when the caller's token has `send_usage_limits`
and the caller is entitled to the routed account's figures, by the rule of the Messages paragraph
above (`rateLimitFiguresEntitled`, looked up only when the upstream sent a family header). It applies on any status, from the final
upstream response only. `x-codex-turn-state` and every other `x-codex-` header outside the family, request ids, organization ids,
`x-ratelimit-*` and the unified Anthropic family are never forwarded. A success from a target that reports no Codex windows carries the
caller's last observed ones instead, unless the principal's own fullest limit is at 75 % or more: the cached windows are then not
attached and the gateway's own window replaces them ([§9.6](#96-codex-display-of-the-gateways-own-limits)); see
[§9.5](#95-codex-usage-limit-display). A caller who is not entitled gets neither the relayed
family nor cached windows on a response whose upstream carries the family, so Codex shows no subscription limits for that response. A
2xx that ends up with no family header at all (a local model with nothing cached, such a withheld response, or a reply on which the gateway's limit took over from the cache) carries the principal's
own fullest quota or budget instead, when it has one ([§9.6](#96-codex-display-of-the-gateways-own-limits)).
A token without `send_usage_limits` gets no `x-codex-*` header from the relay, the cache or the gateway's own standing,
the vendor's credits headers included; `retry-after` and `x-should-retry` still reach it. The one `x-codex-*` header the
gateway writes for such a token is `x-codex-promo-message` on its own limit block (§9.6).

**One exception at dispatch: `sglang_omni`.** For a target whose effective kind
(`Target.EffectiveKind`) is `sglang_omni`, `endpointModeFor` answers a
`passthrough` mode as `translate`, so the relay decision and the usage row's
`provider_path` both read translate: sglang-omni v0.2.0 serves neither native
route, and a raw body would bypass the media guard (§3.1). The portal's
`sglang_omni` defaults disable both modes, but an Auto-typed spec, a spec written
through the API and a row stored before the type existed keep the stock
passthrough ([ADR-103](../09-architecture-decisions.md#adr-103--sglang-and-sglang-omni-runtime-spec-types-duration-fallbacks-for-non-audiocpp-audio-and-inline-only-media-for-sglang-omni)).

**`strata` keeps its passthrough, and the raw body is scanned instead.** A target of
effective kind `strata` serves both native routes, so `endpointModeFor` does not coerce it;
`relayPassthroughTarget` scans the raw body for image references Strata would read from the
model host and refuses such a body before `proxyNative` (§3.1,
[ADR-111](../09-architecture-decisions.md#adr-111--strata-one-type-string-for-an-application-and-a-runtime-spec-a-main-last-gpu-placeholder-and-an-opt-in-windows-job-object-process-tree)). Strata's
Anthropic usage (`input_tokens: 1`, the prompt in the cache fields) is recorded by the
unchanged passthrough scan as the disjoint split (input 1, the cache reads as cached, the cache
writes as cache write); `/v1/messages` carries no `timings`, so such a request records no
tokens per second, while chat completions and `/v1/responses` do.

**Where the effective mode lives.** An ordinary application carries
`ResponsesMode`/`MessagesMode` directly on `routing.Application`
(`internal/routing/store.go`). A `server_agent` application's **resolved
runtime spec** is instead the sole authority for its model:
`RuntimeSpec.APIFlavors`/`ResponsesMode`/`MessagesMode` are a per-spec
snapshot — independent of the parent application once created — documented in
[Agent-Managed Model Runtime §11.5](agent-runtime-manager.md#115-what-each-remaining-tab-shows).
`Resolver.targetFrom` (`internal/routing/resolver.go`) surfaces whichever is
authoritative onto the routing `Target` (the spec's values when the mapping
has one, the application's otherwise), so every downstream reader —
candidacy and dispatch alike — consumes one uniform
`Target.{APIFlavors,ResponsesMode,MessagesMode}`.

**The effective-served rule** is the single source of truth for both
eligibility and the pass-through decision:

```
responsesServed = ("openai"    ∈ APIFlavors) && ResponsesMode != disabled
messagesServed  = ("anthropic" ∈ APIFlavors) && MessagesMode  != disabled
```

**Images have the flavor half of that rule and no mode half.**
`openai_images` is a **coarse** flavor of its own, not a refinement of `openai`
(`routing.APIFlavorOpenAIImages`): `NormalizeAPIFlavor` tests the images prefix
before the generic `openai` one, because every fine images flavor also starts
with `openai`, and `applicationServesEndpoint`'s ordinary default branch then
admits only an application that lists it. So an application listing
`openai_images` and not `openai` serves images and not text, and the reverse,
with no filter case of its own. The flavor is **opt-in everywhere**: an empty
`api_flavors` on save still becomes exactly `[openai, anthropic]`, on the
application and on a runtime spec alike, and so does an absent one, except on
an application update, which keeps the stored list. Were the empty default to gain
`openai_images`, every existing text-only application would become a candidate
for image requests it cannot serve. Every image upstream is therefore given
the flavor explicitly, by the `stable_diffusion_cpp` application type's
default or by the flavor checkbox. No upgrade step gives it to a route that served images
through `openai` before the split: that model answers 404
`routing.no_model_route` until the flavor is ticked on its application and,
for an agent-managed child, on its runtime spec
([ADR-044](../09-architecture-decisions.md#adr-044--stable-diffusioncpp-is-a-first-class-type-and-openai_images-is-a-coarse-opt-in-flavor)).
What images lack is a mode: there is no `EndpointMode` column and no
`imagesServed` rule, so `endpointModeFor` has no case for that flavor and
never sees one (§3.4). That is not "falls through and is treated as
translate" — there is no translate path for images at all — and
a model within an admitted application is admitted by its **capability
verdict**, not by a mode (§3.4).

**Speech is the same shape, with a flavor of its own.** `openai_audio`
(`routing.APIFlavorOpenAIAudio`) is a second coarse flavor on the images pattern:
`NormalizeAPIFlavor` tests the images and audio prefixes before the generic `openai`
one, an application lists it to be a speech candidate, it is opt-in everywhere under
the same `[openai, anthropic]` empty default, and speech has the flavor half of the
effective-served rule and **no mode half** (§3.6). The audio flavor is unrelated to the
`audio` capability, which means a model *accepts* audio input; the flavor names the
endpoint that *produces* it. Every speech upstream is given the flavor explicitly, by
the `audio_cpp` application type's default or by the flavor checkbox, and a model that
has it and no `(speech, yes)` verdict answers 404 `routing.model_not_capable`
([ADR-061](../09-architecture-decisions.md#adr-061--speech-is-the-second-endpoint-on-the-capability-gate-a-distinct-speech-capability-a-coarse-openai_audio-flavor-the-audio_cpp-kind-and-a-binary-relay-that-serves-wav-only)).
**Transcription shares that flavor** rather than taking one of its own
(`POST /v1/audio/transcriptions`, §3.7): an application that lists `openai_audio` is a
candidate for both audio endpoints (and for the transcription's one-shot `/details` route, §3.7 item 12),
and what tells them apart is the **endpoint**, not
the flavor string, which is why `upstreamPath` takes the endpoint as a parameter for this
flavor as it does for `openai_images`. The model decides which endpoint it serves, by its
`speech` or `transcription` verdict
([ADR-062](../09-architecture-decisions.md#adr-062--transcription-is-multipart-in-and-json-out-on-the-shared-openai_audio-flavor-a-distinct-transcription-capability-billing-read-from-the-response-body-and-every-divergence-from-speech-keyed-on-the-endpoint)).

So an endpoint can be off two independent ways: the coarse `openai`/`anthropic`
flavor is unchecked, or the flavor stays checked and the mode is set to
`disabled` — the latter is what lets an application serve plain
`/v1/chat/completions` while refusing Codex's `/v1/responses` specifically.
Unchecking a flavor does not force its stored mode to `disabled`; the
effective rule already treats it as off, so re-checking the flavor restores
whatever mode was last set. Unchecking **every** flavor is refused by both
forms, the application form and the launch-spec form, with a message at the
flavor group and focus moved to it, so the refusal is announced rather than
silent: an empty list is stored as `[openai, anthropic]`, so the form would
save a text candidate while showing nothing ticked (`ApplicationSection`'s and
`RuntimeAdminSection`'s submits; the launch-spec form refuses before it writes
the mapping).

**Two-tier enforcement**, because a `server_agent` application's authority
only resolves per-model, after a candidate has already been picked:

1. **Candidate eligibility** — `applicationServesEndpoint`
   (`internal/routing/store.go`), consulted wherever the resolver builds its
   candidate list. For an `openai_responses` request, an **ordinary**
   application is a candidate only when `responsesServed` is true; a
   `server_agent` application is gated on the coarse `openai` flavor alone
   here, because its authoritative per-model mode isn't knowable until a
   model has actually been picked — candidacy must not exclude it on the
   (possibly stale) application-level fallback. `anthropic_messages` is the
   `anthropic`/`MessagesMode` analogue. A plain `openai_chat_completions`
   request is unaffected by either mode — only the coarse flavor gates it —
   so a disabled Codex endpoint never removes an application's
   chat-completions eligibility.
2. **Dispatch-time rejection** — `endpointModeFor`/`tryProxyNative`
   (`internal/gateway/native_passthrough.go`), described below. Once a
   `server_agent` mapping's runtime spec has been resolved, a per-model
   `disabled` mode is enforced right there, with a stable error code — the
   only point in the request lifecycle where it is knowable. The spec's
   **flavor** half is enforced at the same point by `targetServesFlavor`: a
   coding-agent endpoint whose coarse flavor the resolved spec no longer lists
   is treated as `disabled`. That check runs after the mode is read but before
   the mode decides the dispatch, so it holds a `translate`-mode endpoint to
   the full rule as well: a request it
   finds lacking the flavor is refused with `*.endpoint_disabled` and never
   reaches the translate path. That holds only for the target it judged; what
   reaches the translate path unjudged is set out below.

**The images, speech and transcription relays apply the same flavor conjunct.**
`relayImages`, `relayImageEdit`, `relaySpeech` and `relayTranscription`
(`internal/gateway/images_handler.go`, `images_edit_handler.go`,
`speech_handler.go`, `transcription_handler.go`) call `proxyNative` directly rather
than through `tryProxyNative`, so they run `targetServesFlavor` themselves after
resolution — in `resolveImagesTarget`, the one shared step the two image relays
share, and in its twins `resolveSpeechTarget` and `resolveTranscriptionTarget`: an
agent-launched child whose spec excludes `openai_images` (or, for speech and
transcription, `openai_audio`) is
refused with 404 `routing.no_model_route`, the answer candidacy would have
given had it been the model's only route. The usage row records no upstream,
since none was called. **The refusal is not retried against another
application** that could have served the model, which is the same limitation
`tryProxyNative`'s check has for the coding-agent endpoints: a model reachable
through several applications is refused when the resolve picked a candidate
whose spec narrows the flavor, even though a sibling would have served it. An
external application needs no such check, because its flavors are its
candidacy.

**The text translate path applies only an images-only and an audio-only check.** Every
`/v1/chat/completions` request is dispatched by `complete`/`beginStream`
(`internal/gateway/inference_complete.go`, `stream_session.go`) without ever
going through `tryProxyNative`, and so is every `/v1/responses` or
`/v1/messages` request `tryProxyNative` did not handle. It has already held
most of those to the full rule; the ones it has not — a body whose `model` the
routing probe could not read, a request its own resolve failed on, and one
whose translate-path re-resolve lands on a different candidate — reach this
path with the resolved spec unjudged, neither its flavors nor its per-model
mode read. Both functions resolve through `resolveTranslateTarget`, which
refuses exactly two kinds of target: an **images-only** one, whose effective
flavors list `openai_images` and neither `openai` nor `anthropic`
(`targetIsImagesOnly`; an empty list is not images-only), and its **audio-only**
twin, whose flavors list `openai_audio` and neither (`targetIsAudioOnly`). The refusal is
candidacy's own answer for a model with no route — 404
`routing.no_model_route`, a usage row with no upstream, and, for a stream, no
byte of the stream — and, like the relay's, it is **not retried** against
another application. It never fires for an external application, whose
images-only or audio-only flavors already kept it out of text candidacy. **The general
effective-served rule is not enforced on this path**: a spec that keeps a text
flavor is not checked against its list, so a spec narrowed to `["anthropic"]`,
or stored as `[]`, serves `/v1/chat/completions`, and serves those unjudged
Responses and Messages requests too. That is how every spec served before
`openai_images` existed, when this path read no spec flavors at all, and the
listings' `openai` rule mirrors this path rather than the general rule, so the
portal chat and `/v1/models` still offer such models
([ADR-045](../09-architecture-decisions.md#adr-045--a-model-listing-advertises-what-dispatch-serves-one-flavor-rule-read-from-the-spec));
enforcing the general rule here would silently stop working setups. Nor
is the rule's mode half enforced here, since this path has never read the
endpoint's mode: a spec whose Responses or Messages mode is `disabled` serves
those unjudged requests as well. Both are recorded debt
([Risks §11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)).

`tryProxyNative` (`internal/gateway/native_passthrough.go`) makes the
dispatch-time decision:

1. Peek `model`/`stream` from the raw body (tolerant of a malformed body — falls
   through to the translate path, which produces the proper parse error).
2. Consume the **shared preflight** (`inferencePreflight`) the caller already
   ran: the token's model-override chain and unknown-model redirect
   ([Routing & Model Selection §2.1](routing-and-model-selection.md)), the
   server-override re-authorization, the service-account allowlist gate, and
   the principal admission gate. It is computed exactly once per client
   request — this path used to run its own copy of the same steps in a
   different order — so a rejected request never resolves twice and admission
   budget is never consumed twice.
3. `Resolver.Resolve` the model. An admission-queue rejection here is
   **terminal** (surfaced immediately, never falls through — otherwise the
   translate path would re-queue and wait a second time).
4. Read `endpointModeFor(target, apiFlavor)` — the resolved `Target`'s
   effective mode for this flavor — and switch three ways:
   - `passthrough` → `proxyNative` forwards the body (with its `model`
     field rewritten to the upstream's mapped name — `rewriteModelField`,
     value-lossless but not byte-identical JSON — and, for the two coding-agent
     flavors, the replayed reasoning the target cannot read removed, see
     *Provider-switch history sanitizing* below) and `tryProxyNative` returns
     `true` (handled).
   - `disabled` → reject immediately: a stable error code + HTTP 404
     (`responses.endpoint_disabled` / `messages.endpoint_disabled`, written
     inline like `model.not_allowed` — see §13) and return `true`. This never
     falls through to translate — falling through would silently downgrade an
     operator's explicit "not served" into a lossy best-effort answer.
   - anything else (`translate`, or an unpopulated `""` — treated as the safe
     translate fallback) → return `false`, and the caller's translate handler
     parses and resolves again (an accepted, idempotent double-resolve — the
     one place in the gateway that happens).

The client's own bearer token is **never** forwarded upstream; only
`Content-Type` and — via `provider.WithUpstreamAuth` — the resolved
application's own per-app upstream credential (if configured) are set on the
outbound request. Usage accounting on this path is best-effort: a
`usageScanner` (`internal/gateway/passthrough_usage_scan.go`) merges token
counts out of the response's bytes as they are copied to the client, per-flavor
(`response.usage`/`input_tokens_details.cached_tokens` for Responses;
`message.usage`/`cache_read_input_tokens`/`cache_creation_input_tokens` for
Anthropic, folded back into the OpenAI-canonical `InputTokens`). That is its own
incremental scan rather than a single pass over the capture tee's capped buffer,
which used to drop even the terminal count on a response longer than
`captureMaxBytes`. The scan splits a line-delimited SSE stream into frames (so
counts max-merge across `message_start`/`message_delta` and the live column is
fed per frame) but treats a **buffered** body as one JSON value — held whole and
scanned once at end-of-copy — because its interior newlines are formatting, not
frame boundaries. The two shapes are told apart by the body's first
non-whitespace byte (`{`/`[` for a buffered value; an SSE frame opens with a
field name or `:` comment, never a brace). A buffered body's usage is therefore
recovered regardless of whitespace formatting — compact, or pretty-printed with
interior newlines, with or without a trailing newline; splitting such a body at
an interior newline previously handed the parser a truncated fragment and lost
**all** of its usage, zeroing both the persisted row and the token budget the
request consumed while the request itself still succeeded.

**Provider-switch history sanitizing.** A Codex or Claude Code session must
survive a change of target in the middle of the session, but the client replays
its whole history on every request and the passthrough relays it, so reasoning
items the previous target produced reach a new target that cannot read them and
it answers 400 (the trigger: Codex started on a local Qwen model, then switched
to a ChatGPT-subscription model, and every further request failed with
`array_above_max_length` on `input[n].content`). `proxyNative`
(`internal/gateway/native_passthrough.go`, helpers in `switch_history.go` and
`switch_history_memo.go`) therefore edits the **JSON** body of a relay whose fine
flavor is `openai_responses` (the `input` array) or `anthropic_messages` (the
assistant turns' `content` arrays), after `rewriteModelField`
([ADR-105](../09-architecture-decisions.md#adr-105--a-provider-switch-drops-foreign-reasoning-from-the-replayed-history-shape-rules-then-one-optimistic-retry-and-a-per-session-memo)).
It **drops reasoning, never converts it**: another target's reasoning (encrypted,
signed or model-specific) is not usable, and a text conversion would change the
conversation (the Codex freeform tool calls below are the one converted shape). The target class comes from `Target.Provider`: OpenAI vendor
(`vendor_openai_subscription`, `vendor_openai`), Anthropic vendor
(`vendor_anthropic`, api-key or subscription), local (every other provider);
Gemini has no passthrough. A body that needs nothing is forwarded as before,
unparsed and unchanged, because every parse is gated by a byte scan.

1. **Shape rules (stateless, every request).** Items the target provably cannot
   read are removed before the first send:

   | Endpoint | Target class | Drop | Strip | Byte-scan gate (any hit parses) |
   |---|---|---|---|---|
   | `/v1/responses` | OpenAI vendor | `reasoning` items whose `encrypted_content` is empty, missing or not a string | `content` of the remaining `reasoning` items when it is a non-empty array | `"reasoning_text"`, or `"encrypted_content"` with value `""`/`null` |
   | `/v1/responses` | local | `reasoning` items with no non-empty `text` in `content` or `summary` | `encrypted_content` of the remaining ones | `"encrypted_content"` with a non-empty string value |
   | `/v1/messages` | Anthropic vendor | assistant `thinking` blocks with an empty or missing `signature` | nothing | `"signature"` with value `""`/`null` |
   | `/v1/messages` | local | nothing | nothing | none (no scan, no parse) |

   The scan tolerates whitespace around the colon; the bare word `reasoning` is
   not a trigger (every Codex body carries the top-level reasoning config). Two
   gaps are accepted and not handled (the upstream's answer is relayed as today;
   step 2 finds no blob to hash): an OpenAI reasoning item that lacks
   `encrypted_content` entirely and has no `reasoning_text`, and an Anthropic
   `thinking` block with no `signature` key at all. A false positive costs one
   parse, never a wrong result. An assistant turn left with no content block is
   removed as a whole, and the user turns that then meet are merged (content
   arrays concatenated in order, a string content becoming one text block), so a
   local chat template that needs strict alternation still gets it. Edited
   bodies keep every untouched value as raw JSON (numbers and unknown fields
   survive).

   **Codex-only items on a local `/v1/responses` target**
   ([ADR-138](../09-architecture-decisions.md#adr-138--a-codex-session-that-switches-to-a-local-target-loses-its-openai-only-history-items-hosted-tool-records-dropped-freeform-tool-calls-converted-to-function-calls)).
   A Codex session that ran on an OpenAI model carries `input` items that vLLM
   and llama.cpp reject (probes L5-L8, L11). For the local class the same step
   also drops `additional_tools`, `web_search_call`, `item_reference` and
   `compaction` items (a vendor compaction carries an opaque blob a local server
   cannot read; the summarised history before it is lost either way) and
   **converts** `custom_tool_call` to `function_call` (`type` changed, `input`
   removed, `arguments` set to the JSON string of `{"input": <input>}`, every
   other field kept) and `custom_tool_call_output` to `function_call_output`
   (only `type` changes); both servers accept the converted pair (L9). The
   gate gains a scan for `"type"` with one of these six values; top-level `tools` entries (`custom`, `namespace`, `web_search`)
   are accepted by both servers (L10) and do not trip it. This is the one
   conversion in the sanitizer: the call/result pairs are the session's own
   record of its tool use, whereas foreign reasoning is unusable. The local class
   is every non-vendor provider, so a LiteLLM or vLLM-SR target that fronts a
   vendor gets the same edits. The translate path maps the two freeform items
   the same way (it skipped them before).
2. **One optimistic retry on a recognised refusal.** What step 1 cannot see (a
   well-formed `encrypted_content` or `signature` that belongs to another
   account) is sent unchanged. If the upstream answers **before any byte reached
   the client** with a 400 whose JSON `error.code` is `invalid_encrypted_content`
   (OpenAI) or whose `error.message` contains ``Invalid `signature` in `thinking`
   block`` (Anthropic), `proxyNative` records the SHA-256 hashes of **all**
   opaque blobs of the history (`encrypted_content` of `reasoning` items;
   `signature` of `thinking` and `data` of `redacted_thinking` blocks of
   assistant turns) in the session memo, removes those items (with the
   empty-turn rule above) and runs the relay once more. Only a 400 is peeked (the
   first 8 KiB, put back, so any other answer reaches the client whole); a
   429, a 5xx, any other 400 and a second refusal are relayed as they came. The
   refused attempt records nothing, its resources are released first, and the
   retry runs through `proxyNative` again, so the request gets **one usage row**
   (`nativeRelay.foreignRetried` keeps it to one retry). A body with nothing to
   remove is not retried. The recorded set is safe because the first refused
   request after a switch only carries blobs from before it.
3. **Per-session memo for follow-ups.** `Server.switchMemo`
   (`rejectedBlobMemo`) maps (client session id, target account, flavor) to the
   set of rejected blob hashes. The account is `Target.VendorAccountID`, else
   `ServerID/InstanceKey`; the session id is the one §4 derives. On every
   passthrough request the gateway does one map lookup (`Has`); only when the
   session has a live entry for this target is the body parsed and the items
   whose blob hash is in the set removed, so the new target's own blocks (other
   hashes) stay and a follow-up is filtered **without a failed attempt**. A
   request without a session id gets steps 1 and 2 but no memo (it retries per
   request). The set only grows, so concurrent requests of one session are
   harmless, and A to B to A needs nothing special (A never rejected its own
   blobs). A hash is dropped after **1 h** without a match (context compaction
   makes old blobs vanish for good; a request that merely lacks them, such as a
   Claude Code subagent sharing the session id with its own history, must not drop
   them, so only elapsed time does) and an entry with its last hash; an entry
   lives at most **24 h** from its first record; at most **10 000** entries are
   kept, least recently used first. Only hashes are stored, never blob contents.
   Losing the memo (restart, another instance, TTL expiry) costs one more retry,
   and the new target's earlier reasoning blocks are filtered for the grace
   period: the next refusal records them too.

Edits, removals and retries are logged at debug level with counts (`edited
replayed history for the target` with `dropped`/`stripped`/`converted`,
`removed reasoning the target rejected earlier in this session`, `target refused
replayed reasoning; retrying once without it`), never blob contents. The payload
capture keeps recording the client's bytes. For reasoning the translate path
needs none of this: its renderers already drop assistant reasoning. Besides
reasoning/thinking, only the six Codex-only item types of the local rule above
are edited; every other item type is not touched.

*Live probes (2026-11-15, verbatim passthrough, through a running gateway).*
They are the evidence for the rules above.

| # | Target | Replayed history | Result |
|---|---|---|---|
| O1 | ChatGPT subscription (`gpt-5.6-luna`) | baseline | 200; reasoning item with `encrypted_content` (1976 B), `content: []` |
| O2 | ChatGPT subscription | gateway-minted reasoning (`reasoning_text`, `encrypted_content: ""`) | 400 `array_above_max_length` on `input[n].content` |
| O3 | ChatGPT subscription | its own reasoning item | 200 |
| O3b | ChatGPT subscription | its own item + non-empty `content` | 400 `array_above_max_length` |
| O4 | ChatGPT subscription | own item, tampered / garbage `encrypted_content` | 400 `invalid_encrypted_content` ("The encrypted content for item rs_… could not be verified") |
| O5 | ChatGPT subscription, `gpt-6-astra` | blob issued for `gpt-5.6-luna` (same account) | 200 |
| A1 | Anthropic subscription (`claude-haiku-4-5`) | baseline tool call, thinking on | 200; signed `thinking` + `tool_use` |
| A2 | Anthropic subscription | thinking with `signature: ""` (gateway-minted), tool loop | 400 ``messages.1.content.0: Invalid `signature` in `thinking` block`` |
| A3 | Anthropic subscription | tampered signature, tool loop | 400, same message |
| A4 | Anthropic subscription | thinking block removed, tool loop, thinking **on** | 200 |
| A5 | Anthropic subscription | thinking block removed, tool loop, thinking off | 200 |
| A6 | Anthropic subscription, `claude-haiku-5-5` | block signed for `claude-haiku-4-5` (same account) | 200 |
| L1 | local Qwen (vLLM-served), `/v1/messages` | signed Anthropic thinking | 200 |
| L2 | local Qwen, `/v1/messages` | `redacted_thinking` | 200 |
| L3 | local Qwen, `/v1/responses` | ChatGPT reasoning (encrypted only) | 400 `Encrypted content is not supported. (parameter=input)` |
| L3g | local Gemma (llama.cpp-served), `/v1/responses` | ChatGPT reasoning (encrypted only) | 400 `item['content'] is empty` |
| L4 | local Qwen, `/v1/responses` | reasoning with `reasoning_text`, no encryption | 200 |
| L5 | local Qwen (vLLM and llama.cpp, 2026-12-08), `/v1/responses` | an `additional_tools` item | 400 vLLM `Unsupported input item type: additional_tools (parameter=input)`, llama.cpp `Cannot determine type of 'item'` |
| L6 | local Qwen (both), `/v1/responses` | `custom_tool_call` + `custom_tool_call_output` (string or content-part `output`) | 400, same messages for the item type |
| L7 | local Qwen (both), `/v1/responses` | a `web_search_call` item | 400, same |
| L8 | local Qwen (both), `/v1/responses` | an `item_reference` item | 400, same |
| L9 | local Qwen (both), `/v1/responses` | the L6 pair as `function_call` (`arguments` `{"input":…}`, extra `id`/`status`/`namespace`) + `function_call_output` (string or list `output`) | 200 |
| L10 | local Qwen (both), `/v1/responses` | `phase` on assistant messages, developer messages, `include`, `client_metadata`, `prompt_cache_key`, top-level `tools` of type `custom`/`namespace`/`web_search` | 200 (whether those tools are usable was not probed) |
| L11 | local Qwen (both), `/v1/responses` | a `compaction` item (`encrypted_content`) | 400, same messages for the item type |
| V1 | OpenAI **api-key** target | any of the above | VERIFY-LIVE: not probed (expected to behave like O2-O4) |
| V2 | Anthropic **api-key** target | any of the above | VERIFY-LIVE: not probed (expected to behave like A2-A4) |
| V3 | switch between **two accounts of one vendor** | the other account's blob | VERIFY-LIVE: not probed (expected like O4/A3: a foreign account's blob cannot be decrypted or verified, so step 2 recovers) |

Consequences: a model change within one account needs nothing (O5, A6); dropping
a thinking block in a tool loop is accepted even with thinking on (A4), so
`thinking` is never switched off; vendor to local breaks without the rules on the
Responses endpoint (L3, L3g) and not on Messages (L1, L2). The step 1 and step 2
rows for the api-key targets follow the same code path as the subscription ones
and are covered by the unit and integration tests; only the vendor's live
behavior is unverified.

**The panel's live figures are no longer part of the trade-off — except where
the wire cannot honestly supply them.** Choosing `passthrough` used to cost the
running-connections panel's live TTFT and tokens/sec entirely: the per-request
counter was allocated only on the translate path, so every in-flight
`/v1/responses` and `/v1/messages` row read "not measured". A **streaming**
passthrough request now carries that counter, fed from the frames the usage
scanner is already parsing, so what `passthrough` costs is only what its own
wire cannot supply — and on the Responses shape what the wire supplies now
depends on one operator opt-in. Without `timings_per_token` on the outgoing body
there is **no** mid-stream token count and **no** mid-stream rate: the `*.delta`
partials carry no usage object, and the terminal `response.completed` frame is
what finally lands one. With it, those same partials carry llama.cpp's own
`timings`, and the row gets both an upstream-reported rate and an
upstream-reported count while the request is still running — the count on a
column that ships **hidden**, which an operator who has never changed that
panel's columns reveals from its column menu. The flag reaches the body either
because the **client** set it, in which case it is relayed untouched, or because
the application's (or runtime spec's) `responses_live_timings_enabled` opt-in is
on and the request is a streaming `/v1/responses` passthrough to a `llama_cpp`
upstream. A **buffered** response still gets nothing at all, having no frames to
time. The per-flavor detail, the five conditions that gate the injection plus the sixth ANDed at its call site, and
the two rules that keep it honest — a relayed body is augmented only where the
operator asked and never over a value the client set itself, and no in-flight
figure ever becomes a routing input — are in [Telemetry, Usage Analytics &
Observability
§8.4.3](telemetry-usage-observability.md#843-running-connections-active-requests).

**The two decision endpoints have modes of their own**
([ADR-098](../09-architecture-decisions.md#adr-098--openai-decisions-a-request-flavor-decision-modes-a-probe-written-decision_openai-capability-and-a-system-one-translator-phase-2-of-373), migration 107
`application_decision_modes`). `decisions_mode` governs `POST /v1/decisions` and takes a
fourth value besides the three above, `auto` (`routing.EndpointModeAuto`, valid for
this field only); `systemone_mode` governs `POST /v1/systemone` and, since Phase 4
([ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373)), takes the same four values: `auto`, `passthrough`, `translate` (System One in, the
upstream's OpenAI `/v1/decisions` out, §3.9 items 11-12) and `disabled`. Both take a fifth value, `emulate`, since
[ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380) part 2 (the chat model answers by emulation, §3.10 item 14; never a `responses_mode` or `messages_mode`,
where it stays `*.endpoint_mode_invalid`). Both live on applications and on
`server_agent` runtime specs next to `responses_mode`/`messages_mode` and follow the same
**effective-value rule**: `routing.EffectiveFields` takes the spec's values when the
mapping has one, the application's otherwise, onto `Target.DecisionsMode` and
`Target.SystemOneMode`. Defaults differ from the coding-agent pair: an absent or blank
`decisions_mode` is `auto`, and so is an absent or blank `systemone_mode` for a **new** row (it was
`passthrough` before Phase 4), written by the portal service on create and on every runtime-spec write.
Migration 107 backfilled the existing rows, and **existing `systemone_mode: passthrough` rows keep their stored
value**: the Phase 4 change needs no migration. The route-aware candidate filter (§3.9 item 11) keeps a stored
`passthrough` without the `decision` verdict out of an ordinary application's `/v1/systemone` candidates, so such a
row routes as it did in Phase 1; a `server_agent` candidate is judged after the resolve.

| Mode | `decisions_mode` (`/v1/decisions`) | `systemone_mode` (`/v1/systemone`) |
|---|---|---|
| `auto` | passthrough when the mapping has `decision_openai: yes`, else translate to System One | passthrough when the mapping has `decision: yes`, else translate to OpenAI Decisions when it has `decision_openai: yes` on a passthrough-capable kind |
| `translate` | always translate to System One; needs `decision: yes` | always translate to the upstream's `/v1/decisions`; needs `decision_openai: yes` on a passthrough-capable kind; **refused at save** for `llama_cpp`, `vllm_sr` and `strata` |
| `passthrough` | always pass through to the upstream's `/v1/decisions`; needs `decision_openai: yes` | always pass through to the upstream's `/v1/systemone`, the Phase 1 relay; needs `decision: yes` |
| `emulate` | emulation on the mapping's chat model, no verdict; only for a token with `decisions_emulation`, on a `DecisionEmulationCapableKind`; **refused at save** for any other kind | the same |
| `disabled` | not served | not served |

The effective-served rule has the same two halves, with the mode half split around the
resolve (§3.10 item 3): the flavor half is `decisions ∈ APIFlavors`; an **ordinary**
application whose mode for the request's flavor is `disabled` is removed at candidacy
(`applicationServesEndpoint`: `openai_decisions` reads `DecisionsMode`, the coarse
`decisions` reads `SystemOneMode`), so the model is `404 routing.no_model_route` when
nothing else serves it; a **`server_agent`** application is never removed there, its resolved
spec decides after the resolve: `404 decisions.endpoint_disabled` /
`404 systemone.endpoint_disabled`. The listings and the unknown-model redirect read the
**effective** modes instead, for an ordinary application and a `server_agent` spec alike:
a model's `decisions` flavor (`routing.MappingServesAPIFlavor`, on `/api/portal/models`,
`/v1/models` and every per-flavor listing) means **at least one** decision endpoint is
served (effective `systemone_mode` or `decisions_mode` has a route that is not `disabled`, an `emulate` one only for an opted-in token);
`GET /v1/systemone/models` lists by the effective System One route (§3.9 items 5 and 11); and the
redirect's `ModelOffering.Callable` judges a name per endpoint
(`routing.MappingServesDecisionEndpoint`): `/v1/decisions` asks under the fine
`openai_decisions` (`offeringFlavor`) and is judged by the decisions **route** (`routing.EffectiveDecisionsRoute`), `/v1/systemone` by
the System One **route** (`routing.EffectiveSystemOneRoute`), each on the effective kind with both verdicts assumed `yes` where
the listing has none and an `emulate` route counted only for an opted-in token (`GET /v1/systemone/models` and the portal's `systemone_route` read the System One route too). A name whose endpoint is disabled stays `Existing`, the "exists but you
cannot call it" case `UnknownModelRedirectBlocked` redirects. A forced mode whose verdict the mapping lacks is `404
routing.model_not_capable` after the resolve (no re-selection), and `routing.EffectiveDecisionsRoute`
is the one function that maps the effective kind, mode and verdicts to a route (for a kind without a native
`/v1/decisions` route, `llama_cpp`, `vllm_sr` and `strata`, a `decision_openai` verdict is ignored, so `auto`
translates and a stale forced `passthrough` is `404 routing.model_not_capable`, §3.10 item 11).
`passthrough` is **refused at save for `llama_cpp`** (no `/v1/decisions` route) **and for `vllm_sr`** (its `/v1/decisions` is the System One alias, §3.10 item 11) **and for `strata`** (no `/v1/decisions` route either, [ADR-111](../09-architecture-decisions.md#adr-111--strata-one-type-string-for-an-application-and-a-runtime-spec-a-main-last-gpu-placeholder-and-an-opt-in-windows-job-object-process-tree)):
`application.decisions_passthrough_unsupported` (400, the request supplied the type),
`application.decisions_passthrough_conflict` (409, an update that sends no `type` and
collides with the stored one) and `runtime_spec.decisions_passthrough_unsupported` (400,
the spec's effective type). **`systemone_mode: translate` is refused for the same two kinds**
(they have no OpenAI `/v1/decisions` to translate to, §3.9 item 11) with
`application.systemone_translate_unsupported` (400), `application.systemone_translate_conflict` (409)
and `runtime_spec.systemone_translate_unsupported` (400), by the same rules. A save that sends **both** an incapable `decisions_mode`
(`passthrough`) and an incapable `systemone_mode` (`translate`) for such a kind is refused once, with one message that names both modes; the HTTP status and
code are the decisions refusal's (the error matches both sentinels, and the mapping reads the decisions row first). An application **retyped** to `llama_cpp`, `vllm_sr` or `strata` with a stored
`passthrough` (decisions) or `translate` (System One) is reset to `auto` rather than refused (the "clear when the type cannot carry
it" rule `responses_live_timings_enabled` follows). **`emulate` is refused for a kind that is not
`routing.DecisionEmulationCapableKind`** (`refuseIncapableDecisionEmulation`, one sentinel for both modes, the message naming either or
both): `application.decision_emulation_unsupported` (400, the request supplied the type), `application.decision_emulation_conflict` (409,
the stored type; this refuses `emulate` on the `server_agent` application type, whose emulation is set on the runtime spec) and
`runtime_spec.decision_emulation_unsupported` (400, the spec's effective type read **with its args**, so `sglang serve --model-type omni`
counts as `sglang_omni`); a stored `emulate` is reset to `auto` per mode on a retype to such a kind when the request does not send that
mode. An unrecognized mode is
`application.endpoint_mode_invalid` / `runtime_spec.endpoint_mode_invalid`, for either field. API shapes are in [HTTP API
Surface](../reference/api-surface.md#decision-endpoint-modes-decisions_mode--systemone_mode).

## 7. Streaming lifecycle

```mermaid
sequenceDiagram
    participant C as Client
    participant G as Gateway (completeStream*)
    participant P as Provider (upstream)

    C->>G: POST /v1/responses (stream:true)
    G->>G: liftInferenceDeadlines(w)<br/>(clear 30s read/write deadline)
    G->>G: Resolver.Resolve → Target
    G->>C: 200 + text/event-stream headers
    G->>P: CompleteStream(ctx, target, req, emit)
    activate G
    Note over G: idle watchdog timer armed<br/>(streamIdleTimeout, default 120s, 0 = disabled)
    loop per upstream chunk
        P->>G: StreamEvent{text_delta / tool_call}
        G->>G: watchdog.Reset(idle)
        G->>G: SetWriteDeadline(now+idle)
        G->>C: SSE frame (edge-specific shape, §5/§3)
    end
    P->>G: StreamEvent{completed, Usage, FinishReason}
    deactivate G
    alt normal completion
        G->>C: terminal frame(s) + [DONE] (Chat Completions only)
    else idle timeout (watchdog fired)
        G->>C: error frame (provider.stream_idle_timeout)
    else client disconnected
        G->>G: r.Context().Err() != nil — write nothing (socket gone)
    else upstream/provider error
        G->>C: error frame (mapped error code)
    end
    G->>G: recordUsage (usage/cost/energy)
```

`completeStream` / `completeStreamResponses` / `completeStreamAnthropic`
(`internal/gateway/inference_complete.go`) share this machinery — the common
per-stream session (`beginStream`/`streamSession`) lives in
`internal/gateway/stream_session.go`; only the SSE frame shapes
differ:

| Edge | Frame shape | Terminal |
|---|---|---|
| Chat Completions | `data: {"object":"chat.completion.chunk",...}` | `data: [DONE]` |
| Responses | named events (`response.created`, `.output_item.added`, `.output_text.delta`, `.reasoning_text.delta`, `.function_call_arguments.delta/.done`, `.output_item.done`, `.completed`/`.failed`), each with an incrementing `sequence_number` | connection close after `response.completed`/`.failed` — **no** `[DONE]` |
| Anthropic Messages | named events (`message_start`, `content_block_start/_delta/_stop`, `message_delta`, `message_stop`) | connection close after `message_stop` — **no** `[DONE]` |

**Idle watchdog vs. total deadline.** `OP_AI_GATEWAY_STREAM_IDLE_TIMEOUT`
(default `120s`; an explicit `0`/negative value disables it — unbounded, ended
only by client disconnect) bounds *inactivity*, not total stream duration: the
watchdog timer is reset on every event the provider emits, so an arbitrarily
long but continuously-producing stream never times out. `http.ResponseController`
(`SetReadDeadline`/`SetWriteDeadline`) is used for two distinct purposes:
`liftInferenceDeadlines` clears the connection's default 30s read/write
deadline entirely for all eight POST inference endpoints at request start (a
large multimodal upload can take longer than 30s to arrive; the bearer live relay of §3.8 and the portal's
`POST /api/portal/voice-chat-ticket` call it too, the latter before its co-load gate, which can wait on a cold start for up to
`OP_AI_GATEWAY_VOICE_COLOAD_TIMEOUT`, and a write deadline left armed would drop the connection instead of delivering the ticket or the refusal;
the portal's `POST /api/portal/voice-chat-synth` does as well, so a long synthesis is not cut off on its way to the browser), and the streaming
handlers then re-arm just the write deadline to `now + idle` before every SSE
write — so a stalled real socket (as opposed to an idle *upstream*) is still
caught, without needing a second timer. **No provider `CompleteStream`
implementation applies a total deadline of its own** (`internal/provider/ollama.go`,
`internal/provider/openai_compatible.go`): only `Complete` (the non-streaming
path) wraps `ctx` in `context.WithTimeout(target.Timeout)`; a stream is
cancelled only by its caller or by the client's own disconnect. The caller's
cancellation sources are the idle watchdog above, a benchmark stream's own
watchdog (§7.2), and any deadline or cancellation on the caller's own context,
such as a capacity level's budget or the model warmer's 60 s ceiling.

`/v1/images/generations` and `/v1/images/edits` sit entirely on the *other* side
of that split: each pins `Stream` to `false`, so it always takes the buffered
branch and is bounded by `target.Timeout` alone, with no idle watchdog at all. Because a diffusion
request can legitimately occupy that whole budget without emitting anything,
the application's `timeout_ms` is the only thing standing between a working
long generation and a cancelled one — see §3.4. A **one-shot** `/v1/audio/speech` is on that
side too: it never sets `Stream`, so a long synthesis is bounded by the application's
`timeout_ms` alone (§3.6). A **streamed** speech call (a `mode=streaming` model asked with
`stream: true`, §3.6 item 3, [ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives)) takes the streaming side exactly as a
streaming transcription does: it sets `Stream`, so the idle watchdog governs once audio
flows, behind the same **first-byte grace** (the larger of `timeout_ms` and the idle timeout,
so a cold `mode=streaming` model's time to first audio is not cut short), and the relay
forwards no `Content-Length`. Its copier hands each chunk to a byte-counting scan only
**after** the chunk was written and flushed, so the stream is as unbuffered as without it;
what the scan counts is what the call is billed on (§3.6 item 6). A **buffered**
`/v1/audio/transcriptions` is on that side too, its `timeout_ms` covering the buffered read
of the response body and the first call after a model load, which pays the model's warm-up
(§3.7). A **streaming** transcription, by contrast, sets `Stream` and takes the streaming
side: it rides the idle watchdog once deltas flow, with a **first-byte deadline grace**
beforehand — its budget the larger of `timeout_ms` and the idle timeout — so a cold
`mode=streaming` model's time-to-first-token is not cut short (and when the idle timeout is
disabled the relay is left unbounded, the portal run's own deadline bounding that path;
§3.7 item 11, [ADR-065](../09-architecture-decisions.md#adr-065--streaming-transcription-the-gateway-relays-the-sse-for-a-streaming-model-gated-by-a-transcription_streaming-verdict-with-a-retry-buffered-on-500-safety-net-bills-the-streamed-call-from-the-wav-header-and-the-portal-chat-run-streams-the-transcript)).

The control plane (every `/api/portal/*`, `/api/admin/*`, `/api/system/*`
handler) keeps the server's default 30s `ReadTimeout`/`WriteTimeout` (60s
`IdleTimeout`) unmodified — only the inference/streaming paths, and a handful
of other genuinely long-lived responses (log/usage/benchmark SSE, and the live-transcription
WebSocket, whose upgrade hijacks the connection, §3.8), lift them.

### 7.1 Cold loads and long prefills are the same failure class

A model that is not yet loaded, and a warm model with a very long prefill, both
produce the same thing on the wire: **a silent window with no bytes.** Which
timer bounds that window — and whether raising it helps at all — depends on the
path, and the distinctions below are the reason the
[agent-managed model runtime](agent-runtime-manager.md) exists at all.

- **Non-streaming requests of every upstream type are bounded by
  `Target.Timeout` = the application's `timeout_ms`, a TOTAL deadline that
  upstream activity never resets** (`openai_compatible.go`, `ollama.go`, and the
  buffered `native_passthrough.go`). At the stock 30 s default, the client gets
  `502 provider.timeout` on **every** cold load longer than 30 s. Treating
  `timeout_ms` as an idle timeout leads to the wrong remedy for every cold-load
  report.
- **Streaming requests are bounded by the idle watchdog above.** On the
  *translate* path the client sees a 200 followed by a terminal idle-timeout
  frame (`provider.stream_idle_timeout` on Chat Completions and Responses, an
  Anthropic `error` event on Messages); the *native* path failing before headers
  reports `502 provider.unavailable`, which is **mislabelled** — a separate fix.

Four secondary traps on the same path are still live and explain field symptoms
whose causes are elsewhere than where they appear:

| Trap | Field symptom |
|---|---|
| The application health probe has a **3 s** timeout and flips a *blocking* application unreachable after **one** failed cycle. | A server drops out of routing entirely if that is its only application — and can then never warm up. |
| The benchmark streams' idle budget (**120 s** by default) ends a silent cold load on an upstream that sends nothing before its first event; behind the agent router, whose `: keepalive` comments count until then, the bound is the larger of the application's `timeout_ms` and the idle budget (§7.2). | On such an upstream, a model that loads in more than ~2 minutes never records a `load_time_ms`. |
| `warmCallTimeout` is hardcoded at **60 s**, defeating climb-up warming for large models (spun off as a separate fix). | Large models are never warmed. |
| Swap-protection routes a concurrent same-model request to a **second server**. | The same model is loaded twice. |

Because `timeout_ms` is a total deadline on a non-streaming request, the
**`server_agent` application type defaults it to 600000 ms (10 minutes)**
instead of the stock 30000. At 30000 every non-streaming request that meets a
cold managed-model load longer than 30 s fails reproducibly, and a benchmark
stream (the Load's included) gets no keepalive credit against the default
120 s idle budget, so its silent cold start ends at that budget (§7.2). The
**`stable_diffusion_cpp`** type defaults to the same 600000 ms for its own
reason: an image request is one buffered call governed by this total alone
(§3.4), a 512x512 generation measured about 17 s, and the server's own limits
permit far larger ones. The **`audio_cpp`** type defaults to 600000 ms for the same
reason: a speech request is one such call (§3.6), and a long input can take longer
than 30 s to synthesize.
`normalizeApplicationTimeoutMS(appType, timeoutMS)` preserves any non-zero value
and maps zero to the type's default, so the default is re-applied on a retype and
when an update sends `timeout_ms: 0`; note the ordering dependency, that
`UpdateApplication` calls it **after** assigning the new type, so a single PATCH
that both retypes to `server_agent` and sets `timeout_ms: 0` gets the *new*
type's 600000. Normalising that value back to 30000 "for consistency" brings
both failures back. The portal additionally warns when an application's `timeout_ms`
is below the largest `startup_timeout_seconds` among its enabled
mappings — **the agent runtime alone does not heal the 30 s case**, because the
gateway's timer keeps running while the agent's router holds the request.

The agent's router emits SSE keepalive comments during a silent streaming window,
which re-arms the **native passthrough** watchdog (byte-based), nginx's timer
and, up to a bound, the **benchmark streams'** watchdog (§7.2), but **not** the
translate path's watchdog (event-based, and its scanner skips SSE comment lines)
and **not** the non-streaming total deadline. Whether a live translate stream
actually breaks off on a cold start behind the router has not been measured
([Risks & Technical Debt
§11.1](../11-risks-and-technical-debt.md#111-operational-risks)). The real
gateway-side fix for live requests — deadlines computed from measured
`load_time_ms` and `prompt_tokens_per_second` × a prompt estimate, using the
authoritative loaded-state the agent now provides, plus the double-load vector —
is deliberately deferred to a later routing-integration sub-project.

**Immediate operator relief, independent of that work:** raise `timeout_ms` on
applications serving large models, and raise `OP_AI_GATEWAY_STREAM_IDLE_TIMEOUT`
— at the cost of detecting genuine hangs later.

### 7.2 The benchmark stream watchdog

The streams the gateway sends straight to a provider, outside the inference
endpoints — the load run, the context probe, the VRAM probe, the speed,
capacity and vision benchmarks, the cold pass's sibling swap and the model
warmer — go through one watchdog helper, `watchBenchmarkStream`
(`internal/gateway/benchmark_stream_watchdog.go`), behind `streamOnce` and
`streamCollect` (`internal/gateway/benchmark_runner.go`). Such a stream has no
client whose disconnect could end it, so the helper is always on. A Load or VRAM
probe of an images-only agent child sends no stream, and so passes through no
watchdog (below). The helper works with two timers:

- **The idle timer** runs for `OP_AI_GATEWAY_STREAM_IDLE_TIMEOUT`, or for
  2 minutes (`benchmarkDefaultStreamIdle`) when that is `0` or negative, and
  every event the provider emits resets it, as on the translate path.
- **The first-data timer** runs for the first-data budget, the larger of the
  target's `Timeout` (the application's `timeout_ms`) and the idle budget. It is
  armed only when that budget exceeds the idle budget: by default 600 s for a
  `server_agent`, `stable_diffusion_cpp` or `audio_cpp` application, while a stock
  application's 30000 ms, against the default 120 s idle budget, leaves the
  budget at the idle budget and arms nothing.
  While it is armed and nothing has been emitted, every SSE comment line (the
  router's `: keepalive`, reported by the provider through
  `provider.WithStreamActivity`) also resets the idle timer. The first emitted
  event stops the first-data timer and ends that credit. From then on only
  events count, which matches the router: it sends no keepalive once the
  child's first byte flows. When the budget equals the idle budget, a comment
  counts for nothing, exactly as on the translate path.

So a stream that produces data has no total cap, and a stream that only
keepalives hold open ends at the budget
([ADR-010](../09-architecture-decisions.md#adr-010--streaming-idle-watchdog--lifted-deadlines-no-total-cap)).
That also bounds a start queued with `admission_wait_timeout_seconds: 0`, which
the router heartbeats with no end of its own. The credit needs an idle budget
above the router's 10 s heartbeat interval; with a smaller one the idle timer
fires between two keepalives. Only the OpenAI-compatible client reports comment
lines: an Ollama stream is NDJSON and gets no credit.

The helper maps its own two timers to errors that wrap `provider.ErrTimeout`:

| Text | When |
|---|---|
| `provider.timeout: benchmark stream: no data for <idle> (OP_AI_GATEWAY_STREAM_IDLE_TIMEOUT)` | the idle timer fired, or the first-data timer fired before any keepalive was credited |
| `provider.timeout: benchmark stream: no first data within <budget> although the upstream kept the connection alive (max of the application's timeout_ms and the idle budget)` | the first-data timer fired after at least one credited keepalive |

For a Load or VRAM-probe attempt, `<budget>` in that second row can be less than
max(timeout_ms, idle budget): the load loop (below) cuts each attempt's
first-data budget to what remains of its own bound, so the printed duration
can be shorter than the parenthetical's formula while the parenthetical still
names it.

A cancellation from outside the helper comes back as the provider reported it:
a capacity level's own budget and the warmer's 60 s ceiling (`warmCallTimeout`)
still end their streams on their own terms.

**The load core bounds its whole retry loop with one deadline.**
`ensureResidentForRun`, which the load run and the VRAM probe share, retries a
503 (`ErrUpstreamStarting`) in `loadUntilServable`
(`internal/gateway/load_runner.go`) until the larger of 5 minutes
(`coldLoadResidentMaxWait`) and the first-data budget has passed: 10 minutes at
the 600000 ms default. Each attempt gets the first-data budget cut to what
remains of that deadline, but never less than the idle budget, so an attempt
started near the deadline can overrun it by at most one idle budget. Once no
more than one retry gap remains, the loop returns the last 503. Neither of the
helper's two errors is retried. The run holds the server's benchmark
reservation for as long as it waits: the server is excluded from routing, and
its launch-spec writes are refused, so `admission_wait_timeout_seconds` cannot
be changed until the run ends, and a lower `timeout_ms` applies only to the
next run. A Load of a spec whose `admin_state` is already `force_stopped` is
refused before the reservation, with 409 `benchmark.spec_force_stopped`; one
stored after that check, which the router answers with an immediate 503, keeps
the Load retrying until the deadline.

**A speed run's cold pass after a stop of its own target runs through the same
loop.** When a manual speed or both run has force-stopped its own target before
the cold pass, in this target's stop-all or in an earlier target's whose clear
was written ([Agent-Managed Model Runtime
§11.10](agent-runtime-manager.md#1110-load-time-of-an-agent-model-the-stop-all-the-temporary-unpin-and-the-override-lease)),
the router answers 503 `runtime.admission_blocked` until the clear reaches the
agent. The cold pass is then `loadUntilServable` around one stream per attempt
(`coldPassAfterStop`), under the same bound and with each attempt's first-data
budget cut the same way, and it records the time to first token of the attempt
that was served, which includes the whole start. A failure reads
`cold pass after the benchmark's stop: <provider error text>`. Every other cold
pass is one stream: a model server that answers 503 while it loads would lose
part of its load from the served attempt's time to first token.

**An images-only agent child is loaded through the router's ensure route
instead.** For a Load or VRAM probe of such a mapping on an agent that declares
`runtime_ensure`, each attempt of the same loop is one bodiless
`POST /ensure/{model}` (`provider.RuntimeEnsurer`), which the router answers
once the child is healthy or its start failed
([ADR-046](../09-architecture-decisions.md#adr-046--a-request-scoped-router-ensure-route-start-a-managed-child-without-forwarding-a-request)).
The attempt runs under the loop's deadline itself, through
`context.WithDeadlineCause` with a cause the loop owns (`errLoadLoopBound`), and
the provider arms no timeout of its own. The router sends no keepalive on this
route, so there is nothing for a watchdog to credit, and none of the bundled
hops between the gateway and the router has an idle timer to trip. A proxy an
operator adds in between must allow the whole wait, or it cuts the attempt
([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).
A 503 is retried as above.
A failed ensure is recorded (`loadEnsureError`) in one of four texts. The
loop's own deadline ends the load with
`provider.timeout: not running within <loop bound> (the larger of 5 min and the stream budget); a start already under way may still come up`,
but only when the provider reports the timeout: a router answer that lands at
that deadline, such as a last 503, keeps its router code. A failure that
carries one of the codes the route answers reads
`<router code>: <hint> (<provider text>)`. A 2xx without `"status":"running"`,
or one cut short, reads
`provider.invalid_response: the agent's ensure route answered without "running"`.
Any other failure keeps the provider's own text, such as
`provider.timeout: ensure route: context deadline exceeded` for a deadline that
is not the loop's own
([Agent-Managed Model Runtime
§11.9](agent-runtime-manager.md#119-manual-runs-on-an-images-only-mapping)).

### 7.3 An agent's in-stream failure on the native passthrough

A streamed request to an agent-managed (`server_agent`) target can fail after the
agent's router has already committed `200` and SSE headers, for example a start
that dies while the router sends `: keepalive` heartbeats. The router then ends the
stream with one terminal frame,
`data: {"error":{"code":"runtime.<…>","message":"…"}}`, with no `event:` line and
no `type` ([Agent-Managed Model Runtime
§4.4](agent-runtime-manager.md#44-streaming-heartbeats-and-the-lazy-200)). Relayed
verbatim, that frame is no event an Anthropic or Responses client knows: Claude Code
saw a stream without `message_start`, and Codex saw a stream closed before
`response.completed` and dropped the agent's message.

The native passthrough relay therefore translates it, for a streamed
`anthropic_messages` or `openai_responses` request to a `server_agent` target only
(`agentStreamErrorFilter`, `internal/gateway/agent_stream_error.go`):

| Flavor | What the client gets in place of the agent's frame |
|---|---|
| Anthropic Messages | `event: error` with `{"type":"error","error":{"type":<t>,"message":"<code>: <agent message>"}}`; `<t>` is `overloaded_error` for `runtime.admission_blocked`, `runtime.instance_busy`, `runtime.instance_no_capacity`, `runtime.cluster_not_ready`, `runtime.cluster_member_unreachable` and `runtime.start_timeout`, `api_error` for every other code |
| Responses | `event: error` with `{"type":"error","code":<code>,"message":<agent message>,"param":null,"sequence_number":…}`, then `event: response.failed` shaped like the translate path's own (`status: "failed"`, `error: {code, message}` with the agent's code). Its `response.id` is the one from a relayed `response.created`, else `resp_<gateway request id>`. The `response.failed` is sent without a prior `response.created` too, because Codex ignores a bare `error` event and reads only `response.failed` |

Chat Completions never takes the native passthrough, and OpenAI's own chat stream
error already has the agent's `data: {"error":…}` shape.

Only the agent's exact shape is recognized: one `data:` line whose JSON is an object
with the single key `error`, holding exactly a string `code` that begins `runtime.`
and a string `message`. A model server's own error frame, which carries no
`runtime.` code, passes unchanged, and so does every frame from a target that is not
agent-managed. Every other byte, the `: keepalive` comments included, is relayed
unchanged and as soon as it arrives. The one exception is an event that opens like
`data: {"error":`: it is held until it ends (at most 64 KiB) and is then written
whole.

`runtime.upstream_gone` also carries a non-2xx the child itself answered after the
router had committed `200`, such as a model server's `400` for an over-long context.
It becomes `api_error`, so an Anthropic client may retry without streaming where it
would otherwise have seen an invalid-request error. That is no worse than before:
the verbatim frame was not readable as an error either.

A captured response (`respBuf`) holds the bytes the client received, so it shows the
translated error event, not the agent's raw frame.

The usage row records the request as failed: status `error`, the agent's code as the
error code, `http_status` the `200` that was on the wire, and no tokens. An idle
timeout, a client disconnect or a copy error that ends the same stream keeps its own
code.

What the clients do with the translated event (verified against Claude Code 2.1.311
and Codex 0.137.0 through a gateway relaying a loopback agent stub):

- **Claude Code**, with `api_error`, logs
  `Error streaming, falling back to non-streaming mode: <the error event>` and retries
  the turn without streaming at once. With `overloaded_error` it first retries the
  stream twice ("Mid-stream 529 before content — retrying streaming") and then falls
  back. Without the translation it fell back the same way, logging only
  `Stream completed without receiving message_start event`, so the agent's code
  and message never reached its log.
- **Codex** reports `stream disconnected before completion: <agent message>` and
  reconnects up to five times, as for any retryable failure. Without the translation
  it reported `stream closed before response.completed`.

## 8. Provider clients

| Client | `internal/provider/*.go` | `Complete` | `CompleteStream` | `NativeProxyClient` | `ModelLister` |
|---|---|---|---|---|---|
| Mock | `mock.go` | echoes the request text | word-by-word chunks | canned Responses-shaped SSE; for a `/v1/images/` path, a one-image generations body (`{created, output_format, data:[{b64_json}]}`) | 2 fixed names |
| Ollama | `ollama.go` | `POST /api/chat` | `POST /api/chat` (stream:true, NDJSON) | — | `GET /api/tags` |
| OpenAI-compatible (vLLM, llama.cpp, llama-swap, LiteLLM, the server agent, stable-diffusion.cpp, audio.cpp, and the OpenAI-compatible vendor accounts) | `openai_compatible.go` | `POST {prefix}/chat/completions` | `POST {prefix}/chat/completions` (stream:true, SSE) | forwards raw body to `path` with the caller's `Content-Type` (`application/json` on every JSON endpoint) | `GET {prefix}/models`; `GET /sdapi/v1/sd-models` for `stable_diffusion_cpp` (below) |
| Native Google Gemini (a `google_native` vendor account, provider kind `vendor_gemini`) | `gemini.go` | `POST /v1beta/models/{model}:generateContent` | `POST /v1beta/models/{model}:streamGenerateContent?alt=sse` (SSE, no `[DONE]`; complete on a `finishReason`) | forwards raw body to the caller-composed `path` (reserved for the inbound Gemini endpoint, #204) | none (vendor discovery lives in the portal) |

`{prefix}` is `Target.OpenAIPathPrefix`, and **empty means `/v1`**: every self-hosted
and OpenAI vendor target leaves it empty and composes exactly the paths this table
always named, while an OpenAI-compatible vendor account sets its preset's prefix
(`/v1beta/openai` for Gemini's OpenAI shim, `/gateway` for Kilo,
[External Vendor Accounts §4.4](external-vendor-accounts.md#44-openai-compatible-vendors)).

**`ProxyNative` carries the request's `Content-Type`.** The interface is
`ProxyNative(ctx, target, path, body, contentType)`: the value is sent upstream
verbatim as the request's `Content-Type` (there is no empty-string fallback; the
method is still `POST`, and the defaults and `applyUpstreamAuth` ordering are
untouched). Every JSON caller passes `application/json`, the same value the
method used to hard-code, so a JSON passthrough is byte-for-byte what it was; the
image edit relay (§3.5) and the transcription relay (§3.7) pass the multipart type
**with its boundary**, which the upstream needs to read the body. All six implementers
(`multiplexer`, `openai_compatible`, `anthropic_messages`, `openai_responses`,
`gemini`, `mock`) thread it through. The **mock** answers any path under
`/v1/images/` — generations and edits alike — with a one-image generations-shaped
body (`{created, output_format, data:[{b64_json}]}`, a real decodable 1×1 PNG) and
`Content-Type: application/json`, so an images request round-trips end to end
without an upstream. It answers `/v1/audio/transcriptions` with the transcription
document audio.cpp returns (`{"text": ..., "timing": {"audio_duration_ms": 2000}}`,
`Content-Type: application/json`), so a transcription relay finds the duration it bills, and
`/v1/audio/transcriptions/details` with the details document (the same text and timing plus a `speaker_turns` of two
speakers and a `sample_rate`), so a diarized run has a speaker view to show without an upstream;
every other path keeps its canned Responses-shaped SSE.

The mock, Ollama and OpenAI-compatible clients also implement `Prober` (reachability probe) and, where applicable,
`LoadedModelLister`/`ModelInfoProber`/`MemoryProber`/`ModelUnloader` for the
routing/capacity subsystems — out of this chapter's scope; see [Routing & Model
Selection](routing-and-model-selection.md). One `OpenAICompatibleClient`
instance is shared across vLLM, llama.cpp, llama-swap, LiteLLM, `server_agent`,
`stable_diffusion_cpp`, `audio_cpp`, `vllm_sr` and `strata` (`cmd/gateway/main.go`) since they all speak the
same OpenAI HTTP dialect; only Ollama gets its own client for its distinct
`/api/chat` NDJSON shape. `stable_diffusion_cpp` cannot borrow the Ollama client
instead: that client does not implement `NativeProxyClient`, and the images
relay is a native passthrough; the same holds for `audio_cpp` and the speech relay.
That shared client also implements the optional `AudioCppModelsProber` capability
(`ProbeAudioCppModels`, `internal/provider/audiocpp_models.go`): a `GET /v1/models`
through the client's own transport, with the application's credential and a 1 MiB
bound, from which the gateway's health loop derives the `speech` and `transcription`
verdicts of an `audio_cpp` application ([Routing & Model Selection
§2.3](routing-and-model-selection.md#23-the-capability-gate)). A transport failure or
a non-2xx status is an error and states nothing, with one exception: a 400, 404 or 422
on the `include_params` query is retried once against the bare `GET /v1/models`, whose
2xx answer keeps the verdicts, `Loaded` and `Path` and states no language fact (issue
#298, the mitigation recorded in [§11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances));
a 2xx body that does not name the model, or cannot be read, is an empty verdict, not an
error. The same read also states
whether the model is **loaded** right now (`AudioCppVerdicts.Loaded`, from the listing's
`loaded` flag, which the verdict decode used to drop), and that gates the voices step
below.

It also implements the optional **`AudioCppVoicesLister`** capability (`ListVoices`,
`internal/provider/audiocpp_voices.go`, dispatched by the `Multiplexer` under a tracing
span): a `GET /v1/audio/voices` through the same transport, credential, 1 MiB bound and
`target.Timeout`, decoded as audio.cpp's flat `{"voices": [names]}` into name-only
`Voice` values. It never sends `?model=` (audio.cpp ignores it and lists the model it has
loaded, so the caller must have observed that model loaded before attributing the result
to a mapping). Unlike the tolerant models probe it **tells a genuine empty listing from a
failure**: a valid listing with an empty, absent or null `voices` is a success (an empty,
non-nil slice, which the health loop stores), whereas a transport failure, a non-2xx
status, or a body that cannot be read or decoded is `ErrUnavailable` and states nothing, so
a garbage or HTML 2xx never reads as "the model has no voices". A blank name is dropped
and every other name is kept verbatim, because the match upstream is exact. Its callers are
the health loop's two voices passes
([ADR-067](../09-architecture-decisions.md#adr-067--a-persistent-per-mapping-cache-first-used-for-tts-voices-fetched-while-the-model-is-loaded-change-detected-and-read-by-a-picker-and-a-fail-open-routing-filter)).

The **native Gemini client** (`GeminiClient`) is not an OpenAI-dialect client and
shares none of that path machinery. It translates the neutral request and response
through `internal/geminiwire` (a leaf package that imports only `inference`; both the
Gemini wire structs and the neutral-to-Gemini converters live there so the later
inbound endpoint can reuse them), authenticates with the `x-goog-api-key` header,
puts the model in the URL path, never follows a redirect (a custom credential header
would travel with it) and implements no `ModelLister` or `Prober`, since vendor
model discovery lives in the portal. The `Multiplexer` reaches it by `target.Provider = vendor_gemini`, set by the
resolver for a `google_native` account, which is translate-only
([External Vendor Accounts §4.5](external-vendor-accounts.md#45-native-google-gemini),
[ADR-054](../09-architecture-decisions.md#adr-054--native-google-gemini-dialect-its-own-vendor-id-and-provider-kind-selected-by-the-preset-dialect-field-over-a-leaf-translation-package)).

**Upstream model discovery is derived from the application TYPE.**
`ListModels` asks `provider.modelDiscoveryFor(type)` where to list and how to
decode: `GET /sdapi/v1/sd-models` for `stable_diffusion_cpp`, `GET /v1/models`
for every other OpenAI-compatible type. `sd-server`'s own `/v1/models` reports
the static placeholder `sd-cpp-local`, which the server does not dispatch on
(measured: a real name, a bogus name and an empty `model` return byte-identical
responses), while `/sdapi/v1/sd-models` reports the real model — and
`app_model_name` is what the mapping form, the Runtime view and the Activity
list display. Discovery is **never** derived from `loaded_models_path`: that
field answers "what is loaded right now" and has a stock value for most types
(`/props`, `/running`), so discovery read from it would disable every model
that is merely not loaded at the moment, and permanently, because reconcile
matches an existing mapping by name regardless of its status and never
re-enables one. **This type's** discovery also **fails closed**
(`decodeSdcppModelList`): an unreadable body, a bare JSON `null`, or a
non-empty list in which no entry names a model is an error, which leaves every
mapping unchanged, whereas `[]` is a real answer and disables them all. The
OpenAI decoder every other OpenAI-compatible type uses (`decodeOpenAIModelList`)
is not that strict: a body that is not JSON is an error, but a JSON `null`, an
object without `data`, or a `data` list whose entries carry no `id` decodes to
an empty list without one, and reconcile then disables every mapping of the
application. Both decoders — and the Ollama `/api/tags` decoder — read the
listing through `decodeSingleJSON`, which rejects **any bytes after the first
JSON value** (trailing whitespace aside). A `json.Decoder` stops at the end of
its first value and ignores what follows, so without this a 200 body of `[]`
followed by a reverse proxy's error page would decode as an empty listing and
disable every mapping; trailing data is therefore an error even when the first
value is a real, non-empty list, since a 200 carrying bytes after a complete
JSON document is malformed and cannot be trusted. The loaded-models probe reads
the same listing through the
`sdcpp_models` format (the type's default `loaded_models_path` is
`/sdapi/v1/sd-models`), and the two share the one function that extracts a
model name, so a mapping's name and the probe's loaded name agree by
construction — they must, because a mapping counts as loaded only when the
probe lists that same name. The probe's parser stays tolerant in the opposite
direction (an unreadable body reads as nothing loaded); discovery must not
inherit that. **"Loaded" for this type means "the server answers"**: the
server's capability document carries no residency field, and the listing names
the model identically when idle and right after a generation (measured), so an
sd mapping reads as loaded whenever its application is up, and a `loaded_only`
model group cannot constrain one ([Routing & Model Selection
§5](routing-and-model-selection.md#5-model-groups)).

`provider.Multiplexer` (`internal/provider/multiplexer.go`) dispatches every
call by `target.Provider` (never by `APIFlavor`), with **capability-dependent
fallback semantics**:

- `Complete`/`ListModels`/`Probe`/`LoadedModels` fall back to a configured
  `fallback` client (the mock, in practice) when the provider is unknown or the
  matched client lacks that optional interface.
- `CompleteStream`/`ProxyNative` **do not** fall back on a capability mismatch
  — a resolved target that can't stream or can't proxy natively is a hard
  `provider.unavailable` error, since silently downgrading a streaming/native
  request to a different provider's behavior would be surprising.

The OpenAI-compatible client also implements `RuntimeEnsurer`
(`EnsureRuntimeModel`) for the agent router's `POST /ensure/{model}`: a
bodiless POST to `ExpandModelPath("/ensure/{model}", target.ProviderModel)` with
the same upstream credential as every call, no timeout of its own, and success
only for a 2xx whose `status` is `running`. A 2xx that says anything else is
`provider.invalid_response`. A 2xx whose body cannot be read is classified by
the context: `provider.timeout` once its deadline has passed,
`provider.unavailable` when it was cancelled, and `provider.invalid_response`
only while it is live (a body cut short). A non-2xx keeps the tags
`unavailableStatus` sets — 503 `ErrUpstreamStarting`, 401/403
`ErrAuthRejected` — and, when the body is a router envelope, its code, as a
`RouterError` that unwraps to that error; the context deadline gives
`provider.timeout`, with the deadline's cause kept in the chain. The
Multiplexer dispatches it like the sd capability probe, and a provider whose
client lacks it answers `provider.unavailable`
([ADR-046](../09-architecture-decisions.md#adr-046--a-request-scoped-router-ensure-route-start-a-managed-child-without-forwarding-a-request)).

## 9. Model discovery

| Endpoint | Shape | Filtering |
|---|---|---|
| `GET /v1/models`, `/openai/v1/models` | OpenAI `{"object":"list","data":[{"id","object":"model","owned_by":"op-ai-gateway","capabilities":{"vision","image","image_edit","trained_for_tool_use"},"context_length"?,"original_model_id"?,"display_name"?}]}` — `context_length` is omitted when the window is unknown; `capabilities` is always present; `original_model_id` and `display_name` appear on a [generated Claude alias row](#91-generated-claude-model-aliases) only | `Portal.Models(token)`, kept to the rows whose `flavors` contain `openai` (`openAIModelDTOs`) — exactly the names `Portal.ModelsForFlavor(token, "openai")` lists |
| `GET /anthropic/v1/models` | Anthropic `{"data":[{"id","type":"model","display_name","created_at","original_model_id"?}]}` — `display_name` is the id, except on a generated Claude alias row, where it is the honest label and `original_model_id` is present | `Portal.Models(token)`, kept to the rows whose `flavors` contain `anthropic` (`anthropicModelDTOs`) — exactly the names `Portal.ModelsForFlavor(token, "anthropic")` lists |
| `GET /api/v1/models`, `/openai/api/v1/models` | LM Studio v2 `{"models":[{"type":"llm","key","display_name","max_context_length","loaded_instances":[{"config":{"context_length"}}],"capabilities":{"vision","image","image_edit","trained_for_tool_use"},"original_model_id"?}]}` — `max_context_length` is always present; `original_model_id` appears on a generated Claude alias row only | the same `openAIModelDTOs` rows as `/v1/models`, so it lists exactly the same names |

`ModelsForFlavor` (`internal/portal/service.go`) returns the sorted gateway
model names that have at least one **active** mapping that passes the served
rule for that flavor (below), or for a group an offerable member that does,
filtered to what the calling principal may see under
resource-group provisioning visibility — the list is intentionally **not**
filtered by a service token's model allowlist (discovery is unrestricted;
invocation is gated separately, §3/§6). It is the ids-only **reference** of
the per-flavor listings, not their production source: all three HTTP listings
read the richer `Models()` rows (next paragraph), narrowed by flavor —
`openAIModelDTOs` for the two `openai` listings, `anthropicModelDTOs` for
`/anthropic/v1/models` — because only a row carries the metadata of a generated
Claude alias ([§9.1](#91-generated-claude-model-aliases)); tests pin each
listing's ids to `ModelsForFlavor` for the same token and flavor, in order.
With no routing store configured, all three fall back to two fixed seed model
names so a fresh/dev instance always answers something (and no generated alias,
which needs the routing views). The seeds are text models: they carry
`anthropic` and `openai` and never `openai_images` (`seedAPIFlavors`, kept apart
from the listing's own flavor set on purpose).

**The two `openai` listings carry the model's context window.**
`/v1/models` and `/api/v1/models` both list from `Portal.Models(token)` narrowed
by `openAIModelDTOs` (`internal/gateway/server.go`), so each row has the
portal's `ContextSize`: the **minimum** known (`> 0`) `context_size` across the
model's offering mappings (conservative, so it never overstates when the
servers differ), and `0` when no mapping reports one (a vendor-only model, a
seed name). The two listings treat an unknown window differently, on purpose:
`/v1/models` **omits** `context_length` (a client that reads
`context_length ?? fallback` would be blocked by a `0`), while `/api/v1/models`
always writes `max_context_length`, `0` included (LM Studio's v2 contract
requires the key, and a client keeps its own default for `0`) — the two
contracts differ, so they are not harmonised. Either way the fix for an unknown
window is to set the mapping's `context_size`, by the `/props` probe or by hand.
`/api/v1/models` is reported to be decoded strictly by its clients (issue
#171), so `models` and every `loaded_instances` encode as `[]`, never `null`. `loaded_instances` holds one
`{"config":{"context_length":N}}` while the model is loaded on some offering
server and is empty otherwise. `capabilities` carries `vision`, `image` and
`image_edit` — the portal's fail-closed folds for accepting image input,
generating images and editing images — plus `trained_for_tool_use`, the
constant `true`, because the gateway tracks no per-model tool support (the one
place it drops tools is a native `ollama` application, whose client sends no
`tools` to `/api/chat`, tracked as issue #219). The same `capabilities` object
is carried on `/v1/models` too, built by one shared helper so the two listings
stay identical (issue #222); `vision` and `trained_for_tool_use` are the keys an
LM Studio client / opencode read, while `image` and `image_edit` are gateway
extensions beyond those two keys
([ADR-045](../09-architecture-decisions.md#adr-045--a-model-listing-advertises-what-dispatch-serves-one-flavor-rule-read-from-the-spec)
(h)). The v2 listing is registered under `/api/v1/models` and
`/openai/api/v1/models` only, never under `/anthropic/`, whose prefix has no OpenAI
chat-completions route a discovered model could be used with. Both are bearer-only
(`requireAnyScope`, so a service token's `llm:invoke` reaches them, like
`/v1/models`); a session cookie is not accepted.

**The portal listing's `image` means "the images endpoint would serve this
model".** `modelsResponse` AND-folds it across the model's offering mappings,
fail-closed, and a mapping counts only when it carries an `image` verdict of
`yes` **and** its route passes both flavor stages (§6): its application
declares `openai_images`, and — for a `server_agent` mapping that has a runtime
spec — so does the spec (`viewServesImages`, `internal/portal/service.go`; the
specs are read once per `server_agent` application in the listing, and a
failed read counts as not serving). A verdict alone is not enough, because
candidacy refuses an application without the flavor however capable the
mapping is. A model group's `image` is the AND of its offerable members', and
an offered alias carries its target's.

**Speech has the fold and a portal listing flag.** The same fail-closed AND exists for
`speech` (`speechFlagsByName`, `viewServesAudio`, `internal/portal/service.go`): a name
is speech-capable only when **every** offering mapping carries a `(speech, yes)`
verdict **and** passes both flavor stages for `openai_audio` (the application, and for
an agent-launched mapping with a spec, the spec), failing closed on a missing or `no`
row and on a failed spec read; a group folds over its offerable members, and an offered
alias carries its target's. It is read by the unknown-model redirect
(`ModelOffering.Capable`, [Routing & Model Selection
§2.2](routing-and-model-selection.md#22-callable-existing--and-why-the-listing-is-neither))
and is the portal model DTO's `speech` flag (`ModelDTO.Speech`, on `/api/portal/models`
including `?manage=1`), independent of `image` and `vision`, which the portal chat reads
to switch its composer to a speech turn. **Neither `capabilities` object carries it**
(`/v1/models` and the LM Studio listing keep `vision`, `image` and `image_edit`), and the
portal's Models view "Available via" column does not read it, so it cannot gate
`openai_audio` behind a verdict the way it gates `openai_images` behind `image`. The
request itself is still refused server-side (`routing.model_not_capable`); recorded in
[Risks §11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances).
**Transcription has the same fold and a listing flag of its own**
([ADR-064](../09-architecture-decisions.md#adr-064--transcription-in-the-portal-chat-is-the-fourth-run-kind-the-model-is-the-affordance-the-audio-input-lives-in-chat_blobs-and-is-relayed-multipart-over-loopback-and-the-reply-is-the-ordinary-text-turn)):
`transcriptionFlagsByName` (`speechFlagsByName`'s twin) is now in `hasCapabilityFold`, so
the unknown-model redirect takes a transcription candidate (§3.7) and the portal model
DTO's `transcription` flag (`ModelDTO.Transcription`) advertises the verdict to the chat,
exactly as `speech`; neither `/v1/models` nor the LM Studio `capabilities` object carries
it, and the Models-view column stays ungated the same way.

**A `speech_clone` refinement hides a voice-clone model from the chat picker (unless it has
presets).** The one
audio.cpp task that decides `speech` and `transcription` also decides a third row,
`speech_clone` (`clon` → yes, `tts` → no, nothing for a non-speech model), written by
both producers of the `audiocpp_models` source and folded into the portal DTO's
`speech_clone` flag (`ModelDTO.SpeechClone`, `speechCloneFlagsByName`). Unlike the folds
above it is the fail-OPEN INVERSE — an OR across a model's mappings and a group's offerable
members — because it answers "should the picker HIDE this?": a voice-clone model needs a
reference voice a text-only speech composer cannot supply, so the chat excludes it (§12),
while `speech` stays `true` so the direct `/v1/audio/speech` endpoint still serves it to a
bearer client that can. It gates no route, no request requires it, and it is absent from
`/v1/models` and the LM Studio listing, like `speech` and `transcription`
([ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs) (h), issue #252).
**A clone model with configured presets is the exception** ([ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred), issue #301): its
audio.cpp child lists the presets, so a request naming one needs no reference voice. A second flag,
`speech_clone_voices` (`ModelDTO.SpeechCloneVoices`, `speechCloneVoicesByName`, always present), is the
offer-direction twin and the **fail-closed AND** of the pair: true only when **every** clone-audio
mapping of the name (one that is `(speech_clone, yes)` and would serve audio) has a non-empty cached
voices list, AND-ed across a group's offerable members and inherited by an alias. The picker offers a
speech model when `speech && (!speech_clone || speech_clone_voices)`, so a name that mixes a preset
clone with a reference-only clone stays hidden (a send could route to the reference-only mapping),
and a store error reading the voices cache keeps every clone model hidden. It too gates no route.

**The portal listing carries `openai_images` and `openai_audio`; `/v1/models`
deliberately carries neither.** Every listing keeps only the coarse flavors it knows
(`knownAPIFlavors`: `anthropic`, `openai`, `openai_audio`, `openai_images`), so a model
that is served only under `openai_images` reaches the portal's model DTO with
`flavors: ["openai_images"]` — which is what lets the portal chat offer it
(§12) — and a speech-only or transcription-only model with `flavors: ["openai_audio"]`,
which the portal chat offers when it carries `speech: true` (and not `speech_clone: true`,
unless `speech_clone_voices: true`, §12) **or** `transcription: true`
(its rule needs `openai`, or `openai_images` with `image`, or `openai_audio` with a
non-clone or preset-clone `speech` or with `transcription`), so a transcription-only model is offered as a
transcription turn.
`/v1/models` keeps
only the rows that carry `openai`, so the same models are **not** listed there (nor in
`/api/v1/models`): that listing is what an external OpenAI client fills its *chat*
picker from, and an images-only or audio-only model offered for chat would fail.

**Every listing's flavors follow the rule dispatch follows.** A model's
`flavors`, and the per-flavor filters behind the listings — `/anthropic/v1/models`
through the `anthropic`-flavored `Models()` rows (`anthropicModelDTOs`),
`/v1/models` and `/api/v1/models` through the `openai`-flavored ones
(`openAIModelDTOs`), all pinned to `ModelsForFlavor` — hold the flavors under
which at least one of its mappings passes the served rule ([Routing & Model Selection
§2.2](routing-and-model-selection.md#22-callable-existing--and-why-the-listing-is-neither),
[ADR-045](../09-architecture-decisions.md#adr-045--a-model-listing-advertises-what-dispatch-serves-one-flavor-rule-read-from-the-spec)):
`openai` when the application declares it and the effective flavors — the
runtime spec's for a `server_agent` mapping with a spec, the application's
otherwise — are neither images-only nor audio-only, the two checks the text translate
dispatch makes (§6), so a spec of `["anthropic"]` or `[]` stays listed under `openai`;
`anthropic` when the application and the effective flavors both declare it and
the effective messages mode is not `disabled`; and `openai_images` (or
`openai_audio`) when the application and the effective flavors both declare it. A group's flavors are
the union of its offerable members'. So an agent-launched child whose spec is
`["openai_images"]` carries at most `openai_images`, whatever else its parent
declares, and appears on neither text listing. When a `server_agent`
application's spec read fails, its models take the application's flavors and
messages mode for as long as the read fails (fail-open, like every listing),
while their `image` stays false. `/v1/models` and `/api/v1/models` keep only the
portal rows whose `flavors` contain `openai` (the v2 listing types each
`"llm"`), `/anthropic/v1/models` only those that contain `anthropic`; because the
portal listing and the per-flavor sets apply the same views, group overlay,
suppression and override aliases, each lists exactly the names `ModelsForFlavor`
returns for its flavor, groups and aliases included.

**A name that no flavor serves keeps its row, with `flavors: []`.** No mapping
of it, and for a group no offerable member, passes the served rule for any
flavor — an agent child whose spec lists only `openai_images` under a parent
that lacks that flavor, say, or an `["anthropic"]` application whose messages
mode is `disabled`. Its row stays in the portal listing and in `ManageModels`,
because a service's model **allowlist** is validated against the portal
listing (`validateServiceAllowedModels`), and hiding the row would break every
edit of a service whose allowlist names it. `callableModelNames`, the
configuration-time guard on a token's model-valued settings (the catch-all
override and each rule target on a user or service token, and the redirect's
fallback), unions `Callable` over every known coarse flavor: any of them may name an
images-only or audio-only model, which every consumer re-checks per request, but none may
name a model that no flavor serves, which is refused with 400
`portal.token_model_override_invalid` ([Routing & Model Selection
§2.1](routing-and-model-selection.md#21-per-token-model-resolution)).

**Per-token override aliases.** A token's model-override rules
(`requested -> {to, offer, hide_target}`) are also a listing overlay
(`applyOverrideAliases`, `internal/portal/service_model_offering.go`), applied
last, over the finished listing:

- `offer` adds the **requested** name to this token's listing, inheriting its
  target's API flavors — and, in the richer portal shape (the `Models()` rows the
  `openai` listings are built from), the target's loaded state, offering
  servers, context size, vision flag, and
  whether the target is a model *group*, so the alias row looks exactly like
  its target's row filed under a different name. Flavors are read from the
  pre-suppression set, so an alias onto a hidden or locked target is still
  listed: the alias is a different name and does not reveal the target.
- `hide_target` drops the **target's** own name from this token's listing.
  With several rows onto one target, `hide_target` set on any of them hides
  it — a set switch is an instruction, an unset one merely its absence.

A rule whose target does not exist adds nothing (an alias would be a dead
name), and the catch-all `model_override` has no requested name of its own and
therefore no switches. The overlay reaches all three inference listings above
and the portal's own Models view; it is never applied to the admin management
surface (`ManageModels`), which shows the system's real models rather than one
token's aliases.

A second, automatic overlay exists for a token with the `claude_model_aliases`
setting: its *generated* Claude aliases, which no rule configures
([§9.1](#91-generated-claude-model-aliases)).

**This is a display, never an access control.** A target hidden by
`hide_target` stays fully callable under its real name — the three sets that
keep listing and reach apart are
[Routing & Model Selection §2.2](routing-and-model-selection.md).

The portal's own **Models** view (`ModelList.tsx`) is the cross-flavor
counterpart: each row's "Available via" column shows the flavors (`openai`,
`anthropic`, `openai_images`) the model is **offered** under — its `flavors`,
minus `openai_images` unless `image` is true, the helper (`offeredFlavors`)
the chat's picker uses too (§12) — alongside its loaded state, offering
servers, context size, and vision capability: one place to see, per gateway
model name, everything §1–§9 of this chapter routes around. A displayed
`openai_images` therefore means an image request can pass, because the images
gate refuses a model without `image: yes` with `model_not_capable`, and
`image` is the same fold as `Capable`. Two kinds of row show no flavor. A model whose
`flavors` are exactly `["openai_images"]` and whose `image` is false shows a
muted "no image verdict" note, whose tooltip says that image requests are
refused until the model — for a group, every member — has an `image: yes`
verdict. During a capability or runtime-spec read failure the note can also
show for a model that has one, because `image` fails closed there. A row with
`flavors: []` shows a "none" warning chip, whose tooltip says the model (for a
group row, every one of its members) is offered under no API and, for an
admin, names both places to check: the application's API flavors and modes
and, for a model the server agent launches, its launch spec; an override
alias row reads like its target's row. The tooltips are static, because the
DTO carries no agent-launched marker and no member list. The column's text
filter matches the displayed label. A name that mixes an image-capable mapping
with one lacking a verdict hides `openai_images`, although the capable one
would serve — the same fail-closed AND the chat and the redirect use.

### 9.1 Generated Claude model aliases

A token that opts in with the `claude_model_aliases` setting (a plain boolean,
**off by default**, on user and service tokens alike — [Security, Authentication
& Authorization §4](security-auth-rbac.md#4-bearer-api-tokens)) is offered each
eligible local model or group a second time, under a neutral
`anthropic-local-<hash>` id, **in addition to** the real one. The aim is a
Claude client that cannot select the real id. Claude Desktop 2.37337.1 and
Claude Code 2.1.295 (macOS, checked 2026-10-15) filter a discovered model's
`id` and reject several non-Anthropic family markers such as `qwen` and `gpt`,
while accepting `anthropic-local-556f772a70b1`; they do not scan `display_name`,
a label override or unknown extension attributes for those names, and they
discard unknown discovery attributes they do not use. That is an observation of
the tested client versions, not a documented Anthropic guarantee, which is why
the feature stays opt-in and its labels stay truthful. It is **naming,
discovery and routing only**: it does not make an incompatible backend
Anthropic-compatible, promises no tool support per model, and does not
configure the client's per-model context, vision or reasoning controls.

**The alias id.** `anthropic-local-` followed by the first 12 lowercase
hexadecimal characters of the SHA-256 of the UTF-8 **gateway model or group
id** (`GatewayModelName`, or the group name), so `qwen3.8-fast-loaded` becomes
`anthropic-local-556f772a70b1`. The hash input is never the upstream
application model name, a display label, a list position, the loaded state or
the group member currently serving, so an alias is stable across list
reordering, restarts, metadata changes, load and unload events and group
membership changes; a gateway id that is renamed is a new identity and gets a
new alias. Aliases are **computed from the token's current offering on every
use** and never written into the token's `model_override_map`: a new eligible
model appears, a removed one disappears, and the operator's manual rules are
untouched (`internal/portal/claude_aliases.go`).

**The filter-safe fallback stays hexadecimal.** If the 12-character window
makes the id contain an entry of the denylist of client-blocked family markers
(`abab`, `qwen`, `gpt`, `llama`, `mistral`, `gemini`, `deepseek`; only `abab`
is expressible in hex, so only it can ever trigger this), the window **slides**
along the 64-character digest (offset 0, 1, 2, …) and the first window whose
whole alias id contains none of them is used; there is no switch to another
encoding. A digest with no clean window (astronomically unlikely) skips the
alias with a diagnostic, like a collision. The encoding — the prefix, the
hash, the window length and order, and the hex-expressible denylist entries —
is a **compatibility contract**: clients persist alias ids, so changing any of
it renames existing aliases, and adding a hex-expressible denylist entry
renames the aliases whose window contains it. A unit test pins the canonical
example and the slide.

**Collisions are deterministic, never silent.** Two distinct gateway ids that
derive the same alias id are **both skipped**, so one alias is never routed to
two targets. An alias id equal to a real model or group name of the token's
view, a model name one of the token's vendor accounts serves, or a key of its
manual `model_override_map` is skipped as well: the real identity or the manual
rule wins, and no generated metadata is published for it. Each skip logs a
`portal: generated Claude alias skipped` warning naming the reason.

**What a generated row looks like.** A row is the target's row filed under the
alias id, built like an `offer` override alias that never hides its target: the
flavors from the pre-suppression composition, the loaded and offered state, the
context size, `vision`/`image`/`image_edit` and the group flag are the
target's, copied rather than invented — a capability the target does
not state stays unstated, and an id that starts with `anthropic` implies
nothing. Because the flavors are the target's, an alias follows the listings
its target is in: a model served under both `openai` and `anthropic` has its
alias on `/v1/models`, `/api/v1/models` and `/anthropic/v1/models`, while an
`anthropic`-only model's alias appears on `/anthropic/v1/models` alone — an
Anthropic-only alias is not pushed into the OpenAI chat listing to populate a
Claude picker. The overlay runs on the usage listings (`Models()` and
`ModelsForFlavor()`) after the manual override-alias overlay, and **never** on
the admin management view (`ManageModels`, `?manage=1`), which keeps showing the
system's real models. The portal session principal gets none (the setting lives
on a token), so the portal chat picker shows no alias. Which models are eligible
is [Routing & Model Selection
§2.4](routing-and-model-selection.md#24-generated-claude-model-aliases).

**The discovery metadata contract.** A generated alias row — and only such a
row — carries two keys that a listing serializes as **top-level siblings of
`capabilities`**, neither nested nor under a vendor namespace
(`addClaudeAliasMetadata`, `internal/gateway/server.go`, the one helper all
three listings call):

| Key | Value |
|---|---|
| `original_model_id` | the real gateway model or group id the alias resolves to |
| `display_name` | the honest label: the target's own listing label, which today is its gateway id (a model has no display name of its own and a group is labelled by its id too) — never a Claude product name |

On `/v1/models` and `/openai/v1/models` the two keys are added next to
`capabilities`, where an ordinary row has no `display_name` at all;
`/api/v1/models` already writes `display_name` on every row and adds
`original_model_id`; `/anthropic/v1/models` keeps its response shape and
required fields (`id`, `type`, `display_name`, `created_at`, where an ordinary
row's `display_name` is its id) and adds the same two. A **manual** override
alias row never carries `original_model_id`: a manual alias may intentionally
hide its target, so it never says what it points to. The portal's own models
API serializes the same field (`original_model_id`, omitted when empty) for a
bearer token with the setting, and the `loading_on_count` the gateway injects
into that listing takes the target's count for such a row.

**Resolution** is the other half: a client that sends a generated alias as its
`model` reaches the real target through the shared preflight, once, with the
explicit manual rule still winning and every access check judging the target
([Routing & Model Selection
§2.4](routing-and-model-selection.md#24-generated-claude-model-aliases)). No
response-model rewriting is added for aliases; the tested clients accept a served
model id that differs from the requested alias.

**The external sync contract.** With only an inference token and no
token-management API, a config-sync script can fetch `/anthropic/v1/models`,
recognize the alias rows by `original_model_id`, write one Claude Desktop
`inferenceModels` entry per row with `name` = the row's `id` and `labelOverride`
= its `display_name` (falling back to `original_model_id`), leave genuine
Anthropic entries unchanged and omit the duplicate original local entries, with
`modelDiscoveryEnabled: false`. For the row

```json
{"id": "anthropic-local-556f772a70b1", "type": "model", "display_name": "qwen3.8-fast-loaded",
 "created_at": "2026-07-09T00:00:00Z", "original_model_id": "qwen3.8-fast-loaded"}
```

the entry is `{"name": "anthropic-local-556f772a70b1", "labelOverride":
"qwen3.8-fast-loaded"}`. Shape and names follow the Claude Desktop version
tested; installing, scheduling or distributing such a script is out of scope
here — the gateway provides the contract above. Genuine Anthropic model ids are
never aliased or altered: a vendor-account model, an Anthropic account's
included, is not a mapping view and never receives an alias.

### 9.2 Per-model reasoning levels

Every chat-template-driven local mapping, and every Strata mapping, carries its
own **reasoning setting**: an ordered list of the levels the model accepts, an
optional default and a source. The
gateway publishes it in the model listings, reads the reasoning effort from every
request format, maps it onto the levels of the mapping the request was routed to
and delivers it in the one form the backend accepts. It replaces the per-token
`claude_effort_compatibility` opt-in, which this section used to describe: that
switch is **retired** and nothing on the request path reads it any more (see
"The retired token switch" below; the reasoning is recorded in
[ADR-129](../09-architecture-decisions.md#adr-129--reasoning-levels-are-a-per-mapping-setting-the-gateway-maps-every-requested-effort-onto) and the
earlier design in [ADR-059](../09-architecture-decisions.md#adr-059--claude-code-effort-is-delivered-as-a-chat-template-kwarg-on-both-paths-for-llamacpp-and-vllm-and-is-a-management-only-token-setting),
now superseded).

**Why a per-mapping setting.** Models disagree on their levels (Qwen 3.8 knows
`low`, `medium` and `xhigh`; Qwen 4 knows `off`, `low`, `high` and `xhigh` and
has no `medium`), and a value the template does not know makes the backend fail.
Qwen's chat template reads effort only from the jinja variable
`reasoning_effort`, which the server fills from `chat_template_kwargs`; a jinja
template cannot read a raw request field, so `output_config.effort` or a
top-level field have no effect on their own on every backend and build. The
gateway therefore delivers a level as `chat_template_kwargs.reasoning_effort`
(llama.cpp's Anthropic converter at the pinned build drops both
`output_config.effort` and a top-level `reasoning_effort`; a released vLLM reads
the kwargs always and the top-level field only on current builds). Ollama has no
reliable per-level effort and is out of scope.

**Canonical levels and the mapping rule**
(`internal/routing/reasoning.go`). The order is
`off < minimal < low < medium < high < xhigh < max`. On input `none` and
`disabled` are aliases of `off`; any other unknown string is "no request", so the
mapping's default applies when it has one. A requested level is mapped onto the
mapping's levels `L` by `MapReasoningLevel`:

- in `L`: used as it is;
- `off` and `L` has no `off`: the lowest level of `L`;
- otherwise the level of `L` with the smallest rank distance, `off` excluded, the
  **higher** one on a tie (`medium` on Qwen 4 becomes `high`; `max` above `L`
  becomes the highest level, `minimal` below it the lowest non-`off` level).

**A per-kind request alias (Strata).** Before the rule runs, the requested
level goes through `routing.KindRequestAlias`: for a Strata target (direct, or
an agent-launched runtime of spec type `strata`) a requested `minimal` is
`off`. Strata groups `none` and `minimal` as one level, no thinking (its
Responses API takes `none`/`minimal` as one value at the pinned
`Niko1221/Strata@c6f6427`), and before Strata was covered a Codex `minimal`
reached it verbatim and meant no thinking; the general rule would make it
`low`. The translate path (`applyReasoningPolicy`) and native passthrough
(`rewriteNativeReasoningEffort`) both apply it, so a Strata `minimal` is sent
as `chat_template_kwargs.enable_thinking=false` on translation, as `thinking:
{"type":"disabled"}` on a Messages relay and as `reasoning.effort: "none"` on a
Responses relay. It applies to a manual Strata row too (where `off` without an
`off` level becomes the lowest level). Every other kind maps `minimal` by the
rule above.

**The default is optional and means "what runs when no effort is requested".**
`ResolveReasoningLevel` picks the level a covered mapping is sent: the request
mapped as above when it names a known level, otherwise (nothing requested, or an
unknown string) the mapping's default, and nothing at all when the mapping has
no default. A published default is therefore a promise the gateway keeps by
sending it; a mapping without one sends nothing and the backend's own template
default applies, which the gateway cannot see.

An applied level that differs from the requested one (mapped, or a default
applied where none was requested) writes one structured debug log line
(requested, applied, mapping, model). The requested effort is logged as
`ReasoningLogLevel` gives it: the canonical level, `unset`, or `unknown`, never
the raw client string. A setting is valid when its levels are canonical, unique
and in canonical order, `off` is not the only level and a non-empty default is
one of the levels (`ValidateReasoningSetting`); empty levels mean "no reasoning"
and carry an empty default. The store also refuses a source other than `manual`
or `llama_cpp_props` (`ValidateReasoningSource`), so the read-only source
`builtin` (below) is never stored.

**Where the setting lives and where it comes from.** One row per mapping in
`model_mapping_reasoning` (migration 125, [Data
Model](../reference/data-model.md)). The absence of a row is "automatic" (never
probed, or reset). The source is `manual` or `llama_cpp_props`; a manual row
always wins over a probe by the same rank rule as the capability verdicts.

- *Built-in (Strata).* A covered mapping without a row has its kind's
  **built-in setting** where there is one (`routing.BuiltinReasoningForKind`):
  for Strata (the application type `strata` and the runtime spec type `strata`,
  one string, [ADR-111](../09-architecture-decisions.md#adr-111--strata-one-type-string-for-an-application-and-a-runtime-spec-a-main-last-gpu-placeholder-and-an-opt-in-windows-job-object-process-tree))
  the levels `off`, `low`, `medium`, `high` with **no default**, source
  `builtin`. These are the levels Strata documents for every model
  (`docs/DETAILS.md` "Thinking levels" at the pinned `Niko1221/Strata@c6f6427`:
  `reasoning_effort` `none`, `low`, `medium` or `high`, `none` being the
  gateway's `off`); without a requested level Strata applies its own default
  (the model's, `high` per that document, or the run config's
  `reasoning_effort`), so the gateway sends none. The levels cannot be probed
  there: the desktop app's LAN share answers `/props` with 404, and whether
  `strata serve`'s `/props` reports `reasoning_effort_levels` is unknown. A
  manual row always replaces the built-in setting, and so does a probed row
  with levels; an empty probed list is **not** stored for a kind with a built-in
  setting (a probed "no reasoning" would replace Strata's documented levels and
  drop every effort a client sends). The built-in setting is used everywhere a
  missing row is evaluated: on the request path (`reasoningFor`, translate and
  native), in the listing aggregation (`reasoningByName`) and in the mapping
  API's read DTO (`reasoning` with `source: "builtin"`, no `checked_at`). It is
  a read vocabulary only and never stored. Without it, Strata joining the
  covered set would drop every effort Claude Code and Codex send to it, since a
  covered mapping without levels drops the effort. A failed row read gets no
  built-in setting (it cannot rule out a manual "kein Reasoning" row): the
  effort is dropped and the listing withholds the levels, fail-closed as for
  every kind.

- *Probe.* The app-health `/props` capability probe
  (`provider/model_info.go`, written by `cmd/gateway/app_health.go`) also reads
  `chat_template_caps.reasoning_effort_levels` (llama.cpp reports them ordered
  low to high). The probe is **gateway-side only**: the agent copy of the
  capabilities and the agent ingest carry no reasoning. Names go through
  `NormalizeReasoningLevel`, so a probed `none` becomes `off` (llama.cpp turns
  `none` into `enable_thinking=false`); any other name outside the canonical
  list is dropped and logged and the rest is kept. llama.cpp's level probe
  (`caps_get` in `common/jinja/caps.cpp`) renders every candidate with
  `enable_thinking=true` and never tries `off`, so a template whose off switch
  is `enable_thinking` (Qwen 4, the froggeric Qwen 3.x templates) never lists
  an off level. The probe therefore also adds `off` when the `/props`
  `chat_template` text reads `enable_thinking` and at least one other level was
  probed — `off` is sent as exactly that switch. The same probe cannot see a
  template's **own default** level: it compares each candidate with an unknown
  value, and a template that falls back to its default for unknown values
  renders the default identically, so llama.cpp drops it (froggeric's Qwen 3.x
  template, default `medium`, reports `low, max`; `max` is the highest of the
  aliases `high`/`xhigh`/`max` that render alike). Such a level needs a manual
  entry. `/props` has **no template-default or thinking-toggle field**, so a
  probed row stores **no default**: deriving one would make the gateway send a
  level on every request that names none, overriding the template's own
  default with a guess. `off` comes from a listed `none`, from a template that
  reads `enable_thinking`, or from a manual entry. A probe writes nothing when the document carries no
  `reasoning_effort_levels` (an older build leaves the setting unknown), and a
  probed empty list is stored as "no reasoning". A row stays after a backend
  downgrade (by design) and its `checked_at` moves only when the result
  changes; a probed row an earlier build stored with a derived default is
  rewritten without one by the next probe.
  On the `{model}` probe path (llama-swap and agent-managed runtimes behind the
  agent router) only models loaded at probe time are asked, so a model that was
  never loaded has **no row** and, being fail-closed, no levels until it is
  loaded once or an operator enters them.
- *Manual.* The mapping form (`mapping` create/update API
  `reasoning: {"mode": "auto"|"levels"|"none", "levels": [...], "default": "..."}`)
  offers **automatisch** (deletes the row so the next probe may write),
  **Stufen festlegen** (a manual ordered list plus an optional default, which
  starts as „Wie Vorlage (nicht gesetzt)“ and is sent when a client requests no
  level) and **kein Reasoning** (a manual row with empty levels that no probe
  overwrites). The form refuses „Aus“ alone, as the backend does. Mode
  `auto` is accepted on every kind, which clears a stale row; `levels` and `none`
  are refused on an uncovered kind (`mapping.reasoning_unsupported_kind`). On a
  Strata mapping without a row the field stands on **automatisch** with the hint
  „Strata-Standard“ and the built-in levels listed beneath it; switching to
  **Stufen festlegen** starts from them, and a form left on automatisch writes
  nothing.

**Covered targets.** `targetUsesChatTemplateKwargs`
(`internal/gateway/chat_template_effort.go`) answers from the **resolved**
`routing.Target`: the kind is `Target.Provider`, or, when that is the literal
`server_agent`, `Target.LiveProgressSpecType`, and it is covered when the kind is
`llama_cpp`, `vllm`, `llama_swap` or `strata` (`routing.KindUsesChatTemplateKwargs`;
the name predates Strata, which reads the top-level `reasoning_effort` rather
than the kwargs). `llama_swap`
joined the set because it fronts llama-server (or vLLM), forwards
`chat_template_kwargs` and is probed through the `{model}` `/props` path. Strata
joined it, direct or as an agent-launched runtime, with its built-in levels
(above) and its own native rewrite (below). The portal's hand-copy of the set
(`reasoningLevelKinds` in `frontend/src/components/shared/reasoningLevels.ts`)
is pinned to it by `TestReasoningPortalHandCopiesMatch`. Ollama,
a generic OpenAI-compatible application, a native Anthropic application and any
vendor account are not covered, and the answer is never inferred from an alias
name, a model family or the presence of `/v1/messages`.
`routing.EffectiveMappingKind` is the mapping-side twin (the effective runtime
spec type for a `server_agent` mapping) used by the probe and by the portal
mapping API. A row left on a mapping whose kind later changes is ignored at read
time.

**Reading the effort, resolution and sending.** The effort is read from every
format with no token switch: OpenAI chat `reasoning_effort`, Responses
`reasoning.effort`, Anthropic `output_config.effort` and Anthropic
`thinking: {"type":"disabled"}` read as `off`; `output_config.effort` outranks
`thinking`. After routing picked the mapping, `applyReasoningPolicy`
(`internal/gateway/reasoning_policy.go`) edits the **upstream copy**
of the request (like `applyAnthropicCachePolicy`, so nothing leaks into the
response echo or the usage record):

| Target | Result |
|---|---|
| covered, mapping has levels | the requested level is mapped; a request that is no known level counts as no request |
| covered, levels, no (usable) request, mapping has a default | the default is sent as if it had been requested |
| covered, levels, no (usable) request, no default | nothing is sent; the backend's own default applies |
| covered, no levels (explicit "none", never probed without a built-in setting, unreadable row) | the requested effort is **dropped**, so a value the backend does not know can never make it fail; a Strata mapping without a row is not in this row, it has the built-in levels |
| not covered | an effort that came from the chat `reasoning_effort` or from Anthropic `output_config` / `thinking` is cleared (those fields were not read before, forwarding them would change vendor cost and behavior); a Responses `reasoning.effort` and an internally set effort (decision emulation) are left as they are |

The mapping is read through `reasoningFor` (`reasoning_resolve.go`), **uncached**:
one primary-key lookup (about 10 microseconds on SQLite, one query on PostgreSQL)
per covered translate request (with or without an effort, since a default can
apply to either), and per covered JSON native passthrough relay whose answer can
change the body (see below). Reading it live makes an operator's manual change apply to the
very next request, and the request path already makes a couple of dozen routing
reads. No row (and no store or mapping id to read one by) is the kind's built-in
setting where there is one (Strata) and not-ok otherwise; a read error (logged
at warn) is not-ok for every kind. A not-ok answer is treated like empty levels:
the effort is dropped, never forwarded unmapped.

The provider (`provider/openai_compatible.go`) sends the applied level in the
form the backend accepts:

- a level other than `off`: `chat_template_kwargs.reasoning_effort = level`
  (internal directive `ReasoningEffortViaTemplateKwargs`, `json:"-"`, never
  parsed from or serialized to a client body) **plus** the top-level
  `reasoning_effort`; never `enable_thinking`;
- `off`: `chat_template_kwargs.enable_thinking = false`, with no level in the
  kwargs. To a **llama.cpp** kind (direct, or agent-managed with spec type
  `llama_cpp`; `routing.KindTakesTopLevelNoneForOff`, directive
  `ReasoningOffTopLevelNone`) the top-level `reasoning_effort: "none"` goes with
  it. llama.cpp's server (`oaicompat_chat_params_parse` in
  `tools/server/server-common.cpp`) turns a top-level `none` into
  `enable_thinking = false` itself and, when the template's probed
  `reasoning_effort_levels` list `none` (Qwen 4), also sets the kwargs
  `reasoning_effort` to `none`, the off case such a template renders; for a
  template that does not list it, it removes any kwargs `reasoning_effort`.
  enable_thinking alone does not reach a template that reads its off case from
  the effort variable. vLLM validates `reasoning_effort` against its own enum
  and llama-swap may front vLLM, so both get the kwargs alone. Strata gets the
  kwargs alone too: `enable_thinking: false` is its documented off switch, and
  the top-level `none` is llama.cpp's. A level goes to Strata like to every
  covered kind, as the top-level `reasoning_effort` (the field Strata reads)
  plus `chat_template_kwargs.reasoning_effort`; Strata's pinned `DETAILS.md`
  documents only `enable_thinking` inside the kwargs, so the kwargs level is an
  undocumented extra beside the field it does read. A top-level
  `reasoning_effort` of `off` is **never forwarded**, whatever the target,
  because `off` is not a value any backend knows.

llama.cpp rejects `enable_thinking: false` together with a level, which is why
a level and `enable_thinking: false` are exclusive (the top-level `none` is not
a level: llama.cpp reads it as off). That llama.cpp renders Qwen 4's off case
this way is established from its source, not yet on hardware (see [Risks &
Technical Debt](../11-risks-and-technical-debt.md)).

**Native passthrough.** `proxyNative` makes at most three edits to a relayed
body: the `model` rewrite, llama.cpp's `timings_per_token` (§6) and this one
(`rewriteNativeReasoningEffort`, `native_effort_injection.go`). It runs for every
**covered** target and every API flavor (Strata: Messages and Responses only,
see below), with a JSON content type
(`wantsChatTemplateEffort`); for any other target the body is never inspected.
The requested level is read from the client's own fields, each a trimmed string
with absent, `null` or blank meaning no value: Responses `reasoning.effort`,
Anthropic `output_config.effort`, a top-level `reasoning_effort` and a client
`chat_template_kwargs.reasoning_effort`. Two fields that both carry a value must
agree after normalisation (`none` equals `off`), else
`400 messages.invalid_output_config`; so `medium` in both fields is consistent
and then mapped. Anthropic `thinking: {"type":"disabled"}` counts as `off` only
when none of those fields carries a value. **All four effort fields are always
removed** when present (an object that becomes empty is dropped, other keys
stay), and only the resolved result is written: `chat_template_kwargs.reasoning_effort`
for a level, `chat_template_kwargs.enable_thinking = false` for `off` (plus the
top-level `reasoning_effort: "none"` for a llama.cpp kind, as on translation),
nothing when the mapping has no levels or neither a usable request nor a
default applies. Rules:

- **The default** is written when the client requests nothing on a **Responses
  or Messages** relay (the coding-agent passthrough); other JSON relays
  (decisions, System One, images, speech) get only what the client asked for.
- **Cost.** The body is decoded first; the mapping row is read only when its
  answer can change the body: a level was requested, or a default may apply
  (every Responses or Messages relay without a client `enable_thinking` off).
  A body naming no effort on any other relay costs no read.
- A `thinking: {"type":"disabled"}` is removed **only when the gateway writes a
  value** into `chat_template_kwargs` (llama.cpp's Anthropic converter may, on
  some builds, turn it into `enable_thinking=false` beside the written level,
  the conflict templates reject). When nothing is written it stays as the
  client sent it: on a mapping without levels it is the client's own native off
  switch for a model that knows only `enable_thinking`. `thinking` of any other
  type is always forwarded.
- A client-supplied `chat_template_kwargs.enable_thinking` (`null` counts as
  absent) stays as sent, and the effort fields are still removed. `false` (or
  any other non-null value that is not `true`) means nothing more is written
  and the row is not read, since a level beside it is the conflict llama.cpp
  rejects; `true` gets the resolved level written beside it, except `off`,
  which the client's explicit `true` outranks.
- A body with no effort field and no `thinking: disabled`, on a relay where no
  default applies, is forwarded as sent.

**Native passthrough to Strata: the level goes back into the client's own
field.** Strata's `/v1/messages` reads `output_config.effort` and `thinking`,
and its `/v1/responses` reads `reasoning.effort`; its kwargs support there is
undocumented. So for a kind where `routing.KindRewritesEffortInPlace` holds
(Strata, direct or agent-managed) the rewrite runs on **Messages and Responses
relays only** (any other JSON relay to it is forwarded uninspected, as before)
and differs only in where the result is written (`nativeEffortWriteFormat`):
the four effort fields are read, checked and removed exactly as above, the
level is resolved on the mapping's setting (the built-in levels when no row is
on file), and nothing is written into `chat_template_kwargs` or as a top-level
`reasoning_effort`:

- *Messages:* a level is `output_config.effort` (merged into an existing
  `output_config` object, its other keys kept); a `thinking: {"type":"disabled"}`
  beside it is removed, as on the kwargs path, while any other `thinking`
  (an `enabled` one with `budget_tokens` included) stays. `off` removes
  `output_config.effort` and sets `thinking: {"type":"disabled"}`, replacing
  any client `thinking`.
- *Responses:* a level is `reasoning.effort` (merged into an existing
  `reasoning` object, `summary` kept); `off` is `reasoning.effort: "none"`,
  which Strata's Responses API accepts (`none`/`minimal`, `low`, `medium`,
  `high`/`xhigh` at the pinned commit).
- The non-object refusal applies to the object written into: an `output_config`
  (Messages level) or `reasoning` that is present, not `null` and not an object
  is `400 messages.invalid_output_config` when a requested level would be
  written there, and a default is simply not written; a non-object client
  `chat_template_kwargs` is no obstacle, since nothing is written into it.
- A client `chat_template_kwargs.enable_thinking` keeps its meaning: `false`
  writes nothing (the effort fields are still removed), `true` writes the
  mapped level in the client's format.
- With no request and no default nothing is written (the built-in setting has
  no default), so a body naming no effort reaches Strata byte for byte. A level
  Strata supports that the client sent in `output_config.effort` (Messages) or
  `reasoning.effort` (Responses) arrives there unchanged; one sent as a
  top-level `reasoning_effort` or a kwargs `reasoning_effort` is moved into that
  field. `xhigh` and `max` become `high`, `none` becomes `off`, and `minimal`
  becomes `off` too (the Strata alias below).

The 400s are the native relay's own pre-dispatch refusal
(`messages.invalid_output_config`): a non-string `output_config.effort`, a
`chat_template_kwargs` that is present, not `null` and not an object when a
level the client requested is about to be written into it (a default is simply
not written there, and with nothing to write the value is the client's own
business), and two effort fields that disagree (a non-string value conflicts
with any other value, even a second non-string one under the same key name). They are written with
`writeJSONCaptured` and recorded as a failed usage row against the resolved
target, so they appear in Activity and Logs; they run before the
running-connections row is added and before anything is sent upstream, and the
message names fields, never values. The translate path judges a malformed
`output_config` where the parser reads it: `output_config` that is neither an
object nor `null`, or a non-string `effort`, is `400 messages.invalid_output_config`
on **every** translate request, whatever backend it resolved to. It is a plain
parse failure and, like every `request.*` body error (§13), leaves no usage row;
the native relay checks only after resolution and only for a covered target, so
the very same malformed body bound for an uncovered backend is forwarded by the
native path and refused by the translate parser. The asymmetry is immaterial to
a real client, whose effort is always a well-formed string. A JSON `null`
`chat_template_kwargs.reasoning_effort` counts as no value.

**Every covered JSON native passthrough body is decoded**, and re-marshalled
when the rewrite changes it (`json.Decoder` with `UseNumber`), because the
gateway cannot know it has nothing to rewrite without reading it. The result is value-identical, not byte-identical:
keys may reorder and `<`, `>` and `&` are HTML-escaped, while numbers stay
lossless. The rewrite is a pure function that returns a **fresh** slice and never
writes into the client's bytes (`rel.raw`), which are read again after dispatch
to build the payload capture, so the capture holds what the client sent. A body
that is not a JSON object, or is a bare `null`, is forwarded unchanged.

**Other providers are untouched.** The OpenAI Responses provider keeps its
effort and default, Gemini keeps its `thinkingConfig` mapping, the Anthropic
vendor still drops the effort, and decision emulation's constant `low` passes
through the same mapping when its target is a covered kind.

**Publishing the setting.** `GET /v1/models` and the LM Studio listing add
`"reasoning": {"levels": [...], "default": "..."}` to a model row that has levels;
the key is absent otherwise, and `default` is omitted when the model has none. A model offered by several mappings shows the
**intersection** of their levels in canonical order; an empty intersection means
no `reasoning` key. Aggregation is **fail-closed**, like Vision and Image: a
covered mapping with no row (unknown) or with an explicit "none" empties the
intersection, so an older backend build is fixed by entering its levels by hand;
mappings of uncovered kinds do not take part. A Strata mapping with no row takes
part with its built-in levels (no default), so a Strata model publishes
`{"levels":["off","low","medium","high"]}`; when the batch row read fails, no
mapping gets a built-in setting and the levels are withheld. The default is the common default
when all mappings agree on a non-empty one; otherwise the first mapping's (lowest
id) default mapped onto the intersection by the mapping rule, or none when the
first mapping has none (`IntersectReasoning`). For a **model
group** the intersection runs over its members in the group's own priority order
(`OrderedOfferableMembers`), not alphabetically, so the first member's default
(or its lack of one) steers the group's; a member with no covered view empties the whole group. The
portal's `ModelDTO` carries the same aggregate (`/api/portal/models`), which
feeds the chat's reasoning select and `/v1/models`. The select's empty entry is
„Standard des Modells (<level>)“ when the model publishes a default and plain
„Standard des Modells“ when it does not. The chat stores the choice in
the run settings and `PrepareChatRun` clears a stored level the chat's current
model (the run-as token's view) does not offer, so it self-heals.

**gateway-connect.** The Codex catalog takes `supported_reasoning_levels`
(`off` becomes Codex's `none`), `default_reasoning_level` and
`supports_reasoning_effort_updates` from `/v1/models` `reasoning`; the former
hard-coded Qwen 3.8 name rule is gone. Without a published default (absent,
empty, or not offered) the entry gets `default_reasoning_level: null` and keeps
its levels, with no fallback guess, so Codex sends no effort until the user
picks one; Codex accepts such a catalog (pinned by an integration test against
the real CLI). When the gateway reports **no**
`reasoning` for a model, an existing catalog entry **keeps its previous levels**
(the same "preserve local settings" rule as for other local edits), so after the
gateway stops reporting reasoning, or after levels change, re-run the update.
Claude Code model descriptions gain a "Reasoning" label when levels exist.

**The retired token switch.** `api_tokens.claude_effort_compatibility` stays: no
destructive migration, and the token API keeps accepting and returning it as a
deprecated no-op (marked so in `openapi.yaml`), still management-only to set so
existing clients do not break. The portal toggles are gone, and a token with the
flag behaves exactly like one without.

**The on/off contract.** Without a reasoning row for a covered target nothing is
forwarded (the model's own default applies) -- except on Strata, whose built-in
levels map the effort -- a row without a default sends
nothing when nothing is requested, and every uncovered target behaves
as before the feature, apart from the clearing of the newly read effort sources
described above. Routing, model permissions, quotas and requested-versus-served
attribution are untouched, and a passthrough route is never forced into
translation.

**Limits.** Only the four covered kinds (llama.cpp, vLLM, llama-swap, Strata)
carry levels; Ollama and
sd.cpp are out of scope, and so are a reasoning budget (`budget_tokens`) and a
graphical effort control in Claude Desktop. The upstream model must itself honor
the level: the gateway delivers a value, it does not make a model reason
differently. Backends that report no `reasoning_effort_levels` in `/props` need
the levels entered by hand, a model on the `{model}` probe path that was never
loaded has none until it is, a probed row publishes no default until an
operator sets one, and a stale probe after a backend upgrade persists until the
next app-health cycle.

### 9.3 Claude Code usage-limit display

Claude Code can show an Anthropic subscription's usage limits (the 5 hour and 7 day
windows) from the `anthropic-ratelimit-unified-*` response headers of `/v1/messages`.
Through the gateway this works for a user who routes to a vendor subscription account and
to local models in one session, under four conditions.

**Token condition (opt-in).** Nothing of this section reaches a client unless the token has the
per-token switch `send_usage_limits` (default off; user tokens create, PATCH and read, no rotation;
service tokens likewise create, PATCH and read, issue #421). With it off, no
`anthropic-ratelimit-unified-*` header leaves the gateway on any path (relay, cached windows,
[§9.4](#94-claude-code-display-of-the-gateways-own-limits)'s overage window, its block) and the window
cache neither observes nor attaches for that token. What stays: the status codes, `Retry-After`,
`X-Should-Retry` and the block bodies, which is what keeps clients from retrying into a limit (Claude
Code stops on `X-Should-Retry: false`). Migration 112 switched it on for every user token that already
had the Claude Code token format. Decisions: [ADR-110](../09-architecture-decisions.md#adr-110--usage-limit-signals-leave-the-gateway-only-for-tokens-that-opt-in-and-what-stops-a-retry-survives-without-it).

**Client condition.** Claude Code only reads those headers when its bearer token
(`ANTHROPIC_AUTH_TOKEN`) is a JWT whose payload `aud` is `claude-gateway`. A token gets such
a secret through the opt-in `claude_code_usage_display` token option (the "Claude Code token format"),
set at creation or through rotation; see [Claude Code token secret
shape](security-auth-rbac.md#claude-code-token-secret-shape). The gateway does not look at
the shape, so it is a separate setting from `send_usage_limits`: Claude Code needs both. The token
format without the switch is a token whose display stays blank; the switch without the format sends
headers Claude Code ignores.

**Relay.** A vendor subscription response's unified figures reach the client through the
allowlist, switch and entitlement rule of §6 (*Response headers on the Messages passthrough*).

**Window cache.** Claude Code clears its per-window display when a `/v1/messages` response
arrives without unified headers, as every answer of a local model does. So the gateway
remembers the caller's last subscription windows (`rateLimitWindowCache`,
`ratelimit_window_cache.go`) and attaches them to `/v1/messages` responses of other targets:

- Observed in `recordUsage`, from the upstream headers of any `vendor_anthropic` response
  that carries `anthropic-ratelimit-unified-status` (a 2xx or a 429; native passthrough and
  translate), and only when the caller is entitled to the account's figures
  (`rateLimitFiguresEntitled`). The key is the principal (`user:<id>` or `service:<id>`). A token
  without `send_usage_limits` observes nothing.
- Attached only for the Anthropic Messages flavor, on a success (2xx) that carries no
  unified status of its own: the native passthrough before the status line, and the
  translate path on both the buffered JSON answer and the SSE header block. An error,
  a response with fresh upstream figures, and every other flavor (Chat Completions,
  Responses) get nothing. On the SSE translate path the windows are written with the 200
  header block before the upstream has answered, so a stream whose upstream then fails
  carries them together with its SSE error event. Never attached for a token without
  `send_usage_limits`.
- Only windows whose reset time is still in the future are written. The top-level status is
  `allowed`, or `allowed_warning` when an attached window warns or is rejected; it is never
  `rejected`, because the response of another provider was not refused. Overage, fallback
  and retry headers are never replayed.
- Per process and best effort: in memory, capped at 10 000 principals (oldest observation
  evicted), pruned as windows expire, lost on restart and not shared between replicas.
  After a restart or on another replica the display simply stays blank until the next
  subscription response.

**Revocation.** Entitlement is checked when a window is observed, not when it is
attached. The cache therefore also records which vendor account each entry came from: when
a later `vendor_anthropic` response carrying the unified status reaches a principal who is
no longer entitled to that account (for example the owner turned off
`share_usage_with_members`), that principal's entry from the same account is dropped
(`Forget`), and an entry observed from another account is left alone. A token without
`send_usage_limits` observes nothing, but its vendor response on that account still runs this
check when its principal has an entry from there, so an opted-out token purges a revoked entry
too. **Known limitation:** the drop needs such a response, so a principal who has lost entitlement and
then uses only other providers keeps receiving its last stored figures, frozen, on
local-model replies until those windows reset (up to 7 days) or the process restarts.
Nothing new is disclosed (the principal already saw these figures), and sharing is off by
default.

**Payload captures.** The translate path stores the upstream response headers in a payload
capture, which its owner (and admins, for a non-secret capture) can read. For a
vendor-account target, the `anthropic-ratelimit-unified-*` headers and
`anthropic-organization-id` are removed from the captured upstream response headers unless
the principal is entitled to the account's figures, so a capture never hands them to
someone the relay would have withheld them from. Native passthrough captures hold the
client response headers, which the relay already gates.

**What Claude Code shows.** The per-window utilization and reset in its own status and
warning display. It does not show the Claude Desktop usage card or the `/usage` plan
panel, which read Anthropic's own endpoints and need a first-party login; the gateway does
not emulate them. The gateway's own request quota, token quota and cost budget are reported in
the same header family; that is [§9.4](#94-claude-code-display-of-the-gateways-own-limits).

**Dependency.** All of this relies on undocumented Claude Code behavior (the `aud`
check, the header names and the clear-on-missing rule). A client update can change it
without notice; nothing in the gateway breaks, the display just stops working.

### 9.4 Claude Code display of the gateway's own limits

§9.3 shows an Anthropic subscription's windows. This section covers the other limits Claude Code can report: the
principal's own request quota, token quota and cost budget (`routing.LimitConfig`, enforced by `PrincipalLimiter`;
see [Telemetry, Usage & Observability](telemetry-usage-observability.md)). A developer hears about them before they
bite, and when one bites Claude Code shows one sentence (which limit, when it resets, whom to ask) instead of retrying.
Decisions: [ADR-107](../09-architecture-decisions.md#adr-107--the-gateways-own-principal-limits-reach-claude-code-as-the-overage-window-and-a-429-billing_error-from-readings-taken-at-admission).

**Contract and verified client behavior.** The shape is the "Usage-limit headers — optional" section of the Claude apps
gateway `/protocol` text embedded in the Claude Code binary; its public counterpart is [Usage warnings in Claude
Code](https://code.claude.com/docs/en/claude-apps-gateway-spend-limits.md). Verified in Claude Code 2.1.328:

- With a JWT-shaped token (`aud: claude-gateway`, the Claude Code token format `claude_code_usage_display` of §9.3) the client reads the
  overage window (a `rate_limit_event` with `rateLimitType: overage`, utilization and threshold) and prints the contract
  429's `error.message` verbatim, after one request. With an opaque token it prints `API Error: Request rejected (429) ·
  <message>`, also after one request.
- The status line's `rate_limits.spend_limit` and the `/usage` "Spend limit" bar appear only in a gateway sign-in session
  (`CLAUDE_CODE_USE_GATEWAY=1` or `/login` to a gateway), which Claude Desktop cannot use. The same headers feed them
  there with no further work.
- The client picks its warning from the first window with a surpassed threshold, in the order `5h`, `7d`, `7d_oi`,
  `overage`.
- Before this behavior, a quota denial (a 429 without `Retry-After` or `x-should-retry`) made Claude Code retry with
  backoff (8 retries in 90 s, still retrying), and the cost-budget 402 printed `API Error: 402 cost budget exceeded`.

**Readings at admission.** `PrincipalLimiter.Evaluate` is `Admit` with its readings kept (`Admit` calls it). After the
rate check it reads every configured limit (threshold above 0 and a period set, the rule every check uses) through the
existing cached aggregate path and returns an `Admission`: the verdict, the instant `At`, and a `LimitStanding`, one
`LimitReading` per configured limit in the fixed order request quota, token quota, cost budget. A reading holds the kind,
the period `used`, the `cap`, the period and the `Reset`, the end of the current UTC calendar period
(`routing.PeriodEnd`). `utilization = used / cap`. A read that failed yields a reading with `Failed` set, which is not
zero used. `inferencePreflight` returns the standing in `preflight.Standing`, and `handleAnthropicMessages` puts it on the
request context (`withLimitStanding`) for the attach points. No store I/O happens on the response path: the figures are
the ones admission judged, and `Record` bumps from concurrent requests during the upstream call are not reflected.
Because the readings are fixed at admission, a response that arrives after a calendar-period boundary (an hourly quota
with a slow first byte, a long buffered completion) carries the old period's utilization and a reset already in the
past; the next response corrects it.

**Success (2xx, `/v1/messages`).** `LimitStanding.Fullest` picks the reading to describe: highest utilization, ties to
the later reset, then to the fixed order. It reports no reading when the standing is empty or any energy reading failed,
because a partial picture could name the wrong limit; no gateway header is then written and §9.3's headers stay as they were.
A failed vendor cost reading is only skipped (*Vendor cost limits*, below). A
principal with no quota or budget is unaffected byte for byte. `attachPrincipalLimitStanding`
(`principal_limit_headers.go`) runs as the last header step at the three attach points of §9.3: the native passthrough on
any 2xx before the status line, and on the translate path (through `attachTranslatedUsageLimits`) the buffered JSON
answer and the SSE header block. It changes only the client header set, never the upstream set that `recordUsage`, the
window cache and the vendor usage scrape read. The overage window is written by `writeOverageStanding`:

| Header | Value |
|---|---|
| `anthropic-ratelimit-unified-overage-utilization` | `floor(utilization × 100) / 100` with two decimals, at most `0.99` (concurrent bumps can push the cached figure to 1 or above on an admitted request; the contract wants it below 1 while requests are allowed) |
| `anthropic-ratelimit-unified-overage-surpassed-threshold` | `0.95` from a written 0.95, `0.75` from a written 0.75, otherwise absent |
| `anthropic-ratelimit-unified-overage-status` | `allowed_warning` when a threshold is written, otherwise `allowed` |
| `anthropic-ratelimit-unified-overage-reset` and `anthropic-ratelimit-unified-reset` | the reading's reset, unix seconds |
| `anthropic-ratelimit-unified-representative-claim` | `overage` |
| `anthropic-ratelimit-unified-status` | `allowed_warning` when the overage window warns or a kept subscription window is `allowed_warning` or `rejected`, otherwise `allowed` |

There is no `anthropic-ratelimit-unified-overage-period` on a success, which the contract does not list there.

**Coexistence with §9.3.** For a principal with a describable standing, the §9.3 steps run first (relay, or cached
windows on another provider's success). Then every unified header is removed except the per-window fields of `5h`, `7d`
and `7d_oi` (utilization, reset, status and surpassed-threshold). What goes is the subscription's own top-level
fields, its `overage-*` fields (they describe Anthropic's extra usage, not this gateway's cap) and the fallback and
upgrade-paths fields. Then the overage window above is written. The gateway's cap owns the top-level fields, as the contract
wants, and the subscription windows stay visible beside it.

**Gate.** Both the overage window of a success and the unified headers of the block below are written only
for a token with `send_usage_limits` (§9.3). Without it a success carries no gateway header, and the block keeps
everything except the unified family: the 429, `Retry-After`, `X-Should-Retry: false` and the same
`billing_error` body with its sentence, which is the error itself. Claude Code then prints the
sentence after one request and does not retry, but shows no overage window.

**Block (`/v1/messages` only).** A quota or budget denial on the Anthropic Messages flavor (`/v1/messages` and its
aliases; `count_tokens` never admits) is answered by `writeLimitBlocked`, called from `admitPrincipal`, which now takes
the flavor. The cost budget is a 429 here and on `/v1/responses` ([§9.6](#96-codex-display-of-the-gateways-own-limits)), not the 402 of *Other endpoints*. `LimitStanding.Blocking` picks the limit to name: among
the breached readings the one with the latest reset (when the user can work again), ties to the fixed order; a defensive
fallback, not an expected race (the denial and `Blocking` read the same standing, so a breached reading always exists on
a quota or budget denial), takes the reading of the limit `Admit` named when none is breached. A failed read counts as
not breached. Response:

- **Body:** `{"type":"error","error":{"type":"billing_error","code":"<code>","message":"<sentence>"}}`, with the limit's
  stable code (`limit.request_quota_exceeded`, `limit.token_quota_exceeded` or `limit.cost_budget_exceeded`). The
  top-level `"type":"error"` exists for this one body; every other gateway error keeps the `apierror` shape, except [§9.6](#96-codex-display-of-the-gateways-own-limits)'s Codex `usage_limit_reached` body.
- **Sentence:** `<request quota|token quota|cost budget> reached · resets <Mon D, HH:MM> UTC · ask your gateway
  administrator to raise it`, for example `token quota reached · resets Nov 22, 00:00 UTC · ask your gateway
  administrator to raise it`.
- **Headers:** `Retry-After` (seconds to the reset, rounded up, at least 1), `X-Should-Retry: false`, and, only for a token with
  `send_usage_limits`, `anthropic-ratelimit-unified-status: rejected`, `anthropic-ratelimit-unified-reset` and `anthropic-ratelimit-unified-overage-reset` (unix seconds), `anthropic-ratelimit-unified-overage-utilization: 1`,
  `anthropic-ratelimit-unified-overage-surpassed-threshold: 1`, `anthropic-ratelimit-unified-overage-period` (`daily`, `weekly` or `monthly`; absent for `hour`, which the
  client accepts), `anthropic-ratelimit-unified-overage-disabled-reason: org_spend_cap_reached`. `representative-claim` and `overage-status` stay
  absent on purpose: with them Claude Code composes its own line and drops ours. No subscription windows are attached.
- A denied request is still not recorded as a usage event and never reaches `Resolve`. The short rate limit is unchanged
  everywhere (429 with `Retry-After`, `apierror` body).

**Other endpoints.** Every other caller of the shared admission (chat completions, images, speech, transcription, live
transcription, the `/v1/realtime` handshake, the portal loopback paths) keeps each quota or budget denial's status (quota
429, budget 402) and `apierror` body and gains `X-Should-Retry: false` (`writeLimitDenied`), so the Anthropic and OpenAI SDKs
stop retrying into a block that holds until the period resets. `/v1/responses` is the second exception: there a quota or
budget denial is Codex's 429 `usage_limit_reached`, see [§9.6](#96-codex-display-of-the-gateways-own-limits). The rate
denial keeps its `Retry-After` and no `X-Should-Retry`.

**Vendor cost limits** ([ADR-127](../09-architecture-decisions.md#adr-127--vendor-cost-limits-are-read-time-vendor-cost-with-a-tolerance-band-enforced-after-resolve-with-a-same-group-only-fallback),
[External Vendor Accounts §5.7](external-vendor-accounts.md#57-limits)). The limits of the vendor account that serves the
request reach the same display, with a tolerance band the energy limits do not have:

- **Readings after resolve, not at admission.** `resolveTarget` turns the readings of the vendor cost check into
  `LimitReading`s of kind `vendor_cost` (used and cap in the limit's currency, the period, the reset, `TolerancePct`) and
  sets them on the request's standing (`setServedVendorStanding`). Each resolve replaces the previous vendor readings, so
  after a declined native passthrough or a group failover the standing describes the account that finally serves the
  request, and nothing for a self-hosted one. `handleAnthropicMessages` (and `handleOpenAIResponses`) now always installs a
  standing, so a principal without energy limits still gets its vendor readings. The standing holds the energy readings
  first (request quota, token quota, cost budget), then the vendor readings (budget, per-user, total).
- **Failure.** A failed vendor reading is skipped. A failed energy reading still suppresses everything, the vendor
  readings and the status-only form below included.
- **The band.** A vendor reading is breached only at `used / cap ≥ 1 + tolerance/100`, the portal's own comparison. In the
  band (at or past the cap, not breached) `overage-utilization` is the **true** floored ratio, `1.05` for 105 %, instead of
  the 0.99 clamp; the threshold is then `0.95` and the status `allowed_warning`. Below the cap the clamp is unchanged.
- **A total shown as a status only.** A non-operator may see an account total's figures only while the owner shares usage
  with members. The gateway reads that entitlement from `rateLimitFiguresEntitled` (the owner, the share opt-in, or a
  manager of the account; cached 60 s, fail-closed) and otherwise marks the total `HideFigures`: it is never the
  percentage source of `Fullest`. When such a total is at or past its cap and the fullest reading is not itself a vendor
  reading in its band, `writeStatusOnlyStanding` writes `status` and `overage-status` `allowed_warning`,
  `overage-surpassed-threshold: 1`, `representative-claim: overage` and both resets, and no utilization. The per-user cap
  and the budget are the principal's own figures and are never hidden.
- **The refusal** is this section's block with the vendor code and sentence (`writeLimitBlockedAs`): code
  `limit.vendor_cost_exceeded`, the per-kind sentence of External Vendor Accounts §5.7 without a reset in it, and the same
  headers (the overage period `daily`, `weekly` or `monthly`). It happens after resolve, so it reaches any flavor; the
  other flavors answer the `apierror` envelope with the same code, `429` and `X-Should-Retry: false`.

Verified in Claude Code 2.1.335 with a loopback stub and an isolated `CLAUDE_CONFIG_DIR` (`claude -p "say ok"
--output-format stream-json --verbose --max-turns 1` with a JWT-shaped `ANTHROPIC_AUTH_TOKEN`, then the TUI in tmux):

- `overage-utilization: 1.05` with threshold `0.95` and `allowed_warning` produced `rate_limit_event` `utilization: 1.05`,
  `surpassedThreshold: 0.95`; the TUI footer read `You've used 105% of your usage credits · resets …`, and further prompts in
  the same session were sent and answered. Claude Code does not clamp the overage window, so the band shows its true ratio.
- Without utilization and threshold the client downgraded `allowed_warning` to `allowed` and showed nothing. With
  `overage-surpassed-threshold: 1` it kept `allowed_warning` and the footer read `Approaching usage credit limit · resets …`
  with no figure (a threshold of 1 or more is not printed), and the next prompt was still answered. That is the status-only
  form.

**Memory driver.** It holds no `usage_events`, so every aggregate is zero and a configured principal reads 0 %, which
matches what enforcement sees (quotas and budgets are a persistent-store feature). Vendor cost readings are the exception:
they read the in-memory usage recorder, so they show the spend since the last restart.

**End to end.** Run against Claude Code 2.1.328 with a sqlite-mode gateway and a stub upstream. The gateway's own
response at 88 % of a daily token quota carried `allowed_warning` with threshold `0.75`. Claude Code's overage
`rate_limit_event` came from a later request, at 99 %: `rateLimitType: overage`, utilization `0.99`, threshold `0.95`.
Past the cap the 429 sentence was printed verbatim, with zero upstream requests and no retries.

**Dependency.** The display relies on undocumented client behavior (the `aud` gate, the header names and the window
order); a client update can stop it without breaking the gateway. The 429 shape and `x-should-retry` are documented in the
contract and help every client. The server agent, the store schema and the portal are untouched. See [Risks & Technical
Debt](../11-risks-and-technical-debt.md#111-operational-risks).

### 9.5 Codex usage-limit display

The Codex CLI can show an OpenAI subscription's usage limits from the `x-codex-*` response headers of `/v1/responses`. Through
the gateway this works for a user who routes to a vendor subscription account and to local models in one session, for a token
with the `send_usage_limits` switch (§9.3; no token format is needed). Without the switch no `x-codex-*` header reaches the client on
a success; the one exception is the promo message of the gateway's own block ([§9.6](#96-codex-display-of-the-gateways-own-limits)). Decisions: [ADR-108](../09-architecture-decisions.md#adr-108--codex-shows-an-openai-subscriptions-usage-limits-through-an-allowlisted-x-codex-relay-and-a-per-principal-window-cache).

**Client behavior** (Codex CLI 0.137.0, issue #416). Codex parses the family on every HTTP `/responses` stream, whatever the auth
mode or provider (a custom provider uses HTTP, not WebSocket), so no token shape is needed. Each response's snapshot replaces the
primary and secondary windows; only credits and plan type carry over. A response without the headers clears them, and `/status`
then says `Limits: not available for this account`. Codex does not read `retry-after` (other OpenAI SDK clients do). On a 429 with
`error.type = usage_limit_reached` it makes one request, no retry, and prints "You've hit your usage limit ... try again at ...",
using the windows of the family that `x-codex-active-limit` names.

**Relay.** A vendor subscription response's family reaches the client through the allowlist and entitlement rule of §6 (*Response
headers on the Responses passthrough*), for a token with `send_usage_limits` only. The family is the six single names and the four window suffixes listed there, for the default
`x-codex` family and any further `x-codex-<id>` family (for example `x-codex-other-*`); an id outside the `x-codex` prefix is not
relayed. One predicate drives the relay, the entitlement trigger and the capture redaction.

**Window cache.** Because a headerless response clears Codex's display, the gateway remembers the caller's last observed windows
(`rateLimitWindowCache` as the server field `codexRateLimitWindows`, `codex_window_cache.go`) and attaches them to `/v1/responses`
successes that carry none of their own. It is a second instance of the store §9.3 describes, so one principal's Claude Code and Codex
entries never evict or overwrite each other.

- Observed in `recordUsage`, from the upstream headers of any response of an OpenAI vendor provider
  (`routing.IsOpenAIVendorProvider`) that carries a `primary-used-percent` or `secondary-used-percent` header of the `x-codex` family or an `x-codex-<id>` family (any
  status; native passthrough and translate), and only when the caller is entitled to the account's figures. A caller who is not
  entitled loses that account's entry (`Forget`). A token with no principal (neither user nor service id) caches nothing. A token without `send_usage_limits` observes nothing
  either, but its vendor response still purges a revoked entry of its principal from that account (`Forget`, after an entitlement check that only runs when such an entry exists).
- Stored per family: the primary and secondary window (`used-percent`, `window-minutes`, `reset-at`) and the family's `limit-name`, from
  the first value of each header. A window without a positive integer `reset-at` is not stored, because it could never expire; the other
  windows still are. Credits, `x-codex-active-limit`, `x-codex-rate-limit-reached-type`, `x-codex-promo-message` and the retry headers
  are not stored (Codex carries credits over itself).
- Attached only for the Responses flavor, on a success (2xx) that carries no family header of its own: the native passthrough before
  the status line, and the translate path on both the buffered JSON answer and the SSE header block (written with the 200 before the
  upstream answers). Not attached while the gateway's own limit takes over from 75 % (§9.6, *Precedence with §9.5*). An error, a response with fresh upstream windows (a vendor 429 included: its own headers are never overlaid),
  every other flavor and a token without `send_usage_limits` get nothing.
- Only windows whose reset time is still in the future are written, and a family's `limit-name` only with at least one of its windows.
- Per process and best effort, with the bounds of §9.3: in memory, capped at 10 000 principals (oldest observation evicted), at most 8 families per
  observation (the default `x-codex` family first, the others in sorted order) and no header value longer than 256 bytes (such a value counts as absent), pruned as
  windows expire, lost on restart, not shared between replicas. The entitlement revocation behavior, the purge by an opted-out token and the known limitation are those
  of §9.3.

**Payload captures.** The translate path stores the upstream response headers in a capture. For a vendor-account target the Codex
family is removed from them, with the unified family and `anthropic-organization-id`, unless the principal is entitled to the
account's figures (`redactCapturedAccountHeaders`). Native passthrough captures hold the client headers, which the relay already gates.

**What Codex shows.** The windows in its status-line items (`five-hour-limit`, `weekly-limit`), the `/status` bars with reset times, and
warnings at 75, 90 and 95 % ("Heads up, you have less than ...% of your 5h limit left"). At 90 % and above Codex also nudges the user
to switch to `gpt-5.4-mini`, which the gateway may not map. The gateway writes its credits flag (§9.6) only in its own standing and its own block, never
next to subscription figures, relayed or cached, so on those the vendor's relayed credits headers decide (a reply on which the
gateway's limit took over from the cache carries no subscription figure). The gateway influences the popup
only through Codex's credits carry-over after one of its own standing or block responses, and only for a token without
`codex_model_switch_prompt`; `notices.hide_rate_limit_model_nudge = true` in Codex's
configuration hides it client-side. Before the first subscription response of a session, and after a gateway restart, the display is empty unless the gateway writes the principal's own limit (§9.6): Codex's startup prefetch
exists only for a ChatGPT login. The gateway's own request quota, token quota and cost budget are written in the same default family
(for a token with `send_usage_limits`), but only on a success that carries no fresh subscription figures, and on one that carries only cached ones from 75 % of the
limit; fresh figures always win, below 75 % the cached ones do too. That is
[§9.6](#96-codex-display-of-the-gateways-own-limits).

**End to end.** Run against Codex CLI 0.137.0 with a memory-mode gateway and a self-hosted stub (always entitled) answering
`/v1/responses` with the family: the status line showed `5h 57% left · weekly 83% left` and `/status` showed both bars. The
vendor-only parts (entitlement and cache observe) are covered by handler tests, because the ChatGPT backend URL is fixed in the
resolver and cannot be pointed at a stub.

**Dependency.** The display relies on undocumented Codex behavior (the header names and the clear-on-missing rule). A client update can
change it without notice; nothing in the gateway breaks, the display just stops working. See [Risks & Technical
Debt](../11-risks-and-technical-debt.md#111-operational-risks).

### 9.6 Codex display of the gateway's own limits

§9.5 shows an OpenAI subscription's windows in Codex. This section brings the limits of §9.4 there: the principal's own
request quota, token quota and cost budget (`routing.LimitConfig`, enforced by `PrincipalLimiter`). The fullest of them
appears in Codex's status line, `/status` and warnings on a `/v1/responses` success, and a quota or budget block prints one
sentence with the reset time after exactly one request. Both depend on the token: the fullest limit is written only for a token with
`send_usage_limits` (§9.3), and the block sends only what stops a retry plus the promo message without it (*Block*, below).
Decisions: [ADR-110](../09-architecture-decisions.md#adr-110--usage-limit-signals-leave-the-gateway-only-for-tokens-that-opt-in-and-what-stops-a-retry-survives-without-it) for the switches,
[ADR-109](../09-architecture-decisions.md#adr-109--the-gateways-own-principal-limits-reach-codex-in-the-default-x-codex-family-and-as-a-429-usage_limit_reached-and-a-subscriptions-figures-win).

**Verified client behavior** (Codex CLI 0.137.0, [issue #418](https://github.com/JLor08/op-ai-gateway/issues/418): stub runs
with an isolated `CODEX_HOME` and a code read at tag `rust-v0.137.0`):

- **One family per response.** Codex parses every header family (`x-codex-*` first, then each `x-<id>-*` family in sorted id
  order) but keeps one snapshot slot and emits it once per response, so only the response's last family reaches the display.
  An extra family on a response that also carries the subscription's `x-codex-*` windows hides the subscription.
- **Only the default family `x-codex` drives the status line and the warnings.** An extra family is a `/status` row only,
  without a status-line item, warning or popup. With `x-codex-limit-name: <name>` and one window, the default family gives the
  status line `daily 38% left`, the `/status` row `<name> Daily limit: […] 38% left (resets …)` and warnings at 75, 90 and
  95 % such as `Heads up, you have less than 10% of your daily limit left. Run /status for a breakdown.`
- **Window labels** come from the family's `window-minutes` header, within ±5 %: 1440 `daily`, 10080 `weekly`, 43200
  `monthly`. Anything else, 60 included, falls back to `usage`.
- **The model-switch popup and the credits flag.** At 90 % or more of the default family Codex opens the popup
  `Switch to gpt-5.4-mini for lower credit usage?` with the switch preselected; one Enter switched a test session's model,
  which a gateway may not route. `x-codex-credits-has-credits: true` with `x-codex-credits-unlimited: false` and no balance
  suppresses the popup and adds no `/status` row; in Codex's code the flag affects only the popup and the credits row.
  Credits carry over between responses (§9.5). A token with `codex_model_switch_prompt` (and `send_usage_limits`) wants the popup, so
  the gateway writes no credits flag of its own (*Popup switch*, below).
- **The block path.** A 429 whose body `error.type` is `usage_limit_reached` is never retried. With `x-codex-promo-message`
  and no `limit-name` header on the active family, Codex prints
  `You've hit your usage limit. <promo>, or try again at <reset in local time>.`, the time taken from `error.resets_at`. A
  `limit-name` header on the active family wins over the promo and yields
  `You've hit your usage limit for <name>. Switch to another model now, or try again at …`. The 429's family windows (the
  default family when `x-codex-active-limit` is absent) replace the display; a 429 without windows clears it.
- **Retries.** Codex reads neither `retry-after` nor `x-should-retry`. No 429 is retried (`retry_429` is false for every
  provider); a 402 is retried at turn level. Before this behavior a quota 429 printed
  `exceeded retry limit, last status: 429 Too Many Requests` after one request, and the cost-budget 402 was retried five
  times in about 7 s and then printed `unexpected status 402 Payment Required: cost budget exceeded, url: …`.

**Readings at admission.** The same as §9.4: `PrincipalLimiter.Evaluate` returns the `LimitStanding` that admission judged, and
`inferencePreflight` returns it in `preflight.Standing`. `handleOpenAIResponses` puts it on the request context
(`withLimitStanding`) after either of its two `inferencePreflight` calls (on the probed model before the native passthrough is
tried, and on the parsed model when the probe found none), as `handleAnthropicMessages` does. The response path does no
store I/O.

**Success (2xx, `/v1/responses`).** `attachCodexPrincipalLimitStanding` (`codex_principal_limit_headers.go`) runs as the last
header step at the three attach points of §9.5, for the `openai_responses` flavor only: the native passthrough on any 2xx,
after the relay and the cache attach and before the status line; and on the translate path, through
`attachTranslatedCodexUsageLimits` (which runs `attachCodexRateLimitWindows` first, unless the gateway's limit takes over, below), the buffered JSON answer and the SSE
header block written with the 200. A token without `send_usage_limits` gets nothing. It changes only the client header set, never the upstream set that `recordUsage`, the window
caches and the vendor usage scrape read. `LimitStanding.Fullest` picks the reading as in §9.4 (highest utilization, ties to
the later reset, then the fixed order; none when the standing is empty or any energy reading failed). Nothing is written when it
reports none, or when the reading's reset is not after the moment of writing: a response that outlives the period boundary
stays headerless, and the next one corrects it (§9.4 writes the stale reset there; Codex would show a reset in the past).
Otherwise `writeCodexLimitStanding` writes the primary window of the default family:

| Header | Value |
|---|---|
| `x-codex-primary-used-percent` | `floor(utilization × 100)` as an integer, at least 0 and at most 99 (§9.4's rule: an admitted request stays below 100) |
| `x-codex-primary-window-minutes` | the nominal period length: hour `60`, day `1440`, week `10080`, month `43200` (nominal, so a 28-day February still reads `monthly`) |
| `x-codex-primary-reset-at` | the reading's reset, unix seconds |
| `x-codex-limit-name` | `OP AI Gateway request quota`, `OP AI Gateway token quota` or `OP AI Gateway cost budget` (one window cannot say which limit it is) |
| `x-codex-credits-has-credits` | `true`, which suppresses the model-switch popup; not written for a token with `codex_model_switch_prompt` |
| `x-codex-credits-unlimited` | `false`; not written for a token with `codex_model_switch_prompt` |

There is no secondary window, no `x-codex-credits-balance` and no `x-codex-active-limit`. Codex then shows the status line
`daily 62% left` (an hourly limit takes the fallback label `usage`), the `/status` row
`OP AI Gateway token quota Daily limit: […] 62% left (resets …)`, its warnings at 75, 90 and 95 %, and no popup.

**Precedence with §9.5.** Fresh figures win whole, except against a vendor cost limit in its band (*Vendor cost limits*,
below); cached ones yield from 75 %. The gateway writes nothing when, after §9.5's
relay or cache attach, the client header set already carries any Codex rate-limit header (`hasCodexRateLimitHeader`, over the family
of §6): one family per response leaves room for only one of the two, and fresh vendor figures stay exactly as ADR-108 writes them.
`retry-after` and `x-should-retry` are not in the family and do not count.

The cache attach is conditional. On a `/v1/responses` 2xx for a token with `send_usage_limits`, at the point where §9.5 would attach
the cached windows (the upstream sent no Codex rate-limit header: a native vendor reply without one, a local-model passthrough, or the
translate path, JSON or the SSE header block), `codexGatewayLimitTakesOver` decides. It takes the reading the writer above would use
(`codexPrincipalLimitReading`: `Fullest()`, with a reset after now) and holds when its written percent (`overageUtilizationCents`,
floored, at most 99) is at least `codexGatewayTakeoverPercent` (75, Codex's first warning step). On a takeover the cached windows are
not attached, the default family, any further family and the limit names included, and the unchanged standing writer then writes the
gateway's window alone. One `now` serves the decision and the writer, so they cannot disagree about the reset. Below 75 %, without a
quota or budget, with a failed reading or a reset not after now there is no takeover and the cached windows attach as in §9.5. The
decision is on the integer percent that is written: 74.99 % writes 74 and keeps the cache. It does not look at how full the cached
subscription windows are: a local request does not consume the subscription, and the next vendor reply shows the subscription's fresh
figures again. Observation is unchanged; vendor responses keep feeding the cache.

| Reply | Gateway below 75 % (or no limit, failed reading) | Gateway at 75 % or more |
|---|---|---|
| Vendor reply with fresh figures, entitled caller | vendor figures | vendor figures |
| Vendor reply, figures withheld (caller not entitled) | gateway window (none without a limit or with a failed reading) | gateway window |
| Local reply (native passthrough without Codex headers, translate JSON, translate SSE) | cached windows | gateway window, no cached family |
| Any non-2xx, and a block | as before | as before |

A native vendor 2xx without Codex headers (normal for an API-key account) counts like a local reply. Nothing from the vendor is
replaced there. No translate reply carries fresh Codex figures, because an OpenAI subscription or API-key target on `openai_responses` always
uses native passthrough (`vendorAccountTarget`, `vendorSubscriptionOpenAITarget` in `internal/routing/resolver.go`); a
`/v1/responses` request that translates goes to an Anthropic or OpenAI-compatible vendor account or a local model. This has four consequences:

- A principal who also uses an OpenAI subscription sees the gateway's limit on responses that carry no fresh subscription figure from
  75 % of its fullest limit; below that the cached windows are shown and Codex gives no gateway warning. A block still names the
  gateway's limit.
- A vendor family that the relay withheld from a caller who is not entitled (§6) is not in the client header set, so that
  caller gets the gateway's limit instead, at any utilization.
- From 75 % the display alternates between the subscription (vendor replies) and the gateway (local replies). The takeover reply has no
  secondary window, so the subscription's weekly bar leaves the status line and `/status` on local replies and returns with the next
  vendor reply. Codex keeps one warning step counter per slot (primary, secondary) for the whole chat session, never reset (read in Codex's
  `RateLimitWarningState`, `codex-rs/tui/src/chatwidget/rate_limits.rs` at tag rust-v0.137.0), shared by
  whatever figure fills the default family's primary slot. A 75 % warning already taken by the subscription's 5h window therefore
  means the gateway's first warning comes at 90 %, and the other way round: a gateway warning taken first (at 80 %, say) swallows the
  subscription's 5h warning at that step. The alternation repeats no warning. In the same file `take_warnings` returns no
  warning for a snapshot whose primary or secondary window is at 100 %.
- Codex carries credits over between responses: once a gateway response, a takeover reply included, has set
  `x-codex-credits-has-credits: true`, a later local-model reply that carries only cached subscription windows also suppresses the
  subscription's popup, until the next vendor response sends its own credits headers.

**Vendor cost limits** ([ADR-127](../09-architecture-decisions.md#adr-127--vendor-cost-limits-are-read-time-vendor-cost-with-a-tolerance-band-enforced-after-resolve-with-a-same-group-only-fallback),
[External Vendor Accounts §5.7](external-vendor-accounts.md#57-limits)). The `vendor_cost` readings of §9.4 reach Codex
through the same writer, with three differences:

- **The band is a full window.** A vendor reading in its band is written as `x-codex-primary-used-percent: 100`
  (`codexWarningBandPercent`), with its window minutes, reset and `x-codex-limit-name: OP AI Gateway vendor cost limit`.
  Below its cap the 0 to 99 clamp is unchanged. Codex has no status field, so a total that the caller may see only as a
  status (§9.4) and that is at or past its cap is also written at 100, a figure that carries the status and nothing
  derived from the spend; it wins over a fullest reading that is not itself a vendor reading in its band.
- **It takes over fresh windows.** A vendor reading in its band, or such a hidden total, replaces fresh upstream
  `x-codex-*` figures on that reply (`codexTakesOverFreshWindows`): the whole Codex family is removed from the client
  header set and the gateway's window written, as the cached-window takeover does. This is the case of an entitled caller
  on a native passthrough to an OpenAI subscription account, whose own windows would otherwise hide the warning that comes
  before the refusal. A vendor reading below its cap, and every energy reading at any utilization, leave fresh figures
  alone (ADR-109, amended by ADR-127). The upstream's windows come back with the next reply below the limit.
- **The refusal** is this section's block with the vendor code and sentence (`writeCodexLimitBlockedAs`): `code`
  `limit.vendor_cost_exceeded`, the per-kind sentence as `message` (without a reset), the reading's reset as `resets_at`,
  and `x-codex-promo-message` `OP AI Gateway: ` plus that sentence, so Codex names the gateway as the source of the block.

Verified in Codex CLI 0.137.0 with a loopback stub and an isolated `CODEX_HOME` (a custom provider, `wire_api =
"responses"`; `codex exec --skip-git-repo-check "say ok"` twice, then the TUI in tmux). Every 200 carried the primary
window at 100 % (43200 minutes, a reset, the limit name):

- With the credits flags (the default): both `codex exec` runs exited 0 and printed `ok`, the rollout recorded
  `used_percent: 100.0` under the limit name, and in one TUI session a second prompt was sent and answered; the status line
  read `monthly 0% left`.
- Without the credits flags (`codex_model_switch_prompt`): after the first answer the TUI showed `Approaching rate limits`
  and the `Switch to gpt-5.4-mini` popup; after `Keep current model` the next prompt was sent and answered.

Codex keeps sending after a 200 at 100 %, so the band is written at 100, not at 99.

**Popup switch (`codex_model_switch_prompt`).** A per-token boolean, default off, effective only together with `send_usage_limits` (without
it no `x-codex-*` header is written at all). When on, the gateway never writes its own `x-codex-credits-has-credits` or
`x-codex-credits-unlimited`, neither on the success standing above nor on the block below, so Codex shows its
`Switch to gpt-5.4-mini` popup at 90 % of its default window. Because Codex carries credits over between responses, the popup also appears
while the default window shows the gateway's own limit, because with the switch the gateway sets no credits flag, so none carries over
from its responses. A session that already received one from the gateway before the switch was turned on keeps it until it restarts. The vendor's own relayed credits headers are untouched. Verified on the Codex CLI 0.137.0 TUI: the popup with the switch, only the
warning without it. Meant for a user who works with a Codex subscription and wants the offer.

**Block (`/v1/responses` only).** A quota or budget denial on the OpenAI Responses flavor (`/v1/responses` and
`/openai/v1/responses`) is answered by `writeCodexLimitBlocked`, called from `admitPrincipal`'s flavor switch beside §9.4's
`writeLimitBlocked`. `LimitStanding.Blocking` picks the limit to name exactly as in §9.4 (the breached reading with the latest
reset, ties to the fixed order, the defensive fallback to the reading `Admit` named); when it reports none, the request falls
back to `writeLimitDenied`. The status is 429 for all three kinds: the cost budget is a 429 here too, not its 402.

**Body** (`Content-Type: application/json`), for example:

```json
{"error":{"type":"usage_limit_reached","code":"limit.token_quota_exceeded","message":"token quota reached · resets Nov 22, 00:00 UTC · ask your gateway administrator to raise it","resets_at":1795305600}}
```

`code` is the limit's stable code (`limit.request_quota_exceeded`, `limit.token_quota_exceeded` or
`limit.cost_budget_exceeded`), `message` is §9.4's sentence (`limitBlockedMessage`) for SDK clients that print
`error.message`, and `resets_at` is the reading's reset in unix seconds, which Codex formats in local time. Like §9.4's body,
it is not the `apierror` shape.

**Headers.** The first three rows go out for every token; the rest only for a token with `send_usage_limits`:

| Header | Value |
|---|---|
| `Retry-After` | seconds to the reset, rounded up, at least 1 |
| `X-Should-Retry` | `false` |
| `x-codex-promo-message` | `OP AI Gateway <request quota\|token quota\|cost budget> reached; ask your gateway administrator to raise it` (ASCII only) |
| `x-codex-primary-used-percent` | `100` |
| `x-codex-primary-window-minutes` | the nominal period length, as on a success |
| `x-codex-primary-reset-at` | the reading's reset, unix seconds |
| `x-codex-credits-has-credits` | `true`; not written for a token with `codex_model_switch_prompt` |
| `x-codex-credits-unlimited` | `false`; not written for a token with `codex_model_switch_prompt` |

**Without `send_usage_limits`.** The block is the 429, `Retry-After`, `X-Should-Retry: false`, the same `usage_limit_reached` body (sentence and
`resets_at`) and `x-codex-promo-message`, the one named exception to "no `x-codex-*` header": Codex 0.137.0 prints only its own
`You've hit your usage limit` line plus that header, never the body's `message`, so without it a gateway block would look like a ChatGPT
plan limit. The header carries no figure, only that it is the gateway's quota and whom to ask. Nothing else reaches the client, and the
retry stops all the same: Codex never retries a 429 `usage_limit_reached`, ignores the retry headers, but retries a 402 five times
(which is why the block is a 429).

Deliberately absent: `x-codex-limit-name` (with it Codex prints "Switch to another model now" instead of the sentence),
`x-codex-active-limit` (the default family is the one Codex reads), `x-codex-rate-limit-reached-type` and any secondary
window. During a block `/status` therefore labels the row `Daily limit` without the `OP AI Gateway` prefix, and the status
line shows `daily 0% left`. The 100 % window replaces whatever the display held, so a subscription user sees the gateway's
0 % until a later success carries other figures: the subscription's, relayed or cached, or the gateway's own window.

What Codex prints, after one request and without a retry (a daily quota, a client in UTC+1):
`You've hit your usage limit. OP AI Gateway token quota reached; ask your gateway administrator to raise it, or try again at 1:00 AM.`

A denied request is still not recorded as a usage event and never reaches `Resolve`. The short rate limit is unchanged (429
`limit.rate_limited` with `Retry-After`, `apierror` body); Codex prints
`exceeded retry limit, last status: 429 Too Many Requests` for it, after one request.

**Unchanged.** Capture redaction (still by entitlement), `writeLimitDenied` and the verbatim relay of vendor error bodies are not affected by
the switches. Every other flavor keeps its denial: `/v1/messages` answers as §9.4 describes, and chat completions, images,
speech, transcription, live transcription, the `/v1/realtime` handshake and the portal loopback paths keep
`writeLimitDenied` (§9.4, *Other endpoints*). The rate denial is unchanged on every flavor, and so are §9.5's relay, cache,
entitlement and capture redaction. An upstream error response (non-2xx) gets no gateway header. A principal with no quota or budget
gets no gateway header, byte for byte as before, and neither does a success whose standing holds a failed reading.

**Memory driver.** As in §9.4: it holds no `usage_events`, so a configured principal reads 0 % in Codex too, which matches
enforcement.

**End to end.** Run against Codex CLI 0.137.0 with a sqlite-mode gateway and a self-hosted stub answering `/v1/responses`
with 12 tokens per request, for a principal with a token quota of 100 per day. At 60 % used the status line read
`daily 40% left` and `/status` showed `OP AI Gateway token quota Daily limit: […] 40% left (resets 01:00)`. At 96 % Codex
printed its warning `Heads up, you have less than 5% of your daily limit left. Run /status for a breakdown.`, the status line
read `daily 4% left`, no `gpt-5.4-mini` popup opened and the model stayed unchanged. Past the cap the gateway answered the
429 `usage_limit_reached` above; Codex sent the request once, the stub received none, and Codex printed
`You've hit your usage limit. OP AI Gateway token quota reached; ask your gateway administrator to raise it, or try again at 1:00 AM.`,
with the status line at `daily 0% left` and the `/status` row `Daily limit: … 0% left`. This is a documented manual run, as in
§9.5; the gateway's paths are covered by handler tests.

The takeover from cached windows was run against Codex CLI 0.137.0 and a loopback stub that sent the header sets the gateway
writes, without a gateway. In one session a subscription 5h window at 80 % with a weekly window at 17 % warned `less than 25% of your
5h limit left` and showed `5h 20% left · weekly 83% left`. The gateway window at 80 % then showed `daily 20% left` without the weekly
bar, with the `/status` row `OP AI Gateway token quota Daily limit: … 20% left` and no new 75 % warning. The subscription again
restored `5h 20% left · weekly 83% left` without a warning, and the gateway at 91 % warned `less than 10% of your daily limit left`
with `daily 9% left` and no `gpt-5.4-mini` popup. As in §9.5, the cached path itself is not end to end testable (the cache is filled
only from an OpenAI vendor provider, whose ChatGPT backend URL is fixed); handler tests cover it.

**Dependency.** The display and the block sentence rely on undocumented Codex behavior: one family per response with the last
one winning, the default family as the only one with a status line and warnings, the window-minute labels, the credits flag's
effect on the popup (and the popup's return when `codex_model_switch_prompt` withholds it), and the promo message's precedence below a `limit-name` header. A client update can change any of them
without notice; nothing in the gateway breaks, and the 429, `Retry-After`, `X-Should-Retry: false` and enforcement keep
working. See [Risks & Technical Debt](../11-risks-and-technical-debt.md#111-operational-risks).

## 10. Request bodies and size limits

| Scope | Reader | Cap |
|---|---|---|
| The six JSON inference endpoints (`/v1/chat/completions`, `/v1/responses`, `/v1/messages`, `/v1/messages/count_tokens`, `/v1/images/generations`, `/v1/audio/speech`) | `readRawJSONUnlimited` | none — a large base64-encoded multimodal payload is read in full (a speech body is a short JSON object, read the same way) |
| The image edit endpoint (`/v1/images/edits`), whose body is `multipart/form-data` | `readImageEditBody` (`internal/gateway/images_edit_handler.go`; `readRawJSONLimit` would refuse anything but one JSON value) | `OP_AI_GATEWAY_MAX_IMAGE_EDIT_BODY_BYTES`, default 32 MiB: a declared `Content-Length` over it is refused without a read, an undeclared body is stopped by `http.MaxBytesReader`, both `413 request.body_too_large` |
| The audio transcription endpoint (`/v1/audio/transcriptions`, and its one-shot `/details` route, one handler), whose body is `multipart/form-data` | `readTranscriptionBody` (`internal/gateway/transcription_handler.go`; the same reasoning) | `OP_AI_GATEWAY_MAX_AUDIO_TRANSCRIPTION_BODY_BYTES`, default 32 MiB, a variable of its own, independent of the image-edit one: the same two refusals, both `413 request.body_too_large`; the same value also bounds the **response** the relay buffers (§3.7) |
| The System One endpoint (`/v1/systemone`) | `readRawJSONLimit` | `OP_AI_GATEWAY_MAX_DECISIONS_BODY_BYTES`, default 32 MiB, the agent router's JSON buffer: an over-cap body is `413 request.body_too_large` (§3.9) |
| The portal chat documents (`POST /api/portal/chats`, `PUT /api/portal/chats/{id}`, `POST /api/portal/chats/{id}/runs`) | `readRawJSONLimit` | `portal.MaxChatRequestBytes` = 5 MiB (the 4 MiB content cap plus the JSON envelope); the bundled nginx allows the same on `/api/portal/chats` |
| Everything else (control plane: `/api/portal/*`, `/api/admin/*`, `/api/system/*`) | `readRawJSON` | `maxJSONBodyBytes` = 1 MiB (`http.MaxBytesReader`) |

This mirrors llama-swap's own behavior of proxying request bodies without a
size limit. The chat documents are bounded, not uncapped: the gateway reads
them at the chat request cap and the service enforces the content cap —
unrelated to the inference size policy documented here.

**The two multipart endpoints are the inference bodies that are capped, and the cap has a
second half** ([ADR-009](../09-architecture-decisions.md#adr-009--no-body-size-cap-on-inference-1-mib-on-control-plane),
[ADR-057](../09-architecture-decisions.md#adr-057--image-edit-a-derived-image_edit-capability-a-multipart-passthrough-and-the-attached-image-as-the-edit-affordance)
(j)). The handler holds the body whole — it peeks the form before routing and may
rebuild it afterwards — so an unbounded read is a memory exposure. The default
equals the **agent router's own** request limit (32 MiB, `runtime.request_too_large`
there), but the setting bounds what the **client** sends, and preparing a body can
**grow** it: a converted mask of a highly compressed one, the longer model name,
the new boundary. So the body actually handed to an **agent-launched** target is
re-checked against the agent's 32 MiB **after** any rebuild, and one over it is
refused `413 request.body_too_large` at the gateway (and recorded) rather than
sent to come back as the agent's own refusal; raising the setting only admits
larger bodies to **external** edit upstreams. Edge nginx is uncapped for `/v1/`
(`client_max_body_size 0`), so the gateway's setting is the effective limit.

**The transcription endpoint carries the same two halves under its own setting**
([ADR-062](../09-architecture-decisions.md#adr-062--transcription-is-multipart-in-and-json-out-on-the-shared-openai_audio-flavor-a-distinct-transcription-capability-billing-read-from-the-response-body-and-every-divergence-from-speech-keyed-on-the-endpoint)).
The upload is a body of one audio file plus a handful of short fields, held whole to
peek the form and, when the model name or an empty `file` part forces it, to rebuild
it, so `OP_AI_GATEWAY_MAX_AUDIO_TRANSCRIPTION_BODY_BYTES` (default 32 MiB, the agent
router's limit) bounds what the **client** sends, and the body handed to an
**agent-launched** target is re-checked against the agent's 32 MiB after the rebuild
(`413 request.body_too_large`, recorded, not sent); raising the setting only admits
larger uploads to **external** transcription upstreams. It is its own variable so that
audio and images are sized independently. It has a **second use** the edit has no
analogue of: the same value is the bound on the response the relay buffers to read the
trailing `timing` block (§3.7), so one transcription can hold up to that many bytes of
upload and up to that many of response in memory at once, per in-flight request, and a
response past it is `502 transcription.upstream_error`, not a clipped transcript.
A portal edit's body is the source image, the optional mask and a handful of
fields, and three bounds apply by where the bytes are. A freshly **uploaded**
source or mask additionally rides **inline** in the run-start body, which is read
under `portal.MaxChatRequestBytes` (5 MiB, the 4 MiB content cap plus the JSON
envelope, [ADR-056](../09-architecture-decisions.md#adr-056--chat-binary-payloads-live-in-an-owner-scoped-sealed-chat_blobs-store-and-the-transcript-references-them-by-gateway-url)
(f)), so an uploaded edit is refused `413 request.body_too_large` at about 5 MiB
whatever the client, long before the figures below. Only a **stored** source — a
refine's, resolved server-side from `chat_blobs` — can approach them: each stored
image is bounded by `MaxChatBlobBytes` (default 20 MiB, below), so two maximal
files exceed the 32 MiB of the loopback hop together, which then answers
`request.body_too_large` and the run fails cleanly.

A stored chat image is **not** part of that document: it lives in `chat_blobs`
and the document carries only its URL ([§12](#12-in-portal-chat-playground),
"Images live outside the transcript"). Two further bounds apply to images in
place of the old shared 4 MiB budget — `OP_AI_GATEWAY_MAX_CHAT_BLOB_BYTES`
(default 20 MiB, one decoded payload) and `OP_AI_GATEWAY_MAX_RUN_HISTORY_BYTES`
(default 32 MiB decoded, the stored-image bytes one run's upstream request
carries). A single uploaded image still rides inline in the run-start body, so
the 5 MiB request cap above still bounds one upload.

## 11. Multimodal images

**This section is about images as INPUT.** Image *generation* — a model that
produces images, served at `/v1/images/generations` — is §3.4, and the two are
orthogonal axes that must never be folded into one: the `vision` capability
means a model **accepts** images, the `image` capability means it **generates**
them, and a model can carry both, either or neither. Advertising a generator as
a consumer (or the reverse) fails far from its cause, which is why the two
capability names are kept distinct all the way down to the verdict rows
([ADR-038](../09-architecture-decisions.md#adr-038--capability-detection-one-props-read-three-states-an-open-vocabulary)).
A third name, `image_edit` (§3.5), joins them without folding into either: it
means a generator may be handed an image **as the source of an edit** — an image
*generator* taking an image *input*, which is the case `vision` was never about.
It is derived from `image` rather than probed
([ADR-057](../09-architecture-decisions.md#adr-057--image-edit-a-derived-image_edit-capability-a-multipart-passthrough-and-the-attached-image-as-the-edit-affordance)),
and the portal's attach control reads it, **never `vision`**, on an image thread
(§12): an sd model is `vision: false` and edits, while on a text thread the
control still needs `vision` and still refuses a model that also generates images.

On the wire, an input image is always a `ContentImage` `ContentPart` carrying
either a `data:<mime>;base64,...` URI or a plain URL:

- **OpenAI Chat Completions** accepts `image_url` content blocks
  (`{"type":"image_url","image_url":{"url":...}}`); the same shape is what the
  OpenAI-compatible provider client sends upstream.
- **Anthropic Messages** accepts `image` blocks with a `base64` or `url`
  `source`; `anthropicImageURL` (`internal/compat/anthropic.go`) converts a
  `base64` source into the same `data:` URI form used internally, so images
  cross flavors transparently (an Anthropic-uploaded screenshot can be served
  by a vision-capable OpenAI-compatible upstream).
- **Ollama** takes raw base64 (no `data:` prefix) in an `images` array;
  `stripDataURLPrefix` (`internal/provider/ollama.go`) strips it back out.
- The **Responses** parser is tolerant of image content inside a `message`
  item's `content` array (it is simply skipped — Codex does not send images
  today).

**Frontend capture** (`gateway/frontend/src/components/shared/imageAttach.ts`,
used by the portal chat playground's image attach control): accepts
JPG/PNG/GIF/WEBP directly (`ALLOWED_TYPES`), plus HEIC/HEIF (detected by MIME
type or a `.heic`/`.heif` filename fallback, since browsers often report an
empty type for these) via client-side conversion to JPEG using the `heic-to`
library **before** the normal validation/size checks. `heic-to` inlines the
libheif WASM decoder (~3 MB minified), so it is loaded via dynamic import on
the first HEIC upload and stays out of the eagerly loaded portal bundle. An
accepted image whose longest edge exceeds 1568px is downscaled (canvas
re-encode); one already within it is passed through untouched. A 20 MB cap applies
to the original file before conversion. On an **edit** turn (§12) the picker takes
PNG and JPEG — and HEIC/HEIF, which is converted to JPEG here, so the server
never sees it — and refuses WebP and GIF with its own message, because
`sd-server`'s edit route reads only PNG and JPEG; the mask slot takes a PNG only.

**Where an attached image goes once sent.** In the in-portal chat the image is
stored outside the transcript (`chat_blobs`, [§12](#12-in-portal-chat-playground))
and the transcript keeps a gateway URL, but the **upstream request is
unchanged**: `PrepareChatRun` resolves every stored reference back to a
`data:<mime>;base64,...` part before the history reaches this section's
adapters, so every wire shape above is what a provider still receives.

## 12. In-portal chat playground

The persistent chat feature (`gateway/frontend/src/components/chat/ChatStore.tsx`,
backend `internal/gateway/chat_runs.go`) does not call `/v1/chat/completions`
from the browser. Instead:

1. The frontend `POST`s to `/api/portal/chats/{id}/runs` (portal session, cookie
   + `X-OP-CSRF`; handler `chat_run_endpoints.go`) to start a run, then opens an
   `EventSource` on `/api/portal/chats/{id}/runs/{runId}/events` for live deltas.
2. The gateway's own background run executor (`executeRun`,
   `internal/gateway/chat_runs.go`) makes a **loopback** `POST` to its own
   `/v1/chat/completions` — or, when the run's kind is `image` (below), to
   `/v1/images/generations`, or to `/v1/images/edits` when the turn carries a
   source image, or, when the kind is `speech` (below), to `/v1/audio/speech`, or,
   when the kind is `transcription` (below), multipart to `/v1/audio/transcriptions`
   (or to its one-shot `/v1/audio/transcriptions/details` route when the thread is diarized) —
   authenticating via the internal trusted-loopback
   header pair (`X-OP-Internal-Auth` + `X-OP-Internal-User` — checked *first*
   by `loopbackPrincipal`, `internal/gateway/auth.go`, which both
   `authenticateWeb` and, for the images and audio hops,
   `authenticateInternalOrBearer` call before anything else; blanked by nginx at
   the public edge so an external client can never inject them), plus the same
   `X-OP-CSRF` header a direct browser call would need.
3. `/v1/chat/completions`, `/v1/images/generations`, `/v1/images/edits`,
   `/v1/audio/speech` and `/v1/audio/transcriptions` are the five inference
   endpoints the run executor reaches (a diarized transcription run posts to the transcription handler's
   one-shot `/details` route, the same handler on the same leg)
   through a token-less, session-shaped principal — chat
   completions via `requireWebAnyScope` →
   `authenticateWeb` (session cookie, internal loopback, or bearer), the images
   and audio endpoints via
   `requireInternalOrBearerAnyScope` → `authenticateInternalOrBearer`
   (`auth_internal_or_bearer.go`, `authenticateWeb` minus its cookie branch:
   internal loopback or bearer, **never** a session cookie). `/v1/responses`
   and `/v1/messages` stay **bearer-only** (`requireAnyScope` →
   `authenticate` → `LookupBearer`, which always yields a populated token id).
   That populated-vs-empty token id — not the headers a request happens to
   carry — is what actually gates the run-as header (`X-OP-Run-As-Token`):
   `handleOpenAIChat`, `handleOpenAIImages`, `handleOpenAIImagesEdit` and
   `handleOpenAISpeech` (like the transcription handler, through the shared
   `runAsPrincipal`) all honour it, guarded on `token.ID == ""`, so it can only
   ever act on a session-shaped principal from one of those endpoints; it
   structurally cannot reach
   `/v1/responses` or `/v1/messages`, whose bearer-derived token id is never
   empty. `applyServerOverride` runs from `inferencePreflight`
   (`internal/gateway/inference_handlers.go`), which **every** inference
   endpoint calls (chat, responses, messages, images, speech, transcription), so
   `server_override` is not distinctive of any of them either.
4. The executor relays the resulting SSE deltas into the chat's own live-run
   state, which the browser's `EventSource` streams to the UI — the browser
   itself never opens a fetch stream.

**A run carries a KIND, and the kind chooses the target.**
`portal.ChatRunSettings.Kind` is pinned to the thread at its first send and
forced back on every later one, so what the executor posts to is a property of
the **thread** rather than of the model the picker currently shows
([ADR-043](../09-architecture-decisions.md#adr-043--the-portal-image-turn-the-model-is-the-affordance-the-kind-is-pinned-to-the-thread)).
`""` is text — the default, and every chat that predates the field — and
`image` posts to `/v1/images/generations` instead (or to `/v1/images/edits`,
when the turn is an edit, below), with the prompt built from
the last user message and `response_format: "b64_json"` stated explicitly
rather than inherited from the endpoint's tolerance of an absent value (§3.4).
`speech` posts to `/v1/audio/speech`, with the last user message's text as the
`input` ([ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs), the speech paragraphs below).
`transcription` posts the last user message's **audio clip** multipart to
`/v1/audio/transcriptions` (to `/v1/audio/transcriptions/details` for a diarized thread) and commits the transcript as the
ordinary text turn (a diarized run whose answer names several speakers commits a `speaker_transcript` part instead, below) — the
inverse of speech, the audio being the input ([ADR-064](../09-architecture-decisions.md#adr-064--transcription-in-the-portal-chat-is-the-fourth-run-kind-the-model-is-the-affordance-the-audio-input-lives-in-chat_blobs-and-is-relayed-multipart-over-loopback-and-the-reply-is-the-ordinary-text-turn), the transcription paragraphs below).
An image thread also carries a `ChatImageSettings` that the composer's settings
panel edits in place of the text-chat controls (which the images endpoint uses
none of); `buildImagesBody` forwards each field the user actually set, so an
untouched knob is omitted and sd-server keeps its own default. It is persisted
per thread the same way as `kind` — `omitempty` on the wire and in the stored
blob, cleared for any non-image kind — so a text chat's settings stay
byte-identical. Two groups of knobs: the OpenAI-shaped fields sd-server honors as
top-level JSON (`size`, `n`, `output_format`, `output_compression`, §3.4), and —
in a collapsible "advanced" section — sd-server's **native** knobs
(`negative_prompt`, `sampler`, `scheduler`, `steps`, `cfg`, `seed`, `clip_skip`,
and `strength`, the edit knob).
The native ones are **not** top-level fields upstream: `buildImagesBody` renders
the set ones (via `json.Marshal` of a typed struct, in sd-server's native
`sample_params`/`guidance` schema) into a `<sd_cpp_extra_args>{…}</sd_cpp_extra_args>`
block appended to the prompt — sd-server's own extension point — and strips any
literal tag the user typed so the appended block is unambiguous. `strength`
(0–1, how far an edit departs from its source; blank leaves sd-server's own 0.75)
is a pointer in that block so an explicit `0` is a value and blank is omitted;
sd-server's edit route reads no `strength` form field, which is why it travels
here rather than as one, and a generation that carries it simply ignores it
(§3.5). The gateway
forwards every knob opaquely (it does not own sd-server's sampler enum or numeric
caps); the composer offers the static sd-cpp sampler/scheduler superset until the
picked model's own options arrive (next paragraph).

**The image controls follow the picked model.** When the effective model is an
image model, `ChatStore` fetches `GET /api/portal/model-image-options` for it
(`api.modelImageOptions`, exposed as `modelImageOptions`; §3.4 has the
endpoint, its two caches and the aggregation). The state is cleared on every
model change, so one model's options are never selectable while the next
model's fetch is in flight; a stale response is discarded (latest pick wins) and
a failed fetch also clears it. The advanced section then reads each field from
the fetched options and **falls back to the static superset for any field the
response leaves empty or absent** (`optionsOr` in `chatDoc.ts`) — an absent field
is *unknown*, not "none", so the composer never ends up with an empty dropdown
(§3.4, fail-open):

- **Sampler, scheduler and output format** list the fetched values, else
  `IMAGE_SAMPLERS`/`IMAGE_SCHEDULERS`/`IMAGE_OUTPUT_FORMATS`.
- **Size presets** keep only the `WxH` presets inside the reported
  `size_limits` (each bound optional; an unstated bound constrains nothing); the
  empty "model default" entry always stays.
- **The image count** is bounded by `min(8, max_batch_count)`. `IMAGE_N_MAX = 8`
  is the portal's **hard** per-request cap — a portal-side limit, not a model
  limit (it dates from when every generated image counted against the
  transcript's 4 MiB cap; the images now live in `chat_blobs` and the cap was
  left as it was) — so a model's reported batch ceiling may only *narrow* it (a model reporting 16 still gets 8; an
  absent or unusable report leaves 8).
- **The model's defaults are shown as hints and never pre-filled** — placeholder
  text in the free-text/numeric fields, helper text beside the dropdowns.
  Pre-filling would turn an untouched blank-able knob into an explicitly sent
  override and break the "blank = leave sd-server's own default" contract above;
  the client shows any default it receives, including `-1` for `clip_skip` and
  `seed` ("model default" / "random"), as a real reported default. A
  server-reported `0` for either is dropped upstream as "not stated"
  (`agreedDefault` treats zero as unknown and the DTO fields are `omitempty`), so
  it never reaches the client; only `-1` or a positive value does.
- **A persisted value the narrowed list omits stays selectable**, as a synthetic
  trailing option (the trick the model and server-override pickers use), so
  reopening a chat whose saved sampler the current model does not list never
  silently drops it; a saved count above the model's ceiling is kept but
  flagged.

A run is registered before its kind is known (the reservation predates
`PrepareChatRun`), which is why that field is mutex-guarded rather than one of
the run's immutable identity fields.

**The picker offers a model the gateway would serve.** `ChatStore`'s
`chatModels` keeps a model whose **offered** flavors — its `flavors`, minus
`openai_images` unless `image` is true, the helper the Models view's column
uses (§9) — include `openai` or `openai_images`; `anthropic` alone is not
enough, because the chat's text turn is a chat completions request. So it
keeps a model that carries `openai`, or one that carries `openai_images`
**and** `image: true`. The second clause is what makes an images-only model
selectable at all: one on an `sd-server` application that declares only
`openai_images`, or an agent-launched `sd-server` child whose spec lists only
that flavor under a parent that declares it too — neither upstream has a chat
endpoint, and each DTO carries only that flavor, because the listing's flavors
follow the rule dispatch follows (§9). A model that no flavor serves carries
none and is not offered at all. The `image` half keeps out
an `openai_images` model the images gate would refuse, which could not be
chatted with either: offering it could only produce a request that fails. And
`image: true` is what makes the thread an image thread, for any model; the
listing sets it only when the images endpoint would actually serve the model
(§9), so a model with an `image: yes` verdict on an application that does not
declare `openai_images` is offered as the text model it is, not as an image
model every turn of which would 404. A saved model that is no longer listed
still appears, as a synthetic trailing option.

**The picker also offers a speech model, by a rule of the chat's own.** `chatModels`
additionally keeps a model whose offered flavors include `openai_audio` **and** whose
`speech` flag is true (`ModelOption.speech`, the backend's `ModelDTO.Speech`, §9), the
polarity `openai_images` has behind `image`. The rule lives in `ChatStore`, **not** in
`offeredFlavors`: that helper is shared with the Models view, whose "Available via" column
must keep showing an audio row's flavor whether or not the row has a speech verdict
(transcription models, unprobed ones, and agent-managed ones whose agent has not yet
reported one have none), so it passes
`openai_audio` through and the chat applies its stricter filter on top. A
transcription-only model carries no `speech` flag, so the speech filter leaves it out —
but the transcription filter admits it (next paragraph). A
speech-capable model puts an empty thread into the speech composer
(`prospectiveKind`), and a model that is both image- and speech-capable is an image
model, image having been the kind first. A **clone**-task model **without presets** is the one
speech model the picker leaves OUT: it carries a `speech_clone: true` flag (`ModelDTO.SpeechClone`,
from the audio.cpp task's `clon` verdict, §9), and the speech filter admits a model only
when `speech: true` **and** (not `speech_clone: true` **or** `speech_clone_voices: true`,
`ModelDTO.SpeechCloneVoices`, the fail-closed AND over the name's clone mappings, §9), because a
clone model with no configured preset needs a reference voice this text-only composer cannot
supply, so every send would fail upstream (the audio counterpart of the picker-offers-what-send-fails
problem), while one with presets takes a preset voice from the list. The same rule gates
`modelSpeechCapable`, which opens the speech composer. The model is still `speech: true`, so the
direct `/v1/audio/speech` endpoint serves a clone model for a bearer client that can supply the voice;
for one without presets only the chat affordance is withheld
([ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs) (e), (h), issue #252, refined by [ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred), issue #301).

**The picker also offers a transcription model, by the twin rule.** `chatModels` keeps a
model whose offered flavors include `openai_audio` **and** whose `transcription` flag is
true (`ModelOption.transcription`, the backend's `ModelDTO.Transcription`, §9), exactly as
it does for `speech`; the rule again lives in `ChatStore`, not in the shared
`offeredFlavors`, which the Models view's "Available via" column reads and which stays
ungated. A transcription-capable model puts an empty thread into the **transcription**
composer, and `prospectiveKind` chooses `transcription` **after** `speech` (the chain is
`image → speech → transcription`), so a model carrying *both* audio verdicts — which only
manual or agent config can make, never the audio.cpp probe — resolves to speech and its
transcription mode is unreachable for that one model (accepted;
[ADR-064](../09-architecture-decisions.md#adr-064--transcription-in-the-portal-chat-is-the-fourth-run-kind-the-model-is-the-affordance-the-audio-input-lives-in-chat_blobs-and-is-relayed-multipart-over-loopback-and-the-reply-is-the-ordinary-text-turn) (a), (f)).

**The transcription run streams the transcript when the model streams.**
`executeTranscriptionRun` POSTs `stream=true` over the loopback and, against a
`mode=streaming` model, consumes audio.cpp's `transcript.text.delta` → `transcript.text.done`
→ `[DONE]` SSE with a transcription-specific consumer, publishing a run delta on each chunk
and committing the full text at the terminal event — reusing the **text run's** delta/
checkpoint/terminal plumbing, not the chat-completions parser, and filling the ordinary text
turn incrementally. `TranscriptionPendingTurn` is shown only until the **first** delta, and
the run keeps its **full deadline until then** (a `mode=streaming` model's time-to-first-token
can exceed a short idle watchdog), after which the usual idle/checkpoint cadence applies. The
gateway (not the run) decides stream-vs-buffered from the `transcription_streaming` verdict
(§3.7 item 11), so the same branch also handles a buffered answer against an offline or
unprobed model, in which case the run is the one buffered zero-delta call of ADR-064 (i)
([ADR-065](../09-architecture-decisions.md#adr-065--streaming-transcription-the-gateway-relays-the-sse-for-a-streaming-model-gated-by-a-transcription_streaming-verdict-with-a-retry-buffered-on-500-safety-net-bills-the-streamed-call-from-the-wav-header-and-the-portal-chat-run-streams-the-transcript),
issue #262).

**The attach control follows what the picked model can do with an image, and a
generated image can be refined in place.** `ModelOption.image_edit` carries the
backend's folded `ModelDTO.ImageEdit` (§3.5; the client never re-derives it), and
**one** predicate, `attachModeOf(kind, {vision, image, imageEdit})` in
`chatDoc.ts`, turns the thread's kind and the picked model's flags into
`'edit'`, `'vision'` or `'none'`: on an **image** thread it is `'edit'` exactly
when the model is edit-capable — it never consults `vision`, because an sd model is
`vision: false` and edits — on a text thread it is `'vision'` for a model that
reads images and does not generate them, as before, and on a **speech** or
**transcription** thread it is
always `'none'` (the audio composers take no image; a transcription thread has its own
audio attach-and-record control instead). It drives the attach button
(disabled while a run is live or in mode `'none'`, with the tooltip for the
reason), the file picker (`multiple` off for an edit), the prompt field's hint, the
clear-on-model-switch effect (an attachment is dropped only when the mode becomes
`'none'`: a switch between a vision and an edit model keeps it, being the operand
either way), `send()`, `handleFiles` (one source for an edit) and the replay
guard. That guard used to exempt image threads on the premise that an image
request carries no history, which is **false for an edit turn** — it carries the
source — so a replay (regenerate, edit a message) whose last user message holds a
source is refused on a model that cannot edit **before** the transcript is
truncated. An edit also needs a prompt: `send()` (and a replay with blank text)
refuses an image with no instruction, leaving the image attached; a vision text
turn keeps its optional prompt.

The **mask slot** is a second attach control, shown in edit mode only, that takes
a PNG, no `multiple`, and is disabled until a source is attached (a mask without a
source is impossible to send three ways: the slot refuses it, an effect drops a
mask whose source goes, and `userTurnContent` never emits one). The user turn is
built in one place, `userTurnContent(text, images, mask, mode)`, which appends the
`purpose: "mask"` part only for an edit with exactly one source; the bubble shows
the mask apart, as its own thumbnail. The mask is sized to the source the composer
holds (`prepareMaskDataUrl`), not clamped to the 1568 px cap: an uploaded source is
downscaled to that cap, but a refined one is sent by reference at its stored size
(1792 × 1024 is a size the composer offers), and the gateway refuses a mask that is
not exactly the first source's size (`images.mask_invalid`). A mask already of the
source's size goes as it is; the same picture at another size (the same shape, within
1 %) is drawn at the source's size, PNG with its alpha; a mask of another shape, or a
source that cannot be read, falls back to the cap and the gateway's refusal — a mask
is never stretched onto a source it was not drawn for. **Refine** is a per-image
control on a generated result (`ImageTurn`'s `onRefine`, offered on assistant turns and only
where `attachMode` is `'edit'`): it **seeds the composer** — it never sends — with
that image's own `/api/portal/chat-blobs/{id}` reference, replacing whatever was
attached (an edit has one source) and any mask (one drawn for the old source would
not fit), then focuses the prompt. The reference is the transcript's own, string
for string, so nothing is copied or re-embedded and no `data:` URL appears in the
request; because it is chat-bound, switching chats drops it (an uploaded `data:`
attachment still carries across), and an old chat's inline `data:` result is
seeded verbatim and migrates on its run as an upload does.

**`kind` and a server-measured `elapsed_ms` ride on every run shape a client
reads**: the `201` from run start, each row of the active-runs listing, and the
`snapshot` and `done` SSE events — but deliberately **not** the deltas, which
describe an increment rather than the run. The `201` carries them because
between it and the first snapshot the sending tab knows nothing about the run
and would otherwise render the *text* pending state, character counter and all,
on the most common path of the very feature that exists to remove it. The age
is measured by the **server** because a reopened or second tab never witnessed
the moment of Send and must still show the same true number; the client
re-anchors on each snapshot and ticks locally in between. Once a run is
terminal the age **freezes at its duration** — a finished run lingers in the
registry for the eviction grace period, and a late subscriber needs to know how
long the run took, not how long ago it started.

The executor also derives the turn's display metrics (`consumeRunStream`):

- **TTFT** — request start to the first content delta.
- **chars/s** — the visible answer's character rate. Counted in **runes, not
  bytes** (`utf8.RuneCountInString`), over the **content window** (first content
  delta → completion; reasoning text is not in the answer buffer, so its window
  excludes the reasoning phase), and floored: a rate is only reported once that
  window reaches `minGatewayRateWindow` (the same 50 ms floor the passthrough
  surfaces use), so the first delta's microsecond divisor can no longer
  fabricate an absurd rate.
- **tokens/s** — the real output tokens per second. The loopback body sets
  `stream_options.include_usage`, so `/v1/chat/completions` emits a terminal
  usage chunk carrying the exact `completion_tokens`; the executor divides that
  by the **full generation window** (first token of any kind → completion, also
  floored). The window deliberately differs from chars/s: `completion_tokens`
  includes reasoning tokens, so anchoring it on the first *content* delta would
  divide a reasoning-inclusive count by a reasoning-excluding window and inflate
  the rate on reasoning turns. It exists only once a turn has completed, and is
  absent (not zero) mid-turn or when the upstream reported no usage.

  These reach the UI two ways, with deliberately different key casing:
  the live SSE metrics event is snake_case (`ttft_ms`, `reasoning_ms`, `tps`,
  `tokens_per_second`), while the persisted transcript message is camelCase
  (`ttftMs`, `reasoningMs`, `tps`, `tokensPerSecond`) so the portal reads it by
  a direct cast. In **both**, `tps` is the character rate (the key predates the
  tokens/s metric and is kept so old transcripts still render); the real
  tokens/s is always the separate `tokens_per_second`/`tokensPerSecond` key.

**Only an image, speech or transcription run is bounded.** `runDeadlineFor` gives the
image kind an end-to-end deadline (`imageRunDeadline`, 10 minutes), the speech kind one of
its own (`speechRunDeadline`, also 10 minutes) and the transcription kind a third
(`transcriptionRunDeadline`, also 10 minutes), each a separate variable so the three can
move independently, and leaves the text kind
unbounded exactly as it is today: a text run streams deltas, so its liveness is
visible, while a process-wide ceiling would newly kill long generations from a
slow local model that complete perfectly well now — a behaviour change to the
text path arriving as a side effect rather than a simplification
([ADR-043](../09-architecture-decisions.md#adr-043--the-portal-image-turn-the-model-is-the-affordance-the-kind-is-pinned-to-the-thread) (e),
amended by [ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs) (b) for speech and [ADR-064](../09-architecture-decisions.md#adr-064--transcription-in-the-portal-chat-is-the-fourth-run-kind-the-model-is-the-affordance-the-audio-input-lives-in-chat_blobs-and-is-relayed-multipart-over-loopback-and-the-reply-is-the-ordinary-text-turn) for transcription,
[ADR-065](../09-architecture-decisions.md#adr-065--streaming-transcription-the-gateway-relays-the-sse-for-a-streaming-model-gated-by-a-transcription_streaming-verdict-with-a-retry-buffered-on-500-safety-net-bills-the-streamed-call-from-the-wav-header-and-the-portal-chat-run-streams-the-transcript)
for the streaming transcription run).
A **streaming** transcription run is the exception on the transcription side:
`transcriptionRunDeadline` bounds only the wait **until the first delta** (the cold
`mode=streaming` warm-up), and once deltas flow the deadline is **lifted** and the relay's
idle watchdog bounds liveness instead, exactly as a text run's visible-liveness makes it
unbounded. A **streaming speech** run is the same on the speech side
([ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives): its executor arms `speechRunDeadline` itself and lifts it at the first
chunk of audio), while a buffered speech run is bounded to its end as before.
The deadline is applied in `executeRun`, the first point at which the kind is
known, as a child of the reservation's context — so Stop still cancels it — and
it is released on every terminal path, the ordinary success one included.

**A timeout is its own terminal state, never a cancel.** A firing deadline ends
the run `error` with `gateway.chat_run_timeout`, on both branches it can land
on (before the upstream answers, and while the response body is being read),
rather than the empty-message `canceled` the user's Stop produces — which would
tell someone who pressed nothing that they pressed it. And the terminal commit
runs on a context stripped of cancellation (`context.WithoutCancel`), because
it is reached with the run's *own* context: without that, the very timeout that
ended the run would cancel the write recording why it ended.

**That stripped context carries a fresh bound of its own, and it is the one
deadline that applies to a TEXT run too.** `run.finish` and
`chatRunRegistry.retire` both sit *below* the commit, so an unbounded commit
that never returns leaves the run `running` with nothing to evict it, Stop
unable to reach it (the cancel does not reach a context stripped of
cancellation), and — with `PUT /api/portal/chats/{id}` refused during a run
(below) — the chat unsaveable and unrenameable until a restart. So the commit
context is `context.WithTimeout(context.WithoutCancel(ctx),
chatRunCommitTimeout)`: stripped first, so the run's expired deadline still
cannot reach it, then bounded independently at 30 s — two orders of magnitude
above a legitimate 4 MiB gzip+seal+`UPDATE`, 20x below `imageRunDeadline`, and
equal to `runEvictionDelay`.

**The periodic checkpoint carries the same bound, because the commit is not
the only write that can strand a run.** `consumeRunStream`'s checkpoint
goroutine writes to the same store on its own `context.Background()`, and the
`finish:` label **joins that goroutine before** calling the terminal step —
so a checkpoint that never returns means the commit is never entered and the
paragraph above is simply unreachable. It is bounded by the same
`chatRunCommitTimeout`, with its error discarded as before (a lost checkpoint
is recovered by the next tick or by the commit), and still on `Background`
rather than the run's context: a checkpoint records progress that has already
happened, so a cancel must not erase it either.

**That makes TEXT the exposed kind here, the reverse of the run deadline
above.** The text executor checkpoints, and so does the transcription executor **when it
streams** (its streaming branch reuses the text run's delta/checkpoint plumbing,
[ADR-065](../09-architecture-decisions.md#adr-065--streaming-transcription-the-gateway-relays-the-sse-for-a-streaming-model-gated-by-a-transcription_streaming-verdict-with-a-retry-buffered-on-500-safety-net-bills-the-streamed-call-from-the-wav-header-and-the-portal-chat-run-streams-the-transcript));
`executeImageRun`, `executeAudioRun` (a streaming speech run too: its audio events never enter
the text buffer, so it has no checkpoint) and a **buffered** `executeTranscriptionRun` each make
one request and have no periodic write —
so a hung store reaches a text run (and a streaming transcription run) by two routes and an
image, speech or buffered transcription run by one. Both bounds applying to text is
therefore required rather than merely tolerated; a kilobyte text write that
has not returned in 30 s is already pathological, so nothing legitimate is cut
short ([§11.1](../11-risks-and-technical-debt.md#111-operational-risks)).

**A failed terminal commit ends the run as an ERROR.** It used to be logged
while the run reported success — leaving the trailing assistant message stuck
at `pending`, which a later restart reads as a false `interrupted`, and telling
the browser a turn succeeded that was never durably saved. That was tolerable
while every turn was a few KB of text; an inline image routinely approaches
`portal.MaxChatContentBytes`, so a too-large image turn rendered in the browser
and then vanished on reload with only a log line behind it. A commit failure
now overrides whatever terminal the run was about to report:
`portal.chat_too_large` is surfaced **verbatim**, being a named and actionable
condition — nothing was stored for this turn, so the one thing that helps is a
new chat, which starts with the whole budget free. It deliberately does **not**
tell the user to download the image: the commit failed, so the terminal event
carries no content parts (below) and there is nothing on screen to save. `images.blob_too_large` (one blob over the per-blob ceiling, which a retry cannot cure) is
surfaced by name too, and a commit that outlived its 30 s bound is
`gateway.chat_run_commit_timeout` (the turn may not have been stored, so its label says to
reload and check, not to retry; [ADR-070](../09-architecture-decisions.md#adr-070--long-speech-is-stored-as-multiple-ordered-wav-blobs-under-a-total-audio-cap-positional-order-with-no-migration-one-atomic-commit-an-honest-audio-too-large-error-that-still-bills-the-delivered-call-named-commit-failure-codes-and-a-gapless-client-side-stitch) (e)). Any
other store failure degrades to one stable `gateway.chat_run_commit_failed`
rather than reaching a portal bubble as a raw Go error string. **One
exception:** a
run already ending `canceled` whose chat is simply *gone* keeps its own status,
because `DELETE /chats/{id}` cancels that chat's run and removes its row in the
same request and there is nothing left to persist for. The `canceled` half of
that condition is load-bearing — a DELETE landing after the stream ended but
before the commit ran would otherwise let a **successful** run keep reporting
success with nothing stored.

**What `portal.chat_too_large` means changed with the image store
([ADR-056](../09-architecture-decisions.md#adr-056--chat-binary-payloads-live-in-an-owner-scoped-sealed-chat_blobs-store-and-the-transcript-references-them-by-gateway-url)).** The paragraph above
is written from the time an inline image routinely approached
`portal.MaxChatContentBytes`. An image no longer counts against it: it is moved
into `chat_blobs` *before* the cap is checked, so the code now means a too-large
**text** document, and a thread of many images does not reach it. A *generated*
image the store refuses at the commit is named when one decoded payload is over
`MaxChatBlobBytes` (`images.blob_too_large`, surfaced verbatim since [ADR-070](../09-architecture-decisions.md#adr-070--long-speech-is-stored-as-multiple-ordered-wav-blobs-under-a-total-audio-cap-positional-order-with-no-migration-one-atomic-commit-an-honest-audio-too-large-error-that-still-bills-the-delivered-call-named-commit-failure-codes-and-a-gapless-client-side-stitch) (e):
a retry of the same request cannot succeed), while a media type outside the
allow-list still degrades to `gateway.chat_run_commit_failed` like any other
store failure — whereas the same refusals on a run-start `POST` are answered by
their own `400` codes (`images.blob_type_unsupported`, `images.blob_too_large`,
`images.blob_not_owned`, and `portal.chat_run_history_too_large`; see "Images
live outside the transcript" below).

**A non-200 on the loopback hop surfaces the upstream error code.** The
executor turned any non-200 into `"upstream status " + resp.Status` without
reading the body at all, discarding every code either endpoint was built to
return — the `images.*` codes and every routing refusal in §13 — and
showing the chat a bare status line instead. It now reads the body bounded by
`OP_AI_GATEWAY_CAPTURE_MAX_BYTES` (an error body has no reason to exceed it,
and this is not the ordinary streamed 200) and lifts `error.code` out of the
gateway's own envelope, falling back to the status line only when there is no
code to find.

**The image half of the executor shares four things with the text half and
nothing else:** the reservation, the deadline, the loopback header set, and the
one terminal commit. The stream consumer is not among them and cannot be partly
reused — it scans a delta stream, drives the periodic checkpoint goroutine and
computes TTFT, chars/s and tokens/s, all of which assume deltas that do not
exist here, and a checkpoint alone would write a `pending` assistant turn with
empty content that the terminal commit then has to replace. Its four added
terminal codes each name a condition a user has to be able to tell apart from
an ordinary failure: `gateway.chat_run_image_dispatch_failed` (the loopback
request never went out — the body could not be marshalled, the request could
not be built, or the round trip failed outright; the Go transport error names
the gateway's own internal base URL, so it goes to the log and the user gets
the code); `gateway.chat_run_no_image` (a 2xx that produced no usable
image — an error, not an empty success, since a committed turn with no image
renders as a blank bubble indistinguishable from a bug);
`gateway.chat_run_image_format_unknown` (a 2xx whose `output_format` is absent
or is not a media subtype that can safely be named — the media type is the one
thing about the image that **must** come from the response, and a default would
stay stated in the transcript, in the download's file name, and in every later
request the part is carried into); and
`gateway.chat_run_image_response_unreadable` (a 2xx body that could not be read
or decoded, which previously reached the browser as Go's own decode message).
That the field is there to be read was, until #130, warranted only by this
repository's own fixtures; it has since been measured against a real
stable-diffusion.cpp server (FLUX.1-dev-FP16 GGUF, model `sd-cpp-local`),
which volunteers `output_format` at the top level although the request never
asks for it. The same server answers `jpeg` and `webp` when asked for them,
with the decoded bytes' magic number agreeing every time — so the field is
genuinely variable and a hardcoded `image/png` would have been wrong, not
merely unwarranted.

**An image turn is an EDIT when its last user message carries an image
(ADR-043 R1,
[ADR-057](../09-architecture-decisions.md#adr-057--image-edit-a-derived-image_edit-capability-a-multipart-passthrough-and-the-attached-image-as-the-edit-affordance)).**
The thread's kind stays `image`; what the executor posts to is a function of the
kind **and** the turn, decided server-side from the prepared history and never
from a client setting. `generateImageTurn` asks `imageEditInputsOf` for the images
of the **last user message only** — an earlier user turn's images were an earlier
turn's and an assistant turn's are its results, and none is ever sent — split by
`portal.MessageImages` (the one definition of an image part) into **sources** and
at most one **mask**, a part tagged `purpose: "mask"` (an ordinary `image_url`
part with that one extra member, so it inherits the source's whole lifecycle —
extraction into `chat_blobs`, owner-scoped resolution, edit and replay). With one
or more sources it posts a **multipart** body to `/v1/images/edits` over the same
loopback (`buildImageEditBody`, the multipart `Content-Type` set after the shared
header helper): the fields `model`, `prompt` (the text plus the
`<sd_cpp_extra_args>` block, `strength` among its knobs, §3.5),
`response_format=b64_json` and whichever of `size`, `n`, `output_format` and
`output_compression` the thread set, then the sources — `image` for one, repeated
`image[]` for several, in order, the mask not counted — each a file part named
after its media type, and the mask as `mask.png`. The part headers use the
canonical `form-data; name="…"; filename="…"` spelling, which `sd-server`'s HTTP
parser matches. With no source it posts the unchanged JSON generation, byte for
byte, and a mask that arrives without a source is **not an edit**: it is ignored,
not even decoded. The edit takes **one** source in the composer (the executor
itself sends several, which lifts the cap with no backend change) and requires a
prompt. The mask is an OpenAI-style alpha PNG (transparent = edit) of the
source's size, which the gateway's endpoint converts (§3.5).

**Run start resolves an edit's source and mask, fail-closed.** For an image run
`PrepareChatRun` calls `resolveImageRunSource` where a text run calls
`resolveChatBlobRefs`: it resolves **only the last user message** to bytes through
the same chat-scoped, size-bounded `ChatBlobsByIDs` batch (a fresh upload is
already an inline `data:` URL and needs no round trip; a stored `/chat-blobs/`
reference becomes the blob's bytes), so a **refine** — whose source is the
existing reference of an earlier generated image, **never copied or re-embedded**
([ADR-057](../09-architecture-decisions.md#adr-057--image-edit-a-derived-image_edit-capability-a-multipart-passthrough-and-the-attached-image-as-the-edit-affordance)
(h)) — reaches the executor exactly as an upload does. It deliberately does
**not** take the text run's `[image unavailable]` placeholder tolerance: a
reference the chat does not hold (another chat's, never stored, evicted) is
refused `400 images.blob_not_owned` **before the turn is stored**, because an
edit that silently lost its source would answer as an unrelated generation.

**Two terminal codes name an edit whose image cannot be sent, and they are
siblings with different remedies.** Each fails the run and sends **nothing** —
the prompt alone, or the edit without the offending image or without its mask
(which would repaint what the user meant to keep), would answer a request the user
did not make:

- `gateway.chat_run_image_source_unreadable` — an image or mask the executor
  cannot turn into bytes it may send: an external link (a run never fetches one),
  a gateway reference that was not resolved, a bad base64, a type outside the
  stored image types, a mask that is not a PNG (the part is labelled `image/png`;
  refusing beats mislabelling), or a second mask. The remedy is to attach it
  again.
- `gateway.chat_run_image_source_unsupported` — a **source** that is a readable
  image of a type the edit route does not read. `sd-server`'s edit route takes
  **PNG and JPEG only**, and nothing on the way checks a whole-image edit's source
  type (the gateway's endpoint looks at it only when a mask is sent), so a webp or
  gif would be forwarded and come back as the generic `images.upstream_error`,
  whose "try again" can never come true. It is refused in the **portal's executor**
  (`imageEditSourceTypes`), before anything is sent, with copy that says what to
  do: set the image format to PNG or JPEG and **regenerate the image first**.
  The usual way to meet it is a **refine** of the webp result of a thread whose
  format is webp, or the replay of an older upload; the composer's own picker
  already refuses a new webp or gif attachment. **The public
  `/v1/images/edits` is deliberately not so restricted** — an external client may
  send what its own `sd-server` build reads.

Both are mapped in `format.ts`'s `errorLabelByCode` with their own German and
English sentence, as are the four `images.*` refusals of the edit endpoint a run
can relay through `upstreamErrorCode` — `images.image_required`,
`images.edit_unavailable`, `images.mask_invalid`,
`images.edit_unsupported_format` (§13), plus the older `request.body_too_large`
for a body past the edits cap. A both-directions test pins the `images.*` set and
the chat-run set, so a code added to the map without being named there fails.

**Known behavior: webp output is silently defaulted on edit turns.** An edit's
form **omits** an `output_format` outside `{png, jpeg}` together with its
`output_compression` (`imageRequestFields(prep, edit)`), because the edit route
cannot produce webp and would otherwise refuse the whole edit as an upstream
error. A thread whose format is **webp** therefore gets the upstream's own default
on its **edit** turns — silently, from the user's point of view — while its stored
setting is untouched and its **generations** still honor webp. The omission lives
in the executor rather than the composer because the executor is the one place
that knows a turn is an edit on every path (send, edit a message, regenerate).
Together with the source limit above it means a webp thread's results cannot be
refined until its format is PNG or JPEG.

**A speech run is the image run's twin against `/v1/audio/speech`
([ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs)).**
`executeAudioRun` (`chat_runs_audio.go`) shares with the text half what the image half
shares (the reservation, the deadline, the loopback header set and the one terminal
commit) and nothing of the stream consumer. Its request is JSON, so nothing overrides the
shared header set's `Content-Type` as the edit hop does. `buildSpeechBody` sends `model`
(the thread's pinned model), `input` (the **last user message's text**) and, when set,
`voice`, `speed` and `language`, plus the thread's advanced passthrough, and **no `response_format`**:
the endpoint answers WAV when it is absent and refuses every other value (§3.6), so there
is no format knob and the reply is always WAV (a streamed synthesis is assembled into one, below). The run's knobs are a
`ChatAudioSettings` (`voice`, `speed`, `stream`, `keep_last_audio`, `language`, `passthrough`), persisted under `settings.audio` the
way `kind` and `image` are (`omitempty`, and cleared server-side for any non-speech kind,
so a text or image chat's stored and wire bytes are unchanged; a speech thread always
emits the key, `{}` when empty):

- **`voice` is a combobox: a dropdown of the voices the gateway has cached for the model
  that still accepts free text** (`SpeechVoiceField.tsx`, an MUI `Autocomplete` in `freeSolo`
  mode, outside `chat/` for the architecture test's sake), bound to the existing `voice`
  field of `ChatAudioSettings` (it is the field audio.cpp consumes, so nothing on the run
  path or in the settings wire changed). Its placeholder says the model's own default
  applies and is never written, and a blank leaves the model on that default. When the
  effective model synthesizes speech, `ChatStore` fetches `GET /api/portal/model-voices`
  for it (`api.modelVoices`, exposed as `modelVoices`; §3.6 item 8 has the endpoint, the
  cache behind it and the portal visibility rule), shaped like the image-options fetch
  above: the list is **cleared first** on every model change (a voice belongs to one model,
  so the previous model's names are never on offer while the next fetch is in flight), a
  stale response is discarded (latest pick wins), and the whole thing is **fail-open** — a
  failed fetch, an empty answer and a model with no cache are the same empty list, which
  leaves the plain free-text field. A list is an offer, never a constraint (the cache
  holds only the voices the health loop has seen), so any name may be typed and what is
  typed is what the run sends; a saved voice the list omits stays shown rather than being
  blanked, and the helper hint (a voice may be picked or a name typed) appears only while
  there is a list. An unknown voice still reaches audio.cpp, which answers HTTP 500
  ([ADR-067](../09-architecture-decisions.md#adr-067--a-persistent-per-mapping-cache-first-used-for-tts-voices-fetched-while-the-model-is-loaded-change-detected-and-read-by-a-picker-and-a-fail-open-routing-filter),
  [ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs)
  (f) amendment). **A configured clone model gets a default voice** ([ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred), issue #301): it
  has no text-only default (a blank-voice send relies on an operator-set `default_voice_preset` the
  gateway cannot see), so when the effective model is a preset clone (`speech`, `speech_clone` and
  `speech_clone_voices` all true) the answer of that same fetch fills a **blank** voice with the first
  listed name, once, as it arrives, on an **empty** speech thread; it never runs on the user's own
  edit and never overwrites a typed or saved voice, and a plain tts model keeps its blank voice. The
  **auto-selected** value does not outlive its model (issue #307): a later model switch clears the voice
  while it still equals that pick, so it is not carried to a model that lacks it, and only a typed or saved
  voice persists across the switch (a name the next model lacks is the free-text-voice 500 above; the two
  accepted edges are in [Risks §11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)).
- **`speed` is passed through as given** (placeholder `1.0`, no clamp: the model's own
  range applies).
- **`language` is a free-text field shown only where the gateway says the model takes one**
  ([ADR-074](../09-architecture-decisions.md#adr-074--portal-speech-language-a-per-thread-composer-control-injected-as-a-top-level-language-gated-by-a-cached-include_params-fact-with-a-fail-closed-agent-v1models-passthrough), issue #282, the twin of the transcription
  composer's `Language`). `ChatAudioSettings.Language` (`language`, `omitempty`, declared **last**,
  after `KeepLastAudio`, so a stored chat's serialized bytes do not move) is merged into the speech
  body as a top-level `language` by `speechBodyFields`, after `voice` and `speed` and before the
  passthrough merge, on the buffered and the streamed run alike, only when non-empty. **The
  injection does not gate on the cached fact**: audio.cpp drops an unsupported value, so the gate is
  a composer concern only and the server never takes the client's word either way. `language` is
  **not** reserved, and the first-class control wins over an Advanced-passthrough `language` key when
  set (the `voice`/`speed` rule, logged). The composer asks `GET
  /api/portal/model-speech-language?name=<model>` (`api.modelSpeechLanguage`, fail-closed: anything
  but a boolean `true` is "no control", a non-string `default` reads as "none declared") on every
  speech-model change, **closes the gate first** (a stale yes must not stay on offer while the next
  lookup is in flight) and discards a stale response (latest pick wins), and renders a `Language`
  text field (labelled `Sprache` in German, with a placeholder saying the model default applies and a
  hint naming an ISO-639-1 code such as `de` or `en`) only on a yes. Any code may be typed: audio.cpp publishes no accepted-value list, so
  there is no closed enum and no validation. **The pre-fill:** when the gate answers `accepts` and
  the declared default is **not** `auto`, a **blank** language on an **empty speech thread** (no
  message yet) is filled once, when the answer arrives, with the portal's UI language (`de` or
  `en`), so `confucius4_tts` speaks German in a German portal without the user finding the field;
  it never runs on the user's own edits (a field they cleared stays cleared), never overwrites a
  language the thread already has (typed or saved), and a model whose default is `auto` starts
  blank ("model default"). A blank language is never written (`audioSetting` trims it and omits
  it), so an unset thread persists nothing and every existing chat is byte-identical. The gate's
  server side (which candidate mappings it folds, why it opens on ANY accepting candidate where the
  streaming gate needs EVERY one, the no-leak rule) is [Routing & Model Selection
  §2.6](routing-and-model-selection.md#26-the-speech-language-fact-a-composer-gate-not-a-routing-filter).
- **Advanced is a JSON passthrough.** One text box takes a JSON object whose keys are
  merged into the body verbatim as top-level fields (the OpenAI `instructions` field and
  audio.cpp's native knobs; each value keeps the JSON type the user wrote). `model`,
  `input`, `stream`, `stream_format` and `response_format` are **reserved**, matched ignoring
  case: a key that names one ends the run `gateway.chat_run_speech_reserved_field` and **sends
  nothing**, since dropping the key and sending the rest would answer a request the user
  did not make. (`stream_format` joined the list with streaming: the run states `stream` and
  `stream_format` itself when it streams and omits both when it does not, and a passthrough
  `stream_format=audio` would answer raw PCM in a shape the run does not parse.) A `voice`,
  `speed` or `language` passthrough key yields to the same field when the first-class control is set. The composer refuses, on send and on replay, text that is not a JSON
  object (it would otherwise be omitted from the request in silence) and an object that
  names a reserved key (so a turn is not committed only to fail): the reserved list is
  copied to the client (`SPEECH_RESERVED_FIELDS`, matched ignoring case), the Advanced
  section is held open and the error names the offending field. The backend check stays
  the authority for every other caller.

Four terminal codes name the conditions a user has to tell apart from an ordinary
failure, each with its image namesake's meaning restated for audio:
`gateway.chat_run_speech_dispatch_failed` (the loopback request never completed; the Go
error names the gateway's own address, so it goes to the log and the user gets the
code); `gateway.chat_run_no_audio` (a 2xx with an empty body: an error, not an empty
success, which would render as a blank bubble);
`gateway.chat_run_speech_response_unreadable` (a 2xx body that could not be read to its
end, or whose `Content-Type` is not a WAV label — `audio/wav`, `audio/x-wav`,
`audio/wave` or `audio/vnd.wave`, all normalised to `audio/wav`, since the media type is
the one fact about the audio that must come from the response); and
`gateway.chat_run_speech_reserved_field`. A fifth, `gateway.chat_run_audio_too_large`
([ADR-070](../09-architecture-decisions.md#adr-070--long-speech-is-stored-as-multiple-ordered-wav-blobs-under-a-total-audio-cap-positional-order-with-no-migration-one-atomic-commit-an-honest-audio-too-large-error-that-still-bills-the-delivered-call-named-commit-failure-codes-and-a-gapless-client-side-stitch)), has no image namesake: the synthesized audio is longer than the total
a turn may store (`MaxChatAudioBytes`), so **nothing is committed**, and its label says what to
change (a shorter text), not to retry. The endpoint's own refusals reach the run as
their codes through `upstreamErrorCode` — `speech.input_required`,
`speech.response_format_unsupported`, `speech.stream_unsupported` and
`speech.upstream_error` (§3.6, §13) — and all nine have German and English labels in
`format.ts`'s `errorLabelByCode`, worded for speech rather than reusing the image labels,
which talk about images. `speech.model_required` is left unlabelled, as its images twin
is: a run always sends the thread's pinned model. Both-directions tests pin the speech
run codes and the speech endpoint codes, so a code added to the map without being named
there fails. A deadline is the shared `gateway.chat_run_timeout`, never a cancel.

**The speech wait and the audio answer.** During a buffered run (a streaming one is below) the bubble is
`AudioPendingTurn`, the image wait's twin over a shared `RunPendingTurn`: liveness from the
run's own status, a server-measured elapsed clock and one sentence saying no intermediate
news is coming, with no progress figure, since the endpoint reports none. The finished turn
is `AudioTurn`: an HTML5 `<audio controls>` and a download button. The blob endpoint
answers **no `Range` request** ([Security
§13.1](security-auth-rbac.md#131-chat-binary-payloads-a-sealed-store-ownership-on-read-a-hardened-serving-url)),
which Safari and iOS likely require to play from a URL, so `AudioTurn` does not give the
element the stored `/api/portal/chat-blobs/` URL: it fetches it **once**, same-origin with the session cookie, and plays an object URL
made from the bytes, and the effect's cleanup **revokes the object URL** when the turn
unmounts or the URL changes (it pins the whole WAV in memory until then) and aborts a
fetch still in flight. A long answer is **several** ordered parts ([ADR-070](../09-architecture-decisions.md#adr-070--long-speech-is-stored-as-multiple-ordered-wav-blobs-under-a-total-audio-cap-positional-order-with-no-migration-one-atomic-commit-an-honest-audio-too-large-error-that-still-bills-the-delivered-call-named-commit-failure-codes-and-a-gapless-client-side-stitch)):
`AudioTurn` fetches every stored part and joins them client-side (`concatWavBlobs` writes each
part's PCM end to end behind one canonical header) into **one** gapless WAV, which is the one
object URL the element plays and the one file the download saves; a single part is played and
saved as the blob the server served. The run's own terminal event carries the parts as produced, inline
`data:audio/wav` URLs: a **single** one the element plays directly until the post-`done` refetch
swaps in the stored one, while several are joined like stored parts; any other URL shape is
refused inline rather than fetched. The download goes
through `downloadBinary` (a second fetch, on click), whose extension map is keyed on the
whole media type so `audio/wav` saves as `.wav`; the file is named from the turn's id. The
fetch guard `isFetchableUrl` is the same literal-prefix check the image download uses
(`/api/portal/chat-blobs/`, on a URL read from a persisted transcript): it names no host
and is a same-origin, cookie-carrying `GET` of the user's own content, but it does not
normalise path segments, so tightening it to the exact blob-id shape is a deferred
hardening rather than a defect.

**A speech run streams its audio when the gateway can stream the model
([ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives)).** `executeAudioRun` keeps the buffered run above and gains
a streaming branch, the transcription run's shape (below) on the output side: it POSTs `stream=true`
with `stream_format=sse` (and no `response_format`) to the gateway's own `/v1/audio/speech` over
the same loopback, so the relay and its metering are the public endpoint's (§3.6 items 3 and 6),
reads the SSE (`consumeSpeechStream`), and commits **the same `audio_url` parts** the
buffered run commits (one for a clip at or under the per-part target, several ordered ones for a longer
clip, [ADR-070](../09-architecture-decisions.md#adr-070--long-speech-is-stored-as-multiple-ordered-wav-blobs-under-a-total-audio-cap-positional-order-with-no-migration-one-atomic-commit-an-honest-audio-too-large-error-that-still-bills-the-delivered-call-named-commit-failure-codes-and-a-gapless-client-side-stitch)), WAVs assembled from the PCM as it arrives (the canonical 44-byte
header written with the cached rate over each part's slice) that `chat_blobs` stores as ever. It reuses the run's reservation, first-delta
deadline (armed by the executor itself and **lifted at the first chunk of audio**, after which
the relay's idle watchdog bounds liveness), TTFT metric and one terminal commit. It commits only
a stream that ended with `speech.audio.done` then `[DONE]` and some audio: a stream cut short
commits nothing (`gateway.chat_run_speech_response_unreadable`, or the run's own timeout or
cancel when its context ended), and an empty one is `gateway.chat_run_no_audio`. The branch
also handles a one-shot WAV answer, since the gateway answers a stream request buffered when its
verdict has gone stale.

- **The gate: stream only where the PCM is playable.** The composer asks `GET
  /api/portal/model-speech-streaming?name=<model>` (`api.modelSpeechStreaming`, fail-closed: any
  answer but a boolean `true` with a whole sample rate is "no streaming") and shows its "stream"
  checkbox only on a `yes`. The gate is open only when **every** mapping a speech request for the
  model could be routed to (the portal-visible **offerable** ones, the voice picker's set: a plain tts
  model, or a configured clone model with cached presets, which is rate-benchmarked with a preset voice since
  [ADR-076](../09-architecture-decisions.md#adr-076--a-configured-preset-clone-streams-in-the-portal-the-speech-benchmark-names-a-cached-preset-voice-both-exclusion-layers-relax-for-a-clone-model-with-presets-only-and-the-output-byte-rate-is-assumed-voice-independent) and so streams once its rate is cached; until then, or for one that is not mono 16-bit
  PCM, it has no rate and closes the gate for any name that can reach it) has a
  `speech_streaming` verdict of `yes` **and** a usable cached output byte rate, and they agree
  on it, the sample rate being half the byte rate (the cache holds only a mono 16-bit PCM rate,
  §3.6 item 10). A route is chosen per request after the gate is asked, so a model with two
  mappings streams only if it makes no difference which serves it (a mixed name with a preset clone
  streams only when both mappings have a rate and the rates agree, and is otherwise buffered, never streamed at the plain
  mapping's rate to a route that may be the clone,
  [ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred) (e)). The run evaluates the gate
  **again server-side** (`speechRunStreamRate`, for the model the request will route for, the
  run-as token's override applied) and never takes the client's word: the toggle is a choice,
  not an authority. Anything else is the buffered run, so the portal never plays PCM at an
  unknown rate and never needs the `audio_bytes` path.
- **On by default, opt-out.** `settings.audio.stream` is a pointer: absent means the default,
  which streams where the gate allows, and only an explicit `false` is persisted, so an existing
  thread's stored settings stay byte-identical. The client mirrors this (`audioSetting` writes
  `stream` only when it is off).
- **Progressive playback.** Each `speech.audio.delta` is published to the run's subscribers as a
  new SSE event, **`audio`** (`{"audio": {"seq", "rate", "data"}}`: the chunk's base64 PCM
  exactly as the stream carried it, numbered, with the sample rate), and **buffered nowhere**: not
  in the run's text buffer, so never in a checkpoint, and not replayed by a `snapshot` (a late
  subscriber is served the committed turn). `speechPlayback.ts` decodes each chunk and schedules
  it on one shared `AudioContext` clock as an `AudioBufferSourceNode` started where the previous
  one ends, which is gapless without an AudioWorklet. It plays only an **unbroken** stream from
  chunk 0 at one rate, because the run's fan-out drops events for a subscriber whose buffer is
  full (harmless for text, an audible gap for audio): the first irregularity, a context that is
  not running (a tab that re-adopted the run without a gesture, whose queue would otherwise
  play stale), or a format it cannot play abandons live playback for that run, and the
  committed WAV, which is complete whatever a subscriber missed, is rendered by `AudioTurn` like
  a buffered reply. While audio is playing live the pending bubble says so
  (`AudioPendingTurn`'s `live` state) instead of "no intermediate news", and offers two
  distinct controls, **Mute** and **Abort** (below, the audio answer lifecycle).
- **The Models view and the benchmark.** A `speech_streaming` capability chip (shown on a `yes`
  only) sits beside the speech chips in the Models view, and the benchmark section renders the
  speech mode's results (§3.6 item 10) with the first-byte time named as including a cold start.

**The audio answer lifecycle: retention, delete, the not-stored bubble, and live mute and abort
([ADR-071](../09-architecture-decisions.md#adr-071--audio-answer-lifecycle-a-per-chat-retention-knob-keep-all-keep-the-last-n-or-do-not-store-one-atomic-delete-that-leaves-an-audio_removed-marker-a-lazy-and-a-confirmed-retroactive-prune-a-manual-per-answer-delete-and-live-mute-and-abort-with-no-migration-and-no-agent-bump), issue #281).** A stored answer used to live
until the whole chat was deleted. A speech thread now chooses how long its answers' audio is
kept, and the audio of an answer can go on its own. None of it needs a schema: the setting rides
the sealed chat document and the removal is a document rewrite plus a delete on `chat_blobs`
(no migration, no ServerAgent bump, no new knob).

- **The retention is one optional integer, `settings.audio.keep_last_audio`.** Omitted (the
  default, and every chat from before the field) keeps every answer; `N >= 1` keeps the audio of
  the newest N assistant answers; `0` stores none. The composer shows a **"Keep audio answers"**
  checkbox (default on) over a **"Keep all"** / **"Keep last N"** radio (the N field, N >= 1,
  exists only for the second choice); unchecking the box is `0` and is selectable **only while
  the portal's `speechStreaming` gate holds** (the gate of the Stream toggle), because a
  buffered answer is only ever heard from storage. The control shows a stored value as it is and
  never re-persists it. N counts **answers, not blobs** (a long ADR-070 answer is one slot and
  goes with all its parts), only assistant messages that still hold an `audio_url` part count,
  and a transcription turn's user clip never does.
- **A removed answer carries one `audio_removed` content part** (`{"type":"audio_removed"}`, no
  URL, no reason) in place of its `audio_url` parts: every path that leaves an answer without
  audio writes it, the message stays a real turn with its id, and the not-stored bubble keys on
  the marker, not on "no audio", so a genuinely failed run still renders its error. Removing
  audio is **one atomic save**: the rewritten document and the delete of the answer's blob rows
  are one `SaveChatWithBlobs(…, deleteBlobIDs)` transaction, so no stored message ever points at
  a deleted blob.
- **Lazy prune at commit.** When a run commits an assistant answer that holds audio,
  `writeAssistant` rewrites the older answers beyond N to the marker in the same commit that
  stores the new one (the new answer is the newest and is never the one pruned); a checkpoint or
  an errored commit prunes nothing. The lazy prune is silent: it is the chosen setting operating
  as intended.
- **Retroactive prune with a confirm.** Lowering N, or turning storing off, on a chat that already
  holds more is an irreversible bulk delete, so the stricter value is **held, not saved**, until
  the user confirms in an inline notice that names how many answers lose their audio. The hold is
  immediate, but the notice appears only once the held value has stood unchanged for 500 ms, so an
  interim digit toward a larger count is not announced as a deletion; nothing is persisted or
  deleted before Apply. Confirm calls `POST /api/portal/chats/{id}/audio/prune` with
  `{"keep_last": N}` (the client states only the count, the gateway computes the set) and only then
  commits the setting, decline reverts and deletes nothing, and raising N or keeping all needs no
  confirm. The client then rewrites its own copy of the transcript the same way, because a `PUT`
  replaces the whole stored document and a stale copy would write back audio the gateway deleted.
- **Per-answer delete.** A delete icon on a stored spoken answer asks inline (no modal), then calls
  `DELETE /api/portal/chats/{id}/messages/{messageID}/audio`, which removes every part of that
  answer and leaves the marker; an answer with no stored audio is a no-op. Both routes are refused
  **409 `portal.chat_run_active`** while a run is active for the chat (they rewrite the whole
  document like `PUT`), a missing chat, another owner's chat and an unknown message id are the
  same 404, and a negative or missing `keep_last` is 400 `portal.chat_audio_keep_last_invalid`
  ([HTTP API Surface](../reference/api-surface.md#tokens-chats-usage)).
- **`0` and the buffered fallback.** `AssistantTurn.AudioStreamed` (from `generateSpeechTurn`'s
  fourth result) tells the commit whether the run actually streamed. Under `0`, a **streamed**
  answer is committed as the marker with no blob (the user heard it live; nothing is ever moved
  into `chat_blobs`), while a run that **fell back to a buffered clip** stores that one answer
  anyway, because a paid answer never heard live must not vanish, and it supersedes any older
  stored audio of the chat (keep-last-1), so a `0` thread never accumulates. A raw-API client
  that sets `0` on a non-streaming model therefore needs no hard refusal.
- **Abort commits the marker; a timeout does not.** A user cancel of a speech run commits the
  not-stored marker instead of an empty canceled turn, so the bubble ends as not-stored with a
  regenerate; billing is unchanged (the aborted stream bills the loud-zero incomplete, ADR-068)
  and nothing paid is committed. A deadline is `gateway.chat_run_timeout` and any other error
  commits as an error with **no** marker, so it keeps its error text.
- **The not-stored bubble and regenerate.** A finished answer with the marker and no audio renders
  `AudioNotStoredTurn`: one line ("The audio for this answer is not stored.") and a **regenerate**
  (the existing `regenerate(id)` → `startRunWithHistory`), no player and no download; a mixed
  text-and-audio answer keeps its text and gets the placeholder where the player was. A **Voice Chat**
  answer's spoken sections each render this placeholder in their own block, and since issue #324 it
  also carries a play control (`AudioResynthControl`) that asks `POST /api/portal/voice-chat-synth`
  for that one section's audio with the thread's current speech model and voice (§3.6 item 12,
  [Runtime View §6.1.6](../06-runtime-view.md#616-voice-chat-browser-websocket-per-chunk-live-asr-speculative-llm-deferred-commit-streamed-tts)): the clip plays from an object URL the control
  revokes, nothing is stored, and a failure is one inline line beside the control, the section's text
  staying in its block.
- **Live Mute and Abort.** While a streaming answer plays, the pending bubble offers **Mute**, a
  reversible toggle that silences this tab's playback only (`StreamingPcmPlayer` has one
  persistent `GainNode`, set to 0 or 1, that every scheduled source reaches the destination
  through; nothing is stopped or dropped, so the clock keeps running), after which the run
  finishes and is stored per the retention; and **Abort**, the composer's own Stop, which cancels
  the run and ends in the not-stored state. Both exist only while playback is live, and the mute
  mark is cleared when it stops being live, so the next run starts unmuted.

**A transcription run is the speech run's inverse against `/v1/audio/transcriptions`
([ADR-064](../09-architecture-decisions.md#adr-064--transcription-in-the-portal-chat-is-the-fourth-run-kind-the-model-is-the-affordance-the-audio-input-lives-in-chat_blobs-and-is-relayed-multipart-over-loopback-and-the-reply-is-the-ordinary-text-turn)).**
`executeTranscriptionRun` (`chat_runs_transcription.go`) shares the reservation, the
deadline, the loopback header set and the one terminal commit, and nothing of the stream
consumer. Unlike speech its request is **multipart**: `buildTranscriptionBody` writes the
last user message's **audio clip** as the single `file` part (a filename by media type,
mirroring the image edit), `model`, the set `language`/`prompt`/`temperature` as form
fields and the Advanced passthrough, then POSTs over loopback and **overrides the
`Content-Type`** with the multipart one as the edit hop does; **no `response_format`** is
sent, because the endpoint forces JSON (§3.7). The reply is the **ordinary text turn** —
the transcript becomes one `{"type":"text",…}` part and no output blob, the inverse of
speech's WAV — except for a diarized run whose answer names several speakers (the `diarize`
knob, below). The run's knobs are a `ChatTranscriptionSettings` (`language`,
`prompt`, `temperature`, `passthrough`, `diarize`), persisted under `settings.transcription` the way
`settings.audio` is (`omitempty`, cleared server-side for any non-transcription kind, so a
text, image or speech chat's stored and wire bytes are unchanged):

- **`language`, `prompt` and `temperature` are the OpenAI transcription options**, each
  blank-able: a blank field is omitted and the model's own default applies.
- **Advanced is a JSON passthrough**, merged into the multipart body as form fields.
  `model`, `file`, `stream` and `response_format` are **reserved**, matched ignoring case: a
  key that names one ends the run `gateway.chat_run_transcription_reserved_field` and
  **sends nothing**. The reserved list is copied to the client
  (`TRANSCRIPTION_RESERVED_FIELDS`), which blocks send and replay exactly as
  `SPEECH_RESERVED_FIELDS` does. There is **no `response_format` control** — the gateway
  forces JSON, so a static caption states the reply is text, the twin of speech's "always
  WAV".
- **`diarize` is the one knob that changes the endpoint**
  ([ADR-082](../09-architecture-decisions.md#adr-082--diarized-transcription-a-one-shot-v1audiotranscriptionsdetails-relay-a-result-driven-speaker-view-with-no-capability-verdict-and-a-speaker_transcript-content-part),
  issue #295). Off by default and `omitempty` (the composer sends it only when it is on, so a stored chat's bytes do not
  move), it makes the run post its **one** request to `/v1/audio/transcriptions/details` (§3.7 item 12) with **no
  `stream` part** (the plain run always asks for one, ADR-065), and read the one JSON document whole whatever its content
  type: a diarized run is **one-shot even against a `mode=streaming` model** and renders no deltas, the transcription wait
  showing until the one answer. **The answer, not the setting, decides what is committed.** A document that names **two or
  more distinct `speaker_id`s** (counted over the ids as audio.cpp wrote them, strings never assumed to be numbers or an
  order) commits **one** part and **no text part**, `{"type":"speaker_transcript","text":<the whole transcript>,"turns":
  [{"speaker","start"?,"end"?,"text"}]}`: the turns in the order spoken, the speaker id verbatim and `start`/`end` in
  **seconds** (audio.cpp's sample offsets divided by the document's `sample_rate`, each omitted when unknown, so a turn
  that starts at 0 is told from one with no time). Anything else, one speaker, no `speaker_turns` because the model cannot
  diarize, or a `speaker_turns` or `sample_rate` that cannot be read (logged, and never costing the transcript), commits
  the ordinary text part of a plain run, so asking a model that cannot diarize is never an error and never a blank turn.
  An empty transcript is `gateway.chat_run_transcription_no_transcript` either way, and `stream` stays a reserved
  passthrough key. The composer shows it as a **Diarized** checkbox in the transcription settings, for a file or a
  recorded clip; a live recording is never diarized (§3.8 item 9: it commits its own plain-text turn without these
  settings), which the checkbox's hint says.

Five terminal codes name the conditions: `gateway.chat_run_transcription_dispatch_failed`
(the loopback request never completed), `gateway.chat_run_transcription_source_unreadable`
(the clip could not be turned into bytes), `gateway.chat_run_transcription_response_unreadable`
(a 2xx body that could not be read), `gateway.chat_run_transcription_no_transcript` (an
empty or absent `text`: an error, not a blank turn) and
`gateway.chat_run_transcription_reserved_field`. The endpoint's own refusals reach the run
through `upstreamErrorCode`, and all are labelled in `format.ts`'s `errorLabelByCode`,
worded for transcription, **except** `transcription.model_required` and
`transcription.invalid`, which are left unlabelled on purpose (as `speech.model_required`
and `images.model_required` are): a run always sends the thread's pinned model, and a
structurally broken form is not a user-correctable run condition. Both-directions tests pin
the mapped codes. A deadline is the shared `gateway.chat_run_timeout`.

**The transcription wait and the input clip.** During the run the bubble is
`TranscriptionPendingTurn`, `AudioPendingTurn`'s twin over the shared `RunPendingTurn`
(liveness from the run's own status, a server-measured elapsed clock, one static caption,
no progress figure). The **input** clip shows in the user bubble through the reused
`AudioTurn`, which fetches the blob once into an object URL (the blob endpoint answers no
`Range`) and revokes it on unmount. The composer attaches a file **or records** in-browser
(`MediaRecorder`), releasing the microphone tracks on stop, on a failed start, on a
recorder error and on unmount (#249's own fix), while send and discard revoke the preview's
object URL. **Whichever way the clip arrives, the composer converts it to WAV before it
enters the turn, so the upload is always a WAV**, because audio.cpp reads WAV only (§3.7):
`prepareAudioClip` (`chat/audioAttach.ts`, the one path both a picked file and the
recorder's "Use recording" take) decodes the bytes with WebAudio's `decodeAudioData`
(whatever the browser has the codec for: webm/opus, mp4/aac, mp3, ogg, flac or wav), renders
them through an `OfflineAudioContext` into one channel at 16 kHz and writes a canonical
44-byte RIFF/WAVE header plus 16-bit little-endian PCM (`shared/audioToWav.ts`), so the
data URL the turn carries, the stored blob and the upstream `file` part (named `audio.wav`)
are all `audio/wav` and the same bytes. The composer's own gate is only "plainly not audio
is refused" (an image, text, a PDF) before decoding; audio the browser cannot decode, a
browser without WebAudio and an empty clip are refused as such with nothing attached; and
the 20 MiB ceiling is checked on the upload and again on the WAV (16 kHz mono 16-bit is
32 KB a second, so a small compressed upload can come out far larger). While a clip is
converting, `ChatStore.audioConverting` is true and the composer shows an indeterminate
"Converting audio…" indicator and holds its attach, record and Send controls; attaches are
numbered, and only the newest one lands (a conversion superseded by a later attach, or
abandoned by removing or sending the clip, is discarded). The gateway
transcodes nothing; the conversion's accepted costs are in [Risks
§11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances). A transcription thread's first user turn is audio-only, so
`deriveTitleFromMessages` (the first user message's text) and the backend `deriveChatTitle`
find nothing; an untitled transcription chat is **titled from its transcript** on
completion (`titleFromTranscript`; a diarized turn's, from the `text` of its `speaker_transcript` part), falling back to the localized "Untitled" placeholder.

**A live input mode.** For a model the gateway says streams (`GET /api/portal/model-transcription-streaming`, §3.8
item 2), the composer's record-mode switch has a third choice beside attaching a file and recording a clip: **live**.
The microphone is streamed up a WebSocket while the user speaks and the transcript appears as it is said; on
Stop it lands as **one completed turn written directly, not a chat run** (the live endpoint has already done
and billed the work), so it bypasses the clip, the WAV conversion and the run described above (§3.8 item 9).

**A diarized transcript renders as who said what.** The `speaker_transcript` part is a variant of the frontend's
`ChatContentPart` union (`shared/chatContent.ts`), read by `speakerTranscriptOf`, which treats persisted history as input
rather than truth: a `turns` that is no list is no turns, an entry that is no object is dropped, a `speaker` or `text` that
is no string is empty and a time that is not a finite number is absent, which leaves a smaller transcript (down to its
plain `text`) rather than a row that cannot render. `DiarizedTranscript` lays it out as one block per turn in the order
spoken, with the span the turn covers when the model said (`m:ss`, or `h:mm:ss` from an hour on) and a label that is the
speaker's **number in order of first appearance in that transcript** ("Speaker 1", "Speaker 2", in both languages),
**never the id the model reported**, which is a free-form string that a label must assume nothing of; a stripe colour per
speaker only decorates. Because the turn has **no text part**, the readers that take "the turn's text" from a text part read
the part instead: **Copy** hands over the speaker view as one plain line per turn, **view raw** shows the whole `text`
without the speakers (as it does for a part left with no turns), and the chat title is derived from the part's `text`
(`deriveTitleFromTranscript`); the guards that read an empty text as "nothing has arrived yet" (the transcription wait, a
streaming row's awaiting-text state) count the part as an answer, so a finished diarized turn is never mistaken for a pending
run. Nothing but the portal's own history reads the part: the transcription run sends only the last user message's clip, so
the part is never sent upstream again.

**The turn is committed as structured content.** `portal.AssistantTurn` carries
an optional `ContentParts`, written as the message's `content` when it is
non-empty and ignored otherwise, so a text turn's stored shape stays
byte-for-byte what it was. An image turn's parts are OpenAI-style `image_url`
parts carrying `data:` URLs — one per item of the upstream `data[]`, which is
plural by design because the billed quantity comes from the response rather
than from the request's `n` (§3.4). That is the same shape an *uploaded* vision
image already has (§11), so history construction feeds a generated image back
as a vision input on the next turn with no extra code, and the transcript
renderer already understood it. A speech turn's part is an `audio_url` part (one for a clip that fits the per-blob
ceiling, several ordered ones for a longer answer, [ADR-070](../09-architecture-decisions.md#adr-070--long-speech-is-stored-as-multiple-ordered-wav-blobs-under-a-total-audio-cap-positional-order-with-no-migration-one-atomic-commit-an-honest-audio-too-large-error-that-still-bills-the-delivered-call-named-commit-failure-codes-and-a-gapless-client-side-stitch)),
`{"type":"audio_url","audio_url":{"url":"data:audio/wav;base64,…"}}`, `image_url`'s
twin, which no history construction ever feeds back as a vision input. A diarized transcription turn's part is a
`speaker_transcript` part (`{"type":"speaker_transcript","text":…,"turns":[…]}`), the turn's only part and no text part (the
diarized paragraph of this section).

**Images live outside the transcript ([ADR-056](../09-architecture-decisions.md#adr-056--chat-binary-payloads-live-in-an-owner-scoped-sealed-chat_blobs-store-and-the-transcript-references-them-by-gateway-url)).**
The `data:` parts above exist only until the commit: both an uploaded and a
generated image, and a speech reply's WAV, are moved into the owner-scoped `chat_blobs`
store (`extractChatBlobs`, which walks `image_url` and `audio_url` parts), and the part
that is sealed into the chat document carries
`/api/portal/chat-blobs/{id}` instead, so the document stays small and the
4 MiB cap bounds the text only. The extraction runs at exactly the **two run
commits** — `PrepareChatRun` (an upload, an `edited_history` image, an old
inline image not yet migrated) and `writeAssistant` (a generated image) — never
on `POST /api/portal/chats` (the chat row a blob's foreign key points at does
not exist yet) and never on the bare autosave `PUT` (it carries only what a run
already stored). It happens **before** the cap check, so an old, nearly full
inline thread can take its next turn, and the rewritten document and its new
blobs are written in one store transaction (`SaveChatWithBlobs`), so a refused
turn leaves nothing behind. It accepts only a standard-padded base64 `data:`
URL of `image/png`, `image/jpeg`, `image/webp` or `image/gif` in an `image_url` part, or
of the audio types in an `audio_url` part — `audio/wav` (a speech reply, and since the
composer converts every transcription clip to WAV, the clip the portal itself stores) and
the broader input family `audio/webm`, `audio/mpeg`, `audio/mp4` or `audio/ogg`, which the
allow-list **deliberately retains** although the composer no longer produces them (the store
is payload-type-agnostic and upstream plans MP3 support; each
kind takes only its own media family, so audio cannot be filed as a picture nor the
reverse), within
`MaxChatBlobBytes` (else `400 images.blob_type_unsupported` /
`images.blob_too_large`, codes that keep their image wording); a `/chat-blobs/` URL
arriving in request-supplied
content must reference a blob **this chat holds** (`400 images.blob_not_owned`),
verified only from the first message the request supplied (`verifyFrom`), so the
images the chat itself stored are not re-verified on every turn and checkpoint.
Old chats keep their inline `data:` parts, which still render and still run, and
migrate on their next run. Serving and ownership are
[Security, Authentication & Authorization
§13.1](security-auth-rbac.md#131-chat-binary-payloads-a-sealed-store-ownership-on-read-a-hardened-serving-url).

**A run's upstream history carries the bytes, never the URLs.** An upstream
cannot reach a gateway URL, and an adapter drops an image it cannot read without
an error (the Anthropic image-source conversion returns nil for a URL that is
neither `data:` nor `http(s)`), so a reference left in the request would make
the image silently vanish. `PrepareChatRun` therefore resolves the history it
returns through a **three-way dispatch** on the run's kind. A **text or speech** run takes
the default `resolveChatBlobRefs`: all
`/chat-blobs/` **image** URLs become `data:<type>;base64,...` URLs of the real bytes
through **one** batched, **chat-scoped** `ChatBlobsByIDs` call, so a foreign id
grafted into the transcript is simply absent and never resolves to another
user's bytes, and a real remote provider receives real bytes exactly as before.
Only **image** references are resolved here: a speech thread takes this branch too (it
carries no image of its own), but the walk reads image parts alone, so a stored WAV is
never fetched, unsealed or counted against `MaxRunHistoryBytes`, and an `image_url`
reference that names a non-image blob is treated as an image the chat does not hold.
A reference with no stored bytes (a foreign or never-stored id) is replaced by a `[image unavailable]` text part: the model is told, the
run continues, and the stored document is untouched. The bytes one run carries
are bounded by `MaxRunHistoryBytes`, counted per occurrence; a run over it is
refused `400 portal.chat_run_history_too_large` **before** its turn is stored
(declared sizes are checked first, so a refusal decrypts nothing), so a retry is
not a duplicate turn. The turn being sent keeps the bytes it was uploaded with
and needs no round trip, and an **image** run skips the history step (its
executor reads only the last user message, so decrypting the thread's images
would be wasted and the bound would refuse a thread for bytes never sent): it takes
`resolveImageRunSource` and
resolves that one message instead, so an edit's source and mask arrive as bytes
("An image turn is an EDIT", above). A **transcription** run is the twin on the audio
side: it takes `resolveTranscriptionRunSource` ([ADR-064](../09-architecture-decisions.md#adr-064--transcription-in-the-portal-chat-is-the-fourth-run-kind-the-model-is-the-affordance-the-audio-input-lives-in-chat_blobs-and-is-relayed-multipart-over-loopback-and-the-reply-is-the-ordinary-text-turn)),
which resolves the last user message's **audio** clip (the resolve walks were generalised
to a `blobPartKind`) and **refuses** a clip the chat does not hold, exactly as the edit
refuses a source it does not hold.

**The run's terminal event carries what was committed, and only that.** The
SSE `snapshot`/`done` events carry a `content_parts` field alongside `content`.
`content` is the run's streamed **text** buffer, and an image run never writes
a byte into it, so without `content_parts` the terminal event of a perfectly
successful image run carries **no content at all** — the browser sets the
bubble to `""`, its own empty-tail prune (correctly, by its own rule) deletes
the turn, and only the post-`done` refetch of the whole document (multi-megabyte
while images were inline; small now that they are not) puts it back. That made a best-effort optimisation the single thing
standing between the user and a blank thread, and a failed refetch followed by
the portal's ordinary debounced save then wrote the pruned transcript over the
server's good one. The field is set **only when `CommitAssistant` succeeded**,
so the event can never claim a turn the store refused; it rides on
`snapshot` as well as `done`, because a late subscriber inside the eviction
grace is served the terminal state as a snapshot and never sees a `done`.
The parts it carries are the ones as they were **produced** — the `data:`
URL, not the gateway URL the commit rewrote them to — so the bubble renders from
bytes it already has, and the post-`done` canonical refetch then swaps in the
stored form.

**And the portal never PUTs a transcript it cannot vouch for.** The
post-terminal canonical refetch marks the chat *unproven* before its request
and clears the mark only once it has adopted the server's answer. While the
mark stands, **no write may carry that chat's local transcript** — the
invariant, deliberately stated rather than a list of the functions that
currently honour it, because an enumeration goes stale the next time someone
adds a writer. The writers that carry a transcript (the debounced PUT, the
`pagehide` keepalive and the unmount flush) all refuse a stale chat, and the
user is told the tab has stopped persisting it. A rename satisfies the
invariant by carrying no transcript at all: it sends only the new title, and
the backend's PUT keeps the stored content when the body has no `content`
key.

A refetch of an image document can easily outlast the 800 ms save debounce,
so cancelling a pending save on failure would be too late — the mark has to
be armed before the request, not after it. Once set it stands for the rest of
the session: the run stays in the client's registry as a terminal entry, so
re-activating the chat prefers its streamed buffer over the freshly loaded
document and does not re-prove anything. Only a reload, or deleting the chat,
clears it, which is what both locales of the notice say.

**`PUT /api/portal/chats/{id}` is refused while a run is active for that
chat** — 409 `portal.chat_run_active`, the same sentinel the run-start endpoint
returns. That PUT writes the **whole** document, so a save racing a live run
silently overwrites what the run has already checkpointed or is about to
commit. The frontend's own skip is per-tab with no cross-tab signal, so a
second already-open view never learns a run started; the exposure window is the
run's duration, which an image run stretches from seconds to minutes, and what
it clobbers is a just-committed image.

**A rename is the one writer that reaches that 409 with no client-side gate,
so it rolls its optimistic title back.** `renameChat` sets the new title in
the sidebar before the PUT and never consults `isRunning`, so a rename during
a run shows a failure toast next to a title that still looks applied — and
stays that way until a reload silently reverts it. The rollback restores the
previous title (and the active-title ref) on **every** failure code, not only
409: a rename refused with 404 because the chat was deleted in another tab
leaves exactly the same lie on screen, and "which codes revert" is a
distinction nothing downstream could act on.

**`GET /api/portal/chats` still carries `max_content_bytes`, but it is
informational.** It is `portal.MaxChatContentBytes`, the 4 MiB cap on the chat's
**text** document, served rather than duplicated so a client never needs a second
literal that could drift, and deliberately not `omitempty` (a missing field and a
zero are the same thing on the wire). It used to feed the composer's
remaining-image-capacity line and the Send refusal behind it
([ADR-043](../09-architecture-decisions.md#adr-043--the-portal-image-turn-the-model-is-the-affordance-the-kind-is-pinned-to-the-thread)
(d)); with the images out of the document that estimate would have divided into
~60-character references, so it is removed, and **no portal code consumes the
field any more**. A text document that overflows the cap is still the server's
`400 portal.chat_too_large`, and the bounds that now limit images
(`MaxChatBlobBytes`, `MaxRunHistoryBytes`) are enforced server-side with their
own codes, not estimated in the client. Saving a stored image fetches the
serving endpoint with the session cookie and names the file from the response's
`Content-Type` (a `data:` URL from an old chat is still decoded in place).

## 13. Errors

Every inference error response uses the gateway-wide envelope
(`apierror.Response`, `internal/apierror/`), with two exceptions: the §9.4 `billing_error` body on `/v1/messages` and the §9.6 `usage_limit_reached` body on `/v1/responses`; both still carry the stable `error.code`:

```json
{"error": {"code": "provider.unavailable", "message": "...", "request_id": "req_..."}}
```

| Error code | HTTP status | Source |
|---|---|---|
| `request.*` (e.g. `request.model_required`, `openai.content_required`, `anthropic.content_unsupported`) | 400 | body failed `compat.Parse*`/`inference.Request.Validate` |
| `model.not_allowed` | 403 | service-token allowlist (§6 step 2) |
| `limit.rate_limited` / `.request_quota_exceeded` / `.token_quota_exceeded` | 429 | `PrincipalLimiter` admission gate; the two quota codes also carry `X-Should-Retry: false`, and on `/v1/messages` they come as a `billing_error` body (§9.4), on `/v1/responses` as a Codex `usage_limit_reached` body (§9.6); the usage-limit headers of those two blocks go out only for a token with `send_usage_limits`, the status, `Retry-After`, `X-Should-Retry`, the body and (Codex) `x-codex-promo-message` always; `.token_quota_exceeded` is also the usage-row code of a `/v1/realtime` session a re-check ended (close 1008, §3.11) |
| `limit.cost_budget_exceeded` | 402 (429 `billing_error` on `/v1/messages`, §9.4; 429 `usage_limit_reached` on `/v1/responses`, §9.6; their usage-limit headers only for a token with `send_usage_limits`) | `PrincipalLimiter` admission gate, with `X-Should-Retry: false`; also the usage-row code of a `/v1/realtime` session a re-check ended (close 1008, §3.11) |
| `limit.vendor_cost_exceeded` | 429 (a `billing_error` body on `/v1/messages`, §9.4; a `usage_limit_reached` body on `/v1/responses`, §9.6) | the vendor cost check after `Resolve` picked a vendor account: a budget, per-user or total limit past its tolerance band with no allowed fallback, with `X-Should-Retry: false` and a sentence per kind; no usage row ([External Vendor Accounts §5.7](external-vendor-accounts.md#57-limits)) |
| `server_override.forbidden` | 403 | re-authorization failure (§6) |
| `responses.endpoint_disabled` | 404 | the resolved application/spec's effective `ResponsesMode` is `disabled` (§6) |
| `messages.endpoint_disabled` | 404 | the resolved application/spec's effective `MessagesMode` is `disabled` (§6) |
| `messages.invalid_output_config` | 400 | a request whose reasoning effort cannot be read without guessing, for every token: on a native relay to a covered target (llama.cpp, vLLM, llama-swap, Strata) a non-string `output_config.effort`, a non-object `chat_template_kwargs` (Strata: `output_config` on Messages, `reasoning` on Responses) while a requested level is about to be written into it, or two effort fields that disagree; on every translate request a non-string effort or an `output_config` that is neither an object nor `null` (§9.2) |
| `images.model_required` / `images.prompt_required` | 400 | the images body failed `validateImagesRequest` (§3.4), or the edit form failed its twin `validateImageEditRequest` (§3.5) |
| `images.response_format_unsupported` | 400 | a `response_format` other than `b64_json` or absent — including OpenAI's own documented default, `url`, and any non-string value (§3.4) |
| `images.stream_unsupported` | 400 | an images request asking for a streamed response (`stream: true`, or a non-boolean `stream`); this endpoint is pinned to the buffered path (§3.4) |
| `images.image_required` | 400 | an image edit whose form has no non-empty part under `image` or `image[]` (§3.5) |
| `images.mask_invalid` | 400 | an edit's mask that is not the first source's size, is past 16 megapixels, or has no transparent pixel (§3.5) |
| `images.edit_unsupported_format` | 400 | an edit's mask that is not a readable PNG, or — when a mask is sent — a source that is not a readable PNG or JPEG (§3.5) |
| `images.edit_unavailable` | 404 | an edit resolved to an agent-launched model whose agent has not declared `multipart_proxy` (an agent older than 0.9.0, or one that has not reported since the gateway restarted or the agent was upgraded); nothing is relayed (§3.5) |
| `request.body_too_large` | 413 | an edit body over `OP_AI_GATEWAY_MAX_IMAGE_EDIT_BODY_BYTES`, a transcription body over `OP_AI_GATEWAY_MAX_AUDIO_TRANSCRIPTION_BODY_BYTES`, or either one over the agent router's 32 MiB once the gateway has prepared it (§10) |
| `images.upstream_error` | the upstream's own status | a non-2xx `sd-server` body normalised into the OpenAI error object; `type` and `code` are the **gateway's**, never the backend's (§3.4) — an edit relays it the same way |
| `systemone.model_required` | 400 | `validateSystemOneRequest` (§3.9): `model` absent, not a string, or blank |
| `systemone.questions_required` | 400 | `validateSystemOneRequest` (§3.9): `questions` absent, not an object, or `{}` |
| `systemone.stream_unsupported` | 400 | `validateSystemOneRequest` (§3.9): `stream` present and neither `false` nor `null` (System One has no streaming) |
| `decisions.model_required` / `decisions.questions_required` / `decisions.stream_unsupported` | 400 | `validateDecisionsRequest` (§3.10): `model` absent, not a string or blank; `questions` absent, not an array or empty; `stream` present and neither `false` nor `null` |
| `decisions.input_unsupported` / `decisions.question_invalid` | 400 | the translate route's request translation (§3.10 item 5) refused an `input` or an instruction it cannot express (a non-user role, an item type other than `message`, an image that is not a `data:` URL, any other part type) or a malformed question (unknown type, no choices or levels, a choice value that is not a non-empty string or boolean, a choice description that is not a string, colliding choice keys); an empty `input` array, or messages that carry no parts at all (empty `content` arrays), is refused `input carries no content` (not `input: ""`); nothing was sent upstream. Once a target is resolved, the refusal's usage row carries it (§3.9 item 11, *Refusal rows*) |
| `decisions.endpoint_disabled` / `systemone.endpoint_disabled` | 404 | the resolved target's effective `decisions_mode` / `systemone_mode` is `disabled` (§6); only a `server_agent` spec reaches it, an ordinary application with the mode disabled is no candidate (`routing.no_model_route`) |
| `decisions.upstream_error` | the upstream's status (translate, non-2xx), else 502 | the gateway's own envelope: a translated request's non-2xx System One answer (message naming the upstream status and message; a 501 adds guidance), or `502` for a decisions answer that is over the buffer bound, broken off or untranslatable (§3.10 items 6-7); a passthrough non-2xx is relayed verbatim instead. On the **emulated** route, `502` for a chat answer that is not the schema's JSON (tokens recorded), and the replacement of a provider error's generic `provider.unavailable` (§3.10 item 13) |
| `systemone.upstream_error` | 502; the upstream's status for a translated non-2xx | `/v1/systemone`: for a token that opted into confidence normalization, an answer over the buffer bound or broken off (§3.9 item 9); on the **translate** route, a 2xx OpenAI Decisions answer that cannot be expressed in System One (a wrong type, a missing answer, an unusable body: `502`) and a non-2xx upstream answer (the upstream's own status, the message naming it; a `501` adds guidance) (§3.9 item 12); on the **emulated** route, as `decisions.upstream_error` there (§3.9 item 15) |
| `systemone.refused` | 422 | the translate route's OpenAI Decisions upstream refused one or more questions; the message names the keys. It is the one decision error whose `type` is `refusal` (the upstream answered and declined, which is not an upstream failure); the others keep `upstream_error`. It wins over a malformed sibling answer, and the row records the upstream's tokens (§3.9 item 12) |
| `systemone.question_type_unsupported` / `systemone.field_unsupported` | 400 | the translate route's request translation (§3.9 item 12) refused a question `type` other than `noul`, `choice` and `score`, or a field or shape OpenAI Decisions cannot express (an unsupported top-level field, a missing or scalar `state`, a duplicate or `null` question, a bad `images` entry, malformed criteria); nothing was sent upstream |
| `speech.model_required` / `speech.input_required` | 400 | the speech body failed `validateSpeechRequest` (§3.6): no `model`, or no non-empty string `input` |
| `speech.response_format_unsupported` | 400 | on a request that does not stream, a `response_format` other than `wav`, `pcm` or absent — `mp3`, `opus`, `flac`, `aac`, `json`, `b64_json` and any non-string value (the compressed ones are issue #264); on a streamed request, one other than `pcm` or absent (§3.6) |
| `speech.stream_unsupported` | 400 | a speech request whose stream fields the relay cannot honor: a non-boolean `stream`, a `stream_format` other than `sse` or `audio` or one on a request that does not stream, or `response_format=wav` beside `stream: true` (audio.cpp serves streaming only as `pcm`) (§3.6) |
| `speech.pcm_unavailable` | 502 | a one-shot `pcm` request whose synthesized clip cannot be served as raw PCM: the mapped model's native WAV is not 16-bit mono PCM, is structurally unsound or declares a data size past the upstream's body, or the 2xx declared no usable `Content-Length` (§3.6 item 2a). A **post-synthesis** code, so recorded as an error row billed `(audio_second, 0)` |
| `speech.upstream_error` | the upstream's own status | a non-2xx audio.cpp body that was a **plain string**, wrapped into the OpenAI error object with the gateway's own `type: "upstream_error"`; an already OpenAI-shaped body passes through with its own `type` and `code`, and any other body is relayed unchanged (§3.6) |
| `transcription.model_required` / `transcription.file_required` | 400 | the transcription form failed `validateTranscriptionRequest` (§3.7): no `model`, or no non-empty part named `file`; and, for `model` alone, a blank `model` query on the bearer live endpoint (§3.8) |
| `transcription.invalid` | 400 | a structurally broken form (§3.7): not `multipart/form-data` or no boundary (a JSON body included), a truncated or malformed part, a field over 1 MiB, a repeated single-use field, a body that could not be read — or **more than one** non-empty `file` part |
| `transcription.response_format_unsupported` | 400 | a `response_format` other than `json` or absent — `verbose_json`, `text`, `srt`, `vtt` and any other value (§3.7) |
| `transcription.stream_unsupported` | 400 | a **non-boolean** `stream`, or any `stream_format` — the only shapes still refused, since a `stream=true` against a `mode=streaming` model is now served as an SSE relay (§3.7 items 5, 11) |
| `transcription.unavailable` | 404 | a transcription resolved to an agent-launched model whose agent has not declared `multipart_proxy` (an agent older than 0.9.0, or one that has not reported since the gateway restarted or the agent was upgraded); nothing is relayed (§3.7) |
| `transcription.upstream_error` | the upstream's own status, or **502** | a non-2xx audio.cpp body that was a **plain string**, wrapped into the OpenAI error object with the gateway's own `type: "upstream_error"` (an already OpenAI-shaped body passes through with its own `type` and `code`, and any other body is relayed unchanged); **and**, as a 502, a 2xx response that was **over the buffer bound** or broke off mid-read, with nothing of the body written (§3.7) |
| `transcription.live_params_invalid` | 400 | the live-transcription params are out of range or absent, on either transport (the portal ticket's body or the bearer `/v1/audio/transcriptions/live` query): `sample_rate` (outside 1000 to 384000), `channels` (outside 1 to 16), `sample_format` (not `s16le` or `f32le`) or `language` (outside `[A-Za-z0-9_-]`, up to 64); refused before admission so no session is opened that could only bill a loud zero (§3.8). Surface-neutral since [ADR-073](../09-architecture-decisions.md#adr-073--portal-live-transcription-loops-back-through-the-public-v1audiotranscriptionslive-one-canonical-relay-that-resolves-admits-guards-and-bills-once), which phase 1 namespaced under `portal.` |
| `transcription.live_not_streaming` | 409 | the live-transcription model resolved to a mapping with no stored `transcription_streaming = yes` verdict; the shared gate's refusal on the portal ticket and the bearer endpoint alike (§3.8) |
| `transcription.live_agent_unsupported` | 409 | the live-transcription model is agent-launched and its agent has not declared `fullduplex_proxy` (an agent older than 0.12.0, or one that has not reported since the gateway restarted or the agent was upgraded); a direct `audio_cpp` target is exempt; the shared gate's refusal on both transports (§3.8) |
| `transcription.live_busy` | 503 | the route of a bearer `/v1/audio/transcriptions/live` request already has an active live session (audio.cpp serves one `/live` per model); transient, the slot frees when that session ends; refused before a byte moves, so no usage row. A portal session meets the same refusal on its loopback and sees it as a generic `error` frame (§3.8) |
| `portal.live_transcription_ticket_failed` | 500 | the ticket could not be minted (no ticket store, or the random source or the encoding failed); portal-only, the bearer endpoint mints no ticket (§3.8) |
| `model.transcription_streaming_failed` | 500 | a store failure while reading `GET /api/portal/model-transcription-streaming`; never read as `streaming: false` (§3.8 item 2) |
| `routing.no_model_route` | **404** | no mapping for the model/flavor — and what an all-chat model **group** answers a capability-carrying request, what the images, speech and transcription relays answer when the resolved agent-launched child's spec excludes `openai_images` (`openai_audio` for speech and transcription), and what the text translate path answers when that child's spec is images-only or audio-only (§6) |
| `routing.no_healthy_host` | **503** | mappings exist but every candidate is gated |
| `runtime.cluster_start_failed` / `runtime.cluster_unavailable` | **503** | the only candidates left were llama.cpp RPC cluster heads the cluster gate excludes: cooling down after a failed start, a lost member or a crash of the head (`runtime.cluster_head_crashed`, or the agent's own code), or unusable otherwise (withheld, blocked, a member server not selectable or held by a benchmark); answered instead of `routing.no_healthy_host`. The code stays the stable one; when a recorded failure excludes the head (the cooldown, a terminal block) the message ends with `(cause: <code> at member <position>)` or `… at the head)`, e.g. `runtime.cluster_member_lost at member 0` after the watchdog stopped the head ([Routing & Model Selection §11](routing-and-model-selection.md#11-cluster-heads-the-cluster-gate)) |
| `runtime.cluster_not_ready` / `runtime.cluster_member_unreachable` | **503** | the agent refused a cluster head a request reached: it has not formed (a race with a stop, after the one retry; a relay that does not retry; a server override) or a member is unreachable. A start the retry ran that failed answers `runtime.cluster_start_failed` (or `.cluster_member_unused` / `.cluster_unavailable`) instead ([Routing & Model Selection §11](routing-and-model-selection.md#11-cluster-heads-the-cluster-gate)) |
| `routing.voice_unavailable` | **503** | a speech request named a `voice` that at least one candidate is **known** (from its cached voice list) to lack while an eligible candidate (one that lists it, or of unknown/uncached status) remained, so the voice **narrowed** the candidates to the eligible ones and none of those is usable (unreachable, unhealthy or busy) — `routing.no_healthy_host`'s narrower twin, answered instead of it **only** when the voice narrowed the pool; a voice no candidate is known to lack, or one **every** candidate is known-absent for (fail open), never produces it ([Routing & Model Selection §2.5](routing-and-model-selection.md#25-the-voice-filter-speech-only-fail-open), §3.6 item 8) |
| `model.name_required` | 400 | `GET /v1/audio/voices` without a non-blank `model`, or `GET /api/portal/model-voices` (and `model-image-options`) without a non-blank `name`: a client bug an empty list would hide (§3.6 item 8) |
| `model.voices_failed` | 500 | a store failure while reading the voices cache or the visibility it depends on, on either voices route; never read as an empty list (§3.6 item 8) |
| `routing.model_not_capable` | 404 | candidates exist for the model but none carries a `yes` verdict for a capability the endpoint requires — for an edit's `image_edit`, one that is not **derived**: no `image: yes`, or an operator's `image_edit: no`; for speech or transcription, no `(speech, yes)` or `(transcription, yes)` verdict, an unprobed model included ([Routing & Model Selection §2.3](routing-and-model-selection.md#23-the-capability-gate)) |
| `routing.admission_queue_timeout` / `_full` | 503 | admission queue (see [Routing & Model Selection §6.3](routing-and-model-selection.md)) |
| `provider.timeout` / `.invalid_response` / `.unavailable` | 502 | upstream call failed or returned something unparseable |
| `provider.stream_idle_timeout` | mid-stream error frame | idle watchdog fired (§7) |
| `provider.client_disconnected` | (no frame written) | client gone before/during the stream |

**`routing.no_model_route` and `routing.no_healthy_host` were 502 until the
capability gate landed**, because neither had a case in `completionHTTPStatus`
and both fell through to the 502 default that genuine upstream failures use.
Remapping them was folded into the change that added
`routing.model_not_capable` rather than deferred: a refusal that is legible on
the new branch and illegible on the two next to it is not legible at all. **The
remap is global** — every endpoint in §3, prefixed aliases and streaming
variants included — and it is the one externally visible behavior change, so a
consumer whose retry policy distinguishes 502 (retryable) from 404 (terminal)
now gets the correct reading of a fact that used to be misreported
([ADR-042](../09-architecture-decisions.md#adr-042--the-images-gate-keys-on-a-required-capability-and-an-absent-verdict-refuses)).

**Not every rejection becomes a usage event, and the line is `Resolve`.**
`Server.recordUsage` is called only from the paths that have a resolved (or
attempted) `routing.Target`, so a request refused *before* `Resolve` leaves no
`usage_events` row at all:

- **Not recorded** — the four gates `inferencePreflight` and the body parse run
  first: `request.*` (the body failed `compat.Parse*`/`Validate`),
  `model.not_allowed`, every `limit.*` denial from the **principal limiter**,
  and `server_override.forbidden`. Each writes its response and returns; no
  upstream is contacted and nothing reaches `recordUsage`.
- **Recorded**, with `status:"error"` — everything from `Resolve` onward:
  `routing.no_model_route` / `routing.no_healthy_host` /
  `routing.voice_unavailable` / `routing.model_not_capable`, both
  `routing.admission_queue_*` rejections,
  `responses.endpoint_disabled` / `messages.endpoint_disabled` (only knowable
  after model resolution, and recorded against the resolved target), the native
  relay's `messages.invalid_output_config` (§9.2; its translate-path twin is a
  parse failure and, as above, not recorded), and every
  `provider.*` outcome. The images codes fall on both sides of the line, as the
  rule predicts: the `images.*` 400s of both endpoints (`images.model_required`,
  `images.prompt_required`, `images.response_format_unsupported`,
  `images.stream_unsupported`, and the edit's `images.image_required`,
  `images.mask_invalid` and `images.edit_unsupported_format` — the mask is
  converted before the preflight on purpose), the edit's `request.invalid`
  refusals of a malformed form and its client-body `413` are pre-`Resolve`
  validation and are **not** recorded, while `images.upstream_error`,
  `images.edit_unavailable` and the `413` of a prepared body that is too large for
  the agent are post-`Resolve` and **are** — carrying `billing_unit: "image"` with
  a zero quantity, because nothing was produced
  ([§8.4.1](telemetry-usage-observability.md#841-the-usage-event)). The speech
  codes split the same way: the `speech.*` 400s of §3.6 are pre-`Resolve`
  validation and are **not** recorded, while a speech request that fails from
  `Resolve` onward (an upstream error included) **is**, carrying
  `billing_unit: "audio_second"` with a zero quantity. The transcription codes split
  the same way: the `transcription.*` 400s of §3.7 (`model_required`, `file_required`,
  `invalid`, `response_format_unsupported`, `stream_unsupported`) and the client-body
  `413` are pre-`Resolve` validation and are **not** recorded, while
  `transcription.unavailable`, the `413` of a prepared body that is too large for the
  agent, `transcription.upstream_error` (a normalised upstream error and the 502 of an
  over-bound or broken 2xx response alike) and every other failure from `Resolve` onward
  **are**, carrying `billing_unit: "audio_second"` with a zero quantity.

So the honest answer to "is my 429'd request in Activity?" is *it depends which
429*: a principal-limiter denial is not, a 503 from the capacity queue is.

**Two different gates are called "admission" in this repository, and they fall
on opposite sides of that line.** (1) The **principal limiter**
(`PrincipalLimiter.Admit`) is the per-principal rate/quota/budget gate; it runs
pre-`Resolve`, answers 429/402, and is **not** recorded. (2) The **CP4 capacity
admission queue** (`routing.ErrAdmissionQueueTimeout` / `...Full`) is the
bounded FIFO wait for a serving slot; it runs *inside* `Resolve`, answers 503,
and **is** recorded. A third, unrelated sense — the agent-side co-residency and
VRAM admission for managed model *processes* — belongs to
[Agent-Managed Model Runtime](agent-runtime-manager.md) and never touches an
inference request's usage row. See [Telemetry, Usage Analytics &
Observability §8.4.1](telemetry-usage-observability.md#841-the-usage-event) for
the row itself and [§8.4.5](telemetry-usage-observability.md#845-cost-and-currency)
for what the limiter reads.

## 14. Configuration reference

| Env var | Default | Governs |
|---|---|---|
| `OP_AI_GATEWAY_STREAM_IDLE_TIMEOUT` | `120s` | idle-inactivity watchdog for all streaming/native-passthrough responses (§7); `0`/negative disables it there. The gateway's own benchmark streams fall back to 2 minutes instead, and wait for their first event up to the larger of the application's `timeout_ms` and their idle budget while the upstream sends keepalive comments (§7.2) |

See [Configuration](configuration.md) for the full variable list.

## Related chapters

- [Routing & Model Selection](routing-and-model-selection.md) — how
  `Resolver.Resolve` turns `(model, api_flavor)` into the `routing.Target` this
  chapter dispatches on, and how model groups/affinity/capacity interact with
  an inference request.
- [Security, Authentication & Authorization](security-auth-rbac.md) — bearer
  tokens, service accounts, the portal session/CSRF model, and the
  `PrincipalLimiter` admission gate referenced in §3 and §13.
- [Telemetry, Usage Analytics & Observability](telemetry-usage-observability.md) —
  how every completed/failed/streamed request in this chapter becomes a usage
  event, and the optional encrypted payload capture threaded through
  `complete`/`completeStream*`.
- [Agent-Managed Model Runtime](agent-runtime-manager.md) — the feature built
  around §7.1: on-demand model starts behind one router port, and the timeout
  budget that spans the gateway's deadlines and the agent's per-spec ones.
