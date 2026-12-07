// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { type Fetcher, request, subscribeSSE } from './transport';

// 'server_agent' (agent-runtime-manager feature): the gateway routes to a
// server-agent-managed router instead of a directly-configured upstream --
// see api/runtime.ts for the per-mapping launch specs this type unlocks.
// 'stable_diffusion_cpp': an image-generation server (stable-diffusion.cpp /
// sd_server). The application form defaults its API flavors to the coarse
// 'openai_images' alone, but that is a form default, not a property of the
// type: the backend stores whatever flavors the operator ticks. See
// applicationTypeDefaults.ts for why its stock defaults (health mode, API
// flavors, timeout) would break it and are overridden per-type.
// 'audio_cpp': a speech-synthesis server (audio.cpp / audiocpp_server), the
// same kind of form default: 'openai_audio' alone and a 10-minute timeout,
// and a health path of /health (the stock /v1/health answers 404 there), under
// the stock health_path mode, since it has a real GET /health.
// 'vllm_sr': an operator-run vLLM Semantic Router (Engine mode); it serves
// POST /v1/systemone only, so the form defaults to the 'decisions' flavor, and
// its models and health are read from GET /v1/systemone/models.
// 'strata': an operator-run Strata (`strata serve`, or the desktop app's LAN
// share, which serves only /v1/models among its GET routes), so health, the
// loaded models and the context window are all read from GET /v1/models.
export type ApplicationType =
  | 'ollama'
  | 'vllm'
  | 'llama_cpp'
  | 'llama_swap'
  | 'litellm'
  | 'server_agent'
  | 'stable_diffusion_cpp'
  | 'audio_cpp'
  | 'vllm_sr'
  | 'strata';
export type ApplicationScheme = 'http' | 'https';
export type ApplicationStatus = 'active' | 'disabled';

export type ApplicationHealthMode = 'always_reachable' | 'health_path' | 'model_sync';

export type PortalApplication = {
  id: string;
  server_id: string;
  type: ApplicationType;
  port: number;
  scheme: ApplicationScheme;
  endpoint: string;
  // Optional path suffix appended to the application URL (empty = none).
  app_path_suffix: string;
  // Whether an upstream API token is stored (the token itself is never returned).
  api_token_set: boolean;
  // Header the token is sent under; empty = "Authorization: Bearer <token>".
  api_token_header: string;
  api_flavors: string[];
  priority: number;
  weight: number;
  timeout_ms: number;
  affinity_ttl_seconds: number;
  admission_queue_timeout_seconds: number;
  status: ApplicationStatus;
  always_reachable: boolean;
  health_check_path: string;
  health_check_mode: ApplicationHealthMode;
  // 0 = follow the system-wide health_check_interval_seconds; > 0 = custom cadence.
  health_check_interval_seconds: number;
  // Per-endpoint serving mode for Codex (/v1/responses) and Claude Code
  // (/v1/messages): disabled | translate | passthrough (replaces the old
  // native_* booleans).
  responses_mode: EndpointMode;
  messages_mode: EndpointMode;
  // The /v1/decisions and /v1/systemone modes (only effective while the
  // decisions flavor is ticked). Always present on the real wire DTO;
  // optional here so existing fixtures compile unchanged, and an absent value
  // reads as the defaults (auto / passthrough).
  decisions_mode?: DecisionsMode;
  systemone_mode?: SystemOneMode;
  // The operator's opt-in to asking a capable upstream (llama.cpp only) for
  // live per-token timings on streamed /v1/responses. Always present on read;
  // the two request shapes below make it optional, because absent there means
  // something a `false` cannot say.
  responses_live_timings_enabled: boolean;
  // Optional upstream status path the gateway polls to learn which models are
  // loaded (empty disables it); format selects the parser (auto/openai/
  // llama_swap/llama_cpp).
  loaded_models_path: string;
  loaded_models_format: string;
  // Optional upstream path GET to learn context size (llama.cpp /props); empty = off.
  context_probe_path: string;
  // Auto-update metrics: run a benchmark on a schedule + learn speed opportunistically
  // from real traffic. interval 0 = off/unset.
  benchmark_schedule_enabled: boolean;
  benchmark_schedule_interval_seconds: number;
  opportunistic_metrics_enabled: boolean;
  // Gateway-managed TLS proxy-listen port (P4 HTTPS switch); 0 = not yet
  // assigned (the gateway auto-assigns it). Not user-editable in the portal UI.
  proxy_listen_port: number;
  // The operator's opt-out from the gateway-guided TLS proxy (migration 70).
  // When true the gateway opens no proxy listener for this application and
  // never changes its scheme; proxy_listen_port is then guaranteed to be 0.
  proxy_excluded: boolean;
  reachable: boolean;
  last_checked_at: string | null;
  created_at: string;
};

export type PortalApplicationListResponse = { data: PortalApplication[] };

export type CreateApplicationRequest = {
  type: ApplicationType;
  port: number;
  scheme: ApplicationScheme;
  api_flavors?: string[];
  priority?: number;
  weight?: number;
  timeout_ms?: number;
  affinity_ttl_seconds?: number;
  admission_queue_timeout_seconds?: number;
  status?: ApplicationStatus;
  always_reachable?: boolean;
  health_check_path?: string;
  health_check_mode?: ApplicationHealthMode;
  health_check_interval_seconds?: number;
  responses_mode?: EndpointMode;
  messages_mode?: EndpointMode;
  // Absent keeps the stored value on an update (a create takes the defaults,
  // auto / passthrough); an explicit "" is refused. decisions_mode
  // 'passthrough' is refused for the llama_cpp type (400
  // application.decisions_passthrough_unsupported, 409 ..._conflict when the
  // stored type is the offender), so the form never sends that pair.
  decisions_mode?: DecisionsMode;
  systemone_mode?: SystemOneMode;
  // Absent is NOT the same as false. Absent on a create takes the type's own
  // default (true for llama_cpp, false otherwise); absent on an update keeps
  // the stored value, except that the backend CLEARS a stored true whenever
  // the resulting type cannot honour it. An explicit true against an
  // incapable type is refused outright -- 400 when the body also carries
  // `type` (which this form's buildBody always does), 409 when it does not --
  // and that refusal fails the WHOLE save, so the form omits the key rather
  // than ever sending an impossible pair. See ApplicationSection's buildBody.
  responses_live_timings_enabled?: boolean;
  loaded_models_path?: string;
  loaded_models_format?: string;
  context_probe_path?: string;
  app_path_suffix?: string;
  // Write-only upstream API token: omit = none, a value = set it.
  api_token?: string;
  api_token_header?: string;
  benchmark_schedule_enabled?: boolean;
  benchmark_schedule_interval_seconds?: number;
  opportunistic_metrics_enabled?: boolean;
  // Gateway-managed; omit to auto-assign (0).
  proxy_listen_port?: number;
  // Participation in the gateway TLS proxy. OMITTING it is not the same as
  // sending false: absent lets the backend normalize an https-with-no-proxy-port
  // create into the excluded state (the pre-flag encoding), while an explicit
  // false is a request to PARTICIPATE and is refused for that shape.
  proxy_excluded?: boolean;
};

