# 5. Building Block View

Static decomposition, from containers (C4 Level 1) down to the backend and agent
components (C4 Level 2).

## 5.1 Level 1 — Containers

```mermaid
flowchart TB
    client["AI clients / browsers"]
    subgraph deploy["Deployment"]
        nginx["nginx (frontend image)<br/>serves SPA + path-split reverse proxy"]
        spa["Portal SPA<br/>React + TS + Vite + MUI"]
        gw["Gateway<br/>op-ai-gateway (Go)"]
        db[("PostgreSQL / SQLite")]
    end
    agent["Server-Agent<br/>op-ai-server-agent (Go)"]
    connect["gateway-connect<br/>op-ai-gateway-connect (Go)"]
    ai["AI server<br/>Ollama / llama.cpp / vLLM"]

    client --> nginx
    nginx -->|"/portal/*"| spa
    nginx -->|"/v1,/openai,/anthropic,/api/*"| gw
    spa --> gw
    gw --> db
    gw <-->|"dispatch + telemetry"| agent
    agent --> ai
    connect -->|"GET /v1/models, /anthropic/v1/models"| nginx
    gw -->|"or direct dispatch"| ai
```

| Container | Tech | Responsibility |
|---|---|---|
| **Gateway** | Go (`op-ai-gateway`) | Terminates client/inference APIs, portal/system/agent APIs; routing + dispatch; persistence; background reconcilers (certs, netbird token, energy, availability). |
| **Portal SPA** | React 19 + TypeScript + Vite + MUI | Administration, server/model management, analytics, chat playground. Served under `/portal/`. |
| **nginx (frontend image)** | nginx | Serves the built SPA and reverse-proxies backend paths (path-split mirrors the Vite dev proxy). |
| **Server-Agent** | Go (`op-ai-server-agent`) | Host/GPU/power/temperature/hardware telemetry; optional mesh-TLS proxy in front of the AI server. Imports nothing from the gateway. |
| **gateway-connect** | Go (`op-ai-gateway-connect`) | Client-side setup program run on a colleague's workstation: connects Claude Desktop, Claude Code and Codex to the gateway. Imports nothing from the gateway; downloaded from the portal ([§5.5](#55-level-2--gateway-connect-components)). |
| **Store** | PostgreSQL / SQLite (memory for dev) | All persistent state, behind one dialect seam. |

## 5.2 Level 2 — Gateway backend components

The backend is one Go binary; `internal/*` packages are its components.

```mermaid
flowchart TB
    cmd["cmd/gateway<br/>wiring, flags, -healthcheck, -license"]
    subgraph edge["Edge / HTTP"]
        gateway["gateway<br/>HTTP server, mux, handlers, auth wiring"]
        compat["compat<br/>OpenAI/Anthropic adapters"]
        apierror["apierror<br/>stable JSON errors"]
    end
    subgraph domain["Domain services"]
        account["account<br/>login, sessions, users, invites"]
        auth["auth<br/>tokens, bcrypt, policy"]
        totp["totp<br/>2FA"]
        portal["portal<br/>portal/system service boundary"]
        routing["routing<br/>resolver, scoring, capacity"]
        inference["inference<br/>provider-neutral model"]
        provider["provider<br/>Ollama / OpenAI-compat / Anthropic Messages / OpenAI Responses / Gemini generateContent / mock"]
        geminiwire["geminiwire<br/>Gemini wire types + neutral converters"]
        vendorauth["vendorauth<br/>vendor OAuth connect + refresh"]
        usage["usage<br/>usage events"]
        pricing["pricing<br/>vendor price table"]
        capture["capture<br/>payload capture"]
        netbird["netbird<br/>mesh peers/policies/token"]
        certissue["certissue<br/>CA + edge/mesh certs"]
        ping["ping<br/>ICMP reachability"]
        mail["mail<br/>SMTP"]
    end
    subgraph infra["Infrastructure"]
        store["store<br/>repos + migrations + dialect"]
        storeerr["storeerr<br/>shared error sentinels"]
        config["config<br/>env-first configuration"]
        tracing["tracing<br/>OTel decorators"]
        logbuffer["logbuffer<br/>ring buffer + SSE"]
        theme["theme<br/>external theme loader"]
        ttlcache["ttlcache<br/>TTL memoizer, invalidatable"]
    end

    cmd --> gateway
    gateway --> compat & apierror & account & auth & totp & portal
    portal --> routing & usage & capture & netbird & certissue & theme & pricing
    gateway & portal --> vendorauth
    gateway & portal --> ttlcache
    routing --> inference --> provider
    provider --> geminiwire
    account & portal & routing & usage --> store
    routing --> storeerr
    gateway --> logbuffer
    cmd --> config & tracing
    ping -. reachability .-> routing
    mail -. invites .-> account
```

