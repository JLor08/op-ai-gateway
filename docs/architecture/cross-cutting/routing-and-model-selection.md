# Routing & Model Selection

How a client's `(model, api_flavor)` request turns into a concrete
`scheme://domain:port` call to an Ollama, llama.cpp, or vLLM application, how
candidates are scored, and how the system learns each mapping's speed and safe
concurrency over time.

## 1. Data model

Routing is entirely data-driven: three store-backed types compose into the
candidate a request can be served from, and a mapping's per-capability
verdicts hang off it as child rows rather than as columns.

```mermaid
erDiagram
    AI_SERVER ||--o{ APPLICATION : hosts
    APPLICATION ||--o{ MODEL_MAPPING : serves
    MODEL_MAPPING ||--o{ MODEL_MAPPING_CAPABILITY : "has verdicts for"
    MODEL_GROUP ||--o{ GROUP_MEMBER : orders

    AI_SERVER {
        string domain
        string status "active/disabled/maintenance"
        string health_status "unknown/healthy/degraded/unhealthy"
    }
    APPLICATION {
        string type "ollama/vllm/llama_cpp/llama_swap/litellm/server_agent/stable_diffusion_cpp/audio_cpp/vllm_sr/strata/mock"
        string api_flavors "openai | anthropic | openai_images | openai_audio | decisions -- saved empty = openai + anthropic, stored empty = none"
        int port
        string scheme "http/https"
        int priority
        int weight
        int timeout_ms
        int affinity_ttl_seconds
        int admission_queue_timeout_seconds
        bool benchmark_schedule_enabled
        bool opportunistic_metrics_enabled
    }
    MODEL_MAPPING {
        string gateway_model_name
        string app_model_name
        float gen_tokens_per_second
        float prompt_tokens_per_second
        int context_size
        int max_concurrency
        int recommended_concurrency
        float gen_tokens_per_second_at_capacity
        bool metrics_locked
    }
    MODEL_MAPPING_CAPABILITY {
        string capability "mtp | live_progress | vision | speculation_observed | ..."
        string verdict "yes | no -- absent row = unknown"
        string source "manual | vision_benchmark | llama_cpp_props | ollama_api_show | llama_cpp_timings | sdcpp_capabilities | audiocpp_models | systemone_probe | strata_models | legacy"
    }
    MODEL_GROUP {
        bool loaded_only
        string member_order "priority/speed"
        int climb_speed_margin_percent
        float min_tokens_per_second
        string min_speed_fallback "error/ignore"
    }
```

A **`MappingCandidate`** (`internal/routing/store.go`) is the join of the three:
one routable path for a public *gateway model name*. `Store.ActiveMappingsForModel(ctx,
gatewayModel, apiFlavor)` returns every candidate whose mapping is
`status=active`, whose application serves `apiFlavor`, and (implicitly) whose
server exists — health/enablement are filtered later, in the resolver, not the
store query.

**The coarse API flavors are `openai`, `anthropic`, `openai_images`,
`openai_audio` and `decisions`.** A request's fine flavor (`openai_chat_completions`,
`openai_responses`, `anthropic_messages`, `openai_images`, `openai_audio`) is folded
by `NormalizeAPIFlavor`, which tests the images and audio prefixes **before** the
generic `openai` one — every fine images or audio flavor also starts with `openai`,
so the other order would fold images and speech into text. `openai_images` is therefore a flavor of its own rather than a refinement
of `openai`, and an application declaring it and not `openai` serves images and
not text, through `applicationServesEndpoint`'s ordinary default branch. It is
**opt-in everywhere**: saving an empty `api_flavors` still stores exactly
`[openai, anthropic]` (the portal's `normalizeFlavors`, for an application and
a runtime spec alike), and so does leaving it out of an application create or
a runtime-spec write; only an application update without it keeps the stored
list. That is the migration-safety invariant:
an empty default that gained `openai_images` would make every existing
text-only application a candidate for image requests it cannot serve. The
default applies on save only. The store reads a list back exactly as stored, so
an application stored as `[]`, which no current writer produces, is a candidate
for no flavor at all.