export type UpdateApplicationRequest = {
  type?: ApplicationType;
  port?: number;
  scheme?: ApplicationScheme;
  api_flavors?: string[];
  priority?: number;
  weight?: number;
  timeout_ms?: number;
  affinity_ttl_seconds?: number;
  admission_queue_timeout_seconds?: number;
  status?: ApplicationStatus;
  always_reachable?: boolean;
  health_check_path?: string;
  health_check_mode?: ApplicationHealthMode;
  health_check_interval_seconds?: number;
  responses_mode?: EndpointMode;
  messages_mode?: EndpointMode;
  // Absent keeps the stored value on an update (a create takes the defaults,
  // auto / passthrough); an explicit "" is refused. decisions_mode
  // 'passthrough' is refused for the llama_cpp type (400
  // application.decisions_passthrough_unsupported, 409 ..._conflict when the
  // stored type is the offender), so the form never sends that pair.
  decisions_mode?: DecisionsMode;
  systemone_mode?: SystemOneMode;
  // Absent is NOT the same as false. Absent on a create takes the type's own
  // default (true for llama_cpp, false otherwise); absent on an update keeps
  // the stored value, except that the backend CLEARS a stored true whenever
  // the resulting type cannot honour it. An explicit true against an
  // incapable type is refused outright -- 400 when the body also carries
  // `type` (which this form's buildBody always does), 409 when it does not --
  // and that refusal fails the WHOLE save, so the form omits the key rather
  // than ever sending an impossible pair. See ApplicationSection's buildBody.
  responses_live_timings_enabled?: boolean;
  loaded_models_path?: string;
  loaded_models_format?: string;
  context_probe_path?: string;
  app_path_suffix?: string;
  // Write-only upstream API token: omit = keep the stored token, "" = clear, a value = replace.
  api_token?: string;
  api_token_header?: string;
  benchmark_schedule_enabled?: boolean;
  benchmark_schedule_interval_seconds?: number;
  opportunistic_metrics_enabled?: boolean;
  // Gateway-managed; omit to keep the stored value.
  proxy_listen_port?: number;
  // Participation in the gateway TLS proxy; omit to keep the stored decision.
  // Sending it on every save would restate — and on a hidden control, clear —
  // an opt-out the operator never touched, so the form only sends it when the
  // checkbox actually moved (see ApplicationSection's seed-diff).
  proxy_excluded?: boolean;
};

export type PortalModelMapping = {
  id: string;
  application_id: string;
  gateway_model_name: string;
  app_model_name: string;
  status: ApplicationStatus;
  created_at: string;
  gen_tokens_per_second: number;
  prompt_tokens_per_second: number;
  load_time_ms: number;
  context_size: number;
  // The two-state FOLD of the "mtp"/"vision" capability rows: true only for a
  // "yes" row, so a "no" row and a MISSING row both read false. They cannot
  // express the third state -- that is what `capabilities` below is for.
  is_mtp: boolean;
  vision_capable: boolean;
  // Every DETERMINED capability row for this mapping, mirroring the backend's
  // ModelMappingDTO.Capabilities -- the SAME ModelServerCapability shape the
  // model-servers rows carry, reused rather than re-declared so the two cannot
  // drift. Alphabetical by capability, always an array and never
  // undefined/null (empty when nothing has been determined).
  //
  // The absence of an entry is UNKNOWN, and reading these rows instead of the
  // folded booleans above is what lets MappingForm offer three honest states
  // and state any of them (see capability_verdicts).
  capabilities: ModelServerCapability[];
  energy_wh_per_token: number;
  metrics_locked: boolean;
  metrics_source: string;
  metrics_updated_at?: string | null;
  max_concurrency: number;
  recommended_concurrency: number;
  gen_tokens_per_second_at_capacity: number;
  // True when the mapping's effective API flavors (its launch spec's on a
  // server_agent application with a spec, else the application's) name
  // openai_images and neither openai nor anthropic -- the rule the gateway's
  // refusals apply, so a run that sends the mapping a chat prompt (the context
  // probe, speed, capacity, both, vision) is refused for it. ADVISORY: the
  // backend reports false when it could not read the spec, and the refusal
  // itself fails closed. Always present on the real wire DTO; optional here so
  // existing fixtures compile unchanged.
  images_only?: boolean;
  // images_only's speech twin: true when the mapping's effective API flavors
  // name openai_audio and neither openai nor anthropic, so the same chat-prompt
  // runs are refused for it (`benchmark.audio_only`). A list naming both
  // openai_images and openai_audio is both. Same advisory contract and the
  // same optionality as images_only.
  audio_only?: boolean;
  // The same twin for decision models: true when the mapping's effective API
  // flavors name decisions and neither openai nor anthropic, so every
  // chat-prompt run is refused for it (`benchmark.decisions_only`). Same
  // advisory contract and optionality as images_only.
  decisions_only?: boolean;
  // The route POST /v1/decisions takes for this mapping: "" when its flavors do
  // not list decisions or the effective mode needs a verdict it lacks,
  // otherwise translate, passthrough or disabled. Advisory and always present
  // on the wire; optional here like decisions_only.
  decisions_route?: DecisionsRoute;
  // The same for POST /v1/systemone (#373 phase 4). Advisory, optional here.
  systemone_route?: SystemOneRoute;
  // The audio performance metrics (#340), written by the audio measurement a
  // speed, capacity or both run takes on a speech or transcription mapping and
  // editable like the text metrics above, under the same metrics_locked:
  // audio_rate_x is the single-stream rate in seconds of audio per wall
  // second, audio_ttfa_ms the time to the first audio (speech) or text
  // (transcription), and audio_realtime_concurrency the last level of the
  // concurrency ramp whose slowest stream still kept up with real time. That
  // count is one result with audio_concurrency_limit, why the ramp stopped:
  // "performance" makes it a measured ceiling (0 = not real-time even alone),
  // "resources" and "cap" a lower bound, and "" means no ramp ran, so the
  // count means nothing. 0 is "not measured" for the other two.
  // audio_metrics_updated_at is when a run or an edit last wrote them.
  // Optional, like images_only, so existing fixtures compile unchanged; read
  // through shared/audioMetrics.ts, which takes an absent value as unknown.
  audio_rate_x?: number;
  audio_ttfa_ms?: number;
  audio_realtime_concurrency?: number;
  audio_concurrency_limit?: string;
  audio_metrics_updated_at?: string | null;
  // The stored reasoning row (ModelMappingDTO.Reasoning), absent when there is
  // none: unknown, or "automatisch" with nothing probed yet -- except on a
  // Strata mapping, which then reports its built-in levels (source 'builtin').
  // Empty `levels` is an explicit "kein Reasoning". A llama_cpp_props row's checked_at moves only
  // when the probed levels change, so it is when they were detected.
  reasoning?: MappingReasoning;
};