| Package | Responsibility |
|---|---|
| `cmd/gateway` | Process entry: config load, dependency wiring per store driver, HTTP server start, background loops; the `-healthcheck` and `-license` subcommands. |
| `gateway` | HTTP server, route registration (public mux + agent mux), request auth, and all handler wiring (inference, portal, system, agent). The decision endpoints' emulated route (`decisions_emulation.go`: one structured-output call to an opted-in OpenAI subscription chat model or to a self-hosted chat model whose stored decision mode is `emulate`, the `X-OP-Decision-Emulated` mark, its usage row; [ADR-123](09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380)) lives here beside `decisions_handler.go` and `systemone_handler.go`. Per request it reads the routed mapping's reasoning levels (`reasoningFor`, uncached) and applies them on the translate path (`applyReasoningPolicy`) and on native passthrough (`rewriteNativeReasoningEffort`). |
| `compat` | OpenAI/Anthropic request/response compatibility adapters, and the pure decision translators: matrix A (`decisions.go`, OpenAI Decisions to System One), matrix B (`decisions_reverse.go`, the reverse) and the decision emulator (`decisions_emulation.go`: `BuildDecisionEmulation` turns an OpenAI Decisions body into one neutral chat request with a strict output schema, `ParseDecisionEmulation` turns the model's JSON back into the answer, [ADR-123](09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380)). |
| `apierror` | Stable JSON error response helpers (clients depend on predictable failures). |
| `account` | Auth + session + user management: login, session resolution, logout, set/change password, invite/list/update users, last-admin guard. |
| `auth` | Token authentication primitives; bcrypt password hashing/policy. |
| `totp` | TOTP 2FA enrollment and verification. |
| `portal` | The service boundary behind the portal/system APIs: current-user data, tokens, dashboards, model lists, server/application/mapping management, groups/projects/services/resource-groups, system settings, and the external **vendor accounts** ("Anbieter") CRUD + subscription connect + credential validation and the test-connection action, plus the dynamic model discovery (`RefreshVendorAccountModels`, `service_vendor_discovery.go`) with the account's model prefix and its listings, and the **sharing** model: the share-level lifecycle, management groups and resource-group links (`service_vendor_sharing.go`), the routing grant that lets a principal reach an account shared with it (`VendorAccountsForRouting`, `service_vendor_sharing_grant.go`) and the by-level authorization gates (`service_vendor_accounts.go`) ([External Vendor Accounts](cross-cutting/external-vendor-accounts.md)). For the preset vendors (the five OpenAI-compatible ones, x.ai, OpenRouter, Kilo, Google, Custom, and native Gemini) it validates and defaults the account's `base_url` and composes each probe and discovery URL from that root and the routing preset, handing `vendorauth` a plain URL ([§4.4](cross-cutting/external-vendor-accounts.md#44-openai-compatible-vendors), [§4.5](cross-cutting/external-vendor-accounts.md#45-native-google-gemini) for the native Gemini preset). It also owns the active usage pulls of the accounts the gateway can ask, an OpenAI subscription's and, through the preset's usage strategy, an OpenRouter or Kilo api key's ([§5.2](cross-cutting/external-vendor-accounts.md#52-active-pull-openai-subscription-openrouter-and-kilo-api-keys)). |
| `routing` | Candidate scoring, the mapping-based resolver, AI-server/routing repository interfaces, domain types (`AiServer`, `Application`, `ModelMapping`, `VendorAccount`), affinity, capacity/admission. The resolver's vendor-account candidate source turns an account the caller can reach (its own, or one shared with it through a resource group it is provisioned into, asked through the `VendorAccountEnumerator` seam whose nil is owner-only, never allow-all; [External Vendor Accounts §4.6](cross-cutting/external-vendor-accounts.md#46-routing-to-a-shared-account-the-pure-grant)) into a `Target`, for the accounts the caller's token has been opted in to (`TokenVendorPrefix`, [External Vendor Accounts §11](cross-cutting/external-vendor-accounts.md#11-per-token-vendor-access)). It also holds the pure-data **preset registry** of the preset vendors, the OpenAI-compatible ones and native Gemini (`vendor_presets.go`: default root, path prefix, validate strategy, model-id rewrite, usage strategy and the `Dialect` that picks the wire) and the `Target.OpenAIPathPrefix` it feeds ([ADR-052](09-architecture-decisions.md#adr-052--openai-compatible-vendors-are-presets-over-one-openai-client-a-stored-root-url-plus-a-registry-derived-path-prefix)). The reasoning unit (`reasoning.go`) owns the canonical level order, the mapping rule (`MapReasoningLevel`), validation, the probe-default rule, the fail-closed intersection across mappings and the covered-kind predicates (`KindUsesChatTemplateKwargs`, `EffectiveMappingKind`); it is pure and store-free ([Compatibility & Inference §9.2](cross-cutting/compatibility-and-inference.md#92-per-model-reasoning-levels)). |
| `inference` | The internal provider-neutral inference model. |
| `geminiwire` | A leaf package: the Google Gemini `generateContent` wire structs and the converters between them and the neutral `inference` model: `RenderRequest`, `ParseResponse` and `ParseStreamChunk` (outbound, built), with the inbound halves reserved for the future Gemini endpoint (#204). Includes the reversible tool-call-id codec that carries a function name and a `thoughtSignature` through the neutral `ToolCall.ID`. It imports **only** `inference` (pinned by the architecture tests) and returns a package-local result, because `provider` imports it, not the reverse ([ADR-054](09-architecture-decisions.md#adr-054--native-google-gemini-dialect-its-own-vendor-id-and-provider-kind-selected-by-the-preset-dialect-field-over-a-leaf-translation-package)). |
| `provider` | Provider client interface (incl. `ModelLister`), Ollama adapter, OpenAI-compatible adapter (vLLM/llama.cpp + the OpenAI api-key vendor path), the native **Anthropic Messages** client (translate for the `openai_*` flavors to any Anthropic account, plus a lossless native `/v1/messages` passthrough for `anthropic_messages` to an api-key **or** subscription account; the subscription's relay injects the Claude-Code system block, and both forward the client's `anthropic-beta`) and the **OpenAI Responses** translate client (the OpenAI subscription's), the native **Gemini** client (`GeminiClient`, `gemini.go`: `generateContent` / `streamGenerateContent` translated through `geminiwire`, `x-goog-api-key` auth, no redirect following, and a `ProxyNative` seam for the later passthrough; a `google_native` account's provider kind `vendor_gemini`, [ADR-054](09-architecture-decisions.md#adr-054--native-google-gemini-dialect-its-own-vendor-id-and-provider-kind-selected-by-the-preset-dialect-field-over-a-leaf-translation-package)), mock provider. The `/props` probe parser also extracts `reasoning_effort_levels` (the app-health loop in `cmd/gateway` writes them, gateway-side only), and the OpenAI-compatible adapter emits the applied level as `chat_template_kwargs`. |
| `vendorauth` | The vendor OAuth subsystem for the subscription path: PKCE, authorize-URL build, code/device-code exchange, token-set sealing and refresh, plus the model-independent credential-validation probes (valid / invalid / unverifiable) and the model-discovery fetchers (one list GET per credential kind, `ok` / `unverifiable`): four fixed-URL pairs and two pairs, one for the OpenAI-compatible vendors and one for native Gemini (`x-goog-api-key`, paged `/v1beta/models`), that take their URL from the caller, so this package knows no preset or vendor root; the active usage fetches follow the same split (the ChatGPT subscription's at a fixed URL, OpenRouter's key limit and Kilo's balance at a caller-composed one). All reverse-engineered vendor constants live here (VERIFY-LIVE); imports `capture` only ([External Vendor Accounts §3](cross-cutting/external-vendor-accounts.md#3-connect-flows-internalvendorauth)). |
| `usage` | Usage-event recording and aggregation inputs. |
| `pricing` | The vendor price table: an embedded, filtered LiteLLM snapshot (`litellm_snapshot.json`) or an admin-loaded list, plus per-model overrides; `Lookup` rules, `CostUSD` with the above-200k tier, `FilterLiteLLM`/`FromJSON`, `ParseOverrides`/`FormatOverrides`. A pure leaf package (no store or network); `portal` owns loading, storing and read-time pricing ([External Vendor Accounts §5.6](cross-cutting/external-vendor-accounts.md#56-cost-price-table-and-api-equivalent)). |
| `capture` | Opt-in payload capture (encrypted-at-rest or volatile-RAM), header redaction. |
| `netbird` | NetBird integration: peers, groups, policies, the gateway-managed PAT and its rotation. |
| `certissue` | Internal CA; edge (public) and mesh certificate issuance/rotation. |
| `ping` | Unprivileged ICMP reachability checks. |
| `mail` | SMTP delivery for invites/test mail. |
| `store` | Persistence: repository implementations, the versioned migration runner, the SQLite/PostgreSQL dialect seam. |
| `storeerr` | Shared store error sentinels (prevents `store`↔`routing` import cycles). |
| `config` | Env-first runtime configuration. |
| `tracing` | OpenTelemetry method-tracing decorators (generated), wired via the OTel global. |
| `logbuffer` | In-memory log ring buffer with live SSE streaming and level control. |
| `theme` | Loads and validates external, data-only themes from the themes directory. |
| `ttlcache` | A leaf package: the generic TTL memoizer (`Cache[T]`, with a generation-guarded `Invalidate` so a read already in flight cannot re-arm a just-invalidated value) behind every hot-path setting read. The gateway's `settingCache[T]` is an alias of it; `portal` uses it directly for the sharing switches the routing grant and the effective-level gates read ([External Vendor Accounts §7](cross-cutting/external-vendor-accounts.md#7-feature-flag-and-routing-mode)). It lives in its own package because `portal` may not import `gateway`. |

**The llama.cpp RPC cluster mode adds no package; it spans three**
([ADR-096](09-architecture-decisions.md#adr-096--llamacpp-rpc-cluster-mode-the-gateway-starts-members-first-and-stays-off-the-data-path-transport-and-network-are-chosen-per-cluster),
[Agent-Managed Model Runtime §3.7](cross-cutting/agent-runtime-manager.md#37-the-gateways-half-of-a-cluster)).
In `portal`: the head save checks, member planning, port allocation and read
view (`service_cluster.go`, `cluster_args.go` with the pinned build's option
table `llama_flags.go`), the derivation into the runtime documents
(`service_cluster_config.go`), the plan the orchestration reads
(`service_cluster_plan.go`), manual member specs (`service_rpc_members.go`), a
server's RPC settings (`service_server_rpc.go`), the binary inventory
(`service_binaries.go`) and the `op-gw-rpc-*` NetBird policy family
(`service_netbird_rpc_policies.go`). In `gateway`: the **cluster
orchestration** (`cluster_orchestrator.go`: the members-first start, stops,
cooldown and the reconciler pass), the **watchdog** (`cluster_watchdog.go`: the
telemetry follower that stops a head whose member was lost), the member usage
and session records (`cluster_usage.go`), the request path's cluster gate and
retry (`cluster_gate.go`), and the inventory ingest (`agent_ingest_binaries.go`).
In `routing`: the gate's interface and the three gate states
(`cluster_gate.go`). The orchestration's state lives in memory and is rebuilt
from telemetry after a restart.

**The sanctioned seam for a service → server callback.**
`gateway.ServerDeps.SetRuntimeConfigChangedHook func(func(serverID string))`
exists because `portalService` and the gateway `Server` are never in scope in the
same function: `buildRuntime` assigns the field where `portalService` is
available, and `buildGatewayServer` invokes it with `srv.PushRuntimeConfig`
immediately after `gateway.New` returns — so the `Server` never sees a
`*portal.Service`. The field looks like dead weight on `ServerDeps` and would be
deleted by a tidy-up; it exists solely to bridge that wiring-order gap. **Tried,
reviewed and rejected — do not re-attempt:** a `portal.UnwrapService(api API)
*Service` helper that reached through the generated OTel tracing decorator to
recover the concrete service from `srv.Portal`. It defeats the exact
`Portal portal.API` boundary the decorator exists to enforce; because
`api_tracing_gen.go` is generated, a template change or a second wrapping layer
would break the type assertion with **no compile error, only a nil at runtime**;
and it added permanent public API surface a later reader would treat as a
sanctioned escape hatch. It has been deleted. The same conduit carries
`SetBenchmarkReservationHook` and `SetVendorTokenRefresher`: the latter hands the
vendor model discovery the `Server`'s locked subscription-token refresh
(`srv.RefreshVendorSubscriptionTokens`, the refresh the dispatch itself runs under
its per-account lock), so "refresh models" can renew an expired subscription token
without the portal ever refreshing by itself and racing the dispatch for the
single-use refresh token.

**A per-server registry that `cmd/gateway` must prune needs an exported
constructor.** Without one, `gateway.New`'s internal nil-default fallback builds
an instance `cmd/gateway` never sees, so a `Retain` method — however correct —
runs against an object production never writes to and prunes nothing, silently:
everything compiles and the prune runs. Both `runtimeStatusRegistry` and
`agentFeaturesRegistry` therefore have exported constructors, are constructed
once in `main.go`, and are passed both into `ServerDeps` and into the
`agentRegistries` bundle whose `Retain(live)` runs at the end of each app-health
cycle. Each field of that bundle is declared as an **inline structural interface
with an explicit nil check**, for two reasons that are both needed: the concrete
type is unexported, and a nil *interface* cannot forward to a nil-safe receiver
the way a nil concrete pointer can. Pruning here is a memory bound, not a
correctness fix — server ids are 32 random hex characters and are never reused,
so a stale entry can never make a lookup return true for a live server.

## 5.3 Level 2 — Portal frontend

A single SPA under `gateway/frontend/src`: an app shell (`App.tsx`, topbar +
collapsible `NavSidebar`), feature views (Dashboard, Chat, Tokens, Activity,
Models, AI Servers, **Providers / "Anbieter"** (`VendorAccountsView`), Users,
Tools, System, NetBird, Logs, legal pages), shared
components, a **view registry** (`components/views.tsx`) as the single source
of truth for "who may see which view" — one entry per view id carries the
same `gate` function for both the nav item (`NavSidebar` filters with it) and
the routed content (`App.tsx` renders only if the gate holds, else falls back
to the dashboard), so nav visibility and content access can never diverge;
adding a view is one registry entry plus the `View` union member. Further:
an `api.ts` typed client (a barrel re-exporting the domain
modules under `api/` — auth, tokens, users, groups, resourceGroups, projects,
servers, services, models, usage, system, netbird, chat, vendorAccounts), a
`theme/` subsystem (MUI + CSS-variable bridge + `ThemeRoot`), and `i18n.ts`
(de/en). It talks only to the gateway HTTP APIs. The `providers` view is gated on
the `vendorAccountsEnabled` flag — threaded through `App.tsx` and `NavSidebar`
from `GET /api/portal/vendor-accounts/enabled`, which reports **four** booleans
(`module_enabled`, `subscriptions_enabled`, `sharing_enabled` and
`subscription_sharing_enabled`; the third gates the sharing controls of the Anbieter
page, the resource-group manager's vendor-accounts panel and the Groups page's
`can_manage_vendor_accounts` column, and the fourth the raise of a subscription account
to `shared`) — so the nav item and
the routed content are both hidden while the vendor-accounts module is off
([External Vendor Accounts §7](cross-cutting/external-vendor-accounts.md#7-feature-flag-and-routing-mode)).
Its create form offers the five OpenAI-compatible providers (x.ai, OpenRouter, Kilo,
Gemini, Custom) and "Google Gemini (native)" (`google_native`) beside OpenAI and
Anthropic: they are api-key only, so the
authentication select is hidden for them, and a **base URL** field (the preset's
default root as its placeholder, required for Custom) is shown at create and
read-only in the detail view, since the root is immutable
([§4.4](cross-cutting/external-vendor-accounts.md#44-openai-compatible-vendors)).
The Anbieter view is tiered by what the viewer may do with each account
(`vendorAccountAccess`: owner, co-manager or member, mirroring the backend's
authorization by share level): an owner who is an admin gets the share area
(`VendorAccountSharePanel`: the share level and the management groups; a personal
**subscription** account is offered the raise to `shared` only while
`subscription_sharing_enabled` is on, so with sharing itself on and that switch off
the share area is absent for it; with sharing off, the "sharing is off" notice
stands in as for any account) and the resource-group link (`VendorAccountResourceGroupsSection`), a co-manager the same view
minus what the backend refuses, and a member a read-only, minimal view
(`VendorAccountReadOnlyDetail`); a service's detail view gets the resource-group
self-service that provisions it into the groups offering shared accounts
(`ServiceResourceGroupsSection`), and the token editors widen the per-account opt-in to
the accounts shared with the creator
([External Vendor Accounts §8](cross-cutting/external-vendor-accounts.md#8-authorization-by-share-level),
[§11](cross-cutting/external-vendor-accounts.md#11-per-token-vendor-access)). The
backend is the gate; the portal only keeps from inviting a request certain to be
refused. The same flag decides whether the Dashboard mounts its "Anbieter — Nutzung & Limits"
section (`DashboardVendorUsage`, which reads the stored usage snapshots from the
vendor-accounts list and never calls a vendor,
[§5.4](cross-cutting/external-vendor-accounts.md#54-reading-it-and-what-is-deferred)).

Additions worth knowing when looking for code on this side:

- The `api.ts` barrel also carries a **`runtime` domain module**
  (`api/runtime.ts`) covering mapping-scoped launch specs, application-scoped
  co-residency and warnings, server-scoped GPU budgets, the file-mode report
  view, and the per-server live-status SSE subscription. In the AI-servers
  drill-down an application of type `server_agent` renders `RuntimeAdminSection`
  **instead of** `MappingSection` — same row-action label, only the destination
  differs — which is why that section must also cover the plain mapping CRUD
  `MappingSection` would otherwise have provided, and why a reader looking for
  the mapping editor on an agent-managed server will not find it. It covers it
  on its leftmost **model mapping** tab, rendering the *same* table and the
  *same* edit mask through two shared definitions —
  `components/shared/mappingColumns.tsx` and `components/MappingForm.tsx`,
  both also used by `MappingSection`. Which screen may WRITE which field is an
  ownership split, not a UI preference; it is specified in
  [`agent-runtime-manager.md` §11.4](cross-cutting/agent-runtime-manager.md#114-which-screen-owns-which-field).
  A shared
  `components/shared/ResourceFallback.tsx` (`resourceState()` +
  `<ResourceFallback>`) was extracted there as the canonical
  loading/error/stale-error/ready rendering for `useResource` call sites.
- **The llama.cpp RPC cluster screens** ([ADR-096](09-architecture-decisions.md#adr-096--llamacpp-rpc-cluster-mode-the-gateway-starts-members-first-and-stays-off-the-data-path-transport-and-network-are-chosen-per-cluster))
  live inside `RuntimeAdminSection` too. `ClusterHeadEditor.tsx` is the cluster
  part of the launch spec form (head switch, members in `--rpc` order, member
  mode, network, transport, the LAN acknowledgement and the args hints); the form
  owns its state and sends it with every save, because the spec PUT is a full
  document. `shared/clusterArgs.ts` mirrors the gateway's head save checks in the
  gateway's order, so the form refuses before the round trip while the gateway
  stays the authority. `shared/clusterCandidates.ts` reads the member
  candidates for the head binary the form has (per mapping, or per application
  for a spec not saved yet) and turns the gateway's verdicts into the picker's
  offer and each member's problem, and `shared/runtimeSpecTypeFlavors.ts`
  mirrors the llama.cpp branch of the gateway's Auto type detection
  (`routing.DetectRuntimeSpecType`) to decide when the cluster block shows.
  `ClusterProgress.tsx` (over `shared/clusterStatus.ts`)
  renders the head's `cluster_status` as a step progress, and
  `ClusterTotalCell.tsx` (over `shared/clusterTotals.ts`) the cluster totals with
  the head's own value beneath; both know a hidden member by its position only.
  The compact progress shows in the spec list's live-status column and on the
  head's row of the Live-Status tab, off the same head spec, which
  `shared/useClusterHeadRefresh.ts` re-reads every 10 s, at once on a status
  change, and every 1.5 s while the cluster forms or a Start just pressed there
  has not shown yet (one read in flight per head): the members run on other
  servers, whose status streams the page does not follow, so the orchestration's
  `cluster_status` is where their phases show.
  Two server tabs belong to it: **RPC** (`RpcMemberSection.tsx`: the server's RPC
  membership and consent, its manual member specs and the live member rows;
  hidden for a file-mode agent) and **Binaries** (`BinariesSection.tsx`: the
  inventory with an Execution column, version overrides and manual rows), whose
  entries, WSL ones included, `shared/BinaryPicker.tsx` offers to every binary
  field and fills the execution mode and distro from. The API modules are
  `api/rpcMembers.ts` and `api/binaries.ts`.
- **The live transcription client** (`gateway/frontend/src/components/chat/`, issue #266, [ADR-073](09-architecture-decisions.md#adr-073--portal-live-transcription-loops-back-through-the-public-v1audiotranscriptionslive-one-canonical-relay-that-resolves-admits-guards-and-bills-once)) is the portal's microphone-to-gateway streaming path. `captureWorklet.ts` (an `AudioWorkletProcessor`, bundled
  separately by Vite as `?worker&url`) takes the microphone as one channel, resamples it to 16 kHz and posts
  s16le PCM in ~100 ms batches, with its audio logic in the testable `livePcm.ts`; `liveTranscription.ts`
  (`createLiveSession`) mints the ticket, opens the `op-live-transcription` WebSocket, relays the batches as binary
  frames and `{"type":"end"}`, and parses the `delta`/`partial`/`done`/`error` frames; `liveSession.ts` is the
  pure reducer of the transcript (`delta` appends, `partial` replaces the current session's text, `done`
  finalizes); `useLiveTranscription.ts` owns a **recording** that outlives its connections (a bounded
  1 s / 2 s / 4 s reconnect, at most three in a row, only for a drop while still recording) and commits the finished
  transcript as one completed turn **without** a chat run. The store feeds it the `transcriptionStreaming` flag
  (`api.modelTranscriptionStreaming`, `GET /api/portal/model-transcription-streaming`, fail-closed), and
  `components/TranscriptionComposer.tsx` shows the file / record / **live** mode switch, offering *live* only for a streaming
  model. All of it is bilingual in `i18n.ts`. The gateway side is [Compatibility & Inference
  §3.8](cross-cutting/compatibility-and-inference.md#38-live-transcription-the-bearer-v1-endpoint-and-the-portal-websocket).
- **The diarized transcript view** (`gateway/frontend/src/components/DiarizedTranscript.tsx` and the `speaker_transcript` variant of the `ChatContentPart` union in `components/shared/chatContent.ts`, issue #295, [ADR-082](09-architecture-decisions.md#adr-082--diarized-transcription-a-one-shot-v1audiotranscriptionsdetails-relay-a-result-driven-speaker-view-with-no-capability-verdict-and-a-speaker_transcript-content-part)) renders a diarized transcription turn as who said what. The turn's answer is one `speaker_transcript` part and **no text part**, read by `speakerTranscriptOf` (persisted history is read, not trusted), so `ChatMessage.tsx`'s Copy, view-raw and pending-run guards and the chat title (`chatDoc.ts`) each read that part where they would read the text part. The **Diarized** checkbox is a transcription-settings control in `Chat.tsx` that sets the thread's `diarize`; live transcription is never diarized. The gateway side is [Compatibility & Inference §3.7 item 12](cross-cutting/compatibility-and-inference.md#37-openai-audio-transcriptions) and [§12](cross-cutting/compatibility-and-inference.md#12-in-portal-chat-playground).
- **The Voice Chat client** (`gateway/frontend/src/components/chat/` and `components/VoiceChatControl.tsx`, issue #312, [ADR-078](09-architecture-decisions.md#adr-078--voice-chat-one-orchestration-websocket-composes-the-three-v1-cores-as-a-server-side-state-machine-with-a-pause-tolerant-continuation-window-a-deferred-commit-and-a-playout-aware-half-duplex-gate)) is the portal side of the hands-free spoken conversation, and holds no orchestration logic: the gateway's state machine ([Runtime View §6.1.6](06-runtime-view.md#616-voice-chat-browser-websocket-per-chunk-live-asr-speculative-llm-deferred-commit-streamed-tts)) decides every turn. `api/voiceChat.ts` mints the ticket (`createVoiceChatTicket`) and, since issue #324, speaks one stored section again (`synthVoiceSection`: a binary POST through `requestBinary` to `POST /api/portal/voice-chat-synth`, which answers the clip and commits nothing, [ADR-080](09-architecture-decisions.md#adr-080--voice-chat-phase-3-several-ordered-spoken-sections-each-its-own-speech-leg-relayed-in-document-order-with-playback-and-microphone-controls-and-a-combined-system-prompt) (d)), which the not-stored placeholder of a section's block offers as a play control (`AudioResynthControl`, handed `ChatStore`'s `onResynthSection` through `Chat`, `ChatMessage` and `SpokenAnswer`, built from the thread's current speech model and voice and absent where no speech model resolves); `voiceSession.ts` (`createVoiceSession`) reuses `captureWorklet.ts` and `livePcm.ts` for the microphone (asking the browser for its own echo cancellation and noise suppression) and `speechPlayback.ts`'s `StreamingPcmPlayer` for the answer, opens the `op-voice-chat` WebSocket, streams PCM, sends the controls (`push_start`, `push_end`, `cancel`, `playback_done` when the player drains, which is what lets the gateway end its half-duplex drain at true playout, and, since phase 3 ([ADR-080](09-architecture-decisions.md#adr-080--voice-chat-phase-3-several-ordered-spoken-sections-each-its-own-speech-leg-relayed-in-document-order-with-playback-and-microphone-controls-and-a-combined-system-prompt)), `pause`, `resume` and `stop`, and, since issue #335, `mic_mute` and `mic_unmute`) and routes the nine down-frames (an `audio_delta` also names its `section`, which only attributes the live audio to its transcript block; the sections of an answer arrive as one ordered stream, so the one player plays them back to back). The player's `pause`/`resume` hold the audio not yet heard in order and never suspend the page's shared `AudioContext`; the output mute (`setMuted`) is the session's and is re-applied to each answer's player; the microphone mute (`setMicMuted`) disables the capture track and sends no PCM, and, since issue #335, sends the `mic_mute` control (`mic_unmute` when it ends) when the state actually changes, so the gateway keeps its ASR relay alive on silence of its own; and `playing` (audio actually being heard) is what the playback controls are shown for; `useVoiceChat.ts` owns **one** session for many turns, composes the live transcript (the finalized chunks plus the current partial), keeps the answer preview and reloads the chat thread at `audio_done`, because the gateway commits the turns and no frame carries a message id, and exposes the answer's controls (`pause`, `resume`, `stopSpeaking`, which cuts the answer short while the conversation goes on, where `stop` ends the conversation, `toggleMute` and `toggleMicMute`); `VoiceChatControl.tsx` is the toggle, the **listening indicator** (only `listening` is heard; every other state shows the muted microphone and what the system is doing instead, because the gateway discards the mic while the answer is spoken; it is sticky, so it stays in view over a long transcript and answer) and push-to-talk, beside push-to-talk two mute toggles that are there whenever a conversation is on, the microphone's (under which push-to-talk is closed and the indicator says the microphone is muted) and, since issue #326, the answer's speakers (so it can be set before the first answer and its state is seen between answers), plus a **playback-controls row** (pause/resume, stop speaking) drawn only while audio is being heard, inside a room of constant height that is there for as long as the conversation is on, so the row's coming and going moves nothing. `ChatStore` decides capability (the thread's own model chats; the transcription and speech models are the user's pick from the catalogue models the gateway says stream, through the two pickers of `VoiceChatControl` (issue #317), saved with the thread as `settings.voice_chat`, and fall back to the automatic pick when there is no pick or the pick is gone: the first such model that is **loaded** (both pickers mark a loaded model with the green dot of the chat's own model picker, from the same catalogue flags), else the first that streams (`voiceModels.ts`), a pick that is then **held** while its model still streams (issue #326: `stickyVoiceLegsOf` over `stickyAutoVoiceModel`, per leg and per open chat, so a model that merely becomes loaded later does not take it over, and for the speech leg a fresh pick starts from the model the saved voice was chosen for when that streams); the speech model's voice is a third field there (issue #318: the composer's `SpeechVoiceField` over `api.modelVoices` for the speech model that would speak, `useVoiceChatVoices.ts`; the pick, else a preset clone's first preset, else the model's default, `effectiveVoice`; saved with the model it was chosen for, `settings.voice_chat.voice_model`, and reconciled **in memory** with the model that speaks, `reconcileVoice`, which decides only the voice sent in the ticket and never writes the thread, [Runtime View §6.1.6](06-runtime-view.md#616-voice-chat-browser-websocket-per-chunk-live-asr-speculative-llm-deferred-commit-streamed-tts)), and the **voice system prompt** is a fourth (issue #314, [ADR-079](09-architecture-decisions.md#adr-079--voice-chat-phase-2-a-spoken-summary-marked-by-a-speak-tag-in-the-stream-is-spoken-concurrently-while-the-detail-streams-under-an-editable-per-thread-voice-prompt-with-a-per-answer-language): a multi-line field in a section collapsed by default (its toggle carries an "Edited" marker while shut when the thread's prompt is its own, not the built-in one), pre-filled with the built-in default, saved as `settings.voice_chat.system_prompt` only when edited, and flushed to the stored thread before a conversation starts because the backend reads it from there, where since phase 3 it is combined behind the thread's own system prompt); a text thread only) and, while a conversation holds the chat, refuses saves, send, edit and regenerate. All of it is bilingual in `i18n.ts` (`chatVoice*`, including a message for each `portal.voice_chat_*` refusal code; the 500 `portal.voice_chat_ticket_failed`, a failure a retry can get past, reaches the control as a dropped failure that carries its code, so it has its own sentence instead of the generic connection one). A stored assistant turn that carries `spoken_sections` is rendered by `ChatMessage.tsx` through `SpokenAnswer.tsx` as `[body][block]…[body]`: `shared/spokenSections.ts` (`segmentAnswer`) cuts each section out of the stored text at its rune span, and each becomes a collapsed, replayable block at its position (the reasoning block's `<details>` pattern, with that section's audio player, paired to it by order, or the not-stored placeholder in the summary line, expanded only when there is no body beside it); a turn committed before phase 3 carries the scalar `spoken_summary` instead and renders as one block above the body, as in phase 2 ([ADR-080](09-architecture-decisions.md#adr-080--voice-chat-phase-3-several-ordered-spoken-sections-each-its-own-speech-leg-relayed-in-document-order-with-playback-and-microphone-controls-and-a-combined-system-prompt), [ADR-079](09-architecture-decisions.md#adr-079--voice-chat-phase-2-a-spoken-summary-marked-by-a-speak-tag-in-the-stream-is-spoken-concurrently-while-the-detail-streams-under-an-editable-per-thread-voice-prompt-with-a-per-answer-language)).
- `RowAction.title` — the "why is this disabled" reason — is honoured on
  **both** rendering paths and is reachable by keyboard and screen readers, not
  only on pointer hover. `RowActionsCell` previously dropped it on the inline
  icon path, and `IconAction` spent its only tooltip on the action's label. It
  now takes an optional `title` and prefers it over `label` when both are set —
  the reason is strictly more informative than the name, which the icon and the
  `aria-label` already carry. Crucially, a **disabled** action uses
  `aria-disabled`, **not** the `disabled` attribute: a real `disabled` attribute
  is unfocusable and pointer-inert, so the tooltip explaining the refusal reached
  only mouse users — the one place the UI says *why* an action is refused was
  announced to nobody using a keyboard or screen reader (issue #26). With
  `aria-disabled` the control stays focusable, and the reason rides a
  **persistent**, visually-hidden element wired through `aria-describedby` — in
  the accessibility tree at all times, so a screen reader reads it the instant
  the control takes focus, rather than ~100ms later when the Tooltip's hover
  delay would elapse (a `describeChild` Tooltip alone associates its text only
  while open, too late for the focus announcement). The Tooltip carries the same
  text for sighted users on hover and focus, with `describeChild` so it never
  competes with the accessible **name**, which stays the `label`. Because the
  control is no longer inert, `IconAction` drops `onClick` when disabled (the DOM
  no longer swallows the click) and reapplies the disabled look itself (greyed,
  no ripple, no hover affordance). Seven direct call sites plus `RowActionsCell`'s
  inline path go through `IconAction`, so this is one component, not a sweep; the
  enabled path's behaviour is unchanged.

## 5.4 Level 2 — Server-Agent components

| Package | Responsibility |
|---|---|
| `agent` | The agent run loop, version, and orchestration of collection + reporting. |
| `collector` | Host (gopsutil, including available memory), GPU (nvidia-smi/rocm-smi/ioreg), the per-process VRAM measurers (NVIDIA compute-apps, Windows PDH, and on Linux beside NVIDIA's an AMD measurer, DRM fdinfo with KFD sysfs as its fallback, all keyed by (vendor, index)) and the host-RAM measurer (build-tag split per platform), power, CPU-temperature, and hardware-inventory collectors (the latter with the `vulkaninfo` Vulkan ordinal mapping); optional inference `/metrics` scraper and loaded-model lister. |
| `client` | HTTP and WebSocket senders that push telemetry to the gateway. |
| `sample` | Telemetry sample shaping. |
| `trust` | Gateway trust store (CA handling) for outbound TLS. |
| `certinstall` | Fetches/installs mesh certificates for the local AI server. |
| `proxy` | The TLS-terminating reverse proxy in front of the AI server (`cert_mode=proxy`). |
| `runtime` | The [agent-managed model runtime](cross-cutting/agent-runtime-manager.md): launch-spec wire types, the admission policy, the agent-local security policy, the process manager, the log ring buffer, the router, both config sources, the features client, the redacted report builder, and the driver. |
| `rpcrelay` | A leaf package: the byte relay in front of a llama.cpp RPC cluster member in relay transport — the allowlist checked on accept before any read, the dial on the first byte, one forwarding session per member, keepalive and the stall signal ([Agent-Managed Model Runtime §3.6](cross-cutting/agent-runtime-manager.md#the-relay)). |
| `config` | Agent configuration (env `OP_AGENT_*`, config file, flags). |
| `transfer` | The storage-server transfer document: its wire types (mirrored byte for byte by the gateway), the ETag-conditional gateway source with its on-disk cache, the driver that applies a pushed or fetched document to its consumers and merges their reports, and the `Consumer` interface. Imports only `gwapi` ([Storage Servers §8](cross-cutting/storage-servers.md#8-the-transfer-document-and-reports)). |
| `storage` | The storage-server role: the packages and manifests inside the storage directories, upload sessions and the listener (TLS per connection, mesh-or-loopback plaintext), the Hugging Face client and imports, the shared install path (intent, rename, manifest), deletes, the copy grants it serves (with the shared rate limiter), staging hygiene and the periodic inventory rescan. A `transfer.Consumer`; every filesystem access goes through an `os.Root` ([Storage Servers §7-13](cross-cutting/storage-servers.md#7-the-storage-catalog)). |
| `install` | The copy-target role: pulls a copy job's files from a storage listener into `<install dir>/.staging/<job>`, resumably and verified against the gateway manifest, extracts a binary's archive to exactly the document's listing, reserves space, and renames the tree onto the final path computed from its own config. It keeps the **install ledger** (two-phase records with every file's SHA-256, beside the runtime cache), verifies an installed binary's whole package for the runtime's local policy (`InstalledBinaryVerifier`, which `runtime` declares and `main` wires, so `runtime` does not import `install`), reports the installed-package inventory and carries out installed-package deletes. A `transfer.Consumer` ([Storage Servers §16-§19](cross-cutting/storage-servers.md#16-copy-jobs)). |
| `cacheseal` | A leaf package: the AES-256-GCM seal of one cache value under an agent-key subkey, shared by the runtime-config cache and the transfer-document cache. |
| `pkgfmt` | A leaf package: package and path name validation, the complete inspection of a binary's `zip` or `tar.gz` archive (entry and size limits, refused shapes, SHA-256 and CRC-32 per file), its extraction to an exact listing through an `os.Root`, and the package digest. |
| `resumable` | A leaf package: an append-only file whose SHA-256 state is checkpointed with its offset, so an upload or download resumes after a crash with the same final hash. |
| `diskspace` | Free-space and volume lookup and per-volume space reservations; used by the disk telemetry collector, the storage role and the copy-target role. |
| `hostpower` | The `server-agent hostpower` mode for a Proxmox VE host: attributes the host's RAPL package energy to VMs and serves each VM its counter over virtiofs trees and an optional HTTP endpoint, optionally over TLS 1.3 with a self-signed certificate the guest pins by SHA-256 ([ADR-115](09-architecture-decisions.md#adr-115--vm-cpu-power-via-a-host-attributed-synthetic-rapl-tree-over-virtiofs), [ADR-116](09-architecture-decisions.md#adr-116--hostpower-transports-a-colon-free-windows-virtiofs-tree-and-an-http-endpoint-that-identifies-the-vm-by-bridge-port-or-per-vm-token), [ADR-118](09-architecture-decisions.md#adr-118--hostpower-http-over-tls-13-with-a-self-signed-server-certificate-the-guest-pins-by-sha-256)). |
| `helper` | The root-only `server-agent helper` mode on Linux: serves the top-level RAPL counters and the SMBIOS memory modules over a Unix socket that only the configured agent uid may use (`SO_PEERCRED`), so the agent itself runs unprivileged ([ADR-117](09-architecture-decisions.md#adr-117--a-root-only-agent-helper-serves-rapl-counters-and-dimms-over-a-peer-checked-unix-socket-so-the-linux-agent-runs-unprivileged)). |

The RPC cluster member side spans three packages: in `runtime`, the member
kind's command line, cache and readiness (`rpc_member.go`), holds, reservations
and the member routes' manager half (`rpc_hold.go`), the head guard and its
pre-exec probe (`cluster_head.go`), the exit classification (`rpc_classify.go`)
and the device tokens and backend resolution (`cluster_devices.go`); in `agent`,
the relay set (`rpc_relay.go`), the direct-mode connection observer
(`rpc_observer.go`), the head-domain resolver (`rpc_identity.go`), the merged
`rpc` telemetry block (`rpc_telemetry.go`) and the binary inventory
(`binaries.go`); in `collector`, the per-process established-connection
listing (`conns.go`); and `rpcrelay` above.

`internal/runtime` is modelled on `internal/proxy` (focused files) and is worth
naming file by file, because two of its properties are what make the component
analysable at all:

| File | Holds |
|---|---|
| `types.go` | The runtime-config wire types and their parser (tolerant of unknown fields, hard-fails a duplicate spec id, silently drops a dangling co-residency pair). |
| `policy.go` | The admission decision — the co-residency (pair) rule, per-GPU budgets, the host-wide RAM pool, process limit, victim selection with its grace window and role-aware order — as **pure functions over snapshots** (the snapshot carries the instant and the grace window, so the policy itself reads no clock): no clocks, no I/O, no goroutines, no logging. This is why it is the most heavily tested part, and why anything needing a clock or a syscall belongs in the manager instead. |
| `policy_local.go` | The agent-operator boundary: the binary allowlist, permitted directories, and placeholder expansion. |
| `manager.go` | Child processes, reconciled against desired state by a **single serialized owner goroutine** with the proxy manager's generation discipline, so a late process exit can never clobber its successor. |
| `router.go` | The single HTTP listener and both proxy paths. |
| `config_client.go` | The gateway conditional-GET source (mirroring `proxy.RoutesClient`) plus the atomic on-disk last-good cache; and the local-file source in file mode. |
| `features_client.go` | The gateway's declared feature list, ETag-conditional. |
| `logs.go` | A bounded per-process stdout/stderr ring buffer — local-only today, but present from the start so the later log-streaming sub-project need not touch process startup. |
| `driver.go` | The top-level object wiring all of it into the agent's main loop behind `Deps.RuntimeDriver`, symmetric with `Deps.ProxyDriver`. |

The package name shadows the standard library's `runtime`, so importers alias it
(`runtimectl`). Its only allowed module-internal import is `internal/gwapi` — see
[Architecture Tests](cross-cutting/architecture-tests.md).

## 5.5 Level 2 — gateway-connect components

`gateway-connect/` is the third Go module (`op-ai-gateway-connect`, go 1.26,
`CGO_ENABLED=0`, dependencies `golang.org/x/term`, `x/text`, `x/net` (IDNA)
and the indirect `x/sys`). It
imports nothing from the gateway or the agent and replaces the former Python
setup scripts. One generic binary per OS/architecture is configured by a
separate, downloaded `gateway-connect.json`
([ADR-124](09-architecture-decisions.md#adr-124--gateway-connect-generic-binary--downloaded-url-config-no-code-signing)).
Applications are pluggable *targets*: adding one is a new package and one
registry line in `main.go`.

| Package | Responsibility |
|---|---|
| `main.go`, `main_signal.go`, `signals_*.go` | Wiring; signal handling that restores the terminal and, when a prompt (token, line or menu) is waiting for input, exits 130 at once, otherwise cancels the run and waits up to 5 s so file transactions finish whole. |
| `internal/cli` | Flag parsing, the interactive menu, `status` and the `<target> <action>` dispatch. Global flags `--url --config --timeout --dry-run`; target flags are declared per target. |
| `internal/connectcfg` | Locates and parses `gateway-connect.json` (`--config` → next to the resolved executable → current directory) and resolves the URL (`--url` → file → prompt). The file is untrusted input. |
| `internal/gwurl` | URL normalisation and validation: HTTPS, or HTTP on loopback only; no userinfo, query or fragment. |
| `internal/gatewayapi` | HTTP client for `/v1/models` and `/anthropic/v1/models` (bearer or `x-api-key`, timeout, **no redirects**); maps 401/403 to the "token rejected" error. `FlavorOpenAI` serves the Codex catalog. |
| `internal/prompt` | Masked token input (raw terminal; one `*` per character; aborts when raw mode is unavailable instead of echoing), menu and yes/no prompts. |
| `internal/fsx` | Private atomic writes (0600; Windows ACL through `icacls`), snapshot comparison with a per-write concurrent-edit re-check, backup directories with a description file named by the caller (`state.json` for the Claude targets, `restore-info.json` for Codex), rollback. |
| `internal/jsonobj` | Insertion-order-preserving JSON object with a Python-identical encoder, so user-edited files such as `claude_desktop_config.json` keep their key order. |
| `internal/claudecat` | Shared Claude model-catalog logic for both Claude targets: fetching, alias detection, short names, `Loaded`/`MTP` labels, ordering. |
| `internal/targetutil` | Helpers shared by the targets (user errors, path expansion, snapshots, JSON helpers, status detail). |
| `internal/cliversion` | Finds a client CLI on the injectable `PATH` (Windows: native `.exe` only) and reads `<cli> --version` (no shell, 5 s timeout, first `x.y.z`). Informational only: the targets warn, never refuse. |
| `internal/target` | The `Target` interface (`ID`, `Title`, `Supports`, `Flags`, `NeedsCredentials`, `Status`, `Setup`, `Switch`, `Update`; an action can be declared unsupported so the menu hides it), the optional `Preflighter` (`PreflightSetup`: checks the URL and the application before the token prompt), and a test fake. |
| `internal/target/claudedesktop` | Config-library profile, `_meta.json`, `deploymentMode`, alias manifest `~/.claude/desktop-gateway-models.json`. |
| `internal/target/claudecode` | `settings.json` managed keys, `modelPicker`, embedded Anthropic reference descriptions, the on/off switch with `gateway-switch-state.json` (new behaviour, no Python reference), and the warning for a `claude` on `PATH` older than 2.1.242 (setup, update; the version also in the status detail). |
| `internal/target/codex` | Native Codex locator (macOS: `/Applications` and `~/Applications` app bundles before `PATH`), `app-server --stdio` (`config/read`, `config/batchWrite`), `debug models`, catalog build, staged validation in a private temporary `CODEX_HOME` (a copy that could not be removed is reported, as it holds the token), `codex --version` for the status detail and for the outdated-CLI hint a CLI rejection (catalog validation, `debug models`, a `config/batchWrite` JSON-RPC or transport error; not a non-ok write status, which is a managed-settings refusal, and not a timeout) carries (run in its own temporary `CODEX_HOME` too, as even `--version` creates `tmp/arg0…` there), switch state; backups `gateway-setup-…` (setup, switch) and `model-catalog-sync-…` (update) with `restore-info.json`. |
| `internal/version` | The `Version` constant on a single line: the builder reads it with `sed` for the manifest, and the program compiles it in (no `-ldflags -X`). |

Backend side: `internal/gateway/connect_binaries.go` serves the builder output
([§7.7](07-deployment-view.md#77-gateway-connect-distribution)); the portal side
is `ConnectAppsSection.tsx` in the API-Tokens view.
