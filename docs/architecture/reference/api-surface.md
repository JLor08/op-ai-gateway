# HTTP API Surface (Reference)

Grouped reference for every HTTP route registered by the gateway (`internal/gateway/server.go` and its per-feature files), the auth mode each group expects, and a one-line purpose per endpoint. For the configuration that drives these routes, see [Configuration](../cross-cutting/configuration.md); for the underlying RBAC/session model, see the security & auth chapter.

## Auth modes

| Mode | How it's presented | Resolved by |
|---|---|---|
| **Public** | No credential | handler reads nothing auth-related |
| **Session + CSRF** | `op_ai_gateway_session` cookie; unsafe methods (non-GET/HEAD/OPTIONS) additionally require header `X-OP-CSRF: 1` | `authenticateWeb` |
| **Bearer** | `Authorization: Bearer <token>` — a user API token or a service token | `authenticate` |
| **Session-or-bearer** | Either of the above, resolved by the same call | `authenticateWeb` (used by every `requireWebScope`/`requireWebAnyScope` check) |
| **Bearer-only (any scope)** | Bearer only, accepting one of several scopes — used where a session principal must not be allowed (service-account-only paths) | `authenticate` via `requireAnyScope` |
| **Bearer-or-loopback (any scope)** | Bearer, **or** the internal trusted-loopback header pair (`X-OP-Internal-Auth` + `X-OP-Internal-User`) — never a session cookie | `authenticateInternalOrBearer` via `requireInternalOrBearerAnyScope`; used only by `/v1/images/generations`, `/v1/images/edits`, `/v1/audio/speech`, `/v1/audio/transcriptions`, `/v1/audio/transcriptions/details`, `/v1/audio/transcriptions/live`, `/v1/audio/voices` and `/v1/realtime` |
| **Live-transcription ticket** | An encrypted, single-use ticket of about 30 s, minted by `POST /api/portal/transcription-live-ticket` and presented as a `Sec-WebSocket-Protocol` value (never in the URL); no cookie and no header is read; the **browser's WebSocket only**, the bearer `/v1/audio/transcriptions/live` mints and redeems none | `liveTicketStore.Redeem` in `handleLiveTranscription`, **before** `websocket.Accept` ([ADR-072](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input)) |
| **Voice-chat ticket** | The twin of the live-transcription ticket: an encrypted, single-use ticket of about 30 s, minted by `POST /api/portal/voice-chat-ticket` and presented as the second `Sec-WebSocket-Protocol` value (the first is the fixed `op-voice-chat`), never in the URL; it carries **three** resolved targets, the chat, its speech settings and the principal's attribution; no cookie and no header is read; the **browser's WebSocket only** (Voice Chat has no bearer API) | `voiceTicketStore.Redeem` in `handleVoiceChat`, **before** `websocket.Accept` ([ADR-078](../09-architecture-decisions.md#adr-078--voice-chat-one-orchestration-websocket-composes-the-three-v1-cores-as-a-server-side-state-machine-with-a-pause-tolerant-continuation-window-a-deferred-commit-and-a-playout-aware-half-duplex-gate)) |
| **Agent token** | `Authorization: Bearer <agent-secret>`, a separate per-AI-server credential (hashed lookup against `agent_tokens`, unrelated to user API tokens) | `authenticateAgent` |

**Loopback-only routing headers (#340).** Three headers steer how a voice chat's per-turn requests are routed
and are honoured **only** on the full internal loopback pair (`loopbackRouting`, `internal/gateway/auth.go`); from
any other caller they are ignored, so the edge proxy need not strip them. `X-OP-Realtime-Required: 1` puts the
request under the real-time gate (a client sending it could only narrow its own pool);
`X-OP-Preferred-Instance: <mapping_id>#<k>` names the gateway instance key the leg would like to be served on; and
the response header `X-OP-Served-Instance` names the instance the request was routed to, written only for a request
that carried a preference and only for an instance of a replicable spec
([Routing & Model Selection §10.8–§10.9](../cross-cutting/routing-and-model-selection.md#109-voice-instance-stickiness)).

On top of the auth mode, most session/bearer routes additionally require a **scope**:

| Scope | Granted to | Notes |
|---|---|---|
| `gateway:use` | every active user session; every ordinary API token | baseline — required by nearly all `/api/portal/*` and the inference/compat endpoints |
| `llm:invoke` | service tokens (service accounts) | narrower alternative accepted by inference/compat endpoints alongside `gateway:use`, per `requireAnyScope`/`requireWebAnyScope` |
| `admin` | user role `admin` or `system_admin` | required by global-admin management endpoints (servers/applications/mappings, model groups, model visibility, admin user-limits, `/api/admin/*`) |
| `system` | `system_admin` role **and** an elevated (step-up) session | required by every `/api/system/*` endpoint except the two public theme routes |

Many `/api/portal/*` endpoints (servers, applications, mappings, services, projects, groups, resource-groups) are gated at the HTTP layer only by the `gateway:use` baseline; **object-level authorization** (ownership, admin-group co-management, project/service delegate tiers) is then enforced inside `internal/portal.Service` itself, with a consistent no-existence-leak 404 for anything outside the caller's manageable set. The tables below note the small set of endpoints that additionally require the blanket `admin` or `system` scope at the HTTP layer.

## Dual-mux dispatch (agent endpoints)

The five `/api/agent/v1/*` handlers are registered identically on **both** the public mux (`s.mux`) and the dedicated mesh/agent mux (`s.agentMux`, served on a separate NetBird-facing listener when configured — see [Configuration §"Agent listener"](../cross-cutting/configuration.md)). Per-listener behavior (e.g. mesh-only enforcement, observed-TLS transport reporting) is threaded through the request context, not the handler function, since the same Go function backs both registrations.

```mermaid
flowchart TD
    Req[Incoming request] --> Dispatch{"Which listener?"}
    Dispatch -->|main HTTP listener| PubMux["s.mux (public)<br/>serveWith(..., public=true)"]
    Dispatch -->|"dedicated agent listener<br/>(NetBird-only, if configured)"| AgentMux["s.agentMux<br/>serveWith(..., public=false)<br/>+ withAgentListenerContext"]
    PubMux --> AgentAuth["authenticateAgent<br/>(agent-token bearer)"]
    AgentMux --> AgentAuth
    AgentAuth --> Handlers["telemetry / stream / system-report<br/>certificate / ca / proxy-routes / download"]
```

Only requests that actually arrived on `agentMux` get `r.TLS` transport-hop reporting recorded (a public-mux request may be proxied over plaintext loopback internally and would misrepresent the real mesh transport).

## 1. Inference / compatibility endpoints

Client-facing, OpenAI/Anthropic/Codex/Claude-Code-compatible completion, image-generation, speech-synthesis, speech-transcription and model-listing routes. All require **session-or-bearer**, **bearer-only**, or (for the two image endpoints and the five audio endpoints alone, `/v1/images/generations`, `/v1/images/edits`, `/v1/audio/speech`, `/v1/audio/transcriptions`, `/v1/audio/transcriptions/details`, `/v1/audio/transcriptions/live` and `/v1/audio/voices`) **bearer-or-loopback** auth with scope `gateway:use` or `llm:invoke` (service tokens); see the table for which variant each path uses. `/v1/responses` and `/v1/messages` also attempt **native passthrough** first (proxying the raw body straight to an upstream that natively speaks Codex/Claude Code) before falling back to translation. `/v1/images/generations` and `/v1/images/edits` are passthrough-**only** — they have no translate path, and admission to them takes an application that declares the `openai_images` flavor and a mapping whose `image` capability verdict is `yes` (for an edit: whose derived `image_edit` capability holds, below) — plus, for an agent-launched model, a runtime spec that declares the flavor too. `/v1/audio/speech` is passthrough-**only** the same way, and its admission takes an application that declares the `openai_audio` flavor and a mapping whose `speech` capability verdict is `yes` ([ADR-061](../09-architecture-decisions.md#adr-061--speech-is-the-second-endpoint-on-the-capability-gate-a-distinct-speech-capability-a-coarse-openai_audio-flavor-the-audio_cpp-kind-and-a-binary-relay-that-serves-wav-only)). `/v1/audio/transcriptions` is passthrough-**only** too, under the same `openai_audio` flavor, and its admission takes a mapping whose `transcription` capability verdict is `yes` ([ADR-062](../09-architecture-decisions.md#adr-062--transcription-is-multipart-in-and-json-out-on-the-shared-openai_audio-flavor-a-distinct-transcription-capability-billing-read-from-the-response-body-and-every-divergence-from-speech-keyed-on-the-endpoint)). `/v1/systemone` is passthrough-**only** as well and **bearer-only** (never a session cookie or the internal loopback), under its own `decisions` flavor: its admission takes an application that declares `decisions` and a mapping whose `decision` capability verdict is `yes` ([ADR-097](../09-architecture-decisions.md#adr-097--system-one-decisions-a-third-non-text-flavor-a-probe-written-decision-capability-and-a-value-for-value-relay-phase-1-of-373)). `/v1/decisions` is **bearer-only** too and takes the same `decisions` flavor, but is not passthrough-only: a model that answers OpenAI's Decisions API natively gets the client's body passed through, and a model that only speaks System One is served through a request and response **translation**, chosen after the resolve by the application's or spec's `decisions_mode` and the mapping's two verdicts (`decision`, `decision_openai`); its pre-resolve gate is the derived `any_decision` requirement ([ADR-098](../09-architecture-decisions.md#adr-098--openai-decisions-a-request-flavor-decision-modes-a-probe-written-decision_openai-capability-and-a-system-one-translator-phase-2-of-373)).

| Path(s) | Method | Auth | Purpose |
|---|---|---|---|
| `/v1/chat/completions`, `/openai/v1/chat/completions` | POST | Session-or-bearer, `gateway:use`\|`llm:invoke` | OpenAI-compatible chat completions (streaming supported). **Inline media for sglang-omni, no host paths for SGLang:** when the resolved target is an agent-launched `sglang_omni` runtime spec, every `image_url.url` must be an inline `data:` URL; when it is an `sglang` spec, a `data:`, `http://` or `https://` URL (the scheme case-insensitive). Otherwise the request is refused with 400 `chat.media_url_unsupported` after routing (the message names the field, never the value; logged at Warn, recorded as a usage row without an upstream call), because sglang-omni reads a bare path from the model host and fetches any URL, and SGLang reads a `/` or `file://` reference from its host. The same refusal covers the translated `/v1/responses` and `/v1/messages` paths, and for an `sglang_omni` target a `passthrough` mode of either is served as translate, so neither reaches it raw (a Responses translation keeps text only). A raw passthrough to an `sglang` target is not checked. **No host paths for Strata:** for a `strata` application or spec, every image reference must start with lowercase `data:`, `http://` or `https://`, on the translate path and, because Strata keeps both coding-agent modes at `passthrough`, in the raw `/v1/messages` and `/v1/responses` body too (Anthropic `image`/`document` sources and `input_image`/`image_url` parts at any depth), else the same 400 ([ADR-111](../09-architecture-decisions.md#adr-111--strata-one-type-string-for-an-application-and-a-runtime-spec-a-main-last-gpu-placeholder-and-an-opt-in-windows-job-object-process-tree)). Other targets are unchanged. |
| `/v1/responses`, `/openai/v1/responses` | POST | Bearer-only, `gateway:use`\|`llm:invoke` | OpenAI Responses API (Codex); native passthrough when the target app supports it, or when the target is an OpenAI vendor account the calling token may use (the caller's own, or one shared with the caller; per-token opt-in, [§11](../cross-cutting/external-vendor-accounts.md#11-per-token-vendor-access)), subscription or api-key ([External Vendor Accounts §4.2](../cross-cutting/external-vendor-accounts.md#42-openai)). On the passthrough, `retry-after` and `x-should-retry` are relayed and the Codex `x-codex-*` usage-limit family only to a caller entitled to the account's figures whose token has `send_usage_limits` ([ADR-110](../09-architecture-decisions.md#adr-110--usage-limit-signals-leave-the-gateway-only-for-tokens-that-opt-in-and-what-stops-a-retry-survives-without-it)); a success from a target with no windows of its own carries the caller's last ones, unless the principal's own limit is at 75 % or more and takes over ([API Compatibility & Inference §9.5](../cross-cutting/compatibility-and-inference.md#95-codex-usage-limit-display)). **Refusals** include the principal's quota or cost-budget denial, which here is a `429` with a Codex `usage_limit_reached` body (`code` `limit.request_quota_exceeded`, `limit.token_quota_exceeded` or `limit.cost_budget_exceeded`, plus `resets_at`), `Retry-After`, `X-Should-Retry: false`, `x-codex-promo-message` and, only for a token with `send_usage_limits`, the default `x-codex` window at 100 % (and without `codex_model_switch_prompt`, the credits flags); a principal with a quota or budget also gets its fullest limit in the default `x-codex` family on a success that carries no fresh subscription figures, and from 75 % of that limit instead of cached ones (token with `send_usage_limits` only) ([API Compatibility & Inference §9.6](../cross-cutting/compatibility-and-inference.md#96-codex-display-of-the-gateways-own-limits)). A **vendor cost limit** of the account that serves the request ([ADR-127](../09-architecture-decisions.md#adr-127--vendor-cost-limits-are-read-time-vendor-cost-with-a-tolerance-band-enforced-after-resolve-with-a-same-group-only-fallback)) refuses in the same `usage_limit_reached` shape with `code` `limit.vendor_cost_exceeded` and promo `OP AI Gateway: ` plus the per-kind sentence; in its tolerance band it is written as the default window at 100 % and takes over fresh `x-codex-*` figures on that reply |
| `/v1/messages`, `/anthropic/v1/messages` | POST | Bearer-only, `gateway:use`\|`llm:invoke` | Anthropic Messages API (Claude Code); native passthrough when the target app supports it, or when the target is an Anthropic vendor account the calling token may use (the caller's own, or one shared with the caller; per-token opt-in, [§11](../cross-cutting/external-vendor-accounts.md#11-per-token-vendor-access)), **api-key or subscription** ([External Vendor Accounts §4.1](../cross-cutting/external-vendor-accounts.md#41-anthropic); a subscription account has the Claude-Code system block injected first, the client's `anthropic-beta` is forwarded verbatim on either, and an `openai_*` request to either account still translates) — the only path where Anthropic streaming works end-to-end. **Refusals** include the principal's quota or cost-budget denial, which here is a `429` with a `billing_error` body (`limit.request_quota_exceeded`, `limit.token_quota_exceeded` or `limit.cost_budget_exceeded`), `Retry-After` and `X-Should-Retry: false` (plus the unified usage headers, only for a token with `send_usage_limits`); a principal with a quota or budget also gets the overage-window usage headers on a success, for such a token ([API Compatibility & Inference §9.4](../cross-cutting/compatibility-and-inference.md#94-claude-code-display-of-the-gateways-own-limits)). A **vendor cost limit** of the account that serves the request ([ADR-127](../09-architecture-decisions.md#adr-127--vendor-cost-limits-are-read-time-vendor-cost-with-a-tolerance-band-enforced-after-resolve-with-a-same-group-only-fallback)) refuses in the same `billing_error` shape with `limit.vendor_cost_exceeded` and the per-kind sentence; in its tolerance band the overage window carries the true utilization (1 or more) with `allowed_warning` |
| `/v1/images/generations`, `/openai/v1/images/generations` | POST | Bearer-or-loopback, `gateway:use`\|`llm:invoke` | OpenAI-compatible image generation, relayed to a natively image-shaped upstream (`sd-server`). No translate path: only an application declaring `openai_images` is a candidate (otherwise 404 `routing.no_model_route`, also the answer when a resolved agent-launched child's spec excludes the flavor), and a mapping without an `image` capability verdict of `yes` is refused with 404 `routing.model_not_capable`. Non-streaming only — a `stream: true` is refused with 400 `images.stream_unsupported`, and `response_format` must be `b64_json` or absent. Metered in images, not tokens |
| `/v1/images/edits`, `/openai/v1/images/edits` | POST | Bearer-or-loopback, `gateway:use`\|`llm:invoke` | OpenAI-compatible image **edit**, relayed as `multipart/form-data` to a natively image-shaped upstream (`sd-server`) — the gateway's first multipart request path ([API Compatibility & Inference §3.5](../cross-cutting/compatibility-and-inference.md#35-openai-images-edits), [ADR-057](../09-architecture-decisions.md#adr-057--image-edit-a-derived-image_edit-capability-a-multipart-passthrough-and-the-attached-image-as-the-edit-affordance)). Form fields: `model` and `prompt` (required), `image` and/or `image[]` (at least one non-empty source image — the public endpoint passes the source through and does not check its type, except that a source sent **with a mask** must be a readable PNG or JPEG; `sd-server`'s edit route itself reads PNG and JPEG only, and the webp/gif refusal described under the chat run rows below is the portal executor's alone), `mask`, `n`, `size`, `response_format` (`b64_json` or absent), `output_format` (`png`/`jpeg`), `output_compression`; every field but `model`, `prompt`, `response_format`, `stream` and the image/mask parts reaches the upstream unexamined, and `strength` is not a form field but rides the `<sd_cpp_extra_args>` block at the end of `prompt`. An OpenAI-style `mask` (an RGBA PNG whose **transparent** pixels mark the region to edit) is converted to the luminance mask `sd-server` reads, and must be a PNG of exactly the first source's size, at most 16 megapixels, with at least one transparent pixel. Admission: an application declaring `openai_images` (else 404 `routing.no_model_route`, also for an agent-launched child whose spec lacks the flavor) and a mapping whose **derived `image_edit` capability** holds — `image: yes` unless an operator set `image_edit: no` (else 404 `routing.model_not_capable`, [Routing & Model Selection §2.3](../cross-cutting/routing-and-model-selection.md#23-the-capability-gate)). **Error codes** (all `400` unless noted): `images.model_required`, `images.prompt_required`, `images.image_required` (no non-empty `image`/`image[]` part), `images.response_format_unsupported`, `images.stream_unsupported`, `images.mask_invalid` (size not the source's, past 16 MP, or no transparent pixel), `images.edit_unsupported_format` (a mask that is not a readable PNG, or — only when a mask is sent — a source that is not a readable PNG/JPEG), `request.invalid` (not multipart, no boundary, a malformed or truncated form, or a repeated `model`/`prompt`/`response_format`/`stream`/`mask` field), `images.source_unsupported` (the resolved target is an agent-launched `sglang_omni` spec and the form carries a `url`/`url[]` part, an `image`/`image[]` part without a filename, or a part without exactly one parseable `form-data` Content-Disposition: sglang-omni resolves a source that is no uploaded file as a model-host path or a URL; answered after routing, the message names the field and never the value, logged at Warn and recorded as a usage row; every form such a target is sent is rebuilt with gateway-written part headers, the name, the filename and the Content-Type); `404` `images.edit_unavailable` (the resolved model is agent-launched and its agent has not declared the `multipart_proxy` feature — an agent older than 0.9.0, or one that has not reported since the gateway restarted or the agent was upgraded; nothing is relayed, and it is not retried against a sibling application); `413` `request.body_too_large` (a body over `OP_AI_GATEWAY_MAX_IMAGE_EDIT_BODY_BYTES`, default 32 MiB, or one over the agent router's own 32 MiB once the gateway has prepared it — a mask conversion or model-name rewrite can grow it). Non-streaming only; metered in **output** images (`billing_unit: image`, the source and mask are not metered), usage `provider_path` `/v1/images/edits`. A portal image turn whose last user message carries an image reaches this endpoint over loopback (below, the chat run rows) |
| `/v1/audio/speech`, `/openai/v1/audio/speech` | POST | Bearer-or-loopback, `gateway:use`\|`llm:invoke` | OpenAI-compatible text-to-speech, relayed to a natively OpenAI-shaped speech upstream (audio.cpp's `audiocpp_server`) — the gateway's first **binary inference** response ([API Compatibility & Inference §3.6](../cross-cutting/compatibility-and-inference.md#36-openai-audio-speech), [ADR-061](../09-architecture-decisions.md#adr-061--speech-is-the-second-endpoint-on-the-capability-gate-a-distinct-speech-capability-a-coarse-openai_audio-flavor-the-audio_cpp-kind-and-a-binary-relay-that-serves-wav-only)). JSON body: `model` and `input` (both required, non-empty), `voice`, `language` (the transcript language, a top-level audio.cpp field applied per model and silently dropped where a model takes none, so the gateway neither reads nor gates on it; [API Compatibility & Inference §3.6](../cross-cutting/compatibility-and-inference.md#36-openai-audio-speech) item 11), and any other field the upstream honours, which reaches it unexamined. **Response:** for a one-shot request `200` with `Content-Type: audio/wav` and the upstream's `Content-Length`, the body streamed without being buffered, or, when the request named `response_format: "pcm"`, `200` with `Content-Type: application/octet-stream` and a `Content-Length` of the data chunk alone — the upstream WAV with its RIFF/WAVE header stripped, **headerless signed 16-bit little-endian mono PCM at the model's native sample rate**, which the client learns out of band; for a **streamed** request (below) `200` with `Content-Type: text/event-stream` (the default) or `application/octet-stream` (`stream_format: "audio"`), chunked, with no `Content-Length`. No translate path: only an application declaring `openai_audio` is a candidate (otherwise 404 `routing.no_model_route`, also the answer when a resolved agent-launched child's spec excludes the flavor), and a mapping without a `speech` capability verdict of `yes` is refused with 404 `routing.model_not_capable`. **Accepted `response_format`: for a request that does not stream, `wav`, `pcm` or absent**; every other value (`mp3`, `opus`, `flac`, `aac`, `json`, `b64_json`) is refused with 400 `speech.response_format_unsupported`. `pcm` is served by a **WAV-header strip, not a transcode** ([ADR-069](../09-architecture-decisions.md#adr-069--non-stream-speech-pcm-is-a-wav-header-strip-not-a-transcode-the-gateway-relays-the-data-chunk-of-a-16-bit-mono-wav-as-headerless-pcm-refuses-any-other-clip-after-synthesis-and-leaves-mp3opusflacaac-to-264), issue #253 part 1): the gateway asks audio.cpp for its WAV, checks it is 16-bit mono PCM, and relays only the `data` chunk, so no codec or resample is involved; `mp3`, `opus`, `flac` and `aac` stay refused because audio.cpp has no encoder (it answers a plain WAV for every one of them) and producing them is server-side transcoding, issue #264. A clip that cannot be served as raw PCM (a model whose native audio is not 16-bit mono, an unsound WAV, or an upstream that declared no `Content-Length`) is refused after synthesis with **502 `speech.pcm_unavailable`**. A `stream: true` request answered buffered (below) is still a one-shot `audio/wav`, even with `response_format: "pcm"`. **Streaming is served for a `mode=streaming` model** ([ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives), issues #253 and #263): `stream: true` against a mapping whose `speech_streaming` capability verdict is `yes` is relayed as audio.cpp's own stream, passed through unbuffered — by default (or `stream_format: "sse"`) the OpenAI-style SSE `speech.audio.delta` (the base64 PCM in `audio`: signed 16-bit little-endian mono, **headerless, and the stream states neither a sample rate nor a duration**) → `speech.audio.done` (only `timing.ttft_ms`) → `[DONE]`, and with `stream_format: "audio"` the raw headerless PCM as `application/octet-stream`. A streamed request must ask `response_format` `pcm` or leave it out: `wav` beside a stream is refused with 400 `speech.stream_unsupported` (audio.cpp serves streaming only as `pcm`), and any other value with 400 `speech.response_format_unsupported`. To an `sglang_omni` target, which refuses a stream in its default `wav` and defaults `stream_format` to raw `audio`, the gateway states `"response_format":"pcm"` upstream when the body has no key named exactly `response_format` holding `pcm`, and `"stream_format":"sse"` (the documented default shape) when it has no key named exactly `stream_format` holding `sse` or `audio`, in one rewrite that leaves a body stating both exactly byte for byte; and it ends its event stream, which sglang-omni closes after `speech.audio.done` with no `[DONE]`, with a gateway-written `data: [DONE]` (only after a clean close with no error frame, the agent router's untyped `{"error":{...}}` included, and nothing lost), so the client sees audio.cpp's ending ([ADR-103](../09-architecture-decisions.md#adr-103--sglang-and-sglang-omni-runtime-spec-types-duration-fallbacks-for-non-audiocpp-audio-and-inline-only-media-for-sglang-omni)). Against an offline, unprobed or not-yet-reported model the same `stream: true` is answered **buffered** — one complete `audio/wav` clip, never an error, whatever `response_format` the request named — and on a stale-`yes` mode-mismatch `500` the gateway retries the request buffered once. A **non-boolean** `stream`, a `stream_format` other than `sse` or `audio`, and a `stream_format` on a request that does not stream are refused with 400 `speech.stream_unsupported`. **Voice references to an sglang-omni target:** when the resolved target is an agent-launched `sglang_omni` runtime spec, a `ref_audio` (and each `references[]` element's `audio_path`, `ref_audio` and `audio`, matched case-insensitively, a malformed `references` included) that is not an inline `data:` URL, and a body that is not one JSON object, is refused with 400 `speech.reference_audio_unsupported` after routing and before the relay, because sglang-omni reads a bare path from the model host's working directory and fetches a URL, and authenticates nothing; the message names the field and never the value, the refusal is logged at Warn and recorded as a usage row without an upstream call, and every other target is relayed unchanged. **Error codes** (`400` unless noted): `speech.model_required`, `speech.input_required`, `speech.response_format_unsupported`, `speech.stream_unsupported`, `speech.reference_audio_unsupported` (sglang-omni targets only), and the post-synthesis `speech.pcm_unavailable` (`502`). A non-2xx upstream answer is normalised to the OpenAI error shape at the upstream's own status: an OpenAI error object passes through unchanged, a plain-string error is wrapped with `type: upstream_error` and `code: speech.upstream_error`, and any other body is relayed as it came. Metered in seconds of audio, not tokens (`billing_unit: audio_second`, read from the upstream's `X-AudioCPP-Audio-Duration-Ms`, a one-shot `pcm` answer included; where that header is absent or empty, as from an sglang-omni target, the audio bytes relayed ÷ the WAV `fmt ` byte rate; and `audio_second` with quantity 0 for a `speech.pcm_unavailable` row); a **streamed** call carries no such header, so on a clean completion (`speech.audio.done` then `[DONE]`, or a raw body the upstream closed cleanly; sglang-omni's raw stream, `audio/pcm` when the client asks `stream_format` `audio`, counts as raw) it is billed from the PCM bytes the relay counted — `audio_second` = bytes ÷ the mapping's cached output byte rate (learned by the speech benchmark), else, for an `sglang_omni` target, ÷ the rate its `X-Sample-Rate` × `X-Channels` × `X-Bit-Depth`/8 headers state, else `billing_unit: audio_bytes` with the byte count — and every other streamed outcome is `audio_second` with quantity 0, usage `provider_path` `/v1/audio/speech`. **`voice` is a fail-open routing preference** ([Routing & Model Selection §2.5](../cross-cutting/routing-and-model-selection.md#25-the-voice-filter-speech-only-fail-open), [ADR-067](../09-architecture-decisions.md#adr-067--a-persistent-per-mapping-cache-first-used-for-tts-voices-fetched-while-the-model-is-loaded-change-detected-and-read-by-a-picker-and-a-fail-open-routing-filter)): the body is still relayed unchanged, but when at least one candidate's cached voice list (the next row) offers the requested `voice`, routing is restricted to the candidates that do, and otherwise it is unfiltered, so a free-text or unknown voice reaches the upstream as before (audio.cpp answers an unknown voice with HTTP 500). When the voice **narrowed** the candidates and none of those is usable the answer is **`503` `routing.voice_unavailable`** (instead of `routing.no_healthy_host`, and only then). Voice names are listed by `GET /v1/audio/voices` (the next row); the portal chat's speech composer, which calls this endpoint over loopback, offers them in a combobox that still takes free text ([ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs) (f) amendment) |
| `/v1/audio/voices`, `/openai/v1/audio/voices` | GET | Bearer-or-loopback, `gateway:use`\|`llm:invoke` | The voice names the gateway has **cached** for a speech model, so a client can learn what `voice` a `/v1/audio/speech` request may name ([API Compatibility & Inference §3.6](../cross-cutting/compatibility-and-inference.md#36-openai-audio-speech) item 8, [ADR-067](../09-architecture-decisions.md#adr-067--a-persistent-per-mapping-cache-first-used-for-tts-voices-fetched-while-the-model-is-loaded-change-detected-and-read-by-a-picker-and-a-fail-open-routing-filter)). Bearer token **or** the internal loopback pair, **never the session cookie** (a browser uses `/api/portal/model-voices`). The gateway model name is the `model` query parameter; it selects which cached rows to read, and audio.cpp's own `?model=` is moot (it ignores it and lists the model it has loaded). A **read of the persistent cache only**: no model is loaded and no upstream is contacted, so the list is available while the model is unloaded. **Response:** `200 {"model": "<name as asked>", "voices": ["..."]}`, the deduplicated, sorted union across the model name's reachable mappings (a group name is expanded to its members), restricted to mappings that are **offerable** now (`(speech, yes)` and either not `(speech_clone, yes)` or a non-empty cached list, read at request time), so **a voice-clone model with configured presets now lists its preset names** (it answered `[]` before [ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred), issue #301). Visibility is routing-consistent: the token's model override and a service token's allowlist, then exactly the mappings a speech dispatch for this token could reach (resource-group provisioning, the locked/group-only rule). **No-leak:** every "nothing to show" case (an unknown name, a model the token cannot route to or may not use, a non-speech model, a clone model without presets, or one with nothing cached yet) is the same `200` with `"voices": []`. **Errors:** `400` `model.name_required` (a missing or blank `model`), `500` `model.voices_failed` (a store failure, never read as empty). Non-`GET` is `405`. Voices are deliberately not part of `/v1/models` |
| `/v1/audio/transcriptions`, `/openai/v1/audio/transcriptions` | POST | Bearer-or-loopback, `gateway:use`\|`llm:invoke` | OpenAI-compatible speech-to-text, relayed as `multipart/form-data` to a natively OpenAI-shaped upstream (audio.cpp's `audiocpp_server`) — **multipart in, JSON out** ([API Compatibility & Inference §3.7](../cross-cutting/compatibility-and-inference.md#37-openai-audio-transcriptions), [ADR-062](../09-architecture-decisions.md#adr-062--transcription-is-multipart-in-and-json-out-on-the-shared-openai_audio-flavor-a-distinct-transcription-capability-billing-read-from-the-response-body-and-every-divergence-from-speech-keyed-on-the-endpoint)). Form fields: `model` (required, non-empty) and **exactly one non-empty part named `file`** (the audio; only `file` counts, there is no `file[]`, and an empty `file` part beside the real one is dropped before the relay); `language`, `prompt`, `response_format` (`json` or absent), `temperature` and so on; every field but `model`, `file`, `response_format`, `stream` and `stream_format` reaches the upstream unexamined (`language` and `prompt` are read but not checked), and a valid `response_format` is relayed with the rest. A JSON body is not served. **Response:** `200` `application/json`, audio.cpp's `{"text": ..., "timing": {"wall_ms", "audio_duration_ms", "rtf"}}` document written through **verbatim**, the `timing` extension included (the gateway proxies and does not translate); it is buffered whole up to the body cap first, to read the trailing `timing`, so a 2xx response over the cap or one that breaks off mid-read is `502` `transcription.upstream_error` with nothing written. No translate path: only an application declaring `openai_audio` is a candidate (otherwise 404 `routing.no_model_route`, also the answer when a resolved agent-launched child's spec excludes the flavor), and a mapping without a `transcription` capability verdict of `yes` is refused with 404 `routing.model_not_capable`. **Accepted `response_format`: `json` or absent only**; `verbose_json`, `text`, `srt`, `vtt` and every other value is refused with 400 `transcription.response_format_unsupported`. **Streaming is served for a `mode=streaming` model** ([ADR-065](../09-architecture-decisions.md#adr-065--streaming-transcription-the-gateway-relays-the-sse-for-a-streaming-model-gated-by-a-transcription_streaming-verdict-with-a-retry-buffered-on-500-safety-net-bills-the-streamed-call-from-the-wav-header-and-the-portal-chat-run-streams-the-transcript), issue #262): `stream: true` against a mapping whose `transcription_streaming` capability verdict is `yes` is relayed as audio.cpp's own OpenAI-style SSE — `transcript.text.delta` (incremental) → `transcript.text.done` (full `text` + `timing.ttft_ms`) → `[DONE]` — passed through unbuffered, with `Content-Type: text/event-stream`, and billed `audio_second` from the **uploaded WAV header** on a clean completion, or, when that measures nothing, from the `usage` `{"type":"duration","seconds":N}` the last `transcript.text.done` states (sglang-omni's) (loud-zero otherwise). Against an offline, unprobed or not-yet-reported model the same `stream: true` is served **buffered** (the complete JSON, never an error), and on a stale-`yes` mode-mismatch `500` the gateway retries the request buffered once. A **non-boolean** `stream` or **any** `stream_format` is still refused with 400 `transcription.stream_unsupported`. **Error codes** (all `400` unless noted): `transcription.model_required`, `transcription.file_required` (no non-empty `file` part), `transcription.response_format_unsupported`, `transcription.stream_unsupported`, `transcription.invalid` (not multipart or no boundary, a malformed or truncated form, a field over 1 MiB, a repeated single-use field, or more than one non-empty `file`); `404` `transcription.unavailable` (the resolved model is agent-launched and its agent has not declared `multipart_proxy` — an agent older than 0.9.0, or one that has not reported since the gateway restarted or the agent was upgraded; nothing is relayed, and it is not retried against a sibling application); `413` `request.body_too_large` (a body over `OP_AI_GATEWAY_MAX_AUDIO_TRANSCRIPTION_BODY_BYTES`, default 32 MiB, or one over the agent router's own 32 MiB once the gateway has prepared it); `502` `transcription.upstream_error` (a 2xx response over the buffer bound or broken off mid-read). A non-2xx upstream answer is normalised to the OpenAI error shape at the upstream's own status: an OpenAI error object passes through unchanged, a plain-string error is wrapped with `type: upstream_error` and `code: transcription.upstream_error`, and any other body is relayed as it came. Metered in seconds of audio, not tokens (`billing_unit: audio_second`; a buffered call reads the quantity from the response body's `timing.audio_duration_ms`, not a header (or, when the body has no such key, as from an sglang-omni target, from the uploaded WAV part, and when that measures nothing — a non-WAV upload, say — from sglang-omni's `usage` `{"type":"duration","seconds":N}`), while a **streamed** call has no such field and is billed from the uploaded WAV header, else its done event's `usage` duration, on a clean completion), usage `provider_path` `/v1/audio/transcriptions`. The portal chat's `transcription` run kind calls this endpoint over the internal loopback pair (a recorded or attached clip as the `file` part; a diarized thread calls the `/details` route below), [ADR-064](../09-architecture-decisions.md#adr-064--transcription-in-the-portal-chat-is-the-fourth-run-kind-the-model-is-the-affordance-the-audio-input-lives-in-chat_blobs-and-is-relayed-multipart-over-loopback-and-the-reply-is-the-ordinary-text-turn) |
| `/v1/audio/transcriptions/details`, `/openai/v1/audio/transcriptions/details` | POST | Bearer-or-loopback, `gateway:use`\|`llm:invoke` | The **diarized, one-shot** twin of `/v1/audio/transcriptions`: the same multipart upload relayed to audio.cpp's own `/v1/audio/transcriptions/details`, whose answer is the plain document plus **who spoke when** ([API Compatibility & Inference §3.7 item 12](../cross-cutting/compatibility-and-inference.md#37-openai-audio-transcriptions), [ADR-082](../09-architecture-decisions.md#adr-082--diarized-transcription-a-one-shot-v1audiotranscriptionsdetails-relay-a-result-driven-speaker-view-with-no-capability-verdict-and-a-speaker_transcript-content-part), issue #295). It is the **same handler** as the row above, so auth (a bearer token or the internal loopback pair, never the session cookie), the form fields and their refusals (a `model` and exactly one non-empty `file`, `response_format` `json` or absent, WAV only), the `transcription` capability gate (no separate diarization verdict: the model listing carries none), the agent `multipart_proxy` requirement, the upload cap (`OP_AI_GATEWAY_MAX_AUDIO_TRANSCRIPTION_BODY_BYTES`), the error codes and the error normalisation are all the plain endpoint's. **It never streams:** audio.cpp refuses a stream there, so a `stream` that reads as true is refused with 400 `transcription.stream_unsupported` before anything is routed (a `stream` that is false, absent or empty is accepted). **Response:** `200` `application/json`, audio.cpp's document written through **verbatim** (buffered whole up to the body cap, as the plain endpoint's is): `{"text": ..., "segments": [...], "speaker_turns": [{"start_sample", "end_sample", "speaker_id", "confidence", "text"}], "sample_rate": ..., "timing": {"wall_ms", "audio_duration_ms", "rtf"}}`, where `speaker_id` is a **string** and the offsets are in **samples** of `sample_rate` (the gateway parses and converts nothing). A model that cannot diarize answers a valid `200` with **no `speaker_turns`**; that is not an error and is billed as any transcription. Metered in seconds of audio (`billing_unit: audio_second`, read from `timing.audio_duration_ms` as the plain endpoint's buffered call), usage `provider_path` `/v1/audio/transcriptions/details`. There is no live or streaming diarization (audio.cpp has none). The portal chat's `transcription` run kind calls this route over the internal loopback pair when the thread's `diarize` setting is on |
| `/v1/audio/transcriptions/live`, `/openai/v1/audio/transcriptions/live` | POST | Bearer-or-loopback, `gateway:use`\|`llm:invoke` | **Live transcription: a chunked, full-duplex HTTP request** that mirrors audio.cpp's own native `/live`, so a programmatic client can treat the gateway as a drop-in; the **canonical relay** of live transcription, which the portal's WebSocket loops back to ([ADR-073](../09-architecture-decisions.md#adr-073--portal-live-transcription-loops-back-through-the-public-v1audiotranscriptionslive-one-canonical-relay-that-resolves-admits-guards-and-bills-once), [ADR-072](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input), [API Compatibility & Inference §3.8](../cross-cutting/compatibility-and-inference.md#38-live-transcription-the-bearer-v1-endpoint-and-the-portal-websocket), [exchange and codes](#live-transcription-the-bearer-endpoint-the-ticket-and-the-websocket)). **Request:** the **body is raw interleaved PCM**, streamed chunked, and the client ends the session by finishing it (the terminating chunk): no WebSocket, no ticket, no `{"type":"end"}`; the parameters are in the **query string**: `model` (required, trimmed), `sample_rate` (integer 1000 to 384000), `channels` (integer 1 to 16), `sample_format` (`s16le` or `f32le`) and `language` (optional: empty, or `[A-Za-z0-9_-]` up to 64 characters). Auth is a **bearer** (a user's or a service's token) or the loopback pair, **never** the session cookie, so there is **no CSRF** and no ticket. **Response:** `200` `text/event-stream`, headers flushed before the first body byte, the upstream's SSE relayed verbatim and flushed: `transcript.text.delta` (append), `transcript.text.partial` (replace), `transcript.text.done`, an `error` event, then `data: [DONE]`. **Refusals**, all before a byte of PCM moves: `405` (not `POST`), `401` (no or invalid bearer; a session cookie alone), `403 auth.insufficient_scope`, `400 transcription.model_required`, `400 transcription.live_params_invalid`, then the buffered transcription's shared gate and the principal's **one** admission (`403 model.not_allowed`/`server_override.forbidden`, `429 limit.rate_limited` with `Retry-After`/`limit.request_quota_exceeded`/`limit.token_quota_exceeded`, `402 limit.cost_budget_exceeded`, `404 routing.no_model_route`/`routing.model_not_capable`, `503 routing.no_healthy_host`/`routing.admission_queue_timeout`/`_full`), `409 transcription.live_not_streaming` (no stored `transcription_streaming = yes` verdict), `409 transcription.live_agent_unsupported` (an agent-launched model whose agent has not declared `fullduplex_proxy`) and `503 transcription.live_busy` (audio.cpp serves one `/live` per model: the route's slot is taken, retry when that session ends; no usage row). A dial failure is the mapped provider error, and a non-2xx upstream answer (the agent's `404`/`503`, a child error) is relayed under its own status with its bounded body. **Guards:** the 30 s deadlines are lifted, and the streamed relays' **idle watchdog** and per-chunk write deadline (`OP_AI_GATEWAY_STREAM_IDLE_TIMEOUT`) apply: a client that keeps sending PCM but stops reading the SSE is cut, its slot released and its session billed a loud zero. **Billing:** `audio_second` = PCM bytes received ÷ (`sample_rate` × `channels` × bytes per sample) on a clean end (the client's terminating chunk, then `transcript.text.done` and `[DONE]`), and `(audio_second, 0)` with an `Error` log line on any other (a truncated body, an idle reap, an upstream error); the row is attributed to the **bearer token** (its `TokenID` and, for a service token, its service and project), whereas a portal session that loops back here is attributed to the loopback user. A reverse proxy in front must **not buffer the request body** (the bundled nginx has an unbuffered location for it; a Kubernetes Ingress buffers per Ingress and does not stream it full-duplex, [Deployment View §7.3](../07-deployment-view.md#73-kubernetes)) |
| `/v1/realtime`, `/openai/v1/realtime` | GET (WebSocket upgrade) | Bearer-or-loopback, `gateway:use`\|`llm:invoke`; a client that cannot set a header may instead offer the subprotocols `realtime` and `openai-insecure-api-key.<key>` | **OpenAI Realtime-style WebSocket**, relayed byte for byte (message type kept) to an sglang-omni model started with `--enable-realtime`, through the agent's `GET /realtime/{model}` route ([ADR-104](../09-architecture-decisions.md#adr-104--v1realtime-a-websocket-relayed-through-a-new-agent-realtimemodel-route-that-holds-the-spec-admitted-for-the-session-meters-one-usage-row-and-is-served-only-by-an-agent-that-declared-realtime_proxy), [API Compatibility & Inference §3.11](../cross-cutting/compatibility-and-inference.md#311-realtime-the-websocket-relay)). **Request:** `model` in the **query** (required, trimmed). **Auth runs before the upgrade**: a Bearer header wins; otherwise the first `openai-insecure-api-key.<key>` subprotocol offered is the key, as a bearer would be. Only `realtime` is ever selected as the subprotocol, and the key is never logged or forwarded. Never the session cookie. The `Origin` check is skipped on purpose: the endpoint is bearer-only, so no ambient credential exists for a cross-site page to ride. **Refusals**, all plain HTTP before any upgrade: `405` (not `GET`), `401` (no or invalid key), `403 auth.insufficient_scope`, `426` or `400 realtime.upgrade_required` (not a WebSocket handshake the gateway can accept: no upgrade, a version other than 13, a missing or malformed key), `400 realtime.model_required`, then the principal's **one** admission per session (`403 model.not_allowed`/`server_override.forbidden`, `429 limit.rate_limited` with `Retry-After`/`limit.request_quota_exceeded`/`limit.token_quota_exceeded`, `402 limit.cost_budget_exceeded`), the resolve (`404 routing.no_model_route`/`routing.model_not_capable`, `503 routing.no_healthy_host`/`routing.admission_queue_timeout`/`_full`) and `503 realtime.shutting_down` once the gateway's shutdown has begun. The target needs the `openai_audio` flavor, a manual `realtime: yes` verdict and a `server_agent` agent that reports `realtime_proxy` (fail closed); a target that fails the last two is excluded and the resolve runs again, up to 8 tries, ending in `404 routing.no_model_route`. A failed dial is the mapped provider error (`502`/`503`), before the upgrade. **Session:** the gateway dials the agent (HTTP/1.1, no `Origin`, no client subprotocol), relays frames both ways, ends a session idle for 15 minutes (1008 `idle_timeout`) or at its maximum lifetime, however busy (`OP_AI_GATEWAY_REALTIME_MAX_SESSION`, default 60 minutes, `0` for none: 1008 `max_session_duration`), and on shutdown waits at most 6 s for open sessions (1001). Every minute it **re-checks** the principal: the credential through the leg that admitted it (a revoked, expired or re-scoped key, or a gone or disabled loopback user, ends it with 1008 `token_invalid`; a transient user-lookup error does not), and the token quota and cost budget (1008 `token_quota_exceeded` or `cost_budget_exceeded`, failing open on a store error); the rate limit and request quota are not re-checked. The session shows in Active Requests. **Billing:** one usage row per session, `http_status` 101: `audio_second` from the client's `input_audio_buffer.append` frames when it appended any audio (the upstream's usage is ignored then: sglang-omni sends `usage: null` for cancelled turns and runs an unbilled transcription pass), else tokens from the upstream's `response.done` `response.usage`, else a logged zero. An end on the lifetime or a re-check is the error `realtime.max_session_duration`, `realtime.token_invalid`, `limit.token_quota_exceeded` or `limit.cost_budget_exceeded`; otherwise a close code of 1000, 1001 or 1005 is a success, any other is the error `realtime.close_<code>`. Every row bills what the session relayed, however it ended; the session's own consumption reaches the limits only with this row, so the lifetime bounds one session's overrun. A session whose upstream dial fails records its one row with the error status of the refusal (`502` or `503`), and one whose client handshake cannot be accepted after a successful dial records `500` with the error code `realtime.accept_failed`; `http_status` 101 is a session that upgraded. A request refused before a target is chosen writes no usage row. A reverse proxy needs exact-match upgrade locations for both paths (the bundled nginx has them; `/v1/realtime/` with a trailing slash is not upgraded) |
| `/v1/systemone` | POST | Bearer-only, `gateway:use`\|`llm:invoke` | **System One decision request**, either passed through to a decision model's upstream `/v1/systemone` or, since Phase 4, **translated** to OpenAI Decisions and back (no `/openai` alias). The body is `{model, state, questions}`: `model` must be a non-blank string (`systemone.model_required`), `questions` a non-empty object (`systemone.questions_required`), and `stream` absent, `null` or `false` (`systemone.stream_unsupported`); on the passthrough route everything else reaches the upstream unexamined, with `model` rewritten to the mapping's own name. The body is read under `OP_AI_GATEWAY_MAX_DECISIONS_BODY_BYTES` (default 32 MiB, `413 request.body_too_large`). Admission takes an application that declares the `decisions` flavor (else `404 routing.no_model_route`, as for an agent-launched model whose runtime spec leaves it out) and a mapping with `decision: yes` **or** `decision_openai: yes` (the derived `any_decision`, else `404 routing.model_not_capable`, also under a session pin; under a token's server override `404 server_override.model_unavailable`; except a mapping whose effective mode for the endpoint is `emulate`, for a token with `decisions_emulation` (no verdict needed)). The route is then settled by the effective `systemone_mode` ([endpoint modes](#decision-endpoint-modes-decisions_mode--systemone_mode)): `auto` (the default for new rows) passes through to the upstream's `/v1/systemone` when the mapping has `decision: yes` and translates to its `/v1/decisions` when it only has `decision_openai: yes`; `passthrough` and `translate` are forced and need their own verdict (an ordinary application's mapping without it is no candidate; a name left without a candidate, or an agent-launched model whose spec mode lacks it, is `404 routing.model_not_capable`, without re-selecting another candidate); `disabled` is `404 systemone.endpoint_disabled`. **Passthrough**: the upstream's status and body come back verbatim, a non-2xx one included. **Translate**: refuses what OpenAI Decisions cannot express (`400 systemone.question_type_unsupported` / `400 systemone.field_unsupported`), answers a refused question `422 systemone.refused`, and turns a failure or a non-2xx upstream answer into `systemone.upstream_error`. Metered in tokens from `usage.input_tokens` / `usage.output_tokens` (a translate call also records cached and cache-write tokens). A decision model of an OpenAI **api-key vendor account** (`gpt-6-luna`) is served here by translation to `https://api.openai.com/v1/decisions`; no other capability list is routed to a vendor account. For a token with `decisions_emulation`, an OpenAI **subscription** account with `decision_emulation` answers `gpt-6-luna` here by [emulation](#decision-emulation) on its chat model (matrix B around the emulated call; every answer carries `X-OP-Decision-Emulated: chat`); so does a self-hosted mapping whose effective `systemone_mode` is `emulate`, for such a token only and without a verdict. Since Phase 2, a resolved `server_agent` spec with `systemone_mode: disabled` is `404 systemone.endpoint_disabled` (an ordinary application with the mode disabled is no candidate: `404 routing.no_model_route`), and a token with `decisions_confidence_normalize` gets a buffered relay with the `confidence` of its choice and score answers recomputed. See [Compatibility & Inference §3.9](../cross-cutting/compatibility-and-inference.md#39-system-one-decisions), [ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373) and [ADR-097](../09-architecture-decisions.md#adr-097--system-one-decisions-a-third-non-text-flavor-a-probe-written-decision-capability-and-a-value-for-value-relay-phase-1-of-373) |
| `/v1/decisions`, `/openai/v1/decisions` | POST | Bearer-only, `gateway:use`\|`llm:invoke` | **OpenAI Decisions request**, `{model, input, questions}` answered `{answers, model, usage}` (OpenAI's Decisions API; no streaming). Never a session cookie or the internal loopback. `model` must be a non-blank string (`decisions.model_required`), `questions` a **non-empty array** (`decisions.questions_required`; System One's object form is refused) and `stream` absent, `null` or `false` (`decisions.stream_unsupported`); everything else is the translator's or the upstream's business. The body is read under the same `OP_AI_GATEWAY_MAX_DECISIONS_BODY_BYTES` as `/v1/systemone` (default 32 MiB, `413 request.body_too_large`). Admission takes an application that declares the `decisions` flavor (else `404 routing.no_model_route`) and a mapping with `decision: yes` **or** `decision_openai: yes` (the derived `any_decision`, else `404 routing.model_not_capable`; except a mapping whose effective mode for the endpoint is `emulate`, for a token with `decisions_emulation` (no verdict needed)). The route is then settled by the effective `decisions_mode` ([endpoint modes](#decision-endpoint-modes-decisions_mode--systemone_mode)): `auto` (the default) passes through to the upstream's `/v1/decisions` when the mapping has `decision_openai: yes` and translates to its `/v1/systemone` when it only has `decision: yes`; `translate` and `passthrough` are forced and need their own verdict (an ordinary application's mapping without it is no candidate; a name left without a candidate, or an agent-launched model whose spec mode lacks it, is `404 routing.model_not_capable`, **without re-selecting another candidate**); `disabled` is `404 decisions.endpoint_disabled`. **Passthrough** relays the body with `model` rewritten and the upstream's status and body verbatim; **translate** refuses what System One cannot express (`400 decisions.input_unsupported` / `400 decisions.question_invalid`), restores each question's `name`, order and typed choice values on the answer, and turns a non-2xx System One answer into `decisions.upstream_error` under the upstream's status (a failure to read or translate an answer is `502 decisions.upstream_error`). A decision model of an OpenAI **api-key vendor account** (`gpt-6-luna`, [ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373)) is **passed through** to `https://api.openai.com/v1/decisions` with the account's key; for a token with `decisions_emulation`, an OpenAI **subscription** account with `decision_emulation` answers `gpt-6-luna` by [emulation](#decision-emulation) on its chat model (one structured-output Responses call, `provider_path` `/responses`; every answer carries `X-OP-Decision-Emulated: chat`), and so does a self-hosted mapping whose effective `decisions_mode` is `emulate`, for such a token only and without a verdict (one chat completion, `provider_path` `/v1/chat/completions` or Ollama's `/api/chat`). Metered in tokens; a translate call records the System One tokens, a passthrough call also `input_tokens_details.cached_tokens` and `cache_write_tokens`; the usage row's `provider_path` is `/v1/systemone` for a translate and `/v1/decisions` for a passthrough. A token with `decisions_confidence_normalize` has the `confidence` of its choice and score answers recomputed as `max(p) / Σp` (both decision endpoints, every mode); routed to a vendor account only for that decision model (a decision request carries `[any_decision]`, the one capability list the vendor path admits). See [Compatibility & Inference §3.10](../cross-cutting/compatibility-and-inference.md#310-openai-decisions) and [ADR-098](../09-architecture-decisions.md#adr-098--openai-decisions-a-request-flavor-decision-modes-a-probe-written-decision_openai-capability-and-a-system-one-translator-phase-2-of-373) |
| `/v1/systemone/models` | GET | Bearer-only, `gateway:use`\|`llm:invoke` | The models a System One client can name: `{"object":"list","data":[{"id","object":"model","api":"systemone"}]}`, `data` never `null`. A model qualifies when it carries the `decisions` flavor and its `decision` flag is true: every mapping has a System One **route** that is not `disabled` (`routing.EffectiveSystemOneRoute` over its `decision` and `decision_openai` verdicts and its effective `systemone_mode`), and an OpenAI api-key vendor account's decision model (`gpt-6-luna`) qualifies too (the listing's `decisions` flavor alone means only that at least one decision endpoint is served). Visibility mirrors `GET /v1/models`: unfiltered by a service token's own allowlist (the allowlist restricts invocation, not discovery), filtered by resource-group provisioning |
| `/v1/messages/count_tokens`, `/anthropic/v1/messages/count_tokens` | POST | Bearer-only, `gateway:use`\|`llm:invoke` | Anthropic token counting (utility call, no upstream inference, no billing) |
| `/v1/models`, `/openai/v1/models` | GET | Bearer-only, `gateway:use`\|`llm:invoke` | OpenAI-shaped model listing of the models offered under the `openai` flavor: a mapping whose application declares `openai` and whose effective flavors (for an agent-launched model with a runtime spec, the spec's) are neither images-only nor audio-only ([ADR-045](../09-architecture-decisions.md#adr-045--a-model-listing-advertises-what-dispatch-serves-one-flavor-rule-read-from-the-spec), [ADR-061](../09-architecture-decisions.md#adr-061--speech-is-the-second-endpoint-on-the-capability-gate-a-distinct-speech-capability-a-coarse-openai_audio-flavor-the-audio_cpp-kind-and-a-binary-relay-that-serves-wav-only)) — so an images-only or audio-only model is not listed, whether its application or its spec makes it so; discovery is unfiltered by a service token's own allowlist, but IS filtered by resource-group provisioning visibility. Each entry is `{id, object: "model", owned_by: "op-ai-gateway", capabilities, context_length?}`; `context_length` is the model's usable context window in tokens (the minimum known across its offering mappings) and is **omitted**, not `0`, when no mapping reports one; `capabilities` is `{vision, image, image_edit, trained_for_tool_use}` — the same object `/api/v1/models` carries, built by one shared helper so the two listings stay identical ([ADR-045](../09-architecture-decisions.md#adr-045--a-model-listing-advertises-what-dispatch-serves-one-flavor-rule-read-from-the-spec) (h), issue #222) — always present. A [generated Claude alias row](#generated-claude-model-aliases) — only such a row — adds `original_model_id` (the real gateway model or group id) and the honest `display_name` as top-level siblings of `capabilities`; an ordinary row has neither |
| `/anthropic/v1/models` | GET | Bearer-only, `gateway:use` | Anthropic-shaped model listing of the models offered under the `anthropic` flavor: a mapping whose application and effective flavors both declare `anthropic` and whose effective messages mode is not `disabled`. Body `{"data": [...]}`; each entry is `{id, type: "model", display_name, created_at, original_model_id?}`, where `created_at` is a fixed placeholder and `display_name` is the id, except on a [generated Claude alias row](#generated-claude-model-aliases), whose `display_name` is the honest label and which alone carries `original_model_id`. The rows are the portal `Models()` rows narrowed to the `anthropic` flavor (so they can carry the alias metadata), exactly the names `ModelsForFlavor(anthropic)` lists |
| `/api/v1/models`, `/openai/api/v1/models` | GET | Bearer-only, `gateway:use`\|`llm:invoke` | LM Studio v2-shaped model listing — the native listing LM Studio's own clients read each model's context window from (metadata only; actual chat still goes over `/v1/chat/completions`). It lists exactly the names `/v1/models` lists — the portal rows whose `flavors` contain `openai`, groups and offered aliases included. Body `{"models": [...]}`; each entry is `{type: "llm", key, display_name, max_context_length, loaded_instances, capabilities}`: `max_context_length` is **always** present (`0` when the window is unknown, unlike `/v1/models`), `loaded_instances` is `[{"config": {"context_length": N}}]` while the model is loaded and `[]` otherwise, and `capabilities` is `{vision, image, image_edit, trained_for_tool_use}` (`vision`/`image`/`image_edit` from the fail-closed folds; `trained_for_tool_use` is always `true`, see [ADR-045](../09-architecture-decisions.md#adr-045--a-model-listing-advertises-what-dispatch-serves-one-flavor-rule-read-from-the-spec) (h)). `vision` and `trained_for_tool_use` are the keys an LM Studio client / opencode read; `image` and `image_edit` are gateway extensions beyond those two keys (issue #222). A [generated Claude alias row](#generated-claude-model-aliases) alone adds `original_model_id` (its `display_name` is already on every row). There is no `/anthropic/api/v1/models`. LM Studio's earlier `/api/v0/models` was removed and answers 404 `request.not_found` |

## 2. Auth endpoints (`/api/auth/*`)

| Path | Method | Auth | Purpose |
|---|---|---|---|
| `/api/auth/login` | POST | Public + CSRF header | Password login; sets the session cookie on success |
| `/api/auth/logout` | POST | Session + CSRF | Clears the current session |
| `/api/auth/session` | GET | Public | Reports current auth state (`authenticated`, current-user DTO, default language) — used by the SPA on load; never errors on "not logged in" |
| `/api/auth/set-password` | POST | Public + CSRF header | Consumes a one-time set-password/invite token to set a password |

## 3. Portal endpoints (`/api/portal/*`)

Session-or-bearer, scope `gateway:use` unless noted. This is the bulk of the authenticated application API.

### Account, session, preferences

| Path | Methods | Purpose |
|---|---|---|
| `/api/portal/me` | GET | Current user DTO (role, elevation state, TOTP mode, etc.) |
| `/api/portal/password` | POST | Change own password (CSRF-enforced) |
| `/api/portal/language`, `/api/portal/currency` | GET/PUT, GET | Own preferred language; system-wide EUR→USD display factor |
| `/api/portal/preferences`, `/api/portal/preferences/{key}` | GET, GET/PUT | Opaque per-key UI preference storage |
| `/api/portal/chat-settings` | PUT | The caller's own chat-session settings: the two chat run booleans (session or bearer) and, **session callers only**, the token-less chat's provider policy `vendor_access` (same DTO as a token's, see [Token vendor access](#token-vendor-access)). `vendor_access` absent or `null` leaves the stored policy untouched (an older client sending only the booleans changes nothing), a value is validated like a token policy (`400 portal.token_vendor_access_invalid` / `portal.token_vendor_access_conflict`) and replaces it; a **bearer** caller sending it is refused `403 portal.token_forbidden` and nothing is stored. A save that fails is `portal.chat_settings_update_failed`. [ADR-114](../09-architecture-decisions.md#adr-114--the-token-less-chat-session-carries-a-stored-per-user-vendor-policy-and-the-models-listing-can-be-read-as-a-run-as-token) |
| `/api/portal/system-admin-mode` | POST/DELETE | Enter/leave System-Admin step-up elevation (requires role `system_admin`; may require re-entering the password per system setting) |
| `/api/portal/totp`, `/api/portal/totp/{action}` | GET/DELETE, POST | TOTP 2FA status/disable; enroll/confirm |

### Tokens, chats, usage

| Path | Methods | Purpose |
|---|---|---|
| `/api/portal/tokens`, `/api/portal/tokens/{id}[/rotate]` | GET/POST, PATCH/DELETE/POST | Own API token CRUD + rotate. A token carries its **vendor-account access policy** (`vendor_access`, a strict opt-in: absent = no vendor accounts) on the list, create and update; see [Token vendor access](#token-vendor-access). The opt-in `claude_model_aliases` flag is writable on create and update and always read back; see [Generated Claude model aliases](#generated-claude-model-aliases). The opt-in `claude_effort_compatibility` flag is likewise writable on create and update and always read back, **but only by a portal session or an admin-scope bearer**: an inference-only bearer that sets it, on its own token or another, is refused `403 portal.principal_forbidden`; the field is retired and has no effect; see [Reasoning levels](#reasoning-levels) The opt-in `decisions_confidence_normalize` flag is **not gated**: it is writable on create and update, by any `gateway:use` holder on their own tokens, and always read back; see [Decision confidence normalization](#decision-confidence-normalization). The opt-in `decisions_emulation` flag is ungated in the same way, writable on create and update and always read back; see [Decision emulation](#decision-emulation). The opt-in `claude_code_usage_display` flag is writable on create and **changes on an existing token only through rotation**: `POST /api/portal/tokens/{id}/rotate` takes an optional JSON body `{"claude_code_usage_display": bool}` (an empty body rotates and keeps the current shape, malformed JSON is `400 request.invalid_json`), and a PATCH carrying a different value is refused `400 portal.token_claude_code_usage_display_requires_rotation` (the same value is accepted as a no-op); see [Claude Code token secret shape](../cross-cutting/security-auth-rbac.md#claude-code-token-secret-shape). The opt-in `send_usage_limits` and `codex_model_switch_prompt` flags (default off, issue #420) are **ungated**, writable on create and update and always read back, with no rotation; a **service token** takes them on create and on `PATCH /api/portal/services/{id}/tokens/{tid}` (issue #421) and reads them back; see [ADR-110](../09-architecture-decisions.md#adr-110--usage-limit-signals-leave-the-gateway-only-for-tokens-that-opt-in-and-what-stops-a-retry-survives-without-it) |
| `/api/portal/chats`, `/api/portal/chats/{id}[/runs...]` | GET/POST, GET/PUT/DELETE + run sub-paths | Portal built-in chat CRUD, run start/SSE events/cancel. The **listing** also carries `max_content_bytes` (`portal.MaxChatContentBytes`, the 4 MiB pre-seal cap on the chat's **text** document). It is **informational**: it used to feed the composer's remaining-image-capacity line, which is gone now that images are stored outside the document (see the next row), and no portal code consumes it. The chat's binary payloads are not part of that document: after a run commit an image part carries `/api/portal/chat-blobs/{id}` instead of a `data:` URL, and so does a speech reply's or a transcription clip's `audio_url` part (old chats keep inline `data:` parts until their next run). A run start (`POST …/runs`) can answer `400` `images.blob_type_unsupported` (an inline image is not a standard-padded base64 `data:` URL of `image/png`, `image/jpeg`, `image/webp` or `image/gif`, or an inline `audio_url` part is not one of the allow-listed audio types — `audio/wav`, or a transcription clip's `audio/webm`, `audio/mpeg`, `audio/mp4` or `audio/ogg` — the portal composer converts every clip to WAV, so it produces only `audio/wav`; the broader types are retained on the allow-list for forward compatibility and are not produced by the portal today; the code keeps its image wording), `images.blob_too_large` (one decoded image over `MaxChatBlobBytes`), `images.blob_not_owned` (a `/chat-blobs/` URL in the request that this chat does not hold; for an **image** run also one in the last user message of the stored transcript — an edit's source or mask — and for a **transcription** run the last user message's audio clip, which the run-start resolution refuses rather than replacing with a placeholder, so an edit never silently turns into a generation and a transcription never silently runs on a clip the chat does not hold) or `portal.chat_run_history_too_large` (the stored images the run would send upstream exceed `MaxRunHistoryBytes`); none of them stores the turn. **PUT is refused with 409 `portal.chat_run_active` while a run is active for that chat**, because it replaces the whole document and would overwrite what the run has checkpointed or is about to commit. A run's `201`, the active-runs rows and the `snapshot`/`done` SSE events carry the run's `kind` (`""` text, `"image"`, `"speech"`, `"transcription"`) and a server-measured `elapsed_ms`. A `speech` run (settings `kind: "speech"` plus `settings.audio`, `{voice?, speed?, stream?, keep_last_audio?, language?, instructions?, passthrough?}`: a voice (picked from the cached list or typed as free text, the composer's combobox over `/api/portal/model-voices`), a speed, an **instructions** voice description (voice design, free text merged into the request as a top-level `instructions`; the thread always stores it, the composer shows the field only for a model whose listing says `speech_voice_design` and caps it at 500 characters, and the run forwards it upstream only when every offerable speech mapping of the run's model has the `(speech_voice_design, yes)` verdict, omitting it otherwise (fail-closed, a store error included); a passthrough `instructions` is forwarded as before), a **language** (free text, an ISO-639-1-style code such as `de`, merged into the request as a top-level `language`; the composer offers it only where `/api/portal/model-speech-language` says the model takes one, [ADR-074](../09-architecture-decisions.md#adr-074--portal-speech-language-a-per-thread-composer-control-injected-as-a-top-level-language-gated-by-a-cached-include_params-fact-with-a-fail-closed-agent-v1models-passthrough); omitted leaves the model on its default), the thread's choice to hear the audio while it is generated (`stream`, default on, only an explicit `false` is stored), the thread's **retention of its answers' audio** (`keep_last_audio`: omitted keeps every answer, the default and what every older chat reads as; `N >= 1` keeps the audio of the newest N answers and prunes older ones in the commit that adds a new answer; `0` stores no answer audio, honored for a run that streamed and overridden by keeping the one answer when the run fell back to a buffered clip; a negative value is read as omitted; an answer whose audio is gone carries an `audio_removed` content part; [ADR-071](../09-architecture-decisions.md#adr-071--audio-answer-lifecycle-a-per-chat-retention-knob-keep-all-keep-the-last-n-or-do-not-store-one-atomic-delete-that-leaves-an-audio_removed-marker-a-lazy-and-a-confirmed-retroactive-prune-a-manual-per-answer-delete-and-live-mute-and-abort-with-no-migration-and-no-agent-bump)), and an advanced JSON object merged into the request body) posts the last user message's text to `/v1/audio/speech` over loopback and commits one or more ordered `audio_url` parts holding the WAV (one for a clip at or under the per-part target (`min(8 MiB, MaxChatBlobBytes/2)` of PCM), several for a longer one, each part under the per-blob cap, all under a total audio cap; [ADR-070](../09-architecture-decisions.md#adr-070--long-speech-is-stored-as-multiple-ordered-wav-blobs-under-a-total-audio-cap-positional-order-with-no-migration-one-atomic-commit-an-honest-audio-too-large-error-that-still-bills-the-delivered-call-named-commit-failure-codes-and-a-gapless-client-side-stitch)); when the gateway can stream the model (`GET /api/portal/model-speech-streaming`, below, which the run re-evaluates server-side) it asks for a stream, and the run's SSE stream then carries one extra **`audio`** event per chunk, `{"audio": {"seq", "rate", "data"}}` (the chunk's base64 PCM, a sequence number from 0 and the sample rate to play it at), sent to live subscribers only, never part of a `snapshot` and not replayed to a late subscriber, who is served the committed audio instead ([ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives)); a user **cancel** of a speech run commits the not-stored `audio_removed` marker in place of an empty canceled turn (a deadline is still an `error`, with no marker); it ends `error` with `gateway.chat_run_speech_dispatch_failed` (the loopback request never completed), `gateway.chat_run_no_audio` (an empty 2xx), `gateway.chat_run_speech_response_unreadable` (a 2xx body that could not be read, or is not labelled WAV) or `gateway.chat_run_speech_reserved_field` (a passthrough key named `model`, `input`, `stream`, `stream_format` or `response_format`, case-insensitively: nothing is sent), or `gateway.chat_run_audio_too_large` (the synthesized audio is longer than the total a turn may store, `OP_AI_GATEWAY_MAX_CHAT_AUDIO_BYTES`: nothing is committed), or with the endpoint's own code (`speech.input_required`, `speech.response_format_unsupported`, `speech.stream_unsupported`, `speech.upstream_error`), every one labelled in German and English by the portal; a buffered speech run is bounded at 10 minutes like an image run, while a **streaming** one is bounded by that deadline only until its first chunk of audio, after which the relay's idle watchdog applies, and it commits only a stream that ended with its terminal events (a cut stream is `gateway.chat_run_speech_response_unreadable`) ([ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs)). A `transcription` run (settings `kind: "transcription"` plus `settings.transcription`, `{language?, prompt?, temperature?, passthrough?}`) relays the last user message's audio clip as the `file` part of a `multipart/form-data` POST to `/v1/audio/transcriptions` over loopback and commits the transcript as an ordinary text turn (no new part, no output blob); `response_format` is never sent (the endpoint forces JSON); it ends `error` with `gateway.chat_run_transcription_dispatch_failed` (the loopback request never completed), `gateway.chat_run_transcription_source_unreadable` (the clip could not be turned into bytes), `gateway.chat_run_transcription_response_unreadable` (a 2xx body that could not be read), `gateway.chat_run_transcription_no_transcript` (an empty or absent `text`) or `gateway.chat_run_transcription_reserved_field` (a passthrough key named `model`, `file`, `stream` or `response_format`, case-insensitively: nothing is sent), or with the endpoint's own relayed code (`transcription.file_required`, `transcription.response_format_unsupported`, `transcription.stream_unsupported`, `transcription.upstream_error`, `transcription.unavailable`); the run codes and these are labelled in German and English by the portal, while `transcription.model_required` and `transcription.invalid` are left unmapped on purpose (as the speech and image `model_required` codes are — a run always sends its pinned model); a buffered transcription run is bounded at 10 minutes like a speech run, while a **streaming** one is bounded by that deadline only until the first delta — after which the deadline is lifted and the relay's idle watchdog applies, like a text run ([ADR-064](../09-architecture-decisions.md#adr-064--transcription-in-the-portal-chat-is-the-fourth-run-kind-the-model-is-the-affordance-the-audio-input-lives-in-chat_blobs-and-is-relayed-multipart-over-loopback-and-the-reply-is-the-ordinary-text-turn), [ADR-065](../09-architecture-decisions.md#adr-065--streaming-transcription-the-gateway-relays-the-sse-for-a-streaming-model-gated-by-a-transcription_streaming-verdict-with-a-retry-buffered-on-500-safety-net-bills-the-streamed-call-from-the-wav-header-and-the-portal-chat-run-streams-the-transcript)). An `image` run whose last user message carries an image is an **edit**: the executor posts it to `/v1/images/edits` (an image part tagged `"purpose": "mask"` is the mask), and sends nothing upstream and ends the run `error` with `gateway.chat_run_image_source_unreadable` (an image or mask that cannot be turned into bytes: an external link, an unresolved reference, bad base64, a non-image type, a mask that is not a PNG, a second mask) or `gateway.chat_run_image_source_unsupported` (a readable source that is not PNG or JPEG — typically the webp result of a thread whose format is webp being refined, or an older upload; the label says to set the thread's image format to PNG or JPEG and regenerate first; the public edits endpoint is not so restricted); the edit endpoint's own refusals reach the run as their codes (`images.image_required`, `images.edit_unavailable`, `images.mask_invalid`, `images.edit_unsupported_format`, `request.body_too_large`), every one of them labelled in German and English by the portal, and a webp `output_format` is left out of an edit's form (the upstream default applies on edit turns); see [API Compatibility & Inference §12](../cross-cutting/compatibility-and-inference.md#12-in-portal-chat-playground) |
| `/api/portal/chats/{id}/messages/{messageID}/audio` | DELETE | Deletes the stored audio of **one** spoken answer ([ADR-071](../09-architecture-decisions.md#adr-071--audio-answer-lifecycle-a-per-chat-retention-knob-keep-all-keep-the-last-n-or-do-not-store-one-atomic-delete-that-leaves-an-audio_removed-marker-a-lazy-and-a-confirmed-retroactive-prune-a-manual-per-answer-delete-and-live-mute-and-abort-with-no-migration-and-no-agent-bump), issue #281): every audio part of the message (all the ordered parts of a long answer), the `chat_blobs` rows behind them and the `audio_url` parts in the sealed document go in **one atomic save**, and the message keeps its id and place and gains one `audio_removed` content part (the portal renders it as the not-stored bubble with a regenerate). **Standard portal auth** (session cookie plus the `X-OP-CSRF` header, or a bearer token; scope `gateway:use`). `200 {"ok": true}`; a message with no stored audio of its own (a text answer, an answer whose audio is already gone, a user turn) is a `200` no-op that writes nothing, so a repeat is safe. **`404 portal.chat_not_found` covers BOTH a missing chat (or another owner's, no existence leak) AND a message id the chat does not hold**; **`409 portal.chat_run_active` while a run is active for the chat**, as for `PUT /api/portal/chats/{id}`, because the call rewrites the whole document and would race the run's checkpoint or terminal commit; `405` for any other method. See [Compatibility & Inference §12](../cross-cutting/compatibility-and-inference.md#12-in-portal-chat-playground) |
| `/api/portal/chats/{id}/audio/prune` | POST | The retroactive half of the audio retention setting ([ADR-071](../09-architecture-decisions.md#adr-071--audio-answer-lifecycle-a-per-chat-retention-knob-keep-all-keep-the-last-n-or-do-not-store-one-atomic-delete-that-leaves-an-audio_removed-marker-a-lazy-and-a-confirmed-retroactive-prune-a-manual-per-answer-delete-and-live-mute-and-abort-with-no-migration-and-no-agent-bump)): prunes the chat's stored audio down to the **newest `keep_last` answers that hold any**, older answers becoming `audio_removed` markers with all their blobs deleted in one atomic save. Body `{"keep_last": N}`: `0` removes every answer's audio, and the client states **only the count** (which answers and blobs go is computed server-side from the stored document, so a stale client cannot name another answer's audio). The call does not change the thread's stored `keep_last_audio` (the portal saves that itself, after the prune succeeds). Same auth as the delete above. `200 {"ok": true}`; a chat already within the count is a `200` no-op. **`400 portal.chat_audio_keep_last_invalid`** for a missing, `null` or negative `keep_last` (a value that is not a whole number is the decoder's `400 request.invalid_json`); **`404 portal.chat_not_found`** for a missing chat or another owner's (the same answer, no leak); **`409 portal.chat_run_active`** while a run is active for the chat; `405` for any other method. See [Compatibility & Inference §12](../cross-cutting/compatibility-and-inference.md#12-in-portal-chat-playground) |
| `/api/portal/chat-blobs/{id}` | GET | The raw bytes of one chat image, of a speech reply's WAV, or of a transcription run's **input** audio clip, as referenced by an `image_url.url` or `audio_url.url` of `/api/portal/chat-blobs/{id}` in a stored transcript ([ADR-056](../09-architecture-decisions.md#adr-056--chat-binary-payloads-live-in-an-owner-scoped-sealed-chat_blobs-store-and-the-transcript-references-them-by-gateway-url), [ADR-064](../09-architecture-decisions.md#adr-064--transcription-in-the-portal-chat-is-the-fourth-run-kind-the-model-is-the-affordance-the-audio-input-lives-in-chat_blobs-and-is-relayed-multipart-over-loopback-and-the-reply-is-the-ordinary-text-turn)). **Standard portal auth** (`requireWebScopeNoTouch` → `authenticateWebSession`: the internal loopback principal, else the session cookie, else a bearer token; scope `gateway:use`), with the **passive** variant for the cookie: it validates the session without the idle-window touch, so an `<img>` load does not extend the idle window and a chat of N images does not fan out N session writes onto the connection pool. It is not an inference endpoint. **Owner-scoped on the blob, not on a transcript that mentions it**: the blob's chat must belong to the authenticated user (whatever the credential kind), else `404 portal.chat_blob_not_found`, which is also the answer for a missing, deleted, evicted or non-servable blob (no existence leak, and a code distinct from `portal.chat_not_found`; a blob removed by the audio delete or prune routes above reads the same, and the atomic rewrite leaves no stored message pointing at it); `401` without a valid credential; `403 auth.insufficient_scope` without `gateway:use`; `405` for any other method (`Allow: GET`); `500 portal.chat_blob_failed` when the store or the cipher fails (never a 404). The `Content-Type` is always one of the allow-listed image types (`image/png`, `image/jpeg`, `image/webp`, `image/gif`) or audio types (`audio/wav` for a speech reply and for a transcription clip, which the portal composer always converts to WAV, plus the broader input family `audio/webm`, `audio/mpeg`, `audio/mp4`, `audio/ogg` that the allow-list deliberately keeps), re-checked at read time whatever the row says, each content-part kind taking only its own family; and the response is locked down: `X-Content-Type-Options: nosniff`, `Content-Security-Policy: default-src 'none'`, `Content-Disposition: inline`, `Cache-Control: private, no-store`; the body is written whole with a `Content-Length` and **no `Range` request is answered**, which is why the portal's audio player fetches it once and plays an object URL. See [Security, Authentication & Authorization §13.1](../cross-cutting/security-auth-rbac.md#131-chat-binary-payloads-a-sealed-store-ownership-on-read-a-hardened-serving-url) |
| `/api/portal/usage`, `/usage/stats`, `/usage/groups`, `/usage/timeseries`, `/usage/events` | GET | Own (or, with `admin` scope + `scope=all`, fleet-wide) usage analytics in various shapes. A listed row for a vendor-account request carries the persisted `account_id` and, read-time only, `account_name` (`omitempty`; resolved only for the account's owner or a system admin, empty for everyone else and for a deleted account — [Telemetry §8.4.1](../cross-cutting/telemetry-usage-observability.md#841-the-usage-event)) and the persisted `vendor_group_id` (`omitempty`): the [vendor account group](../cross-cutting/external-vendor-accounts.md#12-vendor-account-groups) that routed the request, absent for a request that did not go through one (`account_id` stays the member that actually served it). A listed row of a llama.cpp RPC cluster request also carries, read-time only, `energy_parts` (`omitempty`, absent on every other row): one `{role, server_name?, member?, energy_wh, marginal_wh, energy_source, cost?}` per host (`marginal_wh` is the host's draw above its idle draw; the parts' values sum to the row's `energy_marginal_wh`), head first; a member server the caller may not see (the server list's rule) has no `server_name` (its identity stays hidden, only its 1-based `member` number names it) but carries its `cost`, since its price is not secret from a requester whose request it served ([Telemetry §8.4.5](../cross-cutting/telemetry-usage-observability.md#845-cost-and-currency)) |
| *usage vendor-cost fields* | | | Additive, read-time fields on the usage endpoints, never stored ([External Vendor Accounts §5.6](../cross-cutting/external-vendor-accounts.md#56-cost-price-table-and-api-equivalent)). A **usage row** may carry `api_equiv_usd`, `vendor_cost`, `vendor_cost_unit` (`EUR`/`USD`) and `vendor_cost_method` (`api_price` for an api-key account; for a subscription account `learned`, `fallback_learned`, `manual` or `none`) and, for an estimated subscription row, `vendor_cost_factor` (the factor it was priced with) and `vendor_cost_evidence_usd` (the spend a learned factor came from; only for a viewer who may operate the account or an admin, since it is the whole account's spend), all `omitempty`. **`/usage/stats`** adds `total_api_equiv_usd`, `total_vendor_cost_eur`, `total_vendor_cost_usd`, `vendor_unpriced_requests` and `total_vendor_cost_estimated`. **`/usage/groups`** buckets add `api_equiv_usd`, `vendor_cost_eur`, `vendor_cost_usd`, `vendor_unpriced_requests` and `vendor_cost_estimated`. The two booleans (always sent) are `true` when the vendor cost holds a subscription share (`learned`, `fallback_learned` or `manual`), an estimate the portal marks with `≈`; api-key cost alone is exact and leaves them `false`. `cost_eur` stays the energy cost. |
| *usage comparison-cost fields* | | | Additive, read-time fields on `GET /api/portal/usage` and `/usage/groups`, never stored ([Telemetry §8.4.6](../cross-cutting/telemetry-usage-observability.md#846-comparison-cost), [ADR-128](../09-architecture-decisions.md#adr-128--comparison-cost-is-priced-at-read-time-on-the-server-with-the-api-cache-split-simulated-per-conversation-chain)). The optional query parameter **`compare_model=<id>`** names the API model to price with; an id the effective price table does not price is `400 usage.compare_model_unknown`, answered before any query, and `/usage/stats` ignores the parameter. With it, a **usage row** and a **group** carry `compare_cost_usd` (USD, what the tokens would have cost at that model's list price, the long-context tier applied per request) and `compare_cost_estimated` (`true` when the cache split was simulated or derived, which the portal marks with `≈`), both `omitempty`. An absent `compare_cost_usd` means no value: an image or audio row, or a group made only of them; a token-metered row with zero tokens has `0`. A group's value is the sum of its rows'. A failed compare read is logged and the page answers without the fields. The row read ignores the owner-name filter, since the page's row ids already pin it. |
| `/api/portal/usage/active` | GET | Currently in-flight requests (own, or all with `admin` scope) |
| `/api/portal/usage/captures/{id}` | GET/PATCH/DELETE | One request's captured payload, keyed by its **usage-event** id. **GET** returns the decrypted detail (both header/body pairs, the translated upstream exchange when the built-in translation ran, and `secret`/`can_toggle_secret`); **PATCH** `{"secret": bool}` sets or clears that capture's *secret* flag; **DELETE** drops the stored blob and leaves the `usage_events` row untouched. `capture_enabled` is **not** consulted here — it gates whether new captures are *written* on the inference path (`capturingEnabled`), so turning it off hides nothing already stored. What governs a read is the row itself: GET and DELETE are owner-**or**-`admin`, except that a `secret` row is strictly owner-only (an admin gets the same 404 as a stranger), while PATCH is owner-only always — which is exactly what `can_toggle_secret` reports. A missing row, an unauthorized principal and a gateway with no capture store wired are one indistinguishable answer, `404 capture.not_found`; a decrypt/parse failure is `500 capture.detail_failed`, never a 404, so a client must not read "gone" into it |
| `/api/portal/benchmarks/active` | GET | Currently running benchmark jobs, filtered by the AI-side server gate (`authorizeServer`): a storage-only manager of a dual-role server does not see its runs |
| `/api/portal/dashboard` | GET | Aggregated dashboard payload. Its live-routes table lists the self-hosted routes the caller may use **plus the caller's own vendor-account models**, one row each: the prefixed model name, the vendor as `provider`, the account's name as `host`, and `id` = account id + `:` + model ([External Vendor Accounts §6.7](../cross-cutting/external-vendor-accounts.md#67-where-an-accounts-models-show-up)). The portal's flag-gated "Anbieter — Nutzung & Limits" section is **not** part of this payload: it is built from the `usage` that each row of `GET /api/portal/vendor-accounts` carries ([External Vendor Accounts §5.4](../cross-cutting/external-vendor-accounts.md#54-reading-it-and-what-is-deferred)). |

#### Live per-request progress (`/api/portal/usage/active`)

Each in-flight row carries four additional fields, live counters resolved at
read time from the request's own in-memory progress
(`activeRequestDTO`/`liveProgressDTO`, `active_requests.go`/`request_progress.go`
— see [Telemetry, Usage Analytics & Observability
§8.4.3](../cross-cutting/telemetry-usage-observability.md#843-running-connections-active-requests)
for the provenance rule and why some paths never populate them):

| Field | Shape | "Not measured" value | Meaning |
|---|---|---|---|
| `output_tokens` | int | `0` | The upstream's own cumulative generated-token count; never a gateway guess. |
| `tokens_per_second` | float | `0` | The live throughput; present only alongside a non-empty `tokens_per_second_source`. |
| `tokens_per_second_source` | string | `""` | How the rate was obtained: `upstream` (the inference server reported it), `gateway` (computed here from the upstream's exact token count), or `""` (not measured). Always present, never omitted. |
| `ttft_ms` | int | `0` | Milliseconds from request start to the first content delta. |

Every in-flight row also carries `billing_unit` (string, always present, never
omitted): the unit the request will be metered in, as the usage event's own field
([Telemetry §8.4.1](../cross-cutting/telemetry-usage-observability.md#841-the-usage-event)).
It is `""` for a token-metered request (chat, Responses, Messages), `image` for
`/v1/images/*` and `audio_second` for `/v1/audio/speech`, `/v1/audio/transcriptions` and `/v1/audio/transcriptions/details` (the unit the request is *registered* in; a streamed speech call that completes with no cached output byte rate is *recorded* as `audio_bytes`, which the in-flight row cannot know yet), and it is set for every
API flavor, on both the translate and the passthrough registration sites. The
portal reads it to render the output-tokens cell of a non-token row as an em dash
with a "not token-metered" tooltip instead of a count, the per-row rule the
completed-request table already applies.

All four counters are **reachable** for a **streaming native-passthrough** request as
well as a translated one, read out of the relayed response's own frames. A
**buffered** passthrough request carries no progress at all and reports the
"not measured" column above. What each API flavor can supply *mid-stream*
differs, and `openai_responses` differs again on its terminal frame — see the
per-flavor table in
[§8.4.3](../cross-cutting/telemetry-usage-observability.md#843-running-connections-active-requests).

#### Token model settings

User tokens and service tokens carry the same per-token model-settings **fields**,
but not the same write surface:

| Surface | Where the fields are writable | Where they are readable |
|---|---|---|
| User token | `POST /api/portal/tokens` (create) and `PATCH /api/portal/tokens/{id}` (update) | `GET /api/portal/tokens` |
| Service token | `POST /api/portal/services/{id}/tokens` (create) and `PATCH /api/portal/services/{id}/tokens/{tid}` (update, issue #421); `{tid}` also accepts `DELETE`, and `{tid}/rotate` accepts `POST`, which replaces the secret and nothing else | `GET /api/portal/services/{id}/tokens` |

The service-token update follows the user-token update's semantics: every field
is optional, an absent field keeps the stored value and a present one replaces
it, and the answer is `200` with the updated token DTO (same id, same secret, no
secret in the body). It is open to the same callers as the create (an admin or
any delegate of the service, a stranger gets the no-leak `404
service.not_found`); a `{tid}` that is unknown, not a service token, or a token
of **another** service is `404 service.token_not_found`. Its body carries exactly
the create body's settings (`name`, `model_override`, `model_override_map`,
`log_communication`, `secret`, the three `unknown_model_*` fields,
`vendor_access`, `claude_model_aliases`, `claude_effort_compatibility`,
`decisions_confidence_normalize`, `decisions_emulation`, `send_usage_limits`,
`codex_model_switch_prompt`); `scopes` (always `[llm:invoke]`), `status` (a
service token's liveness follows its service), `expires_at` and
`last_used_model` are not update fields, and like every unknown key they are
ignored. Every value goes through the create path's validator and every refusal
is the create path's status and code (a blank `name` is `400
service.validation_failed`); the request is checked as a whole before anything
is written. Malformed JSON is `400 request.invalid_json`; any other method on
`{tid}` is `405` with `Allow: PATCH, DELETE`.

A model-valued setting sent back **unchanged** is not validated again: the
catch-all `model_override`, the `model_override_map` (compared by its stored
encoding) and the three `unknown_model_*` fields as one unit (compared after the
fallback is trimmed). Several principals edit a service token and the service's
allowlist can change after a value was stored, so a value the current editor
could not set today would otherwise turn every edit of the token, including a
write-back of the whole portal dialog for one unrelated switch, into a `400`.
Any **changed** value is validated as on create, and routing re-checks every
stored value on each request, so the token can never reach more because of this.
`vendor_access` is not covered by this rule: a present value is validated whole
against the service's current reach, so a stored entry the service can no longer
reach blocks a change to the list until it is removed (the portal dialog sends
`vendor_access` only when the selection changed, and does not show an entry it
cannot offer).

Every model-valued field is validated on write and an unroutable name is
rejected with `400 portal.token_model_override_invalid`. The set it is validated
against is the **writing principal's** callable models — the owner for a user
token, and for a service token the principal issuing it (a service delegate or
an authorized admin-group manager), never the service's own allowed-model list. That is a usability guard, not the security boundary: the
service allowlist still refuses the request at inference time if the two
disagree (see
[Security, Authentication & Authorization](../cross-cutting/security-auth-rbac.md)).

| Field | Shape | Meaning |
|---|---|---|
| `model_override` | string | catch-all: rewrites any requested model that has no rule of its own (`""` = off) |
| `model_override_map` | object, `requested -> {"to","offer","hide_target"}` | per-requested-name rules. `to` is the gateway model or group to route to; `offer` advertises the requested name in this token's model listing, inheriting the target's flavors; `hide_target` drops the target's own name from that listing. Both switches are listing-only |
| `unknown_model_redirect` | bool | opt into the unknown-model redirect |
| `unknown_model_redirect_blocked` | bool | widen "unknown" from "no such model" to "also models this token may not use"; ignored (stored `false`) while the redirect is off |
| `unknown_model_fallback` | string | model or group used when the marker below is empty or no longer routable; cleared while the redirect is off |
| `claude_model_aliases` | bool | opt into the [generated Claude model aliases](#generated-claude-model-aliases): the token's eligible local models and groups are additionally offered, and resolved, under `anthropic-local-<hash>` ids. Off by default; **always emitted** on a token read (never `omitempty`), so a client that reads a token and writes it back keeps it. Create: absent = off. Update (user and service token): absent keeps the stored value, a present value replaces it |
| `claude_effort_compatibility` | bool | **retired, deprecated, no effect**: per-model [reasoning levels](#reasoning-levels) replaced this opt-in and nothing reads the value. Still accepted, stored and **always emitted** on a token read (never `omitempty`), so a client that reads a token and writes it back keeps it. Create: absent = off. Update (user and service token): absent keeps the stored value, a present value, `true` **or** `false`, replaces it. Still **management-only to set**, unlike every other field in this table: a request that creates a token with it `true`, or that carries it at all on an update, is `403 portal.principal_forbidden` unless the caller is a portal session (cookie and CSRF) or a bearer holding the `admin` scope, and nothing is written; a service-token create with it `true`, or a service-token update carrying it at all, follows the same rule ([Security, Authentication & Authorization §4](../cross-cutting/security-auth-rbac.md#claude-code-effort-compatibility-is-a-management-only-setting)) |
| `decisions_confidence_normalize` | bool | opt into [decision confidence normalization](#decision-confidence-normalization): the `confidence` of every choice and score answer on `/v1/decisions` and `/v1/systemone` is recomputed from the answer's own `probabilities`. Off by default; **always emitted** on a token read (never `omitempty`), so a client that reads a token and writes it back keeps it. Create: absent = off. Update (user and service token): absent keeps the stored value, a present value, `true` **or** `false`, replaces it. **Not management-gated**, unlike `claude_effort_compatibility` |
| `decisions_emulation` | bool | opt into [decision emulation](#decision-emulation): the token's `/v1/decisions` and `/v1/systemone` requests may be answered by emulation on an OpenAI subscription account's chat model whose owner opted in too, or on a self-hosted chat model whose stored decision mode is `emulate` ([endpoint modes](#decision-endpoint-modes-decisions_mode--systemone_mode)). Off by default; **always emitted** on a token read. Create: absent = off. Update (user and service token): absent keeps the stored value, a present value, `true` **or** `false`, replaces it. **Not management-gated** |
| `claude_code_usage_display` | bool | the token's secret has the [Claude Code shape](../cross-cutting/security-auth-rbac.md#claude-code-token-secret-shape) (a JWT-looking prefix around the `opaigw_` secret), so Claude Code can read usage limits, which it shows only together with `send_usage_limits`. Off by default; **always emitted**. Accepted on create; on update only with the stored value (a different value is `400 portal.token_claude_code_usage_display_requires_rotation`); changed by the rotate body. The secret is returned once, on create and rotate, like any token secret |
| `send_usage_limits` | bool | the token's responses may carry usage-limit headers: a vendor subscription's `anthropic-ratelimit-unified-*` / `x-codex-*` windows (relayed or cached) and the gateway's own quota standing. Off by default; **always emitted** on a token read. Create: absent = off. Update (user and service token): absent keeps the stored value, a present value replaces it. **Not gated, no rotation.** Without it nothing of that reaches the client; `Retry-After`, `X-Should-Retry`, status codes, block bodies and the Codex block's `x-codex-promo-message` stay. Claude Code additionally needs `claude_code_usage_display`. Migration 112 set it for tokens that had `claude_code_usage_display` ([ADR-110](../09-architecture-decisions.md#adr-110--usage-limit-signals-leave-the-gateway-only-for-tokens-that-opt-in-and-what-stops-a-retry-survives-without-it)) |
| `codex_model_switch_prompt` | bool | let the Codex CLI offer switching to `gpt-5.4-mini` at 90 % of its default window: the gateway then writes none of its own `X-Codex-Credits-Has-Credits` / `X-Codex-Credits-Unlimited`. Effective only together with `send_usage_limits`. Off by default; **always emitted**; same create, update and service-token rules and no gating, as `send_usage_limits`. Because Codex carries credits over, the popup also shows while the gateway's own limit is displayed |
| `last_used_model` | string, **read-only** | the gateway model or group of this token's last successfully routed request. Present on token DTOs, accepted on no request body — a writable marker would let a client choose where its own unknown requests go |

The rule object is the only accepted wire shape; the legacy
`requested -> "target"` string map is tolerated when *reading* the stored
column, which is why the feature needed no data migration. Semantics — the
resolution order, the three model sets, and the invariant that a redirected
request still passes every admission gate — are in
[Routing & Model Selection §2.1–2.2](../cross-cutting/routing-and-model-selection.md).

#### Generated Claude model aliases

With `claude_model_aliases` on, the token's model listings and its inference
routing gain, for every eligible local model or group, a second name of the form
`anthropic-local-<12 hex>` — a hash of the gateway model or group id, so it is
stable — beside the real one, which stays listed and callable. It exists for
Claude Desktop and Claude Code, which filter a discovered model's id and reject
some family names. The alias id and its fallback, the collision policy and the
discovery contract are in [API Compatibility & Inference
§9.1](../cross-cutting/compatibility-and-inference.md#91-generated-claude-model-aliases);
which names are eligible, the precedence against manual override rules and the
catch-all, and the single resolution are in [Routing & Model Selection
§2.4](../cross-cutting/routing-and-model-selection.md#24-generated-claude-model-aliases);
and that it grants no reach beyond the target is in [Security, Authentication &
Authorization §4](../cross-cutting/security-auth-rbac.md#claude-model-aliases-are-discovery-and-resolution-not-authorization).
On the wire:

| Where | What |
|---|---|
| `GET /v1/models`, `/openai/v1/models`, `/api/v1/models`, `/openai/api/v1/models`, `GET /anthropic/v1/models` | A generated alias row is a normal row of the listing under the alias id, plus `original_model_id` (the real gateway id) and `display_name` (the honest label, never a Claude product name) as **top-level siblings of `capabilities`**. Only generated alias rows carry them; a manual override alias never does. The row follows its target's flavors, so an `anthropic`-only model's alias appears only on `/anthropic/v1/models`. |
| `GET /api/portal/models` | The same `original_model_id` (omitted when empty) for an API token with the setting. The portal session and `?manage=1` never list an alias, except that a **session call carrying `X-OP-Run-As-Token`** lists the alias rows of that token (when it has the setting). |
| The inference endpoints (`POST /v1/messages`, `/v1/chat/completions`, `/v1/responses`, …) | A request whose `model` is a generated alias is resolved once to its target before any gate; an explicit `model_override_map` row for that id wins, and the alias beats the catch-all. |

#### Reasoning levels

Each chat-template-driven local mapping (llama.cpp, vLLM, llama-swap, direct or
agent-managed) and each Strata mapping carries reasoning levels (a Strata
mapping without a row the built-in Strata levels `off`, `low`, `medium`, `high`,
no default) that the gateway publishes, reads from
every request format and maps the requested effort onto; there is no token
switch. The full contract (canonical levels, the mapping rule, probe and manual
sources, aggregation, native passthrough rewriting) is in [API Compatibility &
Inference §9.2](../cross-cutting/compatibility-and-inference.md#92-per-model-reasoning-levels).
On the wire:

| Where | What |
|---|---|
| `GET /v1/models`, LM Studio `GET /api/v1/models`, `GET /api/portal/models` | a model row with levels carries `"reasoning": {"levels": [...], "default": "..."}` (levels in canonical order `off`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`); the key is absent without levels, and `default` is omitted when the model has none. The default is the level the gateway sends when a request names none. A model offered by several mappings, or a group, shows the intersection of the levels of its mappings, fail-closed |
| `POST /v1/chat/completions` (`reasoning_effort`), `POST /v1/responses` (`reasoning.effort`), `POST /v1/messages` (`output_config.effort`, `thinking: {"type":"disabled"}` as `off`) to a **covered** target | the effort is mapped onto the mapping's levels (no effort, or an unknown one: the mapping's default, when it has one) and delivered as `chat_template_kwargs.reasoning_effort` (and the top-level `reasoning_effort` on the translate path), or `chat_template_kwargs.enable_thinking: false` for `off`, plus the top-level `reasoning_effort: "none"` to a llama.cpp kind. Without levels the effort is dropped |
| the same requests on **native passthrough** to a covered target | the four client effort fields are removed from the relayed body and only the resolved result is written (the default only on a Responses or Messages relay); a client `chat_template_kwargs.enable_thinking: false` gets nothing written. The body is decoded and, when changed, re-marshalled (value-identical, key order and HTML escaping may change, numbers lossless) |
| the same requests on **native passthrough** to a Strata target (Messages and Responses relays only) | the effort fields are read and removed the same way, and the resolved level is written back into the client's own format, never into `chat_template_kwargs` or a top-level `reasoning_effort`: Messages `output_config.effort` (`off`: `thinking: {"type":"disabled"}` and no `output_config.effort`; another `thinking`, such as `enabled` with `budget_tokens`, is kept beside a level), Responses `reasoning.effort` (`off`: `"none"`). A requested `minimal` is `off` for Strata, on this path and on translation. A non-object `output_config` or `reasoning` that a requested level would be written into is `400 messages.invalid_output_config` |
| the same requests to any other target | unchanged, except that an effort from chat `reasoning_effort` or from Anthropic `output_config` / `thinking` is cleared |
| `PATCH /api/portal/mappings/{id}`, `POST /api/portal/applications/{id}/mappings` with `reasoning: {"mode": "auto"\|"levels"\|"none", "levels": [...], "default": "..."}` | `auto` deletes the stored row (accepted on every kind); `levels` and `none` store a manual row and are refused on an uncovered kind (`mapping.reasoning_unsupported_kind`); `default` is optional (absent or empty: no default); invalid levels answer `mapping.reasoning_invalid` |

The `claude_effort_compatibility` token field is **retired**: still accepted and
returned (and still management-only to set), marked deprecated in the OpenAPI
document, with no effect.

Error codes on this surface:

| Code | Status | Source |
|---|---|---|
| `messages.invalid_output_config` | 400 | a request whose reasoning effort cannot be read without guessing, for every token (no opt-in; the token switch is retired). **Native passthrough** to a covered target (llama.cpp, vLLM, llama-swap, Strata): `output_config.effort` is present and not a string, `chat_template_kwargs` (Strata: `output_config` for a Messages level, `reasoning` for Responses) is present and not an object when a requested level is about to be written into it (a JSON `null` counts as absent), or two of the effort fields (Responses `reasoning.effort`, `output_config.effort`, top-level `reasoning_effort`, `chat_template_kwargs.reasoning_effort`) disagree after normalisation. The rejection happens before anything is sent upstream, and it is **captured** like any other recorded request, so it appears in Activity and Logs. **Translation**: `output_config` is neither an object nor `null`, or its `effort` is not a string, for every token whatever the resolved backend; that rejection is a plain parse failure and, like every other `request.*`-class body error, leaves no usage row |
| `portal.principal_forbidden` | 403 | `POST /api/portal/tokens` with `claude_effort_compatibility: true`, `PATCH /api/portal/tokens/{id}` carrying the field, `POST /api/portal/services/{id}/tokens` with it `true`, or `PATCH /api/portal/services/{id}/tokens/{tid}` carrying the field, from an inference-only bearer ([Authorization refusals](#authorization-refusals-across-the-portal-surface)) |

#### Token vendor access

An API token also carries a vendor-account ("Anbieter") access policy,
`vendor_access`: which of the [vendor accounts](#vendor-accounts-anbieter) the token's
principal can reach the token may use, and under which model-name prefix. For a
**user** token the principal is the owning user: the accounts it owns and the accounts
**shared** with it through a resource group it is provisioned into. It is writable on
`POST /api/portal/tokens` and
`PATCH /api/portal/tokens/{id}` and returned wherever a token DTO is: on
`GET /api/portal/tokens`, in the create response (`{token, secret}`) and in the
update response. A **service** token carries the same field: it is accepted on
`POST /api/portal/services/{id}/tokens` and on
`PATCH /api/portal/services/{id}/tokens/{tid}` (absent keeps, present replaces
wholesale, as for a user token; issue #421) and returned on that token's DTO and on
the service's token list, and a rotation **preserves** it. The principal of a service token is the service itself, which owns
no account and reaches a shared one only when it is provisioned **directly** into a
resource group that contains it (the service-side
[resource-group self-service](#groups-projects-services-resource-groups-governance-model)
or the group's provisions editor writes that provision). A principal that is
neither a user nor a service with an id has no vendor access.

The token-less portal chat session carries the same policy, stored per user (the
**chat-session policy**) and edited through `PUT /api/portal/chat-settings`. It is returned on
the **synthetic, non-deletable chat-session row** that heads `GET /api/portal/tokens`
as `vendor_access`, always the **effective** policy whenever the user row was read:
never configured reads back as `{all: true, include_groups: true}`, an explicit
"no providers" as `{all: false}` with an empty `accounts` array. The field is **omitted**
on that row only when the user lookup failed (a client must then not send
`vendor_access`). `GET /api/admin/users/{id}/tokens` builds the same list, so an admin
sees a user's chat-session policy there as well as the token policies; no admin write
exists for it.

| Field | Shape | Meaning |
|---|---|---|
| `vendor_access` | object, or absent | **Strict opt-in.** Absent on create is the default — the token has **no** vendor access — and a token with no access reads back with the field omitted. On update, absent **keeps** the stored policy; a present value **replaces it wholesale**, and an empty one (`{"all": false, "accounts": []}`) resets to the default. |
| `vendor_access.all` | bool | `true` grants **every active account the principal owns**, future ones included, each under its **own** `model_prefix`. It **never covers an account shared with the principal**: a shared account is used only when an `accounts` entry names it (the per-account opt-in). Under `all: true` an entry naming one of the principal's own accounts is ignored for access and is not validated (all wins, as before sharing), while an entry naming any other account is a live opt-in to a shared one and is validated like an `all: false` entry. The server stores whatever was sent and a read returns what was stored (an empty array if none was sent). |
| `vendor_access.accounts` | array of `{account_id, prefix_override?}` | With `all` false, only these accounts; an empty list means no vendor access. A read always returns an array, never `null`. |
| `vendor_access.accounts[].account_id` | string | The id of an account the token's principal **can reach**: one it owns, or one shared with it (live `shared`/`full`, linked to a resource group the principal is provisioned into; a subscription account also needs `vendor_subscription_sharing_enabled`). At most once per list. Reachability is computed against the **token's own principal** (the owning user, or the service), never the admin or delegate saving the token, and the check is **advisory**: routing re-evaluates the grant on every request, so a policy that names an account that later stops being reachable simply routes nothing. |
| `vendor_access.accounts[].prefix_override` | `{enabled: bool, value: string}`, or absent | Replaces the account's `model_prefix` for **this token** only while `enabled` is true (an absent object, or `enabled: false`, uses the account's own prefix; the client should omit the object rather than send `enabled: false`). `enabled` with an **empty `value`** serves the account's models under their original vendor names, with **no prefix**. A non-empty value follows the `model_prefix` rule (at most 64 bytes from `A-Z a-z 0-9 - _ . ~ : / @ +`, no `..`). |
| `vendor_access.include_groups` | bool, omitted when false | Only meaningful together with `all: true` (it is ignored without it): the token additionally uses **every active vendor account group its principal owns**, groups created later included, each under its own `model_prefix`. A service owns no group, so it covers nothing for a service token. |
| `vendor_access.groups` | array of `{group_id, prefix_override?}`, omitted when empty | Opts the token into individual [vendor account groups](#vendor-account-groups) (ids `vag_…`) of its principal, each under the group's `model_prefix` or the entry's `prefix_override` (same shape and rules as for an account). An entry naming a group the principal does not own, an unknown or a blank id is `400 portal.token_vendor_access_invalid` (one answer for all three, so nothing leaks); under `all` + `include_groups` an entry naming an own group is covered by the switch and ignored. A group deleted after the grant matches nothing and never breaks the token. A token opted into a group uses its members **through the group** even when a shared member is not named under `accounts`. |

The policy is **enforced**, not just stored: the token's model listings
(`/v1/models`, `/openai/v1/models`, `/anthropic/v1/models`, `/api/v1/models`, `/openai/api/v1/models`) and
its request routing both honor it through one shared helper, so a name a token is
shown is a name it can call. The interactive portal session is not an API token, but
it carries the owner's stored chat-session policy, which is `all: true` plus groups until
the owner changes it and so covers the caller's **own** accounts only: an account shared
with the caller is reached through a token that names it, or through the chat policy
naming it, never automatically. A session call to `GET /api/portal/models` that
carries `X-OP-Run-As-Token` replaces that policy with the named token's. The semantics, the collision policy and the
session-versus-token distinction are in
[External Vendor Accounts §11](../cross-cutting/external-vendor-accounts.md#11-per-token-vendor-access);
the decision is [ADR-050](../09-architecture-decisions.md#adr-050--vendor-account-access-is-a-per-token-opt-in-enforced-in-listing-and-routing-through-one-prefix-helper).

Two stable error codes, both `400`, apply to create and update:

| Code | Status | Meaning |
|---|---|---|
| `portal.token_vendor_access_invalid` | 400 | An entry that is checked (every entry with `all` false; under `all` true only an entry naming an account that is **not** one of the principal's own) names an `account_id` the principal cannot reach (unknown, someone else's and not shared with it, the same answer for each, so nothing leaks), appears more than once, or carries an **enabled** override `value` that is not a valid prefix; the same code answers a `groups` entry that names a group the principal does not own (or none), lists a group twice or carries a malformed enabled override. Under `all` true it is raised **only** for such a non-own entry; a policy that carries nothing but own-account entries, or no entries, is stored unchecked. |
| `portal.token_vendor_access_conflict` | 400 | Two of the checked accounts would offer the **same public model name** under their effective prefixes (for example two accounts of one vendor, both without a prefix, both serving the same model). Give one of them a distinct override. Under `all` true only the explicitly named non-own accounts are checked. Opted-in **groups** claim names too: a group claims `prefix + model` over the union of its usable members' models, and a clash with another group or with an account outside the group is this conflict; a name shared by a group and one of its **own members** is not one, because the group shadows the member ([External Vendor Accounts §12.2](../cross-cutting/external-vendor-accounts.md#122-selection)). |

Both are the user-token routes' codes (`POST`/`PATCH /api/portal/tokens`). The
service-token create (`POST /api/portal/services/{id}/tokens`) and update
(`PATCH /api/portal/services/{id}/tokens/{tid}`) run the same advisory check against the
**service** as principal, never the admin or delegate saving the token, and answer with
the same two `400` codes (a service owns no account, so an `account_id` not shared with
it is unreachable).

Neither code is a read failure: an infrastructure error while reading the
principal's own accounts is a `500`, not a `400`. A store error while computing the
**shared** candidates is not an error at all: the shared arm fails closed, so those
accounts read as "not reachable" (the same answer routing gives in that window). A failure to read one selected
account's models is different: it is logged and **skipped** (fail-open), so the
collision check may miss that account and the routing backstop below covers it.
The collision check sees each selected account's **current** model list, so a collision that appears
only later (a vendor ships a model after the token was saved) is not caught here;
routing resolves it deterministically instead (first account in id order wins).

### Models, servers, applications, mappings

| Path | Methods | Auth notes | Purpose |
|---|---|---|---|
| `/api/portal/models` | GET | `gateway:use` | Model catalog visible to the caller, **including the caller's own vendor-account models** under their prefixed names (for an API token only the accounts it has been granted, under the prefix it was granted them with — [Token vendor access](#token-vendor-access); a session sees what its stored chat-session policy allows, by default all of its own; not in the admin management view `?manage=1`, which shows the system's models only, [External Vendor Accounts §6.7](../cross-cutting/external-vendor-accounts.md#67-where-an-accounts-models-show-up)); a **session** caller may add the header `X-OP-Run-As-Token: <token id>` (the redacted selector of the chat's run-as, never a query parameter) to receive the listing exactly as that token sees it, prefixes, overrides, overlays and generated alias rows included, `loading_on_count` computed for the token's principal; the header is refused `403 portal.token_forbidden` for a **bearer** caller (before any lookup) and for a token that is foreign, unknown or disabled (one identical body for all three), and `400 portal.models_run_as_conflict` together with `?manage=1` (checked first, so a bearer sending both gets the 400; [ADR-114](../09-architecture-decisions.md#adr-114--the-token-less-chat-session-carries-a-stored-per-user-vendor-policy-and-the-models-listing-can-be-read-as-a-run-as-token)); an API token with `claude_model_aliases` (or a session call run as such a token) also gets its [generated alias rows](#generated-claude-model-aliases), the only rows that carry `original_model_id`; each row's `flavors` lists the coarse flavors the model is served under, `openai_images` and `openai_audio` included (unlike `/v1/models`, which lists per flavor) — per mapping, its application's flavors narrowed by the runtime spec's for an agent-launched model with a spec (`openai` is dropped when the spec is images-only or audio-only), for `anthropic` by the effective messages mode, and for `decisions` by the two effective decision modes (listed while `systemone_mode` or `decisions_mode` is not `disabled`, i.e. at least one decision endpoint is served), the rule dispatch follows ([Routing & Model Selection §2.2](../cross-cutting/routing-and-model-selection.md#22-callable-existing--and-why-the-listing-is-neither)) — and it is always an array: `[]` for a model offered under no API, whose row stays listed; its `image` is true only when the images endpoint would serve the model — every offering mapping carries an `image: yes` verdict and declares `openai_images` on its application and, for an agent-launched model with a spec, on the spec; its `image_edit` (always present, never `omitempty`) is true only when the edits endpoint would serve the model, i.e. the `image` conditions plus the **derived** capability on every offering mapping — `image: yes` and no operator `image_edit: no` row, read through the one shared predicate `routing.ImpliedImageEdit`, so the portal's attach control never offers an edit the gate refuses (a model on servers that disagree is advertised `false` while the gate still serves it from the server that did not opt out; it ignores the agent's `multipart_proxy`, whose refusal `images.edit_unavailable` is labelled instead); its `speech` (always present, never `omitempty`) is true only when the speech endpoint would serve the model — every offering mapping carries a `(speech, yes)` verdict and declares `openai_audio` on its application and, for an agent-launched model with a spec, on the spec, the one fold (`speechFlagsByName`) the unknown-model redirect reads too, independent of `image` and `vision`, and (like the other flags) AND-ed across a model's mappings and a group's offerable members, inherited by an alias from its target, and `false` for every model when the capability read fails; the portal chat reads it to switch its composer to a speech turn, and it is not carried by `/v1/models` or the LM Studio listing; its `transcription` (always present, never `omitempty`) is that flag's twin for `/v1/audio/transcriptions` — true only when the transcription endpoint would serve the model (every offering mapping carries a `(transcription, yes)` verdict and declares `openai_audio` on its application and, for an agent-launched model with a spec, on the spec), the fold `transcriptionFlagsByName` the unknown-model redirect reads too, AND-ed across a model's mappings and a group's offerable members, inherited by an alias, and `false` for every model when the capability read fails; the portal chat reads it to switch its composer to a transcription turn, and it too is absent from `/v1/models` and the LM Studio listing ([ADR-064](../09-architecture-decisions.md#adr-064--transcription-in-the-portal-chat-is-the-fourth-run-kind-the-model-is-the-affordance-the-audio-input-lives-in-chat_blobs-and-is-relayed-multipart-over-loopback-and-the-reply-is-the-ordinary-text-turn)); its `decision` (always present, never `omitempty`) is the speech and transcription flags' twin for `POST /v1/systemone` — true only when the System One endpoint would serve the model (every offering mapping carries a `(decision, yes)` verdict, declares `decisions` on its application and, for an agent-launched model with a spec, on the spec, and has an effective `systemone_mode` that is not `disabled`), the fold `decisionFlagsByName` the unknown-model redirect reads too, AND-ed across a model's mappings and a group's offerable members, inherited by an alias, and `false` for every model when the capability read fails; `GET /v1/systemone/models` lists exactly the rows where it is true, and it is absent from `/v1/models` and the LM Studio listing ([ADR-097](../09-architecture-decisions.md#adr-097--system-one-decisions-a-third-non-text-flavor-a-probe-written-decision-capability-and-a-value-for-value-relay-phase-1-of-373)); its `decision_openai` (always present, never `omitempty`) is `decision`'s twin for `POST /v1/decisions` served **natively** — the same fold over `(decision_openai, yes)` (`decisionOpenAIFlagsByName`), AND-ed across a model's mappings and a group's offerable members and inherited by an alias, `false` when the capability read fails, absent from `/v1/models` and the LM Studio listing ([ADR-098](../09-architecture-decisions.md#adr-098--openai-decisions-a-request-flavor-decision-modes-a-probe-written-decision_openai-capability-and-a-system-one-translator-phase-2-of-373)); the derived `any_decision` has its own fold (`anyDecisionFlagsByName`) behind the unknown-model redirect only and is no field; its `speech_clone` (always present, never `omitempty`) marks a voice-CLONE speech model (audio.cpp task `clon`) that the portal chat picker EXCLUDES **unless it has configured presets** — the deliberate INVERSE of the `speech` fold (`speechCloneFlagsByName`), an OR across a model's mappings and a group's offerable members and fail-OPEN (an unknown task leaves it offered), inherited by an alias, while `speech` itself stays `true` so the direct `/v1/audio/speech` endpoint still serves a clone model to a bearer client that can supply a reference voice; its `speech_clone_voices` (always present, never `omitempty`; [ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred), issue #301) is the offer-direction twin and the **fail-closed AND** (`speechCloneVoicesByName`): true only when **every** clone-audio mapping of the name (`(speech_clone, yes)` and serving audio) has a non-empty cached voices list, AND-ed across a group's offerable members (`groupCapabilityFlags`, not the OR twin) and inherited by an alias, read by the portal as `speech && (!speech_clone || speech_clone_voices)` so a preset clone model is offered while a reference-only or mixed one is not, and `true` vacuously for a name with no clone mapping (the portal reads it only beside `speech_clone`); a failed voices read leaves it `false` for every clone model; both flags gate no route and are absent from `/v1/models` and the LM Studio listing ([ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs) (h), issue #252); each row also carries `speech_voice_design` (always present, never `omitempty`): a plain fail-closed AND of the manual `(speech_voice_design, yes)` verdict (`verdictYesFlagsByName`), AND-ed across a group's offerable members, that alone makes the portal chat's speech composer offer its voice-description field (sent as the speech request's `instructions`); it gates no route and is absent from `/v1/models`; each row also carries `embedding` and `rerank` (always present, never `omitempty`: the operator-stated role capabilities, a plain fail-closed AND of the `(embedding, yes)` / `(rerank, yes)` verdict across a name's mappings and a group's offerable members, inherited by an alias, gating no route since the gateway serves no embeddings endpoint) and `role` (always present, **never empty**: the model's single derived role, one of `asr`, `tts`, `image`, `embedding`, `reranker`, `chat`, `other`, [ADR-088](../09-architecture-decisions.md#adr-088--a-model-has-one-derived-role-one-value-is-both-the-editor-group-and-the-eviction-type) — the best-ranked role among a name's mappings, a group's best-ranked offerable member, an alias's target, `other` for a name no mapping offers; unlike the flags it is not an AND, and when the capability read fails the listing falls back to each mapping's runtime type alone); and each row also carries `loading_on_count` — servers that currently OFFER the model (the same conditions `offered_on_count` applies, so it never exceeds it) and whose managed spec is `starting` — gateway-injected from the volatile runtime-status registry (`?manage=1` too, where it is unfiltered like its sibling counts, while the plain listing applies the same resource-group filter its siblings do), registry-availability-gated only, **not** on `runtime_model_probe`; always `0` on a model-GROUP row (see [Agent-Managed Model Runtime §11.8](../cross-cutting/agent-runtime-manager.md#118-the-models-overviews-loading-count)) A row whose model has reasoning levels also carries `reasoning: {levels, default}` (the fail-closed intersection of its mappings; [Reasoning levels](#reasoning-levels)), which feeds the chat's reasoning select. |
| `/api/portal/model-servers`, `/model-servers/events` | GET, GET (SSE) | `gateway:use` | Servers offering a given model + live benchmark/loaded state; for a `server_agent` mapping, also its live per-instance `state`/`active_requests`/`queue_depth`/`metrics_probe`/`context_probe` (gateway-injected from the volatile runtime-status registry, both on the plain GET and the SSE compute closure — `state` unconditionally, the other four only when the reporting agent declared `runtime_model_probe`); every row also carries `capabilities` — the mapping's DETERMINED capability rows (`model_mapping_capabilities`, migration 78), one object per row with `capability`, `verdict` (`"yes"`/`"no"` only), `source` and `checked_at`, alphabetical by capability and **always an array, never `null`**, empty when nothing has been determined; an absent entry is UNKNOWN, so a consumer must not read a missing capability as `"no"` beyond its own fail-closed intent. Three folded conveniences come from the same rows rather than from the mapping (which since migration 79 has no capability column to read): `is_mtp` and `vision_capable` (each `true` only for that capability's `"yes"` row — a missing row is NOT capable, the same fail-closed rule), and `live_progress_support` (`""`/`supported`/`unsupported`, always present, no `omitempty`, so "never determined" is an explicit `""` and not a missing key) with `live_progress_checked_at` (that row's own `checked_at`; omitted when never determined, and omitted rather than sent as a year-0001 timestamp). All of these are filled by the service from ONE batched capability read, so unlike the runtime-status fields above they need no gateway-injection seam and no `runtime_model_probe` gate; SSE push on load-state change. A failed capability read logs a warning and withholds these fields from the whole listing — every row then reads as nothing-determined — rather than failing the request. `can_load` is whether the caller may Load the row's mapping: the Load starter's own authorization (system scope, a server owner, or a `can_manage_servers` manager of one of the server's linked admin groups), so the admin scope alone does not grant it; a store error in that check reads as `false`. Each row also carries `load_refusal`, omitted when empty: why a Load of the row's mapping would be refused — `images_only`, `audio_only`, `agent_ensure_unsupported` or `spec_force_stopped`, the Load's refusal codes below without their `benchmark.` prefix — computed by the Load starter's own helper; it is empty on a row the caller cannot Load (`can_load` false), while a run holds the row's server, and when a read it needs fails ([Agent-Managed Model Runtime §11.7](../cross-cutting/agent-runtime-manager.md#117-live-runtime-state-on-the-models-catalog)). Three api-version fields (#373, #384), gateway-injected like `state`: `runtime_api_supported_major`, the major the gateway supports (`routing.VllmSRSupportedAPIMajor`), set on a row whose **effective** spec type is `vllm_sr` and omitted otherwise, so the portal's tooltip shows it and never hard-codes the number; `runtime_api_version`, the `api_version` a `vllm_sr` worker reported (omitted when unknown, which is every other kind, an older agent, or a failed probe), and `runtime_api_version_unsupported`, always present, `true` only when the row's **effective** spec type is `vllm_sr` and a major parsed from the reported version differs from the supported one; an empty or unparsable version is unknown and never unsupported, and nothing is refused (the gateway's one `Warn` fires on any change of the reported string into an unsupported one, including a minor change within an unsupported major, the first frame after a restart and a return after an empty frame) ([ADR-099](../09-architecture-decisions.md#adr-099--vllm-semantic-router-an-engine-mode-application-type-and-an-agent-launched-vllm-srun-runtime-spec-type-the-gateway-warns-on-an-unsupported-api_version-and-never-refuses-phase-3-of-373)). Two instance fields (#340), both always present and gateway-injected like `state`: `running_instances`, how many instances of the mapping's runtime spec run on the row's server (one per `running` status row of the spec, so `1` for a running spec that is not replicable, `0` when none runs or there is no spec), and `replicable`, the spec's stored flag (`false` without a spec) ([§11.11](../cross-cutting/agent-runtime-manager.md#1111-instances-in-the-portal-and-the-effective-idle-timeout)). Beside the text metrics each row carries the mapping's four audio metrics, always present, as the mapping DTO has them: `audio_rate_x`, `audio_ttfa_ms`, `audio_realtime_concurrency` and `audio_concurrency_limit` (`0` / `""` = not measured; the count means something only beside its limit) — what the audio score term and the voice real-time gate route on and the scaler's ceiling ([Routing & Model Selection §10.8](../cross-cutting/routing-and-model-selection.md#108-audio-metrics-in-routing-the-score-term-and-the-real-time-gate)) |
| `/api/portal/model-image-options?name=<model>` | GET | `gateway:use` | The image options the `sd-server`(s) behind one gateway model state, so the portal image composer can narrow its advanced dropdowns from the static sd-cpp superset to the picked model's own options and show the server's defaults as hints ([API Compatibility & Inference §3.4](../cross-cutting/compatibility-and-inference.md#34-openai-images-generations), [§12](../cross-cutting/compatibility-and-inference.md#12-in-portal-chat-playground), [ADR-055](../09-architecture-decisions.md#adr-055--per-model-sd-server-image-options-are-read-live-on-pick-from-two-volatile-caches-and-never-stored)). The model name is the `name` query parameter, for the same reason `model-servers` uses one (a gateway model name may contain `/`). Non-`GET` is `405`; unlike `model-servers`, a missing or empty `name` is `400` `model.name_required`, because an empty name would otherwise read as "no options" and hide a client bug behind a normal-looking answer; `500` `model.image_options_failed` is only a failed visibility read. Returns `{"data": <ModelImageOptionsDTO>}` — `{samplers?, schedulers?, output_formats?: string[]; size_limits?: {min_width?, max_width?, min_height?, max_height?}; max_batch_count?; defaults?: {sampler?, scheduler?, output_format?, negative_prompt?, steps?, clip_skip?, seed?, width?, height?, cfg?}}` — with **every field `omitempty` and the two objects omitted when empty**, so an unconfigured, unknown or fully-suppressed model answers `{"data": {}}` (200, never a 404, so a model the token cannot route to is indistinguishable from one with no cached options). **An absent or empty field means UNKNOWN (fail-open), never "none supported":** a consumer must fall back to its own static superset for that field, and must not read a missing list as "the model offers nothing" — which includes the case where the model's backing servers' sets are DISJOINT, whose intersection is empty and is omitted like any unknown. The values are an aggregate over every sd-server backing the model that the caller may route to (an external `stable_diffusion_cpp` application and an agent-launched `stable_diffusion_cpp` child count alike): the three lists are the **intersection** across servers, `size_limits` the **tightest envelope** (largest stated minimum, smallest stated maximum, per axis; any emitted pair satisfies `min_* <= max_*` and no bound is negative or zero — an inverted axis is dropped whole), `max_batch_count` the smallest positive value (a consumer must still apply its own hard cap of 8 images per request, which this value may only narrow), and a `defaults` entry appears only when every server that states it agrees. `clip_skip` and `seed` may legitimately be `-1` ("model default" / "random"), and every numeric default — `steps`, `width`, `height`, `cfg`, `clip_skip` and `seed` alike — is `omitempty`, so a server-reported `0` is omitted rather than sent as `0`: only a `-1` (for `clip_skip`/`seed`) or a positive value ever reaches the client. A client shows `defaults` as hints, never as pre-filled values: a blank knob must stay blank so the run leaves the sd-server's own default. Served from two volatile in-memory caches — the health loop's read of external applications and the agent's telemetry sample for agent-launched children — with **no upstream probe on the request**, so right after a gateway restart the answer can be empty until the next health tick (external, up to that application's longest interval) or telemetry sample (agent-launched, about a second); nothing is persisted. Visibility is the `model-servers` rule: a `hidden`/`locked` model is suppressed for a non-admin and only servers the caller may use contribute |
| `/api/portal/pricing/models` | GET | `gateway:use` | The models the Activity view can compare its cost with ([Telemetry §8.4.6](../cross-cutting/telemetry-usage-observability.md#846-comparison-cost)): `{data: [{id, has_cache_read, has_cache_write, input_per_mtok, output_per_mtok, cache_read_per_mtok, cache_write_per_mtok}]}`, the effective price table including admin overrides, sorted by `id`. The prices are effective USD per 1M tokens; a cache price of 0 is reported as the input price, and an entry priced 0/0 is left out. A failure is `500 pricing.models_failed`. |
| `/api/portal/model-voices?name=<model>` | GET | `gateway:use` | The voice names the gateway has cached for one speech model, so the portal chat's speech composer can offer them in its `voice` combobox ([API Compatibility & Inference §3.6](../cross-cutting/compatibility-and-inference.md#36-openai-audio-speech) item 8 and [§12](../cross-cutting/compatibility-and-inference.md#12-in-portal-chat-playground), [ADR-067](../09-architecture-decisions.md#adr-067--a-persistent-per-mapping-cache-first-used-for-tts-voices-fetched-while-the-model-is-loaded-change-detected-and-read-by-a-picker-and-a-fail-open-routing-filter)). It is the browser's twin of the public `GET /v1/audio/voices` (which refuses the session cookie) and reads the **same persistent cache**, through one shared union core, under the **portal's** visibility rule rather than the routing-consistent one. The model name is the `name` query parameter, for the same reason `model-servers` uses one (a gateway model name may contain `/`). Non-`GET` is `405`; a missing or blank `name` is `400` `model.name_required` (an empty name would read as "no voices" and hide a client bug); `500` `model.voices_failed` is a failed read, never reported as an empty list. Returns `{"voices": ["..."]}` (no `model` echo, `voices` never `null`), the deduplicated, sorted union across the model's visible mappings, restricted to mappings that are **offerable** now (a plain tts model, or a clone model whose cached list is non-empty, so a configured clone model's preset voices are listed, [ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred)). **The visibility gate, precisely:** for a non-admin, a requested name whose `model_settings.visibility` is `hidden` or `locked` answers the empty list (an admin bypasses it) — this suppression applies to the **requested name only**, the name of a group included; a group name is expanded to its leaf members and **its members are filtered by resource-group provisioning only, never by their own visibility** (a hidden or locked model is a full member of a group, and `locked` means "reachable through a group, not directly", so a locked member's voices are still listed through its group); every mapping must also sit on a server the caller may use and be one a speech request could route to (an application declaring `openai_audio`). Every "nothing to show" case (an unknown, hidden, locked, restricted or not-yet-cached model, a non-speech model, a clone model without presets) is the same `200 {"voices": []}`, so the answer cannot probe which models exist. Reads the cache only: no model is loaded and no upstream is contacted. The composer treats a failure and an empty list alike and falls back to plain free text |
| `/api/portal/model-speech-streaming?name=<model>` | GET | `gateway:use` | Whether the portal chat's speech composer may offer **streaming playback** for one speech model, and the sample rate to play it at ([API Compatibility & Inference §12](../cross-cutting/compatibility-and-inference.md#12-in-portal-chat-playground), [ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives)). Returns `{"streaming": true, "sample_rate": <Hz>}` when the gate is open and `{"streaming": false}` otherwise. The gate is open only when **every** mapping a speech request for the model could be routed to (the portal-visible **offerable** ones, the voice picker's set: a plain tts model, or a configured clone model with cached preset voices, which is rate-benchmarked with a preset voice since [ADR-076](../09-architecture-decisions.md#adr-076--a-configured-preset-clone-streams-in-the-portal-the-speech-benchmark-names-a-cached-preset-voice-both-exclusion-layers-relax-for-a-clone-model-with-presets-only-and-the-output-byte-rate-is-assumed-voice-independent) and so streams once its rate is cached, and until then has none and closes the gate for any name that can reach it, [ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred)) has a `speech_streaming` verdict of `yes` **and** a usable cached output byte rate, and they agree on it; the sample rate is half that byte rate (the cache only ever holds a rate read from a mono 16-bit PCM WAV). The model name is the `name` query parameter, as for `model-voices`. Non-`GET` is `405`; a missing or blank `name` is `400` `model.name_required`; `500` `model.speech_streaming_failed` is a failed read, never reported as `streaming: false`. Every other "no" (an unknown, hidden, locked, restricted, non-speech, reference-only-clone, offline or not-yet-benchmarked model) is the same `200 {"streaming": false}`, so the answer cannot probe which models exist. Reads the stores only: no model is loaded and no upstream is contacted. The run does not trust the answer: it evaluates the same gate again server-side when it starts. |
| `/api/portal/model-speech-language?name=<model>` | GET | `gateway:use` | Whether the portal chat's speech composer may offer a **language control** for one speech model, and the default the model declares for it ([API Compatibility & Inference §3.6](../cross-cutting/compatibility-and-inference.md#36-openai-audio-speech) item 11 and [§12](../cross-cutting/compatibility-and-inference.md#12-in-portal-chat-playground), [Routing & Model Selection §2.6](../cross-cutting/routing-and-model-selection.md#26-the-speech-language-fact-a-composer-gate-not-a-routing-filter), [ADR-074](../09-architecture-decisions.md#adr-074--portal-speech-language-a-per-thread-composer-control-injected-as-a-top-level-language-gated-by-a-cached-include_params-fact-with-a-fail-closed-agent-v1models-passthrough)). Returns `{"accepts": true, "default": "zh"}` when the gate is open (`default` present only when the model declares one, the value audio.cpp states for its `language` param, e.g. `auto` or `zh`) and `{"accepts": false}` otherwise. It reads the `speech_language` rows of the persistent per-mapping cache that the health loop writes while the model is loaded (static `audio_cpp` application, or an agent-launched child through the router's `/upstream/{model}/v1/models`), for the mappings a speech request for the model could be routed to (the portal-visible **offerable** ones: a plain tts model, or a clone model with cached preset voices, the set the voice picker offers, [ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred); the streaming gate reads the same set, where a clone model closes it for lack of a cached rate). **It opens when ANY candidate accepts a language** (the streaming gate needs every candidate to agree): audio.cpp silently drops a `language` a model does not take, so offering the control costs nothing where the request lands elsewhere; the `default` is the first accepting candidate's, a pre-fill and not a promise. The model name is the `name` query parameter, as for `model-voices`. Non-`GET` is `405`; a missing or blank `name` is `400` `model.name_required`; `500` `model.speech_language_failed` is a failed read, never reported as `accepts: false`. Every other "no" (an unknown, hidden, locked, restricted or non-speech model, a clone model without presets, one whose language no probe has stated yet, one that states it takes none) is the same `200 {"accepts": false}`, so the answer cannot probe which models exist. Reads the stores only: no model is loaded and no upstream is contacted. It is the composer's question and not the run's authority: the run injects the thread's `language` without consulting it, and audio.cpp decides what the field means |
| `/api/portal/model-transcription-streaming?name=<model>` | GET | `gateway:use` | Whether the portal chat's transcription composer may offer its **live** record mode for one transcription model ([API Compatibility & Inference §3.8](../cross-cutting/compatibility-and-inference.md#38-live-transcription-the-bearer-v1-endpoint-and-the-portal-websocket) item 2, [ADR-073](../09-architecture-decisions.md#adr-073--portal-live-transcription-loops-back-through-the-public-v1audiotranscriptionslive-one-canonical-relay-that-resolves-admits-guards-and-bills-once), [ADR-072](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input)). Returns `{"streaming": true}` when the gate is open and `{"streaming": false}` otherwise; unlike `model-speech-streaming` it carries **no sample rate** (the live client fixes 16 kHz mono `s16le`, and the ticket validates it). The gate is open only when the model has at least one portal-visible mapping with a `transcription` verdict of `yes` **and every** such mapping also carries `transcription_streaming = yes` (fail-closed). The model name is the `name` query parameter, as for `model-voices`. Non-`GET` is `405`; a missing or blank `name` is `400` `model.name_required`; `500` `model.transcription_streaming_failed` is a failed read, never reported as `streaming: false`. Every other "no" (an unknown, hidden, locked, restricted, non-transcription, offline or not-yet-probed model) is the same `200 {"streaming": false}`, so the answer cannot probe which models exist. Reads the stores only: no model is loaded and no upstream is contacted. The ticket evaluates the model again when it is minted. |
| `/api/portal/transcription-live-ticket` | POST | `gateway:use`; a **session cookie also needs `X-OP-CSRF`** (a bearer does not), as for every portal mutation | Step one of the portal's live transcription ([ADR-073](../09-architecture-decisions.md#adr-073--portal-live-transcription-loops-back-through-the-public-v1audiotranscriptionslive-one-canonical-relay-that-resolves-admits-guards-and-bills-once), [ADR-072](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input), [API Compatibility & Inference §3.8](../cross-cutting/compatibility-and-inference.md#38-live-transcription-the-bearer-v1-endpoint-and-the-portal-websocket)): the authenticated, CSRF-protected request that decides what the WebSocket then redeems. Body `{"model", "sample_rate", "channels", "sample_format", "language"?}`; answers `200 {"ticket": "..."}`. It **validates** first (blank `model` → `400 model.name_required`; `sample_rate` outside 1000–384000, `channels` outside 1–16, `sample_format` not `s16le`/`f32le`, or a `language` outside `[A-Za-z0-9_-]` up to 64 characters → `400 transcription.live_params_invalid`; a body that is not JSON → `400 request.invalid_json`), then sends the model through the **buffered transcription's own gate and resolve** (the token's model and server overrides, the user's reachable servers, the `transcription` capability and the effective-flavor rule), so a refusal is that endpoint's own (`404 routing.no_model_route`/`routing.model_not_capable`, and the shared gate's `403 model.not_allowed`/`server_override.forbidden`, `503 routing.no_healthy_host`/`routing.admission_queue_timeout`/`_full`), then requires a stored `transcription_streaming = yes` verdict (`409 transcription.live_not_streaming`) and, for a `server_agent` target, positive evidence the agent declared `fullduplex_proxy` (`409 transcription.live_agent_unsupported`; a direct `audio_cpp` target is exempt). It **spends no rate/quota/budget admission**: that happens once, at `/v1/audio/transcriptions/live`, which the WebSocket loops back to. It is a **gate, not a relay**: no admission, no usage row, no capture, no upstream contact. The ticket (about 30 s, single-use, AES-256-GCM-encrypted under a per-process key) carries the resolved target, the validated params and the `UserID` (plus the `TokenID`, service and project as a record), and **opens only on the gateway process that minted it** (issue #285); a failed mint is `500 portal.live_transcription_ticket_failed`. Non-`POST` is `405`. |
| `/api/portal/transcription-live` | GET (WebSocket upgrade) | **The ticket only**: `Sec-WebSocket-Protocol: op-live-transcription, <ticket>`; no cookie and no CSRF header is read, and the default same-origin check applies | Step two of the portal's live transcription (see the [Live transcription](#live-transcription-the-bearer-endpoint-the-ticket-and-the-websocket) subsection below). The ticket is redeemed **before** `websocket.Accept`: absent, malformed, expired, replayed or foreign → `401`, **no upgrade**; a cross-origin upgrade → `403` from the library (its default check compares `Origin` host **and port** with `Host`, so a reverse proxy in front of the gateway must forward the original `Host` with its port); non-`GET` → `405`. After the upgrade the browser streams binary PCM frames up (at most 1 MiB each) and one text `{"type":"end"}`; the gateway relays typed JSON messages (`delta`, `partial`, `done`, `error`) down. The handler is a thin adapter: it **loops back** over the internal trusted-loopback pair to `POST /v1/audio/transcriptions/live` (the ticket's `UserID`, `Expect: 100-continue`), which does the admission, takes the per-route slot, relays upstream and records the one usage row, so a refusal there (a denied admission, a busy route) reaches the browser as one `error` message after the upgrade — carrying the loopback's code and message — never as a 1013 close. Billed as `audio_second` from the received PCM on a clean end, to the loopback user ([Telemetry §8.4.1](../cross-cutting/telemetry-usage-observability.md#841-the-usage-event)). Not subject to the 30 s deadlines (the upgrade hijacks the connection). |
| `/api/portal/voice-chat-ticket` | POST | `gateway:use`; a **session cookie also needs `X-OP-CSRF`** (a bearer does not), a service token is refused `401` | Step one of the portal's Voice Chat ([ADR-078](../09-architecture-decisions.md#adr-078--voice-chat-one-orchestration-websocket-composes-the-three-v1-cores-as-a-server-side-state-machine-with-a-pause-tolerant-continuation-window-a-deferred-commit-and-a-playout-aware-half-duplex-gate), [Runtime View §6.1.6](../06-runtime-view.md#616-voice-chat-browser-websocket-per-chunk-live-asr-speculative-llm-deferred-commit-streamed-tts), [Voice Chat](#voice-chat-the-ticket-and-the-orchestration-websocket) below): the authenticated, CSRF-protected request that runs the **co-load gate** and decides what the WebSocket then redeems. Body `{"chat_id", "asr_model", "llm_model", "tts_model", "voice"?}` (the chat and the three models required, models trimmed: a blank model is `400 model.name_required`, a body that is not one JSON object of that shape `400 request.invalid_json`; `voice` optional, the voice the speech model answers in, trimmed, blank = none); answers `200 {"ticket": "..."}`. In order: the caller's own chat is read (a blank, unknown or another user's chat is `404 portal.chat_not_found`, before anything is started) and its stored speech settings (`settings.audio`) are snapshotted into the ticket, with the request's `voice`, when it names one, laid over the stored voice (undecodable, or over 1 KiB of JSON voice included → `400 portal.voice_chat_audio_settings_invalid`); then the **co-load gate** runs under `OP_AI_GATEWAY_VOICE_COLOAD_TIMEOUT`: each leg is resolved and gated **without** admission (an unusable transcription, chat or speech model → `400 portal.voice_chat_asr_unavailable` / `_llm_unavailable` / `_tts_unavailable`), each agent-managed leg is ensured one at a time, and the agents' **live** loaded sets must then hold all of them at once (an agent that will not admit a model, a start that evicted another leg, a residency that cannot be read, or a deadline → `409 portal.voice_chat_coload_failed`). A preset-clone speech leg with no voice named by the request or the chat is minted on its first preset voice (the voices cache's smallest named voice), never a blank one. A mint that fails, or a token over 7 KiB, is `500 portal.voice_chat_ticket_failed`. It is a **gate, not a relay**: no admission, no usage row, no capture. Once the ticket is issued it also fires a detached, best-effort **priming synthesis of the chosen voice** straight to the TTS upstream ([ADR-081](../09-architecture-decisions.md#adr-081--voice-chat-session-open-pre-warm-the-chosen-tts-voice-is-primed-at-ticket-mint-by-a-detached-best-effort-synthesis-that-goes-through-the-speech-benchmarks-direct-dispatch-so-it-is-neither-billed-nor-stored), issue #342): it is never awaited, so it changes neither the status nor the body, it writes no usage row and stores nothing, and `OP_AI_GATEWAY_VOICE_PREWARM` switches it off. The endpoint itself can wait on a cold start (the co-load gate), so it lifts the server's 30 s read and write deadlines. Non-`POST` is `405`. |
| `/api/portal/voice-chat` | GET (WebSocket upgrade) | **The ticket only**: `Sec-WebSocket-Protocol: op-voice-chat, <ticket>`; no cookie and no CSRF header is read, and the default same-origin check applies | Step two of Voice Chat (the frames and codes are in [Voice Chat](#voice-chat-the-ticket-and-the-orchestration-websocket) below). The ticket is redeemed **before** `websocket.Accept`: absent, malformed, expired, replayed or foreign → `401` with one body for every cause, **no upgrade**; cross-origin → `403` (the check compares `Origin` host **and port** with `Host`, so a reverse proxy must forward the original `Host` with its port); non-`GET` → `405`. After the upgrade the browser streams binary PCM up (at most 1 MiB per frame) and the text controls `push_start`, `push_end`, `cancel`, `playback_done`, `pause`, `resume`, `stop`, `mic_mute`, `mic_unmute` and `bye`; the gateway sends typed JSON frames down (`state`, `asr_partial`, `asr_final`, `answer_delta`, `answer_done`, `answer_reset`, `audio_delta`, `audio_done`, `error`). The handler is a server-side state machine that loops back, as the ticket's user, to three `/v1` cores (the live ASR relay per chunk, chat completions and streaming speech), each of which admits, guards and bills for itself; it takes no admission and writes no row. Not subject to the 30 s deadlines (the upgrade hijacks the connection). |
| `/api/portal/voice-chat-synth` | POST | `gateway:use`; a **session cookie also needs `X-OP-CSRF`** (a bearer does not), a service token is refused `401` | On-demand, **non-committing** text-to-speech of **one** spoken section ([ADR-080](../09-architecture-decisions.md#adr-080--voice-chat-phase-3-several-ordered-spoken-sections-each-its-own-speech-leg-relayed-in-document-order-with-playback-and-microphone-controls-and-a-combined-system-prompt) (d), issue #324, [Runtime View §6.1.6](../06-runtime-view.md#616-voice-chat-browser-websocket-per-chunk-live-asr-speculative-llm-deferred-commit-streamed-tts), [Voice Chat](#voice-chat-the-ticket-and-the-orchestration-websocket) below): the portal's way back to a section of a Voice Chat answer whose stored audio is gone (pruned by retention or deleted, [ADR-071](../09-architecture-decisions.md#adr-071--audio-answer-lifecycle-a-per-chat-retention-knob-keep-all-keep-the-last-n-or-do-not-store-one-atomic-delete-that-leaves-an-audio_removed-marker-a-lazy-and-a-confirmed-retroactive-prune-a-manual-per-answer-delete-and-live-mute-and-abort-with-no-migration-and-no-agent-bump)). Body `{"text", "tts_model", "voice"?, "language"?}` (`tts_model`, `voice` and `language` trimmed; a blank `voice` or `language` is not sent on, so the model keeps its own default). **The body names no chat**: the handler has no thread to read, extend or save, so it starts **no run**, writes **no chat turn and no `chat_blobs` row**, and answers the audio to the caller alone; a thread whose audio was pruned stays exactly as it was. Answers `200` with the audio bytes and the upstream speech backend's own `Content-Type` (`audio/wav`: the request it builds is the one-shot, non-streaming kind). It **validates first**: a body over 256 KiB is `413 request.body_too_large`, one that is not one JSON object of that shape `400 request.invalid_json`, a blank `tts_model` `400 speech.model_required` and blank `text` `400 speech.input_required` (the speech core's own `validateSpeechRequest` applied to the body this handler builds, so the codes are `/v1/audio/speech`'s, the model checked first). It then sends the model through the **gate the live Voice Chat applies to its speech leg** (`resolveVoiceTTS`: the `speech` capability, a `speech_streaming = yes` verdict, an offerable model, one the caller can reach; it spends no admission, which the preflight below makes once), so a model a session could not have spoken with is no model the replay can re-speak with: a refusal is `400 portal.voice_chat_tts_unavailable`, the ticket's code for the same leg, with the cause kept for the log. The synthesis is the **speech core's, unchanged**: the request is built as the `/v1/audio/speech` body `{model, input, voice?, language?}`, admitted by the one preflight and relayed by `relaySpeech`, so an admission refusal or an upstream failure is that endpoint's own status and code, and **billing is inherited whole** (one `audio_second` usage row for the caller, [Telemetry §8.4.1](../cross-cutting/telemetry-usage-observability.md#841-the-usage-event); no billing path of its own, and nothing is stored, so every call is a new, billed synthesis). A stored turn records neither the model nor the voice a section was spoken with, so the portal sends the thread's **current** Voice Chat speech model and voice, resolved as a live session resolves them, and offers the control only where a speech model resolves. It is a portal route (the in-tree portal is its only client; the bearer `/v1/audio/speech` stays the public API). It lifts the server's 30 s read and write deadlines before reading the body, as the speech endpoint it fronts does, because a synthesis can outlive them. Non-`POST` is `405`. |
| `/api/portal/model-group-servers` | GET | `gateway:use` | Candidate servers for a model group, ranked by the group's **manual** traversal order + live per-mapping score (it does not model `member_order`, `loaded_only` or `min_tokens_per_second`, so such a group may be served in a different order than shown) |
| `/api/portal/model-groups`, `/model-groups/{id}` | GET/POST, GET/PUT/DELETE | **`admin`** | Model-group CRUD (global-admin capability) |
| `/api/portal/model-settings/{name}` | PUT | **`admin`** | Set a model's visibility |
| `/api/portal/servers`, `/servers/{id}[/...]` | GET/POST, GET/PATCH/DELETE + sub-paths (energy, admin-groups, applications, agent-token, resource-groups, models, certificate, https-switch-override, ping, rpc-members, binaries) | `gateway:use` + object-level ownership inside `portal.Service` | AI server CRUD and per-server management surface. The server document also carries the llama.cpp RPC cluster settings ([RPC clusters](#rpc-clusters) below): `lan_address` (`''` or an IPv4 literal, else `400 server.lan_address_invalid`; a manual address equal to the server's `netbird_ip` is refused with the same code, other 100.64.0.0/10 addresses stay allowed), `lan_source` (`auto`, `interface` or `manual`, else `400 server.lan_source_invalid`) and `lan_interface_id` (`interface` needs a non-empty id in the request or already stored, else `400 server.lan_interface_required`; the interface need not be reported right now). A save that sets a non-empty `lan_address` without `lan_source` selects `manual`; one that clears it without `lan_source` while the source is `manual` selects `auto`. Every server response carries `lan_source`, `lan_interface_id` and the derived `lan` object (`source`, `address`, `interface_id`, `interface_name`, `fallback`, `identity_ips`, `reported`, `keyed_ids`, `interfaces[]` of `id`, `id_kind`, `name`, `ipv4`, `virtual`, `preferred`; slices are `[]`, never `null`), `lan_address_changes` (always a list, newest first: the same in-memory record as a head's `cluster_status.address_changes`, from every cluster the server takes part in, each with `head_spec_id` and `head_name` — the head's gateway model name; both `''` when the caller may not see the head's runtime spec, so that head stays anonymous ("a cluster") —, `as_head` — the server is that cluster's head, so its identity changed, not a dial address —, `from`, `to`, `at` and `relaunched`; empty after a gateway restart), `lan_bind_only`, `rpc_member_enabled` and `rpc_allowed_head_groups` (admin-tier group ids, else `400 server.admin_group_invalid`; `[]` = the server's own admin groups), and read-only `netbird_ip` and `clock_offset_ms` (the agent's clock minus the gateway's at the latest sample, signed, `null` until reported). A DELETE of a server that is a member of a cluster head is `409 runtime.cluster_member_in_use`: remove the member from the head first, because the membership would otherwise vanish silently and shift the head's `RPC<n>` names |
| `/api/portal/storage-servers` | GET | `gateway:use` | The storage-role servers the caller manages on the storage side (system: every server carrying the role), as the server list DTO. A server's DTO carries `roles` (`["ai"]`, `["storage"]` or `["ai","storage"]`; an older row reads `["ai"]`). [Storage Servers](../cross-cutting/storage-servers.md) |
| `/api/portal/storage-servers/{id}/packages` | GET | `gateway:use` + storage read gate | The catalog `{packages, can_manage, status}` of a storage server; a viewer (storage-access provision) reads it too. [Storage catalog, uploads and Hugging Face import](#storage-catalog-uploads-and-hugging-face-import) |
| `/api/portal/storage-servers/{id}/packages/{pkg}` | DELETE | `gateway:use` + storage right | Remove a package; answers the delete job (`200`). `404 storage.package_not_found`, `409 storage.package_busy` |
| `/api/portal/storage-servers/{id}/jobs` | GET | `gateway:use` + storage right | The server's storage-side jobs newest first (those whose source it is: uploads, imports, package deletes and the copies it serves; a copy onto a dual-role server is listed only by its `servers/{id}/storage-jobs`), `{"data":[…]}`; query `active=1` (queued and running only) and `limit` (default 50, at most 500, else `400 storage.invalid_limit`); a running job carries `progress` |
| `/api/portal/storage-jobs/{job}/cancel` | POST | `gateway:use` + storage right on the job's server (a copy: the source's storage manager, or `authorizeServer` on the target) | Cancel a queued or running job; `204`, `409 storage.job_finished` |
| `/api/portal/storage-servers/{id}/packages/{pkg}/copy-targets` | GET | `gateway:use` + storage read gate | The copy targets of every AI server the caller manages (`native`, plus `wsl:<distro>` per WSL install root of an agent declaring `install_wsl_targets`) with whether the package can be copied onto each: `{"data":[{server_id, name, target, target_label, platform, platform_warning, eligible, reason?, fits?, free_bytes?, required_bytes?, distro_stopped?}]}` ([Storage Servers §16.1](../cross-cutting/storage-servers.md#161-creating-copies)). `404`, `409 storage.package_not_ready` |
| `/api/portal/storage-servers/{id}/packages/{pkg}/copies` | POST | `gateway:use` + storage read gate, and `authorizeServer` per target | Queue a copy per target: body `{"targets":[{server_id, target}]}` (`target` `native`, also when empty, or `wsl:<distro>`) or the older `{"target_server_ids":[…]}` (native), 1 to 32 after collapsing repeats; answers `200 {"data":[{target_server_id, target, job?, error_code?}]}`. `400 storage.copy_invalid` (also both fields at once), `404`, `409 storage.package_not_ready` |
| `/api/portal/servers/{id}/storage-jobs` | GET | `gateway:use` + `authorizeServer` | The copy jobs onto an AI server, newest first, `{"data":[…]}`; `active=1` and `limit` as for the storage list; a job whose source catalog the caller cannot see is reduced; a finished scripted copy carries its `script_log` |
| `/api/portal/servers/{id}/installed-packages` | GET | `gateway:use` + `authorizeServer` | The packages the AI server's agent reports as installed: `{supported, allow_installed_binaries, packages}`, each package with its `target` and, for a snapshot package, the display-only witness (`snapshot_digest`, `install_snapshot_digest`, `verification`, `state_changed`) ([Storage Servers §19](../cross-cutting/storage-servers.md#19-installed-packages-and-their-deletion)) |
| `/api/portal/servers/{id}/installed-packages/{installJobId}` | DELETE | `gateway:use` + `authorizeServer`; the agent must declare `runtime_installed_binaries` and `storage_target` | Delete an installed package through the agent's ledger; `202` with the running `delete_installed` job. `404 storage.installed_package_not_found`, `409 storage.installed_packages_unsupported` |
| `/api/portal/storage-servers/{id}/uploads` | POST | `gateway:use` + storage right | Start a chunked upload; `201 {job_id, package_id, chunk_bytes, files}` |
| `/api/portal/storage-servers/{id}/uploads/{job}` | GET | `gateway:use` + storage right | The agent's upload status (`no-store`), relayed from the listener |
| `/api/portal/storage-servers/{id}/uploads/{job}/files/{index}` | PUT | `gateway:use` + storage right | Relay one chunk (`?offset=N`, a `Content-Length` of at most 8 MiB) to the storage listener; `{received_bytes, complete}` |
| `/api/portal/storage-servers/{id}/hf/listings` | POST | `gateway:use` + storage right | Ask the storage server to list a Hugging Face repository; `201`, the listing |
| `/api/portal/storage-servers/{id}/hf/listings/{rid}` | GET | `gateway:use` + storage right | Poll a listing (`no-store`); `410 storage.hf_listing_expired` once gone |
| `/api/portal/storage-servers/{id}/hf/imports` | POST | `gateway:use` + storage right | Import chosen files of a ready listing as a model; `201`, the job |
| `/api/portal/mirror/types` | GET | `gateway:use` + mirror read gate (system scope or a manager of a storage server) | The source types the storage servers report (the highest `adapter_version` per type): `{"data":[{type, adapter_version, tool, config_fields, target_fields, presets, primary?, unverified?, own_port?}]}` (today `pypi`, `huggingface`, `files`, `apt`, `oci`); `primary` marks a type whose profile sources need exactly one primary, `unverified` a type that may store files without a published hash (only `files`), `own_port` a type whose profile sources get a gateway-assigned `port_offset` and a forwarder port of their own on the AI servers (only `oci`); a pypi descriptor of adapter version 1 reads as `primary` ([Storage Mirror §3.2](../cross-cutting/storage-mirror.md#32-source-types-and-the-pypi-adapter)) |
| `/api/portal/mirror/sources` | GET, POST | GET: mirror read gate; POST: `gateway:use`, system scope in the service | List the sources `{"data":[…]}` with the servers serving each (only the servers the caller may view, [Storage Mirror §12](../cross-cutting/storage-mirror.md#12-rights-and-the-portal)); create one (`201`, the source DTO), validated against the reported type descriptor (an `apt` `base_url` must not hold a comma, since the setup command joins `NAME=URL` pairs with commas); a redirect host is a bare host name or `*.<domain>` with a domain of at least two labels |
| `/api/portal/mirror/sources/{id}` | PUT, DELETE | `gateway:use`, system scope in the service | Replace a source (`200`; the profiles holding it are checked again: `400 mirror.profile_conflict` naming the profile when one would break a profile rule, or when the type changes between one with `own_port` and one without; the profiles' port offsets are written after the source, so a failure there is a partial write whose documents are still published); delete it (`204`; `409 mirror.source_in_use` while a profile or storage server uses it) |
| `/api/portal/mirror/profiles` | GET, POST | GET: mirror read gate; POST: `gateway:use`, system scope in the service | List the profiles `{"data":[…]}` with their sources, prefill list and assigned servers; create one (`201`). Exactly one `primary` source per type whose descriptor sets `primary`. A prefill entry `{type, spec}`: a `pypi` spec is one requirement line; a `huggingface` spec the JSON object `{repo, repo_type, revision, include, exclude}` (`repo_type` `model` or `dataset`, default `model`; `revision` default `main`; 1 to 32 include and at most 32 exclude patterns of 1 to 200 bytes without a comma); a `files` spec `{url, sha256?}` (an absolute `https` URL of at most 2048 bytes without userinfo, query or fragment, below the `base_url` of one of the profile's `files` sources; 64 hex digits); an `apt` spec a package name, optionally `=version`, of at most 200 bytes; an `oci` spec an image reference `[registry/]name[:tag|@sha256:digest]` whose registry one of the profile's `oci` sources covers (Docker Hub's spellings a source with `library_prefix` `true`, any other registry one whose `base_url` host equals it). JSON specs may be formatted; they are stored as canonical compact JSON (keys in that order, defaults filled in), at most 4 KiB each ([Storage Mirror §9](../cross-cutting/storage-mirror.md#9-prefill)). A profile holds at most 16 `apt` and 16 `oci` sources and at most one `oci` source with `library_prefix` `true` (`400 mirror.profile_conflict`). A request carries no port offset: each source of a type with `own_port` gets a `port_offset` in the profile DTO, kept across writes, the lowest free one for a new source |
| `/api/portal/mirror/profiles/{id}` | PUT, DELETE | `gateway:use`, system scope in the service | Replace a profile (`200`; a changed prefill list, target or source set supersedes the active run and starts a `list_changed`, `target_changed` or `sources_changed` one); delete it (`204`; `409 mirror.profile_in_use` while assigned) |
| `/api/portal/mirror/profiles/{id}/prefill-runs` | GET, POST | GET: mirror read gate; POST: system scope or a manager of a storage server serving one of the profile's sources | The last 20 runs `{"data":[…]}` with results and fills; start a run (`202`, the run DTO; `409 mirror.prefill_running`, `409 mirror.no_resolver`) ([Storage Mirror §9](../cross-cutting/storage-mirror.md#9-prefill)) |
| `/api/portal/storage-servers/{id}/mirror` | GET, PUT | GET: storage read gate (`can_manage` in the body); PUT: `gateway:use`, system scope in the service | A storage server's mirror settings and agent state (`credential_env` names only for a manager); replace them (`200`; `409 mirror.not_storage_server`; a `credential_env` outside `OP_MIRROR_CRED_` is `400 mirror.config_invalid`) |
| `/api/portal/storage-servers/{id}/mirror/cache-deletes` | POST | `gateway:use` + storage manage right | Delete cached entries `{source, prefix, exact?}`: everything whose key starts with `prefix`, or with `exact: true` the one entry whose key is `prefix` (a non-empty prefix); `202`, the delete DTO with `exact` (`400 mirror.config_invalid` when the agent lacks `mirror_serve` or the server serves no source; `409 mirror.cache_list_unsupported` for an exact delete when the agent is not known to declare `mirror_cache_list`) ([Storage Mirror §3.5](../cross-cutting/storage-mirror.md#35-cache-deletes)) |
| `/api/portal/storage-servers/{id}/mirror/cache-listings` | POST | `gateway:use` + storage read gate (viewers and managers) | Ask the storage server to list a source's cache entries `{source, prefix, after, limit}` (`after` the cursor of the previous page, `limit` 1 to 200, `0` = 100); `202` with a pending listing `{id, state, source, prefix, after, next, error_code, matched, entries}`, `Cache-Control: no-store`. `400 mirror.config_invalid` (an invalid source name, a prefix or cursor over 1024 bytes or not printable text, a limit out of range, an agent that lacks `mirror_serve` or a server that serves no source), `409 mirror.cache_list_unsupported` (an agent not known to declare `mirror_cache_list`), `429 mirror.cache_list_limit` (two requests of the server pending, or no room among the cached listings) ([Storage Mirror §3.8](../cross-cutting/storage-mirror.md#38-cache-listings), [§12](../cross-cutting/storage-mirror.md#12-rights-and-the-portal)) |
| `/api/portal/storage-servers/{id}/mirror/cache-listings/{listing}` | GET | `gateway:use` + storage read gate | A listing: `state` `pending`, `ready` (with `entries` `[{key, size, kind, origin, fetched_at, last_access, unverified}]` -- `kind` and `origin` the known values or another token a newer agent reports, an entry the gateway cannot show left out -- `next`, empty on the last page, and `matched`, every matching entry) or `failed` (`error_code`, such as `mirror.bad_response`); `Cache-Control: no-store`; `404 mirror.cache_list_expired` for an unknown or expired listing or one of another server. A listing stays readable for 2 minutes |
| `/api/portal/servers/{id}/mirror` | GET, PUT | GET: server view right; PUT: `gateway:use`, system scope in the service | An AI server's profile, container access, client state (the agent's `mirror_client` block, with `oci_base_port` and per source its own `port` and `code`, `mirror.port_unavailable`), `mirror-setup` commands `setup_commands [{target, command, apt_toggles, docker_restart}]` (`apt_toggles` when the command carries `--apt`, `docker_restart` when it carries `--docker`) and `oci_routes [{source, port, registry, docker_hub}]` (`port` `0` without an agent declaring `mirror_oci_ports` or for an unusable port, [Storage Mirror §8](../cross-cutting/storage-mirror.md#8-system-setup-mirror-setup)); assign or unassign a profile and set container access (`200`; `409 mirror.not_ai_server`) |
| `/api/portal/servers/{id}/mirror/rotate-key` | POST | `gateway:use`, system scope in the service | Rotate every mirror key the server holds; `204` (`404 mirror.not_found` when it holds none) ([Storage Mirror §4](../cross-cutting/storage-mirror.md#4-keys-and-scopes)) |
| `/api/portal/servers/{id}/perf` | GET | `gateway:use` + server view right | The decimated telemetry history of a server. Each point carries `disks`, always an array: `{volume, dirs, total_bytes, free_bytes, read_bytes?, write_bytes?}` per volume (counters cumulative, omitted when the agent could not attribute a device); an older sample or an agent without directories reads `[]` ([Telemetry §8.2.9](../cross-cutting/telemetry-usage-observability.md#829-disk-telemetry)) |
| `/api/portal/servers/{id}/roles` | PUT | `gateway:use` + server infrastructure right | `{"roles":[…]}` replaces the server's roles and answers the server DTO. The caller needs the right of every role the server carries (404 when none, `403 server.role_right_missing` when only some). `409 server.role_in_use` when `ai` is removed while the server still has applications, or `storage` while the server is the source of a queued or running storage job; `400 server.roles_empty` / `server.role_unknown`. `POST /api/portal/servers` accepts the same optional `roles` (default `["ai"]`) ([ADR-131](../09-architecture-decisions.md#adr-131--server-roles-and-the-per-role-infrastructure-rule)) |
| `/api/portal/applications/{id}` | GET/PATCH/DELETE | `gateway:use` + ownership | Application (inference backend) CRUD |
| `/api/portal/mappings/{id}` | PATCH/DELETE | `gateway:use` + ownership | Model-mapping CRUD. The mapping DTO — here and on the create/list responses — carries `capabilities` in exactly the shape the model-servers rows use (`capability`, `verdict` `"yes"`/`"no"` only, `source`, `checked_at`), alphabetical and **always an array, never `null`**; an absent entry is UNKNOWN, which is the one thing the folded `is_mtp`/`vision_capable` booleans beside it cannot express (both fold a `"no"` row and a missing row to `false`). PATCH and POST both accept `capability_verdicts`, a map keyed by capability name and the authoritative per-capability field: `"yes"`/`"no"` writes a `manual` row when it differs from the STORED row (a missing row counts as different, which is what makes unknown → `"no"` a real transition rather than a silent no-op); `""` DELETES the row, returning the capability to unknown — the only way back out of a `manual` verdict, which outranks every probe and the vision benchmark for as long as it stands; an absent key states nothing, so a save made for an unrelated reason cannot touch a capability. It rides on this PATCH rather than on a DELETE of its own because the mapping form seeds once and never re-syncs, so a reset applied separately would be undone by the operator's next unrelated edit; the response is therefore post-write truth. The `is_mtp`/`vision_capable` booleans beside it are the LEGACY compatibility path and are compared against the two-state fold instead, so an unconditional `vision_capable: false` from a client that submits every field on every save writes nothing — which is deliberate, and is why they cannot state a negative or reach unknown. Any capability name may be RESET (the vocabulary is open) and names are trimmed; the one narrowing is keyed on the (name, verdict) PAIR rather than the name: `live_progress: "no"` and either verdict on `speculation_observed` may not be STATED, because a `manual` row outranks every probe permanently and a manual `live_progress: "no"` would silently disable the operator's own `responses_live_timings_enabled` switch on a different endpoint, with no way to repair it from the mapping form. `live_progress: "yes"` stays accepted on purpose — it is the only opt-in a `llama_swap`/`litellm`/`tgi`/`custom` mapping ever had for an exact mid-stream count on `/v1/chat/completions`, where the same verdict is read in both directions. Five rejections are `400`s: a blank name (`mapping.capability_name_required`), a value outside `"yes"`/`"no"`/`""` (`mapping.capability_verdict_invalid`, so a typo is refused rather than read as a reset), a reserved (name, verdict) pair (`mapping.capability_reserved` — the RESET `""` is never refused, so a row stored by an older build stays correctable), stating a capability whose `is_mtp`/`vision_capable` boolean the same request also sends (`mapping.capability_conflict`), and two keys that name the same capability once trimmed (`mapping.capability_duplicate` — the same conflict in another shape, refused rather than resolved, because both intents would reach one last-write-wins upsert and the verdict that landed would follow Go's map iteration order). Unlike the capability upsert on this path, which is best-effort, a failing delete fails the request. PATCH and POST also accept `reasoning` (`{"mode":"auto"|"levels"|"none","levels":[...],"default":"..."}`, OpenAPI `MappingReasoningInput`): `levels` stores the levels and default as a `manual` row that the llama.cpp `/props` probe never overwrites, `none` stores a `manual` row with empty levels (explicit "kein Reasoning"), and `auto` deletes the row so the probe's value or unknown applies again; absent leaves the row alone. `auto` is accepted on every mapping, so a stale row can always be cleared; `levels` and `none` only where the mapping's effective kind (`routing.EffectiveMappingKind`: the application type, or a `server_agent` mapping's effective runtime spec type) is `llama_cpp`, `vllm`, `llama_swap` or `strata`, otherwise `400 mapping.reasoning_unsupported_kind`; levels that are not canonical, unique and in canonical order, a default outside them, `off` alone, mode `levels` without levels and an unknown mode are `400 mapping.reasoning_invalid` with a German message for display. On PATCH a failing reasoning write fails the request; on POST it is best-effort like the capability rows. The DTO carries the stored row as `reasoning` (`levels`, `default`, `source` `manual`/`llama_cpp_props`, `checked_at`), omitted when there is none; a Strata mapping (application type or runtime spec type `strata`) without a row instead carries its built-in setting (`levels` `off`, `low`, `medium`, `high`, `default` `""`, `source` `builtin`, no `checked_at`), which is read-only and never stored. The DTO also carries `images_only`: `true` when the mapping's effective flavors — the spec's for an agent-launched child with a spec, the application's otherwise — name `openai_images` and neither text flavor, the rule the benchmark starters refuse on (below). It carries `audio_only` beside it, the speech twin: `true` when the effective flavors name `openai_audio` and neither text flavor (a list naming both non-text flavors sets both markers), and `decisions_only`, the System One twin: `true` when the effective flavors name `decisions` and neither `openai` nor `anthropic` (a decision model is not a chat model: it is kept out of the chat listings, the benchmarks and the probes; [Compatibility & Inference §3.9](../cross-cutting/compatibility-and-inference.md#39-system-one-decisions)). All three are always sent, never omitted, from the same single spec read. Each costs no read of its own: one `RuntimeSpecsByApplication` read on a `server_agent` application's list and one spec read on the create and update returns serve both; a failed read gives `false` for both and a warning log, because the markers are advisory and the starters' own check fails closed. `capability_verdicts.image_edit` is the operator's **edit opt-out**: edit capability is derived from `image: yes` ([ADR-057](../09-architecture-decisions.md#adr-057--image-edit-a-derived-image_edit-capability-a-multipart-passthrough-and-the-attached-image-as-the-edit-affordance)), so `"no"` removes it for that mapping while generation keeps working, `""` returns it to derived, and `"yes"` is stored but inert (it cannot grant what `image` does not); `(image_edit, no)` is **not** a reserved pair (it is the opt-out), `(image, no)` still is, and so are `(speech, no)`, `(transcription, no)`, `(transcription_streaming, no)`, `(speech_streaming, no)`, `(speech_clone, no)` and `(decision, no)` (`reservedManualVerdicts[speech][no]`, `[transcription][no]`, `[transcription_streaming][no]`, `[speech_streaming][no]`, `[speech_clone][no]` and `[decision][no]`: a manual `no` would outrank the probe entitled to write it; the `yes` direction of each is writable). The portal's mapping form offers exactly that: unknown and yes for each, with a stored `no` shown disabled and never sent, since the form submits only a control that moved. For `speech_streaming`, `transcription_streaming` and `speech_clone` the manual `yes` is the only writer on an engine the audio.cpp probe does not reach (`sglang_omni` has no capability probe, [ADR-103](../09-architecture-decisions.md#adr-103--sglang-and-sglang-omni-runtime-spec-types-duration-fallbacks-for-non-audiocpp-audio-and-inline-only-media-for-sglang-omni)); a `speech_clone` yes does not enable cloning, it marks a model that needs a reference voice and so hides it from the portal chat's speech picker. The form also offers unknown and yes for `speech_voice_design`, which no probe writes and whose `no` is not reserved: its yes marks a model that takes a natural-language voice description in `instructions` (voice design, ADR-103). `transcription_streaming` is the mode-derived verdict streaming transcription keys on (`yes` = the model is `mode=streaming`, `no` = offline, absent = unknown; ASR models only), written by the same two producers — the gateway health loop for a static `audio_cpp` app, and the agent (0.9.2) for an agent-launched child — as the other audio verdicts ([ADR-065](../09-architecture-decisions.md#adr-065--streaming-transcription-the-gateway-relays-the-sse-for-a-streaming-model-gated-by-a-transcription_streaming-verdict-with-a-retry-buffered-on-500-safety-net-bills-the-streamed-call-from-the-wav-header-and-the-portal-chat-run-streams-the-transcript)); `speech_clone` is the task-derived refinement the chat picker excludes a voice-clone model on (`yes` = `clon`, `no` = `tts`, absent = unknown; speech models only), written by those same two producers (the agent since 0.10.1, issue #252, [ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs)); and an agent cannot report `image_edit` or `decision` at all (both are on the ingest's reserved agent names; `decision` is written by the gateway's own System One probe, [Compatibility & Inference §3.9](../cross-cutting/compatibility-and-inference.md#39-system-one-decisions)). It also carries `decisions_route` (always present): the route `POST /v1/decisions` takes for this mapping, advisory and computed from the saved row by `routing.EffectiveDecisionsRoute` over its effective flavors, effective `decisions_mode` and the two verdict rows: `""` when the effective flavors do not list `decisions` or the effective mode needs a verdict the mapping lacks, `"disabled"`, `"translate"` or `"passthrough"`. `systemone_route` (always present, [ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373)) is its twin for `POST /v1/systemone`, computed by `routing.EffectiveSystemOneRoute` over the effective flavors, the effective `systemone_mode` and the same two verdict rows, with the same values (`""` when the flavors do not list `decisions` or no route exists). `(decision_openai, no)` is reserved from manual edits like `(decision, no)` (the probe alone states it), a `manual` row named `any_decision` is refused (`mapping.capability_reserved`; it is derived, never a row name), and an agent cannot report `decision_openai` either ([Compatibility & Inference §3.10](../cross-cutting/compatibility-and-inference.md#310-openai-decisions)). The DTO carries the audio benchmark's metrics (#340) beside the text ones, always present: `audio_rate_x` (× real time), `audio_ttfa_ms` (time to first audio or text), `audio_realtime_concurrency` with `audio_concurrency_limit` (`performance`, `resources`, `cap`, or `""` for none) and the read-only `audio_metrics_updated_at` (`null` = never written). The PATCH edits the first four like the text metrics: a present key is the operator's value, written with manual provenance whatever `metrics_locked` says, and the lock then keeps the benchmark from overwriting it. The count and its limit are **one pair** (`applyAudioMetrics`, `internal/portal/service_applications.go`): a count needs one of the three limits beside it (a measured `0` is a result), a limit needs a count of `0` to `2147483647` (the `integer` column's range), and `audio_concurrency_limit: ""` sent alone (or with a count of `0`) clears both. A metric value no measurement could yield, or no column could hold, answers `400 mapping.metric_invalid` — a negative text metric or an integer one (`load_time_ms`, `context_size`, `max_concurrency`, `recommended_concurrency`) above `2147483647`, and since #340 on the PATCH a negative or non-finite `audio_rate_x`, a negative `audio_ttfa_ms`, a count without a limit or above `2147483647`, a limit other than the three or `""`, a limit without a count, or `""` beside a non-zero count; and the audio benchmark's metrics on a full mapping row (`routing.ErrAudioMetricsInvalid`: a negative or non-finite `audio_rate_x`, a negative `audio_ttfa_ms` or `load_time_ms`, an `audio_realtime_concurrency` without the `audio_concurrency_limit` it was measured with, a limit other than `performance`/`resources`/`cap`), checked by every store driver before it writes the row Create and update accept `reasoning: {mode: auto|levels|none, levels, default}` and the DTO returns the stored reasoning row with its source and `checked_at` ([Reasoning levels](#reasoning-levels)). |
| `/api/portal/agent-binaries`, `/agent-binaries/{...}` | GET | `gateway:use` | List / download ServerAgent release binaries for manual install |
| `/api/portal/connect-binaries`, `/connect-binaries/{...}` | GET | `gateway:use` | List / download gateway-connect release binaries and `gateway-connect.json` (`config`; gateway URL only, no token; 409 `connect.gateway_url_unavailable` without a usable URL). The list is 200 with `binaries: []` when not built |

#### Live transcription: the bearer endpoint, the ticket and the WebSocket

Live transcription ([ADR-072](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input), [ADR-073](../09-architecture-decisions.md#adr-073--portal-live-transcription-loops-back-through-the-public-v1audiotranscriptionslive-one-canonical-relay-that-resolves-admits-guards-and-bills-once), issue #266) has **two client surfaces over one relay**:

- **`POST /v1/audio/transcriptions/live`** (the row in §1) is for programmatic clients: bearer auth, raw PCM up as a chunked
  body, SSE down, the parameters in the query. It is the **canonical relay**: it resolves the model, spends the one
  admission, holds the per-route session slot and records the usage row.
- **`/api/portal/model-transcription-streaming`, `/api/portal/transcription-live-ticket` and
  `/api/portal/transcription-live`** (the rows above) are the portal composer's. The browser asks the gate whether to offer
  "live", POSTs for a ticket (so the routing decision and the audio parameters are made under the portal's session + CSRF,
  without spending the admission), then opens a WebSocket that presents it. The WebSocket handler **loops back**, over the
  internal trusted-loopback pair, to `/v1/audio/transcriptions/live`: a portal session is one more client of the public
  endpoint, so its admission, slot and usage row are there, attributed to the loopback user.

**The bearer exchange** is one HTTP/1.1 request whose body and response are open at the same time (the same shape as audio.cpp's own
`/live`):

```
POST /v1/audio/transcriptions/live?model=my-asr&sample_rate=16000&channels=1&sample_format=s16le&language=de HTTP/1.1
Host: gateway.example
Authorization: Bearer <token>
Transfer-Encoding: chunked
Content-Type: application/octet-stream

<chunk: raw s16le PCM> <chunk: raw s16le PCM> ... 0<CRLF><CRLF>     <- the terminating chunk ends the session

HTTP/1.1 200 OK                       <- headers are flushed first, so the client may start sending audio
Content-Type: text/event-stream

data: {"type":"transcript.text.delta","delta":"hello "}
data: {"type":"transcript.text.partial","text":"hello wor"}     <- a revisable-hypothesis model: REPLACE the transcript
data: {"type":"transcript.text.done","text":"hello world"}      <- after the terminating chunk
data: [DONE]
```

Closing the connection without the terminating chunk is a **truncated** session: the upstream body is aborted, no
`transcript.text.done` follows and the usage row is a loud zero. A proxy in front must not buffer the request body.

**The portal exchange:**

```js
// 0. gate: offer "live" only when this is true (every "no" is { streaming: false })
const { streaming } = await (await fetch('/api/portal/model-transcription-streaming?name=my-asr')).json();
// 1. ticket (session cookie + X-OP-CSRF)
const { ticket } = await (await fetch('/api/portal/transcription-live-ticket', {
  method: 'POST',
  headers: { 'Content-Type': 'application/json', 'X-OP-CSRF': '1' },
  body: JSON.stringify({ model: 'my-asr', sample_rate: 16000, channels: 1, sample_format: 's16le' }),
})).json();
// 2. upgrade: the ticket rides the subprotocol list, never the URL
const ws = new WebSocket(`wss://gateway.example/api/portal/transcription-live`, ['op-live-transcription', ticket]);
ws.binaryType = 'arraybuffer';
// 3. send PCM as binary frames (<= 1 MiB each), then the explicit end-of-input
ws.send(pcmChunk);                       // ArrayBuffer of s16le samples
ws.send(JSON.stringify({ type: 'end' })); // NOT ws.close(): a close without 'end' is a truncated session
```

| Message | Direction | Shape | Client action |
|---|---|---|---|
| PCM | up | binary frame, raw interleaved samples in the ticket's format | counted by the gateway as payload bytes only |
| `end` | up | text `{"type":"end"}` | the explicit end-of-input: the loopback body ends with a terminating chunk, audio.cpp emits `transcript.text.done` and `[DONE]`, and the session bills |
| `delta` | down | `{"type":"delta","text":"..."}` | **append** `text` |
| `partial` | down | `{"type":"partial","text":"..."}` | **replace** the provisional transcript with `text` (a revisable-hypothesis model) |
| `done` | down | `{"type":"done","text":"..."}` | the final transcript (an empty `text` means keep what you have); audio.cpp sends **one** terminal `done` after end-of-input, not per utterance ([verified live](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input)), so a `done` here is the last transcript message |
| `error` | down | `{"type":"error","message":"...","code":"..."}` | terminal: an upstream error event, an unreachable or non-2xx upstream, or a refusal by the `/v1` loopback (an admission denial, a busy route); `code` carries the loopback's error code when it parsed one (a busy slot and the unsupported family map to a specific composer message, other codes to a generic sentence) |

**Refusals.** The ticket POST's refusals are listed in its row above and in the table below; they are plain HTTP responses.
The upgrade's own are an HTTP `401` (no valid ticket, no upgrade) and `403` (cross-origin). Once upgraded, **a
refusal by the `/v1` loopback** (a rate, quota or budget denial, `transcription.live_busy`, anything non-2xx after the
ticket was minted) is delivered as one `error` message — carrying the loopback's `code` and `message` from a bounded
read of its body — and the socket then closes; the `StatusTryAgainLater` (1013)
close of phase 1 is **no longer sent**, and an oversized frame closes the socket `1009`. The bearer endpoint answers the
same refusals as plain HTTP statuses before any PCM moves (§1's row).

| Code | Status | Raised by |
|---|---|---|
| `model.name_required` | 400 | the ticket request, or the gate's `name`, is blank (the voices and speech-streaming gates answer the same code) |
| `request.invalid_json` | 400 | the ticket request body is not JSON |
| `transcription.model_required` | 400 | the bearer endpoint's `model` query parameter is blank |
| `transcription.live_params_invalid` | 400 | `sample_rate`, `channels`, `sample_format` or `language` outside the accepted set, on **either** transport (phase 1 namespaced it under `portal.`; the shared gate's codes are surface-neutral now) |
| `transcription.live_not_streaming` | 409 | the model's mapping has no stored `transcription_streaming = yes` verdict (either transport) |
| `transcription.live_agent_unsupported` | 409 | the model is agent-launched and its agent has not declared `fullduplex_proxy` (an agent older than 0.12.0, or one that has not reported since the gateway restarted or the agent was upgraded), on either transport |
| `transcription.live_busy` | 503 | the bearer endpoint: the route already has an active live session (one per model); transient, no usage row |
| `portal.live_transcription_ticket_failed` | 500 | the ticket could not be minted (portal-only: the bearer endpoint mints none) |
| `model.transcription_streaming_failed` | 500 | the gate's store read failed (never reported as `streaming: false`) |
| `auth.csrf_required` / `auth.insufficient_scope` | 403 | a session cookie without `X-OP-CSRF` on the ticket POST / a principal without the scope |
| `routing.no_model_route` / `routing.model_not_capable` | 404 | the buffered transcription's own routing refusals, unchanged |
| `model.not_allowed` / `server_override.forbidden` | 403 | the shared gate: the effective model is outside a service account's allowlist / the token's server override is forbidden |
| `limit.rate_limited` (with `Retry-After`) / `limit.request_quota_exceeded` / `limit.token_quota_exceeded` (both quota codes with `X-Should-Retry: false`) | 429 | the shared preflight's **one** rate or quota admission, spent at **`/v1/audio/transcriptions/live`** (not at the ticket) |
| `limit.cost_budget_exceeded` | 402, with `X-Should-Retry: false` | the shared preflight's cost budget, at `/v1/audio/transcriptions/live` |
| `routing.no_healthy_host` / `routing.admission_queue_timeout` / `routing.admission_queue_full` | 503 | the resolve: every candidate gated, or the admission queue timed out or is full (the ticket's resolve and `/v1`'s) |

**What the ticket's holder can and cannot do.** The ticket is redeemed **once**, within about 30 seconds, on the
process that minted it; it names no model, route or rate the client could alter (they are the ticket's), and the
handler reads no cookie: the ticket is bound to the **principal** by its encrypted `UserID` claim, which the
loopback replays, and the browser `Origin` is checked by the upgrade independently of it. A ticket does **not** spend the
admission: minting many tickets costs the caller nothing against its rate or quota, and a ticket that is never redeemed
is never billed. The upstream exchange begins as soon as the loopback is dispatched (the gateway's chunked upstream
request sends its headers up front, and the first PCM frame follows immediately in the real microphone flow); a refusal or
non-2xx from the agent or the child then reaches the browser promptly as an `error` message.

#### Voice Chat: the ticket and the orchestration WebSocket

Voice Chat ([ADR-078](../09-architecture-decisions.md#adr-078--voice-chat-one-orchestration-websocket-composes-the-three-v1-cores-as-a-server-side-state-machine-with-a-pause-tolerant-continuation-window-a-deferred-commit-and-a-playout-aware-half-duplex-gate), [Runtime View §6.1.6](../06-runtime-view.md#616-voice-chat-browser-websocket-per-chunk-live-asr-speculative-llm-deferred-commit-streamed-tts), issue #312) is the portal's hands-free spoken conversation. It is **portal-only**: there is no bearer API for the orchestration, and the three `/v1` cores it composes over loopback (the live ASR relay, chat completions, streaming speech) keep their own public APIs and do their own admission and billing. It is two routes, the ticket and the WebSocket, the twins of the live-transcription pair above, plus one side route for the replay of a section whose audio was removed, `POST /api/portal/voice-chat-synth` (issue #324, [below](#voice-chat-re-synthesizing-one-section-on-replay)):

```js
// 1. ticket (session cookie + X-OP-CSRF): runs the co-load gate, so it can take a while on a cold start
const { ticket } = await (await fetch('/api/portal/voice-chat-ticket', {
  method: 'POST',
  headers: { 'Content-Type': 'application/json', 'X-OP-CSRF': '1' },
  body: JSON.stringify({ chat_id: chatId, asr_model: 'my-asr', llm_model: 'my-llm', tts_model: 'my-tts', voice: 'alba' }),
})).json();
// 2. upgrade: the ticket rides the subprotocol list, never the URL
const ws = new WebSocket('wss://gateway.example/api/portal/voice-chat', ['op-voice-chat', ticket]);
ws.binaryType = 'arraybuffer';
// 3. stream the microphone as binary PCM (16 kHz mono s16le, about 100 ms per frame) for as long as the session lasts:
//    the gateway discards it while the answer is spoken. Send the text controls below as JSON.
ws.send(pcmBatch);
ws.send(JSON.stringify({ type: 'playback_done', played_through: chunksReceived })); // when the player has drained the answer; played_through (optional) counts the audio chunks received this turn
ws.send(JSON.stringify({ type: 'pause' }));  // while the answer is being heard: holds the gateway's drain, so the mic stays shut
ws.send(JSON.stringify({ type: 'resume' })); // continues it
ws.send(JSON.stringify({ type: 'stop' }));   // stop speaking: back to listening, the mic opens
ws.send(JSON.stringify({ type: 'mic_mute' }));   // the user muted the microphone (send no PCM while it is): the gateway keeps its ASR loopback alive on silence of its own and ignores what it recognizes
ws.send(JSON.stringify({ type: 'mic_unmute' })); // the microphone is live again
```

| Message | Direction | Shape | Meaning |
|---|---|---|---|
| PCM | up | binary frame, raw `s16le` mono 16 kHz (the ticket's fixed shape, never the client's choice), about 100 ms each, at most 1 MiB (a larger frame closes the socket `1009`) | piped to the turn's ASR relay **only while the gateway's mic gate is open** (`listening`, and `thinking` until the continuation window closes); discarded in `idle`, `speaking`, `draining` and while a chunk is being finalized. A client may also send none, but then it should say so with `mic_mute` below (the portal's own microphone mute sends no PCM and that control): a client that merely goes quiet leaves an open ASR relay with no data, which the upstream's request-body idle timeout (about 30 s) can abort, ending the turn with `transcription.stream_error` |
| `push_start` | up | `{"type":"push_start"}` | push-to-talk: starts listening from `idle` (what is left after a failed turn); ignored in every other state, so it can never open the gate during the answer |
| `push_end` | up | `{"type":"push_end"}` | push-to-talk release: ends the current voiced chunk now (bypassing the minimum-utterance guard); only while `listening` with a voiced chunk in flight |
| `cancel` | up | `{"type":"cancel"}` | the user's immediate stop: abandons the in-flight turn and returns the session to `listening` from **any** state, including `speaking` and `draining`, which re-opens the mic at once (a client stops its own playback before sending it). The speculative run is cancelled and the pending text dropped; nothing is persisted **before the commit**: a `cancel` while the answer is still being synthesized stores nothing, but one in `draining` (which follows the commit) leaves the committed turn in place. `stop` below is the narrower control for the answer's playout |
| `playback_done` | up | `{"type":"playback_done"}` or `{"type":"playback_done","played_through":3}` | the client's player has played the answer out. The optional integer `played_through` is the count of `audio_delta` frames the client has received for the turn (all sections together) (additive: a client that omits it, or sends `null`, is served as before). The server honors the signal as the end of audio only when `played_through` is at least the number of `audio_delta` frames it relayed; a smaller count is a stale mid-stream gap signal and is ignored, so the drain keeps waiting (for the genuine signal, or the 30 s ceiling) with the mic still gated. It lets the server end `draining`, but the server stays authoritative: an early signal is clamped up to the relayed audio's own duration, a later one extends the drain up to the 30 s ceiling, and none at all leaves the ceiling (which never cuts below the audio's own duration). The server **remembers** the signal whenever it arrives, also while still `speaking` (with `<speak>` sections their audio is relayed early, so the player's queue can empty before the commit), and **clears it on every relayed `audio_delta`** (the secondary guard, and the whole mechanism for a signal with no counter): a remembered signal counts only if no audio was relayed after it, so the genuine end-of-audio signal ends the drain at the floor, while a gap between two chunks (the queue emptying when the TTS runs slower than real time) is invalidated by the next chunk, or by its smaller `played_through`, and cannot re-open the mic while audio is still arriving. The floor always clamps, so a too-early or forged signal never re-opens the mic before the audio's real-time duration |
| `pause` | up | `{"type":"pause"}` | phase 3 ([ADR-080](../09-architecture-decisions.md#adr-080--voice-chat-phase-3-several-ordered-spoken-sections-each-its-own-speech-leg-relayed-in-document-order-with-playback-and-microphone-controls-and-a-combined-system-prompt)): the client has paused the answer's playout. Honored only while audio is playing out: in `speaking`, or in `draining` before its wait has ended, and only once a first `audio_delta` has been relayed; ignored in every other state, and a second `pause` is ignored. The gateway freezes its playout drain, so the mic cannot reopen over audio the user has paused: the mic stays gated for as long as the pause lasts, and **the gateway sets no timeout of its own on a pause** (a `resume`, a `stop`, a `cancel` or the end of the session ends it). Nothing is sent back |
| `resume` | up | `{"type":"resume"}` | continues a paused playout: the gateway moves its clock origin forward by the paused interval, so the drain's floor and the 30 s ceiling (both measured from it) extend by exactly that interval and the mic reopens no earlier than it would have without the pause, then re-arms the drain. Ignored when nothing is paused. A player that has nothing queued after a resume will not fire the drain by itself, so the in-tree client then sends `playback_done` (with its counter) after the `resume` |
| `stop` | up | `{"type":"stop"}` | "stop speaking" (phase 3, [ADR-080](../09-architecture-decisions.md#adr-080--voice-chat-phase-3-several-ordered-spoken-sections-each-its-own-speech-leg-relayed-in-document-order-with-playback-and-microphone-controls-and-a-combined-system-prompt)): cut the answer's playout short and reopen the mic. From `speaking` or `draining` the gateway drops the rest of the playout, clears the pending text and returns the session to `listening`; the only reply is the `state` frame (no `answer_reset`, no `audio_done`, so a client that cut the answer short reloads the thread itself). What becomes of the turn is decided by the run's one commit/cancel arbitration: a run that **has not committed** is cancelled and stores nothing (neither the user's utterance nor the answer, as for `cancel`), and a run that **already won its commit** is left to finish it and stores every synthesized section whatever the playback position was. The run is normally still uncommitted while the session is `speaking` (the commit is what starts `draining`), so a `stop` there is in effect a `cancel` of the turn; only a `stop` in `draining` leaves the stored turn in place. Ignored in `idle`, `listening` and `thinking` (use `cancel` to abandon a turn that is still being answered). Unlike `cancel` it is not honored from every state |
| `mic_mute` | up | `{"type":"mic_mute"}` | the user muted the microphone (issue #335, [ADR-078](../09-architecture-decisions.md#adr-078--voice-chat-one-orchestration-websocket-composes-the-three-v1-cores-as-a-server-side-state-machine-with-a-pause-tolerant-continuation-window-a-deferred-commit-and-a-playout-aware-half-duplex-gate)); the client sends no PCM from here on, which the gateway could not otherwise tell from a quiet microphone. Honored in every state and latched until `mic_unmute` (a repeated `mic_mute` is ignored and does not slide the teardown clock below). While muted: **(1)** the ASR's output (partials, finals) is **discarded**, so a model that invents text on silence cannot reach the turn: no `asr_*` frame, no pending text, and in the continuation window no resumed speech that would cancel the speculative answer (bar one exception, below); **(2)** an open ASR relay is fed **keepalive silence generated by the gateway** (a 100 ms frame of zeroed PCM in the ticket's shape every 10 s, through the same drop-oldest queue real PCM uses), so the upstream's idle timeout does not abort it; **(3)** unless `OP_AI_GATEWAY_VOICE_MUTE_TEARDOWN` is `0` (keepalive), the relay is closed with a **clean end-of-input** once the mute has lasted that long (default 10 s), which frees its admission, the route's live slot and the model's pin, and the relay's usage row is billed as for any clean end. A mute that finds no relay open has nothing to keep alive or free (a relay opens only on the next real frame). **A loopback that ends while muted ends quietly:** the mute teardown, the relay closing, a dial that fails or is refused, an ASR `error` event, and the gateway's own stream-idle watchdog cutting a keepalive relay whose ASR answered silence with nothing (a cut has no end-of-input, so it bills the loud zero server-side) are all dropped toward the browser without an `error` frame and without a state change (the one exception is a chunk that is already finalizing when the mute lands: it is a real pre-mute turn, so an ASR `error` for it is still reported, and its clean final is discarded with the rest, so it completes from its last partial, which means an `asr_final` and the answer can follow the mute and its last words can be lost), and the half-built chunk goes with them, so a persistent failure (for example `transcription.live_busy` or `runtime.admission_blocked`) surfaces only when the first real frame after the unmute redials. Nothing is sent back, and the mute never touches the half-duplex gate |
| `mic_unmute` | up | `{"type":"mic_unmute"}` | the microphone is live again: the ASR filter, the keepalive and the teardown timer stop. A relay still open simply carries the next real PCM; one the teardown already ended reopens lazily on the next PCM frame, as after any chunk end; one the teardown is still closing is torn down at once, so the first real frame redials instead of being dropped. Harmless when the microphone was not muted. A mute toggled before the socket is open is not replayed on open: the client sent no PCM, so no relay exists to starve, and its next toggle brings the gateway into line |
| `bye` | up | `{"type":"bye"}` | ends the session cleanly (close handshake `1000`) |
| `state` | down | `{"type":"state","state":"idle"\|"listening"\|"thinking"\|"speaking"\|"draining"}` | the server's state machine, which the portal's listening indicator mirrors. The session opens in `listening`; `idle` is the rest state after a failed turn |
| `asr_partial` | down | `{"type":"asr_partial","text":"..."}` | the **current chunk's** provisional text; **replace** the previous partial. It is **not** the whole turn: across a pause the client shows the finalized chunks so far plus this partial |
| `asr_final` | down | `{"type":"asr_final","text":"..."}` | the finalized text of **one chunk**; append it to the turn's text. No `message_id`: nothing is persisted at a chunk boundary |
| `answer_delta` | down | `{"type":"answer_delta","text":"..."}` | an increment of the answer text; **append**. A preview until the turn commits. The `<speak>` tags of the spoken sections are stripped before the delta is sent ([ADR-079](../09-architecture-decisions.md#adr-079--voice-chat-phase-2-a-spoken-summary-marked-by-a-speak-tag-in-the-stream-is-spoken-concurrently-while-the-detail-streams-under-an-editable-per-thread-voice-prompt-with-a-per-answer-language)), so it never carries markup |
| `answer_done` | down | `{"type":"answer_done"}` | **provisional**, sent before the commit; a later `answer_reset` can still void it. It goes out at the first audio event (which, since issue #339, can itself be a gap-silence frame: any first-chunk wait longer than the 150 ms cadence, a slow first synthesis or a pre-stream retry), so for an answer with `<speak>` sections it can **precede the end of the text** (the first section's audio starts while the rest still streams) and further `answer_delta` frames can follow it; a client keeps appending them |
| `answer_reset` | down | `{"type":"answer_reset"}` | the speculative run was cancelled because the user resumed speaking: discard the answer preview, keep showing the growing transcript |
| `audio_delta` | down | `{"type":"audio_delta","seq":0,"rate":24000,"audio":"<base64 s16le PCM>"}` or, for a later section, `{"type":"audio_delta","seq":57,"section":1,"rate":24000,"audio":"..."}` | a chunk of the spoken answer; `seq` counts from 0 (and is on the wire for chunk 0), `rate` is the sample rate in Hz. **An answer's sections ride ONE stream** (phase 3, [ADR-080](../09-architecture-decisions.md#adr-080--voice-chat-phase-3-several-ordered-spoken-sections-each-its-own-speech-leg-relayed-in-document-order-with-playback-and-microphone-controls-and-a-combined-system-prompt)): the gateway sends section k+1's audio only after section k's, in document order, and numbers one `seq` across all of them, so a client that plays chunks in `seq` order plays the sections back to back, and `seq` never restarts within an answer. The optional integer **`section`** is the index of the spoken section the chunk belongs to and is **attribution only**, which transcript block the audio being received is for; it is omitted when `0` (so a one-section answer's frames are byte-identical to phase 2's), it is the section's launch order, so it can skip when a section's speech failed, and a client must not rely on it for ordering. **A chunk can also be gateway-generated keepalive silence** (issue #339, [ADR-080](../09-architecture-decisions.md#adr-080--voice-chat-phase-3-several-ordered-spoken-sections-each-its-own-speech-leg-relayed-in-document-order-with-playback-and-microphone-controls-and-a-combined-system-prompt)): over a quiet gap in a streamed answer (a speech retry's backoff, a section still waiting for its first chunk, the wait between two sections) the gateway sends a 200 ms frame of zeroed PCM every 150 ms, at the answer's rate, as an ordinary `audio_delta` with the next `seq` and no field of its own, so a client plays it (inaudibly), counts it in `played_through` and re-arms its playing-gap timer on it exactly as for any chunk, and needs no special case; it is never stored or billed. Chunk 0 can itself be silence (a first-chunk wait: a slow first synthesis or a pre-stream retry), and the gateway's playout clock starts at whichever chunk is first. Sent only once the continuation window has closed, so nothing is audible while the mic is open |
| `audio_done` | down | `{"type":"audio_done"}` | the answer's audio is complete **and the turn is committed**: reload the chat thread to show the stored user and assistant turns (no frame carries a message id) |
| `error` | down | `{"type":"error","code":"...","message":"..."}` | a leg of the turn failed: the turn stops and the state returns to `idle` with the session **still open** (no automatic retry of the turn; a speech leg has already retried its own transient pre-stream failures, issue #337; the client re-engages with `push_start`). `code` is the failing core's own stable code (for example `transcription.live_busy`, `limit.rate_limited`, `runtime.admission_blocked`, `provider.unavailable`, `speech.upstream_error`) or a gateway fallback where no core returned one (`transcription.unavailable`, `transcription.stream_error`, `gateway.voice_run_start_failed`, `gateway.voice_run_closed`, `gateway.voice_run_failed`); `message` is diagnostic English and not for display. While the microphone is muted a relay that ends is **not** reported this way (see `mic_mute`) |

A frame that is not JSON, or whose `type` the gateway does not know (including live transcription's `end`), is ignored.
A text control is advice to the state machine, never something a session can be wedged by.

**Refusals.** The ticket POST's refusals are plain HTTP responses; the upgrade's own are `401` (no valid ticket, one body for
every cause so a replay cannot be told from a forgery, no upgrade) and `403` (cross-origin). Once upgraded, a failure of a leg is
the `error` frame above, never a status or a close.

| Code | Status | Raised by |
|---|---|---|
| `model.name_required` | 400 | the ticket request: `asr_model`, `llm_model` or `tts_model` is blank (the message names the field) |
| `request.invalid_json` | 400 | the ticket request body, or the section re-synthesis request body, is not one JSON object of the documented shape |
| `speech.model_required` / `speech.input_required` | 400 | the section re-synthesis request (`POST /api/portal/voice-chat-synth`): a blank `tts_model` / a blank `text`, the speech core's own codes (the model is checked first) |
| `request.body_too_large` | 413 | the section re-synthesis request body is over 256 KiB (one spoken section is a few paragraphs) |
| `portal.voice_chat_asr_unavailable` | 400 | the chosen transcription model cannot take a voice chat: unknown or not reachable by the caller, not transcription-capable, no `transcription_streaming = yes` verdict, behind an agent that has not declared `fullduplex_proxy`, or its child could not be started |
| `portal.voice_chat_llm_unavailable` | 400 | the chosen chat model is unknown, not reachable by the caller, serves no chat (an audio- or images-only target), or its child could not be started |
| `portal.voice_chat_tts_unavailable` | 400 | the chosen speech model is unknown, not reachable by the caller, not speech-capable, has no `speech_streaming = yes` verdict, is a clone model with no named preset voice (not offerable), or its child could not be started. The section re-synthesis request (`POST /api/portal/voice-chat-synth`) is refused with the same code for the first five of these, the gate half of the list: it ensures no child |
| `portal.voice_chat_audio_settings_invalid` | 400 | the chat's stored speech settings (`settings.audio`) do not decode, or their JSON is over 1 KiB: the ticket rides one header line, and a proxy drops one past its limit |
| `voice_chat.no_realtime_model` | 409 | every candidate of the transcription or the speech leg was measured slower than the real-time threshold (`OP_AI_GATEWAY_AUDIO_REALTIME_MIN_FACTOR`, default 1.2×) a conversation needs; an unmeasured model is never refused for it. The message names the leg (`voice chat asr leg: …` / `voice chat tts leg: …`), which is the only part of it the portal reads. A turn whose ASR or TTS request is refused the same way mid-session (a model re-measured slower) gets it as the `error` frame's code with the same leg-naming message ([Routing & Model Selection §10.8](../cross-cutting/routing-and-model-selection.md#108-audio-metrics-in-routing-the-score-term-and-the-real-time-gate)) |
| `portal.voice_chat_coload_failed` | 409 | the three models cannot be held resident together: an agent refused to admit one (`runtime.admission_blocked`), starting one evicted another, residency could not be verified, or the gate outlived `OP_AI_GATEWAY_VOICE_COLOAD_TIMEOUT`. The remedy is the operator's (the co-residency matrix and the GPU VRAM budgets) |
| `portal.voice_chat_ticket_failed` | 500 | the server has no ticket store or portal service, the mint failed, or the token is over 7 KiB (it would not fit a proxy's header line); also the answer for a gate code nobody mapped |
| `portal.chat_not_found` | 404 | a blank, unknown or another user's chat (owner-scoped; checked before any model is started) |
| `auth.csrf_required` / `auth.insufficient_scope` | 403 | a session cookie without `X-OP-CSRF` on the ticket POST or the section re-synthesis POST / a principal without `gateway:use` |

The wording of each `portal.voice_chat_*` response is the endpoint's own, built from the code alone: the cause the gate carried
(an agent's reply, an internal model or server name) is logged and never sent; `voice_chat.no_realtime_model` adds only the
gate's own leg name. The portal maps every one of these six codes, and `voice_chat.no_realtime_model` with a sentence per leg, to a
bilingual user-facing message (the `chatVoiceError*` keys of `i18n.ts`); an unmapped refusal shows a generic sentence with the
code appended, and a failed turn (`error` frame) shows one generic sentence with the core's code. The section re-synthesis control maps no code at all: any failure of that call shows its one inline line (`chatVoiceResynthError`), whatever the code.

**What the ticket's holder can and cannot do.** The ticket is redeemed **once**, within about 30 seconds, on the process that
minted it; it names the three models, the chat, the PCM shape and the speech settings, none of which the client can alter, and
the handler reads no cookie. Minting spends **no** admission and records **no** usage row: each turn's three cores admit and bill
for themselves, as the loopback user ([Telemetry §8.4.1](../cross-cutting/telemetry-usage-observability.md#841-the-usage-event)).

#### Voice Chat: re-synthesizing one section on replay

`POST /api/portal/voice-chat-synth` (issue #324, the deferral [ADR-080](../09-architecture-decisions.md#adr-080--voice-chat-phase-3-several-ordered-spoken-sections-each-its-own-speech-leg-relayed-in-document-order-with-playback-and-microphone-controls-and-a-combined-system-prompt) (d) named) is how the portal gets the audio of one spoken section again. A thread's audio can be gone while its text is not (retention, a manual delete, [ADR-071](../09-architecture-decisions.md#adr-071--audio-answer-lifecycle-a-per-chat-retention-knob-keep-all-keep-the-last-n-or-do-not-store-one-atomic-delete-that-leaves-an-audio_removed-marker-a-lazy-and-a-confirmed-retroactive-prune-a-manual-per-answer-delete-and-live-mute-and-abort-with-no-migration-and-no-agent-bump)); the portal then asks for that one section instead of replaying a blob. It is a plain, session-cookie, CSRF-protected POST and the answer is the clip itself, so there is no WebSocket, no ticket and nothing committed:

```js
// session cookie + X-OP-CSRF; the body names the section's text and the speech settings, never a chat
const res = await fetch('/api/portal/voice-chat-synth', {
  method: 'POST',
  headers: { 'Content-Type': 'application/json', 'X-OP-CSRF': '1' },
  body: JSON.stringify({ text: sectionText, tts_model: 'my-tts', voice: 'alba' }), // language optional
});
const clip = await res.blob(); // 200: audio/wav bytes; a refusal is the JSON error envelope, not audio
```

Its refusals are plain HTTP responses, listed in the table of the Voice Chat section above (`speech.model_required`, `speech.input_required`, `request.invalid_json`, `request.body_too_large`, `portal.voice_chat_tts_unavailable`, `auth.csrf_required`); once the gate has passed, any failure is the speech core's own status and code. The request writes no transcript and no blob, so nothing it does can leave a thread different, and it bills as the speech endpoint does: one `audio_second` row per call, with nothing cached, so replaying the same section twice is two syntheses. The portal sends the thread's current speech model and voice (a section's own are not stored), and shows one generic inline line for any failure.

#### Application `type`, `api_flavors` and `loaded_models_format`

Three vocabularies on `ApplicationDTO`/`CreateApplicationRequest`/
`UpdateApplicationRequest`:

- **`type`**: `ollama` | `vllm` | `llama_cpp` | `llama_swap` | `litellm` |
  `server_agent` | `stable_diffusion_cpp` | `audio_cpp` | `vllm_sr` | `strata`. Anything else is refused as
  `application.type_invalid` (400). `stable_diffusion_cpp` is an external
  stable-diffusion.cpp `sd-server`; its model discovery reads
  `/sdapi/v1/sd-models`, derived from the type, and its backend `timeout_ms`
  default is 600000, like `server_agent`'s. The portal form's other defaults
  for it (`model_sync`, `["openai_images"]`, both endpoint modes `disabled`, …)
  are filled in by the form, not by the API
  ([Routing & Model Selection §1](../cross-cutting/routing-and-model-selection.md#1-data-model)).
  `audio_cpp` is a static, operator-run audio.cpp `audiocpp_server` (no runtime
  spec, so not the agent-launched kind of the same name below); it discovers
  models from the default `/v1/models`, its backend `timeout_ms` default is
  600000, and the gateway's health loop reads that same listing for each model's
  `speech` and `transcription` verdicts. The form fills in `["openai_audio"]`, both endpoint modes
  `disabled`, and the `health_path` mode with the path `/health`, because
  audio.cpp answers `/v1/health` with 404.
  `vllm_sr` is an operator-run vLLM Semantic Router in **Engine** mode (Router mode is not
  supported; no runtime spec, so not the agent-launched kind of the same name below); it
  discovers models from `/v1/systemone/models`, its backend `timeout_ms` default is 600000,
  and `decisions_mode: passthrough` is refused for it (§Decision endpoint modes). The form
  fills in port 8899, `["decisions"]`, both coding-agent endpoint modes `disabled` (`systemone_mode` is `auto`), and the `health_path`
  mode with the path `/v1/systemone/models`, because the router's `/health` is on a
  management port the gateway cannot reach
  ([ADR-099](../09-architecture-decisions.md#adr-099--vllm-semantic-router-an-engine-mode-application-type-and-an-agent-launched-vllm-srun-runtime-spec-type-the-gateway-warns-on-an-unsupported-api_version-and-never-refuses-phase-3-of-373)).
  `strata` is an operator-run Strata (`strata serve` or the desktop app's LAN share; the same
  string as the agent-launched kind below). Its backend `timeout_ms` default is the stock 30000;
  the form fills in port 8080, `["openai","anthropic"]`, both coding-agent modes `passthrough`,
  loaded models `/v1/models` (`openai`) and the `health_path` mode with the path `/v1/models`,
  the one route both shapes serve. The application token is Strata's key. The gateway's health
  loop reads the context size and an image-input verdict from that listing for this type only
  ([Routing & Model Selection §1](../cross-cutting/routing-and-model-selection.md#1-data-model),
  [ADR-111](../09-architecture-decisions.md#adr-111--strata-one-type-string-for-an-application-and-a-runtime-spec-a-main-last-gpu-placeholder-and-an-opt-in-windows-job-object-process-tree)), and `decisions_mode: passthrough` is refused for it.
- **`api_flavors`**: a subset of `["openai","anthropic","openai_images","openai_audio","decisions"]`, the
  coarse flavors a request is matched against. On **create** an absent or
  empty list becomes exactly `["openai","anthropic"]`. On **update** an absent
  list keeps the stored one, and an empty list becomes
  `["openai","anthropic"]`. The default applies only when a list is saved: a
  list stored empty is read back empty, and such an application is a candidate
  for no flavor at all. `openai_images`, `openai_audio` and `decisions` are never implied, so an
  application serves images (or speech and transcription, or System One and OpenAI Decisions, [ADR-097](../09-architecture-decisions.md#adr-097--system-one-decisions-a-third-non-text-flavor-a-probe-written-decision-capability-and-a-value-for-value-relay-phase-1-of-373)) only when it names that flavor, and serves
  no text when it names nothing else. An unrecognised value is refused as
  `application.flavor_invalid` (400)
  ([Compatibility & Inference §6](../cross-cutting/compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough)).
- **`loaded_models_format`**: `openai` | `llama_swap` | `llama_cpp` |
  `litellm` | `sdcpp_models` | `auto` (or empty, also auto). `sdcpp_models`
  parses stable-diffusion.cpp's `/sdapi/v1/sd-models`. Lenient by design: an
  unrecognised value is stored as `auto` rather than refused.

#### Benchmark, load and context-probe runs

| Path | Methods | Purpose |
|---|---|---|
| `/api/portal/servers/{id}/benchmark`, `/api/portal/applications/{id}/benchmark`, `/api/portal/mappings/{id}/benchmark` | POST, `?mode=speed\|capacity\|both\|vision\|speech` (default `speed`) | A benchmark run over the scope's mappings. `speed`, `capacity` and `both` measure an audio-only speech or transcription mapping's **audio** instead of sending it a chat prompt (#340, [ADR-093](../09-architecture-decisions.md#adr-093--audio-benchmarks-mirror-the-text-modes-a-real-time-threshold-and-a-concurrency-ceiling); below). `mode=speech` is the **speech benchmark** ([ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives)): the byte-rate benchmark, which sends no chat prompt either. It synthesizes one short non-stream clip on each plain text-to-speech mapping, and on each configured **clone model that lists a preset voice** (the first cached preset is named in the request's `voice`, [ADR-076](../09-architecture-decisions.md#adr-076--a-configured-preset-clone-streams-in-the-portal-the-speech-benchmark-names-a-cached-preset-voice-both-exclusion-layers-relax-for-a-clone-model-with-presets-only-and-the-output-byte-rate-is-assumed-voice-independent)), straight to its upstream, reads the **output byte rate** from the clip's WAV `fmt` chunk (cached for the mapping only from a mono 16-bit PCM WAV) and appends a `kind: "speech"` history row carrying `ttft_ms`, `wall_ms` and `rtf`; the run's `results[]` carry the same three figures and `output_byte_rate`, each omitted unless measured. The health loop also starts it on its own for a loaded, streaming-capable mapping (a plain one, or a clone model with cached presets) with no cached rate. A manual run on a preset clone is accepted: a **mapping-scope** run answers `202` where it answered `409 benchmark.speech_unavailable` before issue #306, and an application or server scope includes preset clones instead of skipping them as `speech_clone`; a **reference-only** clone (no cached preset) keeps the 409 and the skip |
| `/api/portal/mappings/{id}/probe-context` | POST | The standalone context probe |
| `/api/portal/mappings/{id}/load` | POST | Load the mapping's model on its server |
| `/api/portal/servers/{id}/benchmark/status`, `/benchmark/events` | GET, GET (SSE) | The server's current `BenchmarkStatus`; behind the AI-side `authorizeServer` (404 for a storage-only manager of a dual-role server, as for a stranger) |

Each run authorizes with `AuthorizeBenchmarkScope` (an unauthorized mapping,
application or server is a 404 that leaks nothing), reserves the server — which
excludes it from routing — and answers `202` with the initial
`BenchmarkStatus`; results arrive on the status poll and the SSE stream. The
VRAM benchmark (`/probe-vram`, below) shares the reservation, its two
refusals (`benchmark.already_running`, `benchmark.server_in_use`), the
fail-closed spec read and `benchmark.agent_ensure_unsupported`, and has
refusals of its own. The refusals, all stable codes:

| Code | Status | When |
|---|---|---|
| `benchmark.already_running` | 409 | A run already holds the server. Every starter checks it right after authorization, before it reads a spec |
| `benchmark.server_in_use` | 409 | The server has live in-flight requests, checked once the server is reserved (the reservation is released) |
| `benchmark.images_only` | 409 | A context probe or a mapping-scope benchmark of an images-only mapping; a Load of one whose application is not `server_agent`; an application or server scope whose every mapping is images-only |
| `benchmark.audio_only` | 409 | The same refusals as `benchmark.images_only`, for a mapping whose effective flavors name `openai_audio` and neither text flavor (a speech-only or transcription-only server), for the runs that would send it a chat prompt: a context probe, a **vision** run of one (or of a scope whose every mapping is audio-only), a Load of one whose application is not `server_agent`. The `speed`, `capacity` and `both` modes measure such a mapping's audio and never answer it. A vision scope that holds both kinds answers `benchmark.images_only` |
| `benchmark.decisions_only` | 409 | The same refusals as `benchmark.images_only`, for a mapping whose effective flavors name `decisions` and neither `openai` nor `anthropic` (a System One decision model answers no chat prompt and has no audio to measure): a context probe, a vision run, a Load of one whose application is not `server_agent`; a run over a scope skips such a mapping with the reason `decisions_only`. Checked after the images and audio refusals, so a list naming `openai_audio` too answers `benchmark.audio_only` |
| `benchmark.speech_unavailable` | 409 | For `speed`, `capacity` or `both`: nothing in the scope is runnable and an audio-only mapping in it cannot be measured as audio yet (no speech or transcription verdict, or a clone model that lists no preset voice); when images-only mappings are skipped beside it the message names both kinds. For a **speech** benchmark (`?mode=speech`): no target in its scope: a mapping that does not synthesize speech, or a voice-cloning (`speech_clone`) model that lists **no** preset voice (a reference-only clone), which needs a reference voice the benchmark does not have. A clone model with a cached preset is a target since issue #306 ([ADR-076](../09-architecture-decisions.md#adr-076--a-configured-preset-clone-streams-in-the-portal-the-speech-benchmark-names-a-cached-preset-voice-both-exclusion-layers-relax-for-a-clone-model-with-presets-only-and-the-output-byte-rate-is-assumed-voice-independent)), so this wording stays correct for a reference-only clone alone. An application or server scope answers it only when **every** mapping in its scope is skipped. The portal shows one bilingual label for the code (`errorBenchmarkSpeechUnavailable`) that states every case, not the server's message |
| `benchmark.agent_ensure_unsupported` | 409 | A Load or VRAM benchmark of an images-only (or audio-only) `server_agent` mapping whose agent has not declared `runtime_ensure`, including one that has not reported since the gateway restarted |
| `benchmark.spec_force_stopped` | 409 | A Load of a mapping whose launch spec's `admin_state` is `force_stopped` |
| `runtime.cluster_head_unsupported` | 409 | A Load, VRAM run, or `speed`/`capacity`/`both` run of a mapping whose spec is a llama.cpp RPC cluster head: a head starts only members first, through the cluster orchestration, and a VRAM run would measure the head's share alone. Checked before every other Load refusal. An application or server scope skips a head (`skipped: "cluster_head"`) and answers this code only when every mapping in it is a head. The model list's Load refusal reason is `cluster_head_unsupported` |
| `benchmark.request_failed` | 500 | A store read failed before the run started. Among them: for a mapping-scope starter on a `server_agent` application, the spec read, which fails closed; for an application or server scope with nothing runnable, a spec read that failed while not every mapping is images-only; for a speech benchmark, the voices-cache read of a clone mapping (the only mapping whose benchmark reads that cache), which fails a mapping-scope run, while an application or server scope records it as that mapping's error result and answers 500 only when nothing else is runnable |
| `benchmark.no_models` | 400 | The scope has no mappings |
| `benchmark.mode_invalid`, `benchmark.scope_invalid` | 400 | An unknown `mode` or scope |

"Images-only" is the rule of
[ADR-045](../09-architecture-decisions.md#adr-045--a-model-listing-advertises-what-dispatch-serves-one-flavor-rule-read-from-the-spec):
the mapping's effective flavors name `openai_images` and neither text flavor.
An images-only Load on an agent that declares `runtime_ensure` starts the child
through the router's `POST /ensure/{model}` (§5.3) without generating. An
application or server scope skips each images-only mapping instead of refusing:
`results[]` carries a result with `skipped: "images_only"` for it, whose
`gen_tokens_per_second`, `prompt_tokens_per_second` and `load_time_ms` are `0`
rather than measurements (they are not omitted), and a mapping whose spec read
failed gets a result whose `error` starts
`runtime spec unreadable; not benchmarked (no chat prompt sent): `. Neither gets
a history row; `total` counts them and `done` includes them. `skipped` is a
closed set, `{"images_only","audio_only","not_speech","speech_clone"}` — the first two for a chat-prompt run (`audio_only` for a mapping that serves only audio, speech or transcription, by the same rule; the `speed`, `capacity` and `both` modes give it only to an audio-only mapping they cannot measure as audio), the last two for a speech run (`not_speech` for a mapping that does not synthesize speech, `speech_clone` for a voice-cloning model that lists no preset voice) — omitted otherwise. A Load's result carries
`loaded: true` on success and `error` on failure; the error texts and the order
of the checks are in [Agent-Managed Model Runtime
§11.9](../cross-cutting/agent-runtime-manager.md#119-manual-runs-on-an-images-only-mapping).

**Audio results** ([Telemetry §8.6](../cross-cutting/telemetry-usage-observability.md#86-audio-performance-benchmarks)).
A `speed`, `capacity` or `both` run of an audio target puts its figures on
`results[]`, each omitted unless measured: a speed part sets `audio_rate_x`
(seconds of audio per wall second, one stream), `audio_ttft_ms` (time to the first
audio of a synthesis or the first text of a transcription) and, for a confirmed
cold start, `audio_load_time_ms`; a capacity part sets the ramp's pair
`audio_realtime_concurrency` (the last good level) and `audio_concurrency_limit`
(`performance` | `resources` | `cap`, why the ramp stopped) — the count is served
**whenever the limit is**, a measured `0` included, and neither without it. The
history (`GET …/mappings/{id}/benchmarks`) gains two kinds beside `speed`,
`capacity`, `vram` and `speech`: a `kind: "audio"` row carries `ttft_ms`, `wall_ms`,
`rtf`, `load_time_ms` and `audio_rate_x`, and a `kind: "audio_capacity"` row carries
`audio_concurrency_limit`, `audio_realtime_concurrency` (served whenever the limit
is) and `audio_curve`, one `{k, min_rate_x, mean_rate_x}` per level measured — both
decoded from the row's `capacity_curve` JSON. A failed ramp has no limit, and
neither ramp field is served. A Load or VRAM run is not an audio measurement.

A manual `speed` or `both` run on a server with a `server_agent` application
can carry three more lists on `BenchmarkStatus`, each omitted when empty
([Agent-Managed Model Runtime
§11.10](../cross-cutting/agent-runtime-manager.md#1110-load-time-of-an-agent-model-the-stop-all-the-temporary-unpin-and-the-override-lease)):
`unpinned_spec_ids`, the launch specs the run unpinned for its duration, or may
have, set once before its first target; `stopped_spec_ids`, every launch spec a
stop of the run force-stopped, or may have, before a measurement, which only
grows; and `repin_failed`, the launch specs the run could not pin again at its
end. A failed re-pin also adds
`launch specs may still be unpinned after the benchmark: <ids>; pin them in the runtime section`
to the run's `error`, after any earlier text and a `; `, and a clear that
failed after a stop makes the target's `results[].error`
`launch specs may still be force_stopped after the benchmark: <ids>; clear the overrides in the runtime section`.
A scheduled run sets none of them.

#### Agent-managed model runtime

All of these authorize **inside `portal.Service`** with the model-mapping write
rule (`system` scope, server ownership, or admin-group delegation carrying
`can_manage_servers` — plain `admin` is *not* sufficient); authorization failures
on a mapping collapse to `404 mapping.not_found` so nothing leaks existence. See
[Agent-Managed Model Runtime](../cross-cutting/agent-runtime-manager.md) for
semantics.

| Path | Methods | Scope | Purpose |
|---|---|---|---|
| `/api/portal/mappings/{id}/runtime-spec` | GET/PUT/DELETE | mapping | The launch specification for one mapping, including where the agent runs it: `execution_mode` (`native` \| `wsl`) and `wsl_distro` (validation below) |
| `/api/portal/mappings/{id}/runtime/start` | POST | mapping | **Transient manual start** (the live-status Play): starts one more instance of the mapping's managed model and writes nothing, so it then follows the normal idle, eviction and burst rules. No body. Refused while a benchmark run holds the server (`409 runtime_spec.server_benchmarking`, as the spec PUT). `200 {"instance":k,"state":"running"}` when the agent reports it running within 5 s, the agent's refusal when it answers within 5 s, otherwise `202 {"instance":k,"state":"starting"}` while the start completes in the background. See the start and stop conventions below |
| `/api/portal/mappings/{id}/runtime/stop` | POST | mapping | **Transient manual stop** (the live-status Stop): `{"instance":k}` (required, 0–63) drains that one instance now and writes nothing, so demand can start it again. Needs the agent feature `runtime_stop` (agent 0.17.0). `200 {"instance":k,"state":"stopping"\|"stopped"}`, the agent's answer passed through. Refused while a benchmark run holds the server, like the start |
| `/api/portal/mappings/{id}/runtime/cluster-members/{serverID}/reset-usage[?position=N]` | POST | mapping + member server | **Reset a cluster member's stored usage**: clears the stored VRAM per GPU and RAM of the member on `{serverID}` of the llama.cpp RPC cluster head on the mapping (usage is kept per member **position**, so with `?position=N` the member at that position on that server, without it the server's one member), their stale mark and the current run's peaks, and pushes the member server's runtime document (its demand is `max(stored usage, estimate)`). The way out of a stored peak above the member's budget (`cluster_status.peaks_above_budget`). No body. `200` the head's runtime spec; `404 server.not_found` for a member server the caller may not manage, `404 runtime_spec.cluster_member_not_found` for a server that is no member of the head, for a `position` that names no member on that server, and for a malformed `position` (anything but a non-negative integer); `409 runtime_spec.cluster_member_ambiguous` when the head has several members on the server and no `position` names one (same-host clusters, [RPC clusters](#rpc-clusters)) |
| `/api/portal/mappings/{id}/runtime/cluster-candidates?mode=automatic\|manual&binary=<path>` | GET | mapping | `{"data":[…],"head_binary_known":bool,"head_rpc_protocol":"X.Y.Z"}`: the servers the cluster head on the mapping may add as members, sorted by name: servers other than the head's, the head's own included when its agent is known to declare `rpc_cluster_same_host`, that the caller manages and whose consent admits the head (system scope included). `binary` (optional) is the head binary the operator's form has; its version is read from the head server's inventory exactly as the save check reads it, and without it the stored spec's binary is used (a mapping without a stored spec then has no known version). `head_binary_known` says whether that version is known: a commit or build (`build 0` and `commit unknown` count as none) or a probed RPC protocol; `head_rpc_protocol` is the head binary's RPC protocol, omitted when unknown. `automatic` (the default) lists the servers that offer RPC membership; `compatible` is true when the server has a native, allowed `ggml-rpc-server` the head binary can drive (`rpc_binary`, `rpc_binary_version`, `rpc_binary_protocol`): when both report an RPC protocol, the same protocol (all of `X.Y.Z`), else the same commit, else build; an identical build wins over a protocol match, then the first by path. A server without one is listed with `compatible: false` and `incompatible_reason`: `no_rpc_binary` (no eligible `ggml-rpc-server`), `protocol_mismatch` (with `member_rpc_protocol`, the first mismatching binary's protocol by path), `build_mismatch`, `version_unknown`, or `head_version_unknown`. `manual` lists servers with enabled member specs that serve no other head (`member_specs`); `incompatible_member_specs` names the ones whose binary has a known protocol or build mismatch with the head binary, and `compatible` is true while at least one is not among them. A member the save would refuse for its binary is the one this listing marks incompatible, since both decide with the same matching. Refusals as the spec PUT's ([RPC clusters](#rpc-clusters)) |
| `/api/portal/servers/{id}/rpc-members`, `/rpc-members/{specID}` | GET/POST, PUT/DELETE | server | The server's **manual** cluster member specs (`rpc_server` processes an operator defines; [RPC clusters](#rpc-clusters)). POST creates (`201`), PUT replaces the full document (`binary`, `args`, `env`, `gpus` in device order with `vram_estimate_mb`, `ram_estimate_mb`, `cache_enabled`, `device_backend`, `enabled` default true, `allowed_head_groups`: omitted keeps the stored list on update and defaults to the server's own admin groups on create), DELETE answers `204`. `used_by_head_spec_id` is set only when the caller may see the head's server. `400 runtime_spec.member_flag_reserved` for `-H`/`-p`/`-d`/`-c` in any spelling (the agent owns them), `runtime_spec.device_backend_invalid`, `runtime_spec.member_vram_estimate_required` (a GPU known to be non-NVIDIA without an estimate, except one whose hardware report lists the member's resolved backend in `vram_measurable`, or, for a report without that list, AMD on a host whose telemetry OS is `linux` and whose hardware report lists only AMD GPUs, with `device_backend` `rocm` or `auto`, which the agent measures), the GPU vendor refusals `runtime_spec.gpu_vendor_invalid`, `.gpu_vendor_unsupported` and `.gpu_vendor_backend_mismatch` (spared when backend and GPUs are unchanged; [GPU vendors](#gpu-vendors-on-gpu-rows)), `runtime_spec.visible_devices_conflict` for any visibility variable in `env`, `GGML_VK_VISIBLE_DEVICES` included, `404 rpc_member_spec.not_found`; each `gpus[]` row carries `vendor`; disabling or deleting a spec a head uses is `409 runtime.cluster_member_in_use` |
| `/api/portal/servers/{id}/binaries` | GET/POST/PUT/DELETE | server | The server's **binary inventory**: `{"data":[…]}` of `path`, `kind` (`llama_server`, `rpc_server`, `vllm`, `other`), `execution` (`native` or `wsl`), `distro` (the WSL distro, empty for native) and `exec_path` (the Linux path for a WSL row, `path` for a native one) derived from `path` (a `wsl://<distro>/<linux path>` path is a WSL row), the agent-detected `version`/`build`/`commit` with `version_source`, the operator's `version_override`, `effective_version` (the override when set, else the detected one: what version matching uses), `rpc_protocol` (the agent-probed RPC protocol `X.Y.Z`: an `rpc_server`'s own, a `llama_server`'s from the `rpc_server` in its directory; empty when unknown and on every manual row; an override does not change it), `source` (`agent` or `manual`), `allowed` and `reported_at`. POST adds a manual row (`201`), PUT edits a manual row or sets the version override of either kind (the path travels in the body, never in the URL), DELETE `?path=` removes a manual row (`204`). An agent row is read-only except its override: `409 binary.agent_owned`; `400 binary.path_invalid` (not absolute, a malformed `wsl://` path, over 4096 characters), `binary.kind_invalid`, `binary.version_invalid` (over 256 characters), `404 binary.not_found` |
| `/api/portal/mappings/{id}/probe-vram` | POST | mapping (`AuthorizeBenchmarkScope`, **not** the mapping write rule above) | The **VRAM benchmark**: force-stop every managed spec on the server (*the target included*), load this one model, and report its VRAM. `202` + the initial `BenchmarkStatus`; the result arrives on the benchmark status poll / SSE as `results[].vram`. Reserves the server like any benchmark (`409 benchmark.already_running`, checked before the refusals below, and `409 benchmark.server_in_use`). See the seven refusals below and [§11.6](../cross-cutting/agent-runtime-manager.md#116-the-vram-benchmark-load-one-model-alone-and-measure-what-it-costs) |
| `/api/portal/applications/{id}/runtime/coresidency` | GET/PUT | application | The application's co-residency document, `{"mode":"opt_out"\|"opt_in","pairs":[{"a","b","verdict":"allow"\|"forbid"}]}`: its per-server **mode** (what a pair with no entry means, default `opt_out`) and the complete set of its **explicit** pair verdicts, each canonical (`a < b`). `pairs` is always a non-nil array; the effective allowed-pair list the agent receives is derived from both and is not part of this document ([ADR-087](../09-architecture-decisions.md#adr-087--co-residency-is-a-per-server-mode-plus-a-tri-state-pair-verdict-opt-out-by-default-existing-servers-stay-opt-in)). The PUT is a full replace of the explicit pairs; an empty or absent `mode` leaves the stored mode unchanged, an empty `verdict` is an `allow`, and `400` `runtime_coresidency.mode_invalid` / `runtime_coresidency.pair_invalid` reject an unknown mode / a bad pair or verdict |
| `/api/portal/applications/{id}/runtime/cluster-candidates?mode=automatic\|manual&binary=<path>` | GET | application | The mapping-scoped listing above for a cluster head that is not stored yet: a new runtime spec on the application, whose first write stores the spec and its members together. Same answer and refusals (an application the caller may not manage is `404 application.not_found`); the head server is the application's, the head binary is `binary` alone (no stored spec), and a member spec any head uses is not offered |
| `/api/portal/applications/{id}/runtime/warnings` | GET | application | `{"warnings":[…]}` — opaque codes; today `timeout_ms_below_startup_timeout`, `binary_path_os_mismatch`, `api_flavors_not_on_application`, `api_flavors_text_on_stable_diffusion`, `api_flavors_text_on_vllm_sr`, `api_flavors_no_audio_on_sglang_omni`, `process_tree_agent_unknown` and `process_tree_agent_unsupported` ([Agent-Managed Model Runtime §11.5](../cross-cutting/agent-runtime-manager.md#115-what-each-remaining-tab-shows)) |
| `/api/portal/servers/{id}/gpu-budgets` | GET/PUT | server | `{"budgets":[{vendor, index, budget_mb, expected_uuid, expected_name}]}` on both GET and PUT — the server's complete per-GPU budget list, one row per GPU key (vendor, index); `400 server.gpu_budget_invalid` for a negative `index`/`budget_mb` or a key named twice (an empty vendor and the server's legacy vendor at one index count as one card), and the vendor rules of every GPU row ([GPU vendors](#gpu-vendors-on-gpu-rows)) |
| `/api/portal/servers/{id}/gpu-vendor-note/dismiss` | POST | server | Lowers the server's **legacy GPU vendor review note** (`gpu_vendor_note` on the server DTO), which the gateway raises when a legacy-vendor backfill rewrote GPU rows from a hardware report listing more than one vendor (each backfill call rewrites the empty-vendor rows present at that moment, so a later report can raise the note again) ([Agent-Managed Model Runtime §3.10](../cross-cutting/agent-runtime-manager.md#310-mixed-vendor-gpu-hosts)); the stored `gpu_legacy_vendor` stays. No body, `204`; authorized like every server write (`404 server.not_found` without rights, nothing leaks) |
| `/api/portal/servers/{id}/runtime/report` | GET | server | The file-mode agent's reported effective configuration |
| `/api/portal/servers/{id}/runtime/events` | GET (SSE) | server | Live per-spec runtime status (the AI-side `authorizeServer` check runs **before the first stream byte**; a storage-only manager of a dual-role server gets `404 server.not_found`). An RPC cluster member's row (`kind: "rpc_server"`) carries `display_name`, resolved for the reader from the stored membership: `RPC (<head's gateway model name>)(<head server's name>)`. The member's own server is the one being viewed, so the name says which head it serves. A head the reader may not see (its mapping is beyond the reader's rights) and a head whose spec or mapping is gone show as `RPC (—)`, naming neither model nor server, and a manual member spec no head uses shows as `RPC (<binary's file name>)`. The row also carries the name's parts, `head_model` and `head_server`, so a client can sort and filter by them; both are absent whenever the name names no head. `spec_id` stays the member's identity. Each stream looks the names up when its set of members changes and on the first frame 15 s or more after the last lookup, so a renamed model or head server shows on that frame. A failed lookup is retried after 5 s; until then the names already known stay, but never longer than 15 s after the last successful lookup, and a refusal of the server (the reader lost its rights) drops them at once |
| `/api/portal/servers/{id}/runtime/logs?spec_id=…` | GET (SSE) | server | Live stdout+stderr of ONE managed process. Each generation's **opening marker entry** additionally carries the **resolved launch command** (`command`: binary, argv, work_dir and the complete effective environment, with every `${AGENT_ENV:NAME}`-derived value masked agent-side as its own placeholder). One subscription carries every stream of the spec: the process output (no `stream`) and, from agent 0.26.0, each declared log file (`stream` set to its name) with its typed file events ([Agent-Managed Model Runtime §14.9](../cross-cutting/agent-runtime-manager.md#149-log-files)); there is no per-stream endpoint. Same ownership check, before the first stream byte — argv is closer to user data than status, and the boundary is the same one, not a laxer one. `spec_id` is validated as well as authorized, because it is also shipped to the agent inside the watch command: `400 runtime_logs.spec_required` without it, `400 runtime_logs.spec_invalid` when it is over-long (rejected, never clamped), and `503 runtime_logs.too_many_specs` when the server already has the maximum number of distinct specs under view. Subscribing is what makes the agent stream, and unsubscribing is what stops it. |

Conventions worth stating, because each is a judgement call a client depends on:

- **The manual start and stop are transient; the spec's `admin_state` is the
  persistent override** ([ADR-095](../09-architecture-decisions.md#adr-095--manual-start-and-stop-are-transient-pin-is-the-persistent-override-and-a-stop-goes-highest-index-first-never-below-the-protected-floor)).
  Both authorize as the spec PUT and answer its refusals first
  (`404 mapping.not_found`, `400 runtime_spec.application_not_server_agent`,
  `409 runtime_spec.server_benchmarking`, `404 runtime_spec.not_found`,
  `500 runtime_spec.request_failed`), so a caller without a claim to the
  mapping learns nothing else. "Not connected" means an agent that has not
  reported since the gateway started (`503 runtime.agent_unavailable`); one
  that reported and has since gone away is found out by the agent call itself
  (`503 runtime.agent_unavailable` when it refuses the connection, `504
  runtime.agent_timeout` when it does not answer).
  - **Start** then refuses, in this order, a `force_stopped` spec (`409
    runtime.admin_stopped`), an agent not heard from (`503`), an agent without
    `runtime_ensure` (`409 runtime.agent_feature_missing`, with the missing
    name in `error.feature`), a spec with no free index below its
    `max_instances` (`409 runtime.max_instances_reached`; 0 = no cap of its
    own, indexes up to 63, so 64 instances), a store read that fails while it
    picks (`500 runtime.action_failed`), and an instance k ≥ 1 on an agent
    without `runtime_instances` (`409 runtime.agent_feature_missing`). The instance is the scaler's index rule with instance 0
    included ([Routing & Model Selection §10.4](../cross-cutting/routing-and-model-selection.md#104-the-instance-scaler)):
    instance 0 of a spec that is not replicable (an ensure of a running one is
    a no-op); for a replicable spec instance 0 unless the agent reports it
    starting or running, else the lowest k ≥ 1 the agent reports in no state
    that keeps the index (a row resting at `crashed`, `start_failed` or
    `not_permitted` is free), that is not another mapping's upstream name on the
    agent, and that no ensure — the scaler's or another start's — is under way
    for. The index is claimed in the claim set the scaler shares, so the two
    never ask for one index at the same time. The scaler's performance ceiling,
    hold-offs and starting-sibling rule do **not** apply: it is the operator's
    explicit choice, and the agent still has the final say on room. The ensure
    runs in the background, bounded by the spec's startup timeout (agent
    default 30 s) plus 10 s and by the gateway's lifetime; an outcome nobody
    waits for any more — the window ran out, or the client left — is logged, a
    failure at warn, and shows on the instance's status row.
  - **Stop** then checks, in this order, only what the agent cannot: the body
    (`400 request.invalid_json`, `413 request.body_too_large`, `400
    runtime.instance_invalid`), an agent not heard from (`503`) and
    `runtime_stop` (`409 runtime.agent_feature_missing`). Whether the instance may stop is the
    agent's to decide, and its refusals pass through: `409
    runtime.instance_protected` (below the spec's protected floor: the agent
    would restart it at once), `409 runtime.instance_not_highest` (a higher
    instance of the spec runs) and `404 runtime.model_not_managed`.
  - **A llama.cpp RPC cluster head** (`cluster_enabled`) starts and stops
    through the gateway's cluster orchestration instead, always as instance 0.
    **Start** runs the members-first start in the background (configuration
    acknowledged, members, the head with the cluster-start marker, formation)
    and answers like a model's start: `200 running` once the cluster formed
    within the early-answer window, the start's error within it, else `202
    starting`. It overrides the head's cooldown and a terminal block. **Stop**
    drains the head first, waits (bounded) for its stopped state on the status
    stream, then — only with the optional body field `stop_members: true` —
    releases and stops each member; without it the members idle out on their
    short timeout once the head's holds end. It runs under the gateway's
    lifetime, not the request's, and answers `200 stopped` when it finished
    within the early-answer window, its error within it, else `202 stopping`
    (a drain can outlast the server's write timeout). A pinned or
    `force_running` head is drained, not refused with
    `runtime.instance_protected`: for a head those mean that the gateway keeps
    it up. A head an operator stopped is **parked** — the gateway's reconciler
    does not start it again — until a manual start or a gateway restart;
    request demand may still start it. Any `instance` other than 0 is `404
    runtime.model_not_managed`. A start that a stop or the shutdown ended, or
    one asked for while a stop of the head runs, is `503
    runtime.cluster_unavailable` with `error.cause`
    `runtime.cluster_start_cancelled` or `runtime.cluster_stopping`.
  - **An agent refusal keeps the agent's code** at the router's status
    (`runtime.instance_no_capacity`, `runtime.instance_demand_unknown`,
    `runtime.admission_blocked`, `runtime.start_timeout`, `runtime.start_failed`,
    `runtime.not_permitted`, `runtime.upstream_gone` and the three above); any
    other router code is `502 runtime.agent_error`, a deadline `504
    runtime.agent_timeout`, and an agent the gateway could not reach `503
    runtime.agent_unavailable`.
- **Every write is a full-document replace, not a delta** — the spec PUT applies
  the whole spec verbatim (never merged against the stored row), and the two list
  PUTs replace the entire list (the co-residency PUT also carries a mode; an
  empty one leaves the stored mode unchanged). See
  [ADR-029](../09-architecture-decisions.md#adr-029--runtime-domain-writes-are-full-document-replaces-gated-on-their-own-get).
- **There is no bulk "list runtime specs for an application" endpoint.** The spec
  is mapping-scoped, so a client fans out one GET per mapping.
  `configured: false` is the *only* signal for "this mapping has no spec row
  yet". The document is then synthesized: `id` is absent and `mapping_id` is
  set; the spec's own fields are zero values (`gpus`/`args`/`env`/`api_flavors`/`config_files`/`log_files`
  non-nil but empty, `responses_mode`/`messages_mode` `""`), except
  `visible_devices_mode` (`env`) and `api_token_mode`/`api_token_header_source`
  (`app`), which carry their defaults; `app_api_token_set`/`app_api_token_header`
  echo the parent application; and `effective_type` is `custom`, what the empty
  `binary` detects as, whose resolved probe paths are empty. A PUT never
  re-keys the row: the returned spec keeps its `id`.
- **`DELETE` returns `200 {"ok":true}`, never 204**; a wrong method returns 405
  with an `Allow` header.
- **`expected_uuid` / `expected_name` on a budget row are never
  client-writable** — a request's values are ignored, on first creation and on
  every later PUT. The server snapshots them from the latest telemetry sample for
  a brand-new GPU (the sample's card of the same vendor and index; left empty when no sample exists) and preserves the
  stored values verbatim afterwards, because drift detection is only meaningful
  against the *original* snapshot. So on real hardware a created row comes back
  carrying the actual GPU identity, and an assertion must match only the subset
  under the caller's control (`index`, `budget_mb`).
- **`spec.vram_measured_mb` is agent-owned and always ignored on write**, even
  though the request shape carries it. The operator-owned figure is
  `vram_estimate_mb`. **RAM follows the same split at spec level** (it is
  host-scoped, so these are two scalars on the spec, not per-GPU rows):
  `ram_estimate_mb` is operator-owned and writable, and `ram_measured_mb` is
  agent-owned, **always present on the GET** (`RuntimeSpecDTO`, `0` = unknown) and
  **absent from the PUT request** (`PutRuntimeSpecRequest` has no such member, and
  the store keeps the stored value across every write). The PUT is a full document
  like every other field, so an **absent `ram_estimate_mb` is applied as `0` and
  clears a stored estimate**: a client that builds a body from a loaded spec must
  carry it through and drop `ram_measured_mb`. A negative `ram_estimate_mb` is
  `400 runtime_spec.tuning_invalid`. **There is no `vram_locked` any more**
  (the field is gone from both DTOs and migration 97 drops the column; a stale
  client that still sends it has the key ignored): the agent is served `max(measured, estimate)` for each GPU's
  `vram_mb` and for the spec's `ram_mb` ([ADR-084](../09-architecture-decisions.md#adr-084--the-effective-resource-value-is-maxmeasured-manual-the-manual-figure-is-a-floor-and-the-per-spec-vram-lock-is-retired)),
  so a measurement can only raise the operator's figure, and a measurement above a
  GPU's budget leaves the spec `not_permitted` until the **budget** is raised.
- **The instance settings** (#340, migration 100;
  [Agent-Managed Model Runtime §11.11](../cross-cutting/agent-runtime-manager.md#1111-instances-in-the-portal-and-the-effective-idle-timeout))
  are four operator-owned members of both `RuntimeSpecDTO` and
  `PutRuntimeSpecRequest`, always present on the GET and applied verbatim by the
  PUT (absent = not replicable and `0`): `replicable` (bool), `min_instances`
  (instances kept warm, `0` = none), `max_instances` (cap; `max_instances` `0` = no explicit limit,
  but the agent still runs at most 64 instances of a spec — `MaxInstanceIndex` 63 —
  and the instance scaler and the audio concurrency ramp stop at the same bound) and
  `instance_parallelism` (requests one instance serves at once, `0` = 1;
  gateway-only, never pushed to the agent). Beside them the GET carries two
  **read-only** echoes with no PUT counterpart — a body that sends them sets
  nothing: `startup_measured_ms`, the agent's measured startup (`0` = nothing
  measured; agent-owned, kept across every write), and
  `effective_idle_timeout_seconds`, the idle timeout the runtime-config document
  pushes for the stored spec (for a replicable spec on an agent that runs
  instances — or whose features are not known yet — `max(manual, ceil(factor ×
  max(startup_measured_ms, load_time_ms) / 1000), floor)`, a manual `0` then
  meaning "no override"; otherwise the stored `idle_timeout_seconds`), derived on
  every read from the same function as the pushed document. A third read-only
  member, `instances_min_exceeds_realtime` (bool, derived on every read), **warns**
  and never refuses: it is `true` when `min_instances` is above the real-time
  concurrency the mapping's audio ramp measured as a ceiling — only an
  `audio_concurrency_limit` of `performance` is one, a measured `0` included — so
  the minimum would keep more instances warm than one host keeps above real time
  (`minInstancesExceedRealtime`, `internal/portal/service_runtime.go`). On an
  enabled cluster head the GET also carries the read-only **`cluster_status`**,
  the gateway's in-memory orchestration state of the head (no PUT counterpart;
  absent on any other spec): `state` (`cold`, `forming`, `formed`,
  `cooling_down`, `invalid` — invalid while the runtime documents withhold the
  head or a terminal cause blocks automatic starts), `phase`
  (`members_starting`, `members_ready`, `head_starting`, `formed`), `members`
  (`position`, `state` — `pending`, `starting`, `ready`, `held`, `failed` — and
  a failed member's `code`; positions only, never server names, so a member on
  a server the caller may not see stays anonymous), `last_failure` (`code`, the
  failing member's `position` or `head: true`, `at`), `cooldown_until`,
  `breaches` (`position`, `kind` — `peer` or `foreign_hold` — and for a peer its
  address and `at`) and `peaks_above_budget` (`position`, `resource` — `vram`
  with the GPU's `gpu_vendor` and `gpu_index`, or `ram` — `stored_mb` and `ceiling_mb`: a stored,
  not stale, member peak above its GPU's budget (the card without one) or above
  the host's memory, which the member's next start is refused for until the
  budget is raised, the split changed or the member's usage reset), and
  `address_changes` (always a list, newest first, at most 5: the recent
  changes of a `lan` cluster's addresses the orchestration saw between two
  plans of the head — a member's dial address by `position`, or the head's
  identity with `head: true` and no position, the addresses joined by `, `;
  each with `server`, `server_id`, `from`, `to`, `at` and `relaunched`,
  `true` for a member's change while the head is formed, since its address is
  in the head's endpoint list — a head that is not formed relaunches nothing
  and its next start dials the new address — and `false` for the head's
  identity, which the members' agents apply live). A breach or peak of a member the caller may not see keeps only its
  `position`; an address change of a member on a server the caller may not
  manage keeps its `position` (the one recorded with the change, which a
  later reorder or removal does not update), `at` and `relaunched`. That rule
  follows the change's server, not its position, so it also covers a member
  that has left the cluster since. A restarted gateway starts from `cold`, with no address
  changes, and learns a running cluster again from the agents' telemetry. Beside it the head carries the read-only cluster
  totals `cluster_vram_total_mb` / `cluster_ram_total_mb` (the head's own
  effective demand plus every member's, each part `max(measured, estimate)`),
  `cluster_vram_total_complete` / `cluster_ram_total_complete` (false when a
  part of that total is unknown, so it is a lower bound; a CPU member has no
  VRAM part) and `cluster_totals_complete` (both). A member's measured usage is
  kept per run: during a run of the head the stored value only rises, a formed
  run's peak replaces it when the head stops, and a run that never formed
  replaces nothing. A save that changes the split (members added, removed or
  reordered, a member's GPUs, the head's launch) keeps the values as a stale
  floor and ends the current run, so that run's peak never replaces them. The PUT refuses, in
  this order: a negative `min_instances`, `max_instances` or
  `instance_parallelism` `400 runtime_spec.tuning_invalid`; a `min_instances` or
  `max_instances` above 64 (`MaxInstanceIndex` + 1), an `instance_parallelism`
  above 1024, or `min_instances` above a set `max_instances`, `400
  runtime_spec.instances_invalid` (checked whether or not the spec is
  replicable; the scaler wakes one queued request per unit of parallelism when
  it starts an instance, and the column is int4);
  `replicable` with a non-zero `listen_port` `400
  runtime_spec.instances_need_ephemeral_port` (`validateRuntimeSpecInstances`).
- **The VRAM benchmark writes neither of those two fields**, and its seven
  refusals are all `409` — none of them is a malformed request; each is a
  conflict with the server's current state. They are checked **before** the
  server is reserved, so a refused run writes no spec and reserves nothing:

  | Code | Condition |
  |---|---|
  | `benchmark.vram_not_agent_managed` | The target's application is not `server_agent`, or the target has no *enabled* launch spec — so it is not in the spec set the run drains, and "the target among them" is false |
  | `benchmark.vram_isolation_unavailable` | File mode, or an agent that has not declared `runtime_manager`: every `admin_state` write would return 200 and stop nothing |
  | `benchmark.vram_no_gpu_samples` | The server's latest telemetry carries no GPU sample, so there is nothing to difference and no per-process measurer either |
  | `benchmark.vram_isolation_blocked` | A spec already carries an operator override (the target's own included), or a spec *other than the target* is pinned. The message names the spec |
  | `benchmark.agent_ensure_unsupported` | The target is images-only and its agent has not declared `runtime_ensure`, so the run could load it only by generating, which its upstream cannot serve. It is the Load's code; with the name declared, the run loads through the router's ensure route instead, and its report carries the warning `first_generation_not_measured` |
  | `benchmark.vram_declared_gpu_missing` | The target's launch spec declares a GPU (vendor and index; a row without a vendor is the server's legacy vendor's) the host does not report. A card the run cannot see never holds still, so every stability window would burn its bound and the run could reach no number. The message names the index |
  | `benchmark.vram_cluster_member_held` | A llama.cpp RPC cluster holds, or has reserved, a member on the server. The drain force-stops only the server's launch specs and a member is removed only through its head, so the run would measure beside a process it cannot stop; it is refused rather than stopping a cluster the operator did not name |

  The result rides `BenchmarkStatus.results[].vram`, and `vram` **absent** means
  the run never reached the measurement phase, while `vram` **present** with
  `inconclusive` set means it ran and reached no number — two different next
  actions for the operator, so a client must not collapse them. `gpus` is
  always an array (never `null`), and `0` means *unknown* in both `delta_mb`
  and `measured_mb`, never a real zero.

  `isolated` is qualified by **`isolation_proof`**, which a client must read
  beside it rather than folding into it: `"config_acknowledged"` means the agent
  reported having applied a runtime-config document the run had verified
  force-stops the whole fleet, `"bind_delay"` means the agent never reports that
  (it does not declare `runtime_config_ack`) so the run waited out its
  guaranteed poll interval and observed no process. Those are different
  *strengths* of evidence. The field is present whether or not the isolation was
  confirmed — a failure then says which standard failed — and **absent** on a
  row written before the acknowledgement shipped, which a client must render as
  "not recorded" and never as `bind_delay`.

  `isolation_unacknowledged` is the matching `inconclusive` reason: the agent
  declared that it acknowledges and then never acknowledged a document that
  drains the fleet. Distinct from `isolation_timeout` on purpose — that one says
  the document landed and a *model* would not go quiet, this one says the
  document never landed, so the operator inspects the agent rather than the
  fleet.
- **`PUT /api/portal/mappings/{id}/runtime-spec` answers `409
  runtime_spec.server_benchmarking` while a benchmark run holds that mapping's
  server** — and this is the *only* write it gates, which a client
  reasoning about a run's isolation has to know. The endpoint is a full-document replace with `admin_state` among
  its fields, so it is an override action as much as an edit, and one
  "Pin as running" on a spec a VRAM run has drained puts a sibling's allocation
  inside the measurement window. The gate is the benchmark reservation — the
  same fact that already excludes the server from routing — checked after
  authorization, so an unauthorized caller learns nothing from it. `GET` and
  `DELETE` are ungated, and so is a write to any other server. Per-GPU budgets,
  the co-residency list, `runtime_max_processes`, mapping renames, the agent
  application's router port and the agent's own measured-VRAM write-back are all
  ungated too, so the runtime-config document — and therefore its `etag` — really
  does move during a run. The isolation wait handles that by re-deriving rather
  than by pinning one value; see
  [agent-runtime-manager §11.6](../cross-cutting/agent-runtime-manager.md#116-the-vram-benchmark-load-one-model-alone-and-measure-what-it-costs).
- **The SSE stream wraps every frame as `{"runtimes":[…]}` — not `{"data":[…]}`**
  like the model-servers and performance streams on this same portal. Both the
  initial `snapshot` frame and every later `update` frame carry the **complete**
  row set, so a consumer must *replace* its rows, never append; a `: ping`
  comment keeps the connection alive. Parsing the wrong key with a `?? []`
  fallback produces an eternally empty list with no error and no crash.
- **Status rows carry `spec_id` and never an `application_id`**, and the stream is
  authorized and keyed per **server** — so a client receives one flat,
  server-wide list with no per-application filter, and must join rows back to
  operator-facing names itself via `spec_id → spec.mapping_id → mapping`. Row
  shape: `{spec_id, instance, model, startup_ms?, state, since, pid?, port?, in_flight, restarts,
  context_size, active_requests, queue_depth, metrics_probe, context_probe,
  live_progress_support, runtime_api_version?, gpus?, measured_at?, ram_measured_mb?, last_error?}` — one
  row **per instance** (#340): a row is identified by `(spec_id, instance)`,
  `spec_id` is the base spec's on every instance's row, `model` is the instance
  address (`m`, `m#k`), `instance` is always present (`0` for every spec that never
  replicates) and `startup_ms` (omitted while unknown) is the instance's measured
  startup; a spec that never replicates has exactly its one row — with `last_error =
  {message, at, exit_code, failures, stderr_tail?, code?, log_file_tails?}` (`log_file_tails`
  below) and `gpus = [{index,
  vram_measured_mb}]`. Unlike `gpus`/`measured_at` (below),
  `context_size`/`active_requests`/`queue_depth`/`metrics_probe`/
  `context_probe`/`live_progress_support` are **never omitted** — they are the
  per-child probe's result (§10 of
  [Agent-Managed Model Runtime](../cross-cutting/agent-runtime-manager.md#10-runtime-status-volatile-and-a-full-snapshot-every-time)),
  and `0`/`""` is their honest pre-probe/unsupported value, not an absence to
  special-case. `runtime_api_version` is the exception: sent for a `vllm_sr` child only (the
  top-level `api_version` of its `/v1/models` body) and omitted when unknown.
  `metrics_probe`/`context_probe` are one of
  `ok`/`unreachable`/`na` (`context_probe` additionally `router` for a llama.cpp
  multi-model router server, issue #55), or `""` when this frame never ran the probe (a
  non-running child, or an agent that predates the field) — the
  reachability that says whether the two request-count fields and this
  frame's `context_size` are real measurements or just unprobed zeros. (In
  THIS row `context_size` is the probe's own result. The same-named field on
  the model-servers row above is a different thing — the persisted mapping
  value — and is therefore not probe-gated; see
  [Agent-Managed Model Runtime §11.7](../cross-cutting/agent-runtime-manager.md#117-live-runtime-state-on-the-models-catalog).)
  `live_progress_support` on THIS row mirrors the same probe's verdict for
  this pid — no current consumer reads it here, since the durable copy a
  client actually wants is the model-servers row's PERSISTED verdict above,
  which survives a restart and is what the portal renders. The row also does
  **not** carry an agent-launched `stable_diffusion_cpp` child's image options,
  although the registry holds them for that child: they are an in-process
  hand-off to `GET /api/portal/model-image-options` (above), kept off this
  frame on purpose, and a client wanting them reads that endpoint.
- **`last_error.log_file_tails`** (#430, agent 0.26.0) is `[{name, tail}]`: the end
  of each declared log file of the failed generation, in declaration order, beside
  `stderr_tail`, which stays process output only. The agent attaches it after the
  generation's log tailers have finished their post-exit grace, and only while that
  `last_error` still describes the failure, so a row briefly carries a `last_error`
  without it and then one with it; a plain stop gets none, and a refused, missing,
  binary or empty file has no entry. The gateway clamps it on ingest: at most four
  entries, an entry whose name fails `^[A-Za-z0-9._-]{1,32}$`, is `process` or
  repeats an earlier name (case-insensitively) is dropped, and each `tail` keeps
  its **last** 2048 bytes on a rune boundary. Volatile like `stderr_tail`: kept in
  the runtime registry only, never persisted
  ([Agent-Managed Model Runtime §14.9](../cross-cutting/agent-runtime-manager.md#149-log-files)).
- **The status row carries the live measured RAM as `ram_measured_mb`, omitted when
  unknown.** The agent's runtime sample has a spec-level `ram_measured_mb` (beside
  `gpus[]`, not inside it, `omitempty`, `0` = unknown); the gateway writes it back onto
  the spec **and** forwards it on this row, on both the `snapshot` and the `update`
  frame. It is the LIVE figure for that process: a strictly positive number, absent
  (never `0`) when nothing is measured, and — every frame being a full snapshot —
  absent again on the first frame after the process stops measuring. It is **not**
  covered by `measured_at`, which stays the per-GPU watermark below. The durable value
  is still the spec's own `ram_measured_mb` on
  `GET /api/portal/mappings/{id}/runtime-spec`, which a spec with no live row falls
  back to ([Agent-Managed Model Runtime
  §10](../cross-cutting/agent-runtime-manager.md#10-runtime-status-volatile-and-a-full-snapshot-every-time)).
- **`gpus`/`measured_at` are a watermark, and they are omitted together.**
  `measured_at` is the **gateway's** arrival time for the frame that carried the
  measurement, not the agent's self-reported `reported_at`; a frame that measured
  nothing (no measurer on the host, or a spec with no live process) carries
  neither key, and a measured `0` — *unknown*, everywhere in this feature — is
  dropped rather than published. This is the only way to learn a measurement's
  AGE: the durable value on the spec's `gpus[].vram_measured_mb` carries no
  timestamp and is not rewritten when it does not change, so polling the spec
  reads an arbitrarily old number as a fresh one. A consumer that needs a
  measurement it can attribute to something it just did must take it from a frame
  that arrived after that event.
- **The runtime-report response deliberately reuses the hardware panel's
  envelope**: `{available, collected_at?, updated_at?, report?, agent_version,
  agent_features}`. `available: false` means no report has ever been stored, not
  an error. The file-mode payload is **nested** under `report` —
  `{source, collected_at, parse_error?, config}` — **not** flattened as siblings
  of `available`; a client modelled on the flattened shape reads
  `source`/`parse_error`/`config` as `undefined` forever and concludes the server
  is in gateway mode. `agent_version` and `agent_features` are read from the
  server's latest telemetry row regardless of whether a report was ever stored
  (so no extra endpoint is needed for a feature-mismatch check) and are always
  present, possibly empty.
- **`report` is both optional *and* nullable on the wire.** A Go
  `json.RawMessage` with `omitempty` omits the field only when the blob is
  **empty**, and an empty stored blob is written out as the JSON literal `null`
  (length 4, so `omitempty` does not fire) — so *absent*, `null` and an object
  are all legal, and a type naming only two of the three is a lie. The same
  applies to the hardware response's `report`.
- **Every runtime collection is non-nil on the wire**: `args`, `env`, `gpus`,
  `specs`, `gpu_budgets`, `coresident`, `warnings`, `budgets` and
  `agent_features` serialise as `[]`/`{}` and never `null`, including on the
  empty and cleared paths.

Error codes and their statuses (the sentinel's own message string **is** the wire
code, and the gateway's error table repeats the same literal — so renaming a
sentinel is a breaking API change that must be applied in both places):

| Code | Status |
|---|---|
| `runtime_spec.not_found` | 404 |
| `runtime_spec.binary_required`, `.args_invalid`, `.env_invalid`, `.gpu_invalid`, `.tuning_invalid`, `.admin_state_invalid`, `.visible_devices_no_gpus`, `.visible_devices_conflict`, `.visible_devices_mode_invalid`, `.visible_devices_args_no_placeholder`, `.application_not_server_agent`, `.api_token_mode_invalid`, `.api_token_no_placeholder`, `.api_token_placeholder_without_mode`, `.api_token_header_invalid`, `.type_invalid`, `.config_files_invalid`, `.log_files_invalid` | 400 |
| `runtime_spec.api_token_key_required` | 400 — not a validation sentinel: `capture.SealSecret` returned `capture.ErrKeyRequired` while sealing a `set`/`random` token (a disk-backed store with no encryption key configured). Mapped from the shared `capture.ErrKeyRequired`, not a `portal.Err*` value of its own, and checked **before any persist** — a `set`/`random` write that cannot be sealed writes nothing, never a `plain:` fallback |
| `runtime_spec.execution_mode_invalid`, `.wsl_distro_invalid`, `.wsl_path_not_linux`, `.wsl_cluster_unsupported` | 400 — the execution mode (#381): an `execution_mode` other than `native`/`wsl` (`""` stores `native`); for `wsl`, a `wsl_distro` that is empty or not a plain name (`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`), a `binary` or non-empty `work_dir` that is not a Linux absolute path (no leading `/`), and a spec that is an RPC cluster head (`cluster_enabled`). Checked in that order, as the last of the request's own shape checks |
| `runtime_spec.process_tree_invalid`, `runtime_spec.process_tree_unsupported` | 400 — the process-tree mode (#424): a `process_tree` other than `direct`/`job` (`""` stores `direct`); a write that moves a spec into `job` (a new spec, or one not stored as `job`) for a server whose reported OS is not `windows` or whose agent declared its features without `runtime_process_tree_job` (operator path only, checked last; a re-save of a spec already stored as `job` is not refused) |
| `runtime_spec.instances_invalid`, `runtime_spec.instances_need_ephemeral_port` | 400 — the instance settings (#340): `min_instances` or `max_instances` above 64 (`MaxInstanceIndex` + 1; `instance_parallelism` has no upper bound), or `min_instances` above a set `max_instances`; `replicable` with a fixed `listen_port`. A negative `min_instances`, `max_instances` or `instance_parallelism` is `runtime_spec.tuning_invalid` |
| `runtime_coresidency.pair_invalid`, `runtime_coresidency.mode_invalid`, `server.gpu_budget_invalid`, `server.runtime_limit_invalid` | 400 |
| `runtime_spec.gpu_vendor_invalid`, `.gpu_vendor_unsupported`, `.gpu_vendor_backend_mismatch`, `.vulkan_visible_devices_required` | 400 — the GPU vendor rules ([GPU vendors](#gpu-vendors-on-gpu-rows)): all four on the spec PUT, the first two on the budget PUT, the first three on the RPC member spec writes and in the cluster save's member checks. The device-plan pair mirrors the agent's `runtime.gpu_vendor_backend_mismatch` and `runtime.vulkan_visible_devices_required`; the agent's third code, `runtime.vulkan_mapping_unavailable`, has no save-time mirror (only the agent knows the Vulkan device mapping at launch) |
| `runtime_spec.cluster_member_ambiguous` | **409** — a cluster member usage reset without `position` on a server that serves the head more than once |
| `application.managed_runtime_only`, `application.server_agent_exists` | **409** — the request shape is valid, it conflicts with the server's existing configuration |
| `application.api_token_key_required` | 400 — the application-surface twin of `runtime_spec.api_token_key_required` above: `capture.SealSecret` returned `capture.ErrKeyRequired` sealing a non-empty `api_token` on a disk-backed store with no encryption key. Mapped from the shared `capture.ErrKeyRequired`; before #85 it had no row here (nor in `sharedErrorMap`) and fell through to the 500 `application.request_failed` fallback below |
| `application.proxy_listen_port_invalid` | 400 |
| `application.proxy_excluded_port_conflict`, `application.proxy_entry_scheme`, `application.proxy_listen_port_conflict` | **409** — the request shape is valid, it conflicts with the target's own state |
| unmapped | 500 `runtime_spec.request_failed` |

The manual start and stop (`POST …/runtime/start`, `…/runtime/stop`) answer the
spec PUT's authorization and benchmark refusals above, and these codes of their own:

| Code | Status |
|---|---|
| `runtime.admin_stopped` | 409 — start of a spec pinned as stopped (`force_stopped`) |
| `runtime.max_instances_reached` | 409 — start with no free index below the spec's `max_instances` |
| `runtime.agent_feature_missing` | 409 — the agent does not declare the feature the action needs; `error.feature` names it (`runtime_ensure`, `runtime_instances` for an instance k ≥ 1, `runtime_stop`) |
| `runtime.instance_invalid` | 400 — stop without an `instance`, or one outside 0–63 |
| `runtime.agent_unavailable` | 503 — the agent has not reported since the gateway started, or could not be reached |
| `runtime.agent_timeout` | 504 — the agent call's deadline ran out |
| `runtime.agent_error` | 502 — any other agent failure, a router code this gateway does not know included |
| `runtime.action_failed` | 500 — a store read failed while the start picked its instance |
| the agent's `runtime.instance_no_capacity`, `.instance_demand_unknown`, `.instance_protected`, `.instance_not_highest` | 409 — passed through |
| the agent's `runtime.model_not_managed` | 404 — passed through |
| the agent's `runtime.admission_blocked` / `.start_timeout` / `.start_failed`, `.not_permitted`, `.upstream_gone` | 503 / 504 / 502 — passed through |
| the agent's `runtime.cluster_not_ready`, `.cluster_member_unreachable` / `.cluster_member_in_use` | 503 / 409 — passed through |
| `runtime.cluster_start_failed` | 502 — a cluster head's members-first start failed; `error.cause` is the cause's code (the agent's code, the specific one its telemetry reported, or `runtime.cluster_config_unacknowledged` when an agent did not acknowledge a document carrying its part in time) and `error.position` the failing member's position, or `error.head: true`. The head then cools down; a cause of `runtime.rpc_unsupported_build`, `.cluster_version_mismatch`, `.device_backend_mismatch` or `.rpc_device_count_mismatch` blocks automatic starts until the head's runtime document changes. A manual start overrides both |
| `runtime.cluster_member_unused` | 502 — the head started but the member at `error.position` never reported its hold within the head's startup timeout plus 30 s; the head was stopped |
| `runtime.cluster_unavailable` | 409 — the cluster cannot start: `error.cause` is the reason the runtime documents withhold it (`runtime.cluster_*`, `runtime.cluster_head_disabled`), `runtime_spec.not_found`, or `runtime.action_failed` (a store read failed; the details are logged, never answered). **503** when `error.cause` is `runtime.cluster_start_cancelled` (a stop or the shutdown ended the start; nothing cools down) or `runtime.cluster_stopping` (a stop of the head is under way) |

The application endpoints' unmapped fallback is **500 `application.request_failed`**
(`writePortalApplicationError`), not the `runtime_spec.request_failed` in the row
above. `application.proxy_listen_port_invalid` and
`application.proxy_listen_port_conflict` have existed as service sentinels since
migration 59 but appeared in neither `portalApplicationErrRows` nor
`sharedErrorMap`, so both fell through to that 500 until this branch mapped them
— a caller's own bad port reported as a server fault. A direct API consumer that
sends `proxy_listen_port` therefore sees 400/409 where it used to see 500; the
portal form never sends the field, so no first-party consumer changes.
`proxy_excluded_port_conflict` and `proxy_entry_scheme` are new with the
per-application proxy opt-out ([certificates-tls §7](../cross-cutting/certificates-tls.md#7-automatic-https-switch-of-applications)).
`application.api_token_key_required` is the same class fixed again by #85:
`capture.ErrKeyRequired` had a row on the runtime-spec table but none here, so an
`api_token` write on a keyless disk store fell through to that 500 while the
runtime-spec surface already answered 400 — a consumer that sets `api_token` now
sees the same 400 on both surfaces.

`application.server_agent_exists` (message `server already has a server_agent
application`) is returned by both the application **create** (POST) and
**update** (PATCH) endpoints, since retyping an existing application is the easy
way past a create-only gate.

The spec PUT's validation, all applied **before any mutation**: `binary` is
required and must be **absolute under Go's `filepath.IsAbs` for *either* target
platform**: POSIX (`/opt/llama/llama-server`) or Windows (a drive letter with
either separator, `C:\llama\llama-server.exe` / `c:/llama/…`; the UNC form
`\\host\share\…`; the `\\?\` / `\\.\` / `\??\` device forms). Refused: the empty
string, a relative path, a **drive-relative** path (`C:foo`, `c:`), and a
**root-relative** one (`\foo`, `\` — rooted on the current drive, so it names no
volume). The gateway is OS-agnostic and cannot execute the path, so this rule is
the **early-feedback mirror** of the agent's own `filepath.IsAbs` check
([§3.1](../cross-cutting/agent-runtime-manager.md#31-the-agent-local-policy)),
which remains the authority — deliberately neither stricter (a POSIX-only
`HasPrefix(binary, "/")` made a Windows AI server unconfigurable through the
portal) nor laxer (a spec the portal accepts and the agent then refuses becomes
a terminal `not_permitted` instead of a form error). Every tuning integer
(`listen_port`,
`health_timeout_seconds`, `startup_timeout_seconds`, `idle_timeout_seconds`,
`admission_wait_timeout_seconds`, and the spec-level `ram_estimate_mb`) must be
`>= 0`; `admin_state` must be one of the three valid values; GPU index `>= 0`,
unique, `vram_estimate_mb >= 0`; and env **keys** must match `^[A-Z_][A-Z0-9_]*$`.

`RuntimeSpecDTO`/`PutRuntimeSpecRequest` carry `execution_mode` and `wsl_distro`
(#381, migration 109, [Agent-Managed Model Runtime
§3.8](../cross-cutting/agent-runtime-manager.md#38-execution-modes-wsl2)). The GET
always answers `native` or `wsl`, never `""` (a stored `""` reads as `native`). On
the PUT an omitted or `""` mode stores `native`, and a native spec stores `""` as
its distro whatever the request carried. The pair is the **newest** of the
request's own shape checks (`validateRuntimeSpecRequest`) and so runs **last**
among them, so it cannot change the answer to a body that was already invalid for
an older reason; the checks that read the store (a cluster head's, [RPC cluster
save refusals](#rpc-cluster-save-refusals)) still follow it. For `wsl`, in this order:
`wsl_distro` (trimmed) must match `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`
(`runtime_spec.wsl_distro_invalid`); `binary` must start with `/`, and a
non-empty `work_dir` too, since both name paths inside the distro
(`runtime_spec.wsl_path_not_linux`; `binary` must still pass the absolute-path
rule above, which a Linux path does); and the spec may not be an RPC cluster head
(`runtime_spec.wsl_cluster_unsupported`). Any other mode is
`runtime_spec.execution_mode_invalid`. A `wsl` spec saved for a server whose
agent does not declare `runtime_exec_wsl` is stored, but not pushed (below).

`RuntimeSpecDTO`/`PutRuntimeSpecRequest` carry `process_tree` (#424, migration 113,
[Agent-Managed Model Runtime
§3.9](../cross-cutting/agent-runtime-manager.md#39-the-windows-process-tree-process_tree),
[ADR-111](../09-architecture-decisions.md#adr-111--strata-one-type-string-for-an-application-and-a-runtime-spec-a-main-last-gpu-placeholder-and-an-opt-in-windows-job-object-process-tree)): `direct` (the
default) or `job`, the opt-in Windows job-object tree for a native spec. The GET never
answers `""` (a stored `""` reads as `direct`); on the PUT an omitted or `""` value stores
`direct`, and the field is part of the full-document replace, so a client that omits it
resets a job spec to `direct`. Any other value is `runtime_spec.process_tree_invalid` (400),
checked after the execution mode, so older refusals keep their answers. An operator's write
that moves a spec into `job` (a new spec, or one not stored as `job`) is refused with
`runtime_spec.process_tree_unsupported` (400) when the server's reported OS is not
`windows`, or its agent has declared its features since the gateway started without
`runtime_process_tree_job`; this is the last check of the operator path. When either fact
is still unknown and neither known fact refuses, the save succeeds and the warnings
endpoint reports `process_tree_agent_unknown`. A re-save of a spec already stored as `job`
(the portal's override buttons re-send the whole spec) is never refused; on an agent known
to lack support the warnings endpoint reports `process_tree_agent_unsupported`. A `wsl` spec may store `job`; it has no effect there.
The pushed agent document carries `process_tree` only for a `job` spec (absent means
`direct`), and carries `api_token_header` beside a non-empty `api_token`: the effective
header name the agent's own child probes use for the token (empty means `Authorization:
Bearer`; [Agent-Managed Model Runtime
§3.2](../cross-cutting/agent-runtime-manager.md#the-runtime-spec-api-token-a-deliberate-one-off-exception-to-no-secret-enters-the-gateway)).

`RuntimeSpecDTO`/`PutRuntimeSpecRequest` carry `visible_devices_mode`
(`"env"` | `"args"`, empty on the request defaults to `"env"` in
`validateRuntimeSpecRequest`, and the GET always echoes the resolved value,
never empty).
`set_visible_devices` adds four refusals of its own, all returned **before any
mutation** and all validated regardless of whether `set_visible_devices` is
even on for the mode-value check:
`runtime_spec.visible_devices_mode_invalid` when `visible_devices_mode` is
neither `env` nor `args`; `runtime_spec.visible_devices_no_gpus` when the
option is on with an empty `gpus` (an empty visibility value hides *every*
card rather than restricting none); `runtime_spec.visible_devices_conflict`
when the option is on while `env` already sets one of
`CUDA_VISIBLE_DEVICES` / `ROCR_VISIBLE_DEVICES` / `HIP_VISIBLE_DEVICES`
(compared case-insensitively, and refused in **both** modes — the mode
changes what the agent injects, never whether a hand-set entry may coexist
with the option); and
`runtime_spec.visible_devices_args_no_placeholder` when the option is on,
`visible_devices_mode` is `args`, and neither `args` nor any config file's
content contains one of `${CUDA_DEVICES}` / `${VULKAN_DEVICES}` /
`${METAL_DEVICES}` / `${DEVICES}` / `${HOST_GPU_IDS}` /
`${HOST_GPU_IDS_MAIN_LAST}`. All four rules
are **vendor-independent** — this gateway cannot know the target host's
hardware. Of the four, only the two that predate the mode split — the
empty-`gpus` refusal and the hand-set conflict — are re-enforced by the agent
again at launch, which is what covers the file-mode path that never reaches
this endpoint; the two mode rules (`visible_devices_mode_invalid`,
`visible_devices_args_no_placeholder`) are **portal-only**, and the agent
instead degrades an unknown or empty `visible_devices_mode` to `env` rather
than refusing it. See
[agent-runtime-manager.md §3.3](../cross-cutting/agent-runtime-manager.md#33-set_visible_devices-turning-the-gpu-list-into-an-enforcement).

`RuntimeSpecDTO`/`PutRuntimeSpecRequest` carry `type` (`""` | `"vllm"` |
`"llama_cpp"` | `"tgi"` | `"ollama"` | `"stable_diffusion_cpp"` | `"audio_cpp"` |
`"vllm_sr"` | `"sglang"` | `"sglang_omni"` | `"strata"` | `"custom"`, empty = auto-detect from `binary`) and the operator's own raw
`metrics_path`/`context_probe_path` overrides (empty = use the resolved type's own default). The **GET**
response additionally echoes three **read-only** fields —
`effective_type`, `resolved_metrics_path`, `resolved_context_probe_path` —
the outcome of `routing.EffectiveRuntimeSpecType` +
`routing.DeriveProbePaths` against the stored `type`/overrides, so a client
relying on auto-detect can render what the agent will actually use without
recomputing the per-type table itself; these three are never accepted on the
PUT. A fourth read-only echo, **`role`**, is the spec's derived model role
(`asr`, `tts`, `image`, `embedding`, `reranker`, `chat` or `other`, never empty;
`routing.DeriveRole` over the effective type and the yes verdicts of the spec's
mapping, [ADR-088](../09-architecture-decisions.md#adr-088--a-model-has-one-derived-role-one-value-is-both-the-editor-group-and-the-eviction-type)): present on the GET (including the synthesized
document of an unconfigured mapping, derived from the empty spec's `custom` type
and the mapping's verdicts), on the PUT response and on the benchmark admin-state
write-back, and **never accepted on a write** (`PutRuntimeSpecRequest` has no such
member and a stale client that sends one has it ignored). It is derived on every
read and stored nowhere, so a verdict change moves it; the co-residency editor
groups by it. `runtime_spec.type_invalid` (400) rejects a `type` that is neither empty
(auto-detect) nor one of the eleven named kinds above, checked before any
mutation like every other spec validation rule. See [Agent-Managed Model
Runtime
§3.4](../cross-cutting/agent-runtime-manager.md#34-runtime-server-kind-and-per-kind-probe-path-derivation).

`RuntimeSpecDTO`/`PutRuntimeSpecRequest` carry `config_files`, an array of
`{name, content}` objects (issue #257, [ADR-066](../09-architecture-decisions.md#adr-066--agent-provisioned-config-files-one-child-per-spec-a-0n-config-files-facet-written-to-an-agent-owned-directory-a-config_dir-placeholder-and-non-secret-content-only)): up to 16 plain-text files the
agent writes into its own per-instance directory before it launches the child, which
the spec's `args`/`env` reach through the `${CONFIG_DIR}` placeholder
([Agent-Managed Model Runtime §3.5](../cross-cutting/agent-runtime-manager.md#35-config-files-the-agent-writes-before-it-launches-the-child)). The **GET** response always carries the
array (`[]` for none, never `null`). The PUT is a full document like every other
field, so an **absent** `config_files` clears the stored set — a client that
builds a body from a loaded spec must carry it through. `content` may use the
non-secret placeholders (`${PORT}`, `${MODEL}`, `${HOST_GPU_IDS}`, the three
`*_DEVICES` lists, `${CONFIG_DIR}`) and never `${API_TOKEN}` or `${AGENT_ENV:…}`.
`runtime_spec.config_files_invalid` (400) rejects a list with more than 16 files; a
`name` that is not a single file name (separator of either OS, `:`, `.`/`..`,
blank, control character) or repeats another case-insensitively; a `content` over
64 KiB; or a content naming one of the two secret placeholders. Its message names
the file and the rule, **never the content**, and the check runs before any
mutation like every other spec validation rule.

`RuntimeSpecDTO`/`PutRuntimeSpecRequest` carry `log_files` (#430, migration 118), an
array of `{name, path}` objects: up to four log files the agent tails into streams of
their own for the live-log view and `last_error.log_file_tails`
([Agent-Managed Model Runtime §14.9](../cross-cutting/agent-runtime-manager.md#149-log-files)).
The **GET** response always carries the array (`[]` for none, never `null`). Like
`config_files`, an **absent** `log_files` in the PUT clears the stored set, so a client that builds a body from a loaded spec must carry it through.
`runtime_spec.log_files_invalid` (400), the last spec validation in order, rejects a
list with more than four entries; a `name` that does not match
`^[A-Za-z0-9._-]{1,32}$`, is `process` in any case, or repeats another
case-insensitively; an empty `path`, one over 1024 bytes, one with a control
character, or one naming `${API_TOKEN}` or `${AGENT_ENV:…}`; and a `path` that neither
starts with `${CONFIG_DIR}` followed by `/`, `\` or the end, nor is an absolute POSIX
or Windows path; and a `path` that is exactly `${CONFIG_DIR}/<name>` or
`${CONFIG_DIR}\<name>` where `<name>` is one of the request's `config_files` names,
compared case-insensitively (the agent removes a log file there before every start,
which would delete the config file). Its message names the entry (by position or name) and the rule,
**never the path**. These are early-feedback rules: which files the agent actually
reads is decided on the agent, by its own policy and the agent-local
`runtime_allowed_log_dirs`, which the gateway never sees.

`RuntimeSpecDTO` additionally carries the runtime-spec **API token** fields —
see [agent-runtime-manager.md](../cross-cutting/agent-runtime-manager.md#the-runtime-spec-api-token-a-deliberate-one-off-exception-to-no-secret-enters-the-gateway)
for the four modes and the security posture, and
[Data Model §4](data-model.md#runtime-spec-api-token) for the underlying
columns. On the **GET** response: `api_token_mode` (`"app"` | `"set"` |
`"random"` | `"off"`, default `"app"`), `api_token_set` (presence of a
per-spec `set`/`random` token — the value is never on the wire),
`api_token_header_source` (`"app"` | `"custom"`), `api_token_header` (the
custom header, empty ⇒ `Authorization: Bearer`), and two **read-only echoes**
of the parent application's own token state — `app_api_token_set` and
`app_api_token_header` — so the portal can render the header a spec inherits
under `app`-sourced mode and the "application has no token ⇒ auth is off for
this mapping" hint without a second round-trip. On the **PUT** request:
`api_token_mode`/`api_token_header_source`/`api_token_header` (blank on the
request defaults both mode and header source to `"app"`, mirroring
`visible_devices_mode`'s empty→`env`); `api_token` is the same **write-only
sentinel** shape as `applications.api_token` —
`nil`/absent keeps the stored token, `""` clears it, a value replaces and
reseals it — and `api_token_rotate: true` under mode `random` forces a fresh
server-generated value regardless of what `api_token` carries. `api_token`
and `api_token_rotate` are the only two spec fields excluded from the
"full-document replace" rule's literal reading: every other field is applied
verbatim from the request, these two are write-only instructions rather than
stored values, so a GET response can never round-trip back into a PUT request
unmodified the way it can for the rest of the spec.

Validation, mirroring the `${..._DEVICES}`/`visible_devices_mode` shape
above and returned **before any mutation**: `runtime_spec.api_token_mode_invalid` when
`api_token_mode` is outside the four values;
`runtime_spec.api_token_no_placeholder` when the mode is `set` or `random`
but the literal `${API_TOKEN}` appears in neither an `env` value nor `args`
— **scoped to `set`/`random` only**, so a pre-feature spec now defaulted to
`app` is never tripped by it, and `${API_TOKEN}` in `args` is accepted here
(it is a portal *warning*, not a 400 — see agent-runtime-manager.md);
`runtime_spec.api_token_placeholder_without_mode` when `${API_TOKEN}` is
used while `api_token_mode` is `off` — the one mode where the placeholder
can never resolve; and `runtime_spec.api_token_header_invalid` when
`api_token_header_source` is outside `{app, custom}`, or `custom` pairs with
an `api_token_header` that fails the application token's own header-name
shape check (token characters, no colon or space; empty is valid and means
Bearer). There is deliberately **no** "app-mode-with-no-app-token" error —
that combination is valid and means auth is off for this mapping, exactly
like the application itself. A `set` write or a `random` generation on a
disk-backed store with no encryption key fails closed as
`runtime_spec.api_token_key_required` (`capture.ErrKeyRequired`), checked
**before any persist** so no half-written mode or plaintext `plain:` token
ever lands — `Rotate` follows the identical gate.

**Env values are never validated** —
that is load-bearing, since validating them would break the `${AGENT_ENV:NAME}`,
`${PORT}`, `${MODEL}`, `${HOST_GPU_IDS}`, `${CONFIG_DIR}` and `${CUDA_DEVICES}`/
`${VULKAN_DEVICES}`/`${METAL_DEVICES}` placeholder mechanism, and it means an env key naming an
agent-reserved base variable (`PATH`, `HOME`, `USERPROFILE`, `LOCALAPPDATA`,
`SYSTEMROOT`, `WINDIR`) and `${AGENT_ENV:OP_AGENT_*}` references are *accepted
and persisted* here, with the real refusal happening agent-side at process
start. Defaults applied on
zero/empty: `health_path` by the spec's **effective** type (the explicit
`type`, else the one detected from `binary`): `/v1/models` for
`stable_diffusion_cpp`, whose server answers `/health` with 404, else
`/health` (audio.cpp serves `/health`, so `audio_cpp` takes the stock default); `health_timeout_seconds` 5; `startup_timeout_seconds` 180. A
duplicate GPU (the same vendor and index; an empty vendor and the server's legacy
vendor at one index count as one card, while NVIDIA 0 and AMD 0 are two) is
refused as a **whole-write failure, not deduped**, so no filled-in row is silently discarded.

#### API-variant endpoint modes (`responses_mode` / `messages_mode`)

`ApplicationDTO`/`CreateApplicationRequest`/`UpdateApplicationRequest` and
`RuntimeSpecDTO`/`PutRuntimeSpecRequest` each carry a `responses_mode`/
`messages_mode` string pair (`disabled` | `translate` | `passthrough`), which
replaced the two `native_responses`/`native_messages` booleans; the
runtime-spec shapes additionally carry `api_flavors` (a subset of
`["openai","anthropic","openai_images","openai_audio","decisions"]`, the same shape and vocabulary as the
application DTO's).
Full semantics — the effective-served rule, why a `server_agent` model's
resolved spec is the sole authority for its own trio, and the dispatch-time
404 — are in [Compatibility & Inference
§6](../cross-cutting/compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough)
and [Agent-Managed Model Runtime
§11.5](../cross-cutting/agent-runtime-manager.md#115-what-each-remaining-tab-shows).
Wire notes a client must know:

- **Create, and every runtime-spec write** (`CreateApplicationRequest`,
  `PutRuntimeSpecRequest`): an absent or blank mode defaults to `passthrough`;
  an absent or empty `api_flavors` on the runtime-spec shape defaults to the
  two text flavors, `openai` and `anthropic` (never `openai_images`, `openai_audio` or `decisions`) — the
  same "every supported upstream now serves both endpoints" default the
  application side has always used. An unrecognized mode or flavor is
  rejected before any write.
- **Update** (`UpdateApplicationRequest`): the two modes are `*string`,
  keep-if-absent like every other pointer field on this DTO — but unlike a
  plain optional string there is no "clear to empty" for a three-state enum:
  a **present** pointer must name one of the three values, and an explicit
  `""` is rejected exactly like an unrecognized string rather than read as
  "leave unchanged" or "reset to default".
- `PutRuntimeSpecRequest` is a full-document replace like the rest of this
  surface (conventions above): a PUT that omits the trio does **not** inherit
  the parent application's current values — it gets the same
  passthrough/both-flavors default a brand-new application would. The portal
  form performs the "start from the parent application's current values"
  snapshot itself, once, when a spec's first write is opened — the create
  form, or Edit of a mapping that has no spec yet
  ([Agent-Managed Model Runtime
  §11.5](../cross-cutting/agent-runtime-manager.md#115-what-each-remaining-tab-shows));
  a direct API client gets no such convenience. That snapshot has one
  exception: `openai_images` and `openai_audio` are left out of it, UNLESS the
  parent's flavors are exactly `[openai_images]` (or `[openai_audio]`), in which
  case it is snapshotted as is (see §11.5 for why — dropping it there would leave
  every flavor unticked, which the form refuses to save).
- **`responses_live_timings_enabled`** is a separate opt-in that rides the
  same two surfaces: it is a `bool` on `ApplicationDTO` and on
  `RuntimeSpecDTO`, and a `*bool` on `CreateApplicationRequest`,
  `UpdateApplicationRequest` and `PutRuntimeSpecRequest`. It is **orthogonal
  to `responses_mode`**, not a fourth value of it, and it is offered on the
  Responses side only — there is no `/v1/messages` equivalent.
  - **What the value does.** On a **streaming** `/v1/responses` request that this
    application — or, for a `server_agent` model, its runtime spec — serves in
    `passthrough` mode to a `llama_cpp` upstream, the gateway adds
    `"timings_per_token": true` to the body it forwards. llama.cpp then attaches
    a `timings` object to the partial frames, and the running-connections panel
    shows an upstream-reported output-token count and — once the first
    timings-bearing partial carries a positive rate — an upstream-reported
    tokens/sec for the whole request, instead of a blank cell. Until that first
    rate arrives the row carries the exact count with a `gateway`-labelled rate
    derived over it. **The count's column ships hidden**: an operator who has
    never changed that panel's columns sees the rate cell fill and no count
    column at all until they reveal `Generated (live)` from the panel's column
    menu. The stored value is resolved onto the request's routing target
    spec-over-application, the same precedence `responses_mode` uses. **Five
    conditions gate the injection, a sixth is ANDed at the call site, and
    nothing retries without it** — an upstream that rejects the key answers that
    client's request with its own 4xx, and the gateway then records the refusal
    in its rejection memo (the sixth condition), so both endpoints stop asking
    that mapping for the memo's 5-minute TTL rather than earning a 4xx per
    request
    ([Telemetry, Usage & Observability
    §8.4.3](../cross-cutting/telemetry-usage-observability.md#843-running-connections-active-requests)).
    A body that already carries `timings_per_token`, `true` **or** `false`, is
    forwarded unchanged, so a client that sends `false` makes the flag
    ineffective for its own requests. Nothing else about the request changes,
    and no response field the client sees is removed or rewritten — the client
    receives llama.cpp's frames as llama.cpp emits them, extra `timings` objects
    included. **While the flag is on, an encrypted payload capture for such a
    request shows the body the CLIENT sent, not the body that was sent
    upstream**; the injection is recorded on the gateway's per-request **debug**
    log line instead (visible only once the log level is raised), while an
    upstream 400/422 answered to an injected body is announced at **Warn**, which
    a default deployment does print.
  - On all three request shapes **absent is not the same as `false`**. Absent
    on a create — or on a **first** spec write, which is what a full-document
    upsert means by "create" — takes the kind-dependent default: `true` for
    `llama_cpp`, `false` for every other kind. An explicit `false` is a
    deliberate off, honoured on any kind. `vllm` was on that list until
    2026-09-12, when a streamed vLLM `/v1/responses` request carrying
    `timings_per_token` was measured to produce 48 frames and **no** `timings`
    object at all: vLLM accepts the key and does nothing with it, so the
    default promised a figure that never arrives — and, for the same reason,
    an explicit `true` on a `vllm` application or on a spec whose effective
    type is `vllm` is now **refused** by the same three error codes below.
    Nothing pins that refusal on `vllm` by name, deliberately: it is two
    already-pinned facts composed. The predicate answers `false` for `vllm`
    (`TestLiveTimingsCapableKind`, with `TestLiveTimingsCapableKindsSizeIsPinned`
    on the set's size), and each refusal arm is a kind-generic read of that one
    predicate, pinned per code on another incapable kind —
    `TestCreateApplicationResponsesLiveTimingsRejectsTrueOnAnIncapableKind`
    (400),
    `TestUpdateApplicationResponsesLiveTimingsRejectsTrueOnAStoredIncapableKind`
    (409) and
    `TestPutRuntimeSpecResponsesLiveTimingsRejectsTrueOnAnIncapableKind` (400).
    A `vllm` copy of any of them would be a third instance of one rule. What
    that composition cannot survive is a **kind-specific** arm added to any of
    those three paths: every test named here would stay green while this
    sentence quietly stopped being true. The gateway's own shape clause for the
    `/v1/chat/completions` live-progress parameters still lists `vllm`; the two
    lists are no longer one list.
  - Absent on an update keeps the stored value, **except** that it is
    **cleared** whenever the *resulting* type cannot honour the flag. That is
    a property of the row the write leaves behind, not of a retype: an
    application `PATCH` that sends no `type` at all still clears a stored
    `true` when the application's own type is incapable (the clear reads the
    post-mutation type, unguarded by whether the request sent one — pinned by
    `TestUpdateApplicationLiveTimingsClearIsAPropertyOfTheStoredRowNotTheRequest`),
    and a spec `PUT` clears one whenever its **effective** type — the explicit
    `type` when set, else detected from `binary` — is not capable.
  - An explicit `true` against such a resulting type is **refused**, never
    stored as `false`, so a caller always ends up with either the value it
    asked for or an error naming the kind that refused it.
  - The refusal's status depends on where the offending type came from:
    **400** when the request supplied it (every create, an application `PATCH`
    that also sends `type`, and every runtime-spec `PUT`, which always
    restates its own `type`/`binary`), and **409** on the one shape where it
    did not — an application `PATCH` that asserts the flag while sending no
    `type`, which is well-formed and conflicts only with stored state.

New stable error codes:

| Code | Status | Source |
|---|---|---|
| `responses.endpoint_disabled` | 404 | an inference request to `/v1/responses` resolved to an application/spec whose effective `responses_mode` is `disabled` — an inference-time rejection, never returned by a portal write ([Compatibility & Inference §13](../cross-cutting/compatibility-and-inference.md#13-errors)) |
| `messages.endpoint_disabled` | 404 | the `/v1/messages` analogue |
| `application.endpoint_mode_invalid` | 400 | `CreateApplicationRequest`/`UpdateApplicationRequest` carries an unrecognized `responses_mode`/`messages_mode` |
| `runtime_spec.endpoint_mode_invalid` | 400 | `PutRuntimeSpecRequest` carries an unrecognized `responses_mode`/`messages_mode` |
| `runtime_spec.flavor_invalid` | 400 | `PutRuntimeSpecRequest.api_flavors` carries a value other than `openai`/`anthropic`/`openai_images`/`openai_audio`/`decisions` |
| `application.responses_live_timings_unsupported` | 400 | the request sent an incapable `type` alongside `responses_live_timings_enabled: true` — every create, whose `type` is always the request's own, and a `PATCH` that sends both. The message names the type |
| `application.responses_live_timings_conflict` | 409 | a `PATCH` asserts `responses_live_timings_enabled: true`, sends no `type`, and the application's **stored** type cannot honour it: the request is well-formed and conflicts with the application's own state. The message names that stored type |
| `runtime_spec.responses_live_timings_unsupported` | 400 | a spec `PUT` asserts `true` and its **effective** type — the explicit `type` when set, else detected from `binary` — cannot honour it. The message names the effective type, which may be one the caller never typed. There is no 409 on this surface: a spec `PUT` is a full document and always carries the type it is judged against |

All eight codes above are wired end to end and answer the listed status.
`internal/portal.Service` returns the three validation sentinels
(`ErrApplicationEndpointModeInvalid`, `ErrRuntimeSpecEndpointModeInvalid`,
`ErrRuntimeSpecFlavorInvalid`), and each is mapped to 400 in the corresponding
gateway HTTP error-code table — the first in `portalApplicationErrRows`, the
other two in `portalRuntimeSpecErrRows` — mirroring
`application.flavor_invalid`, which was already wired the same way. This
closed the same class of gap this document already records having found and
fixed once, for `application.proxy_listen_port_invalid`/`_conflict` (above): a
service-layer sentinel existed and was unit-tested at the `internal/portal`
level without initially being added to the gateway's HTTP error-code table, so
a request that tripped one of the three fell through to the generic 500
fallback instead (`application.request_failed` for the application write,
`runtime_spec.request_failed` for the runtime-spec write) until the rows
above were added. The three live-timings codes are wired on the same pattern:
`internal/portal.Service` returns
`ErrApplicationResponsesLiveTimingsUnsupported`,
`ErrApplicationResponsesLiveTimingsConflict` and
`ErrRuntimeSpecResponsesLiveTimingsUnsupported`, mapped in
`portalApplicationErrRows` (400 and 409) and `portalRuntimeSpecErrRows` (400)
— each of those three rows with an `msgFn` rather than a static `msg`, so the
message names the offending type.

#### Decision endpoint modes (`decisions_mode` / `systemone_mode`)

`ApplicationDTO`/`CreateApplicationRequest`/`UpdateApplicationRequest` and
`RuntimeSpecDTO`/`PutRuntimeSpecRequest` carry a second pair of mode strings beside
`responses_mode`/`messages_mode` ([ADR-098](../09-architecture-decisions.md#adr-098--openai-decisions-a-request-flavor-decision-modes-a-probe-written-decision_openai-capability-and-a-system-one-translator-phase-2-of-373), migration 107): `decisions_mode` for
`POST /v1/decisions` (`auto` | `translate` | `passthrough` | `emulate` | `disabled`, default `auto`) and
`systemone_mode` for `POST /v1/systemone` (the same five values, `emulate` since [ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380) part 2; default `auto` since
[ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373), Phase 4: new rows of every type default to `auto`, existing rows keep their stored
`passthrough`, and no migration was needed). Both only apply while the
`decisions` flavor is declared. The effective value, the candidacy and post-resolve rules
and the route table are in [Compatibility & Inference
§6](../cross-cutting/compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough)
and [§3.10](../cross-cutting/compatibility-and-inference.md#310-openai-decisions). Wire
notes:

- **Create and every runtime-spec write**: an absent or blank mode defaults to `auto` /
  `auto`. A value outside the field's own set (any unrecognized string, for either field) is rejected before any write with
  `application.endpoint_mode_invalid` / `runtime_spec.endpoint_mode_invalid`, the codes of
  the first pair.
- **Update** (`UpdateApplicationRequest`): both are `*string`, keep-if-absent; a present
  pointer must name a valid value, and an explicit `""` is rejected, as for the first pair.
- `PutRuntimeSpecRequest` is a full-document replace: a PUT that omits the pair gets
  `auto` / `auto`, not the parent application's values.
- **`passthrough` is refused for `llama_cpp`** (no `/v1/decisions` route) **and for `vllm_sr`** (its `/v1/decisions` is the System One alias, [ADR-099](../09-architecture-decisions.md#adr-099--vllm-semantic-router-an-engine-mode-application-type-and-an-agent-launched-vllm-srun-runtime-spec-type-the-gateway-warns-on-an-unsupported-api_version-and-never-refuses-phase-3-of-373)): on an
  application create, or an update that sends `type`, as `application.decisions_passthrough_unsupported`
  (400); on an update that sends **no** `type` while the **stored** type is `llama_cpp`, `vllm_sr` or `strata`, as
  `application.decisions_passthrough_conflict` (409, the live-timings rule); on a spec PUT
  whose **effective** type is `llama_cpp`, `vllm_sr` or `strata`, as `runtime_spec.decisions_passthrough_unsupported`
  (400). The route itself also follows the effective kind: for `llama_cpp`, `vllm_sr` and `strata` a `decision_openai` verdict is ignored (`auto` translates; a stale forced `passthrough` is `404 routing.model_not_capable`), and the mapping DTO's `decisions_route` reads the same function. Other types are not guarded here; the probe, not the save, decides per model whether a
  server answers natively. A stored `passthrough` on an application that is **retyped** to
  `llama_cpp`, `vllm_sr` or `strata` without a new `decisions_mode` is reset to `auto`, not refused.
- **`systemone_mode: translate` is refused for the same two types**, because they have no OpenAI
  `/v1/decisions` to translate to: `application.systemone_translate_unsupported` (400, on a create or an
  update that sends `type`), `application.systemone_translate_conflict` (409, the stored type) and
  `runtime_spec.systemone_translate_unsupported` (400, a spec PUT of that effective type). A stored `translate` on an
  application retyped to one of them without a new `systemone_mode` is reset to `auto`. The route itself ignores a
  `decision_openai` verdict for them as well (`routing.EffectiveSystemOneRoute`).
- **A save that sends both** `decisions_mode: passthrough` and `systemone_mode: translate` for one of those types is refused once, with a single
  message naming both modes; the status and code are the decisions row's (`application.decisions_passthrough_unsupported` 400,
  `application.decisions_passthrough_conflict` 409, `runtime_spec.decisions_passthrough_unsupported` 400).
- **`emulate`** ([decision emulation](#decision-emulation)) is accepted by both fields and by neither `responses_mode` nor
  `messages_mode` (`*.endpoint_mode_invalid`). It is **refused for a type that is not `routing.DecisionEmulationCapableKind`** (capable:
  `vllm`, `llama_cpp`, `llama_swap`, `litellm`, `ollama`, and the spec types `sglang`, `tgi`, `custom`; refused among others for `vllm_sr`,
  `strata`, `stable_diffusion_cpp`, `audio_cpp`, `sglang_omni` and the `server_agent` application type, whose emulation is set on the
  runtime spec): `application.decision_emulation_unsupported` (400, a create or an update that sends `type`),
  `application.decision_emulation_conflict` (409, the stored type) and `runtime_spec.decision_emulation_unsupported` (400, a spec PUT whose
  effective type, read with the args, cannot emulate: `sglang serve --model-type omni` is `sglang_omni`). One code covers both fields, the
  message names the refused mode or both. A stored `emulate` on an application retyped to such a type without a new mode is reset to `auto`.
- **The mapping DTO** carries `decisions_route` and `systemone_route` (above; `"emulate"` for a stored `emulate` on a capable kind,
  independent of any token) and the model DTO `decision_openai`;
  the portal's application and runtime-spec forms offer both selects (`passthrough` is not
  offered for `llama_cpp`, `vllm_sr` or `strata` types, nor `translate` on the System One select, and both selects are disabled while the `decisions` flavor is
  unticked), the mapping form offers a `decision_openai` verdict select (`yes` or unknown;
  `no` is reserved for the probe) and shows the route.

| Code | Status | Source |
|---|---|---|
| `decisions.endpoint_disabled` | 404 | an inference request to `/v1/decisions` resolved to a target whose effective `decisions_mode` is `disabled`; never returned by a portal write |
| `systemone.endpoint_disabled` | 404 | the `/v1/systemone` analogue, for a resolved `server_agent` spec with `systemone_mode: disabled` |
| `systemone.refused` | 422 | the translate route's OpenAI Decisions upstream refused one or more questions; the error object's `type` is `refusal` (other decision errors keep `upstream_error`) |
| `application.decisions_passthrough_unsupported` | 400 | `decisions_mode: passthrough` with a `llama_cpp`, `vllm_sr` or `strata` type the request itself supplied (create, or update that sends `type`) |
| `application.decisions_passthrough_conflict` | 409 | the same refusal where the `llama_cpp`, `vllm_sr` or `strata` type is the stored one and the update sends no `type` |
| `runtime_spec.decisions_passthrough_unsupported` | 400 | a spec PUT with `decisions_mode: passthrough` whose effective type is `llama_cpp`, `vllm_sr` or `strata` |
| `application.systemone_translate_unsupported` | 400 | `systemone_mode: translate` with a `llama_cpp`, `vllm_sr` or `strata` type the request itself supplied (create, or update that sends `type`) |
| `application.systemone_translate_conflict` | 409 | the same refusal where the `llama_cpp`, `vllm_sr` or `strata` type is the stored one and the update sends no `type` |
| `runtime_spec.systemone_translate_unsupported` | 400 | a spec PUT with `systemone_mode: translate` whose effective type is `llama_cpp`, `vllm_sr` or `strata` |
| `application.decision_emulation_unsupported` | 400 | `decisions_mode` or `systemone_mode` `emulate` with a type the request itself supplied that is not `routing.DecisionEmulationCapableKind` (create, or update that sends `type`) |
| `application.decision_emulation_conflict` | 409 | the same refusal where the incapable type is the stored one and the update sends no `type` |
| `runtime_spec.decision_emulation_unsupported` | 400 | a spec PUT with `decisions_mode` or `systemone_mode` `emulate` whose effective type (read with the args) is not `routing.DecisionEmulationCapableKind` |

The request-side codes of `/v1/decisions` (`decisions.model_required`, `decisions.questions_required`,
`decisions.stream_unsupported`, `decisions.input_unsupported`, `decisions.question_invalid`,
`decisions.upstream_error`, `systemone.upstream_error`, and the translate route's `systemone.question_type_unsupported`,
`systemone.field_unsupported` and `systemone.refused`) are in [Compatibility & Inference
§13](../cross-cutting/compatibility-and-inference.md#13-errors). The nine mode
sentinels are mapped in `portalApplicationErrRows` and `portalRuntimeSpecErrRows`.

#### Decision confidence normalization

`decisions_confidence_normalize` (above; `api_tokens`, migration 108) is a token field on
the portal token routes and the service-token create and update routes. It is **ungated** (an
inference-only bearer may set it on its own token, unlike `claude_effort_compatibility`;
[Security, Authentication & Authorization
§4](../cross-cutting/security-auth-rbac.md#decision-confidence-normalization-is-an-ordinary-non-gated-token-setting))
and never changes a request, only the `confidence` of the answer: for every **choice** and
**score** answer that carries a `type` and parseable `probabilities` with a positive sum,
`confidence = max(p) / Σp`; predicate answers, answers without usable probabilities and
every other field are left as the model sent them, and a 2xx body that is not JSON is
relayed unchanged. It applies to both decision endpoints and every mode (translate, passthrough,
and the System One relay). On a passthrough `/v1/decisions` relay and on `/v1/systemone`, only an opted-in token's
answers are read whole (bounded by `OP_AI_GATEWAY_MAX_DECISIONS_BODY_BYTES`) instead of
streamed, and every other token's relay is byte for byte as before; a translated
`/v1/decisions` request is always read whole, whatever the token ([Compatibility & Inference
§3.10](../cross-cutting/compatibility-and-inference.md#310-openai-decisions) item 8).

#### Decision emulation

An OpenAI **subscription** account has no Decisions endpoint, so with two opt-ins its chat model answers both decision endpoints by
**emulation** ([ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380), #380; the behaviour is [Compatibility & Inference
§3.10](../cross-cutting/compatibility-and-inference.md#310-openai-decisions) item 13 and §3.9 item 15, the account side [External Vendor
Accounts §4.2](../cross-cutting/external-vendor-accounts.md#subscription-decision-emulation)). Since part 2 a **self-hosted** application or
`server_agent` runtime spec answers the same way when its stored `decisions_mode` or `systemone_mode` is `emulate` ([Compatibility & Inference §3.10](../cross-cutting/compatibility-and-inference.md#310-openai-decisions) item 14; the
mode, its kinds and save codes are under [endpoint modes](#decision-endpoint-modes-decisions_mode--systemone_mode)): there the token's
`decisions_emulation` is the only flag, no verdict is needed, and the upstream call is the server's chat completion. Wire facts:

- **The two opt-ins** (migration 120, both default off): the token field `decisions_emulation` (above; portal token create and update,
  service token create and update, ungated) and the vendor account's `decision_emulation`, set by its owner with
  `PUT /api/portal/vendor-accounts/{id}/decision-emulation` (below) and carried on the `VendorAccount` DTO. Either off and the endpoints answer
  as before for that token (the subscription account is no decision candidate); the model is offered on the decision endpoints (the
  `decisions` flavor, `GET /v1/systemone/models`) only to a token that would be routed to it.
- **The answer** keeps each endpoint's exact client shape; there is no body field. Its probabilities are the chat model's uncalibrated
  estimates (a predicate clamped to [0, 1], choice and score values floored at 0 and renormalized), the verdict and `confidence` derived from them.
- **The response header `X-OP-Decision-Emulated: chat`** is on every answer of `POST /v1/decisions` (and `/openai/v1/decisions`) and
  `POST /v1/systemone` written once the route settled on emulation, success and error alike (a `400` refusal, a `502` unreadable answer, a
  provider error); no other answer carries it.
- **Codes.** The request refusals are the translators' (`decisions.input_unsupported`, `decisions.question_invalid`; on `/v1/systemone` matrix B's
  `systemone.*` first, then the emulator's `decisions.*`), with an `http(s)` image URL accepted and an empty question list refused
  `decisions.question_invalid`. An answer that is not the schema's JSON is `502 decisions.upstream_error` / `systemone.upstream_error`. A provider
  error keeps the chat path's status and code, except that `provider.unavailable` is answered as the endpoint's `upstream_error`.
- **Self-hosted** (part 2): for a token without `decisions_emulation` an emulating mapping is no candidate and is not listed for that
  endpoint (`404 routing.model_not_capable` when nothing else serves the name); the upstream call carries `response_format` `json_schema`
  (Ollama: `format`) and no `reasoning_effort`.
- **The usage row** (`GET /api/portal/usage` and friends) carries `decision_emulated: true` (always emitted, `false` elsewhere); a subscription
  row the serving `account_id` and `provider_path` `/responses`, a self-hosted row its server and route and the chat path
  (`/v1/chat/completions`, Ollama `/api/chat`). Activity marks the row *Emulated*.

#### GPU vendors on GPU rows

See [ADR-122](../09-architecture-decisions.md#adr-122--mixed-vendor-gpu-hosts-vendor-index-identity-drm-fdinfo-measurement-per-spec-visibility-vulkan-ordinal-mapping-same-host-rpc-members)
and [Agent-Managed Model Runtime §3.10](../cross-cutting/agent-runtime-manager.md#310-mixed-vendor-gpu-hosts) (#434).
Every GPU row of the portal's runtime surface carries `vendor` beside
`index`: a spec's `gpus[]` (`RuntimeSpecGPUDTO`), a budget (`GPUBudgetDTO`),
a manual RPC member spec's `gpus[]`, an automatic cluster member's `gpus[]`
(`ClusterMemberGPUDTO`), the live runtime status's `gpus[]`
(`RuntimeGPUStatusDTO`), the VRAM benchmark's per-GPU items
(`VRAMGPUItemDTO`), the server performance series' GPUs, and a cluster
peak above its budget (`cluster_status.peaks_above_budget[].gpu_vendor`). The
wire values are exactly `nvidia`, `amd`, `apple`, and `""`, the legacy *the
host's only vendor*. A save lower-cases the vendor and then applies, per
row: a value outside those four is `400 runtime_spec.gpu_vendor_invalid`;
for a server whose agent is **known** not to declare `gpu_vendor_identity`, a
non-empty vendor other than the server's stored legacy vendor (any non-empty
vendor when none is stored) is `400 runtime_spec.gpu_vendor_unsupported`,
**except** a (vendor, index) the saved object already has stored (a spec, the
budget list, a member spec, a cluster member): the portal's overrides re-send
stored rows whole, and they must keep working on an agent downgraded since. An
agent whose declaration is not known yet is not refused (its document is held
instead). For a flagged agent an empty vendor is stored as the server's legacy
vendor. One card named twice (an empty vendor and the legacy vendor at one
index included) is `runtime_spec.gpu_invalid` (`server.gpu_budget_invalid`
for budgets). A spec or member whose `device_backend` cannot drive one of its
GPUs (`cuda`, `rocm`, `metal` with another vendor's GPU, `sycl` across
vendors) is `400 runtime_spec.gpu_vendor_backend_mismatch`, and a spec with
GPUs that resolves to Vulkan on a server whose hardware report lists NVIDIA
and AMD GPUs without `set_visible_devices` in `env` mode is `400
runtime_spec.vulkan_visible_devices_required` (RPC members are exempt: the
agent pins them itself). Both device-plan refusals spare a write that leaves
the stored object's backend, GPU set and injection unchanged, so an override
of a spec stored before the rule (or before its host turned mixed) still
saves; the agent applies its own rule at launch. The server DTO carries
`gpu_legacy_vendor` and `gpu_vendor_note` (each omitted when empty / false).
The server hardware response's `report` (`GET /api/portal/servers/{id}/hardware`)
carries, per GPU, `vendor`, `pci_bus_id`, `vram_measurable` (the backends the agent
measures on the card: `cuda`, `rocm`, `vulkan`) and `vulkan_ordinal`, and at the top
`vulkan_device_count` and `gpu_legacy_vendor` (the agent's own legacy vendor), each omitted when unknown, as the agent's system report
sends them ([Telemetry §8.2.5](../cross-cutting/telemetry-usage-observability.md#825-static-hardware-inventory));
the agent's telemetry adds `vendor` to each GPU and to each runtime row's `gpus[]`.

`GGML_VK_VISIBLE_DEVICES` joined the visibility variables a
`set_visible_devices` spec may not hand-set in `env`
(`runtime_spec.visible_devices_conflict`, also checked on an RPC member's env),
so a spec that set it by hand beside the option, accepted before, is refused on
its next save.

#### RPC clusters

A llama.cpp RPC cluster head is a launch spec with `cluster_enabled`
([ADR-096](../09-architecture-decisions.md#adr-096--llamacpp-rpc-cluster-mode-the-gateway-starts-members-first-and-stays-off-the-data-path-transport-and-network-are-chosen-per-cluster),
[Agent-Managed Model Runtime §3.7](../cross-cutting/agent-runtime-manager.md#37-the-gateways-half-of-a-cluster)).
The runtime-spec PUT carries its configuration beside the ordinary fields:
`member_mode` (`automatic`, the default, or `manual`), `cluster_network`
(`mesh`, `lan`, or `""` for the default), `rpc_transport` (`direct`, `relay`, or
`""` for the default), `lan_exposure_ack`, and `cluster_members` in member order
(the `--rpc` order): each `{server_id}` plus, in manual mode, `member_spec_id`,
and in automatic mode the ordered `gpus` (`[]` = a CPU member) with their
`vram_estimate_mb`, `threads`, `cache_enabled`, `device_backend` and
`ram_estimate_mb`. An entry without `server_id` keeps the stored member at its
position (the read view hides members on servers the caller may not manage).
`device_backend` (`auto`, `cuda`, `rocm`, `vulkan`, `metal`, `sycl`) is a field of
every spec. An empty `cluster_network` or `rpc_transport` means "the default":
a save that runs the full cluster checks (row 4 below) resolves it to the
default of that moment and **stores the resolved value**, which the GET then
returns, so a later NetBird change never flips the network or transport of a
saved cluster. The PUT is a **full document**: omitting `cluster_enabled` turns
the cluster off and clears the membership, like any omitted field.

The GET adds the read-only view: each member's `server_name`, measured values,
`measured_at`, `stale`, `port` and `visible` (false: only `position` is shown),
the cluster totals and their completeness flags,
`cluster_network_default` / `cluster_transport_default` (what an empty value
resolves to; the network default is empty while a member is hidden),
`cluster_warnings` (advisory: `cluster_rpc_devices_not_first`,
`cluster_mmdev_missing`, `cluster_cpu_member_without_tensor_split`,
`cluster_member_shared_host_without_estimate`,
`cluster_member_budget_below_device`, `cluster_member_gpu_overlap`,
`cluster_relay_mesh_deny_by_default_off`, `cluster_member_version_unknown`),
`cluster_withheld_reason` (why the runtime documents do not carry the enabled
head, [§3.7](../cross-cutting/agent-runtime-manager.md#37-the-gateways-half-of-a-cluster))
and `cluster_status` (above).

#### RPC cluster save refusals

The enum checks run with the request validations: `400
runtime_spec.cluster_member_mode_invalid`, `.cluster_network_invalid`,
`.cluster_transport_invalid`, `runtime_spec.device_backend_invalid`. The cluster
checks that read the store run after every request validation, in this order,
which is part of the API (`validateClusterHead`, `internal/portal/service_cluster.go`):

| # | Check | Refusal |
|---|---|---|
| 1 | Cluster off: no `${RPC_SERVERS}` / `${RPC_DEVICES}` in args, env or a config file's content. Dropping the membership needs the head's rights only, as deleting the head does | `400 runtime_spec.cluster_rpc_placeholder_without_cluster` |
| 2 | The head's document: effective type `llama_cpp`; no `=` form of `--rpc`, `--device`/`-dev`, `--tensor-split`/`-ts`, `--mmproj-device`/`-mmdev` (llama-server refuses it); `${RPC_SERVERS}` as the value of `--rpc` or `LLAMA_ARG_RPC`; exactly once through one of the two; a device list that names `${DEVICES}` or `${RPC_DEVICES}`; a device list parsed after the RPC servers (argv `--device` after `--rpc`, or RPC through env); at least one member; not replicable; an explicit `startup_timeout_seconds` | `400 runtime_spec.cluster_type_invalid`, `.cluster_flag_equals_form`, `.cluster_rpc_placeholder_missing`, `.cluster_rpc_twice`, `.cluster_device_list_missing_rpc`, `.cluster_device_order`, `.cluster_members_required`, `.cluster_head_replicable`, `.cluster_startup_timeout_required` |
| 3 | The member list: one entry per server and none on the head's server, unless that server's agent is known to declare `rpc_cluster_same_host`: then a member may run on the head's own server (addressed on loopback) and the server may carry several members of the head | `400 runtime_spec.cluster_member_server_twice`, `.cluster_member_on_head_server` |
| 4 | Rights on every member server the write keeps or adds (a member it drops needs none: removal only frees the host); in manual mode the named spec exists on that server; every member's consent (system scope included). Skipped with 5–8 when the membership, member mode, network, transport and head binary are all as stored and every manual member's spec still exists; the head's own acknowledgement is still required then, so a direct `lan` head saved without `lan_exposure_ack` is refused `runtime.cluster_lan_ack_required` | `404 server.not_found` (rights and consent alike, so nothing leaks), `404 rpc_member_spec.not_found` |
| 5 | Manual specs: enabled, serving no other head | `400 runtime_spec.cluster_member_spec_disabled`, `409 runtime_spec.cluster_member_spec_taken` |
| 6 | Automatic members: RPC membership on, a native `ggml-rpc-server` the head binary can drive: the same RPC protocol when both report one, else the same commit, else build (an unknown head version is refused last, row 12) | `400 runtime_spec.cluster_member_rpc_disabled`, `.cluster_member_no_matching_binary` |
| 7 | Manual members: a binary with a known RPC protocol mismatch (the message names both protocols) or, without a protocol pair, a known build mismatch with the head's (unknown only warns) | `400 runtime_spec.cluster_version_mismatch` |
| 8 | Network (mesh: NetBird with a tracking group and mesh IP on every server; lan: an effective LAN address everywhere, a manual `lan_address` or a reported LAN interface on NetBird-enabled servers), then transport (direct mesh: the NetBird policy preconditions; direct lan: the acknowledgement). A member on the head's own server is addressed on loopback and needs nothing of the network; a cluster whose members all run there needs neither the network nor the transport preconditions, nor the acknowledgement | `400 runtime_spec.cluster_mesh_unavailable`, `.cluster_lan_address_required`, `.cluster_direct_unavailable`, `runtime.cluster_lan_ack_required` |
| 9 | Member GPUs. First the vendors of every automatic member's GPUs are normalized under the member server's rules (a member the caller cannot see is kept as stored) and an automatic member whose backend cannot drive its GPUs is refused unless it is unchanged ([GPU vendors](#gpu-vendors-on-gpu-rows)). Then (also for a member the caller cannot see): a GPU budget for an Apple GPU, an estimate for a known non-NVIDIA GPU of an automatic member, `--tensor-split` on the head for any member with known non-NVIDIA GPUs. A GPU the agent measures for the member's resolved backend needs neither: its report's `vram_measurable` lists that backend, or, for a report without the list (an agent without `gpu_vendor_identity`), the host's telemetry OS is `linux`, its report lists only AMD GPUs and the backend is `rocm` or `auto` (the KFD rule) | `400 runtime_spec.gpu_vendor_invalid`, `.gpu_vendor_unsupported`, `.gpu_invalid`, `.gpu_vendor_backend_mismatch`, `runtime_spec.cluster_member_budget_required`, `runtime_spec.member_vram_estimate_required`, `runtime_spec.cluster_tensor_split_required` |
| 10 | A port in 26000–26999 on each new member's server (below every default ephemeral range, so no model child holds it) | `409 runtime_spec.cluster_port_exhausted` |
| 11 | A new or changed fixed `listen_port` equal to a cluster member's port on the server | `409 runtime_spec.port_conflicts_rpc_member` |
| 12 | Automatic members need the head binary's version known: a commit, a build or a probed RPC protocol (add it in the Binaries tab); the newest save code, so the last refusal of the write | `400 runtime_spec.cluster_head_binary_version_unknown` |

An application port is `application.port_conflict`, a TLS proxy port
`application.proxy_listen_port_conflict`. Storing the membership can still be
refused by state the checks could not hold (a member spec or port another
gateway process took since: `409 runtime_spec.cluster_member_spec_taken`,
`.cluster_port_exhausted`; a member server deleted since: `404
server.not_found`); such a refusal stores nothing, neither the membership nor
the spec row. A save that keeps a member carries its measured values over,
but rewrites the membership only while the stored values are the ones it read,
so a value the gateway measured during the save survives it. Refusals that name a server or binary
carry that detail only for a caller who may see the server. The NetBird system
settings refuse turning policy management, deny-by-default or its enforcement
off while a direct mesh cluster exists: `409 settings.netbird_direct_cluster_exists`
([Networking & Mesh §12](../cross-cutting/networking-mesh.md#12-rpc-cluster-policies-op-gw-rpc)).

### Vendor accounts (Anbieter)

External AI vendor accounts ("Anbieter") owned by one user: a plain API key or an
experimental consumer-subscription OAuth connection, plus five OpenAI-compatible
hosted vendors (`xai`, `openrouter`, `kilo`, `google`, `openai_compatible`) and the
native Google Gemini vendor (`google_native`, distinct from the shim `google`), all
of which are api-key only
([External Vendor Accounts](../cross-cutting/external-vendor-accounts.md),
[ADR-049](../09-architecture-decisions.md#adr-049--vendor-accounts-are-a-first-class-entity-the-subscription-oauth-path-is-experimental-and-tos-restricted),
[ADR-052](../09-architecture-decisions.md#adr-052--openai-compatible-vendors-are-presets-over-one-openai-client-a-stored-root-url-plus-a-registry-derived-path-prefix),
[ADR-054](../09-architecture-decisions.md#adr-054--native-google-gemini-dialect-its-own-vendor-id-and-provider-kind-selected-by-the-preset-dialect-field-over-a-leaf-translation-package)).
All routes take scope `gateway:use`; **object-level authorization is by share level
inside `portal.Service`** ([External Vendor Accounts
§8](../cross-cutting/external-vendor-accounts.md#8-authorization-by-share-level)). An
account is **personal** (`share_level: none`) until its owner, who must be an admin,
raises it to `shared` or `full` and assigns it to management groups and resource groups.
Three kinds of principal then reach it: the **owner** (every level), a **co-manager
(CM)**, an owner or co-manager holding `can_manage_vendor_accounts` of a management
group the account is assigned to (the *operate* calls at `shared` and `full`, the
*credential* calls, the delete, the management-group and resource-group assignment and
the lowering at `full` only), and a **member**, a principal provisioned into a resource
group that contains the account, who gets a minimal key-free **read** and may *use* the
account once its token opts in. A stranger gets `404 vendor_account.not_found`, the same
no-existence-leak posture as servers; a CM or a member who can already see the account but
may not do the thing gets `403 vendor_account.forbidden` (a member on every write: an
operate or api-key PATCH, a connect, a delete, an assignment), because "not found" would be
a lie. The
`system` scope may **read** any account (GET, in the management view) but gains no reach
otherwise: it lists only its own accounts, and for every write on someone else's account
(update, delete, connect, share) and for the connection test, the model refresh and the
usage refresh it is a stranger, because those calls open or act on the owner's sealed
credential. Secrets are
**write-only**: no response ever carries the API key or an OAuth token, for any viewer.
The whole surface is gated by the
`vendor_accounts_enabled` master flag — every CRUD/connect/check/models-refresh/usage-refresh/sharing route
answers `409 vendor_accounts.module_disabled` while it is off. A second, narrower system
setting, `vendor_subscriptions_enabled` (default **on**), gates only the **subscription**
auth type inside an enabled module: while it is off, creating a `subscription` account and
every connect route answer `409 vendor_accounts.subscriptions_disabled`, existing
subscription accounts are kept but are neither routed nor listed, and an api-key account is
never affected ([External Vendor Accounts §7](../cross-cutting/external-vendor-accounts.md#7-feature-flag-and-routing-mode)).
Two further switches govern **sharing**, both default **off** and fail closed:
`vendor_account_sharing_enabled` (the sharing master switch) and the
`vendor_subscription_sharing_enabled` switch, which only narrows it. While the master
switch is off every account behaves as personal (the stored level, links and root are kept
and ignored), and every share-level, management-group and resource-group endpoint below
answers `409 vendor_accounts.sharing_disabled` before looking at any account.

| Path | Methods | Purpose |
|---|---|---|
| `/api/portal/vendor-accounts` | GET/POST | List the accounts the caller can see (`{data:[…]}`): the accounts they **own** (oldest first), then, for a non-system caller, the shared accounts they **manage** as a CM, then the shared accounts they can only **route to as a member** (each arm oldest first, an account listed once in the first arm that holds it; system scope does not widen it, the page is a personal one; while the sharing master switch is off the list is the caller's own accounts only). An own or managed row is the management view (below) and carries the account's `usage` snapshot when one has been stored (`omitempty`, the same object as the detail `GET`, spend-control fields included; read per row and **fail-soft**: a snapshot that cannot be read leaves that row's `usage` out rather than failing the list), so the dashboard's usage section needs one call; create one (`{vendor, auth_type, name, status?, api_key?, model_prefix?, base_url?, share_usage_with_members?}` → `201` with the credential-free DTO; a missing `share_usage_with_members` means **`true`**, the owner's usage opt-in is on for a new account, while an account created earlier keeps its stored value). `vendor` is `openai`, `anthropic`, one of the five OpenAI-compatible ids `xai`, `openrouter`, `kilo`, `google`, `openai_compatible` (Custom), or `google_native` (Google Gemini through its own `generateContent` wire, a separate account from the shim `google`). `api_key` is meaningful only for an `api_key` account; a `subscription` account is created unconnected. **An OpenAI-compatible vendor, like `google_native`, accepts only `auth_type: api_key`** (`400 vendor_account.auth_type_invalid` otherwise) and carries `base_url`, its upstream **root** URL without `/v1` or any other path prefix: optional for `xai` / `openrouter` / `kilo` / `google` / `google_native` (empty = the preset's default root), required for `openai_compatible`, https only with no userinfo, query or fragment (`400 vendor_account.base_url_required` / `.base_url_invalid`); for `openai` and `anthropic` it is ignored. Creating an OpenAI-compatible or `google_native` account with its key also runs one best-effort model discovery (bounded to 5 s, never failing the create), since these accounts have no static seed; for `openrouter` and `kilo` the same bound also covers one trailing usage pull (below), so the new account can show its limit or balance at once. `model_prefix` is the optional per-account namespace for the account's model ids (trimmed; at most 64 characters from `A-Z a-z 0-9 - _ . ~ : / @ +`, no `..`; `""` = none; anything else is `400 vendor_account.model_prefix_invalid`) and is **applied**: a model is requested as the prefix plus the vendor's id. An `openai` or `anthropic` account is created with a small static model set under that prefix (none for an OpenAI-compatible or `google_native` account, whose catalog starts empty), which the connect flows and `/models/refresh` replace with the vendor's real list ([Dynamic model discovery](../cross-cutting/external-vendor-accounts.md#6-dynamic-model-discovery-and-the-model-prefix)). The DTO always carries `model_prefix` and `base_url` (`""` for `openai` / `anthropic`) and, per entry of `models`, `{gateway_model, upstream_model, api_flavor, display_name}`: `gateway_model` is the id a client requests (`model_prefix` + `upstream_model`), `upstream_model` the vendor's own id, `display_name` the vendor's human-readable name (`""` when it supplied none). |
| `/api/portal/vendor-accounts/{id}` | GET/PATCH/DELETE | Detail, in the view the caller's relation to the account earns (the owner's, a CM's, a member's minimal one; `404` for a stranger; see [the DTO and its three views](#the-vendoraccount-dto-and-its-three-views)); GET also fills the `usage` snapshot for a management view, and for a member only when the owner opted in to share it (`PUT .../share-usage`) (the snapshot is kept current by the upstream response headers and, for an OpenAI subscription or an OpenRouter or Kilo api key, the active pulls — the usage refresh below, a models refresh, a connect or create; the list rows carry the same object: `five_hour_pct`/`five_hour_reset_at`, `weekly_pct`/`weekly_reset_at`, `credit_balance` (Kilo's balance), a Codex Business plan's spend control or an OpenRouter key's USD limit `spend_unit`/`spend_limit`/`spend_used`/`spend_remaining` (the vendor's raw strings, a plain decimal for OpenRouter), `spend_used_pct`/`spend_reset_at` and `credit_status` (`unlimited`/`has_credits`/`none`), and `updated_at`; every field is always present, an unknown one reading `-1` / `null` / `""`: [Usage & limits](../cross-cutting/external-vendor-accounts.md#5-usage--limits)); partial update (`{name?, status?, api_key?, model_prefix?}`, `api_key` and `model_prefix` both the `null`=keep / `""`=clear / value=replace sentinel; vendor, auth type and `base_url` are immutable, and `base_url` is not an update field). **PATCH is authorized per field, deny by default**: a body whose every present field is `name`, `status` or `model_prefix` needs the **operate** gate (the owner, or a CM of a `shared` or `full` account); a body that carries **anything else** (`api_key` above all, and `base_url` or `auth_type` even when merely echoed) needs the **credential** gate (the owner, or a CM of a `full` account; a CM of a `shared` account is `403 vendor_account.forbidden` and nothing is written), and a body that mixes both takes the stricter. `base_url` and `auth_type` are create-only: a PATCH that tries to change either is `400 vendor_account.field_immutable` (a value equal to the stored one is not an attempt to change it). A request that carries `model_prefix` **re-labels** the account's stored model rows to the prefix plus each vendor id, without asking the vendor again; `400 vendor_account.model_prefix_invalid` on a bad prefix. An operate-only PATCH writes **only** the columns it names (`name`, `status`, `model_prefix`, plus `updated_at`), never a credential column. Delete is the **credential** gate (the owner, or a CM of a `full` account, `403` for a CM at `shared` and for a member, `404` for anyone else, system scope included) and answers `{ok:true}`; it cascades the account's models, usage, management-group links and resource-group links, and so revokes every borrower. |
| `/api/portal/vendor-accounts/usable` | GET | Usage-selection list (`{data:[…]}`) for API-token/chat-session policies and provider-group members: the caller's usable user accounts, or the selected service's accounts with optional `?service_id=<id>`. A service query first requires that service's token-management permission; an unknown or unauthorized ID is `404 service.not_found`. Options come from the routing grant, filtered to active accounts and enabled subscriptions, with no token-policy or temporary usage/cooldown filter. Minimal member DTOs only, with `is_owner` relative to the selected identity (always false for services); no management metadata or credentials. An empty set is `data: []`; optional `unavailable_account_ids` contains still-granted but temporarily inactive/subscriptions-disabled IDs, solely to preserve saved policy entries without offering them. An unchanged provider policy is omitted on token edits. Module off is `409 vendor_accounts.module_disabled`; GET only (`405` otherwise). See [usage-selection lists](../cross-cutting/external-vendor-accounts.md#47-usage-selection-lists). |
| `/api/portal/vendor-accounts/enabled` | GET | **Four booleans** and nothing else: `module_enabled`, whether the vendor-accounts master flag is on; `subscriptions_enabled`, the `vendor_subscriptions_enabled` switch (default on; a transient read error reads as on); and `sharing_enabled`, the `vendor_account_sharing_enabled` master switch **as stored** (default **off**, fail closed; the module flag is checked first by the endpoints themselves and the consumer combines the two); and `subscription_sharing_enabled`, the subordinate `vendor_subscription_sharing_enabled` switch **as stored** (default **off**, fail closed, whether a subscription account may be raised to `shared`; it only narrows `sharing_enabled`, and the consumer combines the two). It never reports the routing mode or any other setting. Readable by any user **even while the module is off** — it exists so the shell can show/hide the "Anbieter" nav item, the Anbieter page can mark inert subscription accounts, and the Anbieter page and the resource-group manager can hide the sharing controls that would answer `409` (including the raise of a subscription account to `shared`, which answers `409 vendor_accounts.subscription_sharing_disabled` while `subscription_sharing_enabled` is off), without the system-scoped settings read. The exact path wins over the `{id}` subtree because account ids are `va_`-prefixed. |
| `/api/portal/vendor-accounts/{id}/connect/import` | POST | Token-import connect: `{access_token, refresh_token?, expires_at?}` (write-only). The access token is validated **fail-soft** against the vendor before it is stored: a definitive rejection is `400 vendor_account.connect_invalid_credentials` (nothing stored), while an unreachable vendor or an inconclusive answer still stores. A missing `expires_at` is derived from the token's JWT `exp` claim, and an OpenAI account id the token lacks is backfilled from the vendor's answer ([Credential validation](../cross-cutting/external-vendor-accounts.md#35-credential-validation)). The portal's file-assisted import parses a Codex `auth.json` / Claude Code `.credentials.json` in the browser and sends only these three fields here; there is no endpoint that accepts a credential file. Answers with the credential-free account; once the tokens are stored a best-effort model discovery (bounded to 5 s, never failing the connect) replaces the seeded models with the vendor's real list, so the answer carries them when it succeeded. Every connect route (import, begin, complete, device begin and poll) is the **credential** gate: the owner, or a CM of a `full` account; a CM of a `shared` account gets `403 vendor_account.forbidden`, anyone else `404`, system scope included. A subscription account is shared at most at `shared`, so its connect is in practice owner-only. |
| `/api/portal/vendor-accounts/{id}/connect/begin` | POST | Start the authorization-code-paste flow; no body, returns `{authorize_url}`. |
| `/api/portal/vendor-accounts/{id}/connect/complete` | POST | Finish the code-paste flow: `{code}` (a bare code, `code#state`, or a whole callback URL). Answers with the credential-free account, carrying the models a best-effort discovery found, like the import. |
| `/api/portal/vendor-accounts/{id}/connect/device/begin` | POST | Start the OpenAI-only Codex device-code login; no body, returns `{user_code, verification_url}`. |
| `/api/portal/vendor-accounts/{id}/connect/device/poll` | POST | One poll of a begun device login; no body, returns `{connected}`; never returns a token. The poll that connects the account also runs the best-effort model discovery, but reports only `connected`; the portal re-reads the account for the models. |
| `/api/portal/vendor-accounts/{id}/check` | POST | **Test connection.** No body; asks the vendor, through a model-independent probe, whether the account's stored credential (API key or subscription access token) is accepted, and returns `VendorConnectionCheck` (below). Changes nothing, refreshes nothing, never returns a credential. For an OpenAI-compatible account the probe is per vendor (x.ai, Google and Custom list their models, OpenRouter asks its key endpoint, Kilo has no offline key check and always answers `unverifiable`), a `google_native` account lists the native `GET {base_url}/v1beta/models` with its `x-goog-api-key`, and a wrong key reads `unverifiable` rather than `invalid` where the provider answers it with a 400 (x.ai, Gemini; [Credential validation](../cross-cutting/external-vendor-accounts.md#35-credential-validation)). An **operate** call: the owner, or a CM of a `shared` or `full` account (it sends the owner's sealed credential to the vendor, so system scope is **not** let through; a stranger gets `404 vendor_account.not_found`). On a **subscription** account it is **owner-only even at `shared`** (it opens the single-use OAuth token set): a CM who can see the account gets `403 vendor_account.forbidden`. The detail is scrubbed of the credential for every caller. |
| `/api/portal/vendor-accounts/{id}/models/refresh` | POST | **Refresh models.** No body; the gateway asks the vendor which models the account's stored credential can use and, when it answers with a usable list, replaces the account's models with it (each served as `model_prefix` + the vendor's id). A subscription access token already past its expiry is renewed first through the gateway's own locked token refresh (the one the dispatch uses; the portal never refreshes by itself). Returns `{account, refresh}`: `account` is the credential-free account DTO as it now serves its models; `refresh` is `{status, discovered, detail}` — `status` is `ok` (the models were replaced) or `unverifiable` (nothing usable could be had, the models were kept and `detail` says why), `discovered` is the number of models stored (`0` when `unverifiable`), `detail` a short English phrase that never contains a credential or vendor text. **Fail-soft:** an `unverifiable` refresh — the vendor unreachable, answering with an error or a body that is not a catalog, listing nothing usable, no credential to ask with, or an expired token that could not be renewed — is still a `200`, and when the vendor rejected the refresh token the returned `account` already reads `status: needs_reconnect`. At most 1000 models are stored, and each slug and display name is validated and capped first. The vendor is asked with its own listing endpoint per credential kind (for an OpenAI-compatible account `GET {base_url}{prefix}/models` with its Bearer key, the prefix being the vendor's preset, [External Vendor Accounts §4.4](../cross-cutting/external-vendor-accounts.md#44-openai-compatible-vendors); for a `google_native` account the paged `GET {base_url}/v1beta/models` with its `x-goog-api-key`, keeping only models that support `generateContent`, [§4.5](../cross-cutting/external-vendor-accounts.md#45-native-google-gemini)); for an OpenAI subscription the Codex `client_version` comes from the `vendor_openai_codex_client_version` system setting. **It also refreshes the account's usage snapshot** — best-effort and for an OpenAI **subscription** account or an **OpenRouter or Kilo `api_key`** account only: after the models, the gateway asks the ChatGPT backend's usage endpoint (`GET /backend-api/wham/usage`, reverse-engineered, VERIFY-LIVE) and merges the rate-limit windows and credit balance it learns into the stored `usage` snapshot, never blanking a field it does not know; for an OpenRouter or Kilo account it asks the provider's usage endpoint with the stored key (`GET {base_url}/v1/key`, `GET {base_url}/profile/balance`) and stores the answer as fetched, with no merge (the pull is that account's only usage writer) ([Active pull](../cross-cutting/external-vendor-accounts.md#52-active-pull-openai-subscription-openrouter-and-kilo-api-keys), [merge rule](../cross-cutting/external-vendor-accounts.md#53-the-merge-rule)). The usage step is invisible in the response: `account` carries no `usage` (the detail `GET` and the list do), `refresh` reports the models alone, and a failed pull changes nothing, the status code included. The pull also counts as the account's last active usage pull for the lazy TTL of `/usage/refresh`. Any other account (a native, x.ai, Google, Google (native) or Custom `api_key`, an Anthropic subscription) is unaffected. For an OpenAI subscription or an OpenRouter or Kilo key the call can therefore take up to about twice the vendor client's 10 s timeout (the model list, then usage; the server's write timeout is 30 s). The connect flows and the create run the same step inside their shared 5 s budget. An **operate** call, gated exactly like the connection test: the owner, or a CM of a `shared` or `full` account, never system scope alone (`404 vendor_account.not_found` for a stranger), and **owner-only even at `shared` for a subscription account**, because the refresh can renew and so rotate the single-use token (`403 vendor_account.forbidden` for a CM); `409 vendor_account.credential_unreadable` when the stored credential cannot be opened, `409 vendor_accounts.module_disabled` while the master flag is off. |
| `/api/portal/vendor-accounts/{id}/usage/refresh` | POST | **Refresh usage.** No body; pulls the account's usage snapshot from the vendor **without** re-listing its models, and answers the stored snapshot as it is after the pull. Three kinds of account have an active pull: an **OpenAI subscription** (the ChatGPT backend's usage endpoint), an **OpenRouter `api_key`** account (`GET {base_url}/v1/key`: the **key's** limit and usage in USD, not an account balance; a capped key fills `spend_unit` `USD` and `spend_limit`/`spend_used`/`spend_remaining`/`spend_used_pct`, a key without a cap reads `credit_status: unlimited`) and a **Kilo `api_key`** account (`GET {base_url}/profile/balance`, **undocumented and best effort**: `credit_balance` and `credit_status`, and `unverifiable` whenever the endpoint does not accept the stored key; [Active pull](../cross-cutting/external-vendor-accounts.md#52-active-pull-openai-subscription-openrouter-and-kilo-api-keys)). Any other account (a native OpenAI or Anthropic `api_key`, x.ai, Google, Google (native), Custom, an Anthropic subscription) answers `refresh.status: unsupported` and no credential is opened. An `api_key` account with no key set answers `unverifiable`; one whose stored key cannot be opened is the `409` below. No second credential is involved and no wire field is added: the request, the answer and the `usage` object are the ones the OpenAI subscription already uses. **Without a query it is the on-view-lazy call:** the server keeps an in-memory last-pull time per account and, when the last active pull is younger than its TTL (5 minutes), does not ask the vendor and answers `fresh`. **`?force=1`** (or `true`; any other value is the lazy call) is the manual button: it bypasses the TTL and always asks. Returns `200` `{usage, refresh}`: `usage` is the same object as the detail `GET`'s `usage` (`null` when none is stored), `refresh` is `{status, detail}` with `status` one of `ok` / `fresh` / `unverifiable` / `unsupported` (below) and `detail` a short English phrase that never contains a credential or vendor text; key off `status`, not `detail`. **Fail-soft:** a vendor that cannot be asked is a `200` with `unverifiable`, never an error, and the stored snapshot is kept. An expired subscription token is renewed first through the gateway's locked refresher; an api-key account has nothing to renew. An **operate** call, gated like the connection test: the owner, or a CM of a `shared` or `full` account, never system scope alone, and owner-only even at `shared` for a subscription account (the pull renews the token first; the lazy on-view pull included): a stranger or an unknown id gets `404 vendor_account.not_found`, a CM of a subscription account `403 vendor_account.forbidden`; `409 vendor_account.credential_unreadable` when the stored credential cannot be opened, `409 vendor_accounts.module_disabled` while the master flag is off, `405` (`Allow: POST`) for any other method, `500 vendor_account.usage_refresh_failed` for a store failure. |
| `/api/portal/vendor-accounts/{id}/price` | GET/PUT | **Subscription price.** **GET** returns `{current, history, usd_convertible, auto_usage_refresh}`: `current` the entry in force now (`null` without prices; before the first entry's `valid_from` the earliest entry is the one in force), `history` every entry `{valid_from, monthly_price, currency, manual_factor}` ascending, `usd_convertible` whether `currency_usd_per_eur` is set, `auto_usage_refresh` the switch of the [traffic-coupled usage pull](../cross-cutting/external-vendor-accounts.md#the-traffic-coupled-usage-pull). **PUT** appends an entry (the history is append-only) from `{monthly_price, currency: "EUR"|"USD", manual_factor?, valid_from? (RFC 3339, at most one year ahead, default now), auto_usage_refresh?}` and returns the same view; `manual_factor` is credits per USD on a credit-plan account and window percent per USD otherwise. A body with **only** `auto_usage_refresh` sets the switch and appends no price row, also before any price exists; without the field the first price stored turns the switch on, and a switch that changes releases the account's pull slot. An **operate** call (the owner, or a CM of a `shared` or `full` account; a member who can only use the account gets `403 vendor_account.forbidden`, a stranger or unknown id `404 vendor_account.not_found`); `400 vendor_price.invalid` (non-positive or non-finite price or factor, a currency other than `EUR`/`USD`, a `valid_from` that is not RFC 3339 or more than a year ahead; answered after the 404/403 gate), `409 vendor_accounts.module_disabled` while the master flag is off, `405` otherwise (`Allow: GET, PUT`), `500 vendor_account.price_failed`. |
| `/api/portal/vendor-accounts/{id}/costs` | GET | **Account cost report**: every request the account served, whoever sent it, as totals only. Query: `period` (`day` default, `week`, `month`), `from`/`to` (RFC 3339), `by` (empty, `model`, `user`) and `tz_offset` (minutes east of UTC within ±840, the client's offset at `to`). The range is snapped to whole local days at that one fixed offset, defaults to the 31 days before `to` and may not exceed 400 days. Returns `{rows[], breakdown?[], subscription?, windows?[], credits?}`; every figure block carries `requests`, the four token sums, `api_equiv_usd`, `cost` with `cost_unit` (`EUR`, `USD` or empty), `cost_usd_extra` (a USD part that could not be converted, kept apart), `estimated` and `unpriced_requests`. `breakdown` entries are `{key, label, kind: model|user|service, deleted?}`: a user is labelled by display name, otherwise the first 8 characters of the id, never the e-mail address; a service token's requests count under its service. `subscription`, `windows` and `credits` appear for a priced subscription account (the month's value line, one control figure per usage window of a window plan, the exact period total of a credit plan). Same operate gate as `/price`; `400 vendor_cost.invalid_query` (unknown `period` or `by`, an offset beyond ±840, `from` after `to`, a range over 400 days, or an unparsable time; answered after the gate), `409 vendor_accounts.module_disabled`, `405` (`Allow: GET`), `500 vendor_account.costs_failed`. [External Vendor Accounts §5.6](../cross-cutting/external-vendor-accounts.md#the-cost-report) |
| `/api/portal/vendor-accounts/{id}/limits` | GET/PUT | **Account cost limits** ([ADR-127](../09-architecture-decisions.md#adr-127--vendor-cost-limits-are-read-time-vendor-cost-with-a-tolerance-band-enforced-after-resolve-with-a-same-group-only-fallback), [External Vendor Accounts §5.7](../cross-cutting/external-vendor-accounts.md#57-limits)): the per-user cap (each other user or service, on this account; the owner is exempt) and the total cap (every principal, the owner included). Each limit is `{amount, currency: "EUR"\|"USD", period: "day"\|"week"\|"month", tolerance_pct}`. **GET** returns `{per_user, total, total_reading?, users, per_user_conversion_missing?}`: the two limits (`null` when unset; `tolerance_pct` always set), the total's `VendorLimitReading` (below) when a total is set, and `users`, never `null`, one row per non-owner user or service with vendor requests on the account in the per-user cap's current UTC period (a principal whose requests are all unpriced is listed with spend 0), `{key, label, kind: user\|service, deleted?, spend, currency, status, conversion_missing?}`, largest spend first (empty without a per-user cap, and on a failed read; a label is a display name or service name, never an e-mail address). `conversion_missing` marks a row whose cost in the other currency counted 0 against the per-user cap because `currency_usd_per_eur` is unset, and `per_user_conversion_missing` is set when any row has it. **PUT** `{per_user, total}` replaces both: a limit object sets that scope, `null` or an absent field deletes it. `period` defaults to `month` and `tolerance_pct` to 10; both scopes are validated before either is written. Returns the GET view. Gate of `/price` (the owner, or a CM of a `shared` or `full` account, also on a subscription account; `403 vendor_account.forbidden` for a member, `404` for a stranger or an unknown id); `400 vendor_limit.invalid` (amount not a positive finite number, a currency other than `EUR`/`USD`, a period other than `day`/`week`/`month`, a tolerance outside 0 to 100; answered after the gate, nothing written), `400 request.invalid_json`, `409 vendor_accounts.module_disabled`, `405` (`Allow: GET, PUT`), `500 vendor_account.limits_failed`. |
| `/api/portal/me/vendor-limits` | GET | **The caller's own vendor cost limits** with the spend of their current UTC period: a JSON array (never `null`) of `VendorLimitReading` `{kind: budget\|per_user\|total, account_id?, spend?, amount?, currency, period, reset (RFC 3339, UTC), tolerance_pct, status: ok\|warning\|blocked, conversion_missing?, failed?}`. It holds the caller's admin budget (no `account_id`) and, for every vendor account the caller can route to, its per-user cap (not for the account's owner) and its total cap; only limits that are set. When the spend read failed, `failed` is `true`, `spend` is absent and the status is the fail-open `ok`, which a client shows as unknown. A total's `spend` and `amount` are present only for a caller who may operate the account or when the owner shares usage with members; otherwise only the status and the reset show. Any portal user (`gateway:use`); no accounts are listed while the vendor module is off. `405` (`Allow: GET`), `500 vendor_account.limits_failed`. |
| `/api/portal/vendor-accounts/{id}/share-level` | PUT | **Move the account to a share level** (`none` / `shared` / `full`). Body `{level, admin_group_ids?}`; `level` is the **target**. The service compares it with the stored level: a level **above** it is a **raise**, anything else (below, or equal) a **lower**. **Raise**: the **owner**, who must be an admin *right now* (the token carries the admin scope **and** the user's current role is `admin` or `system_admin`), on an owned account, carrying `admin_group_ids` with **at least one** management group (existing admin-tier groups; a non-system caller may name only groups they manage vendor accounts through, as owner or as a co-manager holding `can_manage_vendor_accounts`; all under one parent system group, which becomes the account's `system_group_id`, the containment root, immutable while the account stays shared). A **subscription** account may be raised to `shared` only, never `full` (`400 vendor_account.subscription_share_capped`), and only while `vendor_subscription_sharing_enabled` is on (`409 vendor_accounts.subscription_sharing_disabled`). The carried groups replace the stored ones, and the writes are ordered root, groups, level **last**, so a failed raise leaves the account private. **Lower**: the **credential** gate, so the **owner at every level** (ownership alone, an owner who lost the admin role can still un-share) and a **CM at `full` only**; it never looks at the subscription flag. Lowering to `none` is `ClearVendorAccountSharing`, one transaction (level to `none` first, then every management-group link and resource-group link deleted and the root cleared; it always runs, so it is idempotent and scrubs a leftover link); `full` to `shared` changes only the level. Answers the credential-free account. The order of refusals: `409` for the module and sharing switches (global, before any account is read), `400 vendor_account.share_level_invalid` (the level's own shape, account-independent), then the account: `404 vendor_account.not_found` for a stranger, an unknown id and system scope, `403 vendor_account.forbidden` for a caller who can see the account but may not raise or lower it (a CM trying to raise, an owner who is no longer an admin, a CM of a `shared` account lowering it), `400 vendor_account.share_level_unchanged` when the request does not move the level in the direction asked, then the subscription cap and flag and the group validation (`400 vendor_account.admin_group_required` / `.admin_group_invalid` / `.admin_group_parent_mismatch` / `.root_mismatch`). |
| `/api/portal/vendor-accounts/{id}/share-usage` | PUT | **Owner's usage opt-in** (#407). Body `{enabled: bool}`; answers `200` with the credential-free management DTO (`share_usage_with_members` reflects the new value). With it on, a **member's** read of the account (the single `GET` and the list's member rows) carries the `usage` snapshot, and Claude Code's Messages responses and Codex's Responses responses carry the plan's rate-limit headers for any caller allowed to use the account ([§9.3](../cross-cutting/compatibility-and-inference.md#93-claude-code-usage-limit-display), [§9.5](../cross-cutting/compatibility-and-inference.md#95-codex-usage-limit-display), [ADR-108](../09-architecture-decisions.md#adr-108--codex-shows-an-openai-subscriptions-usage-limits-through-an-allowlisted-x-codex-relay-and-a-per-principal-window-cache)). Owner only: `403 vendor_account.forbidden` for a CM or a member (who can see the account), `404 vendor_account.not_found` for a stranger, an unknown id and system scope; `400 request.invalid_json` for a malformed body or a body without `enabled` (nothing is written); `409 vendor_accounts.module_disabled` while the module flag is off; `500 vendor_account.share_usage_failed` on a store failure. **Not** gated on the sharing switches and allowed at any share level. |
| `/api/portal/vendor-accounts/{id}/decision-emulation` | PUT | **Owner's decision-emulation opt-in** (#380, [decision emulation](#decision-emulation)). Body `{enabled: bool}`; answers `200` with the credential-free management DTO (`decision_emulation` reflects the new value). With it on, a token with `decisions_emulation` may have its `/v1/decisions` and `/v1/systemone` requests for `gpt-6-luna` answered by emulation on the account's chat model. Owner only, the share-usage gate: `403 vendor_account.forbidden` for a CM or a member (who can see the account), `404 vendor_account.not_found` for a stranger, an unknown id and system scope; then `400 request.invalid_json` for a malformed body or a body without `enabled`; then `409 vendor_account.decision_emulation_unsupported` for an account that is not an OpenAI **subscription** account (nothing is written); `409 vendor_accounts.module_disabled` while the module flag is off; `500 vendor_account.decision_emulation_failed` on a store failure. **Not** gated on the sharing switches and allowed at any share level. |
| `/api/portal/vendor-accounts/{id}/admin-groups` | PUT | **Replace the management groups** of an account that is already shared. Body `{admin_group_ids: [...]}`; the credential gate's shape: the **owner at every level**, a **CM at `full` only** (`403 vendor_account.forbidden` for a CM of a `shared` account, `404` for a stranger, system scope included). The account must be `shared` or `full` (`400 vendor_account.not_shared`), the set must hold **at least one** group (`400 vendor_account.admin_group_required`), each an existing admin-tier group the caller may name (`400 vendor_account.admin_group_invalid`), all under one parent (`400 vendor_account.admin_group_parent_mismatch`) **which must be the account's retained root** (`400 vendor_account.root_mismatch`, checked for **every** principal, so nobody relocates a shared account by swapping its groups for ones under another system group; the root survives the last management group vanishing). Additions are written first, so the account never has zero groups mid-write. Answers the credential-free account. `409` while the module or sharing switch is off. |
| `/api/portal/vendor-account-admin-group-candidates` | GET | The admin-tier groups the caller may name as management groups (`{data:[{id, name, parent_group_id, parent_group_name}]}`, sorted by name): **system scope** every admin-tier group; anyone else exactly the groups they manage vendor accounts through (owner of the group, or a co-manager holding `can_manage_vendor_accounts`), so a plain user gets `[]`. Drives the share dialog and the management-group editor; not narrowed to one root (the assignment itself enforces an existing account's root). `409` while the module or sharing switch is off. |
| `/api/portal/vendor-accounts/{id}/resource-groups` | GET | The **owner's** resource-group self-service, the read: the resource groups the owner may enter the account into, `{data:[{id, name, member}]}` sorted by name: every group linked to an admin group the owner is a **member** of (system scope: every group) **and whose root is the account's**, with `member` = the account is in it. A group the account is in but the owner cannot reach is not listed. Owner only (`403 vendor_account.forbidden` for a CM who can see the account, `404` for everyone else, system scope included), on a `shared` or `full` account (`400 vendor_account.not_shared`). `409` while the module or sharing switch is off. |
| `/api/portal/vendor-accounts/{id}/resource-groups/{rgId}` | PUT, DELETE | Join (PUT) or leave (DELETE) **one** resource group, both **idempotent**, answering `{ok:true}`. They write the single `resource_group_vendor_accounts` row, never a whole-set replace, so the group's other accounts are untouched. Same account gate as the GET (owner only, `shared` or `full`); the group must be reachable by the owner (`404 resource_group.not_found`, also what a non-existent id gets) and, on a **join**, under the account's root (`400 resource_group.vendor_account_system_group_mismatch`; a leave needs no root check, so a link to another root can always be dropped). A co-manager of a `full` account links through the resource-group manager side below, not here. This only **links**: whether a member of the group can use the account is the routing grant's decision (live share level, provisioning, and the member token's per-account opt-in). `409` while the module or sharing switch is off. |

#### The `VendorAccount` DTO and its three views

The account DTO is rendered **for the viewer** (`portal.VendorAccountDTO`), in the view
its relation to the account earns. Whoever the viewer is, it carries **no credential
material**: the sealed key and token set are reduced to the `api_key_set` /
`subscription_connected` booleans, and a test pins the field set to an explicit
credential-free allowlist. The sharing fields, always on the wire:

| Field | Meaning |
|---|---|
| `share_level` | `none` \| `shared` \| `full`, the account's **stored** level (anything unrecognised reads `none`). With the sharing master switch off it keeps reporting what is stored: the pause is a global switch, not a property of the account. |
| `admin_groups` | The management groups, `[{id, name}]`, always an array; empty for an account not stored as shared (a link a torn raise left at `none` is not reported). |
| `system_group_id`, `system_group_name` | The containment root (name best effort, `""` when the group has since vanished). |
| `is_owner` | Whether the viewer owns the account. A CM's answer to any call that returns an account says `false`, not the owner's. |
| `shared_by` | The owner's **display name** (never the e-mail address) for a viewer who is not the owner; `""` for the owner and when the owner's name cannot be resolved. |
| `share_usage_with_members` | The owner's opt-in (`PUT .../share-usage`): whether members may see the account's `usage`. Carried as the account's actual value in the member view too (a member who sees `usage` reads `true`). |
| `decision_emulation` | The owner's decision-emulation opt-in (`PUT .../decision-emulation`), only ever `true` on an OpenAI subscription account. Management view only: the member view reads `false`. |

The three views, tried **widest first** (so a CM who is also provisioned into the
account's group reads the management view):

- **Management view**: the **owner**, a **CM** of a `shared` or `full` account (by its
  *effective* level: while the sharing switch is off a CM has no read at all) and **system
  scope** (any account, read only). Every field of the DTO, the management fields
  filled, still no secret.
- **Member view** (`memberVendorAccountDTO`): a principal that can only **route** to the
  account through a resource group it is provisioned into. It is built from an allowlist,
  deny by default, and holds only what a borrower needs to find, understand and request
  the account: `id`, `vendor`, `auth_type`, `name`, `status` (it sees that it cannot use a
  disabled account), `model_prefix`, `models` (each only `gateway_model`, `api_flavor`
  and `display_name`), the two credential booleans, `is_owner: false` and `shared_by`,
  plus the owner's usage opt-in `share_usage_with_members` (the account's actual value)
  and, **only when it is on**, `usage` (the owner's rate-limit and spend figures; the
  list's member rows and so the dashboard carry it too).
  **Everything else is withheld** and reads as its zero value on the wire (`usage` is
  omitted without the opt-in): `share_level`, `admin_groups`, `system_group_id` /
  `system_group_name` (who manages the account and where it is rooted), `base_url`
  (where the owner's key is sent), each model's `upstream_model` (the
  vendor's own id; the member requests the gateway name) and the timestamps. One builder
  renders it for **both** the single read and the member-only rows of the list, so the two
  cannot differ.
- **Nothing**: a stranger, a member of nothing, a paused or lowered account and an
  unlinked account are all the **same `404 vendor_account.not_found`**. A store error
  while deciding reach fails the read, never grants it.

A member's read needs **reach**, not the per-token opt-in: the read gate admits a
principal iff it can route to the account through the shared arm of the grant (live
`shared`/`full` by its effective level, a subscription account needing subscription
sharing, the principal provisioned into a resource group containing it), the same
predicate the list's member rows use. The opt-in gates *using* an account; reading is how a
member finds an account to opt a token into. A principal without a user identity is never a
member of this page, even a service provisioned into the group.

`VendorConnectionCheck` (the `/check` response, always `200` when the check ran):

| Field | Meaning |
|---|---|
| `status` | `valid` (the vendor accepted the credential), `invalid` (the vendor definitively rejected it, HTTP 401), or `unverifiable` (no clean answer: vendor unreachable, rate-limited or unexpected, or nothing to test — an unset API key, an unconnected subscription, or an access token that is expired but refreshable). `unverifiable` says **nothing** about the credential. |
| `detail` | A short English status phrase (the HTTP status and, when the vendor sent one, its short error code; the "nothing to test" cases carry an explanatory phrase with no HTTP status, since no request was made). Never contains a credential; the portal shows it only as a secondary technical line, the headline being localized from `status`. |
| `checked_at` | RFC 3339 UTC time the verdict was produced. |

The verdict is about the **credential only**: no model is named, so a chat that
fails while the check says `valid` is a model problem, not an authentication one.

The `refresh` object of the `/models/refresh` response (always `200` when the refresh ran; the sibling `account` is the credential-free account DTO as it now serves its models):

| Field | Meaning |
|---|---|
| `status` | `ok` (the vendor served a usable list and it replaced the account's models) or `unverifiable` (nothing usable could be had; the models were kept). `unverifiable` says **nothing** about the credential — a rejected token is the `/check` verdict, not this one. |
| `discovered` | The number of models now served from the discovery; `0` when `unverifiable`. |
| `detail` | A short English phrase: how many models were stored (and how many entries were dropped as unusable), or why nothing was and that the current models were kept. Never contains a credential or vendor text. |

The `refresh` object of the `/usage/refresh` response (always `200` when the call ran; the sibling `usage` is the stored snapshot after the call, or `null`):

| `status` | Meaning |
|---|---|
| `ok` | The vendor was asked, answered usably and the snapshot was stored (for an OpenAI subscription merged over what the passive header scrape stored, never blanking a known field; for an OpenRouter or Kilo api key stored as fetched). |
| `fresh` | The on-view-lazy TTL skipped the pull; the vendor was **not** called and the stored snapshot is answered as it is. It says the pull was skipped, not that the data is current. Never returned with `?force=1`. |
| `unverifiable` | Nothing usable could be had (no usable token or no API key set, the vendor unreachable or answering with an error or an unusable body, which is what Kilo's undocumented balance endpoint is expected to do while the stored key type is unconfirmed, or the snapshot could not be stored); the stored snapshot is kept. Says **nothing** about the credential. |
| `unsupported` | The account has no active usage pull (anything but an OpenAI subscription or an OpenRouter or Kilo api key); no credential was opened. |

The TTL's last-pull time is **recorded only when the vendor was actually reached** (an answer of any kind counts; a missing token or an already-ended request does not), lives in memory only and is forgotten on restart ([External Vendor Accounts §5.5](../cross-cutting/external-vendor-accounts.md#55-the-dedicated-usage-refresh-and-its-lazy-ttl)).

Error codes specific to this surface (all `vendor_account.*` except the feature
switches and the resource-group ones), with their HTTP status:

| Code | Status | Meaning |
|---|---|---|
| `vendor_accounts.module_disabled` | 409 | The master flag is off (like `netbird.module_disabled`). Also answers every sharing endpoint, the module flag being checked before the sharing switch. |
| `vendor_accounts.sharing_disabled` | 409 | The `vendor_account_sharing_enabled` master switch (default **off**) is off, so every share-level, management-group, resource-group-link and RG-manager vendor-account call is refused (`PUT .../share-level`, `PUT .../admin-groups`, `GET /vendor-account-admin-group-candidates`, the owner's `.../resource-groups[/{rgId}]`, and `PUT /resource-groups/{id}/vendor-accounts` with its `GET .../vendor-account-candidates`). It is answered **before any account or group is read**, whoever asks and whatever the ids, so it reveals nothing; while it is on a `403`/`404`/`400` below applies instead. |
| `vendor_accounts.subscription_sharing_disabled` | 409 | Raising a **subscription** account (`PUT .../share-level` to `shared`) while `vendor_subscription_sharing_enabled` (default **off**, subordinate to the master switch) is off. Lowering is never refused by it. |
| `vendor_accounts.subscriptions_disabled` | 409 | The `vendor_subscriptions_enabled` switch is off, so creating a `subscription` account (`POST /api/portal/vendor-accounts`) or any connect (`connect/import`, `connect/begin`, `connect/complete`, `connect/device/begin`, `connect/device/poll`) is refused. It is checked **late**: on a connect after the master-flag, owner and subscription-only checks, so a non-owner or unknown id is still `404 .not_found` and an api-key account still `400 .not_subscription`; on a create after the request validation, so a malformed request, or a preset vendor asked for a `subscription`, is still its `400`. An api-key account is never refused with it. Reading, renaming and deleting an existing account are unaffected, and so are the owner's `/check`, `/models/refresh` and `/usage/refresh` actions ([what the switch does and does not stop](../cross-cutting/external-vendor-accounts.md#7-feature-flag-and-routing-mode)). |
| `vendor_account.not_found` | 404 | No such account, or one the caller may not see: not owned by the caller, and the caller is neither a CM of it (while it is `shared`/`full`) nor, for a read, a member that can route to it (no-existence-leak; the same answer for an unknown id, a stranger, system scope on a write, a co-manager without `can_manage_vendor_accounts`, and an account whose level was lowered or whose sharing is paused). |
| `vendor_account.name_required` | 400 | The name is blank. |
| `vendor_account.vendor_invalid` / `.auth_type_invalid` / `.status_invalid` | 400 | An enum field is outside its allowed set. `.auth_type_invalid` is also what an OpenAI-compatible vendor or `google_native` answers to `auth_type: subscription`, which they do not have. |
| `vendor_account.model_prefix_invalid` | 400 | The model prefix is longer than 64 characters, contains `..`, or contains anything but `A-Z a-z 0-9 - _ . ~ : / @ +`. |
| `vendor_account.base_url_required` | 400 | An `openai_compatible` (Custom) account was created without a `base_url` (the named presets default theirs). |
| `vendor_account.base_url_invalid` | 400 | The `base_url` is not an https URL with a host, or carries userinfo, a query, a fragment or a space. |
| `vendor_account.api_key_not_allowed` | 400 | An API key was sent to a non-`api_key` account. |
| `vendor_account.api_key_invalid` | 400 | A blank (whitespace-only) API key; send `""` to clear instead. |
| `vendor_account.api_key_key_required` | 400 | No encryption key to seal the API key on a disk-backed store. |
| `vendor_account.forbidden` | 403 | Two uses. `CreateVendorAccount` attempted by a principal that is not a user (a service principal has no owner to assign). And, for **sharing**, a caller who **can already see** the account (a CM of a `shared` or `full` one) but may not do this: a credential call, the delete or a management-group or resource-group assignment at `shared`; a raise (only the owner who is an admin may raise); a connection test, model refresh or usage refresh on a **subscription** account (owner-only even at `shared`); the RG-manager side adding a `shared` account (only `full` is linked from there). A stranger reaching an existing account gets `404 .not_found`, not this: "not found" would be a lie to a caller the account is no secret from. |
| `vendor_account.field_immutable` | 400 | A PATCH tried to change `base_url` or `auth_type`, which are create-only. Answered **after** the authorization gate (so a stranger still gets the `404`, a CM at `shared` the `403`) and before anything is applied. |
| `vendor_account.share_level_invalid` | 400 | The requested `level` is not `none`, `shared` or `full`. |
| `vendor_account.share_level_unchanged` | 400 | The request does not move the level in the direction asked: a raise to a level at or below the stored one, or a lower to one at or above it. |
| `vendor_account.subscription_share_capped` | 400 | A **subscription** account may be raised to `shared` at most, never `full`: its OAuth credential stays strictly owner-only. |
| `vendor_account.admin_group_required` | 400 | A raise or a management-group replace with no group (at least one is required). |
| `vendor_account.admin_group_invalid` | 400 | A named group is not an existing admin-tier group the caller may name (for a non-system caller, one they manage vendor accounts through). |
| `vendor_account.admin_group_parent_mismatch` | 400 | The named groups do not share one parent system group. |
| `vendor_account.root_mismatch` | 400 | The named groups' parent differs from the account's retained containment root (immutable while the account stays shared; a downgrade to `none` resets it). |
| `vendor_account.not_shared` | 400 | The call needs a shared account and the account is `none`: assigning management groups, the owner's resource-group self-service, or adding it from the RG-manager side (which accepts only `full`: a `shared` account there is `403 vendor_account.forbidden`, above, and only a `none` one is this `400`). Answered only to a caller the gate has already let through, so it confirms nothing to a stranger. |
| `resource_group.not_found` | 404 | On the **owner's** resource-group self-service: a resource group the owner cannot reach (not linked to an admin group they are a member of), also what a non-existent id gets. |
| `resource_group.vendor_account_system_group_mismatch` | 400 | The account's containment root is not the resource group's, on a join (owner self-service) or an add (RG-manager side). |
| `resource_group.vendor_account_candidates_failed` / `resource_group.update_failed` | 500 | The uncategorized (store-failure) fallbacks of the RG-manager side: `GET /resource-groups/{id}/vendor-account-candidates`, and `PUT /resource-groups/{id}/vendor-accounts`, which answers the `resource_group.update_failed` it shares with the other resource-group writes. |
| `vendor_account.not_subscription` | 400 | A connect was attempted on an `api_key` account. |
| `vendor_account.connect_token_required` / `.connect_code_required` | 400 | The import token / the pasted code is missing. |
| `vendor_account.connect_state` / `.device_connect_state` | 400 | No connect (or device connect) is in progress, it expired, or the pasted state does not match. |
| `vendor_account.connect_rejected` | 400 | The vendor rejected the code. **Never a 401** — the portal treats a 401 from this API as an expired session. |
| `vendor_account.connect_invalid_credentials` | 400 | A token import whose access token the vendor definitively rejected (HTTP 401 from the validation probe); nothing was stored. Never raised for an unreachable or inconclusive vendor. Also a 400, never a 401, for the same reason. |
| `vendor_account.connect_upstream_failed` | 502 | The vendor was unreachable or answered unusably. |
| `vendor_account.connect_key_required` | 400 | No encryption key to seal the OAuth token set on a disk-backed store. |
| `vendor_account.device_not_supported` | 400 | The device-code flow was attempted for a non-OpenAI account. |
| `vendor_account.credential_unreadable` | 409 | The connection test (`/check`), the model refresh (`/models/refresh`) or the usage refresh (`/usage/refresh`) could not open the stored credential (an OAuth token set or an API key, also for the api-key usage pull) — the encryption key is lost or was never configured, or the sealed value no longer decrypts (corrupt, or sealed under another key). A state of the account, deterministic and fixed by reconnecting it: never a `400` (nothing in the request is wrong), never a `401` (the portal reads that as an expired session) and not a `500`. Read-path only; sealing on a keyless disk store stays `.api_key_key_required` / `.connect_key_required`. It is **not** a verdict: a rejected credential is a normal `200` with `status: invalid`. |
| `vendor_account.check_failed` | 500 | The connection test failed for a reason outside the known states above (the uncategorized fallback of `/check`). Not a verdict either. |
| `vendor_account.refresh_failed` | 500 | The model refresh failed for a reason outside the known states above (a store failure; the uncategorized fallback of `/models/refresh`). A vendor that cannot be asked is **not** this: it is a `200` with `refresh.status: unverifiable`. |
| `vendor_account.usage_refresh_failed` | 500 | The usage refresh failed for a reason outside the known states above (a store failure; the uncategorized fallback of `/usage/refresh`). A vendor that cannot be asked is **not** this: it is a `200` with `refresh.status: unverifiable`. |
| `vendor_account.price_failed`, `vendor_account.costs_failed`, `vendor_account.limits_failed` | 500 | The uncategorized fallbacks of `/price`, `/costs`, `/limits` and `GET /api/portal/me/vendor-limits`. |
| `vendor_price.invalid` | 400 | `PUT .../price` with a rejected price (see the route). Answered after the 404/403 gate; nothing is written. |
| `vendor_limit.invalid` | 400 | A rejected vendor cost limit, from `PUT .../limits` or from the vendor budget fields of the user and service limits (see the routes). Answered after any 404/403 gate; nothing is written. |
| `vendor_cost.invalid_query` | 400 | `GET .../costs` with an invalid query (see the route). Answered after the 404/403 gate. |
| `vendor_account.{list,create,get,update,delete,connect}_failed` | 500 | The uncategorized fallback for each operation. |
| `vendor_account.decision_emulation_unsupported` | 409 | `PUT .../decision-emulation` on an account that is not an OpenAI subscription account (checked after the 404/403 gate and the missing-`enabled` check); nothing is written. |
| `vendor_account.decision_emulation_failed` | 500 | The uncategorized (store-failure) fallback of `PUT .../decision-emulation`. |
| `vendor_account.share_level_failed` / `.share_usage_failed` / `.admin_groups_failed` / `.admin_group_candidates_failed` / `.resource_groups_failed` | 500 | The uncategorized (store-failure) fallbacks of `PUT .../share-level`, `PUT .../share-usage`, `PUT .../admin-groups`, `GET /vendor-account-admin-group-candidates` and the owner's `.../resource-groups[/{rgId}]`. |

### Vendor account groups

A **vendor account group** is a user's personal, ordered set of their own and shared-with-them
accounts of one vendor, routed across as one logical account
([External Vendor Accounts §12](../cross-cutting/external-vendor-accounts.md#12-vendor-account-groups),
[ADR-112](../09-architecture-decisions.md#adr-112--vendor-account-groups-are-personal-ordered-same-vendor-sets-that-shadow-their-members-fail-over-per-account-and-model-on-status-only-limit-errors-and-skip-thresholds-for-members-whose-usage-is-not-shared)).
The endpoints sit behind the same `gateway:use` session scope (and CSRF on writes) as the
vendor-account ones and answer `409 vendor_accounts.module_disabled` while the
`vendor_accounts_enabled` master flag is off; there is no new flag. Groups are **personal**:
every endpoint acts on the caller's own groups only, a stranger's or unknown id is `404`
(no existence leak), and a principal without a user id cannot create one.

| Path | Methods | Purpose |
|---|---|---|
| `/api/portal/vendor-account-groups` | GET/POST | **GET** lists the caller's own groups (`{groups:[VendorAccountGroup…]}`, id order, never `null`) with their computed member states. **POST** creates one, `{name, vendor, model_prefix?, status?, threshold_five_hour_pct?, threshold_weekly_pct?, threshold_credits_pct?, account_ids?}` → `201` with the group. A missing threshold is **99**, a blank `status` is `active`; `vendor` is fixed at create; `account_ids` is the member list in order. A refused create leaves no memberless group behind. |
| `/api/portal/vendor-account-groups/{id}` | GET/PATCH/DELETE | Read one group with its member states; **PATCH** is a partial update of `{name?, model_prefix?, status?, threshold_five_hour_pct?, threshold_weekly_pct?, threshold_credits_pct?}` (the vendor and the members are not editable here); **DELETE** answers `{ok:true}`. A token policy that still names a deleted group simply matches nothing. |
| `/api/portal/vendor-account-groups/{id}/members` | PUT | **Replace the member set and order** with `{account_ids:[…]}` (the slice order is the priority order, positions `1..n`) and answer with the group. Atomic: a rejected set leaves the previous one untouched. |

A member is accepted only when it has the group's **vendor** (equal `vendor_accounts.vendor`,
so `google` and `google_native` cannot be mixed), is **reachable by the group's owner right
now** (owned, or in the owner's routing grant) and is listed once. This is a save-time
check; routing re-checks reach live, so a later loss of access needs no data step. A save
that makes the group's model names collide with an own account outside the group or with
another own group is refused (`vendor_account_group.prefix_conflict`); a name shared with
one of the group's own members is fine.

#### The `VendorAccountGroup` DTO

| Field | Meaning |
|---|---|
| `id`, `vendor`, `name`, `model_prefix`, `status` | `id` is `vag_` plus 32 hex characters; `status` is `active` or `disabled` (a disabled group is neither listed nor routed). |
| `thresholds` | `{five_hour_pct, weekly_pct, credits_pct}`, whole percentages 1..100 (default 99); a member at or over the threshold of a category it **reports** is skipped. |
| `active_member_id` | The member routing would pick **ignoring the requested model** (so it is model-independent), `""` when no member is usable. |
| `members[]` | In priority order: `account_id`, `account_name`, `auth_type`, `owner_name` (only for a member somebody else owns), `position` (the 1-based index in the returned order, not a stored value), `state`, `reason`, `pct?`, `free_at?`, `cooldowns[]` of `{model, until}`, and `usage?`. |
| `members[].state` | `active` (the member routing picks), `available`, `over_threshold` (`reason` is the first blocking category `five_hour`, `weekly` or `credits`, with `pct` and `free_at`, the moment every block lifts, when known), `cooldown` (after a vendor limit error; `cooldowns` lists the models and `free_at` is the last end) or `not_usable` (`reason` `disabled`, `needs_reconnect`, `subscriptions_disabled` or `not_reachable`). |
| `created_at`, `updated_at` | As elsewhere. |

For a shared member whose owner has **not** switched on the usage opt-in
(`share_usage_with_members`), `pct`, `usage` and a window-derived `free_at` are never set:
only `active`, `cooldown` (its end from the vendor's `Retry-After` or the 60 s default,
never from a scraped window reset) or `not_usable` is shown, so the group view cannot
reveal figures the borrower is not entitled to.

| Code | Status | Meaning |
|---|---|---|
| `vendor_accounts.module_disabled` | 409 | The master flag is off. |
| `vendor_account_group.not_found` | 404 | An unknown id, a stranger's group, or a principal without a user. |
| `vendor_account_group.forbidden` | 403 | `POST` by a principal that is not a user (a service has no owner to assign). |
| `vendor_account_group.name_required` | 400 | The name is blank. |
| `vendor_account_group.vendor_invalid` | 400 | The vendor is not a known vendor id. |
| `vendor_account_group.model_prefix_invalid` | 400 | The prefix is longer than 64 characters, contains `..` or anything but `A-Z a-z 0-9 - _ . ~ : / @ +`. |
| `vendor_account_group.status_invalid` | 400 | The status is not `active` or `disabled`. |
| `vendor_account_group.threshold_invalid` | 400 | A threshold is not a whole number from 1 to 100. |
| `vendor_account_group.member_vendor_mismatch` | 400 | A member is an account of another vendor than the group. |
| `vendor_account_group.member_unreachable` | 400 | A member is not an account the group's owner can use (unknown, someone else's and not shared with them, or no longer shared). |
| `vendor_account_group.member_duplicate` | 400 | An account is listed more than once. |
| `vendor_account_group.prefix_conflict` | 400 | The group's public model names would collide with another of the owner's accounts (outside the group) or groups. |
| `vendor_account_group.failed` | 500 | The uncategorized fallback of every group endpoint (a store failure). |

### Groups, projects, services, resource-groups (governance model)

| Path | Methods | Purpose |
|---|---|---|
| `/api/portal/groups`, `/groups/{id}[/...]` | GET/POST, GET/PUT/DELETE + members/managers/candidates/accept/decline | User-group CRUD, membership, co-manager permissions, invitations. A co-manager carries **six** independent permission flags (`can_manage_users`, `can_manage_group`, `can_manage_servers`, `can_manage_services`, `can_manage_resources`, `can_manage_vendor_accounts`) and a seventh, `can_manage_storage_servers` (default `false`, never granted by `can_manage_servers`), accepted on `POST /groups/{id}/managers` and `PATCH /groups/{id}/managers/{userId}`; the group DTO (`UserGroupDTO`) reports each **relative to the caller** (the owner, or a co-manager holding the flag, or a `system_admin`) and the roster row (`UserGroupMemberDTO`) reports the row's **stored** flags, all `false` for a non-manager row. `can_manage_vendor_accounts` (default `true` for a new or pre-existing co-manager row) lets its holder manage the vendor accounts assigned to the group, at the level the share model allows ([External Vendor Accounts §8](../cross-cutting/external-vendor-accounts.md#8-authorization-by-share-level)) |
| `/api/portal/groups/invitations` | GET | Caller's own pending group invitations |
| `/api/portal/projects`, `/projects/mine`, `/projects/{id}[/...]` | GET/POST, GET, GET/PUT/DELETE + members/candidates/groups/tokens | Project CRUD, ownership transfer, member/group/token management (owner/admin only inside the service) |
| `/api/portal/services`, `/services/{id}[/...]` | GET/POST, GET/PUT/DELETE + tokens/admin-groups/resource-groups | Service (service-account) CRUD, delegate-scoped token issuance and editing (`PATCH /services/{id}/tokens/{tid}` edits a token's per-token options in place, issue #421; a service token takes the vendor-account opt-in `vendor_access` on create and update, [Token vendor access](#token-vendor-access)), and the service-side resource-group self-service, the provisioning that lets its tokens reach a shared vendor account: `GET /services/{id}/resource-groups` lists the groups the caller can reach (linked to an admin group they are a member of) with a `member` flag, `PUT`/`DELETE /services/{id}/resource-groups/{rgId}` add/remove the single `service` provision row (the same `resource_group_provisions` row the resource-group provisions editor writes, never its whole-set replace). Caller must manage the service (`can_manage_services` owner/co-manager of a linked admin group, or system scope; a delegate does not qualify) **and** be a member of an admin group the resource group is linked to; anything else is a no-leak 404 |
| `/api/portal/resource-groups`, `/resource-groups/{id}[/...]` | GET/POST, GET/PATCH/DELETE + servers/admin-groups/provisions/candidates/vendor-accounts/vendor-account-candidates | Resource-group CRUD, server membership, provisioning to users/groups/services, and the **vendor-account side**. `ResourceGroupDTO` carries `vendor_accounts` (`[{id, name}]`, credential-free, always an array, every stored link listed, one the manager may not operate and one whose account is no longer shared included; empty while the vendor-accounts module flag is off). `PUT /resource-groups/{id}/vendor-accounts` (`{vendor_account_ids: [...]}`) **replaces** the group's vendor-account set (the delta model of the server membership, all-or-nothing validation, answering the group). The caller must manage the group (`404 resource_group.not_found` otherwise, a stranger and an unknown id alike) and, for **each account they add**, must **operate** it (`404 vendor_account.not_found`, system scope included: it never bypasses an account write), the account must be `full` (`403 vendor_account.forbidden` at `shared`, where only the owner's self-service links it; `400 vendor_account.not_shared` below that) and rooted where the group is (`400 resource_group.vendor_account_system_group_mismatch`); any failure aborts the whole call before a write. **Removal needs only the group**: whoever manages it can drop any link, including one they could not add. `GET /resource-groups/{id}/vendor-account-candidates` lists what that PUT would accept (`{data:[{id, name}]}`: the `full` accounts the caller operates, their own and the ones they co-manage, under the group's root; accounts already in the group included so the picker shows the selection). Both are `409` while the module or sharing switch is off |
| `/api/portal/resource-groups/{id}/storage-provisions` | GET/PUT | `gateway:use` + resource-group manager | The group's storage-access targets, `{"data":[…]}` on GET and `{"provisions":[{kind,target_id}]}` on PUT (same shape as `/provisions`), a separate set that never grants routing. PUT additionally needs the storage right on a storage-role server in the group, else `403 resource_group.storage_provision_forbidden` ([ADR-132](../09-architecture-decisions.md#adr-132--storage-access-provisions-are-a-separate-set-and-never-grant-routing)) |
| `/api/portal/server-admin-group-candidates` (optional `roles=ai,storage` query: the groups where the caller holds the right of every named role; a role outside the vocabulary is `400 server.role_unknown`), `/service-admin-group-candidates`, `/resource-group-admin-group-candidates`, `/vendor-account-admin-group-candidates`, `/admin-owner-candidates` | GET | Addable-candidate lists for the respective admin-group/owner pickers |
| `/api/portal/admin/users/{id}/limits` | GET/PUT | Per-user rate/quota/budget limit management — **`admin`** scope (plus a manageable-user-set check for a non-`system` caller), deliberately no self-service path. The PUT additionally re-checks `isAdmin` inside the service; see [Security §12](../cross-cutting/security-auth-rbac.md#12-delegated--resource-scoped-authorization). The PUT body is the bare `LimitConfigDTO` (what the GET answer carries as `limits`; both verbs answer `{limits, usage}`), and it also carries the **admin vendor cost budget** ([ADR-127](../09-architecture-decisions.md#adr-127--vendor-cost-limits-are-read-time-vendor-cost-with-a-tolerance-band-enforced-after-resolve-with-a-same-group-only-fallback)): `vendor_cost_budget` (above 0, or 0 = off), `vendor_cost_budget_currency` (`EUR`\|`USD`), `vendor_cost_budget_period` (`day`, `week` or `month`, default `month`) and `vendor_cost_tolerance_pct` (0 to 100, `null` = the default 10). All four unset is off; any of them set needs a valid amount and currency, else `400 vendor_limit.invalid`. The configuration is written whole, so a PUT without the four fields clears the budget. The answer's `usage` gains `vendor_cost`, the budget's reading (a `VendorLimitReading`, as `/api/portal/me/vendor-limits` describes it), omitted without a budget. A service carries the same fields in the `limits` object of its create and update body and in `limits` and `limits_usage` of its DTO (`/api/portal/services`) |

### Feature flags / small read-only status

| Path | Purpose |
|---|---|
| `/api/portal/netbird/enabled` | Whether NetBird integration is enabled (boolean only, no config leak) |
| `/api/portal/certificates/enabled` | Whether the certificate module is enabled |
| `/api/portal/vendor-accounts/enabled` | Whether the vendor-accounts ("Anbieter") module is enabled, whether subscription accounts are allowed and whether sharing is on and whether subscription accounts may be shared (`{module_enabled, subscriptions_enabled, sharing_enabled, subscription_sharing_enabled}`; readable by any user even while off, to gate the nav item and the sharing controls) |
| `/api/portal/health-check-interval` | Live app-health probe cadence (read-only mirror of a system setting) |
| `/api/portal/agent-presence-timeout` | Live agent-presence timeout (read-only mirror of a system setting) |

### Legacy / additional

| Path | Auth | Purpose |
|---|---|---|
| `/api/usage` | Bearer, `gateway:use` | Legacy simple own-usage-by-user endpoint (bearer-only, superseded by `/api/portal/usage*`) |
| `/api/admin/users`, `/api/admin/users/{id}` | Session-or-bearer, **`admin`** | Legacy top-level admin user list/detail (distinct from the portal-namespaced `/api/portal/admin/users/{id}/limits`) |

### Storage catalog, uploads and Hugging Face import

The routes above are behind `requireWebScope(gateway:use)` like every portal route (session
cookie with the CSRF header, or a bearer token). A server the caller cannot see, or an unknown
one, is `404 server.not_found`; a viewer of a server (read gate only) who calls a manage route
gets `403 storage.manage_forbidden`
([Storage Servers §2](../cross-cutting/storage-servers.md#2-rights)). An error not named below is
`500` with the route's default code (`storage.catalog_failed`, `storage.job_failed`,
`storage.upload_failed`, `storage.hf_failed` or, for the copy routes, `storage.copy_failed`).

| Status | Code | When |
|---|---|---|
| 400 | `storage.upload_invalid` | The upload request fails validation (the message names the field) |
| 400 | `storage.version_not_allowed` | A model package carries a version |
| 400 | `storage.hf_invalid_repo` | Repository or revision outside Hugging Face's alphabet |
| 400 | `storage.hf_import_invalid` | The import request fails validation (category, name, paths) |
| 400 | `storage.invalid_limit` | `limit` is not a non-negative integer |
| 403 | `storage.manage_forbidden` | A viewer attempts a manage action |
| 404 | `storage.package_not_found`, `storage.upload_not_found` | No such package, or an upload job that does not exist, is not an upload or belongs to another server |
| 408 | `storage.chunk_incomplete` | The chunk body stopped arriving (per-read deadline of 60 s) |
| 409 | `storage.package_exists` | A package of that key exists and is not `failed` |
| 409 | `storage.package_busy` | The package is being changed (a queued or running job, or `deleting`) |
| 409 | `storage.job_finished` | The job is already finished |
| 409 | `storage.dir_not_configured` | The storage role is not effective, or has no directory for the kind |
| 409 | `storage.space_unknown`, `storage.space_insufficient` | No recent disk sample names the directory, or the files plus the margin do not fit |
| 409 | `storage.no_secure_path` | The gateway can reach the listener neither over TLS nor over the mesh or loopback |
| 409 | `storage.upload_pending` | The agent has not applied the upload's document yet (`Retry-After: 1`) |
| 409 | `storage.hf_listing_not_ready` | The listing is still pending or has failed |
| 409 | `storage.package_not_ready` | A copy of a package that is not `ready` (or whose archive manifest is unreadable) |
| 400 | `storage.copy_invalid` | The copy request fails validation (1 to 32 distinct target ids) |
| 409 | `storage.secret_key_required` | A disk-backed store without the encryption key cannot keep the upload secret |
| 410 | `storage.hf_listing_expired` | The listing is unknown, another server's or past its 5-minute cache |
| 411 | `storage.length_required` | A chunk without `Content-Length` |
| 429 | `storage.hf_listing_limit` | Too many pending or cached listings |
| 502 | `storage.agent_unreachable` | The listener is not listening, its port is unknown, or no HTTP answer came |
| 502 | `storage.agent_bad_response` | The listener answered without a code, with a code the gateway does not know, or with an unexpected status |

A chunk relay also answers the **listener's own codes**, with the gateway's error envelope
(`error.code`, `error.message`) plus the listener's top-level fields `code`, `received_bytes`
(on an offset mismatch, the bytes to resume from) and `error_code` (a failed session's job
code): `400 upload.invalid_request`, `409 upload.offset_mismatch`, `409 upload.size_exceeded`,
`409 upload.hash_mismatch`, `409 upload.session_failed`, `413 upload.chunk_too_large`,
`507 upload.no_space`, and, as `502`, `upload.io_failed` and `upload.unauthorized`. Only these codes are
relayed (any other listener code is `502 storage.agent_bad_response`), and `error_code` only when it has
the shape of a code (at most 64 bytes of lowercase letters, digits, `.` and `_`), else it is left out.

Bodies:

- **Catalog** `GET .../packages`: `{packages:[{id, kind, category, name, version,
  archive_format, source, hf_repo, hf_revision, state, error, size_bytes, unpacked_bytes,
  files:[{rel_path, size_bytes, sha256}], entry_count, platform, install_script, entrypoints,
  network, created_at}], can_manage, status:
  {effective, declared, binaries_dir, models_dir, listening, tls, hf_token_configured,
  listen_port, max_concurrent_transfers, max_transfer_mbps}}`. `hf_token_configured` is
  `false` for a viewer. `platform`, `install_script` (whether the archive's `op-package.json`
  names a script), `entrypoints` (always an array) and `network` come from the package's
  descriptor; a legacy binary and every model have `platform` `""`, `install_script` and
  `network` `false` and no entry points ([Storage Servers §7](../cross-cutting/storage-servers.md#7-the-storage-catalog)).
- **Job** (`DELETE` answer, `jobs`, `hf/imports`): `{id, kind, state, initiated_by,
  initiated_by_name, source_server_id, target_server_id, package_id, error_code,
  error_message, package, bytes_total, created_at, started_at, finished_at, install_target?,
  script_log?, progress?}`, `install_target` being a copy's `native` or `wsl:<distro>` and
  `script_log` the bounded output tail of a scripted copy's finished run, shown only to a caller
  who manages the target server (`authorizeServer`), never live,
  `progress` being `{phase, bytes_done, bytes_total, rate_bps, eta_seconds, current_file?,
  updated_at}` and `package` the snapshot of the package at job creation.
- **Copy** `POST .../copies`: request `{targets:[{server_id, target}]}` or the older
  `{target_server_ids}`; each result is `{target_server_id, target, job?, error_code?}`, the `job`
  being a queued job (above) or `error_code` one of `copy.target_not_configured`,
  `copy.kind_not_configured`, `copy.helper_unavailable`, `copy.platform_mismatch`,
  `copy.scripts_unsupported`, `copy.scripts_not_allowed`, `copy.already_present`,
  `copy.collision`, `copy.already_running`, `copy.no_network_path`, `copy.space_unknown`,
  `copy.space_insufficient`, `server.not_found`, `storage.package_not_ready` or
  `storage.copy_failed` (verdict order and meaning:
  [Storage Servers §16.1](../cross-cutting/storage-servers.md#161-creating-copies)). `GET
  .../copy-targets` carries the same codes as `reason`. A repeated target is collapsed into its
  first occurrence, not refused.
  `copy.already_present` (same kind, category, name, version and digest installed) and
  `copy.collision` (same coordinates, another digest) are judged only for a target whose agent
  declares `runtime_installed_binaries` and `storage_target`, on the same target; neither creates a job. A copy job's `package` snapshot of a binary also holds its archive `entries` and
  `unpacked_bytes`, and a script package's `install_script: true`; the reduced job of a caller who cannot see the source keeps only
  `package.{kind, category, name, version}` and a blank `source_server_id`, `package_id` and `error_message`
  ([Storage Servers §16.5](../cross-cutting/storage-servers.md#165-outcomes-cancel-and-progress)).
- **Installed packages** `GET /api/portal/servers/{id}/installed-packages`: `{supported,
  allow_installed_binaries, packages:[{install_job_id, package_id, kind, category, name,
  version, digest, path, files, bytes, installed_at, target, snapshot_digest,
  install_snapshot_digest, state_changed, verification?, delete_job?}]}`; `supported` is whether the
  agent declares `runtime_installed_binaries` and `storage_target`, `allow_installed_binaries`
  the agent-local opt-in as the agent reports it (display only), `path` the absolute installed
  path, `target` `native` or `wsl:<distro>`, `delete_job` (the job shape above) the running delete or else the newest failed or
  cancelled one. The witness is display only and never permits, blocks or gates anything:
  `snapshot_digest` is the digest the agent recomputed from the installed tree,
  `install_snapshot_digest` the one the install job recorded (looked up only for a row with a
  witness), `verification` `{state: ok|failed, class?, at}` the agent's last re-verification
  (`at` since when that result holds), and `state_changed` true when it failed or both digests are
  set and differ ([Storage Servers §20.5](../cross-cutting/storage-servers.md#205-re-verification-and-the-gateway-witness)). The `DELETE` answers a `delete_installed` job: no `source_server_id` or
  `package_id`, the server as `target_server_id`, `package` holding kind, category, name, version
  and `install_job_id`; its failure codes include `install.package_in_use` and
  `install.ledger_unavailable`, and for a snapshot package `install.package_changed`.
- **Upload** `POST .../uploads`: request `{kind, category, name, version, archive_format,
  files:[{rel_path, size, expected_sha256}]}`.
- **Listing** `POST`/`GET .../hf/listings`: request `{repo, revision}`; answer
  `{request_id, state, repo, revision, commit, error_code, files:[{path, size, lfs,
  importable}], truncated}`. **Import** request `{request_id, category, name, paths}`
  (body at most 4 MiB).

[Storage Servers §7-12 and §16](../cross-cutting/storage-servers.md#7-the-storage-catalog) describe what
each route does.

### Storage mirror

The mirror routes ([Storage Mirror](../cross-cutting/storage-mirror.md), `portal_mirror_endpoints.go`) are behind
`requireWebScope(gateway:use)`; the finer gates are in the service ([Storage Mirror
§12](../cross-cutting/storage-mirror.md#12-rights-and-the-portal)). A create answers `201`, an update `200`, a delete
and a key rotation `204`. Starting a prefill run, a cache delete and a cache listing answer **`202`**: the
gateway records the work, and the agents carry it out later through their transfer documents.
Lists answer `{"data":[…]}`, a wrong method `405 request.method_not_allowed` with `Allow`, an
undecodable body `400 request.invalid_json`. A `400 mirror.*` answer's `message` is the detail
of the refusal: the field, the prefill entry (by index) or the reference at fault, for example
`prefill entry 3 spec refused: direct reference`; it is built from request values only, never
from a key. The portal shows it in parentheses after the code's label.

| Status | Code | When |
|---|---|---|
| 400 | `mirror.name_invalid` | A source or profile name breaks the naming rule |
| 400 | `mirror.type_unknown` | No storage server reports the source type |
| 400 | `mirror.config_invalid` | A field fails validation, a referenced source or profile does not exist, or a cache delete the server cannot perform |
| 400 | `mirror.profile_conflict`, `mirror.profile_primary`, `mirror.profile_target_invalid` | A source listed twice, two sources of one variant group, more than 16 `apt` or `oci` sources, two `oci` sources with `library_prefix` `true`, or a source change that would make a profile holding it break one of these rules or move it between a type with `own_port` and one without (the message names the profile); not exactly one primary among the sources of a type whose descriptor sets `primary` (or a primary flag on a type whose descriptor does not); a target that fails the target fields of the profile's source types |
| 403 | `storage.manage_forbidden` | A storage viewer asked for a manage action |
| 403 | `portal.principal_forbidden` | A write that needs system scope (below) |
| 404 | `mirror.not_found`, `server.not_found` | An unknown source, profile, run or key set; a server the caller cannot see |
| 404 | `mirror.cache_list_expired` | A cache listing that is unknown, expired or of another server |
| 409 | `mirror.name_taken` | The name is in use |
| 409 | `mirror.source_in_use`, `mirror.profile_in_use` | A delete of a source or profile still in use |
| 409 | `mirror.prefill_running`, `mirror.no_resolver` | The profile has an active run; no storage server can resolve it |
| 409 | `mirror.secret_key_required` | Keys cannot be sealed: the store has no secret key |
| 409 | `mirror.not_ai_server`, `mirror.not_storage_server` | The server lacks the role the route needs |
| 409 | `mirror.cache_list_unsupported` | The storage server's agent is not known to declare `mirror_cache_list` (older than 0.31.0): a cache listing, or an exact cache delete |
| 429 | `mirror.cache_list_limit` | Too many cache listings pending for the server, or no room among the cached listings |
| 500 | `mirror.request_failed` | Anything else |

### Authorization refusals across the portal surface

Four different things answer "not allowed" on these routes, and they are not
interchangeable — a client that cannot tell them apart retries the wrong one:

| Code | Status | Raised by |
|---|---|---|
| `auth.insufficient_scope` | 403 | the HTTP-layer scope gate (`requireWebScope`/`requireScope`/`requireAnyScope`): the session or token does not carry the `gateway:use`/`admin`/`system` scope the route demands. Checked before the handler body runs, so this is what a caller short of a scope actually meets |
| `<domain>.not_found` — `server.not_found`, `service.not_found`, `application.not_found`, `mapping.not_found`, `project.not_found`, … | **404** | object-level authorization inside `internal/portal.Service`: the caller has the scope, but the object is outside its ownership/delegation/admin-group set. Deliberately indistinguishable from "no such object" — the no-existence-leak rule stated at the top of this document |
| `<domain>.forbidden` — `server.forbidden`, `service.forbidden`, `project.forbidden`, `group.forbidden`, `resource_group.forbidden`, `vendor_account.forbidden` | 403 | the same per-domain authorization where there is nothing to hide: a **create** (`CreateServer`/`CreateService` for a principal managing no admin group, `createSystemGroup` for a non-`system` one) or a **field** the caller may not set on an object it already reaches (`UpdateServer` with `owner_ids` from a non-`admin`). `vendor_account.forbidden` is the one that is also a deliberate **by-level** refusal: a co-manager of a shared account can see it, so an operation reserved to the owner (or, at `shared`, a credential call, the delete, an assignment, a raise, a token-opening call on a subscription) is a `403` for them and the `404` of a stranger for everyone else ([External Vendor Accounts §8](../cross-cutting/external-vendor-accounts.md#8-authorization-by-share-level)) |
| `portal.principal_forbidden` | 403 | the domain-less backstop: one shared sentinel (`portal.ErrPrincipalForbidden`, message `not allowed`, mapped in `sharedErrorMap`) for the **fifteen** token-carrying mutating service methods that re-check the blanket scope themselves — `isAdmin` for `SetUserLimits`, `UserTokens`, `AddUserToAdminGroup`, `ReassignGroupsOwnedBy`; `isSystem` for `UpdateSystemSettings`, the NetBird writes (`SetServerNetbird`, `SetNetbirdNetwork`, `RotateNetbirdToken`, `CreateGatewaySetupKey`, `EnrollGatewaySidecar`, `TestNetbird`) and the certificate actions (`ReissueAllCertificates`, `ReissueEdgeCertificate`, `RenewCertificateNow`, `RotateCertificateCA`). They span unrelated domains, so none of the per-domain sentinels above fits them. It has one **second, field-level use that a client can and does meet**: `CreateToken`, `UpdateToken`, `CreateServiceToken` and `UpdateServiceToken` answer it when an inference-only bearer sets `claude_effort_compatibility` (see below and [Claude Code effort compatibility](#reasoning-levels)) |

For those fifteen methods `portal.principal_forbidden` is the one a client
should expect **never** to see. Every route that reaches one of them already enforces
the identical scope at the HTTP layer — `requireWebScope(…, "admin")` for the
four `isAdmin` methods, `requireWebScope(…, "system")` for the eleven
`isSystem` ones — so a caller without the scope is answered
`auth.insufficient_scope` and never reaches the service at all. The sentinel
exists so that a future **internal, non-HTTP** caller cannot bypass
authorization entirely; receiving it over HTTP means the route gate and the
service gate disagree, which is a gateway defect and not something a retry
fixes. (The certificate, edge-certificate and system-settings handlers emit
the same code as a literal, `portal.CodePrincipalForbidden`, because their
error paths do not run through `sharedErrorMap` — same status, same string.)

The **token routes are the deliberate exception**, and the only place the
sentinel is expected over HTTP. Their gate is the `gateway:use` baseline, which
every user bearer carries, so the HTTP layer cannot tell an inference-only
bearer from a management principal; `claude_effort_compatibility` is a
management-only setting, so `CreateToken` (only when the opt-in is `true`),
`UpdateToken` (only when the field is present), `CreateServiceToken` (only
when it is `true`) and `UpdateServiceToken` (only when the field is present) check `principalMayManageTokenSetting` themselves: a portal
session or a bearer holding `admin` passes, an inference-only bearer does not,
even on its own token. The refusal is `403 portal.principal_forbidden`, raised
before any field is applied, so a request that mixes the flag with other edits
writes none of them. A token create reaches it through its own error ladder (a
row of `handlePortalTokens`' create branch), not `sharedErrorMap`; update and
service-token create and update map it through `sharedErrorMap`. Here the route gate and
the service gate disagree **on purpose**, so receiving the code is the
documented answer and not a gateway defect.

The **storage mirror writes** are a second deliberate exception. Creating, changing and
deleting sources and profiles, a storage server's mirror settings, an AI server's assignment and
a key rotation need system scope, checked in the service (`isSystem`), while the route gate is
the `gateway:use` baseline, because the same routes also serve reads to storage managers. A
caller without system scope receives `403 portal.principal_forbidden` over HTTP, which is the
documented answer ([Storage Mirror §12](../cross-cutting/storage-mirror.md#12-rights-and-the-portal)).

## 4. System endpoints (`/api/system/*`)

Session-or-bearer, scope **`system`** (role `system_admin` + step-up elevation) for every route **except** the two public theme routes.

| Path | Methods | Auth | Purpose |
|---|---|---|---|
| `/api/system/price-list` | GET/DELETE | `system` (admin) | **GET** the active vendor price list `{source, source_ref, loaded_at, model_count, source_url}`, `source` being `builtin` (the embedded LiteLLM snapshot; `source_ref` its commit), `url` or `upload`. **DELETE** removes the stored list and returns the status of the built-in one. [External Vendor Accounts §5.6](../cross-cutting/external-vendor-accounts.md#56-cost-price-table-and-api-equivalent) |
| `/api/system/price-list/models` | GET | `system` (admin) | `{data: [{id, list?, override?}]}` sorted by id: every model of the active price list, also those priced 0/0, with `list` (`input_per_mtok`, `output_per_mtok`, `cache_read_per_mtok`, `cache_write_per_mtok` and the optional `input_above_200k_per_mtok`, `output_above_200k_per_mtok`) and the admin's `override` (the four base prices only); an override whose id is not in the list carries `override` only. All prices are USD per 1M tokens. Feeds the portal's price browser. Strict: a failed settings read or a failed read or parse of the active list is `500 price_list.failed`, and stored overrides that no longer parse are `409 price_list.overrides_unreadable`, rather than an empty override list or the built-in list. `401` without auth, `403` without the `system` scope, `405` for other methods. [ADR-130](../09-architecture-decisions.md#adr-130--price-overrides-match-along-the-lookup-chain-and-are-edited-in-the-price-browser) |
| `/api/system/price-list/load` | POST | `system` (admin) | Fetches the list from the stored `pricing_source_url` (default LiteLLM `main`), filters it and makes it active; same status DTO. `400 system.pricing_source_url_invalid`, `400 price_list.too_large` (20 MB), `400 price_list.invalid` (no usable models), `502 price_list.fetch_failed` (30 s, non-2xx, bad redirect), `503 price_list.unavailable` (a store that cannot hold it). |
| `/api/system/price-list/upload` | POST | `system` (admin) | Multipart, field `file`, a LiteLLM-format list (20 MB); same status DTO and the same `400 price_list.too_large` / `price_list.invalid` / `503 price_list.unavailable`. |
| `/api/system/theme` | GET | **Public** | Active theme descriptor for the pre-login UI |
| `/api/system/themes/{id}/favicon\|logo` | GET | **Public** | External theme asset (favicon/logo); `{id}` resolved only against the loaded theme registry, never joined onto a filesystem path — no traversal surface |
| `/api/system/settings` | GET/PUT | `system` | System-wide settings (SMTP, NetBird, certificate gates, currency, the vendor-accounts master flag `vendor_accounts_enabled`, the narrower subscription-account switch `vendor_subscriptions_enabled`, the two **sharing** switches `vendor_account_sharing_enabled` (the sharing master switch, default **off**) and `vendor_subscription_sharing_enabled` (whether subscription accounts may be shared, default **off**, subordinate to the first), the Anthropic prompt-caching flag `anthropic_prompt_caching_enabled`, precedence `vendor_account_routing_mode` and the Codex discovery `vendor_openai_codex_client_version`, the price-table settings `vendor_model_price_overrides` (a JSON object of USD-per-1M-token prices; invalid input is `400 system.price_overrides_invalid`) and `pricing_source_url` (an http(s) URL; invalid is `400 system.pricing_source_url_invalid`), etc.). `vendor_subscriptions_enabled` is a bool in both the GET response (always present, `true` when the store is absent or unreadable) and the PUT body (default **on**; an omitted/`null` PUT field keeps the stored value, and it has no validation error): while off, creating or connecting a subscription vendor account is `409 vendor_accounts.subscriptions_disabled` and existing subscription accounts stop routing and being listed ([External Vendor Accounts §7](../cross-cutting/external-vendor-accounts.md#7-feature-flag-and-routing-mode), [config](config-env.md#vendor-accounts-system-settings-no-env-var-form)). `vendor_account_sharing_enabled` and `vendor_subscription_sharing_enabled` are bools in both the GET (always present, `false` when the store is absent or unreadable) and the PUT (an omitted or `null` field keeps the stored value, and neither has a validation error), default **off** and fail-closed: while the master switch is off the share-level, management-group and resource-group endpoints answer `409 vendor_accounts.sharing_disabled` and every account behaves as personal; `vendor_subscription_sharing_enabled` only matters while the master switch is on, and refuses *raising* a subscription account with `409 vendor_accounts.subscription_sharing_disabled` ([External Vendor Accounts §7](../cross-cutting/external-vendor-accounts.md#7-feature-flag-and-routing-mode)). An unknown routing mode is `400 system.vendor_account_routing_mode_invalid`; a Codex version that is not 1–64 characters of letters, digits, `.`, `_`, `+` or `-` starting with a digit is `400 system.vendor_openai_codex_client_version_invalid` (blank resets it to the default, `26.930.61225`; raise it when OpenAI ships a newer Codex app — [config](config-env.md#vendor-accounts-system-settings-no-env-var-form)). `anthropic_prompt_caching_enabled` is a bool in both the GET response and the PUT body (default **off**, **experimental**; an omitted/`null` PUT field keeps the stored value, and it has no validation error). When on, the gateway directs the Anthropic **translate** request builder to place prompt-cache breakpoints on eligible requests (an Anthropic vendor target, a prefix at or above the model's cacheable minimum, and a conversation with assistant history or a portal-chat session); the native `/v1/messages` passthrough is unaffected. A PUT that carries the key invalidates the gateway's short-TTL cache of the flag, so a toggle applies on the next request ([External Vendor Accounts](../cross-cutting/external-vendor-accounts.md#translate-prompt-caching), [ADR-051](../09-architecture-decisions.md#adr-051--anthropic-translate-prompt-caching-is-flag-gated-decided-at-the-gateway-by-a-hybrid-auto-switch-and-placed-by-the-provider), [config](config-env.md#anthropic-prompt-caching-system-setting-no-env-var-form)). |
| `/api/system/smtp/test` | POST | `system` | Send a test email with the currently configured/pending SMTP settings |
| `/api/system/tracing` | GET/PUT | `system` | OpenTelemetry tracing status/config |
| `/api/system/logs`, `/logs/events`, `/logs/level` | GET, GET (SSE), GET/PUT | `system` | Log buffer snapshot, live tail, runtime log-level control |
| `/api/system/netbird/test`, `/network`, `/groups`, `/peers`, `/gateway-setup-key`, `/enroll-sidecar`, `/status`, `/token-status`, `/rotate-token` | GET/POST (per route) | `system` | NetBird admin API connectivity test, network/group/peer inspection, sidecar self-enrollment, connection status, admin-token rotation |
| `/api/system/servers/{id}/netbird` | PUT | `system` | Per-server NetBird management (distinct from the portal's own-server routes) |
| `/api/system/certificates` | GET | `system` | Certificate module overview |
| `/api/system/certificates/renew` | POST | `system` | Force a renewal pass |
| `/api/system/certificates/ca`, `/ca/rotate` | GET, POST | `system` | Internal CA status; rotate the internal CA |
| `/api/system/certificates/reissue-all` | POST | `system` | Reissue every managed certificate |
| `/api/system/certificates/edge`, `/edge/reissue`, `/edge/bundle`, `/edge/key`, `/edge/proxy-config`, `/edge/probe` | GET/POST (per route) | `system` | The gateway's own edge (nginx-facing) certificate: status, reissue, bundle/key download, generated nginx proxy config, synthetic TLS self-probe |
| `/api/system/certificates/public/{domain}/bundle`, `/public/{domain}/key` | GET | `system` | Export a `kind=public`-managed domain's certificate bundle/key for an upstream reverse proxy; the `{domain}` wildcard resolves only against real `public`-kind rows, so a name collision can never leak a mesh/edge certificate |

## 5. Agent endpoints (`/api/agent/v1/*`)

**Agent-token bearer** auth (`authenticateAgent`) — a per-AI-server secret, distinct from user/service API tokens, hashed and looked up against `agent_tokens`. Registered on **both** the public mux and the dedicated agent mux (see the dual-mux diagram above).

| Path | Method | Purpose |
|---|---|---|
| `/api/agent/v1/telemetry` | POST | Ingest one telemetry sample (POST transport). Among its optional blocks, `installed_packages` (agent feature `runtime_installed_binaries`) is a delta of the agent's install ledger like `binaries`: absent is unchanged, `[]` is none, each entry `{job_id, package_id, kind, category?, name, version?, digest, path, files, bytes, installed_at, target?, snapshot_digest?, verification?}`; the `install` block carries `allow_installed_binaries`, `platform`, `allow_scripts` and `targets` (agent 0.29.0: `[{target, platform, helper?, last_status?, allow_scripts?, total_bytes?, free_bytes?}]`, native first) ([Storage Servers §19](../cross-cutting/storage-servers.md#19-installed-packages-and-their-deletion), [§20](../cross-cutting/storage-servers.md#20-install-packages-descriptor-scripts-and-snapshots)) |
| `/api/agent/v1/stream` | GET (WebSocket upgrade) | Persistent telemetry stream (WebSocket transport) + server-pushed doorbells (e.g. certificate updates) |
| `/api/agent/v1/system-report` | POST | Ingest the static hardware inventory report (per GPU `vendor`, `vram_measurable`, `vulkan_ordinal`, and `vulkan_device_count` and `gpu_legacy_vendor`, from an agent with `gpu_vendor_identity`; a report that carries vendors also drives the legacy-vendor backfill (every report rewrites the empty-vendor rows present at that moment), which uses the agent's `gpu_legacy_vendor` as is and, without it, never moves the stored vendor down the NVIDIA, AMD, Apple order, [GPU vendors](#gpu-vendors-on-gpu-rows)) |
| `/api/agent/v1/certificate` | GET | Fetch the agent's current mesh leaf certificate (cert modes `files`/`proxy`) |
| `/api/agent/v1/ca` | GET | Fetch the internal CA bundle |
| `/api/agent/v1/proxy-routes` | GET | Fetch the gateway-provided TLS proxy route topology (cert mode `proxy`) |
| `/api/agent/v1/features` | GET | The **gateway's** declared feature list, ETag-conditional — the gateway→agent half of capability negotiation |
| `/api/agent/v1/runtime-config` | GET | The desired agent-managed runtime state for the caller's own server, ETag-conditional |
| `/api/agent/v1/runtime-report` | POST | Ingest a file-mode agent's *effective* runtime configuration (env values and config-file content already masked agent-side) |
| `/api/agent/v1/transfers` | GET | The transfer document (desired uploads, Hugging Face requests and imports, deletes, copy grants, and a target's copies and installed-package deletes) for the caller's own server, ETag-conditional ([§5.4](#54-the-transfer-document-and-report)) |
| `/api/agent/v1/transfer-report` | POST | Ingest the agent's upward transfer state: job progress and outcomes, Hugging Face list results ([§5.4](#54-the-transfer-document-and-report)) |
| `/api/agent/v1/download/{...}` | GET | Agent distribution: download a ServerAgent release binary/manifest/config (fetched by operators or scripts; the agent does not update itself). The config response is `Cache-Control: no-store`, since it carries the agent token and a fresh `agent_key` |
| `/api/connect/v1/download/{...}` | GET | gateway-connect distribution for scripts: an os-arch binary, `manifest` or `config` (`gateway-connect.json`). Bearer token with `gateway:use` (service tokens with only `llm:invoke` get 403); main listener only, **not** subject to the NetBird agent-download restriction. Errors: `connect.binary_not_found`, `connect.binaries_unavailable`, `connect.gateway_url_unavailable` (409) |

### 5.1 The two managed-runtime GETs

Both are `Cache-Control: no-store` (set on every path, **before** the method and
auth checks) and both accept `If-None-Match` in quoted, unquoted and weak
(`W/"…"`) forms, plus comma-separated lists and `*`, answering `304` with an
empty body on a match. A stricter reimplementation of that matching would break
agents relying on the looser forms.

**They deliberately differ in where the ETag lives**, and an agent implementer
reading only one of them guesses wrong:

| Endpoint | ETag carried in |
|---|---|
| `/features` | the `ETag` **header only** (a sha256 hex digest of the marshalled body) — no in-body field |
| `/runtime-config` | **both** the `ETag` header (quoted) and an in-body `etag` field |

The in-body copy is not redundant: the same runtime-config document also reaches
the agent as a WebSocket frame payload, which has no HTTP headers at all, so a
header-only representation would silently disagree across the two transports.
A pushed frame must therefore carry the full document **including** its `etag`.

`/features` returns the gateway's declared names —
`{"features":["runtime_manager","runtime_logs","runtime_config_ack","capability_source_sdcpp","capability_source_audiocpp","runtime_instances","rpc_cluster","runtime_log_files"]}`. Gating is
name-based string equality: a flag both sides declare is active only when the
gateway and the agent both declare it. A flag that states a fact about one side
alone need only be on that side's list, and `capability_source_sdcpp` (the ingest accepts
the `sdcpp_capabilities` source, for the `image` row) and `capability_source_audiocpp` (the
ingest accepts the `audiocpp_models` source, for the `speech`, `transcription`,
`transcription_streaming` and `speech_clone` rows) are
on the gateway's alone: the agent reads them here and does not declare them back
([Agent-Managed Model Runtime
§7](../cross-cutting/agent-runtime-manager.md#7-feature-negotiation)). The names that
state a fact about the **agent** alone travel the other way, in the telemetry
sample's `capabilities.features` and not in this document; the newest are
`runtime_ram_measurement` (the agent reports each spec's `ram_measured_mb`) and
`runtime_ram_accounting` (it honours the pushed `ram_mb`), both agent 0.14.0, and
`runtime_role_eviction` (it captures each spec's pushed `role` and protects a
recently used model from eviction, agent 0.15.0, [ADR-089](../09-architecture-decisions.md#adr-089--eviction-is-role-aware-and-grace-protected-and-co-residency-rides-the-unchanged-wire-list-so-an-older-agent-stays-correct)), which is
declared for **visibility only** and gates nothing: the document below is one
shared shape for every agent whether or not it declares it. `runtime_stop`
(agent 0.17.0, [ADR-095](../09-architecture-decisions.md#adr-095--manual-start-and-stop-are-transient-pin-is-the-persistent-override-and-a-stop-goes-highest-index-first-never-below-the-protected-floor))
says the router serves `POST /stop/{model}`; unlike `runtime_role_eviction` it
gates real behaviour, fail-closed: the gateway forwards the portal's manual stop
of an instance only to an agent that declares it, and the portal shows Stop
disabled on a server whose runtime report lacks it. `runtime_instances`
(agent 0.16.0, [ADR-090](../09-architecture-decisions.md#adr-090--model-instances-are-gateway-named-addresses-m-for-instance-0-mk-for-instance-k-and-the-agent-rewrites-the-child-model-in-place))
is on **both** lists with a different fact behind each: the gateway's says it
understands one status row per instance, and the agent honours a spec's
`replicable` only while it is declared here; the agent's (in its sample) says it
runs instances, and the gateway pushes instance settings only to an agent that
declares it. `runtime_exec_wsl` (agent 0.19.0, [ADR-101](../09-architecture-decisions.md#adr-101--wsl2-execution-mode-a-rootless-systemd-user-scope-cgroup-ram-and-vram-attributed-from-the-vm-worker-by-start-delta-with-the-remainder-charged))
is on the agent's list only and gates real behaviour, fail-closed: the gateway puts
a `wsl` spec into an agent's document only while that agent declares it. A **404 is
not an error** for an agent — it means an older gateway, and reads as the empty
feature set.

`/runtime-config` returns the desired state **for the server that owns the agent
token**; the server id is never taken from a parameter. Shape rules that two
independent implementations must agree on:

- top-level `router_listen`, `max_processes`, `gpu_budgets[{vendor, index, budget_mb}]`,
  `specs[]`, `coresident[[specIdA, specIdB]]`, `etag`;
- each spec carries `id`, `model`, `upstream_model`, `binary`, `args[]`, `env{}`,
  `config_files[{name, content}]` (always an array, `[]` for none, never `null`;
  `content` still carries any `${PORT}`/`${MODEL}`/`${CONFIG_DIR}`-style
  placeholder, which the agent resolves locally — [§3.5](../cross-cutting/agent-runtime-manager.md#35-config-files-the-agent-writes-before-it-launches-the-child)),
  `work_dir`, `gpus[{vendor, index, vram_mb}]`, `ram_mb`, `listen_port`, `health_path`,
  `health_timeout_seconds`, `startup_timeout_seconds`, `idle_timeout_seconds`,
  `admission_wait_timeout_seconds`, `pinned`, `set_visible_devices`,
  `visible_devices_mode`, `admin_state`, `type`, `role`, `metrics_path`,
  `context_probe_path`, `log_files[{name, path}]` (#430; omitted when the spec
  declares none, so such a spec's entry and the ETag are byte-for-byte what they
  were before the field; the path still carries its placeholders, which the agent
  resolves and checks against its own policy — [§14.9](../cross-cutting/agent-runtime-manager.md#149-log-files)),
  and — only for a replicable spec on an agent that declares
  `runtime_instances` — `replicable: true`, `min_instances` and `max_instances`
  (each omitted otherwise, so every other document is byte-for-byte the
  pre-instances one, ETag included; `idle_timeout_seconds` is then the effective
  value derived from the measured startup), and — only for a spec whose execution
  mode is `wsl` — `execution: {"mode": "wsl", "wsl": {"distro": "<name>"}}`, where
  `binary` and `work_dir` are then Linux paths inside that distro (#381,
  [Agent-Managed Model Runtime §3.8](../cross-cutting/agent-runtime-manager.md#38-execution-modes-wsl2);
  omitted for a native spec, so a native spec's entry is byte-for-byte the one it
  was before the mode existed) — `type` and the two paths always **resolved, concrete**
  values (`routing.EffectiveRuntimeSpecType` + `routing.DeriveProbePaths`
  already applied gateway-side), never the raw stored `""` an
  auto-detecting/default-using spec has on file, so the agent never
  re-implements the per-type table itself ([Agent-Managed Model Runtime
  §3.4](../cross-cutting/agent-runtime-manager.md#34-runtime-server-kind-and-per-kind-probe-path-derivation));
- **`coresident` entries are SPEC ids, never mapping ids** — the mistake that
  would type-check and silently break admission. The list is the **effective**
  allowed-pair list ([ADR-089](../09-architecture-decisions.md#adr-089--eviction-is-role-aware-and-grace-protected-and-co-residency-rides-the-unchanged-wire-list-so-an-older-agent-stays-correct)): the gateway resolves each pair of enabled
  specs from the server's co-residency mode and the explicit verdicts (an explicit
  row decides, a pair with none follows the mode) and **enumerates every pair that
  comes out allowed**, the `opt_out` defaults included, so the field keeps its
  original shape and meaning ("these two may be resident together") and an agent
  that predates modes stays correct. The mode and the verdicts are never on the
  wire, and the list is quadratic in the enabled specs under `opt_out`;
- **`role` is the one additive datum** of the co-residency rework: the spec's derived
  model role (`asr`, `tts`, `image`, `embedding`, `reranker`, `chat`, `other`, never
  empty), the value the agent orders eviction by. An agent that does not read it
  ignores it and keeps least-recently-used eviction; one that reads it normalises it
  (trimmed, lower-cased, an absent or empty one is `other`) and treats an unknown
  string as a group of its own. It is an admission input, not a launch input, so a
  change in it relaunches nothing;
- **`etag` is a deterministic digest over the document's own content** —
  `sha256` of the marshalled document with the `etag` field blanked — so equal
  content always yields an equal value, and *both* sides can compute it. That is
  not an implementation note: it is what lets the gateway derive the exact value
  an agent holding a given document must report back as
  `runtime_config_applied_etag`, and therefore what makes that acknowledgement a
  proof rather than a shared counter
  ([agent-runtime-manager §7.2](../cross-cutting/agent-runtime-manager.md#72-the-applied-document-acknowledgement));
- `gpus[].vram_mb` is `max(measured, estimate)` of that GPU row's two stored
  figures, and the spec-level `ram_mb` (beside `gpus`, **never inside it**: RAM is
  host-scoped, one number per spec) is `max(ram_measured_mb, ram_estimate_mb)`.
  The operator's figure is a floor and a measurement only raises it; `0` means
  **unknown** (both sides `0`), never "needs none" — never omitted, never null. An
  agent older than 0.14.0 decodes the document without error and ignores `ram_mb`
  (the agent feature `runtime_ram_accounting` says whether it is honoured, [Agent-Managed Model Runtime
  §7](../cross-cutting/agent-runtime-manager.md#7-feature-negotiation));
  `ram_mb` is an admission demand, not a launch input, so a change in it relaunches
  nothing;
- only **enabled** specs appear, and a spec whose `mapping_id` no longer resolves
  is silently skipped; a `wsl` spec appears only for an agent that declares
  `runtime_exec_wsl` (an older agent would ignore the `execution` block and run the
  Linux path as a native binary), and a spec withheld for that reason is also left
  out of every `coresident` pair;
- `specs`, `gpu_budgets` and `coresident` are always present arrays;
- **`vendor` on `gpus[]` and `gpu_budgets[]` goes only to an agent that declares
  `gpu_vendor_identity`** (#434; an agent-only name, sent in its sample, never on
  the gateway's `/features` list). An agent without it gets the document it got
  before vendors existed: each row without `vendor`, and only the rows it reads
  correctly, those with an empty vendor or the server's stored legacy vendor
  (only empty-vendor rows when none is stored), each index once. A spec (model
  or `rpc_server` member) whose GPU rows are **all** dropped that way is
  withheld (an empty list would run it with no VRAM reservation, invisible to
  admission), and a withheld model spec leaves every `coresident` pair. While
  that agent's declaration is not yet known, a document that would lose a row
  this way is held like the replicable case below, since served to a flagged
  agent it would take a GPU away from a running model. A same-host cluster
  ([RPC clusters](#rpc-clusters)) whose member server's agent is known to lack
  `rpc_cluster_same_host` (downgraded since the save) is withheld
  (`runtime.cluster_agent_too_old`).

**A document the gateway cannot yet build for this agent is held, not served.**
While the gateway has not heard the agent's features since it started (until its
first telemetry sample) and the server has an enabled **replicable** spec, the
document depends on a declaration the gateway does not know, so the fetch answers
`503 runtime_config.agent_features_pending` with `Retry-After: 1`, no document and
no ETag; the agent keeps the document it applied, as on any non-200, and the
ingest pushes the document as soon as the declaration arrives. Serving the
instance-less document instead would drain the protected instances of an agent
that does run them. An enabled `wsl` spec holds the document the same way, since
whether it may be sent depends on the agent's `runtime_exec_wsl`, and a sample that
changes that declaration pushes the document again; so does a sample that changes
its `gpu_vendor_identity`. A deployment that splits one store across several gateway
processes, one of which never ingests that agent's telemetry, answers it this 503
for as long as the spec is replicable.

**A server with no `server_agent` application returns a fully zeroed document**
(`router_listen` 0, `max_processes` 0, all arrays empty) as a normal 200 with a
stable, reproducible ETag — not a partially populated one carrying the server's
real GPU budgets or process limit, and never an error: without a router port
there is nothing to apply budgets against, and it keeps the empty-document ETag
trivially reproducible. `/proxy-routes` answers its own genuinely-empty cases
the same way (unknown server, or a server out of https-auto-switch scope).

**Neither endpoint degrades a store failure into that empty answer.** Both used
to — "reads never fail" — and both now propagate it as a 500 instead, because
on both endpoints a well-formed empty body is not an absence of instruction but
a **teardown**: the runtime agent drops its router listener and drains every
spec, and the proxy agent closes every TLS listener it is running. A 500 is the
safe answer on both, since each client keeps its last known-good state on a
non-200. The empty document is reserved for the cases that genuinely mean
"nothing here".

### 5.2 WebSocket frames and the runtime report

Four frame types join the existing doorbells on `/api/agent/v1/stream` (the storage-server pair `transfer_config` and `transfer_report` is described in [§5.4](#54-the-transfer-document-and-report)):

| Frame | Direction | Payload |
|---|---|---|
| `runtime_config` | gateway → agent | The **complete** runtime-config document plus its `etag` — the first gateway→agent frame that carries a payload rather than being a content-free doorbell. Never a delta, never a command. Best-effort: a full per-connection queue drops it (logged at Debug) with no error, because the agent's own conditional GET is the authoritative path. |
| `runtime_report` | agent → gateway | The same payload as the POST below. |
| `runtime_log_config` | gateway → agent | `{"spec_ids":[…],"epochs":{…}}` — the **full** set of specs whose managed-process output the gateway currently wants streamed, never a delta. `epochs` is one counter per spec id, bumped whenever a **viewer arrives**; the agent re-snapshots a spec whose epoch differs from the one its last snapshot was taken for, which is how the second viewer of an already-watched spec gets a history at all (the set alone is byte-identical for it). Sent on every subscribe/unsubscribe transition and restated — including as the empty set, and with every epoch bumped — on **every** new agent connection, so neither a watch set nor a history the gateway owes can outlive the connection it was issued on. A list of ids the gateway itself supplied, each with a counter, is the entire expressive power of the frame: it can never carry an instruction. Not feature-gated — an agent that does not understand it discards it, whereas gating the send would skip a freshly started agent whose features are not yet known. |
| `runtime_log` | agent → gateway | `{"spec_id","scrollback","scrollback_more","entries":[{"pid","at","text","dropped_bytes","event","exit_code","command":{"binary","args","work_dir","env","masked","env_redacted","truncated"},"instance","stream"}]}` — one spec's output since the previous flush, **or one chunk of a history replay**. A retained history need not fit one frame, so a replay is a sequence of batches, every one flagged `scrollback` and every one but the last also flagged `scrollback_more`; the gateway collapses that sequence back to the portal's one-reset-then-appends contract and never forwards `scrollback_more`. `event` is a closed, allow-listed set (`started`/`exited`/`start_failed`); anything else is stripped on ingest. `stream` (#430, agent 0.26.0) names the declared log file an entry belongs to and is omitted for process output, which is all an older agent sends; an entry whose `stream` does not match `^[A-Za-z0-9._-]{1,32}$` or is `process` (any case) is dropped whole. A file stream has its own closed event set — `file_opened`, `file_rotated`, `file_truncated`, `file_line_cut`, `file_stale` (markers) and `file_waiting`, `file_not_permitted`, `file_binary`, `file_missing` (statuses) — valid only on an entry with a `stream` and disjoint from the process set: an event outside the entry's set degrades to a plain entry, and a file event's `text`, `exit_code` and `pid` are cleared. The gateway does not check a stream name against the spec's declaration; the portal renders declared names only. A batch may mix streams of its spec, and a replay delivers the process stream first, then the files by name. `command` is the **resolved** launch command of the generation an OPENING marker (`started`/`start_failed`) opens, and is stripped from any other entry by the same allow-list. `start_failed` has no pid and no output: the exec itself failed. `instance` names the spec instance whose generation produced a text entry or marker — omitted for instance 0, and absent from an agent that predates instances; instance k's text keeps its `[#k] ` line prefix, and a gap belongs to no instance: an entry carrying only `dropped_bytes` names none, and one that also carries text names the instance of its text. It is relayed unchanged (a negative value is read as 0). `masked` and `env_redacted` are the agent's two withholding reasons — a `${AGENT_ENV:NAME}` span replaced by its own placeholder, and a file-mode agent withholding the values its local document sets — independent, both settable at once, and relayed as they arrive. The gateway clamps `command` lengths and counts, dropping over-long entries whole and setting `truncated`, but never re-masks — only the agent knows which bytes came from which placeholder. Relayed to open portal log views in memory and forgotten: **never stored, never logged**. |

`dropped_bytes` means the same thing wherever it appears: *N bytes the process
printed are missing immediately before this entry's text*, counted **per stream**:
a gap entry names the stream whose bytes are missing (`stream`, omitted for process
output), on the agent and in the gateway's per-subscriber accounting alike. See
[Agent-Managed Model Runtime §14](../cross-cutting/agent-runtime-manager.md#14-managed-process-logs-t3).

The runtime report has different transport semantics on each path, and the WS
mapping is a house convention that is easy to get wrong:

| Path | Outcome |
|---|---|
| POST, success | `200 {"accepted":true,"server_id":"<id>"}` |
| POST, invalid payload | `400 agent.runtime_report_invalid` |
| POST, unknown server | `404 agent.unknown_server` |
| POST, store failure | `500 agent.runtime_report_failed` |
| WS, malformed frame | **silently skipped, connection kept open** — no per-frame ack exists |
| WS, unknown server | connection closed with `1008` PolicyViolation |
| WS, store error | connection closed with `1011` InternalError |

Both paths run through one ingest whose sanitisation is **structural, not a
string scan**: the `config` blob is re-parsed into a fully typed gateway-side
mirror of the runtime-config schema and re-marshalled, so any field the agent
sent that the struct does not model is silently dropped — a spec's `config_files`
and `api_token` among them: the mirror models neither, so the files'
names and content never reach storage — and every `env` value across every spec
is overwritten with a fixed mask before anything is stored. A spec's `log_files`
(names and paths, never a secret) is modelled and kept, so the portal can name the
log-file tabs of a file-mode spec.
`source` and `parse_error` are clamped, and an empty or unparseable `config`
degrades to `"{}"` rather than rejecting the report — which is what makes a
broken local file diagnosable. Adding a `json.RawMessage` field here for
convenience reopens the leak.

The exact string `"file"` in `source` is what flips the server into file mode —
suppressing further `runtime_config` pushes to that agent — and it is set only
**after** the store write succeeds. Any other value, `"gateway"` included, clears
file mode. A cosmetic change to that literal, or setting the flag before the
write, either keeps pushing configuration at a file-managed agent or marks a
server file-mode on a failed ingest.

### 5.3 The agent's own router port (not a gateway endpoint)

For completeness, since the gateway's `server_agent` provider talks to it: the
agent's managed-runtime router serves **eight fixed GET-only routes** —
`/health`, `/v1/health`, `/running`, `/v1/models`, `/upstream/{model}/props`,
`/upstream/{model}/v1/audio/voices`, `/upstream/{model}/v1/models` (agent 0.13.0) and the WebSocket relay `/realtime/{model}` (agent 0.20.0) — **three POST control routes**, `/ensure/{model}`, `/stop/{model}` (agent 0.17.0) and `/rpc/{action}/{specID}` (agent 0.18.0), **one POST streaming
route**, `/live/{model}` (agent 0.12.0), and routes everything else on a `model` field in a JSON request body.

| Path | Answers |
|---|---|
| `GET /health`, `GET /v1/health` | `200 {"status":"ok"}` unconditionally, without touching the process manager |
| `GET /running` | llama-swap's shape, `{"running":[{"model":"<upstream>","state":"ready"}]}` — **only running** instances, each by its instance address (`m` for instance 0, `m#k` for instance k ≥ 1, agent 0.16.0) |
| `GET /v1/models` | OpenAI's shape, `{"object":"list","data":[{"id":"<upstream>","object":"model"}]}` — **every managed** spec, cold ones included, once by its base name however many instances it runs |
| `GET /upstream/{model}/props` | The allowlisted upstream passthrough (issue #58): `model` decomposed from the path by prefix/suffix (an upstream id may itself contain `/`), resolved by the manager's address rule (an exact upstream match first, then `m#k`) and then to that instance's running row in `Status()` — a read-only lookup that never starts or keeps alive a child; for an instance address a forwarded `model=` carries the base name, and an address whose reading moved meanwhile answers `409 runtime.instance_no_capacity`. Only `/props`, `/v1/audio/voices` and `/v1/models` may follow `{model}`; headers minus the hop-by-hop set forward verbatim, and the response is relayed unmodified. |
| `GET /upstream/{model}/v1/audio/voices` | The allowlist's second endpoint (issue #251, the `runtime_voices` feature, agent 0.11.0): an audio.cpp child's voice listing, `{"voices": [...]}`, relayed unmodified. The same read-only, never-start shape as `/props` — a managed-but-cold match answers `404 runtime.model_not_running`, which the gateway reads as "no voices this tick" — with the outbound path exactly `/v1/audio/voices` and the **inbound query string dropped** (audio.cpp ignores `?model=`; `/props` keeps its query). The gateway asks only an agent whose reported features name `runtime_voices` (fail-closed: an older router never serves the route and answers a 404, `runtime.upstream_endpoint_not_allowed` from 0.7.0 on and `runtime.model_not_managed` before 0.7.0, so the read cannot succeed there). |
| `GET /upstream/{model}/v1/models` | The allowlist's third endpoint (issue #282, the `runtime_model_params` feature, agent 0.13.0, [ADR-074](../09-architecture-decisions.md#adr-074--portal-speech-language-a-per-thread-composer-control-injected-as-a-top-level-language-gated-by-a-cached-include_params-fact-with-a-fail-closed-agent-v1models-passthrough)): an audio.cpp child's model listing, relayed unmodified, which the gateway reads with `?include_params=true` to learn each model's declared request params (the `language` param among them: whether a model takes one and its default). The same read-only, never-start shape as `/props` — a managed-but-cold match answers `404 runtime.model_not_running`, which the gateway reads as "no language fact this tick" — with the outbound path exactly `/v1/models` and the **inbound query string forwarded** (audio.cpp adds the `params` array only when asked; the voices read drops its query). Not the router's own `GET /v1/models` control route above, which lists the managed specs. The gateway asks only an agent whose reported features name `runtime_model_params`, **checked on its own, not under `runtime_voices`** (fail-closed: an older router never serves the route and answers a 404, `runtime.upstream_endpoint_not_allowed` from 0.7.0 on and `runtime.model_not_managed` before 0.7.0, so the read cannot succeed there). |
| `POST /ensure/{model}` | Starts the managed child for `model` and forwards nothing; bodiless (any body a caller sends is read and discarded, never forwarded, and one over 32 MiB gets `413 runtime.request_too_large`), and answered once the outcome is known: `200 {"status":"running"}`, or `404 runtime.model_not_managed` (also for an empty model), `503 runtime.admission_blocked`, `504 runtime.start_timeout`, `502 runtime.start_failed` or `502 runtime.not_permitted`, `409 runtime.instance_no_capacity` or `409 runtime.instance_demand_unknown` for a burst instance `m#k` that does not fit into free room or whose demand is not measured yet (agent 0.16.0), or `502 runtime.upstream_gone` for any other failure, such as the manager shutting down. It is the only route that starts a burst instance (a plain request naming one that is not up answers `409 runtime.instance_no_capacity`). No heartbeat. The agent declares it as the feature `runtime_ensure`; an older router answers `404 runtime.model_not_managed` without starting anything |
| `POST /stop/{model}` | Begins a graceful drain of **one** instance (`m` or `m#k`, the `#` percent-encoded) and persists nothing (agent 0.17.0, the feature `runtime_stop`): `200 {"state":"stopping"}` when a drain began or was already running, `200 {"state":"stopped"}` when the instance has no process, `404 runtime.model_not_managed` for an address that is not managed, `409 runtime.instance_protected` for an instance inside the spec's protected floor, `409 runtime.instance_not_highest` while a higher instance of the spec has a process, or `502 runtime.upstream_gone` for any other failure. Bodiless like `/ensure`. The gateway calls it only for the portal's manual stop (`POST /api/portal/mappings/{id}/runtime/stop`) and only on an agent that declared `runtime_stop`: an older router hands the POST to its proxy, which answers `404 runtime.model_not_managed` and stops nothing |
| `POST /live/{model}` | The **full-duplex** relay for live transcription ([ADR-072](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input), issue #266): routed on the **decoded path** (an id containing `/` works), so the router never buffers the body, it starts the child like an inference request (`EnsureRunning`, held for the whole relay) and streams the inbound chunked PCM body to `{child}/v1/audio/transcriptions/live?<inbound query>&model=<path model>` (the path model is authoritative), relaying the child's SSE back flushed per write. Errors are the proxy paths' (`404 runtime.model_not_managed` for an unmanaged or empty model, `503`/`504`/`502` for admission and start, `502 runtime.upstream_gone` for an unreachable child); no heartbeat. The agent declares it as the feature `fullduplex_proxy` (0.12.0); an older router answers `404 runtime.model_not_managed`, so the gateway sends a live session only to an agent that declared it. Full duplex is enabled before any response on **both** ways in (the in-process path, where the agent's TLS proxy hands the router the same `(w, r)`, and the dialed fallback, which enables it per request), so a refusal is answered promptly and no PCM is drained |
| `GET /realtime/{model}` | The **WebSocket relay** (agent 0.20.0, the feature `realtime_proxy`, [ADR-104](../09-architecture-decisions.md#adr-104--v1realtime-a-websocket-relayed-through-a-new-agent-realtimemodel-route-that-holds-the-spec-admitted-for-the-session-meters-one-usage-row-and-is-served-only-by-an-agent-that-declared-realtime_proxy), [Agent-Managed Model Runtime §4.5](../cross-cutting/agent-runtime-manager.md#45-one-protocol-upgrade-the-realtime-websocket--and-what-the-rest-costs)): the one route that upgrades. The handshake is validated first (version 13, one 16-byte key, `Origin` absent or equal to `Host`): `400 runtime.realtime_upgrade_required`, `403 runtime.realtime_origin_forbidden`. The route then ensures the spec (the `/ensure` codes apply), **holds it admitted for the whole session**, dials the child's `/v1/realtime` with `model` rewritten (`502 runtime.upstream_gone` for a failed dial, before the upgrade) and relays frames both ways with their message type: 4 MiB per message (close code 1009), a 15-minute idle limit (1008 `idle_timeout`), close codes mirrored, 1001 when the router closes. |
| `POST /rpc/{action}/{specID}` | The RPC cluster member routes (agent 0.18.0, the feature `rpc_cluster`); `action` is `ensure`, `release`, `stop` or `purge-cache`, addressed by **spec id** and never by model; `404 runtime.model_not_managed` for anything but an `rpc_server` spec ([Agent-Managed Model Runtime §3.6](../cross-cutting/agent-runtime-manager.md#holds-reservations-and-the-member-routes)). |

Any other method on those paths falls through to model routing. A request
with no body, a non-JSON body, or a body naming no managed model gets
`404 runtime.model_not_managed` — **including a WebSocket handshake, which is a
bodiless GET**; there is no `/ws`, and `/realtime/{model}` is the only upgrade path, and a child that answers
`101` anyway has its response refused. A body over 32 MiB gets
`413 runtime.request_too_large`. `/upstream/{model}/…` adds two more stable
codes of its own: `404 runtime.model_not_running` for a managed-but-cold match
(these routes never boot one), and `404 runtime.upstream_endpoint_not_allowed`
for any suffix other than `/props`, `/v1/audio/voices` or `/v1/models`. An instance address `m#k` its spec does not allow is `404 runtime.model_not_managed`, like an unknown model; for an allowed one the router hands the child the base name `m` (spliced into the JSON body, the multipart `model` part, the live `model=`, an `/upstream` query's `model` value), and a request whose address a config push moved while it was admitted answers `409 runtime.instance_no_capacity`. Responses are never buffered. Full
error-code table and the reasoning: [Agent-Managed Model
Runtime](../cross-cutting/agent-runtime-manager.md).

### 5.4 The transfer document and report

Both routes are agent-token routes on both muxes and, like the other agent routes, refused
on the main listener when the gateway is NetBird-only. They belong to the storage-server
feature ([Storage Servers §8](../cross-cutting/storage-servers.md#8-the-transfer-document-and-reports),
[ADR-133](../09-architecture-decisions.md#adr-133--storage-jobs-are-desired-state-entries-of-a-per-agent-transfer-document-results-are-reported-upward-never-commands)).

**`GET /api/agent/v1/transfers`** is `Cache-Control: no-store` (set before the method and
auth checks) and ETag-conditional like `/runtime-config`: the validator is in the `ETag`
header (quoted) **and** in the body's `etag`, because the same document is pushed as a
`transfer_config` frame; `If-None-Match` matches in the loose forms, `304` has an empty
body. The server comes only from the agent token. The body is `{"etag":"…","storage":{…}}`;
`storage` is absent for a server without the `storage` role and otherwise holds the arrays
`uploads` (`{job_id, secret_sha256, package, expected_sha256?}`), `hf_lists` (`{request_id,
repo, revision}`), `hf_imports` (`{job_id, package, repo, commit, files}`), `deletes`
(`{job_id, package_id}`) and `grants` (`{job_id, package_id, files, requester_addrs,
secret_sha256, expires_at}`). A server that declared `storage_target` also gets
`"target":{"copies":[{job_id, package, entries?, unpacked_bytes?, target?, source:{host, port, tls,
server_name?}, secret, expires_at}], "deletes":[{job_id, install_job_id}]}` (the running
`delete_installed` jobs of the server; both arrays always present); a `package` is `{id, kind, category, name, version,
archive_format, files:[{rel_path, size, sha256?}]}` and a copy's `target` is
`wsl:<distro>` for a WSL copy (absent natively; sent only to an agent declaring
`install_wsl_targets`). A copy past its pull is delivered from its last good derivation, or
without a source, so it no longer needs one. A failed derivation is a static
`500 transfers.read_failed` and never an empty document, because the agent treats the first
document it applies as authoritative for its staging. For the same reason the route answers
`503` with `Retry-After: 1` and no document or ETag while the agent's feature declaration is
unknown (`transfers.agent_features_pending`, after a gateway start until its first telemetry
sample) and while a running copy of the agent cannot be derived and has no earlier derivation
(`transfers.copy_derivation_pending`, held for at most the 5-minute grace); the agent keeps the
document it applied on every status but `200`, and a held document is never pushed.

**The storage mirror's sections** ([Storage Mirror §11](../cross-cutting/storage-mirror.md#11-documents-reports-and-budgets)),
delivered only while the gateway lists `storage_mirror`: a server with the storage role that
declared `mirror_serve` gets `storage.mirror` = `{internet, retention:{mode, max_bytes},
sources:[{name, type, config, redirect_hosts, credential_env?}], keys:[{key_sha256, kind,
server_id, sources}], peer_key, prefill:[{run_id, target, sources, entries:[{index, type,
spec}]}], fills:[{run_id, source, paths, holder}], cache_deletes:[{id, source, prefix}],
cache_entry_deletes:[{id, source, key}], cache_lists:[{id, source, prefix, after, limit}]}`
(absent while it serves no source and has no work; `cache_entry_deletes` are exact one-entry
deletes, sent only to a server that declared `mirror_cache_list` and kept out of `cache_deletes`
so an agent before 0.31.0 ignores them instead of running a prefix delete); a prefill run's `sources` also carry each source's decoded `config`, which a client
section never does, and a fill path may carry a `?query` (a Hugging Face tree page key); a server that declared `mirror_client` gets
the top-level `mirror` = `{read_key, container_access, sources:[{name, type, primary,
endpoints:[{server_id, host, port, tls, server_name?}], port_offset?, config?}]}` (absent without a profile; an empty
`endpoints` list means the source has no network path; `port_offset`, on an `oci` source, and
the client config subset, `base_url` of an `apt` source and `library_prefix` only as `"true"` of an
`oci` source, go only to a server that declared `mirror_oci_ports`). A `holder` and a prefill source's
endpoints have the endpoint shape. The keys travel in plaintext inside TLS; the agent seals them
in its document cache. A document carries at most 64 prefill runs, 256 fills and 64 cache deletes
(both delete arrays together) and about 640 KiB of mirror work, delivered work first, then oldest first; the cache list requests
(at most two pending per storage server) are outside that budget.

**`POST /api/agent/v1/transfer-report`** takes `{"jobs":[{job_id, phase, bytes_done,
bytes_total, rate_bps, current_file?, error_code?, error_message?, result?}],
"hf_lists":[{request_id, commit?, files?, truncated?, error_code?, error_message?}]}` (`phase`
is `queued`, `transferring`, `verifying`, `extracting`, `installing`, `scripting` or the terminal
`done`, `failed`, `cancelled`; a `result` is `{files, entries?, unpacked_bytes?, descriptor?,
path?, snapshot_digest?}`; a job may carry `script_log`, the scripted copy's output tail, stored
with the terminal outcome only and bounded on the gateway). It answers
`200 {"accepted":true,"server_id":"<id>"}`, `400 agent.transfer_report_invalid` (undecodable,
or more than 1024 jobs or 64 list results) and `500 agent.transfer_report_failed` (a store
error; the agent repeats a terminal outcome until the job leaves its document). On the
WebSocket the same payload is the `transfer_report` frame: a malformed frame is skipped and
a store error is logged, neither closes the connection.

A report may carry the storage mirror's part `mirror` = `{prefill:[{run_id, state, code?,
entries:[{index, state, code?, message?}], artifacts:[{source, holder_server_id, paths}]}],
fills:[{run_id, source, state, done, failed, code?}], cache_deletes:[{id, state, entries,
bytes}] (the results of both delete arrays, by id), cache_lists:[{id, state, code?, entries:[{key, size, kind, origin, fetched_at,
last_access, unverified}], next, matched}]}` (run states `running`, `done`, `failed`; entry
states `ok`, `failed`; list states `done`, `failed`). A part beyond its bounds (64 runs, 256
fills, 64 deletes, 500 entries or 256 artifact groups per run) is dropped on its own and the jobs
are still ingested; a cache list result beyond its bounds (200 entries, a key or `next` over 1024
bytes) fails its listing with `mirror.bad_response` alone, and more than 2 list results drop the
list results only.

| Frame | Direction | Payload |
|---|---|---|
| `transfer_config` | gateway → agent | The **complete** transfer document plus its `etag`; never a delta, never a command. Sent only to an agent that declared `storage_role`, `storage_target` or `mirror_client`; a full per-connection queue drops it (the 60 s poll is the backstop). |
| `transfer_report` | agent → gateway | The same payload as the POST. |

## 6. Health & SPA

| Path | Auth | Purpose |
|---|---|---|
| `/healthz` | Public | Liveness probe (registered on both `s.mux` and `s.agentMux`); also used by the container's own Docker healthcheck |
| `/.well-known/acme-challenge/{token}` | Public | ACME HTTP-01 challenge response (public mux only — deliberately reachable over plaintext regardless of any HTTPS-require gate, since an ACME order cannot use TLS to prove domain control) |
| `/` and everything unmatched on the backend | Public | The Go backend itself has no SPA/static-file serving; it answers any unmatched path with a JSON 404 (`request.not_found`). In the bundled deployment, the React SPA is served by nginx at `/portal/` (see `gateway/deploy/nginx/locations.conf`), which also proxies `/api/`, `/v1/`, `/openai/`, `/anthropic/`, `/healthz`, and the ACME challenge path to the backend |

## See also

- [Configuration](../cross-cutting/configuration.md) — session cookie, CSRF, and driver/env wiring behind this surface.
- [Configuration & Environment Variables (Reference)](./config-env.md) — every variable referenced above.
- [OpenAPI spec](./openapi.yaml) — machine-readable, path-level index of this surface (routes, methods, auth); this document stays the canonical prose reference.
- [Agent-Managed Model Runtime](../cross-cutting/agent-runtime-manager.md) — the semantics behind the runtime endpoints, the WebSocket frames, and the agent's router port.