/** The canonical reasoning levels, lowest first (routing.ReasoningLevelOrder). */
export type ReasoningLevel = 'off' | 'minimal' | 'low' | 'medium' | 'high' | 'xhigh' | 'max';

export type MappingReasoning = {
  levels: ReasoningLevel[];
  // '' when no default is set: a request naming no level sends none.
  default: ReasoningLevel | '';
  // 'manual' or 'llama_cpp_props' for a stored row; 'builtin' (read-only,
  // never stored) for a Strata mapping without a row, whose built-in levels
  // apply. A string so a future source still reads.
  source: string;
  checked_at?: string;
};

/**
 * The reasoning half of a mapping create/update. Absent leaves the stored row
 * alone. 'levels' writes `levels`/`default` as a manual row no probe
 * overwrites, 'none' a manual row with empty levels ("kein Reasoning"), 'auto'
 * deletes the row so the /props probe's value applies again; 'auto' is
 * accepted on every mapping, 'levels'/'none' only on a
 * llama_cpp/vllm/llama_swap/strata one (400 mapping.reasoning_unsupported_kind
 * elsewhere). Invalid levels are a 400 mapping.reasoning_invalid with a
 * German message.
 */
export type MappingReasoningInput = {
  mode: 'auto' | 'levels' | 'none';
  levels?: ReasoningLevel[];
  // Optional: absent stores no default.
  default?: ReasoningLevel;
};

export type PortalMappingListResponse = { data: PortalModelMapping[] };

// The three states a capability control can be in and send. '' is UNKNOWN and
// it is a real value, not a placeholder: in the store, unknown is the ABSENCE
// of a row, so there is no third verdict -- '' asks for the row to be deleted
// (or, on a create, for none to be written).
export type CapabilityVerdictInput = 'yes' | 'no' | '';

export type CreateMappingRequest = {
  gateway_model_name: string;
  app_model_name: string;
  status?: ApplicationStatus;
  gen_tokens_per_second?: number;
  prompt_tokens_per_second?: number;
  load_time_ms?: number;
  context_size?: number;
  // LEGACY. Plain booleans, so an unset `false` cannot be told from a control
  // nobody looked at and only `true` writes a row -- state a NEGATIVE verdict
  // through capability_verdicts instead.
  is_mtp?: boolean;
  vision_capable?: boolean;
  energy_wh_per_token?: number;
  metrics_locked?: boolean;
  max_concurrency?: number;
  recommended_concurrency?: number;
  gen_tokens_per_second_at_capacity?: number;
  // A capability's verdict, stated outright and keyed by capability name.
  // 'yes'/'no' writes a `manual` row, '' writes none. A capability named here
  // wins over the legacy boolean above and over the backend's MTP name
  // heuristic. The vocabulary is open (any capability name is accepted), with
  // one narrowing keyed on the (name, verdict) PAIR: 'live_progress': 'no' and
  // either verdict on 'speculation_observed' are a 400, because a `manual` row
  // would permanently outrank the only writer entitled to establish them.
  // 'live_progress': 'yes' stays accepted (it is the translate path's only
  // opt-in for an upstream no probe writes a verdict for), and '' always
  // resets. MappingForm sends 'mtp' and 'vision' only, so no form can produce
  // that refusal.
  capability_verdicts?: Record<string, CapabilityVerdictInput>;
  reasoning?: MappingReasoningInput;
};

export type UpdateMappingRequest = {
  gateway_model_name?: string;
  app_model_name?: string;
  status?: ApplicationStatus;
  gen_tokens_per_second?: number;
  prompt_tokens_per_second?: number;
  load_time_ms?: number;
  context_size?: number;
  // LEGACY, and the COMPATIBILITY path rather than the one to use: these are
  // compared server-side against the two-state FOLD of the stored rows, where
  // a verdict of 'no' and a MISSING row are both `false`. So an unconditional
  // `vision_capable: false` writes nothing -- which is deliberate (it is what
  // stops a client that submits every field on every save from minting a
  // permanent operator verdict), and it is also why they cannot state a
  // negative or reach unknown at all. MappingForm sends neither.
  is_mtp?: boolean;
  vision_capable?: boolean;
  energy_wh_per_token?: number;
  metrics_locked?: boolean;
  max_concurrency?: number;
  recommended_concurrency?: number;
  gen_tokens_per_second_at_capacity?: number;
  // The audio metrics (#340), each written only when present, like the text
  // metrics above. The real-time concurrency and its limit are one pair: a
  // count needs one of the three limits beside it, and a limit of "" clears
  // both, so it is sent alone. Anything else is a 400
  // mapping.metric_invalid, the code an invalid text metric answers too.
  audio_rate_x?: number;
  audio_ttfa_ms?: number;
  audio_realtime_concurrency?: number;
  audio_concurrency_limit?: string;
  // The AUTHORITATIVE per-capability field, keyed by capability name, and the
  // only one that can express all three states:
  //
  //   'yes'/'no' -> the operator's verdict, written as a `manual` row when it
  //                 differs from the STORED ROW (a missing row counts as
  //                 different, which is what makes unknown -> 'no' a real
  //                 transition rather than a silent no-op).
  //   ''         -> DELETE the row, returning the capability to unknown --
  //                 the only way back out of a `manual` verdict, which
  //                 outranks every probe and the vision benchmark for as long
  //                 as it stands.
  //   absent     -> no statement at all, so a save made for an unrelated
  //                 reason cannot touch the capability.
  //
  // It rides on this same PATCH rather than on a DELETE of its own, and that
  // is what makes a reset stick: MappingForm seeds once and never re-syncs, so
  // a reset applied by a separate request would be undone by the operator's
  // next unrelated edit. Naming a capability here AND sending its legacy
  // boolean is a 400 (two statements about one row, read by two different
  // rules), as is a value outside the three above, and as is stating a reserved
  // (name, verdict) pair: 'live_progress': 'no' (a `manual` row would
  // permanently and silently disable the application's own
  // responses-live-timings switch, on a different endpoint) or either verdict on
  // 'speculation_observed'. 'live_progress': 'yes' stays accepted, and '' always
  // resets, so a row an older build stored stays correctable. MappingForm sends
  // 'mtp' and 'vision' only, so no form can produce that refusal.
  //
  // A `null` on the booleans could not have carried the third state:
  // is_mtp/vision_capable are optional, so `{vision_capable: null}` is
  // indistinguishable from an absent key.
  capability_verdicts?: Record<string, CapabilityVerdictInput>;
  reasoning?: MappingReasoningInput;
};