**Serving images takes both the flavor and the verdict**: `openai_images` on
the application (and, for an agent-managed child, on its runtime spec), and an
`image: yes` verdict on the mapping (§2.3). Every image upstream needs the
flavor set explicitly: the `stable_diffusion_cpp` application type's default
sets it, and the flavor checkbox sets it for everything else, an agent-launched
child's launch spec included (a spec's first write inherits it only from a
parent that lists `openai_images` alone). No upgrade step sets it, so a
model that served images through an `openai` application before the flavor
split answers 404 `routing.no_model_route` until an operator ticks
`openai_images` on the application and, for an agent-managed child, on its
runtime spec
([ADR-044](../09-architecture-decisions.md#adr-044--stable-diffusioncpp-is-a-first-class-type-and-openai_images-is-a-coarse-opt-in-flavor)).

**Serving speech takes the same two parts with the audio flavor and the `speech`
verdict.** `openai_audio` (`routing.APIFlavorOpenAIAudio`) is `openai_images`' twin
under every rule above: a coarse flavor of its own, opt-in everywhere (the empty
default is still exactly `[openai, anthropic]`, on an application and a runtime spec
alike), declared on the application and, for an agent-managed child, on its spec, and
paired with a `speech: yes` verdict on the mapping (§2.3) for `POST /v1/audio/speech`.
It is **not** `CapabilityAudio`, the `/props` modality meaning a model *accepts*
audio; `openai_audio` and `speech` name the endpoint that *produces* it. The
`audio_cpp` application type's form default sets the flavor, so an operator-run
audio.cpp server needs no further step, and a deployment with no such application
serves no speech and answers 404 `routing.no_model_route`
([ADR-061](../09-architecture-decisions.md#adr-061--speech-is-the-second-endpoint-on-the-capability-gate-a-distinct-speech-capability-a-coarse-openai_audio-flavor-the-audio_cpp-kind-and-a-binary-relay-that-serves-wav-only)).

**Transcription takes the same flavor and a verdict of its own.** `POST
/v1/audio/transcriptions` is served under the **same** `openai_audio` flavor, with no
flavor, application type or runtime kind of its own, and paired with a `transcription:
yes` verdict on the mapping (§2.3). `transcription` means the model *transcribes* audio
to text; it is neither `CapabilityAudio` (the model *accepts* audio as chat input) nor
`CapabilitySpeech` (the model *synthesises* speech), the three are orthogonal and can
co-occur on one model, and none is ever mapped onto another. Because the flavor string is
the same, an audio application is a candidate for **both** audio endpoints and the
**verdict** is what says which one a model serves: an `asr` model carries
`(transcription, yes)` and `(speech, no)`, a `tts` model the reverse. Everything keyed on
the flavor (the audio-only rule below, candidacy, the affinity key) is therefore the same
for the two, and everything that must tell them apart is keyed on the endpoint
([API Compatibility & Inference §3.7](compatibility-and-inference.md#37-openai-audio-transcriptions),
[ADR-062](../09-architecture-decisions.md#adr-062--transcription-is-multipart-in-and-json-out-on-the-shared-openai_audio-flavor-a-distinct-transcription-capability-billing-read-from-the-response-body-and-every-divergence-from-speech-keyed-on-the-endpoint)).

**An audio-only server is kept out of the chat flavors, exactly as an images-only one
is.** `routing.FlavorsAreAudioOnly` (a flavor list naming `openai_audio` and neither
text flavor; an empty list is never audio-only) is read beside
`routing.FlavorsAreImagesOnly` at every place the images-only rule gates. The `openai`
row of `MappingHasAPIFlavor`/`MappingServesAPIFlavor` needs effective flavors that are
**neither** images-only **nor** audio-only, so an audio-only mapping is not listed by
`/v1/models`, not in `Callable(openai)` and not a text redirect target; `[openai]`,
`[openai, openai_audio]` and `[]` keep `openai`, and a list naming both non-text
flavors is both kinds. The text translate dispatch refuses an audio-only target
(`targetIsAudioOnly`), and the jobs that send a mapping a chat prompt of their own do
not send it one: the model warmer drops it, a scheduled or manual benchmark skips or
refuses it (`benchmark.audio_only`), the context probe refuses it, and a Load or the
VRAM probe refuses it on a non-agent application and, for an agent child, starts it
through the router's ensure route without generating
([Agent-Managed Model Runtime
§11.9](agent-runtime-manager.md#119-manual-runs-on-an-images-only-mapping)).

**A decisions-only server is kept out of the chat flavors the same way.**
`decisions` (`routing.APIFlavorDecisions`) is the System One flavor ([ADR-097](../09-architecture-decisions.md#adr-097--system-one-decisions-a-third-non-text-flavor-a-probe-written-decision-capability-and-a-value-for-value-relay-phase-1-of-373)): a coarse
flavor of its own, never implied (an empty list still saves as `[openai, anthropic]`
exactly), and `NormalizeAPIFlavor` folds it to itself. `routing.FlavorsAreDecisionsOnly`
(a list naming `decisions` and neither `openai` nor `anthropic`; an empty list is
never decisions-only) joins the images and audio tests at every place they gate, so
the `openai` row of `MappingHasAPIFlavor`/`MappingServesAPIFlavor` also needs effective
flavors that are not decisions-only: a decisions-only mapping is in none of the three
chat listings, not in `Callable(openai)` and not a text redirect target. The text
translate dispatch refuses it (`targetIsDecisionsOnly`, 404 `routing.no_model_route`),
the model warmer drops it, the speech-rate trigger skips it, a scheduled or manual
benchmark skips or refuses it (the skipped reason `decisions_only`, the refusal
`benchmark.decisions_only`, checked after the images-only and audio-only ones so a list
naming `openai_audio` too keeps the audio code), and the context probe and the swap-sibling lookup
leave it alone; a Load refuses it on a non-agent
application and, for an agent child whose agent declares `runtime_ensure`, starts it through the router's ensure route
without generating. The VRAM probe treats it like an images-only or audio-only agent
target: it ensure-starts it through that route, and refuses with `vramEnsureUnsupported`
when the agent lacks `runtime_ensure`. `score_servers` still ranks it, because the portal's server list is
read-only ordering and gating it would empty the operator's list. The portal's mapping
DTO carries the marker as `decisions_only`. A list `[openai_audio, decisions]` is both
audio-only and decisions-only, the same "both kinds" shape `[openai_images, openai_audio]` has. See [API Compatibility & Inference §3.9](compatibility-and-inference.md#39-system-one-decisions).

**`openai_decisions` is a request flavor, not a second stored one.**
`POST /v1/decisions` ([ADR-098](../09-architecture-decisions.md#adr-098--openai-decisions-a-request-flavor-decision-modes-a-probe-written-decision_openai-capability-and-a-system-one-translator-phase-2-of-373)) reaches the resolver under the **fine** flavor
`openai_decisions` (`routing.APIFlavorOpenAIDecisions`), the twin of the fine
`openai_responses`: it is never stored, and `NormalizeAPIFlavor` folds it onto the coarse
`decisions` (tested before the generic `openai` prefix, like the images and audio flavors),
so one opt-in per application serves both decision endpoints and candidacy is unchanged.
Its job is the mode: `applicationServesEndpoint` reads **`DecisionsMode`** for
`openai_decisions` and **`SystemOneMode`** for the coarse `decisions` that
`POST /v1/systemone` sends, and `filterServesEndpoint` now refines those two flavors the
way it refines `openai_responses` and `anthropic_messages`. An **ordinary** application
with the request's mode `disabled` drops out of candidacy, a `server_agent` application
never does (its resolved runtime spec decides after the resolve, where
`Target.DecisionsMode`/`Target.SystemOneMode`, resolved by `EffectiveFields` like
`ResponsesMode`, carry the spec's values). The model listings and the unknown-model
redirect read the **effective** modes for an ordinary application and a spec alike: the
listed `decisions` flavor (`MappingServesAPIFlavor`) means at least one of the two
endpoints is served, and `MappingServesDecisionEndpoint` answers each endpoint by its own
mode for `GET /v1/systemone/models` and the redirect's `ModelOffering.Callable` (for System One by the application type's route, not the effective spec kind; the save guards make that spec case practically unreachable), which
`/v1/decisions` asks under `openai_decisions`; for System One that is the **route**
(`routing.EffectiveSystemOneRoute`, [ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373)), not the mode alone. `systemone_mode` takes
`auto` | `passthrough` | `translate` | `disabled` like `decisions_mode`, and the mode defaults are `auto`
(`routing.EndpointModeAuto`) for **both** on a new row (`systemone_mode` was `passthrough` before Phase 4; existing rows keep their
stored value, no migration), and neither
depends on the application type: the `stable_diffusion_cpp` and `audio_cpp` default tables
below never declare `decisions` (the `vllm_sr` table does, and only it), and the type enters only through the save-time refusal of
`decisions_mode: passthrough` and `systemone_mode: translate` on `llama_cpp`, `vllm_sr` and `strata` (API surface, "Decision endpoint modes").
See [API Compatibility & Inference §3.10](compatibility-and-inference.md#310-openai-decisions).

**Flavor exclusion is two-staged, by design.** Candidacy filters on the
**application's** flavors. A `server_agent` mapping's runtime spec carries its
own, possibly narrower, set — `targetFrom` makes the spec the sole authority for
its model — but that set is knowable only once a model has been resolved, so it
is enforced afterwards, and not to the same degree everywhere:

- **In full** on `/v1/responses` and `/v1/messages` whenever `tryProxyNative`
  judges the resolved target, by `targetServesFlavor`, whatever the endpoint's
  mode: the check runs before the mode decides, so a translate-mode request
  whose spec lacks the endpoint's flavor is refused with `*.endpoint_disabled`
  rather than translated.
- **In full** on `/v1/images/generations` and `/v1/images/edits`, by
  `targetServesFlavor` in the images relays, and on `/v1/audio/speech` and
  `/v1/audio/transcriptions`, by the same check in the speech and transcription
  relays (`resolveSpeechTarget`, `resolveTranscriptionTarget`), and on `/v1/systemone`
  by `resolveDecisionsTarget`, which applies `targetServesFlavor` to the resolved target
  before it relays.
- **Only against an images-only, audio-only or decisions-only spec** on the text translate dispatch
  (`complete`/`beginStream`, through `resolveTranslateTarget`), which every
  `/v1/chat/completions` request takes, and so does every `/v1/responses` or
  `/v1/messages` request whose target `tryProxyNative` did not judge: a body
  whose `model` the routing probe could not read, a request whose
  `tryProxyNative` resolve failed and whose re-resolve succeeds, and one
  whose re-resolve lands on a different candidate ([API Compatibility &
  Inference §6](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough)).
  A spec that lists `openai_images` and neither `openai` nor `anthropic`
  (`targetIsImagesOnly`), `openai_audio` and neither (`targetIsAudioOnly`), or `decisions` and neither
  (`targetIsDecisionsOnly`), is
  refused there with 404 `routing.no_model_route`.
  A spec that keeps a text flavor is not held to its list there, so one
  narrowed to `["anthropic"]`, or stored as `[]`, still serves chat
  completions, as every spec did before `openai_images` existed, and serves
  those Responses and Messages requests too. That gap is recorded debt
  ([Risks §11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)).

None of these post-resolve refusals is retried against another application
([API Compatibility & Inference
§6](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough)).

The same query also carries the one capability verdict that travels **on the
candidate** — `LiveProgressSupport` — through a **LEFT JOIN on
`model_mapping_capabilities` filtered to that capability name** in the join
condition. Filtering there rather than in the `WHERE` clause is what keeps one
row per mapping (the table's primary key is `(mapping_id, capability)`) and
what makes an absent row read as "never determined" instead of dropping the
mapping from the result. The measured cost is ≈ 6 µs against a ≈ 17 µs query,
where a single *unfiltered* join costs ≈ 79 µs and multiplies rows. There were
**two** such joins until the flat MTP bonus was deleted: the second was
filtered to `mtp`, it fed nothing but that bonus, and dropping it took its
≈ 6 µs off every resolution — a deletion that made the request path cheaper
([ADR-040](../09-architecture-decisions.md#adr-040--the-flat-mtp-bonus-is-deleted-mtp-splits-into-a-declared-trait-and-an-observed-one)). The verdict sits on the
**candidate**, not on `ModelMapping` — which carries no capability field at
all — so a mapping read through `MappingByID`, which joins nothing, cannot
present an unpopulated verdict as a real one
([ADR-039](../09-architecture-decisions.md#adr-039--per-model-capabilities-are-child-rows-with-ranked-provenance-and-the-eleven-columns-are-dropped)).

**A second capability verdict is now read on the request path, and deliberately
not through this join.** The capability gate (§2.3) needs an arbitrary set of
names per request, which a join filtered to one literal name cannot express
without one join per name. It calls `Store.MappingCapabilitiesForMappings`
instead — **one** bulk read keyed on the candidate list the resolver already
holds — so this query gained no third join and `MappingCandidate` gained no
capability field. `LiveProgressSupport` stays on the candidate because it is an
*annotation* every candidate carries; a required-capability verdict is consumed
and discarded inside the filter, and nothing downstream should be able to read
one off a candidate as if it were a property of the route.

`ApplicationEndpoint(server, app)` (`internal/routing/store.go`) composes the
reachable base URL: `scheme://domain:port` plus the server's and application's
optional path suffixes. One exception — the P4 gateway-guided HTTPS switch: when
an application is flipped to proxied HTTPS (`Scheme=="https"` and
`ProxyListenPort != 0`), the reachable origin becomes the agent's local
TLS-terminating proxy listener instead of the plain upstream `Port`; this is
transparent to routing (`Target.Endpoint` is already resolved) and detailed in
[Certificates & TLS](certificates-tls.md).

That `Scheme=="https" && ProxyListenPort != 0` test is a statement about the
LISTENER, not about the operator's intent. Whether an application takes part in
the gateway's TLS proxy at all is the separate `proxy_excluded` flag (migration
70); this derivation needs no knowledge of it, because an excluded application
is guaranteed to hold no proxy port — see the invariant in
[Certificates & TLS §7](certificates-tls.md).

Applications also carry the routing-tuning fields used below: `Priority` and
`Weight` (scoring), `TimeoutMS` (per-request upstream timeout), a routing
tuning validation rejects negative values for all of them at write time. The
provider dispatch mapping (`cmd/gateway/main.go: providerClients`):

| `AIServer.Provider` / `Application.Type` | `provider.Client` implementation |
|---|---|
| `mock` | `provider.NewMockWithDelay` (dev/test) |
| `ollama` | `provider.NewOllamaClient` |
| `vllm`, `llama_cpp`, `llama_swap`, `litellm`, `server_agent`, `stable_diffusion_cpp`, `audio_cpp`, `vllm_sr`, `strata` | `provider.NewOpenAICompatibleClient` (shared — all nine speak the OpenAI HTTP dialect, `vllm_sr` only for its decision endpoints) |

`server_agent` is a **full application type**, not a special case: it is
creatable through the portal (`normalizeApplicationType`) and dispatches to that
same shared client, because the agent's model-runtime router port speaks the
OpenAI-compatible dialect. Routing itself is unchanged for it — the resolver sees
an ordinary application with ordinary mappings, and resolver changes were an
explicit non-goal of that feature. Two places must both name a new application
type: this dispatch table and the type list; a missing dispatch entry produces a
**runtime** error (`provider.unavailable: no model lister for provider
"server_agent"`), not a compile failure. What the type does bring is one
deliberate default exception — `timeout_ms` 600000 instead of 30000, because the
first request for a cold managed model waits for that model process to start —
and an authoritative loaded-model list reported by the agent, which is what
prefer-loaded routing and model groups' `loaded_only` consume for such a server.
See [Agent-Managed Model Runtime](agent-runtime-manager.md).

`stable_diffusion_cpp` is the application type for an **external**
stable-diffusion.cpp `sd-server`, and it too dispatches to the shared client:
the images relay is a native passthrough, and the Ollama client — the only
client of its own besides `mock`'s — does not implement `NativeProxyClient`.
The type's value is its defaults, because three stock values each break this
server in a way that is hard to trace from the symptom: it has no
`/v1/health`; the stock 30 s `timeout_ms` leaves too little headroom, since a
512x512 generation measured about 17 s and the server's limits permit far
larger and slower ones; and the stock flavor pair would make it a text
candidate. When the type is selected, the application form fills in each of
these defaults whose field still holds the previous type's default, and
leaves a field the operator changed alone:

| Field | Default for `stable_diffusion_cpp` |
|---|---|
| `port` | 7860 (the measured deployment's; the `sd-server` binary's own default is 1234) |
| `health_check_mode` | `model_sync` |
| `loaded_models_path` / `loaded_models_format` | `/sdapi/v1/sd-models` / `sdcpp_models` |
| `timeout_ms` | 600000 (also the backend's default for the type when `timeout_ms` is 0) |
| `api_flavors` | `["openai_images"]` |
| `responses_mode` / `messages_mode` | both `disabled` |
| `context_probe_path` | empty — the server serves no `/props` |

Defaults only: the type enforces none of them, so an operator can still describe
a build that does something else. Two of them rest on the type itself rather
than on a field. **Model discovery is derived from the type**
(`provider.modelDiscoveryFor`): `/sdapi/v1/sd-models` for this type,
`/v1/models` for every other OpenAI-compatible one, and never
`loaded_models_path`. So `model_sync` health for this type means discovery of
`/sdapi/v1/sd-models` succeeded, and every successful check also reconciles the
application's mappings against the real model name rather than `/v1/models`'s
placeholder `sd-cpp-local`. And **"loaded" for this type means "the server
answers"**: the server's capability document has no residency field, so the
loaded probe reports the model whenever the listing answers, and a
`loaded_only` model group cannot constrain an sd mapping (§5). Both are detailed
in [API Compatibility & Inference §8](compatibility-and-inference.md#8-provider-clients).
The type's `image` verdict comes from the `sdcpp_capabilities` source (§2.3).

`audio_cpp` is the application type for a **static, operator-run** audio.cpp
`audiocpp_server` (`routing.ProviderAudioCpp`), and it dispatches to the same shared
client for the same reason: the speech and transcription relays are native
passthroughs, and that client also reads the server's `/v1/models` for the speech and
transcription verdicts. A static server has no
runtime spec; the agent-launched counterpart is the runtime spec kind of the same name
(a different namespace, [Agent-Managed Model Runtime
§3.4](agent-runtime-manager.md#34-runtime-server-kind-and-per-kind-probe-path-derivation)).
Its value is again its defaults, and again the form fills in each one whose field still
holds the previous type's default and leaves a changed field alone:

| Field | Default for `audio_cpp` |
|---|---|
| `port` | 8080 (a placeholder: the operator sets the port the server was started on) |
| `health_check_mode` / `health_check_path` | `health_path` / `/health` — audio.cpp serves `GET /health` (200) and answers the stock `/v1/health` with 404 |
| `loaded_models_path` / `loaded_models_format` | `/v1/models` / `openai` |
| `timeout_ms` | 600000 (also the backend's default for the type when `timeout_ms` is 0) |
| `api_flavors` | `["openai_audio"]` |
| `responses_mode` / `messages_mode` | both `disabled` |
| `context_probe_path` | empty — a speech or transcription model has no context window |

Unlike `stable_diffusion_cpp`, **model discovery is the default**: audio.cpp's
`GET /v1/models` names its real models (no placeholder), so `modelDiscoveryFor` has no
case for the type, and `health_path` mode works because a real health endpoint exists.
The type's `speech` and `transcription` verdicts come from the `audiocpp_models` source
(§2.3).

`vllm_sr` is the application type for an **operator-run vLLM Semantic Router in Engine
mode** (`routing.ProviderVllmSR`, [ADR-099](../09-architecture-decisions.md#adr-099--vllm-semantic-router-an-engine-mode-application-type-and-an-agent-launched-vllm-srun-runtime-spec-type-the-gateway-warns-on-an-unsupported-api_version-and-never-refuses-phase-3-of-373)), a static application with no
runtime spec to which the gateway routes only the decision endpoints, so it dispatches to the same shared
client (`providerClients`) and `viewRuntimeType` maps it to the runtime spec kind of the same
name (the agent-launched `vllm-srun`, a different namespace). Router mode is not supported.
Its defaults, which the form fills in only where a field still holds the previous type's
default:

| Field | Default for `vllm_sr` |
|---|---|
| `port` | 8899 (the Engine listener's conventional port) |
| `health_check_mode` / `health_check_path` | `health_path` / `/v1/systemone/models` — the router's `/health` is on the container's management port (127.0.0.1:8080), unreachable from the gateway, so the authenticated listing doubles as the health probe |
| `loaded_models_path` / `loaded_models_format` | `/v1/systemone/models` / `openai` — on an Engine listener a granted model is loaded, so the listing is the loaded set |
| `timeout_ms` | 600000 (also the backend's default for the type when `timeout_ms` is 0: a request may wait on a cold load or a first-start download) |
| `api_flavors` | `["decisions"]` |
| `responses_mode` / `messages_mode` | both `disabled` |
| `decisions_mode` / `systemone_mode` | `auto` / `auto` (`auto` passes System One through where the `decision` verdict is yes); `decisions_mode: passthrough` and `systemone_mode: translate` are refused (and not offered) because its `/v1/decisions` is the System One alias |
| `context_probe_path` | empty |

**Model discovery is the default**, at the fixed, unprefixed `/v1/systemone/models`
(`modelDiscoveryFor`, like `stable_diffusion_cpp`'s `sd-models`, decoded as an OpenAI list), which
lists the models the listener grants under `listeners[].apis.systemone.models`; the
application's API key is the listener's `api_keys` Bearer. The router's own `/v1/models`
(its chat models) is not read. The type's `decision` verdict comes from the System One
probe, which asks it like any application that declares `decisions`; the `decision_openai`
probe never does (below). A mapping of the type is **decisions-only** (`routing.FlavorsAreDecisionsOnly`).
An agent-launched worker of the spec kind reports its own `api_version`, which the model-servers
row compares with the supported major (agent-runtime-manager §3.4); an external Engine application
reports none, so no version warning exists there.

`strata` is the application type for an **operator-run Strata**
(`routing.ProviderStrata`, [ADR-111](../09-architecture-decisions.md#adr-111--strata-one-type-string-for-an-application-and-a-runtime-spec-a-main-last-gpu-placeholder-and-an-opt-in-windows-job-object-process-tree)):
either a hand-started `strata serve` or the desktop app's LAN share (the app port + 1), which
serves only `/v1/models`, `/v1/chat/completions`, `/v1/messages` and `/v1/responses`. It is
the same string as the runtime spec kind of an agent-launched `strata serve`
(agent-runtime-manager §3.4), dispatches to the shared client, and `viewRuntimeType` maps it to
that kind, so its mappings get the chat role. Its defaults, which the form fills in only where a
field still holds the previous type's default:

| Field | Default for `strata` |
|---|---|
| `port` | 8080 |
| `health_check_mode` / `health_check_path` | `health_path` / `/v1/models` — the one route both shapes serve; `/health` exists on `strata serve` only |
| `loaded_models_path` / `loaded_models_format` | `/v1/models` / `openai` — one model per Strata process, always loaded |
| `timeout_ms` | 30000, like `llama_cpp` |
| `api_flavors` | `["openai", "anthropic"]` |
| `responses_mode` / `messages_mode` | both `passthrough` — Codex and Claude Code reach Strata's native routes; an older Strata answers `/v1/responses` with 404, and the type note says to switch that mode to `translate` then |
| `context_probe_path` | empty — the context comes from the listing (below) |

**The API token is required on the share and recommended always.** `/v1/models` and the
inference routes need Strata's key, which the application's token supplies in the application's token header
(`Authorization: Bearer` by default) on the health probe, the loaded-models pass and discovery alike, and a
keyless Strata answers 403 to a non-IP `Host` header. `/props` and `/metrics` are never
requested for the type, so the share's 404s on them are no errors.

**Context and vision come from the listing, for this type only.** The provider reads, from an
`openai`-format listing, each entry's `context_length` (else `meta.n_ctx`) and whether its
`architecture.input_modalities` lists `image` (`provider.LoadedModelInfoLister`, implemented by
the shared client; a names-only lister such as Ollama's answers with names). The health loop's
loaded pass (`recordListedModelInfos`, `cmd/gateway/app_health.go`) records them **only for an
application of type `strata` without its own `context_probe_path`**, so two sources never
alternate on one mapping and no other type's behaviour changes: the context through
`UpdateMappingContextProbe` (source `probe`, active mappings matched by `AppModelName`, locked
mappings and values above the probe cap skipped, an unchanged value not rewritten), and vision
as a `yes` row under the source `strata_models` (`routing.CapabilitySourceStrataModels`, rank 1
like every probe source, through the same `writeCapabilityRows` precedence as the `/props`
pass, so `manual` and `vision_benchmark` always win). A listing without `image` writes no
verdict, never a `no`, because nothing pins the list as exhaustive. Values are recorded only while
the model is listed, which on Strata is always. `strata_models` is the gateway's own source: no
agent can claim it.

Strata serves no `/v1/decisions`, so `decisions_mode: passthrough` and `systemone_mode:
translate` are refused for it, as for `llama_cpp`. Image references that Strata would read from
the model host are refused before they reach it ([Compatibility & Inference
§3.1](compatibility-and-inference.md#31-openai-chat-completions)).

`ModelGroup` also carries five selection-setting columns, added append-only by
migration `62`: `loaded_only`, `member_order`, `climb_speed_margin_percent`,
`min_tokens_per_second`, `min_speed_fallback` — all defaulting to today's
behavior. §5 documents what each one does and how they combine.

## 2. Resolution pipeline

`Resolver.Resolve` (`internal/routing/resolver.go`) is the single entry point,
invoked once per inference request with the caller's `auth.Token` and the
translated `inference.Request` — whose `Model` field the edge has already
derived from the client's requested name, per token (§2.1).

```mermaid
flowchart TD
    Start["Resolve(token, req)"] --> Override{"req.ServerOverrideID set?"}
    Override -->|yes| SO["resolveServerOverride:<br/>force exact server,<br/>bypass groups/affinity/provisioning"]
    Override -->|no| IsGroup{"req.Model is an<br/>active ModelGroup?"}
    IsGroup -->|yes, locked| ErrLocked["ErrNoModelRoute"]
    IsGroup -->|yes| Group["resolveGroup:<br/>priority walk / sticky pin<br/>(see §5)"]
    IsGroup -->|"no, but locked (group-only)"| ErrLocked
    IsGroup -->|no| Affinity{"token pinned via<br/>RouteAffinity and<br/>still valid + provisioned?"}
    Affinity -->|hit| ReuseTarget["selectPinned: an instance of the<br/>pinned mapping on the pinned server<br/>(see §10.10); touch session reservation"]
    Affinity -->|miss| LoadCands["Store.ActiveMappingsForModel(model, flavor)"]
    LoadCands --> FilterProv["filterProvisioned<br/>(resource-group gate)"]
    FilterProv --> FilterCap["filterCapable<br/>(required-capability gate,<br/>see §2.3)"]
    FilterCap -->|"emptied, and the request<br/>required a capability"| ErrCap["404: ErrModelNotCapable"]
    FilterCap --> Voice["voice filter (speech only,<br/>fail-open, see §2.5)"]
    Voice --> Realtime["filterRealtime<br/>(voice chat legs only, see §10.8)"]
    Realtime -->|"every candidate<br/>measured too slow"| ErrRT["409: ErrNoRealtimeCandidate<br/>(voice_chat.no_realtime_model)"]
    Realtime --> Expand["expandInstances<br/>(running instances, every turn, see §10.1)"]
    Expand --> Select["selectCandidate (see §3)"]
    Select -->|all candidates at<br/>effective cap| Queue["AdmissionController.WaitForSlot<br/>(see §6), demand signal<br/>to the instance scaler (see §10.3)"]
    Queue -->|slot signalled / recheck tick| Expand
    Queue -->|timeout / full / ctx done| ErrQueue["503: ErrAdmissionQueueTimeout<br/>/ ErrAdmissionQueueFull"]
    Select -->|no reachable/viable candidate| ErrHost["ErrNoHealthyHost"]
    Select -->|picked| Build["targetFrom(ctx, candidate, apiFlavor)"]
    Build --> Pin{"AffinityTTLSeconds > 0<br/>and token.ID set?"}
    Pin -->|yes| Upsert["UpsertAffinity + reservation.touch"]
    Pin -->|no| Dispatch
    Upsert --> Dispatch["Target{Endpoint, ProviderModel,<br/>Timeout, APIToken, ...}<br/>→ provider.Multiplexer"]
    ReuseTarget --> Dispatch
    SO --> Dispatch
```

Four branches are mutually exclusive and checked in this order: **server
override** (an explicit, pre-authorized escape hatch used by the portal's
"route to this server" action — it still requires the target to actually offer
the model and be enabled/reachable, unless the caller also forces through an
unreachable one), **model group** dispatch (§5), **route affinity** reuse, and
finally fresh candidate selection.

`filterProvisioned` drops candidates whose server the principal is not
authorized to use under resource-group provisioning (a nil `ProvisioningGate`,
the default, is a no-op — every candidate passes). This is the only place
authorization intersects routing; see
[Security, Authentication & Authorization](security-auth-rbac.md) for the gate
itself.

`filterCapable` runs immediately after it and drops candidates whose mapping
does not carry a `yes` verdict for every capability the **endpoint** requires.
It is a no-op for a request that requires none — which is every chat,
Responses and Messages request — and §2.3 is entirely about the one case where
it is not.

A speech request that names a `voice` then passes through the **voice filter** (§2.5),
which, unlike the capability gate, **fails open**: it narrows the pool to the candidates
whose cached voice list offers the voice when at least one does, and leaves the pool alone
otherwise. It is a no-op for every request that names no voice.

### 2.1 Per-token model resolution

Before the resolver sees anything, the edge decides **which name to resolve**.
`inferencePreflight` (`internal/gateway/inference_handlers.go`) is the single
place that happens — once per client request, for the translate handlers and
for native passthrough alike — and it walks a five-step chain:

| # | Step | Source | Applies when |
|---|---|---|---|
| 1 | Exact override row | `token.ModelOverrideRules[requested].To` | the token has a row for exactly this requested name |
| 2 | Generated Claude alias | `Service.ClaudeAliasTarget` (the token's generated `anthropic-local-<hash>` aliases, [§2.4](#24-generated-claude-model-aliases)) | the token has the `claude_model_aliases` setting, no row matched, and the requested id is one of its generated aliases |
| 3 | Catch-all override | `token.ModelOverride` | no row matched, no generated alias matched and the catch-all is set |
| 4 | Unknown-model redirect | `token.LastUsedModel`, then `token.UnknownModelFallback` | the token opted in **and** the name steps 1–3 produced does not apply (below) |
| 5 | — | — | nothing claimed the name: the request keeps it and fails exactly as it would without the redirect |

Steps 1–3 are `resolveModelOverride`; step 4 is `redirectUnknownModel`
(`internal/gateway/inference_redirect.go`). For a request that requires a
capability — today the two image endpoints, `/v1/images/generations`, which
requires `image`, and `/v1/images/edits`, which requires the derived `image_edit`,
`/v1/audio/speech`, which requires `speech`, `/v1/audio/transcriptions`, which
requires `transcription`, `/v1/systemone` and `/v1/decisions`,
which both require the derived `any_decision` (§2.3; `/v1/systemone` required `decision` before Phase 4) — step 4
takes a `LastUsedModel` or fallback only when that name also carries every
required capability (`ModelOffering.Capable`, §2.2). A candidate without it is
skipped and the chain moves on, because the capability gate would refuse it
right after, with a 404 `routing.model_not_capable` about a model the client
never named. So an images request for an unknown name is served by an
image-capable fallback, and answers 404 `routing.no_model_route` for its own
name when neither candidate carries `image` (an edit: `image_edit`, which an
operator's opt-out removes from a model that still generates; a speech request:
`speech`, by the same rule; a **transcription** request: `transcription`, by the same
rule — its own fold since [ADR-064](../09-architecture-decisions.md#adr-064--transcription-in-the-portal-chat-is-the-fourth-run-kind-the-model-is-the-affordance-the-audio-input-lives-in-chat_blobs-and-is-relayed-multipart-over-loopback-and-the-reply-is-the-ordinary-text-turn),
§2.2). Step 4 judges the
**effective**
name steps 1–3 produced, so an override that already resolves to a usable
model ends the chain there. The catch-all has no requested name of its own —
it is a single string, not a row — and therefore carries none of the per-row
listing switches (`offer`/`hide_target`, see
[API Compatibility & Inference §9](compatibility-and-inference.md)).

```mermaid
flowchart TD
    Req["client's requested model<br/>(inferencePreflight)"] --> Row{"exact override row<br/>for this name?"}
    Row -->|yes| Eff["effective model"]
    Row -->|no| Alias{"generated Claude alias<br/>of this token?<br/>(claude_model_aliases, §2.4)"}
    Alias -->|"yes: its real target,<br/>resolved once"| Eff
    Alias -->|no| Catch{"catch-all<br/>ModelOverride set?"}
    Catch -->|yes| Eff
    Catch -->|no| Eff
    Eff --> Opt{"UnknownModelRedirect<br/>opted in?"}
    Opt -->|no| Gates
    Opt -->|yes| Applies{"does the effective name apply?<br/>(callableFor = Callable minus the<br/>service allowlist; widened by<br/>UnknownModelRedirectBlocked)"}
    Applies -->|yes| Gates
    Applies -->|no| Marker{"LastUsedModel<br/>candidateFor?"}
    Marker -->|yes| UseMarker["redirect onto the marker"] --> Gates
    Marker -->|no| Fallback{"UnknownModelFallback<br/>candidateFor?"}
    Fallback -->|yes| UseFB["redirect onto the fallback"] --> Gates
    Fallback -->|no| Keep["keep the requested model<br/>(today's error)"] --> Gates
    Gates["pre-Resolve gates, unchanged:<br/>server-override re-authorization,<br/>service-token model allowlist,<br/>rate/quota/budget<br/>→ Resolver.Resolve (§2)"]
```

**The invariant.** The redirect target passes every pre-`Resolve` gate exactly
as if the client had named it. (“Pre-`Resolve` gate”, not “admission gate”:
this document reserves *admission* for the CP4 capacity queue in
[§6.3](#63-cp4--the-admission-queue), which is a different mechanism on the
other side of `Resolve` — see [Compatibility & Inference
§13](compatibility-and-inference.md#13-errors) for why the distinction is
operator-visible.) The redirect changes *which* name is requested,
never *what* a token may reach. That is why step 4 sits where it does — before
`applyServerOverride`, `modelAllowed`, and `admitPrincipal`, not after them —
and why it is never terminal: with nothing usable to redirect onto, the
request keeps its model and produces the same error it always did.
`RequestedModel` still carries the client's original wish, so the usage event
records both names (see
[Telemetry, Usage Analytics & Observability](telemetry-usage-observability.md)).

**What "does not apply" means** has two widths, chosen per token:

| `UnknownModelRedirectBlocked` | The effective name is redirected when it is… |
|---|---|
| `false` (default) | not callable **and** not in `Existing` — i.e. there is no such model at all |
| `true` | not callable, full stop — including a model that exists but this token may not use |

The narrow default is deliberate: a refusal on a model that *does* exist is a
signal about a misconfiguration, and silently routing around it costs whoever
debugs it later. The widened mode is the explicit opt-out from that.

**Which names the two sets hold follows one flavor rule**
([ADR-045](../09-architecture-decisions.md#adr-045--a-model-listing-advertises-what-dispatch-serves-one-flavor-rule-read-from-the-spec),
§2.2). `Callable` holds a name when it passes the **served** rule for the
request's flavor, and `Existing` when it passes the rule's **flavor half**,
both judged on the effective flavors dispatch reads: a `server_agent`
mapping's runtime spec, else its application. So a name whose effective
flavors cannot serve the flavor does not exist under it, like a name whose
application lacks the flavor, and the narrow default redirects it. Without the
redirect each of these answers a 404:

| Request | Effective model | Its 404 without the redirect |
|---|---|---|
| `/v1/chat/completions` | an images-only child | `routing.no_model_route` |
| `/v1/responses` | an images-only child | `responses.endpoint_disabled` |
| `/v1/messages` | an agent child whose spec lacks `anthropic` | `messages.endpoint_disabled` |
| `/v1/images/generations`, `/v1/images/edits` | a name whose every mapping is an agent child whose spec lacks `openai_images` while its application declares it (the text children of a mixed application), or a group of only such names | `routing.no_model_route`, or `routing.model_not_capable` without a verdict (for an edit: without the derived `image_edit`) |
| `/v1/audio/speech`, `/v1/audio/transcriptions` | the same shape for `openai_audio`: every mapping an agent child whose spec lacks the flavor while its application declares it, or a group of only such names | `routing.no_model_route`, or `routing.model_not_capable` without a `speech: yes` (a transcription: `transcription: yes`) verdict |
| `/v1/chat/completions` | an audio-only child | `routing.no_model_route` |
| `/v1/chat/completions` | a decisions-only child | `routing.no_model_route` |
| `/v1/systemone` | an agent child whose spec lacks `decisions` while its application declares it (the text children of a mixed application) | `routing.no_model_route` |

An override that targets such a child counts the same way, because step 4
judges the effective name. A **messages-disabled** model — its effective
messages mode `disabled`, on an ordinary application, on an agent child's spec
or through that child's application fallback, or a group of only such members
— passes the flavor half and fails the served rule: it is in
`Existing(anthropic)` and not in `Callable(anthropic)`. The narrow default
leaves it alone, so it keeps its 404, and `UnknownModelRedirectBlocked`
redirects it, like a locked name. A candidate faces the served rule too: a
name that fails it for the request's flavor is skipped as `LastUsedModel` or
fallback, so an images-only or audio-only marker is not taken for a text request, nor a
messages-disabled one on `/v1/messages` — except while its application's spec
read fails (below). Image candidates are judged by `Capable`, whose image fold
reads the spec as well (§2.2).

**"Callable" here is `ModelOffering.Callable` *plus* the service allowlist.**
`callableFor` (`internal/gateway/inference_redirect.go`) is the predicate both
questions actually go through: the offering set narrowed by `modelAllowed`, the
service-account model allowlist. The portal cannot fold that gate into the
offering itself — the allowlist is a property of the *service*, not of the model
map — yet it is the only per-token allowlist the system has, and therefore the
canonical instance of "exists but this token may not use it". Omitting it would
make widened mode cover every case *except* the one it was written for, and
would let the redirect pick a `LastUsedModel` or fallback that then 403s at the
next gate under a model name the client never sent. An **empty** allowlist, and
any non-service token, mean "every model allowed", so this narrows nothing for
the tokens that have no allowlist. A candidate goes through `candidateFor`,
which is `callableFor` narrowed further by `ModelOffering.Capable`; the
requested name never does, since a callable model without the capability is
the client's own choice, and the capability gate's refusal names it.

**Cost and failure direction.** A token with the redirect off pays one boolean
test and no store work at all; only an opted-in token triggers the offering
lookup: one mapping traversal, one group-overlay load and one runtime-spec
read per `server_agent` application (at most one per server, over the
unfiltered views, shared by the three sets) per request, uncached; a request
that requires a capability adds one batch capability read. `ModelOfferingFor`
is **all-or-nothing** for the mapping/visibility/group-overlay/capability-row
reads it makes directly: on a store error from any of those, every set comes
back empty, every candidate then reads as uncallable, the chain declines, and
the client sees today's ordinary error rather than a request sent somewhere
unintended. This is deliberately the opposite of the model listing's
fail-open, which must never blank the list a user is looking at. The one
exception is the per-application runtime-spec read
(`RuntimeSpecsByApplication`, inside `runtimeSpecIndexForViews`): a failure
there degrades **per application**, not the whole answer, and it logs. For
every flavor, `Callable` and `Existing` then take that application's flavors
and messages mode from the application itself (fail-open, as the listing
does), because shrinking `Existing` during a store blip would make the
redirect reroute requests; the candidate half therefore admits an images-only
`LastUsedModel` of that application while the read fails. For an image
request `Capable` drops that application's mappings (fail-closed, matching the
listing's own image fold), and for a text request it is `Callable` itself.
Measured with a failing `RuntimeSpecsByApplication` for one `server_agent`
application among several mappings: `Callable={agent-image, plain-image}`,
`Capable={plain-image}`.

**Configuration-time guard.** The catch-all, every rule's target, and the
redirect's fallback are all validated on write against one set — what the
**writing principal** can route to directly (`callableModelNames`,
`internal/portal/service.go`) — and an unroutable name is rejected with
`400 portal.token_model_override_invalid` on every token-write path there is:
user-token create and update, and service-token create (a service token has no
update path at all, so its model settings are fixed at creation). For a service
token that principal is the one **issuing** it — a service delegate or an
authorized admin-group manager — never the service itself: a token that does
not exist yet has no reachability of its own to compute. That is
safe because the check is a usability guard, not the enforcement point:
candidates are re-checked against the live offering on every request, and the
result still faces the service's own allowlist, so a value that goes stale — or
one the service may not use — is inert rather than dangerous. The set is the
union of `Callable` over the three flavors, so a name that no flavor serves —
an agent child whose spec lists only `openai_images` under a parent that lacks
it, say
([ADR-045](../09-architecture-decisions.md#adr-045--a-model-listing-advertises-what-dispatch-serves-one-flavor-rule-read-from-the-spec)
(d)) — is refused, and because the user-token editor resends every
model-valued field, an edit of a user token that already targets one fails
until the target changes. The portal's six override pickers (the catch-all,
the rule targets and the fallback, on user and on service tokens) therefore
offer only names whose `Models()` row has non-empty `flavors`. On a user token
with a server override set, the catch-all and rule-target pickers offer that
server's own listing (`ServerModels`) instead, minus the ids whose `Models()`
row has `flavors: []`, hidden names included; the fallback picker is never
narrowed to the server. A saved value whose `Models()` row has `flavors: []`
stays visible, marked unavailable, rather than dropped. `Models()` drops
hidden names, so the frontend cannot see whether a hidden name has an empty
served set: a saved value of that kind is never marked, in any picker, and
under a server override such a name is also offered and the save refuses it.
`ServerModels` also ignores provisioning and group locking, so the
server-override list can offer other names the save refuses. Both are known
limits
([ADR-045](../09-architecture-decisions.md#adr-045--a-model-listing-advertises-what-dispatch-serves-one-flavor-rule-read-from-the-spec)
(d)).

The **fallback** is the one exception, and only on the service-token path: it is
validated against that principal's callable set **narrowed by the service's own
allowlist**. An override target is a name the *client* asked for under another
spelling, so an allowlist refusal reaches the client as the ordinary `403
model.not_allowed` — a legible signal. The fallback is a name the *gateway*
picks on its own, and `callableFor` will never pick one the allowlist blocks, so
such a fallback is not refused anywhere: it is silently never taken. Rejecting
it on write is the only moment an operator can still notice. An empty allowlist
narrows nothing.

**The last-used-model marker.** An API token records the gateway model or group
name of its last **successfully routed** request (`api_tokens.last_used_model`).
`Server.resolveTarget` (`internal/gateway/inference_resolve.go`) is the single
seam every inference path resolves through (`complete` and `beginStream`, by
way of `resolveTranslateTarget`, plus `tryProxyNative` and the images relay),
so the marker is written in exactly one place. It is written
**only for a principal that owns an `api_tokens` row** — one with a non-empty
token id: a token-less **session** principal (a portal chat run with no run-as
token; `sessionPrincipal`, `internal/gateway/auth.go`) has no such row, so the
write is skipped rather than aimed at `where id = ''`, which would match nothing
and log a spurious "store: not found" once per chat turn (issue #27). Among
principals that do own a row it is written **only when the value changes** (a
bearer token's row is already written when `LookupBearer` authenticates it, so a
second unconditional write per request would double that load for no gain),
**never on a failed resolve** (a typo or a dead model must not become a token's
redirect target; a request refused only **after** a successful resolve, by a
disabled endpoint or a spec-flavor check in `tryProxyNative`, the images relay
or the text translate path, has already written it), and a write error is
logged and swallowed — the marker is a
convenience, never a reason to fail a request that already has a live target. A
write error that survives the id guard therefore means a **populated** id that
no longer resolves (a token deleted or expired since authentication), which is a
real signal worth an operator's attention. Over the portal API the marker is **read-only**: it
appears on token DTOs and on no request body, because a writable marker would
hand a client control over where its own unknown requests go.

### 2.2 Callable, existing — and why the listing is neither

`portal.ModelOffering` (`internal/portal/service_model_offering.go`) answers
the redirect's questions with deliberately distinct per-flavor sets.
Confusing them produces a wrong redirect. The **listing** is in the table for
contrast only — it is not part of `ModelOffering`:

| Set | Question it answers | Per-token reach | `hidden` names | `locked` names | aliases (override and generated, §2.4) |
|---|---|---|---|---|---|
| `Callable` | what this token can route to directly: the names that pass the flavor rule's **served** rule | applied | **kept** | dropped | not applied |
| `Capable` | which of those carry every capability the request requires | applied | kept | dropped | not applied |
| `Existing` | what exists at all: the names that pass the flavor rule's **flavor half** | ignored | kept | kept | not applied |
| *(the listing — `ModelsForFlavor`/`Models`, not on `ModelOffering`)* | what a listing shows this token, by the served rule | applied | dropped | dropped | overlaid |

**The flavor rule behind the sets** lives in
`internal/routing/served_flavors.go`, so dispatch and every set read one
precedence. `routing.EffectiveFields` gives a mapping's effective flavors E and
messages mode M: its runtime spec's for a `server_agent` mapping with a spec
row (a stored `[]` counts, `Enabled` does not matter), its application's
otherwise — the values `Resolver.targetFrom` builds its `Target` from. With A
the application's flavors, the **flavor half** (`routing.MappingHasAPIFlavor`)
holds for `openai` when `openai` ∈ A and E is neither images-only nor audio-only, and for
`anthropic`, `openai_images` or `openai_audio` when the flavor is in both A and E; the
**served** rule (`routing.MappingServesAPIFlavor`) adds M ≠ `disabled` for
`anthropic`, and reads A through candidacy's own `applicationServesEndpoint`.
`decisions` stands for two endpoints: its flavor half is `decisions` in both A and E
(and not a chat flavor), and the served rule adds that the effective `systemone_mode`
**or** the effective `decisions_mode` is not `disabled` (at least one endpoint served; for `systemone_mode` a `translate` on a kind with no `/v1/decisions` does not count, the verdict-free route check of `MappingServesDecisionEndpoint`).
`Callable` asks one endpoint (`routing.MappingServesDecisionEndpoint`): the request flavor
`openai_decisions` (`/v1/decisions`) is judged by `decisions_mode`, the coarse `decisions`
(`/v1/systemone`) by the System One route.
`openai` is narrow because chat completions refuses only an images-only or
audio-only target, so a `["anthropic"]` or `[]` child stays callable under it; `anthropic`
is the full effective-served rule because `/v1/messages` applies it ([API
Compatibility & Inference
§6](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough),
[ADR-045](../09-architecture-decisions.md#adr-045--a-model-listing-advertises-what-dispatch-serves-one-flavor-rule-read-from-the-spec)).
A name holds the union over its mappings, and a group over its offerable
members. `Callable`, the group fold of `Capable` and the listing use the
served rule; `Existing` uses the flavor half, for its names and for its group
overlay alike (`existingNamesForFlavor`), so a messages-disabled name is in
`Existing(anthropic)` but not in `Callable(anthropic)` (§2.1), and a name that
no flavor serves is in no `Callable` at all.

`Capable ⊆ Callable ⊆ Existing`. With no required capability `Capable` is
`Callable` itself. For `image` it is judged by the listing's own image fold
(`imageFlagsByName` and `groupCapabilityFlags`, `internal/portal/service.go`),
the rule behind a model's `image` flag in the portal: an `image: yes` verdict
on every mapping of the name this token reaches, the application's
`openai_images` and, for an
agent-launched model with a spec, the spec's too; a group only when every
offerable member qualifies. For `image_edit` it is judged by the sibling fold
(`imageEditFlagsByName`, the rule behind a model's `image_edit` flag): the same,
with the **derived** capability (§2.3) in place of the literal verdict. When a
request requires both, `Capable` is the intersection of the two. Before the
derived capability existed `capableNames` returned the empty set for any required
name but `image`, which made the unknown-model redirect dead on arrival for an
edit. `speech` has its own fold (`speechFlagsByName` and `viewServesAudio`, the same
file): a `speech: yes` verdict on every mapping of the name this token reaches, the
application's `openai_audio` and, for an agent-launched model with a spec, the spec's
too, failing closed on a missing or `no` row and on a failed spec read, and a group
only when every offerable member qualifies. The fold backs `Capable` and the portal
listing's `speech` flag (`ModelDTO.Speech`, the rule behind the chat's speech
composer), so the two cannot disagree; neither `/v1/models` nor the LM Studio
`capabilities` object carries it. The flavor cannot answer this by itself:
`Callable` for `openai_images` holds every model whose route declares the
flavor — its application and, for an agent-launched model with a spec, the
spec too — whatever its verdict. **`transcription` has its own fold too**
(`transcriptionFlagsByName`, `speechFlagsByName`'s twin), added by
[ADR-064](../09-architecture-decisions.md#adr-064--transcription-in-the-portal-chat-is-the-fourth-run-kind-the-model-is-the-affordance-the-audio-input-lives-in-chat_blobs-and-is-relayed-multipart-over-loopback-and-the-reply-is-the-ordinary-text-turn):
`hasCapabilityFold` admits `image`, `image_edit`, `speech` **and** `transcription`, so a
transcription request's unknown-model redirect takes a transcription-capable
`LastUsedModel` or fallback (`ModelOffering.Capable`), and the portal listing carries a
`transcription` flag (`ModelDTO.Transcription`). A required capability with **no** fold
would leave `Capable` empty, so nothing would be a candidate for it — the invariant holds,
but no required capability lacks a fold today. The gate is unaffected either way: a model
without a `(transcription, yes)` verdict is still refused by §2.3. The listing is neither a subset nor a superset of
`Callable`: it loses the suppressed names and gains the token's own aliases (its
manual override aliases and its generated Claude aliases,
[§2.4](#24-generated-claude-model-aliases)), which are rewritten before routing
and are therefore not routable names — so it answers no question the redirect
asks. `ModelOffering` carried an `Offered`
field mirroring it until that field was found to have no reader in production;
it was removed rather than kept as a second, cost-bearing copy of an answer the
discovery endpoints already give. The visibility matrix on `Service.Models`
(`internal/portal/service.go`) is where the listing's own filters are recorded.

The split between the two `model_settings` suppression values is the
load-bearing part:

- **`hidden` is display suppression only.** The name drops out of listings and
  still routes perfectly under that same name, so it stays in `Callable`.
- **`locked` is a real access boundary.** The name is group-only
  (`GroupRegistry.DirectAllowed` is false, and the resolver turns that into
  `ErrNoModelRoute`, §8) — for a group name exactly as for a model name — so it
  is not callable. It stays in `Existing`, which is precisely what makes it the
  "exists but you cannot call it" case widened mode is for.

**The listing is a display, never an access control.** A name suppressed from
a token's listing — by `model_settings`, or by an override row's `hide_target`
(§2.1, and [API Compatibility & Inference §9](compatibility-and-inference.md))
— stays callable under its real name, exactly as before these switches existed.

The redirect therefore asks **both** its questions of `Callable`, never of a
listing: reading the listing would make widened mode fire on a request the
token was entitled to serve and reroute it away from a working model, and
would defeat a catch-all whose target happens to be hidden. `Existing` is
built without the per-token filter and without the listing switches, because
only that separation lets the redirect tell "no such model" from "not yours";
groups share the model namespace, so an active group's own name is in it too.

### 2.3 The capability gate

`filterCapable` (`internal/routing/resolver.go`) is this gateway's **first
filter that genuinely excludes a model for lacking a capability**. Every other
reader of a capability verdict either *annotates* a request
(`wantsResponsesLiveTimings`, off `LiveProgressSupport`) or *advertises* a
model (the models-list fold of `vision` into the model DTO, and the portal's
mapping views); none of them refuses, and the scorer never sees a verdict at
all (§3, and the [Glossary](../12-glossary.md) entry for candidate scoring).

**The fail-open rule the next section documents does not apply here, and the
asymmetry is the point.** Every filter in §3 falls back to the pre-filter pool
rather than refuse a request a degraded server could still serve — the right
call there, because a slow or busy server still answers a chat request. A chat
model cannot answer an image request at all, so falling open here would not
degrade the answer; it would route to a model that produces the wrong one.

**What it refuses.** The request carries
`inference.Request.RequiredCapabilities []string`, set by the endpoint handler
from its **own identity** and never from the request body — nil for chat,
Responses and Messages, `["image"]` for `/v1/images/generations`
([API Compatibility & Inference §3.4](compatibility-and-inference.md#34-openai-images-generations)),
`["image_edit"]` for `/v1/images/edits` ([§3.5](compatibility-and-inference.md#35-openai-images-edits)),
`["speech"]` for `/v1/audio/speech` ([§3.6](compatibility-and-inference.md#36-openai-audio-speech)),
`["transcription"]` for `/v1/audio/transcriptions` and for its one-shot diarizing twin `/v1/audio/transcriptions/details`,
which takes the **same** verdict and adds none, because the model listing carries no diarization capability to build one from
([§3.7](compatibility-and-inference.md#37-openai-audio-transcriptions) item 12).
A candidate survives only if its mapping carries a `yes` verdict for **every**
name in that list. The verdicts come from one bulk
`Store.MappingCapabilitiesForMappings` read over the candidate list (§1), not
from a join and not from a per-candidate lookup.

**An absent row means unknown, and unknown refuses. A store error refuses
too.** Both directions are evidence-based rather than conservative by habit:
`Extra`-sourced capability rows are written **yes-only**, and the Ollama
detector can structurally never emit `no`, so a real fleet holds almost no `no`
rows for anything — reading unknown as *permission* would refuse nothing while
looking like a gate. Failing open on a transient read error would hand the same
result to any store hiccup. The consequence, and the reasoning behind accepting
it, are in
[ADR-042](../09-architecture-decisions.md#adr-042--the-images-gate-keys-on-a-required-capability-and-an-absent-verdict-refuses):
on a route that declares `openai_images` (§1), an image request answers 404
`routing.model_not_capable` until its model carries a `yes` verdict. A verdict
alone serves nothing, though. A route without the flavor answers 404
`routing.no_model_route` whatever its mapping's verdict: candidacy refuses an
application without it, and the images relay refuses a spec without it.

**Who writes the `image` verdict.** Three sources write it, and the first has
two producers, one for each way an `sd-server` gets its own model: an
**external** `stable_diffusion_cpp` application, and an **agent-launched**
one. The third source, `ollama_api_show`, is the agent's probe of an Ollama
model it launches, and it writes `image: yes` only (the first bullet says
why).

- **`sdcpp_capabilities`** answers **image** in both directions — its
  document's `supported_modes` list is exhaustive, so a list containing
  `img_gen` writes `yes` and a list without it writes a real `no` — from
  whichever of its two producers can reach the server:
  - The gateway's own health loop reads an **external** application's own
    `GET /sdcpp/v1/capabilities` (`probeSdcppCapabilities`,
    `cmd/gateway/app_health.go`), on the application's own health cadence and
    through the same prober and outbound transport as every other application
    probe — never for an off-mesh server under `netbird_only`. A document
    with no list at all, an unreachable server, a non-2xx status (even with a
    valid body) or an unreadable body writes nothing, and the next tick asks
    again. The document's `model.stem` is used **only to attribute** the
    verdict: it reaches the active mapping whose `app_model_name` equals the
    stem (discovery names an sd mapping by `/sdapi/v1/sd-models`'
    `model_name`, which equals the stem on the measured server), a document
    naming no model reaches every active mapping of the application (one
    endpoint serves one model), and a stem that matches no mapping writes
    nothing and is logged at debug level. A verdict that reaches no active
    mapping, named or not, leaves the pass's cadence key unstamped, so the
    next health cycle asks again rather than one full interval later: the
    mapping is created by the same cycle's `model_sync` reconcile, which runs
    beside this pass, and a new model would otherwise stay without its first
    verdict, and out of the portal chat, until the interval came round. The
    stem itself is not stored. The same tick also reads the document's image
    options (samplers, schedulers, size limits, defaults) into a volatile
    cache for the portal composer; that is a separate, lenient decode that can
    never affect this verdict
    ([API Compatibility & Inference
    §3.4](compatibility-and-inference.md#34-openai-images-generations)).
  - An **agent-launched** child is a `server_agent` mapping behind the
    agent's router, which the health loop cannot reach — the router passes
    only `/props` (and an audio.cpp child's voices, since 0.11.0, and its
    model listing, since 0.13.0) through per model. Instead the agent itself reads the
    identical document over its own loopback connection to the child
    (`collector.ProbeSdcppVerdicts`, issue #154) and reports the verdict up
    the telemetry channel under this same source name, but only while the
    gateway declares the agent feature `capability_source_sdcpp`: a gateway
    that knows the `stable_diffusion_cpp` spec type but not this source would
    otherwise drop the capability rows of every such sample, with a warning.
    While the gateway does not declare it, the agent probes and caches
    nothing for that child and does not send a verdict it cached earlier,
    so a gateway upgrade takes effect without a child restart. The agent
    asks the gateway at most once every 30 s, for all its sd children
    together, so an upgrade or a rollback reaches it within about 30 s. The
    ingest's acceptance itself does not depend on the feature. It accepts this
    producer for the `image` row only — a live-progress verdict or any other
    capability attributed to it is dropped with a warning, the same
    false-provenance argument as the `ollama_api_show` refusals below
    ([Agent-Managed Model Runtime
    §10](agent-runtime-manager.md#10-runtime-status-volatile-and-a-full-snapshot-every-time)).

  Either way the source ranks 1 like every probe, so an operator's `manual`
  verdict (rank 3) always wins and the probe can repair its own drift. The
  precedence is the same for both producers. They write the same rank-1
  source into disjoint mappings, external applications on one side and
  `server_agent` specs on the other, so neither can meet the other's row. It
  is not the only source that writes a real `no` — `llama_cpp_props`
  does, for `vision`, `video`, `audio` and `tools` — and the only other probe
  that reports image at all, `ollama_api_show`, can write `image: yes` and
  never `no`, because Ollama's capability array is not exhaustive. It is the
  writer `(image, no)` was reserved for in `reservedManualVerdicts`, which
  still keeps that pair out of an operator's hands so that a manual `no`
  cannot outrank it forever.
- **`manual`**, the operator's `image: yes` on the mapping. `sdcpp_capabilities`
  leaves **one gap** for an agent-launched child: a spec that has never run
  has produced no capability document for the agent to have read, and the
  images gate refuses a request for a mapping without an `image: yes` verdict
  before the router could even start the child — so an unpinned spec's very
  first request has nothing to read. Pinning the spec (so it starts with the
  agent), starting it once, or setting the verdict by hand all clear it; the
  manual verdict is also the only path for an agent or gateway that predates
  the source. An agent-launched mapping also needs `openai_images` on the
  `server_agent` application and on its spec (§1,
  [Agent-Managed Model Runtime
  §3.4](agent-runtime-manager.md#a-worked-sd-server-launch-under-stable_diffusion_cpp)).

**Who writes the `speech` verdict.** `speech` is the second capability the gate
excludes on, and it has the same two writers an `image` verdict has, with a different
document, from two producers
([ADR-061](../09-architecture-decisions.md#adr-061--speech-is-the-second-endpoint-on-the-capability-gate-a-distinct-speech-capability-a-coarse-openai_audio-flavor-the-audio_cpp-kind-and-a-binary-relay-that-serves-wav-only)).

- **`audiocpp_models`** answers **speech and transcription** in both directions, from the
  gateway's own health loop reading an **`audio_cpp` application's** `GET /v1/models`
  (`probeAudioCppModels`, `cmd/gateway/app_health.go`), on the application's own
  health cadence, through the same prober and outbound transport as every other probe.
  The listing names each model's `task`, so the verdict is **per mapping**,
  keyed on the mapping's application-side model name (`AppModelName`, matched exactly
  against the entry's `id`; one small `GET` per active named mapping per cadence
  tick): `tts` or `clon` writes `(speech, yes)`; the model present with any other
  non-empty task (`asr`, a music task) writes a real `(speech, no)` (the transcription
  half is below); and the model
  **absent** from the listing, an empty task, an unreachable server, a non-2xx status
  (a 401 or 403 is logged as a misconfigured token) or an unreadable body writes
  **nothing** and the next tick asks again, because none of those says the model
  cannot speak. The source ranks 1 like every probe, so an operator's `manual` row
  (rank 3) always wins and the probe repairs its own drift, and it writes the `speech`
  row and the `transcription` row (the next entry). Two consequences are stated rather
  than discovered. A model that the listing **does not name** reads as unknown, which
  the gate refuses; the listing was first taken to name **loaded** models only, which
  would make that every model that is not currently loaded, but a probe of v0.9.1 saw it
  name an unloaded model with `loaded: false`, and the prober reads `task` and never
  `loaded` (whether a model is resident is the health axis, not the capability axis), so a
  named model's verdict stands either way. For an operator-run server the mapped model is
  loaded, and a manual `speech: yes` covers the rest. And the pass is gated on the application
  **type**: a `server_agent` mapping whose runtime spec is of kind `audio_cpp` is
  **not probed** by the health loop, because the agent router's `/v1/models` carries no
  `task` and so could state no verdict. The agent covers that case itself, below. Since #282
  the probe's `GET` asks `/v1/models?include_params=true`, which only **adds** a `params`
  array to each entry (the request params the model declares) and changes no field the verdict
  rule reads; the same document then also yields the `speech_language` fact (§2.6). The one
  assumption behind the query is stated rather than discovered: an audio.cpp old enough to answer
  an **unknown query parameter** with a 4xx would fail the whole listing read, so no verdict would
  be written for its models (the fail-safe outcome is "unknown", persistently, until the audio.cpp
  server is upgraded or the verdict is set by hand, and the builds that publish the params array accept
  the query, so this is a low-likelihood case).
- **`audiocpp_models`, reported by the agent** (issue #255, agent 0.9.1) answers the same
  rows for an **agent-launched** `audio_cpp` child (the `speech` and `transcription` pair
  decided here, and the mode-derived `transcription_streaming` verdict of agent 0.9.2,
  described below). The agent GETs the child's **own**
  `/v1/models` over its loopback connection (`collector.ProbeAudioCppVerdicts`; the
  router's aggregate listing carries no `task`, the child's does), decides both verdicts
  from the entry whose `id` is the spec's model with a deliberate duplicate of the
  gateway's parser (the two copies pinned by one shared case table, [Telemetry
  §8.4.3](telemetry-usage-observability.md#843-running-connections-active-requests)),
  and reports them under this same source name, but only while the gateway declares the
  agent feature `capability_source_audiocpp`: a gateway that knows the `audio_cpp` spec
  type but not this source would otherwise drop the capability rows of every such sample,
  with a warning. While the gateway does not declare it, the agent probes and caches
  nothing for that child and withholds a verdict it cached earlier, so a gateway upgrade
  takes effect without a child restart. The ingest accepts the source for the `speech`,
  `transcription`, `transcription_streaming`, `speech_clone` and `speech_streaming` rows only, at probe rank 1, so a manual verdict (rank 3) still
  outranks it. Unlike the health loop, which asks again every tick, the agent asks
  **once per process generation**: a listing that does not name the model is a conclusive
  answer there, cached with the child's pid, so such a child reads as unknown until it
  restarts or its spec's model changes ([Agent-Managed Model Runtime
  §10](agent-runtime-manager.md#10-runtime-status-volatile-and-a-full-snapshot-every-time)).
- **`manual`**, the operator's `speech: yes` on the mapping, the enablement path for
  every case the probe does not reach (a model the listing does not name, a child
  whose agent predates the source). `(speech, no)` is reserved in `reservedManualVerdicts` for the
  reason `(image, no)` is: an absent row already refuses a speech request, so
  "cannot synthesise speech" costs an operator nothing to leave unsaid, while a
  manual `no` is rank 3, would outrank the probe entitled to establish it forever, and
  nothing re-derives it. `(speech, yes)` stays writable.

**Who writes the `transcription` verdict.** `transcription` is the third capability the
gate excludes on, and it has the same writers as `speech`, **from the same listing**
([ADR-062](../09-architecture-decisions.md#adr-062--transcription-is-multipart-in-and-json-out-on-the-shared-openai_audio-flavor-a-distinct-transcription-capability-billing-read-from-the-response-body-and-every-divergence-from-speech-keyed-on-the-endpoint)).

- **`audiocpp_models`** decides both rows from the one `task` of the entry whose `id`
  equals the mapping's application-side model name, in both directions: `asr` writes
  `(transcription, yes)` **and** `(speech, no)`; `tts` or `clon` writes `(speech, yes)`
  **and** `(transcription, no)`; any other non-empty task writes both `no`; and an absent
  task, an unnamed model, an unreachable server, a non-2xx status or an unreadable body
  writes **nothing**, because none of those says a model cannot transcribe and a `no` can
  switch a route off. `audioCppCapabilityRows` projects the verdicts into at most five
  rows (the third, `transcription_streaming`, the fourth, `speech_clone`, and the fifth,
  `speech_streaming`, are described below), each only when stated, so an unanswered axis never suppresses the other. The
  task match ignores case and surrounding whitespace, so an `ASR` the server might one day
  emit does not fall to the `no` default. The same ranking, the same type gate (a
  `server_agent` mapping with an `audio_cpp` spec is **not probed** by the health loop)
  and the same agent-side producer hold: the agent reads an agent-launched child's own
  `/v1/models` and reports both rows under `audiocpp_models` (the speech block above),
  and an operator's manual `transcription: yes` still outranks it.
- **`manual`**, the operator's `transcription: yes`, the enablement path for what the
  probe does not reach. `(transcription, no)` is **reserved** in `reservedManualVerdicts`
  on the same terms as `(speech, no)`: an absent row already refuses a transcription
  request, while a manual `no` is rank 3 and would outrank the probe entitled to
  establish it, forever. `(transcription, yes)` stays writable, as the operator's override
  of the probe. The name is deliberately **not** in `reservedAgentCapabilityNames`: the
  agent reports it (issue #255), and an agent-reported `no` is legitimate.

**Who writes the `transcription_streaming` verdict.** This is not a gate capability — no
endpoint requires it — but a per-mapping verdict in the same vocabulary that decides, up
front, whether the gateway streams a transcription or buffers it
([ADR-065](../09-architecture-decisions.md#adr-065--streaming-transcription-the-gateway-relays-the-sse-for-a-streaming-model-gated-by-a-transcription_streaming-verdict-with-a-retry-buffered-on-500-safety-net-bills-the-streamed-call-from-the-wav-header-and-the-portal-chat-run-streams-the-transcript),
issue #262). It is read from audio.cpp's `/v1/models` **`mode`** field (beside the `task`
the two audio verdicts read), by the **same two producers** and under the same ranking,
type gate and open-vocabulary storage as `transcription`:

- **`audiocpp_models`** writes it from `mode`, **only for an ASR model** (the one axis on
  which streaming is a question): an entry whose `task` is `asr` and whose `mode` is
  `streaming` writes `(transcription_streaming, yes)`, an `asr` entry that is `offline`
  writes `(transcription_streaming, no)`, and a non-ASR task, an absent `mode`, an unnamed
  model, an unreachable server or an unreadable body writes **nothing** (absent = unknown =
  the gateway buffers). The gateway's health loop decodes `mode` for a **static**
  `audio_cpp` application, and the **agent** (0.9.2) decodes it for an agent-launched child
  and reports it under this same source, riding the already-declared
  `capability_source_audiocpp` feature with **no new feature flag** — a PATCH bump on
  issue #258's wire (the speech block above, [ADR-025](../09-architecture-decisions.md#adr-025--agent-capabilities-negotiate-by-named-feature-flags-not-versions)).
  The agent caches once per process generation, so a `mode` change made in audio.cpp's UI
  without a restart goes stale; the relay's retry-buffered-on-500 safety-net covers that.
- **`manual`**, the operator's `transcription_streaming: yes`. `(transcription_streaming,
  no)` is **reserved** in `reservedManualVerdicts` on the same terms as `(transcription,
  no)`: an absent row already means "buffer", so a manual `no` would needlessly outrank the
  `mode` probe entitled to establish streaming, forever. `(transcription_streaming, yes)`
  stays writable, and the name is **not** in `reservedAgentCapabilityNames`, because the
  agent reports it.

**Who writes the `speech_clone` verdict.** Like `transcription_streaming` this is **not** a
gate capability — no endpoint requires it — but a per-mapping verdict in the same vocabulary
that lets the portal chat's speech picker EXCLUDE a voice-clone model, which a text-only
composer cannot give a reference voice ([ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs) (h),
issue #252) **unless it has configured preset voices** ([ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred), issue #301, the voices-cache block at the
end of §2.5): the verdict stays truthful and the picker offers the model on the strength of its cached
voices, not by overriding it. It is read from audio.cpp's `/v1/models` **`task`** field — the same field the
`speech` verdict reads — by the **same two producers** and under the same ranking, type gate
and open-vocabulary storage as `speech`:

- **`audiocpp_models`** writes it from `task`, **only for a speech model** (the one axis on
  which clone-vs-plain is a question): a `clon` entry writes `(speech_clone, yes)`, a `tts`
  entry writes `(speech_clone, no)`, and a non-speech task (`asr`, music), an absent task, an
  unnamed model, an unreachable server or an unreadable body writes **nothing** (absent =
  unknown = the picker still offers it, fail-open). The gateway's health loop decodes it for
  a **static** `audio_cpp` application, and the **agent** (0.10.1, issue #252) for an
  agent-launched child, reporting it under this same source with **no new feature flag** — a
  PATCH bump riding the already-declared `capability_source_audiocpp`, the same shape as the
  `transcription_streaming` row above. It is folded into `ModelDTO.SpeechClone` by
  `speechCloneFlagsByName`, the fail-open OR inverse of the `speech` fold, but it changes no
  route: `speech` stays the authority for `/v1/audio/speech` and the unknown-model redirect,
  so a clone model is still served to a bearer client that can supply a reference voice. Its
  offer-direction twin is `ModelDTO.SpeechCloneVoices` (`speechCloneVoicesByName`, the fail-closed
  AND, also routing nothing), which re-opens a clone model whose every clone mapping has presets.
- **`manual`**, the operator's `speech_clone: yes` — the override to hide a clone model the
  listing has not classified (hidden only until it has cached presets, like a probed one). `(speech_clone, no)` is **reserved** in `reservedManualVerdicts`
  on the same terms as `(transcription_streaming, no)`: an absent row already offers the model
  (fail-open), so a manual `no` would needlessly outrank the `task` probe and permanently
  force-offer a clone model the chat cannot drive. `(speech_clone, yes)` stays writable, and
  the name is **not** in `reservedAgentCapabilityNames`, because the agent reports it.

**Who writes the `speech_streaming` verdict.** `transcription_streaming`'s twin on the
synthesiser's side ([ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives)): not a gate capability — no endpoint
requires it, and a model without it is still a speech candidate — but a per-mapping verdict that
decides, up front, whether the speech handler relays a `stream=true` request as audio.cpp's
stream or answers the buffered one-shot WAV (§3.6 of [API Compatibility &
Inference](compatibility-and-inference.md#36-openai-audio-speech)). It is read from audio.cpp's
`/v1/models` **`mode`** field by the **same two producers**, under the same ranking, type gate and
open-vocabulary storage as `transcription_streaming`:

- **`audiocpp_models`** writes it from `mode`, **only for a speech model** whose `speech`
  verdict is `yes` (a `tts` or `clon` entry): `mode` `streaming` writes `(speech_streaming,
  yes)`, `offline` writes `(speech_streaming, no)`, and a non-speech task (an `asr` model's mode
  is the `transcription_streaming` verdict, never this one), an absent or other `mode`, an
  unnamed model, an unreachable server or an unreadable body writes **nothing** (absent =
  unknown = buffered). The gateway's health loop decodes it for a **static** `audio_cpp`
  application, and the **agent** (0.11.1) for an agent-launched child, reporting it under this
  same source with **no new feature flag** — a PATCH bump riding the already-declared
  `capability_source_audiocpp`, the `transcription_streaming` shape. The agent caches once per
  process generation, so a `mode` change without a restart goes stale, which the relay's
  retry-buffered-on-500 safety-net covers. The same listing read also feeds the speech rate
  benchmark's auto-trigger (a loaded, `speech_streaming: yes` mapping with no cached output byte
  rate that is plain tts or, since [ADR-076](../09-architecture-decisions.md#adr-076--a-configured-preset-clone-streams-in-the-portal-the-speech-benchmark-names-a-cached-preset-voice-both-exclusion-layers-relax-for-a-clone-model-with-presets-only-and-the-output-byte-rate-is-assumed-voice-independent), a clone model with cached presets), see §3.6 item 10 of the same
  document.
- **`manual`**, the operator's `speech_streaming: yes`. `(speech_streaming, no)` is
  **reserved** in `reservedManualVerdicts` on the same terms as `(transcription_streaming, no)`:
  an absent row already means "buffer", so a manual `no` would needlessly outrank the `mode`
  probe entitled to establish streaming, forever. `(speech_streaming, yes)` stays writable, and
  the name is **not** in `reservedAgentCapabilityNames`, because the agent reports it.

A transcription request avoids the vendor-account path for speech's reason: the
capability list. `vendorAccountRoutingEligible` has no `openai_audio` twin of its images
exclusion and declines a capability-carrying request, so the handler always sets
`RequiredCapabilities = ["transcription"]`, and dropping the list would skip the gate
**and** make a transcription routable to a hosted vendor model of the same name.

**A speech request avoids the vendor-account path only because it carries a capability
list.** `vendorAccountRoutingEligible` (`internal/routing/resolver.go`) excludes the
images flavor by name and has no `openai_audio` twin; it declines a capability-carrying
request, and a vendor model is matched by name, never by flavor. The speech handler
therefore always sets `RequiredCapabilities = ["speech"]`, and a test pins both that and
the consequence: dropping the list would skip the gate **and** make a speech request
routable to a hosted vendor model of the same name.

**`image_edit` is the one capability that is DERIVED, not read from a row, and
it is operator-removable.** An edit has no probe — `sd-server` serves
`/v1/images/edits` whenever its loaded model can generate and states no per-model
signal — so the gateway owns the policy
([ADR-057](../09-architecture-decisions.md#adr-057--image-edit-a-derived-image_edit-capability-a-multipart-passthrough-and-the-attached-image-as-the-edit-affordance)).
The rule is one function, `routing.ImpliedImageEdit(rows)`
(`internal/routing/resolver.go`): **`image: yes` and not `image_edit: no`.** So a
mapping that generates can be edited wherever its route declares `openai_images`,
with no row to write; an absent `image_edit` row means *derive from `image`*, not
*unknown* — **the one documented exception to the "absent row refuses" rule above**
([ADR-042](../09-architecture-decisions.md#adr-042--the-images-gate-keys-on-a-required-capability-and-an-absent-verdict-refuses),
amended) — while every other required name is still a literal `yes` row and an
empty row set (a failed read) derives nothing, so it still refuses. An
`image_edit: yes` row is stored but **inert**: it cannot grant what `image` does
not. The one row the name ever carries in earnest is an operator's `no`, set on
the mapping (the mapping form's `image_edit` control: *unknown* = derived, *no* =
opt-out, never *yes*), which removes edit for that mapping while generation of the
same model keeps working — which is why it is its own row: `(image, no)` is
reserved (below) and would also remove generation.

Three readers consume the one function, so the gate and the composer can never
disagree in direction: the **gate** (`capabilityRowsSatisfy`, through which every
satisfaction decision funnels — `filterCapable` at its three sites and the
affinity read of site 4 — so one special case covers routing); the **redirect's
`Capable`** (`capableNames`, §2.2); and the **portal listing's fold**
(`ModelDTO.ImageEdit`). Their invariant is that the composer **never offers what
the gate refuses**, not that they agree exactly: the gate is per-candidate
any-of while the fold ANDs across a model's mappings, so a model on server A
(`image_edit: no`) and server B (derived) is **served** but **advertised false** —
the safe direction, the same asymmetry `image` has. Two consequences are stated
rather than hidden. The derivation is **type-blind**: it keys on the
`openai_images` flavor and an `image: yes` verdict, so a non-`sd-server` upstream
that declares the flavor with a manual `image: yes` (a LiteLLM or custom backend
with no `/v1/images/edits`) is edit-capable too, and the per-mapping
`image_edit: no` is the remedy. And an edit the resolved agent **cannot serve** is
refused by a separate, later check that is not a capability and not a routing
sentinel — the agent must have declared the `multipart_proxy` feature, else 404
`images.edit_unavailable`, decided in the edit relay after the resolve
([API Compatibility & Inference
§3.5](compatibility-and-inference.md#35-openai-images-edits), [Agent-Managed Model
Runtime §7](agent-runtime-manager.md#7-feature-negotiation)).

**Who writes the `decision` verdict.** `decision` (`routing.CapabilityDecision`) is the
capability `POST /v1/systemone` gates on (`RequiredCapabilities = ["decision"]`, [ADR-097](../09-architecture-decisions.md#adr-097--system-one-decisions-a-third-non-text-flavor-a-probe-written-decision-capability-and-a-value-for-value-relay-phase-1-of-373)),
and it has **one** automatic writer, the gateway's own System One probe
(`probeSystemOne`, `cmd/gateway/app_health.go`, source `systemone_probe`, rank 1 like every
probe), beside an operator's `manual` `yes`, which outranks it and which the probe never
overwrites; the probe alone can state a `no`. The probe asks the model one tiny
decision and states **yes** for a 2xx answer carrying an `answers.probe` object, **no** for a
404 or a 501, and nothing for everything else (a timeout, a 400, a 503 while the model loads,
and a 404 that is the agent router's own `runtime.*` envelope), which it retries after a five-minute back-off
(doubling up to an hour for a 400, 405 or 422 refusal).
An absent row refuses, as for every capability but `image_edit`: a model nobody has probed
serves no decision. The probe, its cadence and its auth are in [API Compatibility & Inference §3.9](compatibility-and-inference.md#39-system-one-decisions).

- **Two lists keep the writer unique.** `(decision, no)` is in `reservedManualVerdicts`
  (a manual `no` would outrank the probe forever; the `yes` direction stays an operator's
  override), and `decision` is in `reservedAgentCapabilityNames`: nothing an agent observes
  produces it, and a buggy agent's `{decision, no}` at rank 1 would otherwise shadow the
  probe. The portal folds the verdict into `ModelDTO.Decision`.
- **The capability list decides the vendor-account path** (as for speech and transcription); the
  handler always sets it, and dropping it would also skip the gate. Phase 4 ([ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373)) gives the
  decision endpoints the one exception, below; the original list here, `["decision"]`, is now the
  derived `["any_decision"]` for `/v1/systemone` too.

**`decision_openai` and the derived `any_decision`** ([ADR-098](../09-architecture-decisions.md#adr-098--openai-decisions-a-request-flavor-decision-modes-a-probe-written-decision_openai-capability-and-a-system-one-translator-phase-2-of-373)).
`decision_openai` (`routing.CapabilityDecisionOpenAI`) says the upstream answers OpenAI's
`/v1/decisions` **natively**, so a request may be passed through instead of translated to
System One. It is **orthogonal** to `decision` (System One): a model can answer either,
both or neither. Its one automatic writer is the
gateway's OpenAI Decisions probe (source `decisions_probe`, `routing.CapabilitySourceDecisionsProbe`,
rank 1 like `systemone_probe`), which asks only an external `vllm` application and a
`server_agent` mapping whose runtime spec type is `vllm` or `custom` (never `vllm_sr`, whose `/v1/decisions` is the System One alias and which only translates), with separate
settled and back-off state (a probe settling does not suppress the other, [API Compatibility &
Inference §3.10](compatibility-and-inference.md#310-openai-decisions) item 10). The two lists keep the writer unique exactly as for
`decision`: `(decision_openai, no)` is in `reservedManualVerdicts` (an operator's `yes` stays an
override that outranks the probe), and the name is in `reservedAgentCapabilityNames`. The
portal folds the verdict into `ModelDTO.DecisionOpenAI` (`decision_openai`, the same AND
over a name's offering mappings as `decision`).

`any_decision` (`routing.CapabilityAnyDecision`) is a **derived requirement, never a row
name**, handled in `capabilityRowsSatisfy` the way `image_edit` is: it holds when the
mapping has `(decision, yes)` **or** `(decision_openai, yes)`. The `decision_openai` half
counts only on a kind that can take a passthrough (`routing.DecisionsPassthroughCapableKind`):
`filterCapable` and the session-pin check judge the rows for the candidate's application type
(`capabilityRowsForKind` drops the verdict for `llama_cpp`, `vllm_sr` and `strata`), so a candidate the
route would refuse after the resolve is never selected. A `server_agent` candidate's spec type
is not known before the resolve, so for it only the post-resolve refusal applies. `POST /v1/decisions` sets
`RequiredCapabilities = ["any_decision"]`, so the one gate funnel (`filterCapable`, the
session-pin check and the server-override filter alike) admits a mapping that can serve
either route and refuses the rest `404 routing.model_not_capable`. **`/v1/systemone` sets the same list**
([ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373)); it is satisfied by either verdict because the System One route may be a translate to an
upstream that only answers `/v1/decisions` (see *The System One route* below; `routing.EffectiveSystemOneRoute`).
**For an ordinary application the gate is route-aware** ([ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373)): its mode is the
application's own, so `filterCapable` asks `candidateCapable`, which the session-pin check
(`affinityCapabilityVerdict`), the server-override filter and the group walk (`memberPool`) share, for the route as well:
`routing.EffectiveSystemOneRoute` over the application's `systemone_mode` on `/v1/systemone` (the coarse `decisions`
flavor), `routing.EffectiveDecisionsRoute` over its `decisions_mode` on `/v1/decisions` (`openai_decisions`), each over
the candidate's verdict rows as `capabilityRowsForKind` leaves them (`decisionRouteServes`). A mapping the route would
refuse after the resolve is not a candidate: an application with the `systemone_mode: passthrough` migration 107 stored
on every existing row and only a `decision_openai` verdict gives way to a sibling with `decision: yes`, as Phase 1's
`[decision]` gate made it, and a forced `decisions_mode: passthrough` without `decision_openai` gives way to an `auto`
sibling. A name none of whose candidates has a route is `404 routing.model_not_capable`. **An `emulate` endpoint mode needs no
verdict but the token's opt-in** ([ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380) part 2): for a decision request whose candidate's effective mode for the
endpoint is `emulate`, `candidateCapable(app, fields, rows, required, fineFlavor, emulationAllowed)` answers `emulationAllowed`
(`token.DecisionsEmulation`, threaded through `filterCapable`, `resolveServerOverride`, `memberPool` and
`affinityCapabilityVerdict`) **and** `routing.DecisionEmulationCapableKind(fields.kind)` **and** the rows satisfying every required
capability except `any_decision` (`withoutAnyDecision`); the verdicts play no part. A token without the opt-in never gets such a
candidate, so a native sibling of the name serves it. `fields` (`decisionFields`: the effective kind and the two decision modes) come
from the application, except for a `server_agent` candidate of a decision request, whose runtime spec is read here
(`decisionFieldsFor`, `store.RuntimeSpecByMapping`, through `EffectiveFields`; without a spec the kind is `server_agent`, which cannot
emulate). That is one keyed read per `server_agent` candidate on `/v1/systemone` and `/v1/decisions` only, and a failing read refuses
(the funnel returns the error; the session pin counts as not satisfied). **For any other spec mode a `server_agent` candidate
keeps the plain `any_decision` check**: `decisionRouteServes` still answers true for it, so
the post-resolve step (`settleDecisionRoute`) refuses a forced spec mode whose verdict is missing with the same
`404 routing.model_not_capable` and **does not re-select another candidate**. Two `server_agent` applications serving
one model name with a forced spec mode that lacks its verdict on one of them therefore answer intermittently: an
operator configuration issue (use the same mode on both, or `auto`). An operator who tries to write
a `manual` row named `any_decision` is refused `mapping.capability_reserved`. The unknown-model redirect's
`ModelOffering.Capable` has the matching fold (`anyDecisionFlagsByName`: every mapping of a
name has either verdict, passes the decisions flavor half, and has a route for the endpoint asked, `routing.DecisionRouteExists`, the rule `decisionRouteServes` shares:
an ordinary mapping is judged by its own modes, a `server_agent` mapping by its runtime spec's effective kind and modes, and an `emulate` mode
needs no verdict but the token's opt-in and a capable kind; vendor candidates are unchanged, §3.9 item 11 of compatibility and inference); it and `ModelDTO.DecisionOpenAI`
count `decision_openai` only on a capable effective kind (the spec type of a `server_agent`
mapping with a spec, else the application type).

**The vendor exception: `[any_decision]` is the one list the vendor-account path admits**
([ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373)). `vendorAccountRoutingEligible` calls `vendorCapabilitiesEligible`: a request with no capability
list is eligible unless it is on the decisions flavor (a decision endpoint always carries its list, so one
without it is declined), and a request with a list is eligible only when it is a decision request
(`isVendorDecisionRequest`: the decisions flavor and exactly `[any_decision]`). Every other list (`image`,
`image_edit`, `speech`, `transcription`, `decision`, ...) still keeps the request on the self-hosted path. For a
decision request `vendorAccountServes` passes only an **OpenAI api-key** account (before any model row is read), and
`vendorAccountModelTarget` builds a target only for a **decision model** (`routing.IsVendorDecisionModel`: that
account type and an upstream id in the fixed `routing.IsOpenAIDecisionModel` allowlist, today `gpt-6-luna`), with
`decisions` added to its flavors, `DecisionsMode` `passthrough`, `SystemOneMode` `translate` and
`Target.VendorDecisionModel` set. Everything else in the vendor branch is unchanged: the active-account check, §11
per-token access and prefixes, the subscription switch, and `vendor_account_routing_mode` precedence ([External Vendor
Accounts §4.2](external-vendor-accounts.md#42-openai)). A vendor target has no mapping, so the post-resolve route step reads its verdicts from the mark
(`decision: no`, `decision_openai: yes`) instead of the store, and the pre-resolve capability gate, which filters
self-hosted mappings, is not applied to it.

**The System One route** (`routing.EffectiveSystemOneRoute(kind, mode, decision, decisionOpenAI)`, [ADR-100](../09-architecture-decisions.md#adr-100--openai-vendor-decisions-the-decisions-api-on-api-key-accounts-a-system-one-translate-route-and-systemone_mode-auto-and-translate-phase-4-of-373)), the
twin of `EffectiveDecisionsRoute`, settled after the resolve: `disabled` is disabled; `passthrough` needs `decision`;
`translate` needs `decision_openai` on a `DecisionsPassthroughCapableKind`; `emulate` is `emulate` on a
`DecisionEmulationCapableKind`, whatever the verdicts (the token gate is the caller's, above); `auto` passes through when `decision` is
yes, else translates when `decision_openai` is yes on a capable kind, else there is no route
(`404 routing.model_not_capable`). For a kind that is not capable, `decision_openai` is ignored. For an ordinary
application the candidate filter has applied the route already (above); for a `server_agent` target the check does not
re-select another candidate, as for `/v1/decisions`. Every listing surface judges by this route: the portal's per-model
`decision` fold (`decisionFlagsByName`: a route exists, is not disabled, and the flavors and mode serve System One),
`GET /v1/systemone/models`, the unknown-model redirect and the mapping DTO's `systemone_route`.

**The reserved-list decisions** are not symmetric. `reservedAgentCapabilityNames`
(`internal/gateway/agent_ingest.go`, the names an agent's open verdict list may
not carry — its criterion is names this codebase reasons about that no agent probe
can observe) **gains `image_edit`**: nothing an agent observes produces it, and
without the entry a buggy or hostile agent could report `{image_edit, no}` at rank
1 and silently disable edit, re-overwriting the operator's reset on every sample.
That is the **opposite** of ADR-042 (f)'s rule for `image`, which stays *off* the
list because a legitimate agent writer exists for it.
`reservedManualVerdicts` (`internal/portal/service_applications.go`, the
`(capability, verdict)` pairs an *operator* may not state) is **unchanged**: the
vocabulary is open, so `(image_edit, no)` is already writable — and adding it would
forbid the very opt-out above — while `(image, no)` stays reserved for the reason
the `image` verdict section gives. Only the list's doc comment grew, and a test
pins the non-change. The two lists still must not be kept in step.

**Four places apply it**, three of them ordinary candidate filters and one a
deviation:

| # | Site | Behavior when the gate empties the pool |
|---|---|---|
| 1 | `Resolve`'s fresh-candidate path, right after `filterProvisioned`/`filterServesEndpoint` | `ErrModelNotCapable` (404, §8) — checked **before** the general empty-pool case, conditioned on a non-empty required list (so a chat request falls through to `ErrNoModelRoute` exactly as before) **and** on the pool having been non-empty when the filter ran (see below) |
| 2 | `resolveServerOverride` | `ErrServerOverrideModelUnavailable` (404) — the override's own existing sentinel, shared with "that server does not offer the model at all"; a forced server whose mapping does not carry the verdict is not a usable target either |
| 3 | `eligibleCandidates` (every group-member read: `selectMember` **and** `orderMembersBySpeed`) | the member reads as `memberNoMapping`, and the group walk continues to the next member |
| 4 | `resolveAffinity` (the pinned mapping) | the pin is **skipped**, not deleted, and resolution falls through to the fresh path |

**Site 1's sentinel is conditioned on the pool having been non-empty, and that
condition is what makes the sentinel's own claim true.** `filterCapable`
early-returns on empty input, so an unconditional "empty after the filter" check
is not a statement about capability at all: an unknown model, a provisioning
denial and an application that does not serve the endpoint all reach it with an
empty pool, and each would be answered *"the requested model is not capable of
this endpoint"* — false about a model that does not exist, and false about a
mapping that may carry `image: yes`. It would also leave `ErrNoModelRoute`
unreachable on this path for every capability-carrying request, collapsing the
one distinction the sentinel exists to draw. `Resolve` therefore measures the
pool immediately before the filter and raises the sentinel only when candidates
existed and the capability filter is what emptied it. That measurement is taken
**after** `filterProvisioned`/`filterServesEndpoint` deliberately, so a
provisioning denial reads `ErrNoModelRoute` — the same no-leak answer (a 404
indistinguishable from an unknown model) the rest of the pipeline gives it.

Site 3 deliberately does **not** raise `ErrModelNotCapable`: returning an error
from inside `eligibleCandidates` would abort the failover walk at the first
incapable member, so a group whose *second* member can serve images would fail
outright. The gate therefore runs there before `live` is taken, which also
keeps an emptied member on the no-leak side of the
`memberNoMapping`/`memberUnavailable` split, matching the provisioning gate
above it. The residual — an image request to an **all-chat group** answers 404
`routing.no_model_route`, honest about not being an outage but indistinguishable
from a typo'd model name — is recorded in
[Risks & Technical Debt §11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances).

**Two further callers of `ActiveMappingsForModel` are deliberately NOT gated**,
and for the same reason: neither routes a request, so neither has a
required-capability list to gate on. `ScoreModelServers`
(`internal/routing/score_servers.go`) is the read-only portal ordering path —
gating it would silently empty an operator's server list. The model warmer
(`internal/gateway/model_warmer.go`) pre-loads a model by trying the two text
flavors in turn, and it is endpoint-agnostic by definition. It leaves
`openai_images`, `openai_audio` and `decisions` out on purpose, because its warm call is a chat
prompt, and for the same reason it drops a candidate whose effective flavors serve
only images, only audio or only decisions — an agent-launched child whose spec lists only
`openai_images` (or `openai_audio`), which candidacy still admits under a parent that
declares `openai` — so an images-only or audio-only model is never warmed. That makes five production callers of `ActiveMappingsForModel` in
total: sites 1–3 of the table above, plus these two. Site 4 is not one of them —
`resolveAffinity` reads its pinned mapping through `MappingsByApplication`, which
is why it needs a gate of its own at all.

**Site 4 deviates from `resolveAffinity`'s own conventions in two ways, both
deliberate.** That branch has no candidate filter at all — its mapping comes
from `MappingsByApplication`, which joins no capability rows — so the gate
reads the verdicts off the keyed `MappingCapabilities` call the branch already
makes for `LiveProgressSupport`, costing no extra store round trip. But:

1. **A read error is "not satisfied" here, where live progress degrades to
   `""`.** The live-progress read is advisory: failing open costs one
   annotation. This gate failing open would route an image request to a chat
   model for the whole of `AffinityTTLSeconds`.
2. **The refusal is NON-DESTRUCTIVE.** It returns "no pin" and lets the caller
   fall through to fresh selection. Every *other* rejection in that function
   deletes the affinity row — and that would be wrong here, for the reason
   §4 gives: under a key shared with another endpoint, a refusal says nothing
   about the pin.

The gate is placed **before** the pin's `LastUsedAt`/`UpdatedAt` refresh, so a
refused request never touches the row at all. That ordering does not make the
refresh unreachable for capability-carrying requests: a pin that *does* satisfy
the gate refreshes exactly as a chat request's would, which is safe because the
refresh rewrites the row it just read with only those two timestamps advanced —
`ApplicationID`/`ServerID`/`ExpiresAt` unchanged, and `LastUsedAt` is never
read for a routing decision anywhere in the backend. That is why the refresh is
not one of the two guarded writes in §4.

### 2.4 Generated Claude model aliases

A token with the `claude_model_aliases` setting is offered each eligible local
model or group under a neutral `anthropic-local-<hash>` id, and a request that
names such an id reaches the real target. This section is the **routing** side:
which names are eligible, and where resolution sits in the chain of §2.1. The
alias id, its hash and filter-safe fallback, the collision policy and the
discovery metadata are [API Compatibility & Inference
§9.1](compatibility-and-inference.md#91-generated-claude-model-aliases); the
setting itself is a plain per-token boolean, default off, documented with the
other token fields in [Security, Authentication & Authorization
§4](security-auth-rbac.md#4-bearer-api-tokens).

**One derivation feeds both discovery and resolution**
(`internal/portal/claude_aliases.go`), so a listed alias and a resolvable alias
cannot disagree. It starts from the token's **alias-free listing**: the per-name
flavor map after the group overlay and the `model_settings` suppression but
**before** any alias of either kind, so it holds only real model and group
identities that are offered to this token. Generated aliases are therefore never
derived from a manual override alias or from another generated alias. A name in
that listing gets an alias when every one of these holds:

- **It is local.** The listing is composed only of mapping views — an AI
  server's application, which can only be one of the on-prem application types —
  and of the model groups over them. A vendor-account model, an Anthropic
  account's included, is no mapping view and never appears in it. Locality
  follows from that composition, never from a display label.
- **It serves the Anthropic Messages flow, natively or through the translate
  path.** `anthropic` is among its flavors, which already is
  `routing.MappingServesAPIFlavor` (§2.2): the application declares the flavor,
  the effective flavors list it and the effective messages mode is not
  `disabled`; a group holds the union over its offerable members. That one test
  drops an images-only name, an `openai`-only name and a Messages-disabled name.
- **It is offered to this token.** A name hidden or locked by `model_settings`
  is already out of the listing, so it gets no alias — also when it is only a
  member of a listed group, whose own alias stays and whose row names the group
  alone. A group that is hidden, locked or has no offerable member is out too.
- **No manual rule governs it.** A name a `model_override_map` row is keyed on,
  or one a row hides with `hide_target`, gets no alias: an alias onto the
  unrewritten model would disagree with the rule, and an alias's
  `original_model_id` would reveal a target the rule keeps out of this token's
  discovery on purpose.
- **No vendor account of the token also serves the name.** Under `vendor_first`
  a vendor account is tried before the self-hosted route, so an alias onto a name
  the vendor serves would dispatch to the vendor model. The exclusion does not
  look at the vendor mode, so it also applies under `fallback_only`, where the
  name would resolve locally: the mode is runtime-configurable and could flip
  between discovery and a later resolution, and dropping the alias is the safe
  direction.

**It fails closed.** When the group and visibility overlay cannot be loaded,
the listing fails open (no groups, no hidden or locked suppression) so it never
blanks, but the derivation does not: it cannot tell a hidden model from a shown
one, and an alias would reveal what the operator hid. A vendor account or
model read error closes it too: a failure to read the principal's own
accounts (the one error `VendorAccountsForRouting` reports) or an unreadable account
(`VendorAccountModels`) leaves the vendor set incomplete, and the
vendor-shadow exclusion above needs the complete set, so no aliases are derived
until the read recovers. The vendor *listing* overlay stays fail-open: it folds
in whatever set was read (none or a partial one), so the real model listing
still renders. The `vendor_accounts_enabled` master-flag read is the exception
to that closure and stays fail-open, in parity with the resolver: a flag that
cannot be read reads as off, which is "no vendor access", not an incomplete
set. On the resolution side a store error likewise yields no aliases. A token
without the setting derives nothing, and neither does the token-less portal
session principal.

**Precedence.** Step 2 of §2.1 is one function, `resolveModelOverride`
(`internal/gateway/inference_handlers.go`), and its order is:

1. an explicit `model_override_map` row for the requested id, with a non-blank
   target;
2. a **generated alias**, only for a token with the setting;
3. the catch-all `model_override`;
4. the requested name unchanged, which the unknown-model redirect then judges as
   before.

- **A manual rule always wins.** A row keyed on the alias id beats the alias, and
  the derivation skips such an id, so no generated metadata claims a different
  target.
- **Single resolution, no alias-of-alias.** The alias is looked up once, by the
  *requested* id, and its result — a real gateway id — is returned as it is:
  neither a rule nor the catch-all is applied to it afterwards, and the targets
  come from the alias-free listing, so an alias can never chain into another
  name.
- **A resolvable alias is exactly an offered one.** The gateway reaches the
  derivation through `Service.ClaudeAliasTarget` (a `portal.API` method), which
  answers from the same derivation the listings use. An alias a manual rule owns,
  a real name, an ambiguous one, or one whose target is hidden, locked or no
  longer Messages-capable does not resolve.
- **Every gate judges the target.** `inferencePreflight` resolves the alias
  before any gate, so the service-token allowlist, locked models, the server
  override, resource-group provisioning, the capability checks, the principal's
  rate, quota and budget limits and the unknown-model redirect all see the
  **effective** name. `RequestedModel` keeps the alias the client sent, so the
  usage event records both, as it does for a manual override. As everywhere, the
  allowlist restricts invocation, not discovery (§2.2).
- **Disabling is immediate and total.** Switching the setting off removes the
  generated rows and the generated resolution together, while the manual rules
  stay as they were. A disabled, removed or stale alias then follows the existing
  unknown-model behavior — it fails like any other unknown name, or is redirected
  when the token opted in — with no secret fallback and no reuse of the alias for
  another model.
- **Another token gains nothing.** An alias id is a pure function of the gateway
  id, so a second token can compute it, but the alias map is derived from the
  *calling* token's own offered listing: for a model that token is not offered,
  the alias does not exist.

**Cost.** A token without the setting pays one boolean test and no store work.
An opted-in token pays for a derivation only when the requested id starts with
`anthropic-local-` (every ordinary model name returns before deriving anything),
and then, uncached, one mapping traversal, one group-overlay load, one
runtime-spec read per `server_agent` application and the vendor-model read —
the profile of `ModelOfferingFor` (§2.1).

Per-model reasoning levels also look at the **resolved** target but add no name
and change no routing: after resolution `applyReasoningPolicy` asks whether the
target's effective kind (`Target.Provider`, or `Target.LiveProgressSpecType` for
a `server_agent` application) is `llama_cpp`, `vllm`, `llama_swap` or `strata`,
reads the routed mapping's reasoning row (`Target.RouteID`; a Strata mapping
without one has the built-in Strata levels) and maps the requested effort onto
its levels, or applies the row's default when none is requested. A
re-resolve (a gone agent instance re-selected onto another mapping) resolves the
effort afresh from the client's request against the new mapping; there is no
token switch ([API Compatibility &
Inference §9.2](compatibility-and-inference.md#92-per-model-reasoning-levels)).

### 2.5 The voice filter (speech only, fail-open)

A speech request that names a `voice` is steered toward a server that has it
([ADR-067](../09-architecture-decisions.md#adr-067--a-persistent-per-mapping-cache-first-used-for-tts-voices-fetched-while-the-model-is-loaded-change-detected-and-read-by-a-picker-and-a-fail-open-routing-filter),
issue #251). It is a **preference, not a gate**, and that is the whole design: the
opposite of the capability gate (§2.3), which **fails closed**. The voice is carried
on its own field, `inference.Request.RequiredVoice`, not as a capability name,
precisely so that it cannot inherit that posture: a request whose voice the gateway has
never heard of, a mapping whose cache was never filled, or a cache that cannot be read
must all route exactly as they did before voices were routable. The speech handler
sniffs the field from the raw body (`sniffSpeechVoice`: a non-blank JSON string, exactly
as sent and **not trimmed**, because the body reaches the upstream byte for byte and
`" alba"` is a different voice from `"alba"`; anything else, an object-valued `voice`
included, is "no voice named"), and every other endpoint leaves it empty.

**The rule** (`voiceScopeFor`, `internal/routing/voice_filter.go`) — **unknown is not
absent**: each candidate is classified from its cached voices row. A candidate is
*known-present* when the voice is in its cached list, *known-absent* when it has a cached
list that does **not** contain it (a cached-empty list included), and of **unknown** voice
status when a plain tts mapping has **no** cached voices row at all (or a classified mapping's row cannot be
decoded; a clone with no row is not classified, below). The filter
**excludes only the known-absent candidates**; known-present and unknown ones stay
selectable (fail open), so a healthy same-model sibling that was never voice-cached keeps
serving. **When no candidate is known-absent — and also when EVERY candidate is
known-absent — nothing is filtered** and the request is routed as without a voice (in the
all-known-absent case nothing is known to offer the voice, so the upstream, not the gateway,
decides; only a MIX of a known-absent candidate and an eligible one restricts routing).
A voice is *in its cached list* on an **exact** match in the mapping's cached voices
(`model_mapping_cache`, type `voices`) **and** a mapping that is a speech model *now* (the capability verdicts read
here are the current ones, so a list that outlived a flip to a non-speech model is not a known voice either).

**Which mappings are classified** ([ADR-077](../09-architecture-decisions.md#adr-077--the-routing-voice-filter-consults-a-clone-models-cached-voices-a-named-voice-is-classified-over-plain-tts-mappings-and-over-clone-models-that-have-a-voices-row-while-a-clone-with-no-row-stays-unclassified), issue #305). The voice is classified over a **plain tts** mapping
(`routing.CapabilityRowsPlainTTS`: `(speech, yes)` and not `(speech_clone, yes)`, whatever its cache state) **and**
over a **clone model that has a voices row** (`hasVoicesRow`: its voices were listed at least once, as a preset list
or a confirmed-empty `[]`). `voiceScopeFor` derives the pool's speech mappings from the verdicts (`speechMappingIDs`,
`routing.CapabilityRowsSpeech`), reads their voices cache in the one bulk read, keeps the classified ones
(`voiceClassifiedIDs`) and runs the same `voiceListsEligible` over both kinds. So for an **offered** name that mixes a
plain tts mapping and a preset clone, a named voice routes to the mapping whose cached list names it (a clone-only
voice to the clone, a plain-only voice to the plain mapping) and **away from a clone whose list lacks it when an
eligible candidate remains**: a preset clone without the voice and a reference-only clone (cached `[]`) are
known-absent, and such a clone never rescues a `voice_unavailable`. The filter classified plain tts only before
[ADR-077](../09-architecture-decisions.md#adr-077--the-routing-voice-filter-consults-a-clone-models-cached-voices-a-named-voice-is-classified-over-plain-tts-mappings-and-over-clone-models-that-have-a-voices-row-while-a-clone-with-no-row-stays-unclassified), which [ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred) owned as a known limitation (a plain-only voice left nothing known-absent and a clone-only voice
left every plain candidate known-absent, so both routed unfiltered and the upstream answered a 500); that
misroute is resolved.

**A clone with no voices row is not classified, on purpose.** A clone model that was never voice-listed (a cold
agent-launched child, an older agent, a failed listing) is skipped: neither allowed nor counted known-absent, so it is
**dropped from a pool the voice narrowed and kept whenever the filter fails open**, exactly as every clone mapping was
before the filter consulted clone voices. Treating it as *unknown and kept* (what a plain tts mapping with no row
gets) would newly keep a cold clone in a narrowed pool, where it could win routing and answer a 500 for a voice it
does not serve, so only clones that carry voice data join the classified set. **What remains is the base ADR-067
free-text-voice risk, not the mixed-name misroute:** a voice that no classified candidate's cache lists leaves every
classified candidate known-absent, so the filter stands aside and the upstream decides; and a never-listed clone is
unclassified, so a fail-open request can still land on it (an offered name does not contain one in the steady state,
because the offer fold below, a fail-closed AND, requires presets on file; a direct API call on a hidden name can
reach it). A request that
names **no** voice is never filtered, and it is that fold, not this filter, that keeps it off a reference-only clone.
The staleness is bounded as ADR-067 accepts for plain tts: a clone whose configuration changed while it was unloaded
is classified by its last list until the next loaded tick rewrites it
([Risks §11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)).

**Presence of the
scope-`""` row** — not a non-empty decoded list — is what separates *known* from
*unknown*, because an empty or null payload decodes the same as no row at all. For a single model
the filter runs in `resolveStandard` on the pool the capability gate left, **after** the
two empty-pool sentinels (so `ErrNoModelRoute` and `ErrModelNotCapable` are untouched)
and **before** the admission parameters (so a request queues on the voice's servers, not
on servers it cannot use). A request that names no voice reads nothing and is
byte-identical to before.

**Groups need a pre-pass, computed once over the flattened pool** (`groupVoiceScope`).
`eligibleCandidates` and `selectMember` see one member's candidates at a time, so a
per-member rule ("restrict this member if one of *its* candidates lists the voice")
leaves a member without the voice fully eligible, and priority or speed order can then
pick it ahead of the member that has it: such a filter never narrows a group. Instead,
before any member is visited, `resolveGroup` flattens the group (each distinct member's
`memberPool`, the one definition of "could serve this request" that the walk and the
speed ordering share: store read, provisioning, endpoint-mode refinement, capability
gate) and asks `voiceScopeFor` over the whole set, which answers both halves at once: "is
any candidate **anywhere in the group** known-absent for the voice" (the narrowing switch)
and the allowed mapping set (known-present **plus** unknown). The result is threaded through
`eligibleCandidates`, `selectMember`, `orderMembersBySpeed`, `firstAvailable` and
`climbTarget` (and so the pin check). A group's offered voices are therefore the **union**
across its member mappings (what the voices endpoints list for it), and a chosen voice
drops only the members known-absent for it (keeping known-present and unknown ones) before
the ordinary group dispatch scores them.

**The voice scope is carried OUTSIDE `GroupPolicy`, so the relaxation ladder cannot
relax it.** The ladder (§5) only ever rewrites the policy: it drops `loaded_only`, then
the speed floor, when nothing satisfies them. Those are preferences that give way. A voice
the group is *known* to offer on some members is a requirement, and serving it from a
member without it would be a wrong answer, not a degraded one, so it lives on
`groupResolve.voice`, set once and read by every attempt.

**Two exemptions.** A **server override** (`resolveServerOverride`) names one server, so
there is nothing for the voice to choose between and it does not veto the override. A
**sticky pin** is not taken for a voiced single-model request (`resolveStandard` skips
`resolveAffinity` when `RequiredVoice` is set, because the pin was chosen without regard to
the voice and following it would bypass the filter; no such pin can exist today, since
both pin writers are guarded on the capability list and a speech request always carries
one, so this changes no path that is reachable now and keeps the contract should the guard
ever be lifted). A **group's** pin goes through the voice-restricted `selectMember`, so it
can only hold a member the voice allows.

**`ErrVoiceUnavailable` (503 `routing.voice_unavailable`) fires exactly when the voice
narrowed the pool and no remaining eligible host is usable.** `voiceScope.narrowed` records
that the voice excluded at least one candidate **known** (from its cached row) to lack it
**while at least one eligible candidate (known-present or unknown) remained**; a candidate
of unknown/uncached status never narrows, and an all-known-absent request produces no scope
at all (fail open), so it cannot reach this error. When the walk then ends in
`ErrNoHealthyHost` (unreachable, unhealthy or busy), `refine` turns it into
`ErrVoiceUnavailable`. The generic code says the model has no host, which is false
when other servers of the same model are healthy and are known only to lack the voice, and
a client that cannot tell the two apart can act on neither (retry shortly versus choose
another voice). Every other error, and the same error for a voice that narrowed nothing —
no candidate is known to lack it, or **every** candidate is known-absent (routed unfiltered,
the upstream decides) — passes through untouched. Both resolution paths use it: the standard
path at its no-healthy-host exit, and the group path on the last attempt of the ladder.

**The cache read and the verdict read fail differently, on purpose.** The pre-pass makes
exactly two bulk reads, and none at all for a request that names no voice. An unreadable
**voices cache** (`ModelMappingCacheForMappings`) **fails open**: it logs a Warn and
returns no scope, so the request routes as if no voice were named. The cache exists only
for this preference, so when it cannot be read there is simply no voice information, which
is the "every candidate is of unknown status" case (nothing narrows), and a cache-table
hiccup must not turn an otherwise-working speech request into a failure. A failing
capability **verdict** read (`MappingCapabilitiesForMappings`) is **returned**, like the
capability gate it belongs to: it reads the very rows `filterCapable` has just read and
refused on, so the posture stays that of the gate. An undecodable cache row is a third,
local case: that mapping is treated as **unknown** voice status and **kept eligible**
(Warn, "treated as unknown voice status, kept eligible"), and the rest of the pool is
unaffected.

**Who writes the voices cache, and who reads it** ([ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred), issue #301). The
`voices` row (`model_mapping_cache`, scope `""`, a canonical JSON array of names) has one writer path and
five readers (the routing filter above, and the four below), and since #301 it holds a **clone model's** list too:

- **Writers.** `fetchAndCacheVoices` → `writeVoicesCache`, reached from the static `audio_cpp` pass
  (`cacheAudioCppVoices`, gated by `audioCppVoicesWanted`: the listing says the model is *loaded* and
  `(speech, yes)`) and from the agent-child pass (`probeAgentVoices`, gated by `agentVoiceProbeSpec`:
  running, an audio.cpp spec, observed loaded, and `routing.CapabilityRowsSpeech`). **A clone model is
  fetched like any other speech model**: audio.cpp's listing does not look at the task, so a clone model
  with configured `voice_presets` caches its preset names, and a reference-only one caches an **empty**
  list (the listing is requested every tick while the model is loaded and not backed off, as for a plain tts
  mapping; only the write is change-only, so that empty list is written once), which is the "no presets" signal. The
  gate is shared with the speech-language step (§2.6), which therefore runs for a clone model too. The
  speech-rate benchmark's gates (`audioCppSpeechRateWanted`, `agentSpeechRateWanted`) excluded a clone
  model at first and admit one **with cached presets** since [ADR-076](../09-architecture-decisions.md#adr-076--a-configured-preset-clone-streams-in-the-portal-the-speech-benchmark-names-a-cached-preset-voice-both-exclusion-layers-relax-for-a-clone-model-with-presets-only-and-the-output-byte-rate-is-assumed-voice-independent), issue #306: they read this very
  cache (`routing.FirstPresetVoice`, the first bytewise-sorted non-blank name, `""` when there is none), and only
  for a loaded, streaming clone verdict, so the benchmark and the loop's trigger agree on which mappings have
  presets and a plain model pays no extra read. A reference-only clone (an empty list) stays out.
- **The offerable predicate** (`routing.CapabilityRowsOfferableTTS(rows, hasNonEmptyVoices)`): `(speech,
  yes)` and either **not** `(speech_clone, yes)` or the mapping's cached list has at least one name.
  `CapabilityRowsPlainTTS` is unchanged and is the plain-tts arm of the voice filter above (the filter also
  classifies a clone model that has a voices row since [ADR-077](../09-architecture-decisions.md#adr-077--the-routing-voice-filter-consults-a-clone-models-cached-voices-a-named-voice-is-classified-over-plain-tts-mappings-and-over-clone-models-that-have-a-voices-row-while-a-clone-with-no-row-stays-unclassified), so it no longer decides the filter alone):
  since ADR-076 the speech benchmark and its health-loop trigger decide by the offerable predicate
  (`CapabilityRowsOfferableTTS(rows, FirstPresetVoice(cache) != "")` and, for the trigger, `speech_streaming: yes`).
- **Reader 1, the voice picker and the public listing** (`cachedVoicesForMappings`, behind
  `GET /api/portal/model-voices` and `GET /v1/audio/voices`): it reads the voices of every speech
  mapping and includes a clone mapping's list only when non-empty (an absent, empty or undecodable row
  contributes nothing), so both routes now surface a preset clone's voice names.
- **Reader 2, the chat model list** (`ModelDTO.speech_clone_voices`, `speechCloneVoicesByName`): one
  batch read of the voices cache beside the capability batch, folded as a **fail-closed AND** over a
  name's clone-audio mappings (a mapping is unsafe when it is `(speech_clone, yes)`, would serve audio and
  has no cached names), AND-ed across a group's offerable members (`groupCapabilityFlags`, not the OR
  twin used for the hide axis) and inherited by an alias. The portal offers a speech model when
  `speech && (!speech_clone || speech_clone_voices)`, so a name that mixes a preset clone and a
  reference-only clone, or a plain tts and a reference-only clone, stays hidden (a send could route to
  the reference-only mapping), while a preset clone, and a plain tts with a preset clone, are offered. A
  failed voices read leaves every clone model hidden.
- **Reader 3, the language gate** (`portalSpeechLanguage`, §2.6): the candidate set is the **offerable**
  one, `portalOfferableSpeechMappings` (portal-visible mappings satisfying the predicate, one batch read of
  the voices cache).
- **Reader 4, the stream gate** (`portalSpeechStreamRate`): the candidate set is the same **offerable**
  one, `portalOfferableSpeechMappings`, on purpose. A preset clone has a cached byte rate since [ADR-076](../09-architecture-decisions.md#adr-076--a-configured-preset-clone-streams-in-the-portal-the-speech-benchmark-names-a-cached-preset-voice-both-exclusion-layers-relax-for-a-clone-model-with-presets-only-and-the-output-byte-rate-is-assumed-voice-independent): the benchmark synthesizes it
  with its first cached preset and the one rate it learns is assumed the same for every preset
  ([Risks §11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)). Until that rate exists (the
  model is not benchmarked yet, or is not mono 16-bit PCM), or for a reference-only clone, which is never
  benchmarked, a reachable clone **closes** the gate (`agreedSpeechStreamRate` closes on any candidate
  without a usable rate) and the turn is buffered. The route is picked per request after the gate is
  asked, so a gate that saw only a mixed name's plain mapping would let a request that routes to the clone
  sibling be played, committed as a WAV and billed at the plain mapping's rate. A plain-only name streams
  as before, and so does a preset-clone-only name once its rate is cached; a mixed name streams only when every
  mapping has a usable rate and the rates agree (a plain mapping at another sample rate than its clone sibling
  keeps the name buffered).

### 2.6 The speech-language fact (a composer gate, not a routing filter)

Whether an audio.cpp text-to-speech model takes a `language` request field, and the default it
declares for it, is a runtime fact the gateway learns while the model is loaded and keeps
([ADR-074](../09-architecture-decisions.md#adr-074--portal-speech-language-a-per-thread-composer-control-injected-as-a-top-level-language-gated-by-a-cached-include_params-fact-with-a-fail-closed-agent-v1models-passthrough), issue #282). It exists because a
portal speech run that sends no `language` leaves audio.cpp on the model's own default, which for
some models is a fixed code (`confucius4_tts` defaults to `zh`, so German text is synthesized with a
Chinese text frontend) and for others is `auto` (`qwen3_tts` detects it from the text). Unlike the
voice filter (§2.5) it is **not a routing input**: no resolution step reads it, and the speech relay
does not gate on it either (audio.cpp silently drops a `language` a model does not take). It only
decides whether the portal's speech composer offers a language control.

**The row.** `model_mapping_cache` type `speech_language`
(`routing.ModelMappingCacheSpeechLanguage`), scope key `""`, payload the JSON object
`{"accepts":<bool>,"default":"<code>"}` (`routing.SpeechLanguagePayload`). `accepts` is "the
model's `params` array in `GET /v1/models?include_params=true` declares an entry named `language`"
(matched ignoring case and surrounding whitespace, and exactly otherwise), `default` is that entry's
declared default when it is a string (`"auto"`, `"zh"`) and `""` for none or a non-string. The
payload is read back only through `routing.ParseSpeechLanguage`, the one definition of "a usable
fact" (`ok` is false for an empty or unparseable payload, or one without the `accepts` boolean),
shared by every reader, as `ParseOutputByteRate` is for the byte rate.

**A reader sees two states, not three.** **No row** is *unknown*: the model was never observed
loaded, and the composer offers no control (the model speaks its own default). **A row** is a
*known* `{accepts, default}`, where `accepts:false` is a real "this model declares no `language`
param". There is no empty-payload "retired" state, unlike the byte rate: a rate is tied to a
loaded-model identity that can change under the same name, but a `language` param is simply re-read
on the next loaded tick, so a fact is overwritten by the next successful loaded read and dropped
with the mapping's other cache rows when `AppModelName` changes. It mirrors the voices cache
([ADR-067](../09-architecture-decisions.md#adr-067--a-persistent-per-mapping-cache-first-used-for-tts-voices-fetched-while-the-model-is-loaded-change-detected-and-read-by-a-picker-and-a-fail-open-routing-filter)), not the byte-rate one.

**The writer is the app-health loop, only while the model is observed loaded and a speech
model** (`speech: yes`, the voices step's own gate `audioCppVoicesWanted`; since [ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred)
a **clone model is included**, because a clone model with presets is offered and so its fact is read.
It was plain tts only, on the reasoning that a text speech chat is never routed to a clone model), through one change-only writer (`writeSpeechLanguageCache`, the voices
writer's discipline: a pass that runs every tick costs a store read, not a write, while nothing
changes). The two paths share **one gateway parser and one writer**, so static and agent-managed
audio.cpp cannot disagree:

- **Static `audio_cpp` application.** `probeAudioCppModels` already reads the application's
  `/v1/models` for the verdicts; the same body now also yields the language axis
  (`provider.AudioCppVerdicts.AcceptsLanguage` / `LanguageDefault`, from
  `parseAudioCppLanguageParam`), and `cacheAudioCppSpeechParams` writes it for a loaded speech
  mapping (a clone model included). The language read is a **separate decode of the same body** from the verdict rule, so the
  `audioCppModelCases` table the agent's copy shares is untouched and an odd `params` shape costs
  only this axis. The step makes no request of its own, so it has no back-off: a listing read that
  fails never reaches it, and a mapping whose model is not loaded and a speech model writes nothing, so
  the row on file stays the last fact learned while the model was loaded.
- **Agent-launched child.** The gateway cannot read the child's `/v1/models` directly, and the
  agent's verdict wire is yes/no by design (a default language is a string), so the gateway pulls
  the fact through the agent router's read-only passthrough
  (`GET /upstream/<model>/v1/models?include_params=true`,
  [Agent-Managed Model Runtime §4.1](agent-runtime-manager.md#41-control-routes)). The pull is folded
  into `probeAgentVoices` (`fetchAndCacheSpeechParams`), so it reuses that pass's eligible set
  (running, audio.cpp spec, stored verdicts say a speech model, observed loaded) without a second
  capability read, and it is **fail-closed on the agent's `runtime_model_params` feature**
  (`gateway.RuntimeModelParamsFeature`, checked on its own, not under `runtime_voices`, because an
  older router can serve the voices route and still 404 this one). It writes **only** the language
  fact: the speech, transcription, clone and streaming verdicts of that same read arrive by
  telemetry under the `audiocpp_models` source and are never re-written here. A read that fails (the
  router's 404 for a child that stopped after the agent's report) writes nothing, keeps the last row,
  and opens a back-off of its own (`speechParamsBackoff`); a mapping that leaves the eligible set
  clears it.

**The gate** is `GET /api/portal/model-speech-language?name=<gateway model>`
(`handlePortalModelSpeechLanguage`, `internal/gateway/portal_model_speech_language.go`), answering
`{"accepts":true,"default":"zh"}` (`default` only when the model declares one) or
`{"accepts":false}`. It reads the cache for the mappings a speech request for the model could be
routed to: the portal-visible, **offerable** ones, resolved by `portalOfferableSpeechMappings` (a plain
tts model, or a clone model with cached preset voices, [ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred); the candidate
set the voice picker offers). The streaming gate (`portalSpeechStreamRate`) shares it, so a clone model with
no usable cached stream rate (not yet benchmarked, or a reference-only one) closes that gate for the name (§2.5). Two properties are deliberate:

- **It opens when ANY candidate accepts**, where the streaming gate requires EVERY candidate to
  agree. The two differ on purpose: a `language` sent to a model without the parameter is silently
  dropped, so offering the control costs nothing where the request lands on a model without it,
  whereas withholding it would take the control away from a model that has it. The `default` is the
  first accepting candidate's, in the portal's sorted mapping order: a pre-fill, not a promise,
  since the route that serves the request applies its own default to an empty field either way.
- **It is the no-leak discipline of `model-speech-streaming`.** "No fact" is not "no" (a mapping
  without a row, or with one nobody can read, was never observed loaded, which the composer cannot
  tell from a model that declares no parameter, and both offer no control), and every "no" (an
  unknown, hidden, locked or restricted model, a non-speech one or a clone one without presets, an empty candidate set,
  `accepts:false`, no fact yet) is the same `200 {"accepts":false}`, so the answer cannot probe
  which models exist. A blank `name` is `400 model.name_required`; a store failure is the only
  `500` (`model.speech_language_failed`), never read as a "no". Nothing loads a model or contacts an
  upstream.

The injection is the other half and does not depend on the gate: a thread's
`ChatAudioSettings.Language` is merged into the speech body as a top-level `language`
([API Compatibility & Inference §12](compatibility-and-inference.md#12-in-portal-chat-playground)).

## 3. Candidate scoring

`selectCandidate` (`internal/routing/resolver.go`) narrows the candidate pool
through a fixed chain of filters, **each of which fails open**: if a filter
would empty the pool (or leave only non-viable survivors), routing falls back
to the pre-filter pool rather than refuse a request a degraded server could
still serve. Order matters — later filters see only what survived earlier ones:

| # | Filter | Rule | Fail-open behavior |
|---|---|---|---|
| 1 | Reachable/selectable | `server.Status==active`, `HealthStatus!=unhealthy`, application reachable (health-check probe), not `ServerBusy` (a benchmark is running on it) — `CandidateServesNow`, the one statement of these gates — and not an instance the request already found gone (§10.6) | hard — an empty result here is `ErrNoHealthyHost` |
| 2 | Context-fit | estimated prompt tokens (word count × 1.3) + `MaxTokens` must fit the mapping's known `ContextSize` (unknown/0 always fits) | on empty, route without the filter (warn) |
| 3 | Capacity cap (CP3) | keep candidates whose server is below its *effective cap* = `MaxConcurrency − reservedSessions(server)`; unknown `MaxConcurrency` (0) never caps. An **instance candidate** is judged by its own in-flight count against the spec's `instance_parallelism` instead, and, for a request that needs a free live slot, by its live slot (§10.2, §10.5) | on empty **and** an admission controller is wired → queue (§6) instead of falling open; otherwise fail-open (warn) |
| 4 | Swap-protection | drop a **not-already-loaded** candidate whose server is actively serving (a request in flight, or completed within `swap_protect_window_seconds`) — loading it now would evict a resident model | on empty, or no viable survivor, fail-open (warn) |
| 5 | Prefer-loaded (dominant, not a filter) | if any survivor already has the requested model resident, that partition is preferred over the rest — but only if it yields a Score-viable pick | fails open to the full pool otherwise |
| 6 | Prefer-starting (dominant, not a filter) | below prefer-loaded: if any survivor's requested model is currently `starting` (loading) on its server, per the live per-model runtime state, that partition is preferred over cold-starting a stopped one — again only if it yields a Score-viable pick | fails open to the full pool otherwise |
| 7 | `argmaxByScore` | pick the highest `Score()` (below) among what remains | `ok=false` → `ErrNoHealthyHost` |

Filters 3–6 are all gated on optional collaborators (`ServerActivityChecker`,
`LoadedModelChecker`, `RuntimeModelStateChecker`) being wired; with none
wired, resolution is exactly the filter-1 → filter-7 path (the pre-capacity,
pre-swap-protection behavior), which is the intentional no-op invariant these
features were added under. Filter 6 can never fire ahead of filter 5: a
`StateRunning` instance is always in the loaded set already (the agent's
`loaded_models` list is `StateRunning`-only, [Agent-Managed Model Runtime
§10](agent-runtime-manager.md#10-runtime-status-volatile-and-a-full-snapshot-every-time)),
so "running beats starting" holds structurally, not by ordering discipline
alone.

### 3.1 The score function

`Score()` (`internal/routing/scorer.go`) combines live telemetry, static
priority/weight, and a bounded per-model metric tiebreak:

```mermaid
flowchart LR
    Base["base = 1000<br/>+ priority × 20<br/>+ weight"] --> Penalties["− activeRequests × 25<br/>− queueDepth × 20<br/>− latencyMS × 0.2<br/>− errorRate × 200<br/>− 500 if telemetry stale (> 2 min) / missing"]
    Penalties --> Gate{"score ≤ 0 ?"}
    Gate -->|yes| NonViable["non-viable — excluded<br/>(the viability gate)"]
    Gate -->|no| Tiebreak["+ metricTiebreak(route)<br/>(bounded ≤ 70, ≤ 120 for audio)"]
    Tiebreak --> Final["final score"]
```

The viability gate runs **before** the tiebreak: a candidate whose live
health/load penalties already sank it to ≤0 is excluded outright, so a fast
benchmark score can never rescue a degraded server. `validTelemetry` also
rejects negative counters or an out-of-range/`NaN`/`Inf` error rate outright.

**`activeRequests`/`queueDepth` are per-server telemetry by default, but a
live per-model figure overrides them when one exists.**
`mergeRuntimeModelMetrics` (`resolver.go`) asks the optional
`RuntimeModelStateChecker` for *this candidate's own* live active/queue —
sourced from the volatile runtime-status registry a `server_agent`'s
per-child probe feeds, keyed by upstream model name rather than server id —
and, when it answers, overlays those two counters onto the server telemetry
before `Score()` runs; a candidate with no such data (a legacy agent, or a
model with no managed spec) keeps the plain per-server figures unchanged, the
same nil-checker no-op every optional collaborator in this chapter follows.
This runs at **both** `argmaxByScore` call sites — ordinary resolution and
`ScoreModelServers` (below) — so a busy model on an otherwise idle
multi-model server is scored by its OWN load, not diluted by its
server-mates' idle counters. See [Agent-Managed Model Runtime
§11.7](agent-runtime-manager.md#117-live-runtime-state-on-the-models-catalog).

`metricTiebreak` (capped at `genThroughputBonusCap(50) +
promptThroughputBonusCap(20) = 70`, plus `audioRateBonusCap(50)` for a speech or
transcription request, so at most 120 — still under the 200-point error-rate
penalty and 500-point stale-telemetry penalty):

| Term | Formula | Cap |
|---|---|---|
| Generation throughput | `effectiveGenTPS(route) × 0.25` | 50 (at 200 tok/s) |
| Prompt (prefill) throughput | `PromptTokensPerSecond × 0.01` | 20 (at 2000 tok/s) |
| Audio rate (speech and transcription requests only, `Route.Audio`) | `audio_rate_x × 10` (`audioTiebreak`, §10.8) | 50 (at 5× real time) |

All three are **measurements**. A fourth one was not: a flat `+30` for the
mapping's `mtp` capability verdict, which guessed from a model *name* at the
speed the two terms beside it measure. It is gone, and `Route` no longer
carries the flag at all — nothing the scorer sees says anything about MTP
([ADR-040](../09-architecture-decisions.md#adr-040--the-flat-mtp-bonus-is-deleted-mtp-splits-into-a-declared-trait-and-an-observed-one)).

`effectiveGenTPS` is the **load-aware effective-speed** term: it linearly
interpolates a mapping's single-request `GenTokensPerSecond` (at concurrency 1)
toward its measured `GenTokensPerSecondAtCapacity` (at
`RecommendedConcurrency`), using the route's *current* in-flight load
(`CurrentLoad`), and extrapolates beyond `RecommendedConcurrency` with the same
slope (clamped ≥ 0). A mapping with no capacity curve, or an idle server
(`CurrentLoad ≤ 1`), collapses to the flat `GenTokensPerSecond` — byte-identical
to the pre-capacity scoring. All-zero metrics contribute exactly 0 (an
unmeasured mapping scores exactly as it did before any metrics existed).

`routing.ScoreModelServers` (`internal/routing/score_servers.go`) reuses the
same `Score()` path to produce a read-only, session-independent ranking shown
in the portal (`GET /api/portal/model-servers`, its `/events` SSE sibling, and
`GET /api/portal/model-group-servers`) — it never mutates resolver state and
does not apply per-session swap-protection/reservation, since it represents the
*general* live order, not one request's pinned outcome. It collects candidates
under every coarse flavor — `openai`, `anthropic`, `openai_images` and
`openai_audio` — and scores each mapping once, so an images-only or audio-only model
is ranked like any other rather than shown without a rank.

The group variant additionally orders its rows by the group's **manual** member
order. It does not model the group's selection settings — `member_order=speed`,
`loaded_only` and the `min_tokens_per_second` floor all reorder or filter
members inside the resolver — so such a group may be served in a different order
than the portal shows. The ranking *within* one member is still the live
scorer's.

## 4. Route affinity

`RouteAffinity` (`internal/routing/store.go`) pins one `(APITokenID, Model,
APIFlavor, SessionID)` key to a concrete `(ApplicationID, ServerID)` so a
conversation keeps talking to the same server while a model is resident there.

- **Key.** `AffinityKey{APITokenID, Model, APIFlavor, SessionID}`, hashed to an
  opaque `aff_<12 bytes of SHA-256>` id. `SessionID` defaults to the
  best-effort **extracted client session** (`ClientSessionID` — Codex
  `session_id`/`prompt_cache_key`, Claude Code
  `x-claude-code-session-id`, portal chat id, or a generic
  `prompt_cache_key`/`user`); `SetAffinitySessionMode(legacy=true)` reverts to
  keying on the explicit `X-OP-AI-Gateway-Session-ID` header only.
- **TTL.** Set only when the serving application's `AffinityTTLSeconds > 0`;
  each hit extends `ExpiresAt` by the same window from *now* (sliding, not
  fixed). An expired, deleted, or now-invalid pin (application
  disabled/re-flavored, server unhealthy/unselectable, benchmark-busy, or the
  mapping gone) is deleted and resolution falls through to fresh selection.
- **Reservation.** Every affinity hit or fresh pin also `touch`es an in-memory,
  per-server `sessionReservation` (window = `session_reservation_window_seconds`,
  default 60s) recording that session as "live" there. The capacity cap (§3,
  filter 3) subtracts this count from `MaxConcurrency` so unpinned traffic
  cannot fill the slots active pinned conversations will return to.
- **Instance.** A pin names the instance of its mapping it was last served on
  (`route_affinity.instance`, written on every fresh pin and every hit). On a hit the request is
  served by the pinned mapping's instances on the pinned server, preferring that one; with none
  free a request that can share an instance overflows onto it, and a live session (or a
  transcription finding every live slot held) parks for that server. The pin itself
  is never deleted for an instance reason (§10.10).
- **Capability.** A pinned mapping is re-checked against the request's required
  capabilities on every hit (§2.3, site 4), so a pin never serves a stale
  verdict for its whole TTL. A refusal there is non-destructive, and the two
  pin-**creating** writes are guarded outright — both below.

**The key's `APIFlavor` is COARSE, and the two guards below exist for a
capability-carrying request that shares its coarse flavor with another
endpoint.** `AffinityKey` is built from `NormalizeAPIFlavor(req.APIFlavor)`
(`Resolve`, `internal/routing/resolver.go`), so `/v1/chat/completions` and
`/v1/responses` from the same token, model and session hash to the same
`aff_<...>` id (`affinityID`). An images request does **not** share that id:
its coarse flavor is `openai_images`, its own (§1), so its key never matches a
chat client's. For images the guards are therefore redundant — they stay
because they are keyed on the capability list rather than on a flavor, so a
future capability-carrying endpoint whose coarse flavor coincides with a text
one inherits them without touching the resolver, and because they keep image traffic
pin-free. Speech turned out to be no such endpoint: it was expected to share `openai`,
but took a coarse flavor of its own, `openai_audio` (§1), so its key never matches a
chat client's either and its two guards are redundant in the same way. It declares
`RequiredCapabilities = ["speech"]` and so also never creates a pin
([ADR-061](../09-architecture-decisions.md#adr-061--speech-is-the-second-endpoint-on-the-capability-gate-a-distinct-speech-capability-a-coarse-openai_audio-flavor-the-audio_cpp-kind-and-a-binary-relay-that-serves-wav-only)). Transcription shares speech's flavor, so
its key is `openai_audio`-keyed too and cannot collide with a chat client's; it declares
`RequiredCapabilities = ["transcription"]` and also never creates a pin
([ADR-062](../09-architecture-decisions.md#adr-062--transcription-is-multipart-in-and-json-out-on-the-shared-openai_audio-flavor-a-distinct-transcription-capability-billing-read-from-the-response-body-and-every-divergence-from-speech-keyed-on-the-endpoint)). What each still does:

- **On the READ side, a refusal does not delete.** A pin that fails the
  request's capability re-check is skipped and resolution falls through; the
  gate is deliberately **not** placed in `affinityApplicationStale`, where
  every rejection deletes the row. Under a shared key a refusal is evidence
  only that this request is not the one the pin was written for, and deleting
  would let it evict a working pin of another endpoint. Today no
  capability-carrying request shares a key, and — because of the write guard
  below — no `openai_images`-keyed pin is ever written, so this read-side gate
  has nothing to refuse for images.
- **On the WRITE side, a capability-carrying request never creates a pin at
  all.** Both pin-creating writes — `Resolve`'s own `UpsertAffinity` and
  `upsertGroupPin` — carry a `len(RequiredCapabilities) == 0` guard. Under a
  shared key, a pin written by such a request would repoint the other
  endpoint's client at a server chosen for a capability it does not need, and
  the read-side gate could not help, because it is the write that does the
  damage. For images it is what keeps an image request re-selecting every
  time.

The cost accepted is that image traffic (and speech and transcription traffic) takes
**no** affinity pin and re-selects every request. For a single-JSON, non-conversational endpoint that is not a
regression worth a schema change; a capability-aware affinity key would be a
`route_affinity` migration
([ADR-042](../09-architecture-decisions.md#adr-042--the-images-gate-keys-on-a-required-capability-and-an-absent-verdict-refuses)).

## 5. Model groups

A **`ModelGroup`** (migration `22`) is offered to clients as a synthetic
gateway model name; requesting it walks its members in priority order instead
of resolving a single mapping.

- **Traversal strategies** (`FlattenGroup`, `internal/routing/group_flatten.go`)
  flatten nested subgroups (a member name that is itself a group) into one
  ordered, de-duplicated leaf-model list, each subgroup expanded by **its own**
  strategy:
  - `depth` (default/unknown) — expand each subgroup fully in place before the
    next member.
  - `breadth` — all direct leaf models first, then every subgroup's expansion.
  - `round_robin` — interleave one item per stream (direct models emit once on
    pass 1; each subgroup contributes its next item per pass) — deep pagination
    across sibling groups. A cyclic back-edge or an inactive subgroup
    contributes nothing.
- **Failover modes** (`resolveGroup`, `internal/routing/resolver.go`):
  - `sticky` — prefer the pinned member while it is available (`memberOK`); if
    it is down or every candidate is at capacity, fall through to a fresh
    priority walk and re-pin — never climbs back to a higher-priority member on
    its own.
  - `climb_up` — like sticky, but when the pin is available **and** a
    strictly higher-priority member is too, it switches now if that member is
    already loaded (a free climb — never trades a working pin for a cold
    start), otherwise fires a non-blocking, deduplicated `ModelWarmer.Warm`
    (`internal/gateway/model_warmer.go`, 60s in-flight/cooldown dedup, 60s
    absolute call timeout) and keeps serving the pin this turn; a later turn
    climbs once the target is loaded. Falling **down** when the pin is
    unavailable is always immediate, even to a cold member. Under `loaded_only`
    the warm call is skipped entirely — warming a cold member is exactly what
    the flag avoids. That suppression reads the group's **configured**
    `loaded_only`, so it also holds on the relaxation ladder's later attempts,
    whose loaded-only *filter* has already been dropped. Under
    `member_order=speed` the free-climb rule gains one
    more gate: see `climb_speed_margin_percent` below.
- **Selection settings** (`ModelGroup`, migration `62`) — four independent,
  combinable settings, all defaulting to today's behavior:
  - `loaded_only` — restricts availability to members with an already-loaded
    candidate. If nothing is loaded for the request, the restriction is
    dropped rather than dead-ending a request (see the relaxation ladder
    below). It cannot constrain a `stable_diffusion_cpp` mapping, which reads
    as loaded whenever its server answers (§1).
  - `member_order` (`priority` (default) | `speed`) — `speed` ranks each member
    by its fastest *eligible* candidate's `effectiveGenTPS` (§3.1's load-aware
    speed), descending; an unmeasured member sorts last, and ties keep the
    manual order (`sort.SliceStable`), so a group with no measurements
    anywhere behaves exactly as it did before speed ordering existed. Ranking
    runs once per relaxation attempt, not once per request, because a
    member's eligible candidates — and therefore its rank — depend on which
    filters that attempt still has active.
  - `climb_speed_margin_percent` (default 20) — for a speed-ordered group,
    `climb_up` climbs only to a member whose speed exceeds the pin's by more
    than this margin; `0` is a legitimate "no margin" value (any strictly
    faster candidate then wins), and only a negative value is clamped to 0.
    A priority-ordered group ignores this setting entirely. The write API
    distinguishes the two: omitting the field on create applies the default
    20, while an explicit `0` persists as `0` — an unset field and a
    deliberate "no margin" policy are not the same thing.
  - `min_tokens_per_second` (0 = off) + `min_speed_fallback` (`error` |
    `ignore`) — a floor on the same load-aware `effectiveGenTPS`, applied per
    **candidate**, not per member, so a member with one fast and one slow
    candidate can never be served on the slow one. An unmeasured candidate
    (0 tok/s) never satisfies a nonzero floor. When no candidate anywhere
    reaches it, `error` surfaces `ErrNoHealthyHost` (503, §8); `ignore`
    re-resolves the group without the floor.
- **Evaluation order and relaxation.** `min_tokens_per_second` and
  `loaded_only` are both candidate-level filters inside `eligibleCandidates`
  (`internal/routing/resolver.go`, applied in that order — floor first, then
  loaded-only), and both the pin check (`selectMember`) and the priority/speed
  walk (`firstAvailable`) go through that same function — so a pinned
  candidate that drops below the floor, or a pinned member that is no longer
  loaded, simply stops counting as "available" and falls through to the walk,
  exactly like a down or at-capacity pin already does. Within one attempt,
  `resolveGroupOnce` first re-sorts the member list when `member_order=speed`
  (so the pin check, the climb comparison, and the walk all read the same
  "fastest first" order), then checks the pin — itself filtered by the floor
  and loaded-only rules above — and only then falls through to the walk,
  which applies the identical filters to every member it inspects.
  `resolveGroup` re-attempts the whole thing (re-sort included) under a
  **cumulative, monotone relaxation ladder** whenever an attempt finds nothing
  eligible (never on a store error or an admission-queue timeout — those
  propagate immediately):
  1. floor and `loaded_only` both applied, as configured;
  2. `loaded_only` dropped, floor still applied;
  3. neither applied — reached only when `min_speed_fallback=ignore`.

  The loaded-only filter is always dropped before the speed floor, and a
  filter already dropped never reappears in a later attempt. **A requested
  speech voice is the one restriction the ladder does not relax**: it is decided
  once over the flattened group before the first attempt and carried outside the
  policy the ladder rewrites (§2.5). Three consequences follow directly from this
  design:
  - The floor reads the *load-aware* effective speed, so a member can drop
    below it purely because it is currently busy — nothing about the member
    itself needs to change.
  - A session loses its pin when its model is evicted under `loaded_only`,
    and likewise when a pinned candidate falls below the floor — the honest
    outcome in both cases, since continuing to serve the pin would mean
    loading a cold model or serving below the configured floor.
  - A speed-ordered group reads every member's mappings and telemetry on
    every request (`orderMembersBySpeed`), additively to whatever the walk
    itself reads, and the relaxation ladder can repeat that pass once per
    attempt — where a priority-ordered walk stops at the first available
    member. Only a group that opts into `member_order=speed` pays this cost.
- **Error mapping** (§3g of the design): zero members, or no member with any
  live mapping → `ErrNoModelRoute` (unknown model); members exist but all are
  gated (down/non-viable/at-capacity with no admission controller, **or every
  candidate removed by the speed floor or the loaded-only filter**) →
  `ErrNoHealthyHost` — a member that is live but gated by policy is never
  reported as an unknown model.
- **Live priority.** `GroupRegistry` (`internal/gateway/group_registry.go`) is
  the resolver's `GroupResolver`: a pull-fed, in-memory snapshot rebuilt by
  `RefreshGroups` after every group/member/model-setting write (create, update,
  reorder, delete) and swapped in atomically under a lock, so a priority reorder
  or an added/removed member takes effect on the very next request — no
  restart, no cache TTL. A model's `ModelSetting.Visibility=="locked"` makes it
  reachable only via a group (`DirectAllowed` returns false for a direct
  request). The portal's "is this group loaded" rule (`internal/portal/service.go`)
  differs for a `loaded_only` group: normally a group is loaded iff its
  highest-priority *offerable* member is loaded, but for `loaded_only` **any**
  offerable member being loaded makes the group loaded, and `LoadedOn` is the
  union of those members' servers — because for such a group, any of them is
  what would actually be served.

## 6. Concurrency capacity (CP1–CP4)

Four cooperating pieces turn "the model is registered" into "the gateway knows
how many concurrent requests it can safely take and queues the rest instead of
overloading it."

### 6.1 CP1/CP2 — the capacity benchmark engine

`measureMappingCapacity` (`internal/gateway/benchmark_capacity.go`) runs an
OOM-safe concurrency ramp: after a warm pass (ensuring the model is resident),
it fires `n = 1, 2, 4, 8, …` concurrent streaming requests per level (capped at
`capacity_max_concurrency`, default 64) and evaluates **every** applicable stop
signal after each level — never escalating past a tripped one:

| Signal | Trip condition | Meaning |
|---|---|---|
| `error` | any request in the level failed | server can't sustain this level |
| `memory` | VRAM or RAM free fraction < `capacity_vram_safety_margin_percent` (default 10%) on a *fresh* telemetry sample (waited for via a settle interval, default 5s) | the hard OOM guard |
| `queue` | the app's capacity-probe path reported `requests_deferred > 0` **at the peak** while the burst was in flight | this level is over capacity |
| `latency` | mean latency > 4× the level-1 latency | latency collapse — the only ceiling on a target with no probe and flat (pre-allocated) VRAM |
| `slot_ceiling` | all probed slots busy but nothing queued (`processing ≥ total_slots`, `deferred ≤ 0`) | this level **is** the ceiling and served fine — counted as good, then stop escalating |

The memory mode (agent telemetry vs. upstream probe vs. latency-only fallback)
is decided once per run. Every attempted level is recorded as a
`routing.CapacityLevel` (aggregate/per-request tok/s, mean latency, successes/
errors, VRAM/RAM free %, deferred/processing/total slots, `StopReason`) —
persisted as one `BenchmarkRun{Kind:"capacity"}` history row with the full
curve JSON-encoded in `CapacityCurve`, and distilled into:

- **`MaxConcurrency`** — the highest level that passed every check (0 ⇒ not
  even one concurrent request worked; nothing is persisted).
- **`RecommendedConcurrency`** — the highest level whose mean latency stayed
  within 1.5× the level-1 latency (the "no visible slowdown" knee).
- **`GenTokensPerSecondAtCapacity`** — the mean per-request generation rate at
  `RecommendedConcurrency` — feeds `effectiveGenTPS` (§3.1).

`UpdateMappingCapacityMetrics` persists the three distilled scalars atomically,
only when `metrics_locked` is false.

### 6.2 CP3 — the routing capacity cap

Filter 3 of `selectCandidate` (§3): `effectiveCap = MaxConcurrency −
reservedSessions(server)`, compared against the live in-flight count from
`ServerActivityChecker`. `MaxConcurrency == 0` (unmeasured) never caps —
capacity-aware routing is opt-in per mapping, driven purely by whether a
capacity benchmark has ever run.

### 6.3 CP4 — the admission queue

When every candidate is at its effective cap **and** an `AdmissionController`
is wired, `Resolve` parks instead of failing open, via `admissionQueue`
(`internal/gateway/admission_queue.go`) — a bounded, FIFO, cancellable wait
queue, lost-wakeup-safe by construction:

```mermaid
stateDiagram-v2
    [*] --> Enqueued: WaitForSlot(serverIDs, timeout)
    Enqueued --> Rejected: queue at max_depth (immediate, 503)
    Enqueued --> Signalled: release(serverID) hits the<br/>FRONT unsignalled waiter watching it
    Enqueued --> Rechecked: 250ms liveness re-check elapses<br/>(no release required)
    Enqueued --> TimedOut: wall-clock deadline elapsed (503)
    Enqueued --> Cancelled: ctx.Done()
    Signalled --> Dequeued: removed from FIFO on signal
    Rechecked --> Dequeued: removed from FIFO on wake
    Dequeued --> Retry: Resolve re-runs selectCandidate
    Retry --> Enqueued: still at cap → re-park (at the back)
    Retry --> [*]: slot available → served
```

Key properties:

- **Dequeue-on-signal.** `release(serverID)` signals *and* removes the front
  waiter watching that server in one locked step, so two queued waiters can
  never claim the same freed slot and N distinct frees wake N distinct
  waiters — this is what makes the hand-off race-safe.
- **Bounded liveness re-check** (`admissionRecheckInterval`, 250ms). A backstop
  independent of the release signal: it guarantees a slot that frees in the
  window between the resolver's cap-check and the waiter's enqueue (or a
  release that raced/coalesced) is never missed for longer than one interval.
  Without it, an unbounded wait could hang on a lost wakeup with a free slot
  sitting idle.
- **Wall-clock deadline, not a per-wait budget.** The timeout passed to
  `Resolve`'s retry loop is `admission_queue_timeout_seconds` (max across the
  candidate applications; 0 = unbounded) resolved to an **absolute deadline**
  once, at the first park. Each subsequent `WaitForSlot` call gets only the
  *remaining* time — otherwise the 250ms re-check would silently re-arm the
  full budget every iteration and a request under sustained saturation would
  never actually hit its configured 503.
- **Bounded depth** (`admission_queue_max_depth`, default 128) rejects
  immediately (`ErrAdmissionQueueFull`, no wait) once full, rather than piling
  up unbounded parked goroutines.

For **instance candidates** the queue is always engaged: an instance's cap is always defined,
so a pool with an instance candidate whose every candidate is at its cap parks even when no
mapping sets a `max_concurrency`, and each park turn signals the instance scaler for another
instance; a scaler that started one wakes the queue once routing sees it (§10.2–§10.4).

The model-group path (§5) queues on the **union** of every at-capacity
member's candidate servers, using the same absolute-deadline discipline, and
never silently promotes an established finite deadline back to unbounded even
if the at-capacity set later becomes all-unbounded mid-wait.

## 7. Model-selection metrics

Metrics that feed §3.1's scoring come from three independent sources, all
gated by `metrics_locked` (a manually-pinned mapping never auto-overwrites):

| Source | `metrics_source` | What it measures | Trigger |
|---|---|---|---|
| **Benchmark run** | `"benchmark"` | cold-minus-warm load time, generation/prompt tok/s (`measureMapping` / `measureSpeedTarget`). A run writes only what it measured; 0 means not measured: a 0 keeps the stored column, and a run that measured nothing writes nothing, `metrics_source` and `metrics_updated_at` included (`UpdateMappingBenchmarkMetrics`). The run's history row still records the 0 ([Risks & Technical Debt §11.1](../11-risks-and-technical-debt.md#111-operational-risks)) | manual or scheduled (below) |
| **Opportunistic EWMA** | `"opportunistic"` | gen/prompt tok/s, blended (α=0.2) from every successful **real** inference on an app with `OpportunisticMetricsEnabled`: the upstream's own `timings` rates where it reports them, else, for generation only, the gateway-derived window rate of a streamed Anthropic or Responses native passthrough. The gateway-measured prompt rate of #426 is recorded on the usage row but never fed in: it is time-to-first-token based, errs low when the upstream reports its cache reads and reads high when an upstream reuses a prefix cache without reporting it ([Telemetry §8.4.3](telemetry-usage-observability.md#843-running-connections-active-requests)) | every live request, no explicit run |
| **Context probe** | `"probe"` (context-size fields only — no throughput or capacity field is touched) | usable context window: via the application's `context_probe_path` (e.g. llama.cpp `/props`), **or**, for a `strata` application without one, the `context_length` (else `meta.n_ctx`) of its loaded-models listing (§1), **or**, for a `server_agent` mapping, the agent's per-child probe against the mapping's runtime spec's own resolved `context_probe_path` ([Agent-Managed Model Runtime §3.4](agent-runtime-manager.md#34-runtime-server-kind-and-per-kind-probe-path-derivation)) | during a speed run (`measureSpeedTarget`), on the application's health cadence for a loaded model (the context pass in `cmd/gateway/app_health.go`), or — the agent path — every telemetry cycle the agent reports a changed value. The standalone context probe (`startContextProbe`) only reports its answer in the run's result, and the portal fills the form field without saving, so it writes nothing. A benchmark reads two sources ([Agent-Managed Model Runtime §10](agent-runtime-manager.md#10-runtime-status-volatile-and-a-full-snapshot-every-time)): the synchronous probe on the application's effective path, which for a `server_agent` application without one is the router's `/upstream/{model}/props` (not sent for a spec type that serves no `/props`, such as `sglang` or `sglang_omni`), and then the agent's telemetry for the mapping's spec. Only the first is written by the benchmark; the telemetry value is the agent path's own write |

Every context-probe writer lands through the **same** store method
(`UpdateMappingContextProbe`), which is why they share one `metrics_source`
value — there is no separate provenance for "the agent measured this" versus
"the application-level probe measured this", and no `"agent"` value exists.
A `server_agent` mapping's **live** `active_requests`/`queue_depth` are
deliberately **absent from this table entirely**: unlike every metric above,
they are never written to a mapping row at all, so they carry no
`metrics_source` and are never subject to `metrics_locked` — they are read
live from the volatile runtime-status registry instead (§3.1 above,
[Telemetry, Usage Analytics &
Observability](telemetry-usage-observability.md#832-shared-ingest-core)).

**Benchmark trigger modes:**

| Mode | How it starts | Notes |
|---|---|---|
| Manual | `POST` on a server/application/mapping scope (`startBenchmark`, `internal/gateway/benchmark_endpoints.go`) | 202 + status; 409 if a run is already in flight on that server, or the server has live in-flight traffic (idle-gated); a mapping scope whose mapping is images-only is refused with 409 `benchmark.images_only`, and an application or server scope skips such mappings, recording each as `skipped` ([Agent-Managed Model Runtime §11.9](agent-runtime-manager.md#119-manual-runs-on-an-images-only-mapping)); a `speed` or `both` run whose targets include a `server_agent` mapping lifts every pin of that application for the run and stops every running agent model before each agent target's measurement, unless one of its gates turns the stops off, so an agent model's load time is its own load on an otherwise empty server ([Agent-Managed Model Runtime §11.10](agent-runtime-manager.md#1110-load-time-of-an-agent-model-the-stop-all-the-temporary-unpin-and-the-override-lease)) |
| Scheduled | `Application.BenchmarkScheduleEnabled` + `BenchmarkScheduleIntervalSeconds` (floored at 60s), driven by `StartBenchmarkScheduler`'s 1-minute tick (`internal/gateway/benchmark_scheduler.go`) | speed-only, per-app cadence, idle-gated exactly like manual, skips `metrics_locked` mappings and every mapping whose effective flavors serve only images (a speed benchmark is a chat prompt; a `server_agent` child is judged by its spec, and one whose spec cannot be read is skipped for that pass); it never stops or unpins an agent model, and a `server_agent` mapping gets a load time only when its model is cold at the start and every other model of the application reads `stopped` with no process id in a non-empty runtime status from the agent, so at most one per run ([Agent-Managed Model Runtime §11.10](agent-runtime-manager.md#1110-load-time-of-an-agent-model-the-stop-all-the-temporary-unpin-and-the-override-lease)); otherwise the mapping keeps its stored load time |
| Opportunistic | no run at all — an ambient side effect of `OpportunisticMetricsEnabled` on served traffic | see table above |

A benchmark **measurement kind** (`runBenchmark`'s `mode` argument — distinct
from the trigger modes above) selects what a run does per mapping: `"speed"`
(load time + throughput, the default), `"capacity"` (the CP1/CP2 ramp, §6.1),
`"both"` (speed then capacity, so `metrics_source` ends `"capacity"`), or
`"vision"` (an image-acceptance probe, out of this chapter's scope). Exactly
one benchmark runs per server at a time (`BenchmarkRegistry.TryStart`); the
server is excluded from routing (`ServerBusy`) for its duration, and the model
warmer drops every candidate on it the same way (`unreservedCandidates`). A
warm there would start a model while the run measures, and could load a speed
run's target between its cold check and its cold request, which makes the
measured load time too small. A candidate on another server is warmed,
because routing would send the request there.

**A history row's `kind` is a wider set than the mode argument**, because a run
that is not a per-target fan-out gets its own endpoint and single-target runner
rather than a fifth `mode` value. `model_mapping_benchmarks.kind` therefore also
holds `"vram"` — the VRAM benchmark's row, whose per-GPU result rides in its own
opaque `vram_json` column (migration 71) and is decoded onto the history DTO's
`vram` field for that kind only, exactly as `capacity_curve` is for
`"capacity"`. **That row is evidence, never authority**: nothing reads it back
into a launch spec, because `vram_measured_mb` stays agent-owned and
`vram_estimate_mb` operator-owned (see [Agent-Managed Model
Runtime](agent-runtime-manager.md) §5.1), so an operator reads the measurement
and applies it to their own field themselves. **No metric on a mapping is
touched by it** — that run writes no `metrics_source`, no throughput, no
context size and neither VRAM field, so it is invisible to §3.1's scoring
entirely.

The run behind that row is `POST /api/portal/mappings/{id}/probe-vram`
(`startVRAMProbe` / `runVRAMProbe`): it force-stops **every** managed launch
spec on the server, the target included, loads exactly that one model, and
reports a per-GPU delta alongside the agent's own per-process measurement. Two
things about it matter at this chapter's altitude. It **shares the load core**
with the "Load model" action (`ensureResidentForRun`), which loads by issuing
one `max_tokens: 1` stream — the same mechanism `runLoadModel` uses, and the
reason the run needs no separate generation step — except for an images-only
agent child, which it starts through the router's ensure route without
generating
([ADR-046](../09-architecture-decisions.md#adr-046--a-request-scoped-router-ensure-route-start-a-managed-child-without-forwarding-a-request)).
And it is **not scheduled and
not sweepable**: `StartBenchmarkScheduler` drives `"speed"` only, and the
isolation is destructive enough that it must be asked for one model at a time,
so there is deliberately no application- or server-scoped fan-out. Its own
mechanics, refusals and honesty gates live in [Agent-Managed Model Runtime
§11.6](agent-runtime-manager.md#116-the-vram-benchmark-load-one-model-alone-and-measure-what-it-costs).

`IsMTPModelName` (`internal/routing/mtp.go`) is the **MTP heuristic**: a
best-effort, conservative name-substring/token match (a known model family
like `deepseek-v3`/`glm-4.5`, or a standalone `mtp` token) applied at **both**
mapping-creation sites — the portal's own create and model discovery's
reconcile — each of which writes the guess as an `mtp` capability row with
source `legacy`. `legacy` is deliberately a *probe-ranked* source: a guess
must stay beatable by real detection, where an operator's own checkbox writes
a `manual` row that outranks every automated writer permanently and needs no
`metrics_locked` ([ADR-039](../09-architecture-decisions.md#adr-039--per-model-capabilities-are-child-rows-with-ranked-provenance-and-the-eleven-columns-are-dropped)).
A mapping created with no row at all simply has no MTP verdict. The heuristic
still writes at both creation paths, but the reason is no longer routing:
since the flat bonus in §3.1's tiebreak was deleted, nothing scores, filters
or dispatches differently because of this verdict. What is left is DISPLAY and
an OPERATOR SEED — the row is the only place the guess is recorded, so it is
what the portal's own (default-hidden) MTP column shows and what the
operator's three-state control has to confirm or overturn instead of an empty
field. The match still favors false negatives over false positives: a wrong
guess now costs a wrong verdict an operator can flip rather than a wrong
route, but a wrong fact an operator never notices is still a wrong fact on the
mapping. `mtp` keeps the ARCHITECTURE reading its name always had here ("this
model ships an MTP head"); whether the endpoint serving it is actually
drafting tokens is a different proposition, carried by the
`speculation_observed` verdict instead
([ADR-040](../09-architecture-decisions.md#adr-040--the-flat-mtp-bonus-is-deleted-mtp-splits-into-a-declared-trait-and-an-observed-one)).

**Hybrid swap protection** combines two independent, fail-open signals before a
candidate is allowed to evict a resident model: the *loaded-state* partition
(§3, filter 5 — dominant when it yields a viable pick) and the *activity*
window (§3, filter 4 — in-flight requests, or a completion within
`swap_protect_window_seconds`, default 30s). Either signal alone can protect a
busy server; neither is consulted for a candidate that already has the
requested model resident (serving it is never a swap).

**Live SSE benchmark progress.** `BenchmarkRegistry` (`internal/gateway/benchmark.go`)
holds at most one run per server and fans out every `snapshot`/`progress` frame
to subscribers over `GET /api/portal/servers/{id}/benchmark/events`
(`handleBenchmarkEvents`, `internal/gateway/perf_endpoints.go`): a `snapshot`
frame on connect, then a `progress` frame after each measured mapping and the
terminal finish (including the live `current_concurrency` level during a
capacity ramp), with a 25s heartbeat. A slow subscriber simply drops frames
(each is a full status, not a delta) and recovers on the next one.
`GET /api/portal/benchmarks/active` lists every currently-running benchmark the
caller may see, for a dashboard-style overview without subscribing per server.

## 8. Errors and HTTP mapping

| Routing error | HTTP status | When |
|---|---|---|
| `ErrNoModelRoute` | **404** | no active mapping exists at all for the model/flavor (or the model is a locked group-only name requested directly); also what an **all-chat model group** answers to a capability-carrying request (§2.3), and what two dispatch checks answer after resolution for a `server_agent` mapping's spec: the images, speech and transcription relays when the spec excludes `openai_images` (`openai_audio` for speech and transcription), and the text translate dispatch when the spec is images-only or audio-only ([API Compatibility & Inference §6](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough)). Neither post-resolve refusal is advertised, except on a name that mixes a refused mapping with a served one (issue #145), or while its application's spec read fails: the listings and `Callable` take the spec's flavors by the same rule, and for a token with the unknown-model redirect on, a request whose effective model fails the flavor half for the request's flavor is redirected before it gets here whenever its LastUsedModel or fallback is usable (§2.1, [ADR-045](../09-architecture-decisions.md#adr-045--a-model-listing-advertises-what-dispatch-serves-one-flavor-rule-read-from-the-spec)) |
| `ErrNoHealthyHost` | **503** | mappings exist but every candidate is gated (unhealthy/unreachable/busy/non-viable) |
| `ErrVoiceUnavailable` | **503** (`routing.voice_unavailable`) | a speech request's `voice` is one that at least one candidate is **known** (from its cached voice list) to lack while an eligible candidate (one that lists it, or of unknown/uncached status) remained, so the voice narrowed the pool to the eligible ones and none of those is usable; answered **instead of** `ErrNoHealthyHost` and only then (§2.5). A voice no candidate is known to lack, or one **every** candidate is known-absent for (fail open), never produces it |
| `ErrModelNotCapable` | 404 | candidates existed for the model, but none carries a `yes` verdict for a capability the endpoint requires (§2.3) — for an edit's `image_edit`, one that is not derived: no `image: yes`, or an operator's `image_edit: no` on every candidate; for speech, no `speech: yes`, and for transcription no `transcription: yes` (a model the listing does not name reads as unknown) |
| `ErrNoRealtimeCandidate` | **409** (`voice_chat.no_realtime_model`) | a request held to real time — a voice chat's ASR or TTS leg — had candidates and every one was measured below the real-time threshold (§10.8); not `ErrNoHealthyHost`, since a retry does not make the model faster |
| `ClusterUnavailableError` | **503** (`runtime.cluster_start_failed` / `runtime.cluster_unavailable`) | the only candidates left were llama.cpp RPC cluster heads the cluster gate excludes (§11): `runtime.cluster_start_failed` while the head cools down after a failed start or a lost member, `runtime.cluster_unavailable` otherwise; answered **instead of** `ErrNoHealthyHost`. `Cause`, `Position` and `AtHead` carry the failure the cluster recorded when that is why the head is excluded, and the message names it |
| `ErrAdmissionQueueTimeout` | 503 | an admission-queued request's deadline elapsed before a slot freed |
| `ErrAdmissionQueueFull` | 503 | the admission queue was already at `admission_queue_max_depth` |
| `ErrServerOverrideModelUnavailable` | 404 | a server-override request named a server with no *usable* live offering of the model: either no live mapping for it at all, **or** one whose mapping does not carry a `yes` verdict for a capability the endpoint requires (§2.3 site 2). The two share this sentinel deliberately — an override names one server, so there is no second candidate the distinction could steer to |
| `ErrServerOverrideServerUnavailable` | 502 | a server-override request named a disabled/unreachable server and did not force through it |

**`ErrNoModelRoute` and `ErrNoHealthyHost` used to be 502 as well.** Neither
had a case in `completionHTTPStatus`, so both fell through to the 502 default
alongside genuine upstream failures — which made a routing *refusal*
indistinguishable from an upstream *outage*. Both were remapped in the same
change that added `ErrModelNotCapable`, because a gate that refuses legibly on
one branch and illegibly on another is not a legible gate. **The remap is
global**: it applies to `/v1/chat/completions`, `/v1/responses`, `/v1/messages`
and `/v1/images/generations` (and `/v1/images/edits`, `/v1/audio/speech` and `/v1/audio/transcriptions`, which have only ever had
the remapped answers), their prefixed aliases and their streaming variants alike. It is the one externally visible behavior change, and a
consumer that retries 502 but not 404 now sees the second where it used to see
the first — the correct reading of both facts
([ADR-042](../09-architecture-decisions.md#adr-042--the-images-gate-keys-on-a-required-capability-and-an-absent-verdict-refuses),
[API Compatibility & Inference §13](compatibility-and-inference.md#13-errors)).

## 9. Configuration reference

| Env var | Default | Governs |
|---|---|---|
| `OP_AI_GATEWAY_SWAP_PROTECT_WINDOW_SECONDS` | 30 | §3 filter 4 recency window |
| `OP_AI_GATEWAY_SESSION_RESERVATION_WINDOW_SECONDS` | 60 | §4 reservation liveness window |
| `OP_AI_GATEWAY_CAPACITY_VRAM_SAFETY_MARGIN_PERCENT` | 10 | §6.1 hard OOM guard |
| `OP_AI_GATEWAY_CAPACITY_MAX_CONCURRENCY` | 64 | §6.1 ramp ceiling |
| `OP_AI_GATEWAY_CAPACITY_SETTLE_SECONDS` | 5 | §6.1 inter-level telemetry settle wait |
| `OP_AI_GATEWAY_ADMISSION_QUEUE_MAX_DEPTH` | 128 | §6.3 queue bound |
| `OP_AI_GATEWAY_BENCHMARK_SCHEDULE_DEFAULT_SECONDS` | 86400 | §7 scheduled-mode default cadence |
| `OP_AI_GATEWAY_INSTANCE_SCALE_COOLDOWN_SECONDS` | 60 | §10.4 how long the scaler leaves a host alone after a refusal for room or a failed start |
| `OP_AI_GATEWAY_AUDIO_REALTIME_MIN_FACTOR` | 1.2 | §10.8 the real-time gate's threshold (the audio ramp's too) |

See [Configuration](configuration.md) for the full variable list.

## 10. Model instances

A replicable runtime spec runs several processes of one model on one agent, each an
**instance** with an address of its own: `m` for instance 0, `m#k` for instance k ≥ 1
([ADR-090](../09-architecture-decisions.md#adr-090--model-instances-are-gateway-named-addresses-m-for-instance-0-mk-for-instance-k-and-the-agent-rewrites-the-child-model-in-place)).
To routing an instance is a candidate like any other. A candidate carries its index
(`MappingCandidate.Instance`), and the target built from it carries the instance address as
`ProviderModel` (`InstanceAddress`) and the gateway instance key `<mapping_id>#<k>` as
`Target.InstanceKey` (`InstanceKey`, `internal/routing/instances.go`), instance 0 included.
`RouteID` stays the mapping id, so usage, the opportunistic metrics, the capability and
streaming checks, the score and the voice lookups still key by mapping. The usage row records
the **base** provider model (`InstanceBase`, `internal/gateway/inference_complete.go`), so
analytics never split by instance. What is held per instance keys by the instance key: the
in-flight count, the live slot and an affinity pin's instance. The agent side (addressing,
admission, lifecycle) is
[Agent-Managed Model Runtime §4.8](agent-runtime-manager.md#48-instance-addresses-and-the-in-place-model-rewrite)
and [§5.8](agent-runtime-manager.md#58-instances-of-one-spec-siblings-burst-capacity-and-the-protected-floor).

A spec that did not opt in is routed exactly as before: its mapping is never expanded, never
judged by an instance cap, never sends `m#k` and never signals demand.

### 10.1 Instance candidates, expanded on every admission turn

`expandInstances` (`internal/routing/instances.go`) follows each instance-capable candidate with
one candidate per instance k ≥ 1 its agent reports **running**. The facts come from the
resolver's `InstanceSource`, in production `instanceSource`
(`internal/gateway/instance_source.go`) over the agent-features and runtime-status registries
and the mapping's spec. A mapping is instance-capable only on a `server_agent` application whose
agent is **known** to declare `runtime_instances` (an older agent beside a newer one, or one
whose features are not known yet, is never expanded) and whose spec is replicable; the feature
is checked first, so a mixed fleet's older agents cost no spec read. The spec is read through a
cache (5 s, a stale entry kept while a re-read fails, one read in flight per mapping, every read
bounded by 2 s). The running indexes come from the server's latest status snapshot: a row counts
only when it is this spec's and names the address this mapping sends for that index, so routing
never sends an address the agent does not serve, and an instance the agent retired or lost in a
restart is gone from the candidates at the next sample, with nothing to expire.

- **A starting instance is not a candidate.** A request routed to it would wait out its start,
  while a request parked in the queue takes whichever instance frees first and sees the new one
  once it runs.
- **Every candidate of a capable mapping, instance 0 included, carries the view's facts**
  (`InstanceCapable`, `InstanceParallelism`), so the capacity filter judges the candidates by
  the very view that produced them.
- **Expansion runs on every turn of the admission loop** (`resolveStandard`, the group walk and
  `selectPinned`): the mappings are read once, their running instances on each turn, so a request
  parked because every instance was busy is offered on its next turn an instance that started
  while it waited.
- **The instance-aware name lookups need nothing new.** The loaded state, the swap protection
  and the per-model runtime overlay (§3, §3.1) read the target's `ProviderModel`, which is the
  instance address, so each instance reads its own loaded state and its own active and queue
  figures.
- **An instance found gone is excluded** (`inference.Request.ExcludeInstanceKeys`) in the first
  pass of `selectCandidate` on every turn (§10.6).

### 10.2 Per-instance capacity and the queue

Filter 3 of §3 judges an instance candidate by its **own** in-flight count against the spec's
`instance_parallelism` (`underCap`, `resolver.go`; at least 1, `0` reads as 1), read from the
active-request registry, which counts every request per instance key beside its per-server
count (`activeRegistry.InstanceActivity`, `internal/gateway/active_requests.go`). The server's
`MaxConcurrency` and its session reservations say nothing about one instance of several that
share the server, so a candidate of a mapping without instances keeps the server cap (§6.2)
unchanged. Unlike that cap, an instance cap is always defined: with every candidate at its cap
and an admission controller wired, a pool that holds an instance candidate always reaches the
CP4 queue (§6.3, `atCapacityError`) — even when no mapping sets a `max_concurrency` — instead of
failing open. A request that finished releases its slot as before: its active-request row is
removed and the front waiter for its server is woken. That wakes a waiter even when the freed
slot belongs to another model on the server; the waiter re-checks and parks again, which costs at
most the queue's 250 ms recheck interval
([§11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)).

The voice pre-warm's priming synthesis is unbilled, but it is an in-flight request on its
instance (`ActiveRequest.InstanceKey`, `internal/gateway/voice_prewarm.go`), so the cap counts
it and a session's first turn is not sent to an instance busy priming as if it were free. Its
row is attributed to the ticket's caller (user, token, service) and names the ticket endpoint as
its request path, so the Active Requests view lists it to that user like their other requests.

### 10.3 The demand signal

The resolver hands its `DemandSink` a `routing.DemandSignal` (`instances.go`) when a request could
not get an instance because every candidate it could use was at capacity, at least one of them an
instance candidate (`instanceDemand`):

- **A request that parks** signals in `parkTurn`, the one park step of `resolveStandard`,
  `resolveGroupOnce` and `selectPinned`, after its deadline check and only while the queue has
  room for it (`AdmissionRoom.HasRoom`, `internal/gateway/admission_room.go`) — so **once per park
  turn**, never on the fail-open path a resolver without a queue takes, never for a request whose
  deadline has passed and never for one the queue is about to refuse as full. A group request
  parked on several at-capacity members signals once per turn for each member with instance
  candidates, by the member's own name; a walk never signals for a member it skipped.
- **A request that must not park** (`inference.Request.NoPark`: the voice-chat gate and the
  live-transcription ticket mint, §10.7) is served at once from the capped pool
  (`selectWithoutParking`: the least loaded instance, the whole pool when none is viable) and
  signals **once**, after the selection succeeded (`signalOverflow`); for a group, for the walk's
  first at-capacity member with instance candidates. A pinned request served on a busy instance
  of its pinned server signals once the same way (§10.10), whether or not a queue is wired.
- **A check-only resolve** (`inference.Request.CheckOnly`, the replay re-synthesis' pre-check)
  never parks and signals nothing: the request it checks for resolves, parks and signals on its
  own. A request that could not be served at all signals nothing either.

The signal names the gateway model (a group member's own name, never the group's), the coarse
flavor it was resolved under, `Live` for a live session, `ServerID` for a pinned request (the one
server that can serve it) and `MappingIDs` — the instance-capable mappings of the model that the
request passed every filter for (provisioning, endpoint, capability, voice, real time,
reachability), once each in candidate order, since an instance of any other mapping would not
serve it. `Signal` must not block: the request is about to wait, or to be served.

### 10.4 The instance scaler

`instanceScaler` (`internal/gateway/instance_scaler.go`) is the resolver's demand sink, one per
gateway process, wired in `gateway.New` whenever the resolver has an instance source. It starts
one more instance where routing would send the waiting request and leaves the fit to the agent
([ADR-092](../09-architecture-decisions.md#adr-092--the-gateway-scales-up-on-parked-demand-and-the-agent-decides-the-fit-the-agent-alone-scales-down)):

- **Single flight per model.** `Signal` starts a scale-up in the background and returns at once.
  A signal for a model whose scale-up is running with the same key — the same pin, the same
  mappings and the same flavor (`signalKeyOf`) — is folded into it. One with another key may not
  be served by it, so it is queued (one per key) and gets a pass of its own once the running one
  ends (`followUp`), unless an instance that pass started serves it (`signalServedBy`: on its pinned
  server, or anywhere for an unpinned signal, and of one of its mappings). A parked request signals
  again on its next turn anyway; the queue keeps a one-shot signal — the voice gate's, a pinned
  overflow's — from being lost. Every scale-up ends with the server's lifetime.
- **Host choice.** The hosts are the signal's mappings (every mapping of the model for the flavor
  when it names none), only on `ServerID` when it is set. A host is passed over when its
  application is not an agent's; when routing would not send it a request
  (`Resolver.CandidateServesNow`, `internal/routing/instance_scaling.go`: a selectable server, a
  reachable application, no benchmark — the same statement `selectCandidate` and a pin's check
  use); when the instance source does not expand the mapping there; at a ceiling — present
  instances (`starting` or `running`, instance 0 always counted) at `max_instances`, or at the
  mapping's measured real-time concurrency when its limit is `performance` (a measured `0`
  included; `resources` and `cap` are lower bounds, not ceilings); while it is held off after a
  refusal; and while **any** instance of the spec, instance 0 included, is starting. The rest are
  ranked by `Resolver.ScoreModelServers`, the score the resolver ranks with (a candidate it found
  not viable is asked last), and picked afresh before each ask, since an ensure can last as long as
  a start. Each host is asked at most once per scale-up.
- **The index rule.** The lowest k ≥ 1 that the agent reports in no state that keeps the index (a
  draining or stopped row's index is not free; a row resting at `crashed`, `start_failed` or
  `not_permitted` is — the agent keeps it only until the index is named again, routing never names
  it, and an ensure of it is the retry), that no ensure of this scaler is under way for, and whose
  address `m#k` is not another mapping's upstream model on the same agent (the agent resolves a
  literal upstream name first, so that ensure would start the other spec). None left below
  `max_instances` and 64 passes the host over quietly, with no hold (`instanceIndex`,
  `nextInstanceIndex`). The rule lives in `internal/gateway/instance_claims.go`
  (`specInstanceRows`, `otherMappingIndexes`, `instanceClaims`) and is **shared with the
  portal's manual start** (`POST /api/portal/mappings/{id}/runtime/start`,
  [ADR-095](../09-architecture-decisions.md#adr-095--manual-start-and-stop-are-transient-pin-is-the-persistent-override-and-a-stop-goes-highest-index-first-never-below-the-protected-floor)),
  which applies it with instance 0 included. The "ensure under way" set is one claim set per
  gateway process, built in `gateway.New` and handed to the scaler: an index is claimed right
  before its ensure and held past the ensure's success until the instance source (the scaler) or
  the agent's status (the manual start) reports the instance, or the ensure failed, so the two
  never ask an agent for one index at the same time. Each bounds that wait by 5 s; an instance the
  scaler started that does not show up within it keeps its claim, in the background, for one more
  such wait, because the agent already runs it and a manual start that took the index would ask
  for a running instance and report one more started. The scaler's pick claims nothing; an index a manual start claimed
  between the pick and the ask is not asked for, and the next pick gives the host its next free
  index without counting it as asked.
- **The ask.** `POST /ensure/m#k` through the provider's ensure route
  (`provider.RuntimeEnsurer`) with the target's upstream credential, bounded by the spec's startup
  timeout (agent default 30 s) plus 10 s.
- **Cooldowns.** `409 runtime.instance_no_capacity` holds the (server, mapping) off for
  `OP_AI_GATEWAY_INSTANCE_SCALE_COOLDOWN_SECONDS` (default 60) and asks the next host;
  `409 runtime.instance_demand_unknown` holds it off for 5 s only (a sibling's measurement
  normally lands within seconds) and asks the next host; any other failure holds it off for the
  cooldown and logs a warning. An ensure that the server's shutdown cut short says nothing about
  the host.
- **The routable wait.** After a successful ensure the scaler waits, at most 5 s, until routing
  **sees** the instance running — the instance source reports it, which needs the agent's next
  telemetry sample — subscribing to the server's status before it looks, so a sample in between is
  not missed. Only then does it wake as many requests parked on that server as the instance serves
  at once (one admission-queue release per `instance_parallelism`). Waking them earlier would make
  each of them find no free instance, signal again and ensure the same instance once more. An
  instance that never shows up wakes no one and holds the host off for 5 s.
- **No retry loop.** A scale-up ends once a host started an instance or none is left; parked
  requests then wait for the instances there are until their queue timeout, and the next demand
  signal is the next attempt. The scaler never stops an instance — the agent unloads an idle one by
  itself — and `min_instances` are the agent's to keep up.

### 10.5 Live slots per instance, and failover onto a sibling

audio.cpp serves one live session per process, so the gateway holds one live slot per
**instance**: `liveSessionRegistry` (`internal/gateway/live_session_registry.go`) keys by the
target's instance key, and N running instances of a replicable spec are N slots, while a mapping
without instances keeps its one (`<mapping_id>#0`). The registry is also the resolver's
`LiveSlotChecker`. In a pool that holds an instance candidate, a request that needs a free live
slot — a live session, and every transcription, buffered and `/details` alike, which the upstream
cannot serve while a live session holds the process (`needsFreeLiveSlot`) — finds a candidate
whose slot is held at its cap, so it goes to a free slot or parks for one, signalling live demand.
A pool without an instance candidate is not judged by its slots and keeps the previous answers:
the session's own acquire, or the buffered transcription's held check
(`internal/gateway/transcription_handler.go`), refuses it at once with
`503 transcription.live_busy`.

The selection reads the slots as a snapshot, so another session can take the chosen slot before
this one acquires it. `acquireLiveSession` (`internal/gateway/live_transcription_bearer.go`, the
one relay both the bearer endpoint and the portal's WebSocket loopback use) then **selects again**
for a target from an instance pool (`Target.InstancePool`). The lost slot is not excluded: its
instance still runs, the registry now reports it held, and the resolver passes over it like any
other held slot, which lets a parked session take it once it frees. The loop is one admission
(`AdmissionStart`, so a session that parks again waits out what is left of one queue timeout), is
bounded by 64 lost races, and answers `transcription.live_busy` when a selection hands back a
slot still held by the session it lost that slot to (no queue to park in, or no viable free slot).

### 10.6 A gone instance is re-selected once

The gateway routes from the last telemetry sample, so it can send a request to an instance the
agent retired a moment ago (idle scale-down, a lowered `max_instances`, a restart). The agent
router then refuses the address before anything reaches a child: `404 runtime.model_not_managed`
or `runtime.model_not_running`, `409 runtime.instance_no_capacity` or
`runtime.instance_demand_unknown` (`isInstanceGoneError`, `internal/gateway/instance_reselect.go`).
Every path that dispatches — the buffered and streamed translate paths, every relay through
`proxyNative` (passthrough, speech, images, image edit, transcription) and the bearer live
session — re-selects the same way:

1. **The once-rule** (`reselectable`): only an instance k ≥ 1 is re-selected, and only by a
   request that carries no exclusion yet. Instance 0's address is the one every mapping always
   sent, so its refusal is an answer about the model, not about a vanished instance.
2. **The lost attempt leaves first**: its active-request row is removed (a live session lets its
   slot go first), which frees its count on the instance and the server and wakes a parked request;
   the re-selection may itself park like any request.
3. **The request is resolved again** with the instance excluded (`withLostInstance`) and is
   registered on the instance it is sent to.

A request that cannot move — it was re-selected already, or its relay cannot take the new
instance, or its live audio can no longer be replayed — gets the gateway's own error for the
refusal (`provider.unavailable`), never the agent router's `runtime.*` envelope; one whose
re-resolve routing refuses gets that routing answer. A translated stream re-resolves from inside
the stream it has begun (`streamSession.reselect`): a refused re-resolve registers it back on the
instance it lost, and the stream ends with the original gone error. The voice-chat gate re-selects
on its ensure the same way (§10.7). The client never sees the agent's refusal.

### 10.7 Voice chat: the gate never parks, and one voice chat uses one TTS instance

The voice-chat co-load gate (`voiceCoLoadGate`, `internal/gateway/voice_chat.go`) and the
live-transcription ticket mint (`resolveLiveTarget` with `admit` false,
`internal/gateway/live_transcription.go`) answer a browser's ticket POST, so they resolve with
`inference.Request.NoPark`: the per-instance cap only *prefers* a free instance, and with none free
the gate takes the least loaded one at once and signals the demand for another (§10.3) — a voice
chat about to start is demand already known. Only the per-turn requests queue. The gate then
ensures the instance it **selected**; an instance k ≥ 1 the agent refuses as gone moves the leg
once, to a sibling selected with it excluded (`ensureVoiceLeg`), while `runtime.admission_blocked`
stays the co-load refusal and anything else the leg's unavailable code. The TTS pre-warm targets
the gate-time instance, which also becomes the speech leg's first preferred instance (§10.9).

When the speech leg's target is an instance of a replicable spec, a voice run synthesizes its
speech sections **one after another** (`voiceTTSConcurrency`, `internal/gateway/chat_runs_voice.go`:
`1` instead of the configured `VoiceTTSConcurrencyDefault`, 2). audio.cpp serves one request at a
time, so a second concurrent section only waited inside the process anyway, the real-time gate
(§10.8) keeps one instance ahead of playback, and a run's own second section is never in flight
beside its first, where it would read as demand for another instance. Each section prefers the
instance the leg ran on last, so the sections stay on one instance while it is free. A target
without instances keeps the configured concurrency.

### 10.8 Audio metrics in routing: the score term and the real-time gate

The audio benchmark stores a mapping's measured real-time factor (`audio_rate_x`) and the
concurrency its ramp kept above real time
([Telemetry §8.6](telemetry-usage-observability.md#86-audio-performance-benchmarks),
[ADR-093](../09-architecture-decisions.md#adr-093--audio-benchmarks-mirror-the-text-modes-a-real-time-threshold-and-a-concurrency-ceiling)).
Routing reads them from the mapping, so they apply whether or not the model is loaded:

- **The score term.** For a speech or transcription request (`audioRequest`), `metricTiebreak`
  adds `audioTiebreak(audio_rate_x)` = `clampBonus(rate, 10, 50)`: 10 points per × real time, at
  most 50 (`internal/routing/scorer.go`; `Route.Audio`). The whole tiebreak is then bounded by
  120 points, still below the 200-point error-rate penalty, and an unmeasured rate earns nothing.
  `ScoreModelServers` scores every mapping offered under `openai_audio` with the same term,
  also one its application offers under a text flavor too (scored once, whichever flavor lists it
  first), so the portal's ranking and the scaler's host order agree with routing.
- **The real-time gate.** A request that must keep up with real time
  (`inference.Request.RealtimeRequired`) drops every candidate whose **measured** rate is below
  `OP_AI_GATEWAY_AUDIO_REALTIME_MIN_FACTOR` (default 1.2, the factor the ramp judges a level by)
  in `filterRealtime` (`internal/routing/realtime.go`); an unmeasured candidate stays eligible, so
  a new host is usable before its first measurement. It is a hard gate that never fails open: a
  pool it empties is `ErrNoRealtimeCandidate`. It runs after the voice filter and before the
  admission parameters, so the request never queues on a server it may not use, in the plain
  path, in the group walk and on a server override (a server measured too slow is no better for
  being named). The token-affinity path does not apply it: a voice chat's ASR leg runs under the
  bare session principal, which has no pin, and a speech request never writes one (§4).
- **Where it applies.** The gate's ASR and TTS legs at ticket mint carry it, and so does every
  per-turn ASR and TTS request of a voice chat: the session marks its loopback request with
  `X-OP-Realtime-Required: 1`, which `/v1` honours only on the full internal loopback pair
  (`loopbackRouting`, `internal/gateway/auth.go`) — a client sending it could only narrow its own
  pool. The LLM leg is never gated. A refusal is `409 voice_chat.no_realtime_model`, its message
  naming the leg (`voice chat <leg> leg: …`): at the ticket mint from the gate, and in a turn's
  `error` frame when a model is re-measured slower mid-session (the ASR dial and the voice run
  add the leg, since `/v1` cannot know which leg it refused).

### 10.9 Voice instance stickiness

A voice chat keeps each leg's turns on the warm instance it already uses (`voiceStickiness`,
`internal/gateway/voice_sticky.go`). The session remembers, per leg (ASR, LLM, TTS), the gateway
instance key its last request ran on — before the first turn the instance the ticket's gate
selected — and every loopback request of that leg names it in `X-OP-Preferred-Instance`
(`inference.Request.PreferredInstanceKey`). `/v1` answers such a request with
`X-OP-Served-Instance`, the instance key it was routed to (`markServedInstance`), which becomes the
leg's next preference, so a leg that routing moved follows its new instance. Both headers act only
on the full internal loopback pair: from anyone else a preference would let a client choose an
instance and read instance keys back.

The preference is advisory and never refuses, parks or signals by itself (`preferredInstance`,
`preferScored`, `resolver.go`). It is honoured only for an instance of a replicable spec that is
still a candidate after every filter (the real-time gate and an exclusion as gone among them) and
under its cap, and only within the partition the plain selection settles on: the cap, the swap
protection and the loaded and starting partitions still decide which candidates are ranked, and
the preferred one then takes the score's place. A leg served by a mapping without instances is
never sticky (`stickyInstance`). The memory is the session's own and needs no `route_affinity`
row. A served header is written before the response, so a relay
that then moves the request onto another instance reports the first one, which the next turn's
preference misses and routing passes over
([§11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)).

### 10.10 Pinned requests on instances

A token-affinity hit (§4, `resolveAffinity`) and a server override (`resolveServerOverride`) are
**pinned** to one server and return before `selectCandidate`. Both pick their instance in
`selectPinned` (`resolver.go`), by one rule:

1. **Only the pinned server's instances of the pinned mapping** are considered, read afresh on
   every turn (`expandInstances`); a mapping without instances there is served on its instance 0,
   exactly as before.
2. **The preferred instance** — the one the pin names (`route_affinity.instance`), or a server
   override's `PreferredInstanceKey` (a voice chat leg of an overridden token) — when it is a
   candidate under its cap (a held live slot counts for a request that needs a free one); else
   **the least loaded instance under its cap** on that server (`pinnedChoice`, among equally loaded
   ones the first whose model is loaded).
3. **None free — overflow, or park.** A pinned request has never queued, so with every instance at
   its cap it **overflows** onto the preferred instance (the least loaded one when the preferred one
   is no candidate), among the instances whose live slot is free when it needs one, and waits inside
   that instance. Only a request that cannot be served that way **parks** — a live session, which
   takes a slot no other session may share, and a transcription when every live slot on the server
   is held (the upstream serves no transcription while a live session holds its slot) — in the
   queue for that server alone (`parkTurn`), offered every turn's instances again. So a pinned
   request overflows in exactly three cases: (a) it can share a busy instance — it is no live
   session and, if it needs a free live slot, one is free; (b) it would park, either kind, but must
   not (`NoPark`, `CheckOnly`); (c) it would park, either kind, but no admission queue is wired.
   In (b) and (c) with every live slot held it overflows onto the preferred instance among all of
   them. Either way the demand is signalled restricted to the pinned server
   (`DemandSignal.ServerID`): once on an overflow (`signalOverflow`, whether or not a queue is
   wired), once per park turn when parked, never for a check-only resolve.

A parked pinned request re-checks its server after every wait with the same gates it passed first
(`servesNow`): a pin whose server stopped being usable is passed over to the fresh selection
(without being deleted; the next request's own checks drop it if the server is still unusable),
and an override answers `ErrServerOverrideServerUnavailable`, unless it forces through an
unreachable server and keeps waiting there. The fresh selection after such a pass-over judges caps
and dates the pin it writes at the time the request woke, while its queue deadline still counts
from the request's admission start.

**The pin itself is never deleted for instance reasons.** A pin records the instance the request
was served on, on every fresh pin and on every hit (`refreshAffinity`); a request that waited
re-reads the row first and refreshes it only while it is still the pin it was served from, so a
pin another request repointed, or one that was deleted, while it waited is left as it is. A
request whose every instance on the pinned server it has already found gone
(`errPinnedInstancesGone`) is served by the fresh selection, excluding those instances, and the pin
stays where it is — an instance going away is no reason to move a session off its server — while
an override in that state has no host left (`ErrNoHealthyHost`). A group pin records the instance
its member was served on too (`upsertGroupPin`); the group walk does not read it back.

## 11. Cluster heads: the cluster gate

A llama.cpp RPC cluster head serves only once its cluster formed: its members started first,
then the head with the cluster-start mark, which only the gateway's cluster orchestration sends.
The agent refuses any other request for a head that has not formed (`runtime.cluster_not_ready`),
so the resolver asks a **cluster gate** (`routing.ClusterGate`, the gateway's
`clusterRoutingGate`) about every `server_agent` candidate's instance 0 on every selection turn.
The gate reads the mapping's spec through the instance source's spec cache, so a mapping that is
no head costs nothing beyond that cached read. A head is in one of three states:

- **Formed**: an ordinary candidate.
- **Parkable** (cold or forming): never dispatched while the request can wait. Selection sets it
  aside and treats it as at capacity, so the request parks (§6.3); the demand it signals names
  the head (`DemandSignal.ClusterHead`), and the gateway's demand fan-out hands it to the cluster
  orchestration instead of the instance scaler, which starts the cluster in the background, one
  start per head however many requests signal. When the start ends, formed or failed, every
  request parked for the head's server is woken (`admissionQueue.releaseAll`). The park is bound
  by the **cluster's own bound** — the longest a start may take: the configuration acknowledgement
  wait (30 s), the slowest member's startup timeout plus 10 s, for a `mesh` cluster the up to
  15 s its start waits for a member's NetBird policy written within that settle window to reach
  the peers (counted whether or not a write is pending, and also when the plan is not known yet:
  the bound is an upper bound), and the head's startup timeout plus 30 s, which also covers the
  formation — clipped by the head application's `timeout_ms`, not by
  `admission_queue_timeout_seconds`; a turn that
  parks on other candidates at their cap as well waits for the later of the two, and a request
  keeps the cluster's bound for its later turns once it parked for one (a plain model and a group
  alike). Cluster parks wait in the same global admission queue as every other park, so they count
  toward `admission_queue_max_depth`: a burst of requests for a cold head can fill the queue and be
  refused `routing.admission_queue_full`, and so can the other requests arriving meanwhile. Only a
  `timeout_ms` shorter than that bound can end a park while the cluster still forms
  (`routing.admission_queue_timeout`); the client's retry then finds it formed. A request that must not
  park (`NoPark`, `CheckOnly`), or a resolver without a queue, is served by a parkable head only
  when no running candidate is left; the voice-chat gate then starts the cluster itself through
  the orchestration.
- **Excluded** (cooling down after a failed start, after the watchdog stopped it for a lost
  member or after the head crashed, withheld by the runtime documents, blocked by a terminal
  cause, a member server not selectable or held by a benchmark): dropped. A crash records the
  agent's own code as the cause, or `runtime.cluster_head_crashed` when the exit carried none.
  When nothing else serves the model the request fails with the cluster's code (§8), never
  `routing.no_healthy_host`. The code stays the stable one (`runtime.cluster_start_failed`
  during a cooldown, `runtime.cluster_unavailable` otherwise); a head excluded for a failure the
  cluster recorded — the cooldown, a terminal block — carries that failure in its verdict, and
  the message names its cause and where it happened
  (`(cause: runtime.cluster_member_lost at member 0)`, `… at the head`). In a model group such a
  member is unavailable and the walk goes on.

  **Naming the cause in an inference refusal is deliberate.** The message may carry the
  recorded cause code and the member's **position**, never a server name: positions are the
  anonymous member identity the portal already shows a caller who may not see a member's
  server, and the cause codes are stable public error codes. With them an API client can tell
  a transient failure (a member loss, `runtime.cluster_member_lost`,
  `.cluster_member_unreachable`, or a crash of the head, `runtime.cluster_head_crashed`: retry
  after the cooldown) from a block that needs the operator (`.cluster_version_mismatch`,
  `.device_backend_mismatch`, `.rpc_device_count_mismatch`, `.rpc_unsupported_build`: no
  retry helps until the head's configuration changes). The cost is that an application client
  sees operator diagnostics such as `runtime.cluster_version_mismatch at member 0`; nothing in
  them names a host, an address or a setting.

Only an agent known to declare `rpc_cluster` is asked about at all (no other agent runs a head),
so a mapping on any other agent costs the gate no spec read; an agent whose features are not
known yet (it has not reported since the gateway started) is not gated, and a request reaching a
head there is handled on the dispatch path below. A sticky pin to a head that has not formed is
passed over and kept, so the fresh selection parks the request. A request that reached a head
in the race between its selection and a stop of the head (the agent's
`runtime.cluster_not_ready`, buffered or streamed, before any byte was
relayed) has the cluster started again — bounded by the request and its application's
`timeout_ms` — and is sent to the same head **once** more; a second refusal is its answer, and a
start that fails is answered with the cluster's own code (`runtime.cluster_start_failed`,
`.cluster_member_unused` or `.cluster_unavailable`, the cause in the message). Every refusal of
a head that reaches a client — `runtime.cluster_not_ready` or `.cluster_member_unreachable`,
through a relay that does not retry or a server override, which is not gated — is a **503** with
the agent's code, never `502 provider.unavailable`; the native relays forward the agent's error
envelope at its status. The model warmer skips heads, and Loads,
VRAM runs, the speed, capacity and both benchmark modes and the audio benchmark refuse a head
with `runtime.cluster_head_unsupported` (an application or server scope skips it as
`cluster_head`).

## Related chapters

- [API Compatibility & Inference](compatibility-and-inference.md) — how a
  client request becomes the `inference.Request` this chapter routes.
- [Security, Authentication & Authorization](security-auth-rbac.md) — the
  `ProvisioningGate` and per-token/service authorization consulted before a
  candidate is offered.
- [Telemetry, Usage Analytics & Observability](telemetry-usage-observability.md) —
  the `ServerTelemetry` this chapter scores against, and how it is produced.
- [Persistence](persistence.md) — the `Store` interface and its SQLite/
  PostgreSQL/memory implementations.
- [Agent-Managed Model Runtime](agent-runtime-manager.md) — `RuntimeSpec.Type`
  and per-kind probe-path derivation (§3.4), the volatile runtime-status
  registry the live per-model metrics and prefer-starting preference read
  (§10), the Models catalog's own live-state injection (§11.7), and the agent's
  side of model instances: addressing and the in-place rewrite (§4.8), burst
  admission and the protected floor (§5.8) and one lifecycle per instance (§6.1)
  ([ADR-090](../09-architecture-decisions.md#adr-090--model-instances-are-gateway-named-addresses-m-for-instance-0-mk-for-instance-k-and-the-agent-rewrites-the-child-model-in-place)–[ADR-094](../09-architecture-decisions.md#adr-094--a-pinned-request-chooses-an-instance-on-its-pinned-server-overflows-unless-it-needs-a-free-live-slot-and-a-voice-chat-leg-prefers-the-instance-it-ran-on-last)).