export type SyncResult = {
  added: number;
  disabled: number;
  unchanged: number;
  conflicted: number;
};

// A model's global visibility (model_settings.visibility). "shown" is listed +
// directly requestable; "hidden" is unlisted but still directly requestable;
// "locked" is unlisted AND only reachable via a group.
export type ModelVisibility = 'shown' | 'hidden' | 'locked';

// Per-endpoint serving mode for the two coding-agent APIs (Codex /v1/responses,
// Claude Code /v1/messages): 'disabled' = not served, 'translate' = converted to
// /v1/chat/completions (lossy), 'passthrough' = proxied raw to the native path.
export type EndpointMode = 'disabled' | 'translate' | 'passthrough';

// POST /v1/decisions (OpenAI Decisions, #373 phase 2): the EndpointMode values
// plus 'auto' (the default), which takes the model's verdicts to choose: the
// native upstream path when it answers OpenAI Decisions, else translation to
// System One.
export type DecisionsRoute = '' | 'translate' | 'passthrough' | 'emulate' | 'disabled';

// 'emulate' (#380) answers on the model's chat completions with a JSON-schema
// constrained prompt; only for kinds decisionEmulationOffered() accepts.
export type DecisionsMode = 'auto' | EndpointMode | 'emulate';

// POST /v1/systemone (#373 phase 4): 'auto' (the default) passes through when
// the model answers System One and otherwise translates to OpenAI Decisions
// when the model answers that; 'translate' always converts to OpenAI
// Decisions (refused for llama_cpp and vllm_sr). For vllm_sr, auto behaves
// like passthrough.
export type SystemOneMode = 'auto' | 'passthrough' | 'translate' | 'emulate' | 'disabled';

// The route POST /v1/systemone takes for a mapping; '' when it has none.
export type SystemOneRoute = '' | 'passthrough' | 'translate' | 'emulate' | 'disabled';

// How a group's members are walked: the manual priority order, or fastest
// measured generation speed first.
export type ModelGroupMemberOrder = 'priority' | 'speed';

// What happens when no candidate reaches the group's min_tokens_per_second
// floor: report an error, or continue without the minimum.
export type ModelGroupMinSpeedFallback = 'error' | 'ignore';

// One ordered member of a model group: a gateway model NAME (loose reference).
// Array order in PortalModelGroup.members is the priority (index 0 = highest).
export type ModelGroupMember = { member_gateway_name: string };

// A priority-failover model group offered to clients as a synthetic model.
// Requesting the group name routes to the first available member. Visibility is
// NOT a member attribute — it lives on the model (see setModelVisibility).
export type PortalModelGroup = {
  id: string;
  gateway_model_name: string;
  display_name: string;
  status: ApplicationStatus;
  failover_mode: string; // "sticky" | "climb_up"
  // The group NAME's own visibility (a group name is itself a gateway_model_name).
  visibility: ModelVisibility;
  members: ModelGroupMember[];
  // Subgroup-traversal strategy ("depth" | "breadth" | "round_robin", default
  // "round_robin") governing the order in which a member subgroup's own models
  // are flattened into this group's failover candidate list.
  traversal: string;
  // Restrict selection to members with an already-loaded candidate; if none is
  // loaded the restriction is dropped for that request.
  loaded_only: boolean;
  member_order: ModelGroupMemberOrder;
  // How much faster a member must be before a speed-ordered climb_up group
  // leaves its pinned member. Always present on a read group (the server
  // applies its own default of 20 when a create/update omits it).
  climb_speed_margin_percent: number;
  // Minimum measured generation speed a candidate must reach to count as
  // available; 0 means the floor is off.
  min_tokens_per_second: number;
  min_speed_fallback: ModelGroupMinSpeedFallback;
};

export type PortalModelGroupListResponse = { data: PortalModelGroup[] };

export type CreateModelGroupRequest = {
  gateway_model_name: string;
  display_name?: string;
  status?: ApplicationStatus;
  failover_mode?: string;
  visibility?: ModelVisibility;
  members: ModelGroupMember[];
  traversal?: string;
  loaded_only?: boolean;
  member_order?: ModelGroupMemberOrder;
  // Omit to apply the server's default margin (20); an explicit 0 means "no
  // margin — any faster member wins". Never send 0 for an unset field.
  climb_speed_margin_percent?: number;
  min_tokens_per_second?: number;
  min_speed_fallback?: ModelGroupMinSpeedFallback;
};

// Partial update (omitted fields left unchanged server-side; a present `members`
// replaces the whole ordered set).
export type UpdateModelGroupRequest = {
  gateway_model_name?: string;
  display_name?: string;
  status?: ApplicationStatus;
  failover_mode?: string;
  visibility?: ModelVisibility;
  members?: ModelGroupMember[];
  traversal?: string;
  loaded_only?: boolean;
  member_order?: ModelGroupMemberOrder;
  // Omitted leaves the stored margin unchanged; an explicit 0 means "no
  // margin — any faster member wins". Never send 0 for an unset field.
  climb_speed_margin_percent?: number;
  min_tokens_per_second?: number;
  min_speed_fallback?: ModelGroupMinSpeedFallback;
};

// One row of the dashboard's "Live Model Routes" table: a self-hosted route
// (id = the mapping id, provider = the application type, host = the server) or one
// of the principal's own vendor-account models (id = account id + ':' + model,
// provider = the vendor, host = the account name, model = the PREFIXED gateway
// name). Vendor rows are owner-scoped and arrive only while the vendor-accounts
// module is enabled.
export type PortalRoute = {
  id?: string;
  model: string;
  provider: string;
  host: string;
  status: 'active' | 'watch' | 'standby';
};

export type ModelOption = {
  id: string;
  display_name: string;
  flavors: string[];
  // True when this model is currently loaded on at least one reachable
  // application (requestable without waiting for a load). loaded_on names the
  // servers where it is loaded.
  loaded?: boolean;
  loaded_on?: string[];
  // Count of reachable applications that currently OFFER this model (a real model
  // via its active mappings, or a group via its offerable members). 0 = unknown.
  offered_on_count?: number;
  // Count of servers offering this model whose managed spec currently reports the
  // "starting" lifecycle state (i.e. the model is mid-load on that server).
  loading_on_count: number;
  // On a token-scoped listing: the real model behind a generated alias row (the row's `id` is the
  // name the token offers). Absent on every other row.
  original_model_id?: string;
  // The model's global visibility (default "shown"). Only meaningful for a real
  // model; a group row (is_group) has no visibility control.
  visibility?: ModelVisibility;
  // True when this "model" is actually a model group (synthetic offered name).
  is_group?: boolean;
  // The reasoning levels the model offers (canonical order) and the level the
  // gateway sends when a request names none -- absent when the model has no
  // default, so nothing is sent and the backend's own default applies. The
  // whole object is absent when the model has no levels.
  reasoning?: { levels: string[]; default?: string };
  // True when this model — and, for a group, EVERY offered member — is
  // vision-capable (accepts image input). The backend AND-aggregates this
  // across all offering mappings/members (fail-closed).
  vision?: boolean;
  // True when this model — and, for a group, EVERY offered member — GENERATES
  // images (serves /v1/images/generations). Independent of `vision`, which is
  // whether it ACCEPTS them: an image generator takes a prompt and emits an
  // image, a vision model takes an image and emits text. Same fail-closed
  // AND-aggregation in the backend (ModelDTO.Image).
  //
  // OPTIONAL, like `vision`: a fixture that omits it derives `image === false`,
  // which is what keeps every pre-existing non-image test meaningful.
  image?: boolean;
  // True when this model — and, for a group, EVERY offered member — may be the
  // target of an image EDIT (POST /v1/images/edits): the composer offers
  // attaching a source image to an image model only when this is set. DERIVED in
  // the backend, never recomputed here: each mapping derives it from its `image`
  // verdict unless an operator opted it out (an `image_edit: no` capability
  // row), and the listing ANDs it across mappings (ModelDTO.ImageEdit). The
  // gateway's routing gate reads the same derivation, so the composer never
  // offers an edit the gate would refuse. Independent of `image`: an opt-out
  // lowers `image_edit` and leaves `image` true.
  //
  // OPTIONAL, like `image`: a fixture that omits it derives `image_edit ===
  // false`, the fail-closed reading.
  image_edit?: boolean;
  // True when this model — and, for a group, EVERY offered member — SYNTHESIZES
  // speech (serves /v1/audio/speech). The speech twin of `image`: the chat reads it
  // to switch an empty thread's composer to a text-to-speech turn and to offer an
  // openai_audio-only model in its picker at all. It is the backend's own fold of
  // the (speech, yes) verdict, fail-closed like `image` (ModelDTO.Speech); the
  // client never recomputes it. Independent of `image` and `vision`.
  //
  // OPTIONAL, like `image`: a fixture that omits it derives `speech === false`,
  // which is what keeps every pre-existing non-speech test meaningful.
  speech?: boolean;
  // True when this model — and, for a group, EVERY offered member — TRANSCRIBES
  // speech (serves /v1/audio/transcriptions). The speech flag's twin: the chat
  // reads it to switch an empty thread's composer to a speech-to-text turn and to
  // offer an openai_audio-only model in its picker at all. It is the backend's own
  // fold of the (transcription, yes) verdict, fail-closed like `speech`
  // (ModelDTO.Transcription); the client never recomputes it. Independent of
  // `image`, `speech` and `vision`.
  //
  // OPTIONAL, like `speech`: a fixture that omits it derives `transcription ===
  // false`, which is what keeps every pre-existing non-transcription test
  // meaningful.
  transcription?: boolean;
  // True when this model is a voice-CLONE speech model (audio.cpp task "clone"):
  // it REFINES `speech` without changing it. A clone model stays `speech: true`
  // (the direct /v1/audio/speech endpoint serves it), but the chat picker excludes
  // it, because a text-only speech composer cannot supply the reference voice a
  // clone model needs and every send would fail (#252). It is the backend's own
  // fold (ModelDTO.SpeechClone) — the INVERSE of the `speech` fold, an OR across
  // mappings/members, fail-open — and the client never recomputes it.
  //
  // OPTIONAL and fail-open: a model that omits it (an unknown task, or an agent
  // too old to report the verdict) derives `speech_clone === false` and stays
  // offered — only a KNOWN clone model is hidden.
  speech_clone?: boolean;
  // True when this voice-CLONE speech model has configured PRESET voices, so it is
  // usable without a reference voice and the chat offers it after all (#301): the
  // picker keeps it and the speech composer opens for it, drawing the voice from
  // the preset list. It is the backend's own fold (ModelDTO.SpeechCloneVoices) —
  // true only when EVERY clone-audio mapping of the model has presets, so a
  // reference-only clone or a mixed model stays excluded — and the client never
  // recomputes it. Meaningful only together with `speech_clone`: the offer rule is
  // `speech && (!speech_clone || speech_clone_voices)`.
  //
  // OPTIONAL and fail-closed: a model that omits it derives `speech_clone_voices
  // === false`, so a clone model stays hidden unless the backend vouches for it.
  speech_clone_voices?: boolean;
  // True when this speech model — and, for a group, EVERY offered member — accepts a
  // natural-language VOICE DESCRIPTION (voice design): the chat's speech composer then
  // offers a description field and a speech run sends its text upstream as the
  // OpenAI-style `instructions`. It is the backend's own fold of the
  // (speech_voice_design, yes) verdict, an AND across mappings like `speech`
  // (ModelDTO.SpeechVoiceDesign); the client never recomputes it. No probe sets it:
  // the operator's manual yes on the mapping is the only source (sglang_omni, e.g.
  // Ming-3.0-tts-0.5B).
  //
  // OPTIONAL and fail-closed: a model that omits it derives `speech_voice_design ===
  // false`, so the composer shows no description field and the run sends none.
  speech_voice_design?: boolean;
};

// The per-model sd-server image options GET /api/portal/model-image-options
// returns (the aggregate across the servers that offer the model; the backend's
// ModelImageOptionsDTO). EVERY field is optional, INCLUDING the inner fields of
// size_limits and defaults, because the backend omits (omitempty) whatever it
// does not know: it drops an inverted or unstated size axis, and a default unless
// every serving server agrees on it. So a partial object (maxima without minima,
// one default) or an absent size_limits/defaults is valid wire. An absent value
// means "unknown", never "none" and never 0: the chat falls back to its static
// Phase 1b-i superset (see optionsOr in chat/chatDoc.ts) and treats an unstated
// bound as unbounded. The backend guarantees that a size axis it DOES state has
// min <= max and no negatives, so a consumer need not re-validate one. Note that
// clip_skip and seed legitimately carry -1 ("model default" / "random"), so a
// default is "reported" whenever it is present, whatever its value.
export type ImageModelOptions = {
  samplers?: string[];
  schedulers?: string[];
  output_formats?: string[];
  size_limits?: {
    min_width?: number;
    max_width?: number;
    min_height?: number;
    max_height?: number;
  };
  max_batch_count?: number;
  // The model's own defaults: what an unset ("") composer knob resolves to
  // upstream, shown as placeholders rather than sent.
  defaults?: {
    sampler?: string;
    scheduler?: string;
    output_format?: string;
    negative_prompt?: string;
    steps?: number;
    clip_skip?: number;
    seed?: number;
    width?: number;
    height?: number;
    cfg?: number;
  };
};

export type ModelServerRow = {
  server_id: string;
  server_name: string;
  application_id: string;
  mapping_id: string;
  loaded: boolean;
  // Whether the caller may Load this row: the Load starter's own
  // authorization (system scope, a server owner, or a can_manage_servers
  // manager of one of the server's admin groups). The admin scope alone does
  // not grant it.
  can_load: boolean;
  // Live runtime lifecycle ("running"/"starting"/... or "" when no agent-managed
  // runtime status is known); active_requests/queue_depth are its live per-model
  // load. Mirrors the backend's ModelServerDTO (service_model_servers.go) — like
  // priority below, Service.ModelServers leaves these zero/empty and the gateway
  // layer injects them from the runtime-status registry after the fact.
  state: string;
  active_requests: number;
  queue_depth: number;
  // How many instances (processes) of the mapping's runtime spec are running
  // on this server (#340): 1 for a running spec that is not replicable, up to
  // the spec's maximum for one that is, 0 when none runs or no agent-managed
  // runtime status is known. Injected from the runtime-status registry like
  // `state` above. Read through runningInstanceCount, which takes a row
  // without it as 0.
  running_instances: number;
  // Whether the mapping's runtime spec is replicable (#340): the catalog then
  // names its running instances even while one (or none) runs. Optional: a
  // gateway that does not send it leaves the count to show only above one.
  replicable?: boolean;
  // The mapping's audio metrics (#340), as PortalModelMapping carries and
  // explains them. Optional for the same reason: an absent value reads as
  // unknown.
  audio_rate_x?: number;
  audio_ttfa_ms?: number;
  audio_realtime_concurrency?: number;
  audio_concurrency_limit?: string;
  // Whether the agent's last per-model probe of its metrics/context endpoints
  // actually reached the server -- mirrors RuntimeStatusDTO's own closed set
  // (api/runtime.ts): "ok" (reachable) / "unreachable" (configured but the
  // last probe failed) / "na" (this runtime type has no such endpoint) / ""
  // (not reported -- legacy/non-probing agent).
  //
  // `metrics_probe` QUALIFIES its numbers: active_requests/queue_depth are
  // probe-derived (0 unless a probing agent filled them), so only "ok" means
  // they are real and every other value renders those columns as "—".
  // `context_probe` does NOT qualify context_size: that value is a persisted
  // mapping field (benchmark, manual entry, or a probe write), so it is shown
  // whenever it is known (> 0) and this field reports only the reachability of
  // the probe that can refresh it -- surfaced in the runtime admin screen's
  // "Probes" column.
  metrics_probe: string;
  context_probe: string;
  gen_tokens_per_second: number;
  prompt_tokens_per_second: number;
  load_time_ms: number;
  context_size: number;
  max_concurrency: number;
  recommended_concurrency: number;
  gen_tokens_per_second_at_capacity: number;
  is_mtp: boolean;
  // True when this (server, mapping) accepts image input, per the backend's
  // vision_probe_mode detection.
  vision_capable?: boolean;
  metrics_source: string;
  metrics_updated_at?: string | null;
  // live_progress_support is the mapping's PERSISTED verdict on whether this
  // upstream tolerates the live-progress two-parameter request (#51):
  // "supported" / "unsupported" / "" (never determined). Mirrors the
  // backend's ModelServerDTO (service_model_servers.go) -- like context_size,
  // and UNLIKE metrics_probe/context_probe/state above, this is read straight
  // off the persisted mapping field, so it is always present (required, no
  // `?`) rather than left "" for a gateway-injection pass to fill; a fixture
  // that omits it is simply wrong, not "not yet reported".
  live_progress_support: string;
  // When that verdict was last determined; undefined/null when never
  // determined. Diagnostic/tooltip only -- no UI decision may branch on it.
  live_progress_checked_at?: string | null;
  // The api_version a vllm-srun worker reported on its context probe (#373);
  // empty or absent for every other kind. runtime_api_version_unsupported is
  // the gateway's verdict: the major differs from the supported one.
  // runtime_api_supported_major is that supported major, set by the gateway
  // on a vllm-srun row only (absent otherwise); the portal never hard-codes it.
  runtime_api_version?: string;
  runtime_api_version_unsupported?: boolean;
  runtime_api_supported_major?: number;
  // Every DETERMINED capability row for this (server, mapping) (the
  // capability-table migration): one entry per capability that has ever been
  // established -- "vision", "video", "audio", "tools", "mtp",
  // "live_progress", and any name an upstream reports that this portal build
  // has no dedicated UI for (the vocabulary is OPEN -- Ollama passes
  // manifest-declared names straight through). A capability with no row is
  // simply ABSENT from this array; there is no "" placeholder entry the way
  // the old cap_vision/cap_video/cap_audio/cap_tools fields each needed one
  // for "never determined" -- absence itself is that state now. Always an
  // array, never undefined/null, even when empty (mirrors the backend's
  // ModelServerDTO.Capabilities -- see its own doc-comment).
  capabilities: ModelServerCapability[];
  // Live 1-based rank among this model's offering servers (0 = unknown/unranked).
  priority: number;
  // Why the gateway would refuse a Load of this row, computed by the same
  // backend helper the Load starter answers with, so the reason and the
  // starter's `benchmark.<reason>` 409 cannot disagree. Absent when a Load can
  // start, on a row the caller cannot Load (can_load false), while the server
  // is busy with a run, and when a read it needs fails: the application, or a
  // server_agent mapping's launch spec (the starter then answers for itself).
  load_refusal?: LoadRefusal;
};

// The closed set of ModelServerRow.load_refusal values:
//   images_only              -- an images-only model the server agent does not
//                               launch; a Load would send it a chat prompt.
//   audio_only               -- images_only's speech twin: an audio-only model
//                               the server agent does not launch.
//   decisions_only           -- images_only's decision-model twin.
//   agent_ensure_unsupported -- an images-only or audio-only agent model whose
//                               agent does not report the runtime_ensure
//                               feature.
//   spec_force_stopped       -- the launch spec's admin override is
//                               force_stopped, which a Load never lifts.
//   cluster_head_unsupported -- the launch spec is a llama.cpp RPC cluster
//                               head, which starts only with its members.
//                               Its 409 is runtime.cluster_head_unsupported,
//                               the one reason not under benchmark.*.
export type LoadRefusal =
  | 'images_only'
  | 'audio_only'
  | 'decisions_only'
  | 'agent_ensure_unsupported'
  | 'spec_force_stopped'
  | 'cluster_head_unsupported';

// One capability verdict on a ModelServerRow, mirroring the backend's
// ModelServerCapabilityDTO field-for-field: which capability, its verdict
// ("yes"/"no" -- "unknown" is the row's ABSENCE from ModelServerRow.
// capabilities, never a value here), who established it, and when. source/
// checked_at are what the per-capability tooltip renders that the old
// shared, row-wide capabilities_source/capabilities_checked_at pair never
// could: which verdict a given chip actually rests on.
export type ModelServerCapability = {
  capability: string;
  verdict: string;
  source: string;
  checked_at: string;
};

// One (model, server) a model GROUP can serve, with a live rank across the whole
// group's flattened candidate list (see api.modelGroupServers).
export type GroupModelServerRow = ModelServerRow & { model: string };

// The answer of the speech composer's streaming gate (api.modelSpeechStreaming): whether the
// portal may stream this model's audio, and the sample rate its headerless PCM is played at.
// `sampleRate` is 0 exactly when `streaming` is false.
export type SpeechStreamingGate = { streaming: boolean; sampleRate: number };

// "No streaming": the one shape every unusable answer collapses to.
export const NO_SPEECH_STREAMING: SpeechStreamingGate = { streaming: false, sampleRate: 0 };

// The answer of the speech composer's language gate (api.modelSpeechLanguage): whether the
// model behind the name takes a `language` parameter (so the composer offers the control), and
// the default the model declares for it ("" when it declares none). `default` is "" whenever
// `accepts` is false.
export type SpeechLanguageGate = { accepts: boolean; default: string };

// "No language control": the one shape every unusable answer collapses to.
export const NO_SPEECH_LANGUAGE: SpeechLanguageGate = { accepts: false, default: '' };

// The sample rate (Hz) of the mono s16le PCM a live transcription session streams: the
// ticket request states it (api.createLiveTranscriptionTicket) and the recorder that resamples
// to it must agree, so both read this one constant.
export const LIVE_TRANSCRIPTION_SAMPLE_RATE = 16000;

export function modelsApi(fetcher: Fetcher) {
  return {
    // With a run-as token id the listing is that token's own (its names, aliases and
    // visibility), asked for through the X-OP-Run-As-Token header -- never a query param.
    models: (runAsTokenId?: string) =>
      request<{ data: ModelOption[] }>(
        fetcher,
        '/api/portal/models',
        runAsTokenId ? { headers: { 'X-OP-Run-As-Token': runAsTokenId } } : undefined,
      ),
    // manageModels returns the UNSUPPRESSED model listing (admin only): hidden/
    // locked models are INCLUDED so the management UI can revert them or add them
    // to a group. Feeds ModelList + ModelGroupSection, never the chat picker.
    manageModels: () => request<{ data: ModelOption[] }>(fetcher, '/api/portal/models?manage=1'),
    // The servers offering a gateway model, with per-server benchmark metrics + live loaded-state +
    // a can_load flag. Global (gateway:use); name is a query param (a gateway model name may hold '/').
    modelServers: (name: string) =>
      request<{ data: ModelServerRow[] }>(
        fetcher,
        `/api/portal/model-servers?name=${encodeURIComponent(name)}`,
      ).then((r) => r.data),
    // The sd-server image options (samplers / schedulers / output formats / size
    // limits / batch ceiling / defaults) a gateway image model offers, aggregated
    // across its servers. Global (gateway:use); name is a query param like
    // modelServers. Every field of the result is optional ("unknown").
    modelImageOptions: (name: string) =>
      request<{ data: ImageModelOptions }>(
        fetcher,
        `/api/portal/model-image-options?name=${encodeURIComponent(name)}`,
      ).then((r) => r.data),
    // The voice names the gateway has cached for a speech model (the deduped union
    // across everything the name resolves to), for the chat's voice picker. Global
    // (gateway:use); name is a query param like modelServers. An empty list means
    // "none known" -- no cache yet, an unknown or not-visible name, a non-speech model
    // -- and is never an error; a malformed answer reads as empty too, so the picker
    // degrades to plain free text instead of breaking the settings panel.
    modelVoices: (name: string) =>
      request<{ voices?: string[] }>(
        fetcher,
        `/api/portal/model-voices?name=${encodeURIComponent(name)}`,
      ).then((r) => r.voices ?? []),
    // Whether the portal's speech composer may offer STREAMING playback for a speech model, and
    // the sample rate it would play at (ADR-068): the gateway says yes only when every
    // mapping the model could be served by streams (speech_streaming) AND has its output
    // byte rate cached, which is what makes the headerless PCM playable. Global
    // (gateway:use); name is a query param like modelServers. FAIL CLOSED: anything but a
    // boolean true with a usable whole rate is "no streaming" (the buffered WAV run, today's
    // behavior), so a malformed answer can never open a gate the client cannot honor.
    modelSpeechStreaming: (name: string) =>
      request<{ streaming?: unknown; sample_rate?: unknown }>(
        fetcher,
        `/api/portal/model-speech-streaming?name=${encodeURIComponent(name)}`,
      ).then((r): SpeechStreamingGate => {
        const rate = r.sample_rate;
        return r.streaming === true &&
          typeof rate === 'number' &&
          Number.isInteger(rate) &&
          rate > 0
          ? { streaming: true, sampleRate: rate }
          : NO_SPEECH_STREAMING;
      }),
    // Whether the portal's speech composer may offer a LANGUAGE control for a speech model,
    // and the default the model declares for it: the gateway says yes only when the model's
    // cached audio.cpp parameters include a `language` (the voices and streaming gates' twin).
    // Global (gateway:use); name is a query param like modelSpeechStreaming. FAIL CLOSED:
    // anything but a boolean true is "no control" (nothing offered, nothing pre-filled), so a
    // malformed answer can never offer a knob the model would silently drop. A non-string
    // default reads as "none declared".
    modelSpeechLanguage: (name: string) =>
      request<{ accepts?: unknown; default?: unknown }>(
        fetcher,
        `/api/portal/model-speech-language?name=${encodeURIComponent(name)}`,
      ).then((r): SpeechLanguageGate =>
        r.accepts === true
          ? { accepts: true, default: typeof r.default === 'string' ? r.default : '' }
          : NO_SPEECH_LANGUAGE,
      ),
    // Whether the portal's transcription composer may offer a LIVE recording for a
    // transcription model (#266): the gateway says yes only when every mapping the model could
    // be served by is known to stream a transcription (transcription_streaming). The speech
    // gate's twin minus the rate -- the browser fixes the PCM it streams, so there is nothing
    // to learn but the verdict, and the answer is a plain boolean. Global (gateway:use); name
    // is a query param like modelServers. FAIL CLOSED: anything but a boolean true is "no
    // live mode" (the buffered recording, today's behavior), so a malformed answer can never
    // open a mode the gateway would refuse a ticket for.
    modelTranscriptionStreaming: (name: string) =>
      request<{ streaming?: unknown }>(
        fetcher,
        `/api/portal/model-transcription-streaming?name=${encodeURIComponent(name)}`,
      ).then((r): boolean => r.streaming === true),
    // Mint the single-use ticket a live transcription session's WebSocket upgrade presents
    // (#266). A browser WebSocket cannot send the portal's X-OP-CSRF header, so the upgrade
    // cannot be protected the way every other portal mutation is: this POST is (the transport
    // adds the header and the session cookie), and the ticket it returns -- short-lived,
    // single-use, opaque -- is what the upgrade carries instead. The gateway validates the
    // model and takes its own routing decision here; a refusal (unknown model, no live
    // transcription on its mapping, an agent too old) is a PortalApiError carrying its code.
    // The PCM the browser will stream is fixed by the recorder, not chosen by the caller:
    // 16 kHz, mono, signed 16-bit little-endian. A blank language is left out (auto-detect).
    createLiveTranscriptionTicket: (args: { model: string; language?: string }) =>
      request<{ ticket: string }>(fetcher, '/api/portal/transcription-live-ticket', {
        method: 'POST',
        body: {
          model: args.model,
          sample_rate: LIVE_TRANSCRIPTION_SAMPLE_RATE,
          channels: 1,
          sample_format: 's16le',
          ...(args.language ? { language: args.language } : {}),
        },
      }),
    // Every (model, server) a model GROUP can serve (its flattened members), with a
    // live rank across the whole group's candidate list. Global (gateway:use); no
    // SSE — the group-detail view polls this like the model-detail Prio column.
    modelGroupServers: (name: string) =>
      request<{ data: GroupModelServerRow[] }>(
        fetcher,
        `/api/portal/model-group-servers?name=${encodeURIComponent(name)}`,
      ).then((r) => r.data),
    // Subscribe to a model's server-offering list over SSE. Sends a `snapshot` frame on connect,
    // then an `update` frame (the full recomputed list) on each loaded-state change. Mirrors
    // subscribeServerPerf; a malformed frame is swallowed.
    subscribeModelServers: (
      name: string,
      onData: (rows: ModelServerRow[]) => void,
      onStatus?: (status: 'open' | 'error') => void,
    ): (() => void) => {
      const handle = (e: MessageEvent) => {
        try {
          const parsed = JSON.parse(e.data) as { data?: ModelServerRow[] };
          onData(parsed.data ?? []);
        } catch {
          // ignore a malformed frame
        }
      };
      return subscribeSSE(
        `/api/portal/model-servers/events?name=${encodeURIComponent(name)}`,
        { snapshot: handle, update: handle },
        { onOpen: () => onStatus?.('open'), onError: () => onStatus?.('error') },
      );
    },
    applications: (serverId: string) =>
      request<PortalApplicationListResponse>(
        fetcher,
        `/api/portal/servers/${encodeURIComponent(serverId)}/applications`,
      ),
    createApplication: (serverId: string, body: CreateApplicationRequest) =>
      request<PortalApplication>(
        fetcher,
        `/api/portal/servers/${encodeURIComponent(serverId)}/applications`,
        {
          method: 'POST',
          body,
        },
      ),
    application: (aid: string) =>
      request<PortalApplication>(fetcher, `/api/portal/applications/${encodeURIComponent(aid)}`),
    updateApplication: (aid: string, body: UpdateApplicationRequest) =>
      request<PortalApplication>(fetcher, `/api/portal/applications/${encodeURIComponent(aid)}`, {
        method: 'PATCH',
        body,
      }),
    deleteApplication: (aid: string) =>
      request<{ ok: boolean }>(fetcher, `/api/portal/applications/${encodeURIComponent(aid)}`, {
        method: 'DELETE',
      }),
    syncApplicationModels: (aid: string) =>
      request<SyncResult>(
        fetcher,
        `/api/portal/applications/${encodeURIComponent(aid)}/sync-models`,
        {
          method: 'POST',
        },
      ),
    mappings: (aid: string) =>
      request<PortalMappingListResponse>(
        fetcher,
        `/api/portal/applications/${encodeURIComponent(aid)}/mappings`,
      ),
    createMapping: (aid: string, body: CreateMappingRequest) =>
      request<PortalModelMapping>(
        fetcher,
        `/api/portal/applications/${encodeURIComponent(aid)}/mappings`,
        {
          method: 'POST',
          body,
        },
      ),
    updateMapping: (mid: string, body: UpdateMappingRequest) =>
      request<PortalModelMapping>(fetcher, `/api/portal/mappings/${encodeURIComponent(mid)}`, {
        method: 'PATCH',
        body,
      }),
    deleteMapping: (mid: string) =>
      request<{ ok: boolean }>(fetcher, `/api/portal/mappings/${encodeURIComponent(mid)}`, {
        method: 'DELETE',
      }),
    // Model groups (admin-scoped): priority-failover synthetic models. Members are
    // gateway model names ordered by priority. A PUT replaces the whole group
    // (including its ordered members); DELETE removes it.
    modelGroups: () => request<PortalModelGroupListResponse>(fetcher, '/api/portal/model-groups'),
    createModelGroup: (body: CreateModelGroupRequest) =>
      request<PortalModelGroup>(fetcher, '/api/portal/model-groups', { method: 'POST', body }),
    updateModelGroup: (id: string, body: UpdateModelGroupRequest) =>
      request<PortalModelGroup>(fetcher, `/api/portal/model-groups/${encodeURIComponent(id)}`, {
        method: 'PUT',
        body,
      }),
    deleteModelGroup: (id: string) =>
      request<{ ok: boolean }>(fetcher, `/api/portal/model-groups/${encodeURIComponent(id)}`, {
        method: 'DELETE',
      }),
    // Set a model's global visibility (shown | hidden | locked). Admin-scoped;
    // the {name} path segment is URL-encoded (a gateway name may contain a slash).
    setModelVisibility: (name: string, visibility: ModelVisibility) =>
      request<{ ok: boolean }>(fetcher, `/api/portal/model-settings/${encodeURIComponent(name)}`, {
        method: 'PUT',
        body: { visibility },
      }),
  };
}
