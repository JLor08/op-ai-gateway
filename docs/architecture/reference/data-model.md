# Data Model (Reference)

The current domain tables, the core entity relationships, the Go types that
back them, and the full migration history that produced this schema. See
[Persistence](../cross-cutting/persistence.md) for the store boundary, the
dialect seam, and the migration runner mechanics; this chapter is the
concrete reference.

Obsolete tables are excluded: `model_hosts` was renamed to `ai_servers`
(baseline migration); `model_routes` was dropped (routing is mapping-based,
not route-based).

## 1. Current tables by area

### Identity & auth

| Table | Purpose |
|---|---|
| `users` | Local accounts: email, display name, role (`user`/`admin`/`system_admin`), status, preferred language, password hash, TOTP secret/enrollment state, session-chat capture flags, and `chat_vendor_provider_access` (`text not null default ''`, since [migration 115](#4-migration-history-135-migrations)): the token-less portal chat session's vendor-account access policy, the same JSON and codec as `api_tokens.vendor_provider_access`. `''` = never configured (read as all own accounts plus groups); an explicit "no providers" is stored as `{"all":false}`, never `''`. SQL stores only (no in-memory leg). [ADR-114](../09-architecture-decisions.md#adr-114--the-token-less-chat-session-carries-a-stored-per-user-vendor-policy-and-the-models-listing-can-be-read-as-a-run-as-token). |
| `sessions` | Server-side session record: secret hash, expiry, last-seen, optional `elevated_until` (system-admin step-up window). |
| `set_password_tokens` | One-time tokens for the set/reset-password flow. |

### Tokens & usage

| Table | Purpose |
|---|---|
| `api_tokens` | Bearer API tokens. `user_id` is nullable (a *service* token has none instead); carries the per-token model catch-all override and override-rule map (`model_override_map`, a JSON string of `requested -> {to, offer, hide_target}`), the unknown-model redirect settings and the `last_used_model` marker it aims at, log-communication and secret-capture flags, optional project attribution, an optional per-token AI-server override, and the per-token **vendor-account access policy** (`vendor_provider_access`, `text not null default ''`, since migration 85: a JSON object `{"all": bool, "accounts": [{"account_id", "prefix_override"?: {"enabled", "value"}}]}`; `''` is the strict default, no vendor access, and is what every pre-existing token holds after the upgrade; an override only counts when `enabled` is set, and `enabled` with an empty `value` serves the account's models under their bare names; a blank or malformed value decodes to the strict default rather than failing token resolution. See [Per-token vendor access](../cross-cutting/external-vendor-accounts.md#11-per-token-vendor-access) and [ADR-050](../09-architecture-decisions.md#adr-050--vendor-account-access-is-a-per-token-opt-in-enforced-in-listing-and-routing-through-one-prefix-helper)), and the per-token **Claude model aliases** opt-in (`claude_model_aliases`, `integer not null default 0`, since migration 88: `1` makes discovery and inference additionally offer the token's eligible local models and groups under generated `anthropic-local-<hash>` ids; `0`, the value every pre-existing token holds after the upgrade, changes nothing, and the aliases themselves are computed per request, never stored. See [Generated Claude model aliases](../cross-cutting/compatibility-and-inference.md#91-generated-claude-model-aliases)), and the per-token **Claude effort compatibility** opt-in (`claude_effort_compatibility`, `integer not null default 0`, since migration 89), now **retired with no effect**: per-model reasoning levels (`model_mapping_reasoning`, migration 125) replaced it and nothing on the request path reads the column. It stays so the upgrade is non-destructive, the token API still accepts, stores and returns it as a deprecated no-op, and it is still management-only to set. See [Per-model reasoning levels](../cross-cutting/compatibility-and-inference.md#92-per-model-reasoning-levels) and [ADR-129](../09-architecture-decisions.md#adr-129--reasoning-levels-are-a-per-mapping-setting-the-gateway-maps-every-requested-effort-onto) (supersedes [ADR-059](../09-architecture-decisions.md#adr-059--claude-code-effort-is-delivered-as-a-chat-template-kwarg-on-both-paths-for-llamacpp-and-vllm-and-is-a-management-only-token-setting)), and the per-token **decisions confidence normalization** opt-in (`decisions_confidence_normalize`, `integer not null default 0`, since migration 108: `1` makes the gateway recompute `confidence` on `/v1/decisions` and `/v1/systemone` answers for this token as `max(p) / Σp`; `0`, the value every pre-existing token holds after the upgrade, changes nothing. **Ungated**, like `claude_model_aliases`: no management scope is needed to set it. See [Compatibility & Inference §3.10](../cross-cutting/compatibility-and-inference.md#310-openai-decisions) and [ADR-098](../09-architecture-decisions.md#adr-098--openai-decisions-a-request-flavor-decision-modes-a-probe-written-decision_openai-capability-and-a-system-one-translator-phase-2-of-373)), and the per-token **Claude Code usage display** opt-in (`claude_code_usage_display`, `integer not null default 0`, since migration 111: `1` records that the token's secret was issued in the Claude Code shape, a JWT-looking prefix around the `opaigw_` secret that makes Claude Code show the usage limits; `0`, the value every pre-existing token holds after the upgrade, is an ordinary opaque secret. The flag is written only together with the secret hash and prefix, by `RotateUserTokenSecret` and the create insert; `UpdateTokenMetadata` never writes it. See [Security, Authentication & Authorization](../cross-cutting/security-auth-rbac.md#claude-code-token-secret-shape)), and the two per-token **usage-limit switches** (`send_usage_limits` and `codex_model_switch_prompt`, each `integer not null default 0`, since migration 112, #420): `send_usage_limits` = `1` lets the gateway send its usage-limit headers to a coding client on this token, `codex_model_switch_prompt` = `1` lets the Codex CLI show its model-switch popup; `0` is off. Both are **ungated** and editable through `UpdateTokenMetadata`, and both are copied into `auth.Token` on every bearer path. And the per-token **decision emulation** opt-in (`decisions_emulation`, `integer not null default 0`, since migration 120, #380): `1` lets the token's decision requests be answered by emulation on an OpenAI subscription account whose owner opted in too (`vendor_accounts.decision_emulation`); `0`, the value every pre-existing token holds after the upgrade, changes nothing. **Ungated**, editable through `UpdateTokenMetadata`, copied into `auth.Token` on every bearer path and onto a run-as token. See [Compatibility & Inference §3.10](../cross-cutting/compatibility-and-inference.md#310-openai-decisions) item 13 and [ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380). |
| `route_affinity` | Sticky-routing memory: which application/server a given `(token, model, api_flavor, session)` was last routed to, with a TTL, and `instance` ([migration 102](#model-instance-autoscaling), `integer not null default 0`): the instance of the mapping's runtime spec the pinned request was last served on — written by every fresh pin and refreshed on every hit (a group pin records its member's), and preferred by the next pinned request on that server ([Routing & Model Selection §10.10](../cross-cutting/routing-and-model-selection.md#1010-pinned-requests-on-instances)); `0` for instance 0 and for every non-replicable mapping, the address every pin meant before the column existed. |
| `usage_events` | One row per completed/failed request: tokens in/out/cached/cache-write, latency, status, provider/model, the client's originally-requested model (`requested_model`, since migration 61; `''` on rows recorded before it), session/service/project attribution, the vendor account that served the request (`account_id`, since migration 82; `''` on the ordinary AI-server path and on rows recorded before it — needed so two accounts of the same vendor are distinguishable in analytics, which `provider` + `host` alone cannot), the vendor account group that routed the request (`vendor_group_id`, since migration 114, `text not null default ''`; `''` outside a group and on every earlier row — `account_id` stays the member that actually served it), P1 energy-attribution fields (`energy_wh`, `energy_marginal_wh`, `energy_source`), and the non-token billable measure as a **(unit, quantity) pair** (`billing_unit`, `billing_quantity`, since migration 81). The pair is an XOR with the token columns: `billing_unit = ''` is a POSITIVE assertion that the row is token-metered — so the column's default backfills all history truthfully — while any other value means `billing_quantity` is the measure and all seven token-denominated columns are `0` ([ADR-041](../09-architecture-decisions.md#adr-041--a-billable-measure-is-a-unit-quantity-pair-never-a-scalar)). `decision_emulated` (`integer not null default 0`, since migration 120) is `1` on every row of a decision request answered by emulation on a subscription chat model ([ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380)), success or failure, and `0` everywhere else, every earlier row included. Deliberately carries **no foreign keys** on `user_id`/`token_id`/`host`/`service_id`/`project_id`/`account_id` — usage history must survive the deletion of the user, token, server, service, project, or vendor account it references. Since [migration 122](#4-migration-history-135-migrations) a vendor-account row also stores the long usage-window reading its response carried: `vendor_window_pct` (`double precision not null default -1`, `-1` = unknown, also on every earlier row), `vendor_window_reset_at` (nullable, whole seconds UTC), `vendor_window_minutes` (`integer not null default 0`, `0` = unknown) and `vendor_window_family_other` (`integer not null default 0`: the response also carried a Codex model family other than the default one). They are the evidence the subscription share is learned from ([External Vendor Accounts §5.6](../cross-cutting/external-vendor-accounts.md#56-cost-price-table-and-api-equivalent)); `idx_usage_events_account_created (account_id, created_at)` serves the per-account reads. |
| `captures` | Optional encrypted request/response payload capture, one row per `usage_events` row (FK cascade — a capture cannot outlive its usage event). |
| `principal_limits` | Optional per-principal (`user` or `service`) rate/quota/budget limits, keyed by `(principal_type, principal_id)`. Since [migration 123](#4-migration-history-135-migrations) also the admin **vendor cost budget** ([ADR-127](../09-architecture-decisions.md#adr-127--vendor-cost-limits-are-read-time-vendor-cost-with-a-tolerance-band-enforced-after-resolve-with-a-same-group-only-fallback)): `vendor_cost_budget` and `vendor_cost_tolerance_pct` (`double precision not null default 0`), `vendor_cost_budget_currency` (`EUR` or `USD`) and `vendor_cost_budget_period` (`day`, `week` or `month`; both `text not null default ''`); a budget of 0 is unset. |

### Portal chat

| Table | Purpose |
|---|---|
| `chats` | One row per saved portal chat thread: `user_id` → `users(id)` `on delete cascade`, the plaintext `title`, and the whole transcript as ONE opaque `blob` (`{settings, messages[]}`, gzip, then sealed under `key_version` with the capture cipher — see [Security, Authentication & Authorization §13](../cross-cutting/security-auth-rbac.md#13-secrets-at-rest)). The document is the unit of every write (full replace) and is capped at `portal.MaxChatContentBytes` (4 MiB, pre-gzip), which bounds the *text* — an image is not part of that document any more (below). Two members of that schema-free document belong to the **audio answer lifecycle** ([ADR-071](../09-architecture-decisions.md#adr-071--audio-answer-lifecycle-a-per-chat-retention-knob-keep-all-keep-the-last-n-or-do-not-store-one-atomic-delete-that-leaves-an-audio_removed-marker-a-lazy-and-a-confirmed-retroactive-prune-a-manual-per-answer-delete-and-live-mute-and-abort-with-no-migration-and-no-agent-bump), issue #281) and need **no column and no migration**: a speech thread's retention, **`settings.audio.keep_last_audio`** (`ChatAudioSettings.KeepLastAudio`, a `*int` and `omitempty`, declared after `Stream` (`Language` was appended after it and is now the last field on the struct; append-only keeps a stored chat's bytes stable): **omitted keeps every answer** — the default, and what every chat from before the field reads as; `N >= 1` keeps the audio of the newest N assistant answers; `0` stores none; a negative value is read as omitted), and the **`audio_removed` content part**, `{"type":"audio_removed"}`, which replaces an assistant answer's `audio_url` parts once its audio is gone (pruned, deleted, never stored or aborted) and carries no URL and no reason. The marker keeps the answer a real message with its id (it can be regenerated), and the readers that do not know it (the audio-URL extractor, the blob extraction, the run history) ignore a part with no `image_url`/`audio_url` member. |
| `chat_blobs` | The binary payloads of a chat (images, a speech reply's WAV, and a transcription run's input audio clip), one row each, **outside** the sealed transcript ([ADR-056](../09-architecture-decisions.md#adr-056--chat-binary-payloads-live-in-an-owner-scoped-sealed-chat_blobs-store-and-the-transcript-references-them-by-gateway-url)). `id` is `blob_` + 32 hex digits; `chat_id` → `chats(id)` `on delete cascade`; `blob` is the **decoded bytes** sealed under `key_version` with the same capture cipher (`nonce‖AEAD(bytes)`, **no gzip** — images are already compressed, a WAV is stored as the gateway produced it (an upstream WAV, or one built from the streamed PCM), and a transcription clip byte for byte as the composer converted it, which is always a WAV), or the plain bytes with `key_version` 0 on the volatile RAM path; `content_type` (one of the image types `image/png`, `image/jpeg`, `image/webp`, `image/gif` or the audio types `audio/wav` — a speech reply, and the one type the transcription composer produces, since it converts every clip to WAV — plus the broader input family `audio/webm`, `audio/mpeg`, `audio/mp4`, `audio/ogg`, which stays allow-listed although the composer no longer produces it, enforced by the service at store time and again at serve time, each content-part kind taking only its own family) and `byte_len` (`bigint`, [ADR-005](../09-architecture-decisions.md#adr-005--postgresql-needs-wide-column-types)) are plaintext metadata so ownership, size and type checks never decrypt; `created_at`. Indexed on `chat_id`. **There is no `user_id` column**: the owner is derived through `chat_id → chats.user_id`, so it cannot disagree with the chat's owner, and deleting a user reaches the blobs through `chats` transitively. Retention is the chat's lifetime by default, and the cascade is the delete of everything but a speech answer's audio: **that audio can also be removed, one atomic save at a time** — `SaveChatWithBlobs(…, deleteBlobIDs)` rewrites the document (the answer's `audio_url` parts become one `audio_removed` marker) and runs `delete from chat_blobs where chat_id = ? and id in (…)` in the same transaction, so the stored document never points at a deleted row and a failed save changes neither; the clause is chat-scoped, so another chat's id, an unknown id or a repeated one deletes nothing and is no error ([ADR-071](../09-architecture-decisions.md#adr-071--audio-answer-lifecycle-a-per-chat-retention-knob-keep-all-keep-the-last-n-or-do-not-store-one-atomic-delete-that-leaves-an-audio_removed-marker-a-lazy-and-a-confirmed-retroactive-prune-a-manual-per-answer-delete-and-live-mute-and-abort-with-no-migration-and-no-agent-bump)). The transcript references a blob by `image_url.url = "/api/portal/chat-blobs/{id}"` (an `audio_url.url` for a speech reply's WAV and for a transcription run's input clip; a long speech answer is cut into several WAV parts, one row each, ordered only by their position in the transcript's content array, with no ordering column and no migration, [ADR-070](../09-architecture-decisions.md#adr-070--long-speech-is-stored-as-multiple-ordered-wav-blobs-under-a-total-audio-cap-positional-order-with-no-migration-one-atomic-commit-an-honest-audio-too-large-error-that-still-bills-the-delivered-call-named-commit-failure-codes-and-a-gapless-client-side-stitch); the table is payload-type-agnostic, so audio needed no migration — the transcription input formats were added only to the service allow-list and are kept there on purpose, [ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs), [ADR-064](../09-architecture-decisions.md#adr-064--transcription-in-the-portal-chat-is-the-fourth-run-kind-the-model-is-the-affordance-the-audio-input-lives-in-chat_blobs-and-is-relayed-multipart-over-loopback-and-the-reply-is-the-ordinary-text-turn)); see [HTTP API Surface](api-surface.md#tokens-chats-usage). |

### AI servers, applications & model mappings

| Table | Purpose |
|---|---|
| `ai_servers` | A physical/virtual host running Ollama, llama.cpp, or vLLM (and, since migration 126, a `roles` list `ai`/`storage`, default `ai`): domain/endpoint, health status, NetBird mesh linkage, energy-config (watts/price/PUE), admin-group containment root, per-server certificate/HTTPS-switch overrides, and the two managed-runtime columns `runtime_max_processes` (`0` = unlimited) and `managed_runtime_only`, and the GPU-vendor pair of migration 119: `gpu_legacy_vendor` (`text not null default ''`: the vendor an empty GPU vendor stands for on this server, written by every legacy-vendor backfill from a vendor-reporting hardware report, `''` = never backfilled) and `gpu_vendor_note` (`integer not null default 0`: `1` once a backfill rewrote rows on a server whose report lists more than one vendor, lowered by the dismiss endpoint; [Agent-Managed Model Runtime §3.10](../cross-cutting/agent-runtime-manager.md#310-mixed-vendor-gpu-hosts)). Neither is written by the full-row server update. |
| `server_owners` | `(server_id, user_id)` join — which users own/administer a given server. |
| `applications` | One upstream API surface on a server: port/scheme/API flavors, priority/weight for scoring, `responses_mode`/`messages_mode` (migration 72: the three-state Codex/Claude-Code endpoint-mode pair — `disabled`/`translate`/`passthrough` — that superseded the inert `native_responses`/`native_messages` booleans), health-check config, loaded-models/context/capacity probe paths, sealed per-application upstream token, benchmark-schedule config, assigned TLS proxy port, `proxy_excluded` (migration 70: the operator's opt-out from the gateway-guided TLS proxy), and `decisions_mode`/`systemone_mode` (migration 107: the per-application modes of `POST /v1/decisions` (`auto`/`translate`/`passthrough`/`disabled`, default `auto`) and `POST /v1/systemone` (`passthrough`/`disabled`, default `passthrough`), `text not null default ''` backfilled to those defaults; see [ADR-098](../09-architecture-decisions.md#adr-098--openai-decisions-a-request-flavor-decision-modes-a-probe-written-decision_openai-capability-and-a-system-one-translator-phase-2-of-373); both have since taken `auto`/`passthrough`/`translate`/`emulate`/`disabled`, without a migration, see the field-semantics note on the two modes below), and `responses_live_timings_enabled` (migration 80: the operator's per-application opt-in to asking a capable upstream for mid-stream timings on a passthrough `/v1/responses` stream — orthogonal to `responses_mode`, default off; when it is on, a streaming `passthrough` `/v1/responses` request to a `llama_cpp` upstream has `timings_per_token` added to the body the gateway forwards, which is what puts a live tokens/sec and a live token count on the running-connections row (the count on a column that ships hidden, revealed from that panel's column menu). Five conditions gate the injection, plus a sixth ANDed at the call site (this process has not already seen the upstream refuse the key), and **nothing retries without it**). At most **one** row per server may have `type = 'server_agent'` (migration 68). `coresidency_mode` (migration 99: `opt_in` or `opt_out`, default `opt_out`) is the server-agent application's co-residency switch — what a pair with no explicit `agent_coresidency_rules` row means — read and written only through its own accessor pair, never through the application statements ([ADR-087](../09-architecture-decisions.md#adr-087--co-residency-is-a-per-server-mode-plus-a-tri-state-pair-verdict-opt-out-by-default-existing-servers-stay-opt-in)). |
| `model_mappings` | One gateway-model ↔ app-model binding on an application: performance metrics (tokens/s, load time, context size, energy/token), concurrency-capacity metrics, the audio benchmark's metrics ([migration 101](#model-instance-autoscaling): `audio_rate_x`, `audio_ttfa_ms`, `audio_realtime_concurrency`, `audio_concurrency_limit`, `audio_metrics_updated_at`, in the same `metrics_locked` group), and their `metrics_locked`/`metrics_source`/`metrics_updated_at` provenance. Carries **no capability column at all** since migration 79 dropped the eleven it used to have — every per-model capability verdict is a `model_mapping_capabilities` row instead ([ADR-039](../09-architecture-decisions.md#adr-039--per-model-capabilities-are-child-rows-with-ranked-provenance-and-the-eleven-columns-are-dropped)). |
| `model_mapping_capabilities` | One row per `(mapping_id, capability)` (migration 78, PK on the pair, FK `on delete cascade`): the `verdict` (`yes` or `no`, nothing else), its `source` (`manual`/`vision_benchmark`/`llama_cpp_props`/`ollama_api_show`/`llama_cpp_timings`/`sdcpp_capabilities`/`audiocpp_models`/`systemone_probe`/`strata_models`/`legacy`), and `checked_at`. **The absence of a row is UNKNOWN**, which is what a bool column could not say. The capability vocabulary is deliberately **open** — an upstream name this codebase has never heard of is stored and shown verbatim — and `source` carries a per-capability precedence rank, so an operator's verdict is never overwritten by a probe. Capabilities, not metrics: no writer here consults `metrics_locked` or touches the metrics provenance columns. |
| `model_mapping_reasoning` | One row per mapping (migration 125, PK `mapping_id`, FK `on delete cascade`): the reasoning `levels` the model offers (JSON array in canonical order `off < minimal < low < medium < high < xhigh < max`; empty = explicit "no reasoning"), the optional `default_level` (empty = no default: a request naming no level sends none), a `source` (`manual` outranks `llama_cpp_props`, so a probe never overwrites an operator's row) and `checked_at`. **The absence of a row is "automatic"** (not probed yet, or reset). |
| `model_mapping_cache` | The **general per-mapping cache** (migration 94, #251, [ADR-067](../09-architecture-decisions.md#adr-067--a-persistent-per-mapping-cache-first-used-for-tts-voices-fetched-while-the-model-is-loaded-change-detected-and-read-by-a-picker-and-a-fail-open-routing-filter)): one row per `(mapping_id, cache_type, scope_key)` (PK on the triple, `mapping_id` a foreign key `on delete cascade`) holding a consumer-owned JSON `payload` (`text`; `''` is a real value, "fetched, nothing to offer") and the writer's `updated_at`. It stores a fact the gateway learned about the model a mapping points at **and can only learn while that model is loaded**, so it survives an unload and a gateway restart. Four `cache_type` values exist, all with `scope_key` `''`: `voices` (the mapping's speech voice names, written by the health loop and read by the voice picker, the chat model list's `speech_clone_voices` fold, the language gate and the voice routing filter; a voice-clone mapping's configured preset names are cached too, and a clone mapping without presets holds an empty list, [ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred)), and — [ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives) — `output_byte_rate` (the speech output PCM byte rate, a plain decimal integer of bytes per second, written by the speech benchmark and read by a streamed speech call's billing and by the portal's streaming gate) with its companion `output_byte_rate_model` (the loaded-model identity the rate was measured under; an empty `output_byte_rate` payload is how a rate known to be stale is retired); and, [ADR-074](../09-architecture-decisions.md#adr-074--portal-speech-language-a-per-thread-composer-control-injected-as-a-top-level-language-gated-by-a-cached-include_params-fact-with-a-fail-closed-agent-v1models-passthrough), `speech_language` (whether the mapping's audio.cpp model declares a `language` request param, and the default it states, a JSON object `{"accepts":<bool>,"default":"<code>"}` written by the health loop while the model is loaded and read by the portal's speech-language composer gate). The rows are dropped when the mapping's `app_model_name` changes. See [The per-mapping cache table](#the-per-mapping-cache-table). |
| `model_mapping_benchmarks` | Historical benchmark runs for a mapping (one row per run): measured throughput/latency/context/vision-capable/error, optionally a capacity curve (`capacity_curve`), a VRAM-benchmark result (`vram_json`, migration 71) or, for a `kind = 'speech'` row, the audio perf metrics `ttft_ms`, `wall_ms` and `rtf` (migration 95, nullable). Each kind-specific payload gets its **own** column, read for that `kind` only — with one deliberate reuse: the audio benchmark's two kinds (#340), `audio` (a speed run: `ttft_ms`/`wall_ms`/`rtf`/`load_time_ms` in their columns plus `{"audio_rate_x"}`) and `audio_capacity` (the concurrency ramp: `{"audio_realtime_concurrency", "audio_concurrency_limit", "audio_curve"}`), keep their figures as JSON in `capacity_curve`, mirroring the text `speed`/`capacity` kinds (`routing.AudioSpeedHistory`, `routing.AudioCapacityHistory`). |
| `model_settings` | Per-gateway-model-name metadata — currently just visibility (`shown`/`hidden`/`locked`). |

### Agent-managed model runtime

See [Agent-Managed Model Runtime](../cross-cutting/agent-runtime-manager.md) for
what these five tables are for, and §4 below for their field semantics.

| Table | Purpose |
|---|---|
| `agent_runtime_specs` | One launch specification per model mapping (`mapping_id` unique, cascade): `binary_path`, opaque-JSON `args`/`env`, `work_dir`, `listen_port`, health path/timeouts, `startup_timeout_seconds`, `idle_timeout_seconds`, `admission_wait_timeout_seconds`, `pinned`, `admin_state`, `ram_estimate_mb`/`ram_measured_mb` ([migration 96](#runtime-spec-ram-accounting-and-the-retired-vram-lock): the host-RAM demand of one instance of the spec, **spec-level** because RAM is host-scoped and every instance runs the same model from the same spec — one process backs one instance, and the agent-owned measurement of a replicable spec is the largest over the spec's instance rows (`foldInstanceRows`) — operator-owned estimate and agent-owned measurement, both `integer not null default 0`, `0` = unknown, unlike the per-GPU `vram_*` columns on `agent_runtime_spec_gpus`), `set_visible_devices` (migration 69: the agent sets the vendor-appropriate GPU visibility variable for this spec's child from its own GPU rows), `visible_devices_mode` (migration 73, `text not null default 'env'`: `env` sets that variable as before, `args` sets nothing and relies on a `${CUDA_DEVICES}`/`${VULKAN_DEVICES}`/`${METAL_DEVICES}` placeholder in `args` instead), `enabled` (off by default), `api_flavors`/`responses_mode`/`messages_mode` (migration 72: a per-spec snapshot of the same endpoint-mode trio as `applications`, gateway-side only — never sent to the agent), `decisions_mode`/`systemone_mode` (migration 107: the same per-spec snapshot of the two decision-endpoint modes as `applications`, gateway-side only, never sent to the agent, with the same spec-over-application authority for a `server_agent` mapping), `responses_live_timings_enabled` ([migration 80](#responses-live-timings): the same per-spec snapshot of the application's live-timings opt-in — orthogonal to `responses_mode`, default off, and read by the request path for the same reason as the `applications` column above; for a `server_agent` mapping the resolved spec, not the parent application, is the authority — and spec-over-application precedence means a spec row without the flag resolves it back to `false` whatever the parent says), `api_token_mode`/`api_token`/`api_token_header_source`/`api_token_header` ([migration 74](#runtime-spec-api-token): the per-mapping upstream-token override — `api_token` is **sealed**, mirroring `applications.api_token`), `type`/`metrics_path`/`context_probe_path` ([migration 75](#runtime-spec-type-and-per-model-probing): the explicit runtime-server kind driving the per-kind metrics/context-probe endpoint defaults, plus the operator's own raw overrides — `type` `''` = auto-detect from `binary_path`'s basename), `config_files` ([migration 93](#runtime-spec-config-files), `text not null default ''`: an opaque JSON array of `{name, content}` objects — the 0..N plain-text files the agent writes into its own per-instance directory (`<config_files_dir>/<spec-id>`, `…/<spec-id>#<k>` for instance k ≥ 1) before it launches the child, `''` = none; the portal validates it at write time and the agent decodes it at launch, the store never parses it), and the instance settings ([migration 100](#model-instance-autoscaling)): operator-owned `replicable` (integer boolean like `pinned`), `min_instances`, `max_instances`, `instance_parallelism` (all `integer not null default 0`: not replicable, no warm instances, no explicit cap — at most 64 instances still, `MaxInstanceIndex` 63 — one request per instance) and agent-owned `startup_measured_ms` (`bigint not null default 0`, `0` = nothing measured), and the execution pair ([migration 109](#runtime-spec-execution-mode-wsl2)): operator-owned `execution_mode` (`text not null default 'native'`: `native` runs the binary on the agent's host, `wsl` inside a WSL2 distribution on a Windows host, [Agent-Managed Model Runtime §3.8](../cross-cutting/agent-runtime-manager.md#38-execution-modes-wsl2)) and `wsl_distro` (`text not null default ''`: the distro a `wsl` spec runs in, stored `''` for a native one), and `process_tree` ([migration 113](#4-migration-history-135-migrations), `text not null default 'direct'`: `direct`, or `job` for the opt-in Windows job-object process tree of a native spec, [Agent-Managed Model Runtime §3.9](../cross-cutting/agent-runtime-manager.md#39-the-windows-process-tree-process_tree)), and `log_files` (migration 118, `text not null default ''`: an opaque JSON array of `{name, path}` objects, the log files the agent tails, `''` = none; validated by the portal at write time, never parsed by the store, [Agent-Managed Model Runtime §14.9](../cross-cutting/agent-runtime-manager.md#149-log-files)). |
| `agent_runtime_spec_gpus` | Per-GPU VRAM demand for a spec, PK `(spec_id, gpu_vendor, gpu_index)` (migration 119; `(spec_id, gpu_index)` before): `gpu_vendor` (`text not null default ''`: `nvidia`, `amd`, `apple`, or `''`, the legacy *the host's only vendor* that pre-119 rows and older agents carry — *Legacy GPU vendor* in the [Glossary](../12-glossary.md)), operator-owned `vram_estimate_mb` and agent-owned `vram_measured_mb`, plus operator-owned `position` (migration 73, `integer not null default 0`: the operator-chosen GPU order; rows are read back `order by position, gpu_index`). |
| `agent_coresidency_rules` | The **explicit** co-residency settings of a server, PK `(application_id, mapping_a_id, mapping_b_id)` with `a < b`: a row is one pair with a `verdict` (`allow` or `forbid`, migration 98). **The absence of a row is the third state, *default***, which the application's `coresidency_mode` (migration 99) resolves; the effective verdict of a pair is derived from both and stored nowhere ([ADR-087](../09-architecture-decisions.md#adr-087--co-residency-is-a-per-server-mode-plus-a-tri-state-pair-verdict-opt-out-by-default-existing-servers-stay-opt-in)). |
| `ai_server_gpu_budgets` | Per-GPU VRAM ceiling for a server, PK `(server_id, gpu_vendor, gpu_index)` (migration 119 added `gpu_vendor`, same values as on `agent_runtime_spec_gpus`), plus the one-time `expected_uuid`/`expected_name` drift snapshot, taken from the latest telemetry sample's card of the same (vendor, index), an empty vendor on either side read as the server's legacy vendor. |
| `server_runtime_reports` | 1:1 latest runtime-config report per server (upsert-overwrite), for an agent whose configuration source is a local file: an opaque validated JSON blob with env values already masked (a spec's `config_files` are dropped by the ingest and never stored). |

### llama.cpp RPC clusters

See [ADR-096](../09-architecture-decisions.md#adr-096--llamacpp-rpc-cluster-mode-the-gateway-starts-members-first-and-stays-off-the-data-path-transport-and-network-are-chosen-per-cluster)
and [Agent-Managed Model Runtime §3.7](../cross-cutting/agent-runtime-manager.md#37-the-gateways-half-of-a-cluster).
A head is an `agent_runtime_specs` row with `cluster_enabled`; the spec row also
carries `member_mode` (`automatic` default, `manual`), `cluster_network` and
`rpc_transport` (`''` = not chosen: a save that runs the full cluster checks
resolves it to the default of that moment and stores the result, so a stored
`''` is only met on a row no such save wrote, and is then read as the default),
`lan_exposure_ack` and,
on every spec, `device_backend` (`auto` default). `ai_servers` gains
`netbird_ip` (the mesh IPv4 the peer sync records; the full-row server update never writes it), `lan_address` (an IPv4
literal or `''`), `lan_bind_only`, `rpc_member_enabled` and
`rpc_allowed_head_groups` (a JSON array of admin-group ids, `'[]'` = the
server's own admin groups), plus the LAN address source (migration 116):
`lan_source` (`auto`, `interface` or `manual`; `''` reads as `auto`),
`lan_interface_id` (the chosen reported interface under `interface`) and
`lan_interfaces` (the agent-reported LAN interface list as a sanitized JSON
array; `''` = never reported, `'[]'` = reported empty). `lan_interfaces` is
written only by `UpdateServerLANInterfaces`, never by the full-row server
update. The service layer normalises an empty
`member_mode`, `device_backend` or consent list to its default on every write
and reads an empty one as that default.

| Table | Purpose |
|---|---|
| `server_binaries` | The binary inventory per server, PK `(server_id, path)`, cascade with the server: `kind` (`llama_server`, `rpc_server`, `vllm`, `other`), `version`, `build`, `commit`, `version_source` (`agent`, `path`, or empty), `source` (`agent` rows are replaced on every agent report, `manual` rows are the operator's), `allowed` (the agent's allowlist status), `rpc_protocol` ([migration 117](#4-migration-history-135-migrations), `text not null default ''`: the RPC protocol version `X.Y.Z` the agent probed from an `rpc_server` binary, `''` = unknown, always `''` on a manual row), `reported_at`, and `version_override`, the operator's correction of a detected version, in its own column so that replacing the agent's rows never touches it. |
| `rpc_member_specs` | A **manual** member: one row per operator-defined `ggml-rpc-server` process on a server (id `rpcm_<hex>`, cascade with the server): `enabled`, `binary_path`, opaque-JSON `args`/`env`, `cache_enabled`, `device_backend`, `ram_estimate_mb` and `allowed_head_groups` (the member side's consent, a JSON array). Not an `agent_runtime_specs` row: it has no mapping. |
| `rpc_member_spec_gpus` | A manual member's GPUs, PK `(spec_id, gpu_vendor, gpu_index)` (migration 119 added `gpu_vendor`), cascade with the spec: `position` (the member's device order) and `vram_estimate_mb`. No measured column: usage is kept per head on the membership. |
| `rpc_cluster_members` | A head's membership, PK `(head_spec_id, position)` since migration 119 (`position` is the operator's member order, the `--rpc` order; before, the key was `(head_spec_id, server_id)` and a server joined a head once). A server may now serve one head several times, the head's own server included (an index on `server_id` stays); the portal allows that only for an agent that declares `rpc_cluster_same_host`. Cascade with the head spec and the server. `member_spec_id` names the manual spec (`''` = an automatic member, which has no spec row; a partial unique index makes a manual spec serve one head); `threads`, `cache_enabled`, `device_backend` and `ram_estimate_mb` are an automatic member's settings; `port` the member's RPC or relay port (a partial unique index on `(server_id, port)` where `port <> 0`, migration 106). The measured usage lives here for both modes: `ram_measured_mb` with `measured_at` (NULL until measured) and `stale`, and the current run's `run_peak_ram_mb`, `run_head_instance` and `run_started_at` (the run's identity). |
| `rpc_cluster_member_gpus` | A membership's GPUs, PK `(head_spec_id, member_position, gpu_vendor, gpu_index)` and FK `(head_spec_id, member_position)` to `rpc_cluster_members(head_spec_id, position)` (cascade), both since migration 119 (before: PK `(head_spec_id, server_id, gpu_index)`, FK by server). `server_id` stays as a plain column; `member_position` (`integer not null default 0`) was backfilled from the membership row of the same `(head_spec_id, server_id)`. Also `gpu_vendor`, `position`, an automatic member's `vram_estimate_mb`, and `vram_measured_mb` / `run_peak_vram_mb` for both modes. |
| `rpc_sessions` | Which member server a head instance used and when: `head_spec_id`, `instance`, `member_server_id`, `since`, and `until` (NULL while open). No foreign keys; closed rows are pruned with the telemetry retention. Read when a cluster request completes, to list its member hosts. |
| `usage_event_hosts` | Every server that served a cluster request's usage event, PK `(event_id, server_id)`, cascade with the event: the head's server (`role = head`) and each member server in session at completion (`role = member`) and a copy of the event's `created_at`, so the `(server_id, created_at)` index answers a member host's window scan without a join. |
| `usage_event_energy_parts` | An event's energy split per host, PK `(event_id, server_id)`, cascade with the event: `role`, `wh`, `marginal_wh` and the part's `source` (`measured`, `estimated`, `member_unpriced`), priced at that host's own price ([Telemetry §8.4.4](../cross-cutting/telemetry-usage-observability.md#844-energy-attribution)). |

### Model groups

| Table | Purpose |
|---|---|
| `model_groups` | A named priority-failover group offered to clients as a single synthetic gateway model (failover mode, subgroup traversal order, and the four combinable selection settings: `loaded_only`, `member_order`, `climb_speed_margin_percent`, `min_tokens_per_second` + `min_speed_fallback`). |
| `model_group_members` | Ordered members of a model group (a gateway model name + priority). |

### External vendor accounts (Anbieter)

An external AI vendor account ("Anbieter") owned by one user: a plain platform API
key, or an experimental consumer-subscription OAuth connection, or (api key only)
one of five OpenAI-compatible hosted vendors or the native Google Gemini vendor,
routed as the owner's own candidate, or, once its owner has **shared** it, as a
candidate of the principals provisioned into a resource group that contains it.
Distinct from the overloaded "provider" adapter term and from
`AIServer` ([ADR-049](../09-architecture-decisions.md#adr-049--vendor-accounts-are-a-first-class-entity-the-subscription-oauth-path-is-experimental-and-tos-restricted)).
See [External Vendor Accounts](../cross-cutting/external-vendor-accounts.md) for
what these tables are for (migration 114 adds the two group tables below and `usage_events.vendor_group_id`); all three plus the `usage_events.account_id` column
below are migration 82 (migration 83 adds `vendor_accounts.model_prefix` and
`vendor_account_models.display_name`; migration 84 adds the spend-control and
credit-state columns of `vendor_account_usage`; migration 86 adds
`vendor_accounts.base_url`). Sharing is migrations 90 to 92: 90 adds the sixth
co-manager flag `user_group_managers.can_manage_vendor_accounts`, 91 adds
`vendor_accounts.share_level` and `vendor_accounts.system_group_id` plus the
`vendor_account_admin_groups` table, and 92 adds the `resource_group_vendor_accounts`
link table ([ADR-060](../09-architecture-decisions.md#adr-060--shared-vendor-accounts-a-tiered-share-level-a-pure-routing-grant-authorization-by-level-and-a-per-account-opt-in)).
Which of a principal's reachable accounts an API token may use is **not** stored on
these tables: it is the token's own
`api_tokens.vendor_provider_access` column (migration 85, above), for a user token
and for a service token (writable on create and update for both). Neither are the
switches that turn the feature, its subscription accounts, or its sharing off: the master flag
`vendor_accounts_enabled`, the narrower `vendor_subscriptions_enabled` and the two
sharing switches `vendor_account_sharing_enabled` and
`vendor_subscription_sharing_enabled` are ordinary
rows of the schemaless `system_settings` key/value table
([config](config-env.md#vendor-accounts-system-settings-no-env-var-form)), so the
switches needed no migration, and turning one off keeps every `vendor_accounts` row
(a subscription account stops routing and being listed, a paused sharing leaves every
level, link and root as stored and only makes every account behave as personal;
nothing is deleted or rewritten).

| Table | Purpose |
|---|---|
| `vendor_accounts` | One account per `(owner_user_id` → `users(id)` `on delete cascade)`: `vendor` (`openai`/`anthropic`, one of the five OpenAI-compatible ids `xai`/`openrouter`/`kilo`/`google`/`openai_compatible`, or `google_native` for the native Gemini dialect, which needs no migration because the column is free text; [ADR-052](../09-architecture-decisions.md#adr-052--openai-compatible-vendors-are-presets-over-one-openai-client-a-stored-root-url-plus-a-registry-derived-path-prefix)), `auth_type` (`api_key`/`subscription`; an OpenAI-compatible vendor and `google_native` are `api_key` only), `name`, `status` (`active`/`disabled`/`needs_reconnect`), and the two **sealed** credential columns — `api_key` (`text not null default ''`, populated when `auth_type = api_key`) and `oauth_tokens` (`text not null default ''`, the sealed OAuth token-set JSON, populated when `auth_type = subscription`). `model_prefix` (`text not null default ''`, since migration 83; `''` = none) is the optional per-account namespace for the account's model ids — stored verbatim by the store, validated by the service (at most 64 bytes from `A-Z a-z 0-9 - _ . ~ : / @ +`, no `..`) and **applied** to the account's model rows: `vendor_account_models.gateway_model = model_prefix + upstream_model`. `base_url` (`text not null default ''`, since migration 86) is the upstream **root** URL of an OpenAI-compatible or `google_native` account, stored without `/v1` or any other path prefix (the gateway adds the vendor's prefix from its preset registry, which lives in code, not in a column) and `''` for the bespoke `openai`/`anthropic` accounts; the service defaults and validates it at create (https only, no userinfo/query/fragment) and it is **immutable** afterwards, so the store's update never rewrites it. At most one credential column is set per row — an unconnected subscription account or a keyless api-key account has neither (the exclusivity is enforced in the service, not the schema); both hold the `enc:`/`plain:` envelope ([ADR-007](../09-architecture-decisions.md#adr-007--secrets-at-rest-the-encplain-scheme)), never plaintext. Since migration 91 two more columns carry the **share model**: `share_level` (`text not null default 'none'`: `none` = a personal account, the value every pre-existing row reads back from the `DEFAULT` with no data step; `shared` or `full` = the account enters the sharing model, the level deciding how much a co-manager may do, see [External Vendor Accounts §1.1](../cross-cutting/external-vendor-accounts.md#11-share-levels)) and `system_group_id` (`text not null default ''`: the immutable **containment root**, the one system group every management group and every linked resource group of a shared account must sit under, opaque with no foreign key like `ai_servers.system_group_id`; `''` until the account is first raised). `share_level` is `text` like the table's other free-text enums (`auth_type`, `status`), because three named states read better than two booleans; the service validates it and reads anything it does not recognise as `none`. Neither column is written by the full-row `UpdateVendorAccount` nor by `CreateVendorAccount` (so a zero-value struct can never write an empty string over the `DEFAULT`): each has its own narrow writer (`UpdateVendorAccountShareLevel`, `UpdateVendorAccountSystemGroup`), and `ClearVendorAccountSharing` returns an account to `none` in one transaction. Since migration 110 `share_usage_with_members` (`integer not null default 0`) is the owner's opt-in to let members who reach the account through sharing also see its usage figures (rate limits and spend, in the portal's member view and dashboard) and its subscription usage limits in Claude Code (the owner always does; every pre-existing row reads `0` = off); it has its own narrow writer, `UpdateVendorAccountShareUsage`, and neither `CreateVendorAccount` nor `UpdateVendorAccount` writes it. The resolver stamps it, with the owner's user id, onto every vendor target (`Target.VendorShareUsageWithMembers`, `Target.VendorAccountOwnerUserID`). Since migration 120 `decision_emulation` (`integer not null default 0`) is the owner's opt-in to answer decision requests by emulation on the account's chat model, accepted on an OpenAI subscription account only (the service refuses it elsewhere; every pre-existing row reads `0` = off); like `share_usage_with_members` it has its own narrow writer, `UpdateVendorAccountDecisionEmulation`, and neither `CreateVendorAccount` nor `UpdateVendorAccount` writes it ([ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380)). Indexed on `owner_user_id`. Since [migration 122](#4-migration-history-135-migrations) it also carries `auto_usage_refresh` (`integer not null default 0`): the owner-or-co-manager switch for the traffic-coupled usage pull ([External Vendor Accounts §5.5](../cross-cutting/external-vendor-accounts.md#55-the-dedicated-usage-refresh-and-its-lazy-ttl)), off by default, written only through `SetVendorAccountAutoUsageRefresh`. |
| `vendor_account_models` | The model catalog an account serves, PK `(account_id, gateway_model)`, `account_id` → `vendor_accounts(id)` `on delete cascade`: `gateway_model` (the id a client requests — the account's `model_prefix` plus `upstream_model`), `upstream_model` (the vendor's own id, the one the vendor is sent), `api_flavor` (`openai`/`anthropic`) and `display_name` (`text not null default ''`, since migration 83; the vendor's human-readable model name, `''` when it supplied none). The set is replaced as a whole in one transaction (`SetVendorAccountModels`) by three callers — the account-creation seed, discovery and a prefix re-label — the latter two serialized by the per-account lock. At **account creation** it is seeded with a small static fallback keyed by vendor **and** auth type: an OpenAI `subscription` account gets only `gpt-5` / `gpt-5-mini` (the models the Codex backend is known to serve), an OpenAI `api_key` account the full set including `gpt-4.1` / `o3`, Anthropic the same set for both, and a preset account (OpenAI-compatible or native Gemini) **nothing** (empty). **Discovery** — at a subscription connect, at the creation of a preset account (OpenAI-compatible or native Gemini) with its key, and on an explicit model refresh by the account's owner or, for a shared api-key account, a co-manager — then replaces it with the vendor's real list (at most 1000 rows); a failed or empty discovery leaves the rows untouched, and a prefix change re-labels them in place. There is no catalog-edit endpoint, so the set is not user-narrowable, and **no backfill**: nothing rewrites an existing account's catalog at upgrade, so an account keeps its seeded rows (a subscription account created before the auth-type split still carries `gpt-4.1` / `o3`) until its owner refreshes the models or reconnects. See [Dynamic model discovery](../cross-cutting/external-vendor-accounts.md#6-dynamic-model-discovery-and-the-model-prefix). |
| `vendor_account_usage` | The latest rate-limit snapshot, one row per account, scraped off the account's upstream responses and, for an OpenAI subscription, also pulled from the vendor's usage endpoint by the dedicated usage refresh, on a models refresh and at a connect, and for an OpenRouter or Kilo api key by its own pull (PK `account_id` → `vendor_accounts(id)` `on delete cascade`): `five_hour_pct`/`weekly_pct` (`double precision not null default -1`, `-1` = that window is **unknown**, never a real 0 %), the nullable `five_hour_reset_at`/`weekly_reset_at` reset times, an opaque `credit_balance` string, and `updated_at` (the time of the **last write**, not a per-field freshness). Since migration 84 the row also carries a Codex **Business** plan's spend control and credit state, which the active usage pull reports and the passive scrape never sets: `spend_unit` (e.g. `credit`) and the vendor's raw amounts `spend_limit` / `spend_used` / `spend_remaining` (all `text not null default ''`, kept as strings so the unit and the exact digits survive, `''` = unknown), `spend_used_pct` (`double precision not null default -1`, `-1` = unknown, like the windows), the nullable `spend_reset_at`, and `credit_status` (`text not null default ''`: `unlimited` / `has_credits` / `none`, `''` = unknown). Written best-effort by both writers of a subscription's row, which merge into the stored row so a write keeps each known field and never blanks one (an OpenRouter or Kilo account's pull is its row's only writer and replaces the row as fetched) ([Usage & limits](../cross-cutting/external-vendor-accounts.md#5-usage--limits)); the rate-limit windows are percentages only (neither vendor exposes an absolute window cap), so the "N of M" in the row is the Business plan's credit allowance or, for an OpenRouter key, its USD limit, which the same `spend_*` columns carry (a Kilo balance goes into `credit_balance`); the OpenRouter and Kilo usage pulls needed no migration. |
| `vendor_account_cost_limits` | The owner-set **cost limits** of a vendor account ([migration 123](#4-migration-history-135-migrations), [ADR-127](../09-architecture-decisions.md#adr-127--vendor-cost-limits-are-read-time-vendor-cost-with-a-tolerance-band-enforced-after-resolve-with-a-same-group-only-fallback)), PK `(account_id, scope)`, `account_id` → `vendor_accounts(id)` `on delete cascade`: `scope` (`per_user`, what each other principal may spend on the account, the owner exempt; or `total`, the account's spend by every principal), `amount`, `currency` (`EUR` or `USD`), `period` (`day`, `week` or `month`), `tolerance_pct` (0 to 100; amount and tolerance `double precision`) and `updated_at`. At most one row per scope; deleting the row removes the limit. A limit's spend is never stored: it is computed at read time ([External Vendor Accounts §5.7](../cross-cutting/external-vendor-accounts.md#57-limits)). |
| `vendor_account_groups` | A user's personal **vendor account group** (migration 114): `id` (`vag_` + 32 hex), `owner_user_id` → `users(id)` `on delete cascade` (indexed), `vendor` (fixed at create; one vendor id, so `google` and `google_native` cannot mix), `name`, `model_prefix` (`''` = none), `status` (`active` / `disabled`, default `active`), the three switch-over thresholds `threshold_five_hour_pct`, `threshold_weekly_pct` and `threshold_credits_pct` (`integer not null default 99`, validated 1..100 by the service), `created_at`, `updated_at`. [External Vendor Accounts §12](../cross-cutting/external-vendor-accounts.md#12-vendor-account-groups). |
| `vendor_account_group_members` | The ordered members of a group (migration 114; the twin of the link tables of migrations 91 and 92): `group_id` → `vendor_account_groups(id)` and `vendor_account_id` → `vendor_accounts(id)`, both `on delete cascade` (deleting the group, or a member account, drops the link row), `position` (1-based, lower is preferred); `unique(group_id, vendor_account_id)` lists a member once and `unique(group_id, position)` keeps positions distinct, plus an index on `vendor_account_id` for the reverse lookup. An account may sit in several groups. Consumers rely on the member **order**, never on positions being contiguous (the memory store renumbers after an account delete, the SQL cascade leaves gaps). |
| `vendor_account_admin_groups` | The **management groups** of a shared account (migration 91; the vendor-account twin of `server_admin_groups`): `(vendor_account_id, group_id)` with `created_at`, `vendor_account_id` → `vendor_accounts(id)` and `group_id` → `user_groups(id)`, both `on delete cascade`, `unique(vendor_account_id, group_id)` so a link is idempotent, and an index on `group_id` for the reverse lookup (which accounts does this group manage). An owner or co-manager (holding `can_manage_vendor_accounts`) of a linked admin group is a **co-manager (CM)** of the account while it is `shared` or `full`; the link alone grants nothing at `none`. Memory mode cascades an account delete by a single-key delete but, like `server_admin_groups`, leaves a dangling entry when a *user group* is deleted (harmless: routing never reads this table). |
| `resource_group_vendor_accounts` | The **resource-group link** of a shared account (migration 92; the twin of `resource_group_servers`): `(resource_group_id, vendor_account_id)` with `created_at`, `resource_group_id` → `resource_groups(id)` and `vendor_account_id` → `vendor_accounts(id)`, both `on delete cascade`, `unique(resource_group_id, vendor_account_id)`, and an index on `vendor_account_id` (which groups hold this account). A principal provisioned into a linked resource group can **route** to the account while it is live-`shared`/`full`; the row is necessary, never sufficient, so a link that outlives its level grants nothing. The memory driver keys it `resource_group_id → account` and cascades an account delete (and `ClearVendorAccountSharing`) by a reverse loop over every group, and a resource-group delete by a single-key delete. |

### Telemetry, availability & hardware

| Table | Purpose |
|---|---|
| `server_telemetry` | Latest routing-scorer summary per server (CPU load, RAM/VRAM, active requests, queue depth, latency, error rate, provider health) — 1:1, upsert-overwrite. |
| `server_telemetry_samples` | Rich time-series performance samples pushed by the ServerAgent (CPU/mem/swap/load averages, GPU/network/disk JSON (`disks_json`, migration 127), optional power draw and CPU temperature). |
| `server_availability_samples` | Time-series reachability samples (health, reachable/active application counts, agent-reporting flag, NetBird-connected flag). |
| `server_hardware` | Latest static hardware inventory reported by the agent (1:1, upsert-overwrite) as a privacy-scrubbed JSON blob — never serials, board/chassis UUIDs, or MAC addresses. |
| `agent_tokens` | The bearer credential a ServerAgent uses to authenticate to the gateway — exactly one per server (`server_id` is unique). |

### Certificates

| Table | Purpose |
|---|---|
| `certificates` | One ACME-managed TLS certificate per domain (`kind` = `gateway`/`server`/`public`); sealed private key, fingerprint, issuer fingerprint (self-signed CA rotation detection), issue/attempt/error bookkeeping. |

### Groups, projects, services & resource groups

| Table | Purpose |
|---|---|
| `user_groups` | The system → admin → user group tree (`tier`, optional `parent_group_id`, optional `owner_user_id`). Two fixed, migration-seeded default groups exist for idempotent seeding. |
| `user_group_members` | `(group_id, user_id)` membership, with state (`member`/`invited`) and inviter. |
| `user_group_managers` | Per-group co-managers, with six independently-toggleable permission flags (plus, since migration 126, `can_manage_storage_servers`, default off) (users, group, servers, services, resources and, since migration 90, vendor accounts: `can_manage_vendor_accounts`, `integer not null default 1` like its five siblings so no existing co-manager is narrowed, grandfathered to "full co-manager rights"). |
| `projects` | A cross-user grouping for usage attribution; optionally "coupled" to exactly one user-group (no individual members, owner derived from the group). |
| `project_members` | `(project_id, user_id)` membership. |
| `project_groups` | `(project_id, group_id)` — user-groups assigned to a project. |
| `services` | A service account: name/description/status, admin-group containment root. |
| `service_delegates` | Users delegated to manage a service, at one of two stages (token-delegate vs. full-delegate). |
| `service_allowed_models` | The gateway-model allowlist for a service's tokens. |
| `service_admin_groups` | `(service_id, group_id)` — admin groups that may manage a service. |
| `server_admin_groups` | `(server_id, group_id)` — admin groups that may manage a server. |
| `vendor_account_admin_groups` | `(vendor_account_id, group_id)` — admin groups that may manage a shared vendor account (see [External vendor accounts](#external-vendor-accounts-anbieter)). |
| `resource_groups` | A named management container for AI-servers (admin-group permissions model). |
| `resource_group_servers` | `(resource_group_id, server_id)` — member servers. |
| `resource_group_vendor_accounts` | `(resource_group_id, vendor_account_id)` — shared vendor accounts a resource group offers to the principals provisioned into it (see [External vendor accounts](#external-vendor-accounts-anbieter)). |
| `resource_group_admin_groups` | `(resource_group_id, group_id)` — admin groups that may manage the resource group. |
| `resource_group_storage_provisions` | Storage-access targets of a resource group (migration 126): same `(resource_group_id, target_kind, target_id)` shape as `resource_group_provisions`, cascading with the group, but a separate set that never grants routing ([ADR-132](../09-architecture-decisions.md#adr-132--storage-access-provisions-are-a-separate-set-and-never-grant-routing)). |
| `resource_group_provisions` | Polymorphic "provisioned for" targets of a resource group (`target_kind` ∈ user_group/admin_group/user/service, `target_id` — no FK, since the target table depends on `target_kind`). |

### Storage servers

| Table | Purpose |
|---|---|
| `storage_packages` | The gateway-held catalog of the packages on storage servers ([migration 128](#4-migration-history-135-migrations)): `id` (`spk_` + 32 hex), `server_id` (cascades with the server), `kind` (`binary` or `model`), `category` (models only: `chat`, `embedding`, `reranker`, `image`, `asr`, `tts` or `other`; `''` for a binary), `name`, `version` (binaries only; `''` for a model, which has none), `archive_format` (`zip` or `tar.gz` for a binary, `''` otherwise), `source` (`upload` or `huggingface`), `hf_repo` and `hf_revision` (the repository and the resolved commit of an import), `state` (`ingesting`, `ready`, `failed`, `deleting`, `missing`), `error` (the code of a failed or rejected package), `entries_json` (a binary's archive listing as the agent reported it, `''` otherwise), `created_by`, `size_bytes` and `unpacked_bytes` (`bigint`, [ADR-005](../09-architecture-decisions.md#adr-005--postgresql-needs-wide-column-types)), `descriptor_json` and `platform` (since [migration 130](#4-migration-history-135-migrations): a binary's validated, re-marshalled `op-package.json` and its platform key, both `''` for a legacy package and a model, [Storage Servers §20](../cross-cutting/storage-servers.md#20-install-packages-descriptor-scripts-and-snapshots)), `created_at`, `updated_at`; `unique(server_id, kind, category, name, version)`, so a model key is `(category, name)` and a binary key `(name, version)` ([Storage Servers §7](../cross-cutting/storage-servers.md#7-the-storage-catalog)). |
| `storage_package_files` | The files of a ready package, cascading with it: `rel_path`, `size`, `sha256`, `hf_path` (the repository path of an imported file, `''` for an upload); `unique(package_id, rel_path)`. |
| `storage_jobs` | The transfer jobs and their history: `id` (`sjb_` + 32 hex), `kind` (`upload`, `hf_import`, `storage_delete`, `copy`, `delete_installed`), `state` (`queued`, `running`, `done`, `failed`, `cancelled`), `initiated_by`, `source_server_id` (the storage server of an ingest, delete or copy; `''` for a `delete_installed` job, which has no source), `target_server_id` (the AI server of a `copy` or `delete_installed` job, `''` otherwise), `package_id` (`''` for a `delete_installed` job, so it never makes a catalog package busy), `package_snapshot` (the package as it was when the job was created, JSON), `secret_sealed` (an upload's session secret, sealed like other secrets, [ADR-007](../09-architecture-decisions.md#adr-007--secrets-at-rest-the-encplain-scheme)), `error_code`, `error_message`, `result_json` (what a finished job produced, stored up to 1 MiB), `bytes_total`, `created_at`, `started_at`, `finished_at`, `expires_at`, and since [migration 131](#4-migration-history-135-migrations) `install_target` (where a copy installs: `native`, the default every other kind keeps, or `wsl:<distro>`), `script_log` (the bounded tail of a scripted copy's output, at most 16 KiB, stored with its outcome) and `snapshot_digest` (the digest over a scripted copy's sealed tree from its `done` result), the last two `''` by default. **No foreign keys**: the history, with its snapshot, outlives both the package and the server. Indexed on `(source_server_id, created_at)` (the storage-scope job list, which lists a server's jobs by source only), `(target_server_id, created_at)` (the server-scope copy list), `state` and, since [migration 129](#4-migration-history-135-migrations), `(kind, finished_at)`. A `delete_installed` job's snapshot carries the package's kind, category, name and version and the `install_job_id` it removes ([Storage Servers §19](../cross-cutting/storage-servers.md#19-installed-packages-and-their-deletion)). Rows are never pruned automatically: the table is the audit trail ([Storage Servers §12](../cross-cutting/storage-servers.md#12-ingest-jobs-progress-and-history)). |
| `server_transfer_capabilities` | One row per server, cascading with it: the storage-role capability document (`storage_json`) and an install-role one (`install_json`, which also carries the effective `allow_installed_binaries` opt-in, and from a 0.29.0 agent the host `platform`, the effective `allow_scripts` and the `targets` rows, when the agent reports them) as the agent reported them in telemetry, each the validated JSON or `''` until reported, plus `updated_at`. Since [migration 133](#4-migration-history-135-migrations) also `mirror_json` and `mirror_client_json` (nullable): the storage mirror's `mirror` and `mirror_client` capability blocks, stored verbatim; the gateway's in-memory copy of the latest blocks wins over them, they serve after a restart ([Storage Mirror §11](../cross-cutting/storage-mirror.md#11-documents-reports-and-budgets)). A write for an unknown server fails on the foreign key (`ErrNotFound` in every driver). Written only when the document differs from what the process last wrote. |
| `server_installed_packages` | The packages an AI server's agent reports as installed, from its install ledger ([migration 129](#4-migration-history-135-migrations), [Storage Servers §19](../cross-cutting/storage-servers.md#19-installed-packages-and-their-deletion)): `server_id` (cascades with the server), `install_job_id` (the copy job that installed it), `package_id` (`''` when unknown), `kind`, `category` and `version` (`''` where they do not apply), `name`, `digest` (the package digest, the same function as the catalog's, compared for "already present" and "collision"), `path` (the absolute installed path), `files` (`integer`, clamped at ingest), `bytes` (`bigint`), `installed_at`, and since [migration 132](#4-migration-history-135-migrations) `target` (`native`, the default, or `wsl:<distro>`; the `path` is then a POSIX path inside the distro), `snapshot_digest` (the digest the agent recomputed from the tree on disk), `verification_state` and `verification_class` (its last verification result: `ok`, or `failed` with an allowlisted class; `''` without one) and `verified_at` (since when that result holds, nullable). These four are a display-only witness that never permits a start, a copy or a delete ([Storage Servers §20](../cross-cutting/storage-servers.md#20-install-packages-descriptor-scripts-and-snapshots)); primary key `(server_id, install_job_id)`, index `(server_id, kind, category, name, version)`. Replaced **wholesale** from each `installed_packages` delta of the agent's telemetry; a finished delete does not edit it, the next delta does. |

### Storage mirror

The storage mirror's desired state and history ([migrations 133 to 135](#4-migration-history-135-migrations), [Storage Mirror](../cross-cutting/storage-mirror.md)). Source and profile ids carry no foreign key outside their own tables, and runs, their results and fills are history that outlives profiles and servers (only `mirror_cache_deletes` cascades with its server).

| Table | Purpose |
|---|---|
| `mirror_sources` | One upstream index: `id` (`msrc_` + 32 hex), `name` (unique, `^[a-z0-9][a-z0-9-]{0,31}$`, not `v1`, `r` or `files`), `type` (a reported source type: `pypi`, `huggingface`, `files`, `apt` or `oci`), `config_json` (the type's config fields), `redirect_hosts_json` (the allowlisted extra hosts, at most 16, each a bare host name or `*.<domain>`), `variant_group` (sources of one group are alternatives, such as the PyTorch builds), `sync` (`integer`, unused: there is no sync between storage servers), `created_at`, `updated_at`. |
| `mirror_profiles` | A client profile: `id` (`mprf_` + 32 hex), `name` (unique), `target_json` (the prefill target: for pypi `platform`, `python_version`, `manylinux`; for apt `codename`, `arch`; for oci `oci_platform`), `created_at`, `updated_at`. |
| `mirror_profile_sources` | The sources of a profile in order, cascading with it: `source_id`, `position`, `primary_source` (the source a target's setup points at: exactly one per source type whose descriptor sets `primary`, today `pypi`, `huggingface` and `files`), `port_offset` (`integer not null default -1`, since migration 135: the gateway-assigned offset of the source's own forwarder port on the profile's AI servers, for a source whose type descriptor sets `own_port`, today `oci`; `-1` for every other source); primary key `(profile_id, source_id)`. |
| `mirror_prefill_entries` | A profile's prefill list, cascading with it: `position`, `type`, `spec` (a pypi requirement line, an apt package spec, an oci image reference, or the canonical compact JSON of a `huggingface` or `files` spec); primary key `(profile_id, position)`. |
| `storage_mirror_settings` | Per storage server, cascading with it: `internet` (the gateway's half of the online switch), `retention` (`keep`, the default, or `lru`), `max_bytes` (`bigint`, `0` = none), `updated_at`. |
| `storage_mirror_sources` | The sources a storage server serves, cascading with it: `source_id`, `priority` (failover order, lower first), `credential_env` (the name of an agent environment variable in the `OP_MIRROR_CRED_` namespace, never a credential); primary key `(server_id, source_id)`. |
| `mirror_identities` | The mirror keys, cascading with the server: `kind` (`ai`, the read key, or `storage`, the peer key), `profile_id` (the assigned profile of an `ai` identity, nullable), `container_access`, `key_sealed` (the key, sealed like other secrets, [ADR-007](../09-architecture-decisions.md#adr-007--secrets-at-rest-the-encplain-scheme)), `key_created_at`, `updated_at`; primary key `(server_id, kind)`. |
| `mirror_prefill_runs` | Prefill runs: `id` (`mpfr_` + 32 hex), `profile_id`, `resolver_server_id`, `state` (`queued`, `resolving`, `filling`, `done`, `failed`), `code`, `trigger_kind` (`manual`, `list_changed`, `target_changed` or `sources_changed`), `entries_json` (the list the run resolves), `created_at`, `started_at`, `finished_at`, `progress_at` (the stall clock). Indexed on `(profile_id, created_at)` and `state`. |
| `mirror_prefill_results` | The per-entry results of a run, cascading with it: `position`, `type` and `spec` (the entry as the run resolved it, so a later list change does not relabel it), `state`, `code`, `message`; primary key `(run_id, position)`. |
| `mirror_prefill_fills` | The fills of a run, cascading with it: `server_id`, `source_name`, `holder_server_id`, `paths_json`, `state`, `done`, `failed`, `code`, `progress_at`; primary key `(run_id, server_id, source_name)`. |
| `mirror_cache_deletes` | Cache deletes, cascading with the server: `id` (`mcdl_` + 32 hex), `source_name`, `prefix`, `exact` (`integer not null default 0`, since migration 134: `1` deletes the one entry whose key is `prefix` instead of everything below it), `state`, `code`, `entries` and `bytes` (`bigint`), `created_at`, `finished_at`, `progress_at`. Indexed on `server_id`. |

### System settings & preferences

| Table | Purpose |
|---|---|
| `system_settings` | A generic key/value store for portal-wide settings (SMTP config, NetBird token, feature toggles, …). It also holds runtime-managed keys that no settings form edits, such as the per-server benchmark override lease, `benchmark_override_lease:<server_id>` ([Agent-Managed Model Runtime §11.10](../cross-cutting/agent-runtime-manager.md#1110-load-time-of-an-agent-model-the-stop-all-the-temporary-unpin-and-the-override-lease)). |
| `pricing_price_list` | The admin-loaded vendor price list, **at most one row** (`id integer primary key check (id = 1)`; [migration 121](#4-migration-history-135-migrations)): `source` (`url` or `upload`), `source_ref` (the URL or the file name), `loaded_at`, `model_count` and `body`, the LiteLLM list filtered to the snapshot shape. No row means the embedded snapshot applies. Written and cleared only by an admin ([External Vendor Accounts §5.6](../cross-cutting/external-vendor-accounts.md#56-cost-price-table-and-api-equivalent)). |
| `vendor_account_prices` | The per-account subscription price history, append-only ([migration 122](#4-migration-history-135-migrations)): `id` (`vap_…`), `account_id` (cascade with `vendor_accounts`), `valid_from`, `monthly_price` (`double precision`, positive), `currency` (`EUR` or `USD`), the nullable `manual_factor` (credits per USD on a credit plan, window percent per USD otherwise), `created_at` and `created_by`. Indexed on `(account_id, valid_from)`. The price in force at an instant is the latest `valid_from` at or before it; before the first entry the earliest applies. Never edited, so a changed price keeps pricing history by the figure that was in force ([External Vendor Accounts §5.6](../cross-cutting/external-vendor-accounts.md#56-cost-price-table-and-api-equivalent)). |
| `vendor_account_credit_readings` | The spend readings of a credit-plan account's usage pull ([migration 122](#4-migration-history-135-migrations)), PK `(account_id, at)`, cascade with the account: `spend_used`, `spend_limit` (both `double precision`) and the nullable `spend_reset_at` (whole seconds UTC). One row per pull of a snapshot with a parseable spend control, pruned after 90 days at most once an hour; the credit factor is learned from these ([External Vendor Accounts §5.6](../cross-cutting/external-vendor-accounts.md#56-cost-price-table-and-api-equivalent)). |
| `user_ui_preferences` | Per-user opaque JSON preferences, keyed by `(user_id, key)`. |

### Migration bookkeeping

| Table | Purpose |
|---|---|
| `schema_migrations` | `(version, name, applied_at)` — one row per applied migration; see [Persistence §3](../cross-cutting/persistence.md#3-the-migration-runner). |

## 2. Core entity relationships

The diagram below keeps to the load-bearing core — the tables every request
touches on its way through auth, routing, and usage recording — not the full
~40-table schema above.

```mermaid
erDiagram
    USERS {
        string id PK
        string email
        string role
        string status
    }
    SESSIONS {
        string id PK
        string user_id FK
        string secret_hash
        datetime expires_at
        datetime elevated_until "nullable, step-up"
    }
    API_TOKENS {
        string id PK
        string user_id FK "nullable: service token has none"
        string service_id FK "nullable"
        string kind "user | service"
        string secret_hash
        string status
        string server_override "optional forced server id"
        string vendor_provider_access "migration 85, JSON policy, '' = no vendor access"
    }
    AI_SERVERS {
        string id PK
        string name
        string domain
        string provider "ollama | vllm | llama_cpp"
        string status
        string health_status
    }
    SERVER_OWNERS {
        string server_id FK
        string user_id FK
    }
    APPLICATIONS {
        string id PK
        string server_id FK
        string type
        int port
        string status
        int priority
        int weight
    }
    MODEL_MAPPINGS {
        string id PK
        string application_id FK
        string gateway_model_name
        string app_model_name
        string status
    }
    MODEL_MAPPING_CAPABILITIES {
        string mapping_id FK "PK part, on delete cascade"
        string capability "PK part, open vocabulary"
        string verdict "yes | no -- absent row = unknown"
        string source "manual | vision_benchmark | llama_cpp_props | ollama_api_show | llama_cpp_timings | sdcpp_capabilities | audiocpp_models | systemone_probe | strata_models | legacy"
        datetime checked_at
    }
    AGENT_TOKENS {
        string id PK
        string server_id FK "unique: one per server"
        string secret_hash
    }
    USAGE_EVENTS {
        string id PK
        string user_id "denormalized, no FK"
        string token_id "denormalized, no FK"
        string model
        string host "denormalized server id"
        string account_id "denormalized vendor account id, '' off-path"
        string status
        int total_tokens
    }
    VENDOR_ACCOUNTS {
        string id PK
        string owner_user_id FK "on delete cascade"
        string vendor "openai | anthropic | xai | openrouter | kilo | google | google_native | openai_compatible"
        string auth_type "api_key | subscription"
        string status "active | disabled | needs_reconnect"
        string base_url "migration 86, '' = bespoke vendor"
        string share_level "migration 91, none | shared | full"
        string system_group_id "migration 91, containment root, '' = unshared"
        string api_key "sealed, '' unless api_key"
        string oauth_tokens "sealed, '' unless subscription"
    }
    VENDOR_ACCOUNT_ADMIN_GROUPS {
        string vendor_account_id FK "on delete cascade"
        string group_id FK "user_groups, on delete cascade"
    }
    RESOURCE_GROUP_VENDOR_ACCOUNTS {
        string resource_group_id FK "on delete cascade"
        string vendor_account_id FK "on delete cascade"
    }
    VENDOR_ACCOUNT_GROUPS {
        string id PK "vag_ + 32 hex (migration 114)"
        string owner_user_id FK "on delete cascade"
        string vendor
        string name
        string model_prefix
        string status "active | disabled"
        int threshold_five_hour_pct "default 99"
        int threshold_weekly_pct "default 99"
        int threshold_credits_pct "default 99"
    }
    VENDOR_ACCOUNT_GROUP_MEMBERS {
        string group_id FK "on delete cascade"
        string vendor_account_id FK "on delete cascade"
        int position "unique per group"
    }
    VENDOR_ACCOUNT_MODELS {
        string account_id FK "PK part, on delete cascade"
        string gateway_model "PK part"
        string upstream_model
        string api_flavor "openai | anthropic"
    }
    VENDOR_ACCOUNT_USAGE {
        string account_id PK "FK, on delete cascade"
        float five_hour_pct "-1 = unknown"
        float weekly_pct "-1 = unknown"
        string credit_balance
        string spend_unit "migration 84, '' = unknown"
        string spend_limit "raw vendor string"
        string spend_used "raw vendor string"
        string spend_remaining "raw vendor string"
        float spend_used_pct "-1 = unknown"
        datetime spend_reset_at "nullable"
        string credit_status "unlimited | has_credits | none"
    }

    USERS ||--o{ SESSIONS : "authenticates"
    USERS ||--o{ API_TOKENS : "owns (nullable for service tokens)"
    USERS ||--o{ SERVER_OWNERS : "co-owns via"
    AI_SERVERS ||--o{ SERVER_OWNERS : "owned via"
    AI_SERVERS ||--o{ APPLICATIONS : "hosts"
    AI_SERVERS ||--o| AGENT_TOKENS : "authenticates agent"
    APPLICATIONS ||--o{ MODEL_MAPPINGS : "exposes"
    MODEL_MAPPINGS ||--o{ MODEL_MAPPING_CAPABILITIES : "has verdicts for"
    USERS ||--o{ USAGE_EVENTS : "records (denormalized)"
    API_TOKENS ||--o{ USAGE_EVENTS : "records (denormalized)"
    USERS ||--o{ VENDOR_ACCOUNTS : "owns"
    VENDOR_ACCOUNTS ||--o{ VENDOR_ACCOUNT_MODELS : "serves"
    VENDOR_ACCOUNTS ||--o| VENDOR_ACCOUNT_USAGE : "has snapshot"
    VENDOR_ACCOUNTS ||--o{ VENDOR_ACCOUNT_ADMIN_GROUPS : "managed by (shared)"
    VENDOR_ACCOUNTS ||--o{ RESOURCE_GROUP_VENDOR_ACCOUNTS : "offered by (shared)"
    USERS ||--o{ VENDOR_ACCOUNT_GROUPS : "owns (personal)"
    VENDOR_ACCOUNT_GROUPS ||--o{ VENDOR_ACCOUNT_GROUP_MEMBERS : "orders"
    VENDOR_ACCOUNTS ||--o{ VENDOR_ACCOUNT_GROUP_MEMBERS : "member of"
```

`MODEL_MAPPING_CAPABILITIES` is on the request path: the candidate query joins
it **once**, filtered to the `live_progress` capability, so one row per
mapping still comes back. A mapping with no row for that capability is UNKNOWN
for it, which is why the join is a LEFT join. There was a second such join,
filtered to `mtp`, until the scorer's flat MTP bonus — its only reader — was
deleted ([ADR-040](../09-architecture-decisions.md#adr-040--the-flat-mtp-bonus-is-deleted-mtp-splits-into-a-declared-trait-and-an-observed-one)).

`SERVER_OWNERS` is the `(server_id, user_id)` join table connecting `USERS`
and `AI_SERVERS` many-to-many. `USAGE_EVENTS`'s links to `USERS` and
`API_TOKENS` are deliberately **not** enforced foreign keys — see
[Persistence §1](../cross-cutting/persistence.md) and the `usage_events`
row above — so a request's usage history outlives the user, token, server,
service, or project that produced it.

## 3. Key domain types

| Go type | File | Purpose |
|---|---|---|
| `store.User` | `internal/store/models.go` | A local account (role/status/language/TOTP/password state). |
| `store.TokenRecord` | `internal/store/models.go` | An API token — user- or service-owned, with override/attribution fields, the stored vendor-access policy (`VendorProviderAccess`, the JSON string; `store.DecodeVendorAccess` / `EncodeVendorAccess` convert it to and from `auth.VendorAccess`) and the Claude-model-aliases opt-in (`ClaudeModelAliases`, mirrored on the request-time `auth.Token`). |
| `auth.VendorAccess` / `VendorAccessEntry` | `internal/auth/vendor_access.go` | The decoded per-token vendor-account access policy carried on `auth.Token`: the `All` switch plus the opted-in accounts, each with an optional prefix override. The zero value is the strict default, no vendor access; `routing.TokenVendorPrefix` is the one function that reads it ([External Vendor Accounts §11](../cross-cutting/external-vendor-accounts.md#11-per-token-vendor-access)). |
| `store.Session` | `internal/store/models.go` | A server-side session, including the step-up `ElevatedUntil` window. |
| `store.ChatBlob` | `internal/store/sqlite_chats.go` | One `chat_blobs` row: id, owning chat id, `KeyVersion`, the opaque (sealed or, at `KeyVersion` 0, plain) `Blob`, `ContentType`, `ByteLen`, `CreatedAt`. The store is a dumb byte store; sealing, the content-type allow-list and the size cap are the portal service's job. Written together with its chat, and deleted together with the rewrite that stops referencing it, by the atomic `SaveChatWithBlobs` (new blobs and `deleteBlobIDs`). |
| `store.SetPasswordToken` | `internal/store/models.go` | A one-time set/reset-password token. |
| `store.UserUIPreference` | `internal/store/models.go` | One per-user UI preference (opaque JSON under a string key). |
| `store.UserGroup` / `UserGroupMembership` / `UserGroupManagerPerm` | `internal/store/models.go` | The system→admin→user group tree, its memberships, and per-co-manager permission flags (`UserGroupManagerPerm`: six, `CanManageVendorAccounts` the sixth). |
| `store.Project` | `internal/store/models.go` | A cross-user usage-attribution grouping, optionally coupled to a user-group. |
| `routing.AIServer` | `internal/routing/store.go` | A serving host: NetBird linkage, energy config, admin-group/certificate/HTTPS-switch overrides. |
| `routing.Application` | `internal/routing/store.go` | An upstream API surface on a server: scoring inputs, health-check config, probes, sealed upstream token. |
| `routing.ModelMapping` | `internal/routing/store.go` | A gateway-model ↔ app-model binding with performance and capacity metrics. Deliberately carries **no** capability field: a mapping loaded through `MappingByID` never joins the capability rows, so it cannot present a plausible-looking but unpopulated verdict. |
| `routing.CapabilityRow` | `internal/routing/store.go` | One `(capability, verdict, source, checked_at)` verdict for a mapping — the unit `model_mapping_capabilities` stores. `WritableCapabilityRows` (pure, no I/O) answers which of a writer's freshly-determined rows may actually be written, given what is on file. |
| `routing.ModelMappingCacheRow` | `internal/routing/store.go` | One `(mapping_id, cache_type, scope_key, payload, updated_at)` row of `model_mapping_cache` — the general per-mapping cache's unit. `routing.ModelMappingCacheVoices` (`"voices"`) is the first cache type: scope key `""`, payload a JSON array of voice names, deduplicated and sorted (a clone mapping's preset names included). `routing.ModelMappingCacheOutputByteRate` (`"output_byte_rate"`) and its companion `routing.ModelMappingCacheOutputByteRateModel` (`"output_byte_rate_model"`) are the second and third ([ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives)): scope key `""`, the payload a plain decimal integer of PCM bytes per second (parsed by `routing.ParseOutputByteRate`, which reads an empty payload as no rate) and the loaded-model identity string. `routing.ModelMappingCacheSpeechLanguage` (`"speech_language"`) is the fourth ([ADR-074](../09-architecture-decisions.md#adr-074--portal-speech-language-a-per-thread-composer-control-injected-as-a-top-level-language-gated-by-a-cached-include_params-fact-with-a-fail-closed-agent-v1models-passthrough)): scope key `""`, the payload the JSON object `{"accepts":<bool>,"default":"<code>"}` that `routing.SpeechLanguagePayload` writes and `routing.ParseSpeechLanguage` reads back (the one definition of a usable fact: `ok` is false for an empty or unparseable payload or one without the `accepts` boolean, which a reader treats like a mapping never probed; `accepts:false` is a real "no"). `routing.ValidateModelMappingCacheRow` (an empty cache type is refused) is called by every driver, so they cannot diverge on what a valid row is. The payload is opaque to the store. |
| `routing.MappingCandidate` | `internal/routing/store.go` | One routable path for a gateway model — mapping + application + server — plus the one capability verdict the candidate query joins (`LiveProgressSupport`). It sits on the candidate rather than on the mapping so "this came from the join" is a fact the type carries. There is deliberately no `IsMTP` beside it any more: the scorer's flat MTP bonus was its only reader, and both went ([ADR-040](../09-architecture-decisions.md#adr-040--the-flat-mtp-bonus-is-deleted-mtp-splits-into-a-declared-trait-and-an-observed-one)). |
| `routing.ModelGroup` / `GroupMember` / `ModelSetting` | `internal/routing/store.go` | Priority-failover synthetic models, their ordered members, and per-model visibility. |
| `routing.Service` / `ServiceDelegate` | `internal/routing/store.go` | A service account and its delegated managers. |
| `routing.ResourceGroup` / `ResourceGroupProvision` | `internal/routing/store.go` | A server-management container and its polymorphic provisioning targets. |
| `routing.ServerTelemetry` / `TelemetrySample` / `ServerAvailabilitySample` / `ServerHardware` | `internal/routing/store.go` | Latest scorer summary, time-series performance samples, availability samples, and static hardware inventory. |
| `routing.AgentToken` | `internal/routing/store.go` | The per-server ServerAgent bearer credential. |
| `routing.Certificate` | `internal/routing/store.go` | One ACME-managed TLS certificate (sealed key, fingerprints, issue/error state). |
| `routing.LimitConfig` | `internal/routing/store.go` | A principal's optional rate/quota/budget limits, plus the admin vendor cost budget (`VendorCostBudget`, `...Currency`, `...Period`, `VendorCostTolerancePct`; zero = unset, so the zero config stays the no-limits value). |
| `routing.VendorAccountCostLimit` / `VendorCostLimitScope` | `internal/routing/store.go` | One owner-set vendor cost limit of an account (`per_user` or `total`): amount, currency, period, tolerance and `UpdatedAt`; one row of `vendor_account_cost_limits`. |
| `routing.VendorAccount` | `internal/routing/store.go` | An external vendor account ("Anbieter") owned by one user and, once shared, usable by others: vendor (one of eight ids: the bespoke `openai`/`anthropic`, five OpenAI-compatible ones and the native `google_native`, [ADR-052](../09-architecture-decisions.md#adr-052--openai-compatible-vendors-are-presets-over-one-openai-client-a-stored-root-url-plus-a-registry-derived-path-prefix), [ADR-054](../09-architecture-decisions.md#adr-054--native-google-gemini-dialect-its-own-vendor-id-and-provider-kind-selected-by-the-preset-dialect-field-over-a-leaf-translation-package)), auth type, status, the optional `ModelPrefix`, the immutable `BaseURL` (the upstream root of an OpenAI-compatible or native Gemini account, `""` for the bespoke vendors), the two **sealed** credential fields (`APIKey`, `OAuthTokens`), and the share model: `ShareLevel` (`routing.VendorShareLevelNone` / `Shared` / `Full`) and the containment root `SystemGroupID`. Distinct from the `Provider*` adapter constants and from `AIServer` ([ADR-049](../09-architecture-decisions.md#adr-049--vendor-accounts-are-a-first-class-entity-the-subscription-oauth-path-is-experimental-and-tos-restricted)). |
| `routing.VendorAccountModel` / `VendorAccountUsage` | `internal/routing/store.go` | A catalog row an account serves (`GatewayModel` = the account's `ModelPrefix` + `UpstreamModel`, the flavor, and the vendor's `DisplayName`), and the latest usage snapshot, scraped or pulled: the rate-limit windows (`-1` = unknown window) plus, for a Business plan, the `Spend*` spend control and `CreditStatus` (migration 84; `""` / `-1` / nil = unknown). |
| `vendorauth.TokenSet` | `internal/vendorauth/tokens.go` | The OAuth token set sealed into `VendorAccount.OAuthTokens`: access/refresh tokens, expiry, and the OpenAI ChatGPT account id + plan type. |
| `usage.Event` | `internal/usage/recorder.go` | One recorded request: tokens, latency, status, attribution, energy fields, and the `(BillingUnit, BillingQuantity)` billable measure. `usage.Row` embeds it, so the pair reaches the Activity list API with no DTO in between. `usage.Row` adds two read-time fields that are **not** columns and are never persisted: `user_name` (all-scope lists only) and `account_name` (the vendor account's display name, set only for a viewer who may read the account: its owner, a co-manager of it while it is shared or full, a member that can route to it through a resource group, or a system admin; [Telemetry §8.4.1](../cross-cutting/telemetry-usage-observability.md#841-the-usage-event)). |

## 4. Migration history (135 migrations)

All migrations live in `internal/store/migrate.go`, are forward-only, and
are applied — only the pending ones, each in its own transaction — by
`(*store.SQLStore).Migrate` on startup when `OP_AI_GATEWAY_AUTO_MIGRATE` is
set (see [Persistence §3](../cross-cutting/persistence.md#3-the-migration-runner)).

### Foundational

| # | Migration | Purpose |
|---|---|---|
| 1 | `baseline` | The full v1 schema: users, sessions, tokens, AI servers, applications, model mappings, usage events, captures, chats, and related indexes. |
| 2 | `user_totp` | Adds per-user TOTP 2FA columns (secret, pending secret, enabled flag, confirmed-at). |

### Telemetry & application probing

| # | Migration | Purpose |
|---|---|---|
| 3 | `server_telemetry_samples` | Adds the `server_telemetry_samples` time-series table. |
| 4 | `server_telemetry_bigint_bytes` | Widens `server_telemetry`'s byte columns from `integer` to `bigint` on Postgres (int4 overflow on hosts with >2 GB RAM/VRAM). |
| 5 | `application_native_passthrough` | Adds per-application native-passthrough flags (`native_responses`, `native_messages`). **Superseded by migration 72** below — both columns stay in the schema, inert, and are no longer read or written. |
| 6 | `usage_provider_path` | Adds `usage_events.provider_path` — the actual upstream endpoint path called. |
| 7 | `token_model_override_map` | Adds `api_tokens.model_override_map` — the per-requested-model override map. |
| 8 | `application_loaded_models` | Adds `applications.loaded_models_path`/`loaded_models_format` (which upstream endpoint/format reports loaded models). |
| 9 | `model_mapping_metrics` | Adds the per-mapping performance-metric columns (throughput, load time, context size, metrics provenance). |
| 10 | `application_context_probe` | Adds `applications.context_probe_path` (optional context-size probe endpoint). |
| 11 | `model_mapping_benchmarks` | Adds the `model_mapping_benchmarks` history table (one row per benchmark run). |
| 12 | `application_benchmark_modes` | Adds the per-application scheduled/opportunistic benchmark-mode columns. |
| 13 | `mapping_concurrency_capacity` | Adds the per-mapping concurrency-capacity metric columns. |
| 14 | `application_capacity_probe` | Adds `applications.capacity_probe_path` (optional saturation-signal probe endpoint). |
| 15 | `model_mapping_benchmarks_capacity` | Adds capacity-curve columns to `model_mapping_benchmarks`. |
| 16 | `application_admission_queue_timeout` | Adds `applications.admission_queue_timeout_seconds` (bounded wait for a concurrency slot). |
| 17 | `server_app_path_and_upstream_token` | Adds server/application URL-path-suffix columns and the sealed per-application upstream token + header name. |

### NetBird mesh integration

| # | Migration | Purpose |
|---|---|---|
| 18 | `server_netbird` | Adds the core NetBird columns to `ai_servers` (enabled, setup-key id, group id, peer id, connected). |
| 19 | `server_netbird_groups` | Adds `ai_servers.netbird_group_ids` (opaque JSON mirror of the peer's policy groups). |
| 20 | `server_netbird_peer_managed` | Adds `ai_servers.netbird_peer_managed` (provenance: gateway-created peer vs. manually linked). |
| 21 | `server_netbird_policy_override` | Adds `ai_servers.netbird_policy_override` (per-server policy include/exclude). |
| 23 | `server_availability_samples` | Adds the `server_availability_samples` time-series table. |
| 24 | `server_netbird_allow_ping` | Adds `ai_servers.netbird_allow_ping`. |
| 25 | `server_netbird_ping_exclude` | Adds `ai_servers.netbird_ping_exclude` (opt-out from the account-wide ping-all switch). |
| 27 | `server_availability_netbird_connected` | Adds the NetBird-connected flag to `server_availability_samples`. |

### Model groups & vision capability

| # | Migration | Purpose |
|---|---|---|
| 22 | `model_groups` | Creates `model_groups` + `model_group_members` (priority-failover synthetic models). |
| 26 | `model_group_traversal` | Adds `model_groups.traversal` (subgroup expansion order: depth/breadth/round-robin). |
| 32 | `model_mappings_vision_capable` | Adds `model_mappings.vision_capable`. **Dropped by migration 79** — the verdict is a `model_mapping_capabilities` row (migration 78) now, and a bool could not say "never probed". |
| 33 | `model_mapping_benchmarks_vision_capable` | Adds the definitive measured `vision_capable` flag to benchmark runs. **Not** touched by migration 79: a benchmark run's recorded result is history, one row per measurement, not a mapping's current verdict. |
| 62 | `model_group_selection_settings` | Adds the five model-group selection-setting columns: `loaded_only`, `member_order`, `climb_speed_margin_percent`, `min_tokens_per_second`, `min_speed_fallback`. |

### Hardware & power telemetry

| # | Migration | Purpose |
|---|---|---|
| 28 | `server_telemetry_samples_power` | Adds nullable CPU/system power-draw columns to `server_telemetry_samples`. |
| 29 | `server_hardware` | Creates the `server_hardware` table (1:1 latest static hardware inventory). |
| 30 | `server_telemetry_samples_cpu_temp` | Adds the nullable `cpu_temp_c` column. |
| 31 | `server_agent_presence_timeout` | Adds `ai_servers.agent_presence_timeout_seconds` (per-server override of the presence window). |

### Energy attribution

| # | Migration | Purpose |
|---|---|---|
| 34 | `usage_events_energy` | Adds the P1 energy-attribution columns to `usage_events` (`energy_wh`, `energy_marginal_wh`, `energy_source`). |
| 35 | `ai_servers_energy_config` | Adds the four per-server energy-config columns (estimated/idle watts, price/kWh, PUE). |
| 36 | `model_mappings_energy_wh_per_token` | Adds `model_mappings.energy_wh_per_token` (manually-entered per-token energy coefficient). |
| 37 | `ai_servers_price_unit` | Adds `ai_servers.price_unit` (display-only unit metadata for `price_per_kwh`). |

### Usage protocol/session attribution

| # | Migration | Purpose |
|---|---|---|
| 6 | `usage_provider_path` | *(see above)* |
| 38 | `usage_events_cache_write_tokens` | Adds `usage_events.cache_write_tokens` (prompt-cache write tokens, e.g. Anthropic cache creation). |
| 39 | `usage_events_session_source_agent` | Adds `usage_events.session_source`/`agent_id` (protocol-aware session attribution). |
| 61 | `usage_requested_model` | Adds `usage_events.requested_model` — the client's original model name, before any token model-override (`''` on rows recorded before this migration). |

### Service accounts, limits & affinity

| # | Migration | Purpose |
|---|---|---|
| 40 | `service_accounts` | Phase-1 service accounts: creates `services`/`service_delegates`/`service_allowed_models`, makes `api_tokens.user_id` nullable, adds `service_id`/`kind`. |
| 41 | `principal_limits` | Creates the `principal_limits` table (per-principal rate/quota/budget limits). |
| 42 | `route_affinity_user_id_nullable` | Makes `route_affinity.user_id` nullable (a service token has no user). |
| 43 | `float_columns_double_precision` | Widens every `real` column to `double precision` on Postgres (float32 precision loss on aggregation). |

### User groups & projects

| # | Migration | Purpose |
|---|---|---|
| 44 | `user_groups` | Creates the system→admin→user group tree (`user_groups`, `user_group_members`, `user_group_managers`), seeding two default groups. |
| 45 | `projects` | Creates `projects`/`project_members`/`project_groups`; adds `api_tokens.project_id` and `usage_events.project_id`/`project_name`. |
| 46 | `projects_coupled_group` | Adds `projects.coupled_group_id` (a project coupled 1:1 to a user-group). |
| 47 | `session_elevation` | Adds `sessions.elevated_until` (system-admin step-up mode). |

### Admin-group permissions

| # | Migration | Purpose |
|---|---|---|
| 48 | `user_group_managers_permissions` | Adds `can_manage_users`/`can_manage_group` co-manager flags. |
| 49 | `user_group_managers_can_manage_servers` | Adds the `can_manage_servers` co-manager flag. |
| 50 | `server_admin_groups` | Adds `ai_servers.system_group_id` and the `server_admin_groups` join table. |
| 51 | `user_group_managers_can_manage_services` | Adds the `can_manage_services` co-manager flag. |
| 52 | `service_admin_groups` | Adds `services.system_group_id` and the `service_admin_groups` join table. |
| 53 | `user_group_managers_can_manage_resources` | Adds the `can_manage_resources` co-manager flag. |

### Resource groups

| # | Migration | Purpose |
|---|---|---|
| 54 | `resource_groups` | Creates `resource_groups`, `resource_group_admin_groups`, `resource_group_servers`. |
| 55 | `resource_group_provisions` | Creates `resource_group_provisions` (polymorphic provisioning targets). |

### Server-override & certificates

| # | Migration | Purpose |
|---|---|---|
| 56 | `api_tokens_server_override` | Adds `api_tokens.server_override`/`server_override_force_unreachable`. |
| 57 | `certificates` | Creates the `certificates` table (ACME/Let's Encrypt management). |
| 58 | `server_certificate_override` | Adds `ai_servers.certificate_override` (per-server ACME include/exclude). |
| 59 | `application_proxy_listen_port` | Adds `applications.proxy_listen_port` (gateway-assigned TLS proxy port, P4 HTTPS switch). |
| 60 | `server_https_switch_override` | Adds `ai_servers.https_switch_override` (per-server HTTPS-auto-switch include/exclude). |

### Per-token model settings

| # | Migration | Purpose |
|---|---|---|
| 7 | `token_model_override_map` | *(see above)* — the column can now hold `requested -> {to, offer, hide_target}` objects; the legacy `requested -> "target"` string map is still decoded, so the per-row switches needed no migration of their own. |
| 63 | `token_unknown_model_redirect` | Adds `api_tokens.last_used_model` plus `unknown_model_redirect`/`unknown_model_redirect_blocked`/`unknown_model_fallback`. Defaults reproduce the pre-feature behavior exactly: the redirect is off, so resolution is unchanged for every existing token. |
| 88 | `token_claude_model_aliases` | Adds `api_tokens.claude_model_aliases` (`integer not null default 0`) through `addColumnIfMissing`: the per-token opt-in that auto-exposes the token's eligible local models and groups as `anthropic-local-<hash>` aliases in discovery and resolution ([API Compatibility & Inference §9.1](../cross-cutting/compatibility-and-inference.md#91-generated-claude-model-aliases), [Routing & Model Selection §2.4](../cross-cutting/routing-and-model-selection.md#24-generated-claude-model-aliases)). A boolean is `integer not null default 0` on both dialects, so [ADR-005](../09-architecture-decisions.md#adr-005--postgresql-needs-wide-column-types)'s wide-column rule does not apply, and the `default 0` backfills every existing token to *off* in the same `ALTER`: there is no data step and the upgrade changes no token's behavior. Append-only like migration 63's columns, so an older binary never selects it and a rollback only drops the setting. **Schema only** — the aliases are computed per request and never stored. |
| 89 | `token_claude_effort_compatibility` | Adds `api_tokens.claude_effort_compatibility` (`integer not null default 0`) through `addColumnIfMissing`: the per-token opt-in that delivers Claude Code's `output_config.effort` to llama.cpp and vLLM backends as `chat_template_kwargs.reasoning_effort`, on the native Messages passthrough and on the Anthropic-to-OpenAI translate path ([API Compatibility & Inference §9.2](../cross-cutting/compatibility-and-inference.md#92-per-model-reasoning-levels), [ADR-059](../09-architecture-decisions.md#adr-059--claude-code-effort-is-delivered-as-a-chat-template-kwarg-on-both-paths-for-llamacpp-and-vllm-and-is-a-management-only-token-setting)). The same shape as migration 88: a boolean is `integer not null default 0` on both dialects, so [ADR-005](../09-architecture-decisions.md#adr-005--postgresql-needs-wide-column-types)'s wide-column rule does not apply, and the `default 0` backfills every existing token to *off* in the same `ALTER`, so there is no data step and the upgrade changes no token's behavior. Append-only, so an older binary never selects it and a rollback only drops the setting. **Schema only** — the effort level is read from each request and never stored. The column is a separate switch from `claude_model_aliases` and is **management-only** to set ([Security, Authentication & Authorization §4](../cross-cutting/security-auth-rbac.md#claude-code-effort-compatibility-is-a-management-only-setting)), an authorization rule enforced in the service layer and not a property of the schema. **Retired since migration 125's feature (ADR-129): the column is kept, nothing reads it, and the token API treats the field as a deprecated no-op.** |

**Rollback and `model_override_map`.** The four columns migration 63 adds are
append-only, so an older binary simply never selects them. The one place a
rollback can still lose data is `model_override_map`, and exactly one case does:

| Token's override rows | Read by a pre-v63 binary |
|---|---|
| neither `offer` nor `hide_target` used | **lossless** — `EncodeModelOverrideRules` writes those rows in the legacy `"requested":"target"` string form, byte-identical to what the old encoder wrote |
| at least one row uses a switch | **the whole map is lost** — the old decoder unmarshals the column into `map[string]string` and returns `nil` on the first object-valued row, taking the untouched sibling rows with it; the next save under the old binary then writes `""` over the column |

The encoder therefore picks the *narrowest* shape per row: legacy string when a
row needs nothing more, object only when a switch is actually set. A deployment
that never touches the new switches stays fully downgradable; the residual is
opt-in and limited to the tokens an operator configured with them (never the
catch-all `model_override`, which has its own column).

### Model-group speed floor

| # | Migration | Purpose |
|---|---|---|
| 64 | `model_group_min_tps_double_precision` | Widens migration 62's `model_groups.min_tokens_per_second` from PostgreSQL `real` (float32, which silently rounds) to `double precision`. A forward migration rather than an edit to 62, per the append-only rule and [ADR-005](../09-architecture-decisions.md#adr-005--postgresql-needs-wide-column-types); a no-op on SQLite. |

### Agent-managed model runtime

| # | Migration | Purpose |
|---|---|---|
| 65 | `agent_runtime_manager` | Creates `agent_runtime_specs` (one launch spec per model mapping), `agent_runtime_spec_gpus` (per-GPU VRAM demand), and `agent_coresidency_rules` (the pairwise matrix). |
| 66 | `server_runtime_limits` | Creates `ai_server_gpu_budgets` (PK `(server_id, gpu_index)`); adds `ai_servers.runtime_max_processes` (`0` = unlimited) and `ai_servers.managed_runtime_only`. |
| 67 | `server_runtime_reports` | Creates `server_runtime_reports` — 1:1 latest runtime-config report per server (PK `server_id`, upsert-overwrite), shaped column-for-column like migration 29's `server_hardware`: `report_json` is a validated opaque blob the store never parses. |
| 68 | `application_single_server_agent` | A **partial unique index only, no columns**: `applications(server_id) where type = 'server_agent'`, enforcing at most one `server_agent` application per server. Skips index creation (while still recording version 68) on a database that already holds duplicates — see [Persistence §3](../cross-cutting/persistence.md#3-the-migration-runner) for why that is a deliberate policy rather than an incomplete migration. |
| 69 | `runtime_spec_set_visible_devices` | Adds `agent_runtime_specs.set_visible_devices` (integer boolean, default `0`): the agent sets the vendor-appropriate GPU visibility variable (`CUDA_VISIBLE_DEVICES` on NVIDIA, `ROCR_VISIBLE_DEVICES` on AMD) for that spec's child from that spec's own GPU indices. Appended rather than folded into migration 65 — which created the table on the same unreleased branch — because 65 had already run against every developer database and both CI conformance legs. |
| 70 | `application_proxy_excluded` | Adds `applications.proxy_excluded` (integer boolean, default `0`): the operator's explicit opt-out from the gateway-guided TLS proxy, orthogonal to `scheme`. **Backfills** it to `1` for exactly `scheme = 'https' AND proxy_listen_port = 0` — the retired IMPLICIT encoding of "this application runs its own TLS", which the portal's candidate predicate already skipped — so the column becomes the single authoritative representation of that decision and no reader has to re-derive it. Every other stored shape stays `0`, including a disabled own-TLS row (it keeps the participation it would have had if re-enabled) and an empty-scheme row (an empty scheme resolves to http, which is a participating shape). Aborts the boot on failure rather than skipping like migration 68: a deterministic backfill has no pre-check to fail, and skipping it would leave the column and the retired encoding disagreeing forever. |

### VRAM benchmark

| # | Migration | Purpose |
|---|---|---|
| 71 | `model_mapping_benchmarks_vram_json` | Adds `model_mapping_benchmarks.vram_json` (`text`, default empty): the VRAM benchmark's per-GPU result for a `kind = 'vram'` history row. Its **own** column, following `capacity_curve` (migration 15) exactly — an opaque JSON string the store never parses, marshalled by the gateway and decoded in the portal DTO for that one kind; reusing `capacity_curve` would be a lie in a column name. `text` on both dialects, because the payload grows with the number of GPUs watched and with the per-spec isolation evidence, so it has no small bound to declare ([ADR-005](../09-architecture-decisions.md#adr-005--postgresql-needs-wide-column-types)). The v60-frozen baseline creates the table without the column, so the `ALTER` does real work on a fresh install as well as on an upgrade. **No backfill** — no earlier row has a VRAM result to derive — and the row is evidence, never authority: nothing reads it back into a launch spec's `vram_estimate_mb` or `vram_measured_mb`. |

### Endpoint modes

| # | Migration | Purpose |
|---|---|---|
| 72 | `application_endpoint_modes` | Replaces the two native-passthrough booleans (migration 5) with the three-state `EndpointMode` (`disabled`/`translate`/`passthrough`) at both levels. Adds `applications.responses_mode`/`messages_mode` (`text not null default ''`), **backfilled** from the existing booleans (`native_responses <> 0 → 'passthrough'`, else `'translate'`; same for messages) so no application's served behavior changes on upgrade. Adds `agent_runtime_specs.api_flavors`/`responses_mode`/`messages_mode` (`text not null default '[]'`/`''`/`''`), **backfilled from the parent application** — a join through `model_mappings.application_id` — so every pre-existing spec becomes an explicit, independent snapshot of its application's just-backfilled values rather than inheriting them dynamically ("Snapshot aus App": [ADR-033](../09-architecture-decisions.md#adr-033--endpoint-modes-replace-the-native_-booleans-independent-per-endpoint-disable-per-spec-snapshot)). The `native_responses`/`native_messages` columns are **not dropped** — append-only migration discipline (three store drivers) — they simply stop being read or written by new code. |

### GPU selection

| # | Migration | Purpose |
|---|---|---|
| 73 | `runtime_spec_gpu_position_and_visible_devices_mode` | Two additive columns that ship together ([ADR-034](../09-architecture-decisions.md#adr-034--gpu-order-is-explicit-set_visible_devices-gets-an-env-or-args-mode)). Adds `agent_runtime_spec_gpus.position` (`integer not null default 0`): the operator-chosen GPU order, read back `order by position, gpu_index`. **Backfilled** to each spec's prior ascending-by-`gpu_index` rank (`position = count of that spec's other rows with a smaller gpu_index`) — a correlated subquery identical on both dialects — so no existing spec's effective order changes on upgrade; the order only moves once an operator actively reorders the GPU rows in the portal. Adds `agent_runtime_specs.visible_devices_mode` (`text not null default 'env'`): `env` (the default, today's behaviour) or `args` (the agent injects no visibility variable; the operator instead uses a `${CUDA_DEVICES}`/`${VULKAN_DEVICES}`/`${METAL_DEVICES}` placeholder in `args`). Aborts the boot on failure, like migration 70/72, rather than skipping like migration 68: both writes are deterministic with no pre-check to fail. |

### Runtime-spec API token

| # | Migration | Purpose |
|---|---|---|
| 74 | `runtime_spec_api_token` | Four additive columns on `agent_runtime_specs`, following the migration-73 pattern of shipping the whole feature's schema in one step ([ADR-035](../09-architecture-decisions.md#adr-035--the-gateway-owns-the-runtime-spec-upstream-token)). `api_token_mode text not null default 'app'` — one of `off`\|`set`\|`random`\|`app`. **Default `app`, deliberately, not `off`**: every mapping already sends `Application.APIToken` at the edge today, so backfilling every existing row (and every future blank request) to `app` preserves that behaviour exactly, whereas a default of `off` would silently switch upstream auth OFF for every already-authenticated application on upgrade — the same reasoning migration 72 applied to `responses_mode`/`messages_mode` (`ADR-033`), inverted: there the safe default was the observed booleans' own translation, here it is the *pre-feature constant behaviour* itself. `api_token text not null default ''` — the **sealed** token (`capture.SealSecret` envelope, `enc:…`/`plain:…`), used only by `set`/`random`; empty for `off` and `app`, and **never plaintext** on any store. `api_token_header_source text not null default 'app'` — `app` inherits `Application.APITokenHeader` (the default) or `custom` uses the column below. `api_token_header text not null default ''` — the custom transmission header, used only when the source column is `custom`; empty ⇒ `Authorization: Bearer`. No backfill needed beyond the defaults themselves — there is no prior column any of the four could be derived from. Aborts the boot on failure, like migration 70/72/73. |

### Runtime-spec type and per-model probing

| # | Migration | Purpose |
|---|---|---|
| 75 | `runtime_spec_type_probe` | Three additive columns on `agent_runtime_specs`, all `text not null default ''` (design 2026-09-07). `type` — the explicit runtime-server kind (`""`\|`vllm`\|`llama_cpp`\|`tgi`\|`ollama`\|`custom`, and later `stable_diffusion_cpp`, `audio_cpp`, `vllm_sr`, `sglang`, `sglang_omni` and `strata`, which needed no schema change); `''` is not "unset", it is **auto-detect from `binary_path`'s basename** (`routing.DetectRuntimeSpecType`), which is exactly what every pre-feature row already resolves to — the `''` default preserves today's behaviour for the whole existing fleet with no backfill needed. `metrics_path`/`context_probe_path` — the operator's own raw overrides for the two probe endpoints `type` would otherwise default (`routing.DeriveProbePaths`); `''` means "use the resolved type's own default", which may itself be empty (e.g. `ollama` has no metrics endpoint, `custom` has neither). See [Agent-Managed Model Runtime §3.4](../cross-cutting/agent-runtime-manager.md#34-runtime-server-kind-and-per-kind-probe-path-derivation) and [ADR-036](../09-architecture-decisions.md#adr-036--runtime-probing-reuses-the-per-runtime-channel-type-drives-derivation-only-context-is-durable). |

### Runtime-spec config files

| # | Migration | Purpose |
|---|---|---|
| 93 | `runtime_spec_config_files` | Adds `agent_runtime_specs.config_files` (`text not null default ''`) through `addColumnIfMissing`: the opaque JSON array of `{name, content}` objects the agent writes into its own `<config_files_dir>/<spec-id>/` directory before it launches the child (issue #257; the files and what `${CONFIG_DIR}` resolves to are the agent's, never the spec's `work_dir`). `''` is the stored form of "no files", which is what every pre-93 row reads back, so no running deployment's launch behaviour changes; it is the spelling `routing.RuntimeSpec.ConfigFiles` uses for "none" in the memory store and the portal alike, which is why the column is not given the typed empty array migration 65 gave `args`/`env` — a row never needs translating between two spellings of empty. `text` is the wide string type ADR-005 asks for. The store never parses the value: the portal validates it at write time (at most 16 files of at most 64 KiB, each name a single file name unique case-insensitively, no secret placeholder in any content) and canonicalises it in request order, and the agent decodes it at launch. Migration 65's create-table and the frozen baseline are untouched: a fresh install gets the column by replaying this duplicate-tolerant migration. The column lives on the ordinary `agent_runtime_specs` row, so deleting a mapping cascades the stored files away; the agent's on-disk copies are not removed. See [Agent-Managed Model Runtime §3.5](../cross-cutting/agent-runtime-manager.md#35-config-files-the-agent-writes-before-it-launches-the-child) and [ADR-066](../09-architecture-decisions.md#adr-066--agent-provisioned-config-files-one-child-per-spec-a-0n-config-files-facet-written-to-an-agent-owned-directory-a-config_dir-placeholder-and-non-secret-content-only). |

### Runtime-spec RAM accounting and the retired VRAM lock

| # | Migration | Purpose |
|---|---|---|
| 96 | `runtime_spec_ram` | Adds `ram_estimate_mb integer not null default 0` and `ram_measured_mb integer not null default 0` to `agent_runtime_specs` through `addColumnIfMissing` ([ADR-085](../09-architecture-decisions.md#adr-085--ram-is-a-co-equal-host-scoped-admission-axis-one-host-wide-pool-on-live-available-memory)): the operator's estimate of the spec's resident host RAM and the agent's measurement of it, in MB. They are two scalars **on the spec row**, not rows on `agent_runtime_spec_gpus` where the `vram_*` pair lives, because RAM is **host-scoped** — one process, whatever GPUs it spans, and when this migration landed that process was the whole spec; since migration 100 a process backs one *instance*, every instance of a spec charges the same figure, and the measurement of a replicable spec is the largest over its instance rows. The ownership split is the VRAM one: the estimate is operator-owned (`UpsertRuntimeSpec` writes it, and an operator re-save always arrives with the form's value), the measurement is agent-owned (`UpdateRuntimeSpecRAMMeasured` writes it, and the upsert's update list **never touches `ram_measured_mb`**, so a re-save, whose request has no such field, cannot erase it; the memory store mirrors that by copying the stored value forward). `integer`, declared exactly like `vram_estimate_mb`/`vram_measured_mb` ([ADR-005](../09-architecture-decisions.md#adr-005--postgresql-needs-wide-column-types): a megabyte count fits int4, the same reasoning as the VRAM pair). The default `0` is load-bearing and is the whole of the upgrade story: `0` is the *unknown* sentinel (no estimate, nothing measured, never "needs no RAM"), so every pre-existing row reads back unknown and no running deployment's behaviour changes; there is no backfill because there is no earlier column either could be derived from. Append-only: migration 65's create-table and the v60-frozen baseline are untouched, so a fresh install gets the columns by replaying this migration. |
| 97 | `drop_vram_locked` | Drops `agent_runtime_specs.vram_locked`, the per-spec operator opt-out from being governed by an agent VRAM measurement, now that the effective demand is `max(measured, estimate)` ([ADR-084](../09-architecture-decisions.md#adr-084--the-effective-resource-value-is-maxmeasured-manual-the-manual-figure-is-a-floor-and-the-per-spec-vram-lock-is-retired)) and the lock has no reader or writer left anywhere: not the agent push, not the write-back, not the portal. Through `dropColumnIfPresent`, the second caller after migration 79 (`drop column if exists` on PostgreSQL, the precisely matched "no such column" swallow on SQLite, and a drop **blocked** by an index, view or trigger is still refused — `vram_locked` has none), so the step is replayable. **Forward-only and append-only, like every migration:** migration 65's create-table is **not** edited, so a fresh install still creates the column there and this step drops it again straight away, and an upgraded database and a fresh one converge on the same schema. The value is not preserved: a spec that was locked reads as unlocked afterwards, and what the lock used to hold up now holds on its own through `max()`. |

### Co-residency mode and per-pair verdicts

| # | Migration | Purpose |
|---|---|---|
| 98 | `coresidency_rule_verdict` | Adds `verdict text not null default 'allow'` to `agent_coresidency_rules` through `addColumnIfMissing` ([ADR-087](../09-architecture-decisions.md#adr-087--co-residency-is-a-per-server-mode-plus-a-tri-state-pair-verdict-opt-out-by-default-existing-servers-stay-opt-in)), turning the pair table from "a row means allowed" into a per-pair tri-state: an explicit row is `allow` or `forbid`, and the **absence** of a row is the third state, *default*, which the application's `coresidency_mode` (migration 99) resolves. The column default is the whole of the upgrade story: until now a row's presence was the only signal and meant exactly "allowed", so every pre-existing row must read back `allow`, and `ADD COLUMN` with a constant default materialises that on both dialects (SQLite reads the default for rows written before the column existed, PostgreSQL stores it as the column's missing-value default), so there is no `UPDATE` for a replay to re-run and an operator's later `forbid` is never re-flipped. `text`, not a boolean or an integer: the vocabulary is a closed set that reads in a raw query, and a third verdict would be a new value, not a new column. The store writes the verdict explicitly (an empty `CoResidencyRule.Verdict` is normalised to `allow` and anything else rejected before the set is touched, by one `NormalizeCoResidencyVerdict` behind all three drivers), so the DDL default is the backfill and not a way for a caller to say "unspecified". Migration 65's create-table and the frozen baseline are untouched: a fresh install gets the column by replaying this migration over the empty table. `TestMigration98And99UpgradeAnExistingCoResidencyDeployment` pins it against a genuine v97 database on SQLite and PostgreSQL (two `server_agent` applications, a plain upstream application, three mappings, two raw pair rows): both rows read `allow`, none lost, and a replay of 98 leaves a stored `forbid` alone. |
| 99 | `application_coresidency_mode` | Adds `coresidency_mode text not null default 'opt_out'` to `applications` through `addColumnIfMissing`, then runs an unguarded `update applications set coresidency_mode = 'opt_in'` ([ADR-087](../09-architecture-decisions.md#adr-087--co-residency-is-a-per-server-mode-plus-a-tri-state-pair-verdict-opt-out-by-default-existing-servers-stay-opt-in)). The two defaults differ on purpose, and that is the migration's one judgement call: the DDL default `opt_out` is what every application **created from now on** gets, because opt-out is the new standard, while every application that **exists at upgrade time** is set to `opt_in`, which reproduces today's exact semantics (row present → allowed, absent → forbidden), so a running, restricted server changes nothing until its operator flips the mode. The `update` covers every application, not only `server_agent` ones: the column is on the whole table, the pair table can only ever name a `server_agent` application, so the other rows' value is inert, but `opt_in` is true to what they have always done. It has no `where` guard and is therefore **not replay-safe**, unlike migration 98: a second run would flip an operator's explicit `opt_out` back. That is harmless because the runner applies a pending migration once per database, in the transaction that records its version ([Persistence §3](../cross-cutting/persistence.md#3-the-migration-runner)), and a guard is impossible because the new value is also the DDL default, so "never backfilled" and "explicitly chosen" cannot be told apart by value. On a fresh install the table is empty when it runs, so every later application is `opt_out`. It **aborts the boot** on failure instead of skipping (the migration-70 posture): skipping would leave existing servers on the new default and silently change which models may share their host. The column lives on `applications` because every other per-application setting does and the pair table is keyed by the `server_agent` application's id, and it is **deliberately not a field of `routing.Application`**: nothing in the application create/update/list path reads it, so those statements are untouched and cannot clobber it, and `TestApplicationsSchemaColumnsAllCovered` (the #84 guard that forces every `applications` column into a parity bucket) classifies it as ignored with that reason. Append-only: the v60-frozen baseline is not edited. |

### Live-progress capability detection

| # | Migration | Purpose |
|---|---|---|
| 76 | `model_mappings_live_progress_support` | Two additive columns on `model_mappings` (timings-capability-detection, issue #51 follow-up). `live_progress_support text not null default ''` — the persisted verdict on whether this mapping's upstream tolerates the live-progress streaming parameters: `''` (never determined, the same zero-value-means-unknown convention migration 32's `vision_capable` already uses), `supported`, or `unsupported`. `live_progress_checked_at` (nullable, `dl.timestampType()`, no default) — when that verdict was last determined, mirroring migration 9's `metrics_updated_at`; append-only like migration 75. **Neither column is part of the `metrics_locked` group this table otherwise guards every automated writer with** — see the field semantics below for why a capability is deliberately not covered by it. **Both columns dropped by migration 79**; the verdict is the `live_progress` row of `model_mapping_capabilities` (migration 78), where `supported`/`unsupported` became `yes`/`no` and `''` became the absence of a row. |

### Auto-detected model capabilities

| # | Migration | Purpose |
|---|---|---|
| 77 | `model_mappings_capabilities` | Seven additive columns on `model_mappings` (capability auto-detection from llama.cpp `/props`, #49 sub-project 2), the first six `text not null default ''`. `cap_vision`/`cap_video`/`cap_audio`/`cap_tools` — one three-state verdict apiece, the same `''`(never determined)/`yes`/`no` convention migration 76's `live_progress_support` uses, each written by the since-removed `UpdateMappingCapabilities` **only when non-empty**, so a partial answer (an older llama.cpp reporting `modalities` but no `chat_template_caps`) never cleared a verdict a previous probe had already established. `cap_extra` — a JSON-array string of capability names with no column of their own (open-ended upstream vocabulary, e.g. Ollama's manifest-declared capabilities; empty for a llama.cpp source), the same opaque-JSON-in-`text` convention `args`/`env`/`api_flavors` already use elsewhere in this schema. `capabilities_source` — which probe produced the current verdicts (`llama_cpp_props`; `''` before any probe has determined anything). `capabilities_checked_at` (nullable, `dl.timestampType()`, no default) — when last determined, mirroring `live_progress_checked_at`; diagnostics/tooltip only, no decision logic reads it. **None of the seven columns is part of the `metrics_locked` group**, for the identical reason migration 76's pair is not — see the field semantics below. **All seven dropped by migration 79**, the same day they shipped: one verdict per column could not carry per-capability provenance, and `cap_extra`'s JSON-array escape hatch for the open upstream vocabulary is a plain row per name in `model_mapping_capabilities` (migration 78) — [ADR-039](../09-architecture-decisions.md#adr-039--per-model-capabilities-are-child-rows-with-ranked-provenance-and-the-eleven-columns-are-dropped). |

### The per-model capability table

| # | Migration | Purpose |
|---|---|---|
| 78 | `model_mapping_capabilities_table` | Creates `model_mapping_capabilities` — `mapping_id text not null references model_mappings(id) on delete cascade`, `capability`/`verdict`/`source` `text not null`, `checked_at` (`dl.timestampType()`) **`not null` with no default**, `primary key (mapping_id, capability)` — and **backfills it from the columns migration 79 then drops** ([ADR-039](../09-architecture-decisions.md#adr-039--per-model-capabilities-are-child-rows-with-ranked-provenance-and-the-eleven-columns-are-dropped)). One `insert … select` per source column, each ending `on conflict (mapping_id, capability) do nothing`, so the whole migration is replayable, and one `time.Now().UTC()` for the entire backfill so every row a column could not date shares the same "inherited at migration time" instant. `cap_video`/`cap_audio`/`cap_tools` become the `video`/`audio`/`tools` rows verdict-for-verdict (`source = 'llama_cpp_props'`, `checked_at = coalesce(capabilities_checked_at, …)`); `live_progress_support`'s `supported`/`unsupported` becomes `live_progress` `yes`/`no`; each `cap_extra` name becomes its own `yes` row — decoded in **Go**, because SQLite's `json_each` and PostgreSQL's `jsonb_array_elements_text` share no syntax, reading the whole column set before the first insert (a transaction holds one connection) and skipping a malformed value rather than failing an upgrade; `is_mtp = 1` becomes an `mtp` `yes` row with `source = 'legacy'`. **`vision` is the one row TWO dropped columns can speak for** — `cap_vision` (always the `/props` probe, so always rank 1) and `vision_capable` (whose writer survives only in the mapping-wide `metrics_source`: `vision` was the benchmark, rank 2; `manual` an operator, rank 3; anything else is unattributable, `legacy`, rank 1) — so its four statements run in **rank order, highest first**, and `on conflict do nothing` makes the first one to reach a mapping the one that keeps it: `manual`, then `vision_benchmark`, then `cap_vision`, then the `legacy` fallback. A backfill is a write like any other, and the same total order every runtime writer obeys applies to it; ordering by column instead would let a probe's rank-1 verdict displace an operator's rank-3 one — the exact inversion this table exists to prevent, and unrepairable, because migration 79 drops the columns. The rank-1-against-rank-1 pair (`cap_vision` before `legacy`) resolves for the direct `/props` signal over a column whose real origin is unknowable. Within one rank band `vision_capable`'s `1` and `0` are the same evidence, so they share a statement and a `case`. **Two cases deliberately write NO row**, which is how the table says *unknown*: a `vision_capable = 0` whose `metrics_source` is neither `vision` nor `manual` (that `0` is the column's default, and the column conflated "no" with "never probed"), and every `is_mtp = 0` (that column is seeded from a **name heuristic**, so its false means "the name did not match", not "measured no"). Writing either as `no` would enter a guess into the record as a measurement. `capabilities_source` is the one dropped column the backfill never reads: `llama_cpp_props` was its only non-empty value, so each statement writes that literal instead. Does **not** drop the columns it read — that is a separate migration, so this one is safe to apply to a database an older binary still serves. |
| 79 | `model_mappings_drop_capability_columns` | Drops the eleven `model_mappings` columns the table supersedes, now that nothing reads or writes any of them: migration 77's `cap_vision`/`cap_video`/`cap_audio`/`cap_tools`/`cap_extra`/`capabilities_source`/`capabilities_checked_at`, migration 32's `vision_capable`, the baseline's `is_mtp`, and migration 76's `live_progress_support`/`live_progress_checked_at`. One `dropColumnIfPresent` call per column so a failure names the column it was on — `alter table … drop column if exists` on PostgreSQL, plain `alter table … drop column` on SQLite with the absent-column error swallowed, `addColumnIfMissing`'s mirror image and idempotent on replay. That swallow is matched **precisely**, because every SQLite **refusal** to drop a depended-on column contains "no such column" too — `error in index <name> after drop column: no such column: <col>`, and the same shape for a rebuilt table, a view, or a trigger (whose refusal names `new.<col>`) — so a swallow that also caught those would report a *blocked* drop as an already-absent one, leaving SQLite with the column, PostgreSQL without it, and the migration recorded as applied. The half that discriminates is the **double-quoted column name**: SQLite quotes the column only in the genuine already-absent error (`no such column: "note"`) and names it bare in every refusal. The absent `after drop column` clause is a second, independent guard and not an equivalent one, because that clause is not a property of every error a drop can return: when the schema already holds a view or trigger SQLite cannot re-parse, it refuses the drop with no clause at all (`error in view v1: no such column: d`, aborting a drop even on a table that view does not mention), so keying on the clause alone would restore the same trap from the other side. **The order relative to migration 78 is load-bearing:** 78 *reads* these columns to backfill from them, so a fresh install replaying both must end on the same schema, with the same rows, as an upgraded database (pinned by `TestMigration79FreshInstallMatchesUpgradedSchema`) — nothing may ever be inserted between the two. Safe on SQLite, which rebuilds the table to drop a column and **refuses** to drop an indexed one — a refusal the helper deliberately lets through rather than swallowing, which is what makes it a safety net and not just a claim: the only index on `model_mappings` is `idx_model_mappings_application` on `(application_id)`, and none of the eleven appears in it, in a view, a trigger or a constraint. `model_mapping_benchmarks.vision_capable` (migration 33) is **not** touched, which is why `dropColumnIfPresent` is scoped by `(table, column)` rather than by column name. This is the schema's **one** departure from the append-only practice migration 72 follows for the `native_responses`/`native_messages` booleans (still there, still inert) — deliberately narrow, and [ADR-039](../09-architecture-decisions.md#adr-039--per-model-capabilities-are-child-rows-with-ranked-provenance-and-the-eleven-columns-are-dropped) records the line it draws so the next reader does not read a drop as the new norm. **Migration 97 is now a second such drop** (the `vram_locked` flag, once nothing in the gateway read or wrote it), made under the same rule: nothing is dropped while anything still reads it. |

### The per-mapping cache table

| # | Migration | Purpose |
|---|---|---|
| 94 | `model_mapping_cache` | Creates `model_mapping_cache` (issue #251, [ADR-067](../09-architecture-decisions.md#adr-067--a-persistent-per-mapping-cache-first-used-for-tts-voices-fetched-while-the-model-is-loaded-change-detected-and-read-by-a-picker-and-a-fail-open-routing-filter)) — `mapping_id text not null references model_mappings(id) on delete cascade`, `cache_type text not null`, `scope_key text not null default ''`, `payload text not null default ''`, `updated_at` (`dl.timestampType()`, `not null`, no default), `primary key (mapping_id, cache_type, scope_key)` — plus `idx_model_mapping_cache_mapping` on `mapping_id`. A **general** per-mapping cache of facts the gateway learned about a mapping's model: a later consumer adds a `cache_type` value, not a table. Its first consumer is the TTS voice list (`cache_type` `voices`, empty `scope_key`, one row per mapping); the speech output byte rate is the second ([ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives): `output_byte_rate` and `output_byte_rate_model`, again with no schema change) and the speech language fact the third ([ADR-074](../09-architecture-decisions.md#adr-074--portal-speech-language-a-per-thread-composer-control-injected-as-a-top-level-language-gated-by-a-cached-include_params-fact-with-a-fail-closed-agent-v1models-passthrough): `speech_language`, a small JSON object, with no schema change and no migration of its own). All three key columns are `not null` (a `NULL` in a primary-key column is a distinct key on SQLite and refused on Postgres), which is why `scope_key` is the empty string and not `NULL` for "no sub-key". `payload` is `text`, [ADR-005](../09-architecture-decisions.md#adr-005--postgresql-needs-wide-column-types)'s wide string type, because a voice list grows with the model, and it defaults to `''`, a legitimate payload ("fetched, nothing to offer") that a reader treats as no entries, so a row never needs `NULL`. The foreign key cascades on both SQL drivers, the shape of `model_mapping_capabilities` (migration 78), and the memory store drops the rows by hand when a mapping is deleted. **Append-only and replayable:** both statements are `if not exists` and it does not touch the frozen baseline. **No backfill:** the table starts empty and the health loop fills it the first time it observes a mapping's model loaded, so no existing mapping reads differently on upgrade. The store layer, not the schema, drops a mapping's rows when `app_model_name` changes (the cached names are about the old model), inside the transaction of the update that renamed it. |

### Audio benchmark perf metrics

| # | Migration | Purpose |
|---|---|---|
| 95 | `model_mapping_benchmarks_audio_perf` | Adds three **nullable** columns to `model_mapping_benchmarks` (#263, [ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives)): `ttft_ms bigint`, `wall_ms bigint` and `rtf double precision`, the time to first response byte, the synthesis wall time and the real-time factor of a `kind = 'speech'` history row, what the speech benchmark measures when it synthesizes a clip to learn a mapping's output byte rate. The table's older metric columns are token throughputs and mean nothing for audio, and audio models had no benchmark history before this. They are nullable with **no default and no backfill**, unlike the table's older `not null default 0` columns, because a speed, capacity, vision or VRAM row has no audio measurement and a failed speech run measured none, so "never measured" must stay distinguishable from a measured zero: every pre-existing row reads back `NULL`, the store writes `NULL` for a zero and reads `NULL` as zero (a measurement is never exactly zero, the benchmark rounds a sub-millisecond time up to 1). `bigint` for the two millisecond counts and `double precision` for the factor, [ADR-005](../09-architecture-decisions.md#adr-005--postgresql-needs-wide-column-types), so the int4/float4 class cannot recur. Each column via `addColumnIfMissing`, so a replay is idempotent on both dialects; **append-only**, the v60-frozen baseline is not touched (a fresh install gets the columns by replaying this migration, as it does `vram_json`). It is the branch's only migration: the `speech_streaming` verdict is an open-vocabulary capability name, the byte rate is a generic `model_mapping_cache` row and `audio_bytes` is an open `billing_unit` value. |

### Model-instance autoscaling

| # | Migration | Purpose |
|---|---|---|
| 100 | `runtime_spec_instances` | Adds five columns to `agent_runtime_specs` through `addColumnIfMissing` (#340, [ADR-090](../09-architecture-decisions.md#adr-090--model-instances-are-gateway-named-addresses-m-for-instance-0-mk-for-instance-k-and-the-agent-rewrites-the-child-model-in-place)): `replicable integer not null default 0` (an integer boolean exactly like `pinned`), `min_instances`, `max_instances` and `instance_parallelism` (each `integer not null default 0`), the operator's settings for running a spec as several processes, and `startup_measured_ms bigint not null default 0`, the agent's measured startup the effective idle timeout of a replicable spec is derived from. The ownership split is migration 96's: the four settings are operator-owned (`UpsertRuntimeSpec` writes them on every save), the measurement is agent-owned (`UpdateRuntimeSpecStartupMeasured` writes it, and an operator re-save never touches it, the memory store copying the stored value forward). The defaults are the whole upgrade story: `0` — not replicable — runs every pre-existing spec as the one process it always was, and `0` counts mean none / no explicit limit (at most 64 instances, `MaxInstanceIndex` 63) / one request at a time; `0` ms is "nothing measured yet", never "starts instantly". `startup_measured_ms` is a Go `int64`, so [ADR-005](../09-architecture-decisions.md#adr-005--postgresql-needs-wide-column-types) makes it `bigint`. No backfill (nothing to derive them from); append-only, so a fresh install gets them by replaying this migration. |
| 101 | `model_mapping_audio_metrics` | Adds the audio benchmark's metrics to `model_mappings` ([ADR-093](../09-architecture-decisions.md#adr-093--audio-benchmarks-mirror-the-text-modes-a-real-time-threshold-and-a-concurrency-ceiling)): `audio_rate_x double precision` and `audio_ttfa_ms bigint` — **nullable, no default**, following migration 95 (the store writes NULL for a zero and reads NULL as zero, so a mapping never measured stays distinguishable) — `audio_realtime_concurrency integer not null default 0` (like `max_concurrency`), `audio_concurrency_limit text not null default ''` (why the ramp stopped: `performance`, `resources` or `cap`; like `metrics_source`) and `audio_metrics_updated_at` (the dialect's nullable timestamp, like `metrics_updated_at`). They are part of the `metrics_locked` group: `UpdateMappingAudioMetrics` writes them only while the mapping is unlocked and stamps `metrics_source`/`metrics_updated_at` as the text writers do, plus the audio stamp. The ramp's count and limit are **one result**: written together or not at all, and the count is read only beside a non-empty limit, so a measured `0` (under `performance` not real-time even alone, under `resources` nothing measurable) needs no NULL of its own. Every pre-existing mapping reads back unmeasured. |
| 102 | `route_affinity_instance` | Adds `route_affinity.instance integer not null default 0`: the instance of the mapping's spec a token-affinity pin chose, so a pinned client can keep landing on one process. The default is the upgrade story — instance 0 is byte-for-byte the address every pin denoted before replicable specs existed — so there is nothing to backfill. Migration 42's SQLite path drops and recreates `route_affinity` in a frozen shape without this column; that is safe only because the ledger always runs 42 before 102, and a test that replays 42 on a head database has to replay 102 after it (`TestMigration42RouteAffinityNullableUpgrade` does). |

### llama.cpp RPC cluster mode

| # | Migration | Purpose |
|---|---|---|
| 103 | `rpc_cluster_columns` | Adds the head and member settings to `agent_runtime_specs` (`cluster_enabled`, `lan_exposure_ack` integer booleans default `0`; `member_mode` default `'automatic'`; `device_backend` default `'auto'`; `cluster_network` and `rpc_transport` default `''`), the member-side addressing and consent to `ai_servers` (`netbird_ip`, `lan_address` default `''`; `lan_bind_only`, `rpc_member_enabled` default `0`; `rpc_allowed_head_groups` default `'[]'`), and creates `server_binaries`. Every column through `addColumnIfMissing`, so every pre-existing spec is exactly the model spec it was and every server offers no RPC membership. |
| 104 | `rpc_cluster_tables` | Creates `rpc_member_specs`, `rpc_member_spec_gpus`, `rpc_cluster_members` (with the partial unique index on `member_spec_id`), `rpc_cluster_member_gpus` (composite FK to its membership row) and `rpc_sessions` with its two indexes. Manual member specs get their own table instead of a nullable `agent_runtime_specs.mapping_id`, which would have needed a SQLite table rebuild and broken the mapping-keyed upsert and joins. |
| 105 | `usage_event_hosts` | Creates `usage_event_hosts` (with the `(server_id, created_at)` index) and `usage_event_energy_parts`, both cascading from `usage_events`: the per-host rows and energy parts of a cluster request. |
| 106 | `rpc_member_port_unique` | A partial unique index on `rpc_cluster_members(server_id, port)` where `port <> 0`: the portal's port allocator locks per process, so two gateway processes could pick one port on a server; the index turns the second write into a conflict the portal retries. The table was new in 104 and its ports come only from that allocator, so no stored row can violate it. |
| 107 | `application_decision_modes` | Adds `decisions_mode` and `systemone_mode` (`text not null default ''`) to `applications` **and** `agent_runtime_specs` through `addColumnIfMissing`, following migration 72's pattern, then backfills each blank value (`update ... where decisions_mode = ''`, so a re-run is a no-op): `decisions_mode` to `auto` (pass through where the upstream serves `/v1/decisions`, translate to System One otherwise) and `systemone_mode` to `passthrough`, the behavior `/v1/systemone` has always had. A spec is backfilled to the same defaults rather than copied from its application: no operator had set either mode. Both dialects run the same code. See [ADR-098](../09-architecture-decisions.md#adr-098--openai-decisions-a-request-flavor-decision-modes-a-probe-written-decision_openai-capability-and-a-system-one-translator-phase-2-of-373) and [API Surface](api-surface.md#decision-endpoint-modes-decisions_mode--systemone_mode). |
| 108 | `token_decisions_confidence_normalize` | Adds `api_tokens.decisions_confidence_normalize` (`integer not null default 0`) through `addColumnIfMissing`: the per-token opt-in to recomputed decision confidence. Existing tokens land on `0` = off, so the upgrade changes no behavior. |

### Runtime-spec execution mode (WSL2)

| # | Migration | Purpose |
|---|---|---|
| 109 | `runtime_spec_execution_mode` | Adds `execution_mode text not null default 'native'` and `wsl_distro text not null default ''` to `agent_runtime_specs` through `addColumnIfMissing`, on both dialects (#381, [ADR-101](../09-architecture-decisions.md#adr-101--wsl2-execution-mode-a-rootless-systemd-user-scope-cgroup-ram-and-vram-attributed-from-the-vm-worker-by-start-delta-with-the-remainder-charged)): where the agent runs the spec (`native` or `wsl`) and, for `wsl`, the WSL2 distribution. Both are operator-owned and written by `UpsertRuntimeSpec` on every save; the SQL store writes an unset mode as `native` (an explicit `''` insert would bypass the column default), and the portal reads a stored `''` as `native` too. A native spec stores `''` as its distro whatever the request carried. The defaults are the whole upgrade story: every existing row reads back as a native spec with no distro, so its pushed runtime document, which carries an `execution` block only for a `wsl` spec, stays byte-for-byte what it was. No backfill; append-only, so a fresh install gets the columns by replaying this migration. |
| 110 | `vendor_account_share_usage` | Adds `share_usage_with_members integer not null default 0` to `vendor_accounts` through `addColumnIfMissing`, on both dialects (#407): the owner's opt-in to showing a shared account's usage figures (rate limits and spend) to members in the portal's account page and dashboard, and its subscription usage limits in Claude Code and Codex. Written only by `UpdateVendorAccountShareUsage`. The default is the whole upgrade story: every existing account reads back `0` = off, so the upgrade exposes no usage data to anyone new. No backfill; append-only. |
| 111 | `token_claude_code_usage_display` | Adds `api_tokens.claude_code_usage_display` (`integer not null default 0`) through `addColumnIfMissing`, on both dialects (#407): the per-token opt-in to the Claude Code secret shape, which makes Claude Code show the usage limits. Written at creation and by secret rotation only (`RotateUserTokenSecret` sets it in the same statement as the new hash and prefix); a metadata update never changes it. The default is the whole upgrade story: every existing token reads back `0` = opaque secret. No backfill; append-only. |
| 112 | `token_usage_limit_switches` | Adds `api_tokens.send_usage_limits` and `api_tokens.codex_model_switch_prompt` (each `integer not null default 0`) through `addColumnIfMissing` (#420): the per-token opt-ins for the usage-limit headers and for the Codex CLI model-switch popup. `send_usage_limits` is backfilled from `claude_code_usage_display` (`update api_tokens set send_usage_limits = 1 where claude_code_usage_display = 1`), so a token that already shows the limits in Claude Code keeps showing them; everything else, and every `codex_model_switch_prompt`, lands on `0` = off. The backfill is idempotent; append-only. |
| 113 | `runtime_spec_process_tree` | Adds `agent_runtime_specs.process_tree` (`text not null default 'direct'`) through `addColumnIfMissing`, on both dialects (#424, [ADR-111](../09-architecture-decisions.md#adr-111--strata-one-type-string-for-an-application-and-a-runtime-spec-a-main-last-gpu-placeholder-and-an-opt-in-windows-job-object-process-tree)): `direct` (today's process handling) or `job` (the opt-in Windows job-object process tree, [Agent-Managed Model Runtime §3.9](../cross-cutting/agent-runtime-manager.md#39-the-windows-process-tree-process_tree)). Operator-owned, written by `UpsertRuntimeSpec` on every save; the SQL and memory stores write an unset value as `direct` (an explicit `''` insert would bypass the column default), and the portal reads a stored `''` as `direct`. The default is the whole upgrade story: every existing row reads back `direct`, and the pushed runtime document, which carries `process_tree` only for a `job` spec, stays byte-for-byte what it was. No backfill; append-only. |
| 116 | `server_lan_interfaces` | Adds `lan_interfaces`, `lan_source` and `lan_interface_id` (all `text not null default ''`) to `ai_servers` through `addColumnIfMissing`, then backfills `lan_source` where it is still `''`: `manual` for a server that already has a `lan_address`, `auto` for every other one, so an existing setup resolves exactly as before. `lan_interfaces` stays `''` (never reported) until an agent reports. The backfill touches only rows still at the default, so a replay never rewrites a later choice. |
| 117 | `server_binaries_rpc_protocol` | Adds `server_binaries.rpc_protocol` (`text not null default ''`) through `addColumnIfMissing`, so a replay is idempotent on both dialects: the RPC protocol version (`X.Y.Z`) the agent probed from an `rpc_server` binary. The empty default means *unknown* and is a true statement about every pre-upgrade row, so there is **no backfill**; the next agent report fills it in. Manual rows never carry one. |
| 118 | `runtime_spec_log_files` | Adds `agent_runtime_specs.log_files` (`text not null default ''`) through `addColumnIfMissing`, so a replay is idempotent on both dialects (#430): an opaque JSON array of `{name, path}` objects, the log files the agent tails for the live-log view ([Agent-Managed Model Runtime §14.9](../cross-cutting/agent-runtime-manager.md#149-log-files)). `''` means none and is a true statement about every pre-upgrade row, so there is **no backfill**. The portal validates the list at write time and the store never parses it. Only names and paths are stored; the file text the agent reads is never persisted anywhere. |

### Mixed-vendor GPU hosts

| # | Migration | Purpose |
|---|---|---|
| 119 | `gpu_vendor_keys` | The GPU vendor joins every GPU key and cluster members are keyed by position (#434, [ADR-122](../09-architecture-decisions.md#adr-122--mixed-vendor-gpu-hosts-vendor-index-identity-drm-fdinfo-measurement-per-spec-visibility-vulkan-ordinal-mapping-same-host-rpc-members)). `agent_runtime_spec_gpus`, `ai_server_gpu_budgets`, `rpc_member_spec_gpus` and `rpc_cluster_member_gpus` gain `gpu_vendor text not null default ''`, which joins their primary keys between the owner and `gpu_index`, so `('nvidia', 0)` and `('amd', 0)` are two rows. `rpc_cluster_members` is keyed by `(head_spec_id, position)` instead of `(head_spec_id, server_id)`; `rpc_cluster_member_gpus` gains `member_position integer not null default 0`, **backfilled** from the membership row of the same `(head_spec_id, server_id)` (unique until then), and references its member by `(head_spec_id, member_position)` on delete cascade. `ai_servers` gains `gpu_legacy_vendor text not null default ''` and `gpu_vendor_note integer not null default 0` through `addColumnIfMissing`. Existing GPU rows keep the empty vendor, which means *the host's only vendor* exactly as before; the gateway rewrites them per server to the legacy vendor on the first vendor-reporting hardware report, not the migration (it cannot know the hardware). A `rawUp` ([Persistence §3](../cross-cutting/persistence.md#3-the-migration-runner)): SQLite rebuilds the five tables with foreign keys off on a dedicated connection and checks the rebuilt tables with `pragma foreign_key_check`; Postgres swaps the keys in place, dropping each old constraint by the name `pg_constraint` records for its exact columns. |

### Decision emulation

| # | Migration | Purpose |
|---|---|---|
| 120 | `decision_emulation` | Adds `api_tokens.decisions_emulation`, `vendor_accounts.decision_emulation` and `usage_events.decision_emulated` (each `integer not null default 0`) through `addColumnIfMissing`, so a replay is idempotent on both dialects (#380, [ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380)): the token's and the account owner's opt-ins to decision emulation on an OpenAI subscription chat model, and the usage row's mark of an emulated answer. Every existing token, account and row lands on `0` = off, so the upgrade changes no behavior. |
| 121 | `pricing_price_list` | Creates `pricing_price_list`, the single-row admin price list (`id` pinned to 1, `source`, `source_ref`, `loaded_at`, `model_count`, `body`) through `create table if not exists`, so a re-run is harmless. |
| 122 | `vendor_cost` | Storage for the subscription share of vendor cost ([ADR-126](../09-architecture-decisions.md#adr-126--the-subscription-share-is-a-read-time-estimate-from-a-learned-per-window-factor)): four columns on `usage_events` (`vendor_window_pct` `double precision not null default -1`, `vendor_window_reset_at` nullable, `vendor_window_minutes` `integer not null default 0`, `vendor_window_family_other` `integer not null default 0`), so every earlier row reads "unknown" and the upgrade changes no figure; `vendor_accounts.auto_usage_refresh` (`integer not null default 0`); the index `idx_usage_events_account_created` on `usage_events(account_id, created_at)`; and the cascading tables `vendor_account_prices` and `vendor_account_credit_readings`. Everything through `addColumnIfMissing` and `create … if not exists`, so a re-run is harmless; schema only, no backfill. |
| 123 | `vendor_cost_limits` | Storage for vendor cost limits ([ADR-127](../09-architecture-decisions.md#adr-127--vendor-cost-limits-are-read-time-vendor-cost-with-a-tolerance-band-enforced-after-resolve-with-a-same-group-only-fallback)): four `principal_limits` columns through `addColumnIfMissing` (`vendor_cost_budget` and `vendor_cost_tolerance_pct` `double precision not null default 0`, `vendor_cost_budget_currency` and `vendor_cost_budget_period` `text not null default ''`), so every existing row reads "no vendor budget"; and the table `vendor_account_cost_limits` (PK `(account_id, scope)`, cascading with `vendor_accounts`) through `create table if not exists`. A re-run is harmless; schema only, no backfill. |
| 124 | `usage_events_session_index` | Creates the index `idx_usage_events_session` on `usage_events(session_id, created_at)` through `create index if not exists`, so a re-run is harmless; schema only, no backfill. `usage_events` had no index on `session_id`; the comparison cost's conversation chains ([ADR-128](../09-architecture-decisions.md#adr-128--comparison-cost-is-priced-at-read-time-on-the-server-with-the-api-cache-split-simulated-per-conversation-chain), [Telemetry §8.4.6](../cross-cutting/telemetry-usage-observability.md#846-comparison-cost)) read a session's whole chain through it. |
| 125 | `model_mapping_reasoning` | Creates `model_mapping_reasoning` through `create table if not exists`: `mapping_id text primary key references model_mappings(id) on delete cascade` (one row per mapping), `levels text not null` (a JSON array of canonical level names in canonical order; the empty array is the operator's explicit "no reasoning"), `default_level text not null` (empty when `levels` is empty, and also when a row with levels has no default), `source text not null` (`manual` or `llama_cpp_props`) and `checked_at` (`dl.timestampType()`, `not null`). **The absence of a row is "automatic"**: not probed yet, or the operator reset it. Writes are rank-guarded inside the upsert (`ON CONFLICT … DO UPDATE … WHERE` the incoming source's `capabilityRankCase` is at least the stored one's, the same backstop as `model_mapping_capabilities`), so a probe never overwrites a `manual` row; the memory store mirrors the guard and drops the row with its mapping. A re-run is harmless; schema only, no backfill. |
| 126 | `storage_servers_foundation` | Storage-server roles ([ADR-131](../09-architecture-decisions.md#adr-131--server-roles-and-the-per-role-infrastructure-rule), [ADR-132](../09-architecture-decisions.md#adr-132--storage-access-provisions-are-a-separate-set-and-never-grant-routing)), through `addColumnIfMissing` and `create … if not exists`, so a re-run is harmless: `ai_servers.roles` (`text not null default 'ai'`, comma-joined in canonical order `ai,storage`, so every existing server reads as `ai`); `user_group_managers.can_manage_storage_servers` (`integer not null default 0`, **off** by default unlike the older flags); and the table `resource_group_storage_provisions` (`resource_group_id`, `target_kind`, `target_id`, `created_at`, `unique(resource_group_id, target_kind, target_id)`, cascading with `resource_groups`, index on `(target_kind, target_id)`). Schema only, no backfill. |
| 127 | `server_telemetry_samples_disks` | Adds `server_telemetry_samples.disks_json` (`text not null default '[]'`) through `addColumnIfMissing`: the sanitized per-volume disk list of a sample ([Storage Servers §5](../cross-cutting/storage-servers.md#5-disk-telemetry)). Older rows read as no disks; schema only, no backfill. |
| 128 | `storage_catalog` | The storage catalog ([ADR-133](../09-architecture-decisions.md#adr-133--storage-jobs-are-desired-state-entries-of-a-per-agent-transfer-document-results-are-reported-upward-never-commands), [ADR-134](../09-architecture-decisions.md#adr-134--upload-bytes-stream-chunk-by-chunk-through-the-gateway-to-a-per-session-secret-storage-listener-and-are-never-stored-there)), four tables through `create … if not exists`, so a re-run is harmless: `storage_packages` (unique per server, kind, category, name and version; sizes `bigint`), `storage_package_files` (cascading with its package), `storage_jobs` (deliberately **no foreign keys**, with indexes on source server, target server and state) and `server_transfer_capabilities` (primary key `server_id`, cascading with the server). Schema only, no backfill; the tables are described under [Storage servers](#storage-servers). |
| 129 | `server_installed_packages` | Installed packages of AI servers ([ADR-137](../09-architecture-decisions.md#adr-137--installed-binaries-run-only-under-the-agent-local-opt-in-bound-to-the-ledger-hashes-of-the-whole-package-and-re-verified-before-every-start)), through `create … if not exists`, so a re-run is harmless: the table `server_installed_packages` (primary key `(server_id, install_job_id)`, cascading with `ai_servers`, `files integer`, `bytes bigint`, timestamps per dialect) with the index `idx_server_installed_packages_coords` on `(server_id, kind, category, name, version)`, and the index `idx_storage_jobs_kind_finished` on `storage_jobs(kind, finished_at)` for the per-kind history reads. Schema only, no backfill; the table is described under [Storage servers](#storage-servers). |
| 130 | `storage_package_descriptor` | Adds `storage_packages.descriptor_json` and `platform` (each `text not null default ''`) through `addColumnIfMissing`, so a re-run is harmless: a binary's validated, re-marshalled `op-package.json` and its platform key ([ADR-139](../09-architecture-decisions.md#adr-139--install-packages-run-an-sh-script-at-the-final-path-under-a-local-opt-in-are-sealed-and-snapshotted-and-are-verified-off-the-event-loop-wsl-targets-use-the-linux-agent-binary-as-a-stateless-helper)). Every existing row reads back as a legacy package (no descriptor, empty platform); schema only, no backfill. |
| 131 | `storage_job_install_target` | Adds to `storage_jobs`, through `addColumnIfMissing`: `install_target` (`text not null default 'native'`, a copy's target, `native` or `wsl:<distro>`), `script_log` and `snapshot_digest` (each `text not null default ''`, a scripted copy's output tail and the digest over its sealed tree). Every existing job reads as native with neither; schema only, no backfill. |
| 132 | `installed_package_witness` | Adds to `server_installed_packages`, through `addColumnIfMissing`: `target` (`text not null default 'native'`), `snapshot_digest`, `verification_state` and `verification_class` (each `text not null default ''`) and `verified_at` (nullable, `dl.timestampType()`), the agent's re-verification of a snapshot package as a display-only second witness ([Storage Servers §20](../cross-cutting/storage-servers.md#20-install-packages-descriptor-scripts-and-snapshots)). Every existing row reads as native without a witness; schema only, no backfill. |
| 133 | `storage_mirror` | The storage mirror ([ADR-140](../09-architecture-decisions.md#adr-140--the-storage-mirror-is-a-pull-through-cache-inside-the-storage-agent-reached-through-a-local-forwarder-with-per-ai-server-read-keys-source-types-are-agent-adapters-system-setup-is-a-one-time-manual-sudo-command)), eleven tables through `create … if not exists`, so a re-run is harmless: `mirror_sources`, `mirror_profiles`, `mirror_profile_sources` and `mirror_prefill_entries` (both cascading with the profile), `storage_mirror_settings`, `storage_mirror_sources`, `mirror_identities` and `mirror_cache_deletes` (cascading with `ai_servers`), `mirror_prefill_runs` (indexes on `(profile_id, created_at)` and `state`), `mirror_prefill_results` and `mirror_prefill_fills` (cascading with the run); plus `server_transfer_capabilities.mirror_json` and `mirror_client_json` (nullable `text`) through `addColumnIfMissing`. Byte counts are `bigint`. Schema only, no backfill; the tables are described under [Storage mirror](#storage-mirror). |
| 134 | `mirror_cache_delete_exact` | Adds `mirror_cache_deletes.exact` (`integer not null default 0`) through `addColumnIfMissing`, so a re-run is harmless: an exact cache delete of one key ([ADR-141](../09-architecture-decisions.md#adr-141--hugging-face-and-plain-files-join-the-storage-mirror-the-mirror-answers-hugging-face-resolve-itself-files-may-be-stored-unverified-only-through-a-descriptor-gated-core-path-and-the-cache-browser-is-a-requestresult-pair-of-the-transfer-document)), persisted because a delete can wait in the transfer document until the agent acts on it. Every existing row reads as a prefix delete; migration 133's create-table is not touched, so a fresh install gets the column by replaying this migration. Schema only, no backfill. |
| 135 | `mirror_profile_source_port_offset` | Adds `mirror_profile_sources.port_offset` (`integer not null default -1`) through `addColumnIfMissing`, so a re-run is harmless: the gateway-assigned offset of an `oci` source's own forwarder port on the profile's AI servers (the agent's `mirror_client_oci_base_port` plus the offset, [ADR-142](../09-architecture-decisions.md#adr-142--apt-and-oci-join-the-storage-mirror-apt-index-files-are-verified-against-the-stored-release-and-kept-under-their-by-hash-key-pool-files-against-a-bounded-index-of-the-held-packages-files-each-oci-source-gets-its-own-forwarder-port-from-a-gateway-assigned-offset-and-the-mirror-fetches-registry-pull-tokens-itself)). Every existing row reads `-1` (no own port); the gateway assigns offsets on the next write of a profile. Migration 133's create-table is not touched. Schema only, no backfill. |

### Responses live timings

| # | Migration | Purpose |
|---|---|---|
| 80 | `application_responses_live_timings` | Adds `responses_live_timings_enabled integer not null default 0` to `applications` **and** `agent_runtime_specs` through `addColumnIfMissing`, and snapshots each spec from its parent application (`agent_runtime_specs.mapping_id → model_mappings.application_id → applications`, migration 72's join, `update … from` on PostgreSQL and correlated subqueries on SQLite, guarded on the target still being `0` so a replay never overwrites a later operator change). The operator's per-endpoint opt-in to asking a capable upstream for mid-stream timings on a `passthrough` `/v1/responses` stream — **orthogonal** to `responses_mode`, not a fourth value of it. The DDL default of `0` is the whole of the upgrade story: both columns are new, so the backfill is a no-op on every existing row and no running deployment's behaviour changes (the same argument migration 74 makes). The column lives on `applications` and on the spec because for a `server_agent` mapping the resolved spec — not the parent application — is the authority for the endpoint behaviour the flag qualifies, exactly as `responses_mode` is. The request path reads the resolved value: on a streaming `passthrough` `/v1/responses` request to a `llama_cpp` upstream the gateway adds `timings_per_token` to the body it forwards, under a five-condition gate plus a call-site rejection-memo check, and with **nothing retrying without it** (a 400/422 is recorded in that memo instead, so both endpoints stop asking the mapping for the memo's TTL) ([Telemetry, Usage & Observability §8.4.3](../cross-cutting/telemetry-usage-observability.md#843-running-connections-active-requests)). The column itself stays policy-free: an incapable kind may hold a `true` — the portal refuses to write one, never SQL — so the request path re-checks the kind rather than trusting the stored row. Does not touch `baselineCreateStatements` (frozen at v60) or migration 65's create-table. |

### The non-token billable measure

| # | Migration | Purpose |
|---|---|---|
| 81 | `usage_events_billing_unit` | Adds `usage_events.billing_unit` (`text not null default ''`) and `billing_quantity` (`double precision not null default 0`): the non-token billable measure as a **(unit, quantity) pair**, never a scalar ([ADR-041](../09-architecture-decisions.md#adr-041--a-billable-measure-is-a-unit-quantity-pair-never-a-scalar)). Both columns land in the **same** migration by necessity — a quantity without its unit is the scalar that decision rejects, and a unit without its quantity records nothing. `''` means token-metered, and it is a **one-way positive assertion** rather than an "unknown": every request recorded before this migration really was token-metered, so the two DDL defaults backfill the whole of history *truthfully* and no LLM path changes — the same no-op upgrade argument migrations 74 and 80 make, but resting on a semantic claim about the data rather than only on a default value. Nothing may ever default *to* `''` from an unrecognised unit; `usage.ValidateBillingXOR` returns an error instead of clamping. `double precision`, not `real`, per [ADR-005](../09-architecture-decisions.md#adr-005--postgresql-needs-wide-column-types). Both columns via `addColumnIfMissing`, so a replay is idempotent; does not touch `baselineCreateStatements` (frozen at v60) or `migration43FloatColumns`. |

**No migration for live transcription** ([ADR-072](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input), issue #266). The fifth `audio_second` producer
reuses migration 81's `billing_unit`/`billing_quantity` pair and the existing `audio_second` unit unchanged, and a
live session keeps no persistent state of its own: the single-use ticket store and the per-route session registry
are in-process (a ticket opens only on the gateway process that minted it, issue #285). The phase 2 and 3 work
(the portal's microphone client, the `model-transcription-streaming` gate, the bearer `/v1/audio/transcriptions/live`
endpoint and the WebSocket's loopback to it, [ADR-073](../09-architecture-decisions.md#adr-073--portal-live-transcription-loops-back-through-the-public-v1audiotranscriptionslive-one-canonical-relay-that-resolves-admits-guards-and-bills-once)) added no migration either: the one usage row per session reuses the
same columns, recorded at `/v1/audio/transcriptions/live`.

### External vendor accounts

| # | Migration | Purpose |
|---|---|---|
| 82 | `vendor_accounts` | Creates the three external-vendor-account tables — `vendor_accounts`, `vendor_account_models` (PK `account_id, gateway_model`), `vendor_account_usage` (PK `account_id`) — and adds `usage_events.account_id` (`text not null default ''`) so a recorded request can name the vendor account that served it ([ADR-049](../09-architecture-decisions.md#adr-049--vendor-accounts-are-a-first-class-entity-the-subscription-oauth-path-is-experimental-and-tos-restricted)). `owner_user_id` cascades from `users`, and both child tables cascade from `vendor_accounts`, so deleting a user or an account leaves no dangling rows. The credential columns (`api_key`, `oauth_tokens`) hold **sealed** values (`capture.SealSecret`), never plaintext ([ADR-007](../09-architecture-decisions.md#adr-007--secrets-at-rest-the-encplain-scheme)). Wide Go values need wide Postgres columns, so the usage percentages are `double precision` (`-1` = unknown, [ADR-005](../09-architecture-decisions.md#adr-005--postgresql-needs-wide-column-types)) and the nullable reset times use `dl.timestampType()`. The tables and the `usage_events` column via create-if-not-exists / `addColumnIfMissing`, so a replay is idempotent; does not touch `baselineCreateStatements` (frozen at v60). |
| 83 | `vendor_account_model_discovery` | Prepares the vendor accounts for dynamic model discovery with two plain text columns, both `not null default ''` so every pre-upgrade row reads back "none": `vendor_accounts.model_prefix` (the optional per-account namespace for the account's model ids; the catalog's `gateway_model` is this prefix plus `upstream_model`) and `vendor_account_models.display_name` (the vendor's human-readable model name). Both via `addColumnIfMissing`, so a replay is idempotent on both dialects; does not touch `baselineCreateStatements` (frozen at v60). **Schema only — no data backfill:** it neither prefixes nor re-discovers any existing account, whose catalog stays as seeded until its owner refreshes or reconnects. |
| 84 | `vendor_account_usage_spend_control` | Gives the vendor-account usage snapshot the **spend control and credit state** of a Codex Business plan ([External Vendor Accounts §5.2](../cross-cutting/external-vendor-accounts.md#52-active-pull-openai-subscription-openrouter-and-kilo-api-keys)), seven columns on `vendor_account_usage`: `spend_unit`, `spend_limit`, `spend_used` and `spend_remaining` (all `text not null default ''`), `spend_used_pct` (`double precision not null default -1`, the same no-`real` invariant as migration 81), the nullable `spend_reset_at` (`dl.timestampType()`, like `five_hour_reset_at`) and `credit_status` (`text not null default ''`). The amounts are **text, not numbers**, so the vendor's unit and exact digits survive; every default is the snapshot's own *unknown* sentinel (`''` / `-1` / `NULL`), so a pre-upgrade row reads back "no spend data", never a fabricated 0 %, and the two existing writers keep working unchanged. Each column via `addColumnIfMissing`, so a replay is idempotent on both dialects; does not touch `baselineCreateStatements` (frozen at v60). **Schema only — no data backfill.** |
| 85 | `api_token_vendor_provider_access` | Adds `api_tokens.vendor_provider_access` (`text not null default ''`) through `addColumnIfMissing`: the per-token vendor-account access policy, a JSON object `{"all", "accounts": [{"account_id", "prefix_override"?}]}` (`store.DecodeVendorAccess` / `EncodeVendorAccess`; the strict default encodes to `''`). **No backfill, deliberately**: the empty default **is** the strict opt-in, so every token that exists at upgrade loses its implicit access to the owner's vendor accounts until the owner opens the token editor and opts it in — a behavior change for any token that was calling a vendor model, taken on purpose ([ADR-050](../09-architecture-decisions.md#adr-050--vendor-account-access-is-a-per-token-opt-in-enforced-in-listing-and-routing-through-one-prefix-helper)). A JSON text column rather than a link table keeps the policy one atomic value per token and needs no cleanup when an account is deleted: a stored id that no longer names an account matches nothing at resolve time. The column is read at token lookup (`LookupBearer`), by the run-as path and by the token list/DTO path, and written only by token create and update. |
| 86 | `vendor_account_base_url` | Adds `vendor_accounts.base_url` (`text not null default ''`) through `addColumnIfMissing`: the upstream **root** URL of a preset vendor account, OpenAI-compatible or native Gemini ([External Vendor Accounts §4.4](../cross-cutting/external-vendor-accounts.md#44-openai-compatible-vendors), [ADR-052](../09-architecture-decisions.md#adr-052--openai-compatible-vendors-are-presets-over-one-openai-client-a-stored-root-url-plus-a-registry-derived-path-prefix)), stored **without** `/v1` or any other path prefix, which the gateway adds from its provider-preset registry (`internal/routing/vendor_presets.go`) so the prefix is never a column. `''` is the value for the bespoke `openai`/`anthropic` accounts, whose hosts are fixed, so the default is both the DDL default and a true statement about every pre-upgrade row. The column is written once at create and is **immutable** afterwards: the store's update statement does not touch it. **Schema only — no data backfill**: no existing account is rewritten, because none of them is OpenAI-compatible. The native Gemini vendor id (`google_native`) added later reuses this column and needs no migration of its own ([ADR-054](../09-architecture-decisions.md#adr-054--native-google-gemini-dialect-its-own-vendor-id-and-provider-kind-selected-by-the-preset-dialect-field-over-a-leaf-translation-package)). Does not touch `baselineCreateStatements` (frozen at v60); a replay is idempotent on both dialects. |
| 90 | `user_group_managers_can_manage_vendor_accounts` | Adds `user_group_managers.can_manage_vendor_accounts` (`integer not null default 1`) through `addColumnIfMissing`: the **sixth** per-co-manager permission flag, the one that lets an owner or co-manager of an admin group manage the vendor accounts assigned to it. It mirrors migrations 49, 51 and 53 exactly, including the default: `1`, not the `0` of the opt-in token flags of migrations 88 and 89, because this is a co-manager permission and not a feature switch, so every existing co-manager row, and every row inserted without naming the column, keeps "full co-manager rights" and nobody is narrowed on the day the flag lands. A boolean is `integer` on both dialects, so [ADR-005](../09-architecture-decisions.md#adr-005--postgresql-needs-wide-column-types)'s wide-column rule does not apply. The flag is read by the vendor-account gates and management listings ([Security §12](../cross-cutting/security-auth-rbac.md#12-delegated--resource-scoped-authorization)). |
| 91 | `vendor_account_admin_groups` | Makes a vendor account shareable, mirroring the AI-server schema of migration 50 with `vendor_accounts` in the place of `ai_servers`: adds `vendor_accounts.share_level` (`text not null default 'none'`) and `vendor_accounts.system_group_id` (`text not null default ''`, the containment root, no foreign key) through `addColumnIfMissing`, and creates `vendor_account_admin_groups` `(vendor_account_id, group_id, created_at)` with real `on delete cascade` foreign keys to `vendor_accounts` and `user_groups`, `unique(vendor_account_id, group_id)` and an index on `group_id`. The `default 'none'` backfills every existing account to **personal** in the same `ALTER`, so there is no data step and the upgrade changes no account's behavior. `share_level` is `text`, following the table's free-text enums, and [ADR-005](../09-architecture-decisions.md#adr-005--postgresql-needs-wide-column-types) does not apply (it is about numeric truncation). Replayable: the columns go through `addColumnIfMissing` and the table and index are create-if-not-exists. |
| 92 | `resource_group_vendor_accounts` | Creates `resource_group_vendor_accounts` `(resource_group_id, vendor_account_id, created_at)`, the vendor-account twin of `resource_group_servers` (migration 54): real `on delete cascade` foreign keys to `resource_groups` and `vendor_accounts` (deleting either side drops its links and leaves the other parent untouched), `unique(resource_group_id, vendor_account_id)` and an index on `vendor_account_id`, named by migration 54's rule. The table has no baseline predecessor and is created solely by this migration on every database, fresh or upgrading. With migrations 90 and 91 it completes the sharing schema ([External Vendor Accounts §1](../cross-cutting/external-vendor-accounts.md#1-the-entity-and-its-ownership), [ADR-060](../09-architecture-decisions.md#adr-060--shared-vendor-accounts-a-tiered-share-level-a-pure-routing-grant-authorization-by-level-and-a-per-account-opt-in)). |
| 114 | `vendor_account_groups` | Creates `vendor_account_groups` and `vendor_account_group_members` (create-if-not-exists, so a second run changes nothing) and adds `usage_events.vendor_group_id` (`text not null default ''`) through `addColumnIfMissing`, on both dialects. The member table is the twin of migration 92's link table: both sides are real foreign keys `on delete cascade` (a group delete or a member-account delete drops the link row, an owner delete drops the group), `unique(group_id, vendor_account_id)` and `unique(group_id, position)`, and an index on `vendor_account_id` serves the reverse lookup. The three threshold columns default to 99 (`routing.DefaultVendorGroupThresholdPct`), an index on `owner_user_id` serves the per-owner list. The empty-string default of `vendor_group_id` is every pre-upgrade row and every request outside a group. The token policy extension (`groups`, `include_groups`) needs **no** migration: it lives in the existing `api_tokens.vendor_provider_access` JSON, whose tolerant decoder reads an old row as no groups. [External Vendor Accounts §12](../cross-cutting/external-vendor-accounts.md#12-vendor-account-groups). |
| 115 | `user_chat_vendor_access` | Adds `users.chat_vendor_provider_access` (`text not null default ''`) through `addColumnIfMissing`, so a replay is idempotent on both dialects: the encoded vendor-access policy (the `api_tokens.vendor_provider_access` JSON codec) that the token-less portal chat session carries. The empty default means *unset* and is a true statement about every pre-upgrade row: the session resolves it to all own accounts plus groups, today's behavior, so **no backfill and no behavior change at upgrade**. An explicit "no providers" save is stored as `{"all":false}`, never as `''`, so it cannot collapse into *unset*. Written only through the portal's chat-settings save ([ADR-114](../09-architecture-decisions.md#adr-114--the-token-less-chat-session-carries-a-stored-per-user-vendor-policy-and-the-models-listing-can-be-read-as-a-run-as-token)). |

### Portal chat

| # | Migration | Purpose |
|---|---|---|
| 87 | `chat_blobs` | Creates `chat_blobs` ([ADR-056](../09-architecture-decisions.md#adr-056--chat-binary-payloads-live-in-an-owner-scoped-sealed-chat_blobs-store-and-the-transcript-references-them-by-gateway-url)): `id text primary key`, `chat_id text not null references chats(id) on delete cascade`, `key_version integer not null`, `blob` (`dl.blobType()`: `bytea` on Postgres) `not null`, `content_type text not null`, `byte_len bigint not null` ([ADR-005](../09-architecture-decisions.md#adr-005--postgresql-needs-wide-column-types)), `created_at` (`dl.timestampType()`) `not null`, plus `idx_chat_blobs_chat` on `chat_id`. **Schema only — no data backfill**: an existing chat keeps its inline `data:` image parts, which still render and still run; a legacy chat is migrated lazily, image by image, on its next run (the extraction at the run commit moves them out). Both statements are `if not exists`, so a replay is idempotent on both dialects, and `baselineCreateStatements` stays frozen at v60. |

**No migration for the audio answer lifecycle** ([ADR-071](../09-architecture-decisions.md#adr-071--audio-answer-lifecycle-a-per-chat-retention-knob-keep-all-keep-the-last-n-or-do-not-store-one-atomic-delete-that-leaves-an-audio_removed-marker-a-lazy-and-a-confirmed-retroactive-prune-a-manual-per-answer-delete-and-live-mute-and-abort-with-no-migration-and-no-agent-bump), issue #281). The retention setting rides the sealed chat document's `settings`, the not-stored marker rides a message's content array, and removing audio is a document rewrite plus a delete on the existing `chat_blobs` table (which already had `chat_id … on delete cascade`), all inside the existing sealed-JSON model. The migration history is as it was at 95.

**No migration for Voice Chat** ([ADR-078](../09-architecture-decisions.md#adr-078--voice-chat-one-orchestration-websocket-composes-the-three-v1-cores-as-a-server-side-state-machine-with-a-pause-tolerant-continuation-window-a-deferred-commit-and-a-playout-aware-half-duplex-gate), issue #312; phase 2, [ADR-079](../09-architecture-decisions.md#adr-079--voice-chat-phase-2-a-spoken-summary-marked-by-a-speak-tag-in-the-stream-is-spoken-concurrently-while-the-detail-streams-under-an-editable-per-thread-voice-prompt-with-a-per-answer-language), issue #314; phase 3, [ADR-080](../09-architecture-decisions.md#adr-080--voice-chat-phase-3-several-ordered-spoken-sections-each-its-own-speech-leg-relayed-in-document-order-with-playback-and-microphone-controls-and-a-combined-system-prompt), issue #315). A spoken turn adds no column and no table of its own, and no document field beyond two optional ones (the settings, the user's picks of the transcription and speech models and the voice, the speech model that voice was chosen for and the voice system prompt, are the optional `settings.voice_chat` key below, and the spoken sections are the optional `spoken_sections` array of the stored assistant message): it rides the sealed, schema-free chat document and the existing `chat_blobs` table, and the migration history stays as it was at 95.

- **A voice turn is two ordinary messages.** The voice run kind commits the user turn (`{id, role: "user", content}`, the ASR text of the chunks the user spoke) and the assistant turn (the same message the other kinds produce, whose `content` is the parts array `[{"type":"text",...}, {"type":"audio_url",...}...]`: the answer text **and** its synthesized audio in one turn, the audio parts following the text in section order, and, since phase 3, the `spoken_sections` key below) **together, in one `SaveChatWithBlobs`**, only when the turn finalizes. Nothing is written while a run is speculative, so a run the user's resumed speech cancels leaves the document untouched, and no pending or checkpoint message exists for a voice turn. The audio parts become `chat_blobs` rows and the lifecycle of ADR-071 (retention, the `audio_removed` marker) applies to them as to any speech answer: a text thread sets no `settings.audio.keep_last_audio`, so every voice answer's audio is kept.
- **There is no field for the speed or language, and the voice is one of the picks below.** The TTS leg's voice, speed, language and passthrough are the chat's existing `settings.audio` (`ChatAudioSettings`), read when the ticket is minted and carried in the ticket (at most 1 KiB of JSON), with the voice the request names (the user's pick, `settings.voice_chat.voice`) laid over the stored one. A text thread carries no stored speech language, and since phase 2 none is needed: the language is **per answer and, since phase 3, per section**: the `lang` of each of the model's `<speak>` regions becomes that section's speech request's top-level `language` at run time (only when the speech model accepts one, [ADR-074](../09-architecture-decisions.md#adr-074--portal-speech-language-a-per-thread-composer-control-injected-as-a-top-level-language-gated-by-a-cached-include_params-fact-with-a-fail-closed-agent-v1models-passthrough)) and is stored nowhere; with no region, no `lang` or a model that takes none, the model speaks in its own default language. Nothing in the document records that a thread was used for Voice Chat. `voice` is a run kind of the in-memory run registry only: no thread persists it.
- **The Voice Chat settings are the user's picks of the two models and the speech model's voice, and the voice system prompt: `settings.voice_chat`** (`{asr_model, tts_model, voice, voice_model, system_prompt}`, issues #317, #318, #314 and #326), another key of the schema-free document, so still no migration. The portal writes it with its own save of the thread, **only for a text thread that has made a pick or edited the prompt** (an unpicked thread, and every other kind of thread, stays byte-identical; a preset-clone model's pre-selected first preset is computed when read and is not written, only a voice that was chosen is), and hands the picked names and the voice to the ticket request, which the co-load gate resolves and validates (the voice is taken as given: the voices list is an offer, not a constraint). **`voice_model` (issue #326) is the voice's attribution, not a pick of its own:** the speech model the saved `voice` was chosen for, recorded by the portal when the user picks a voice (the model that speaks at that moment, so under Automatic the model Automatic resolved to) and written only beside a non-blank `voice` (a voice that was never attributed, as every voice saved before #326, has none, and clearing the voice clears it). It is one more optional key of the same schema-free object: **additive, with no migration, no agent change and no backend code**, because the backend never reads or validates it (it is inside the raw `voice_chat` value that `PrepareChatRun` lifts forward, below, and a key this build does not know inside it survives). The portal uses it to start the speech leg's automatic pick on that model when it still streams, so a thread reopens on its voice's model, and to tell whether the voice still belongs to the model that speaks. **`voice` and `voice_model` are written only by the user's own pick of a voice or of a speech model** (choosing a speech model that makes another model speak clears both): the portal's reconciliation of a saved voice with the model that happens to speak is **in memory** and decides only the voice sent in the ticket, so opening a thread never rewrites, saves or reorders it and a voice whose model is gone stays stored for when that model returns ([Runtime View §6.1.6](../06-runtime-view.md#616-voice-chat-browser-websocket-per-chunk-live-asr-speculative-llm-deferred-commit-streamed-tts), [ADR-080](../09-architecture-decisions.md#adr-080--voice-chat-phase-3-several-ordered-spoken-sections-each-its-own-speech-leg-relayed-in-document-order-with-playback-and-microphone-controls-and-a-combined-system-prompt) (g)). **`system_prompt` is the one member of it the backend reads** (the three picks reach it only through the ticket request, never from this value, and `voice_model` never reaches it at all): a voice run's history is built from the **stored** chat document, and its `VoiceRunHistory` composes the history's **one** system message from two stored prompts (since phase 3; phase 2 used the voice prompt alone as the sole system message): first the thread's own system prompt, the top-level `settings.system_prompt` of the document (the typed-chat prompt, trimmed, which the portal saves with the thread and `PrepareChatRun` rewrites on every typed run), then a blank line and the voice prompt, this trimmed `voice_chat.system_prompt` or the built-in default when the member is absent, blank or not a string. A blank, absent or non-string thread prompt leaves the voice prompt alone, and each member is decoded on its own, so a malformed sibling key does not switch either off. The portal writes it only when the trimmed text is non-blank and differs from the built-in default, so the default is never stored and clearing the field returns to it; it is **never carried on the ticket** (whose settings snapshot is capped at 1 KiB) and never a request field, so a client cannot plant a prompt for one run, and the voice prompt applies to voice runs only (typed turns in the same thread ignore it and carry the thread prompt alone, as before). The backend otherwise **preserves** the value: `PrepareChatRun` replaces the stored settings wholesale with the typed `ChatRunSettings` on every user-turn commit, so it lifts the stored raw `voice_chat` value (`ChatRunSettings.VoiceChat`) into the rewrite, the way it lifts the pinned `kind` — the stored value wins whatever the run body submitted, a stored `null` is no pick, and a key this build does not know inside it survives — so a send, an edit or a regenerate never wipes the picks, whichever thread the client has open. The voice run's own commit (`CommitVoiceTurn`) never rewrites the settings.
- **What the LLM reads back.** The next turn's history is built from the stored messages with the audio parts of earlier assistant turns stripped (a stored `audio_url` is a gateway-relative URL no upstream could fetch), so the model sees the answer text and any image, never the audio.
- **The spoken sections are a top-level `spoken_sections` array of the assistant message** (phase 3, [ADR-080](../09-architecture-decisions.md#adr-080--voice-chat-phase-3-several-ordered-spoken-sections-each-its-own-speech-leg-relayed-in-document-order-with-playback-and-microphone-controls-and-a-combined-system-prompt); phase 2 stored one summary as scalar keys, below): an ordered array with one element per spoken `<speak>` section that has audio, each `{"text":"...","start":0,"len":8}`, beside `content` and the perf metrics, for example `{"id":"msg_...","role":"assistant","status":"complete","content":[{"type":"text","text":"Sum one. Detail. Sum two."},{"type":"audio_url",...},{"type":"audio_url",...}],"spoken_sections":[{"text":"Sum one.","start":0,"len":8},{"text":"Sum two.","start":17,"len":8}]}`. `content`'s text part stays the **full** clean answer (every section and the text between them, with no `<speak>` markup, which is stripped before anything is stored), and the audio parts follow it **in section order**; `spoken_sections` records which spans were spoken, so the portal can render each as a collapsed, replayable block at its position (the body is the text with those spans cut out; the n-th clip replays in the n-th block when there is exactly one clip per section, and otherwise the stitched audio plays once below the text). **`start` and `len` are non-negative integers counted in Unicode code points (runes), not bytes or UTF-16 units, over the whitespace-trimmed section and into the full text**, so the portal slices by position instead of re-finding the section by value; `start` is `0` when the first section leads the answer and is written even then, and larger when the model wrote text before the tag or between sections. `text` is the trimmed spoken text kept beside the span for convenience (the span is authoritative; it is omitted when empty). The key is **written only when at least one section committed with audio** and omitted entirely otherwise (no `null`, no empty array): the no-tag and empty-region fallbacks that speak the whole answer (their audio rides as the turn's only audio, with no sections, exactly as a phase-1 turn), a turn whose speech failed, every typed or speech-run turn and every phase-1 voice turn carry none, so those messages are byte-identical to before. A section whose speech leg failed contributes **neither an element nor an audio part**, so the array and the clips stay aligned, and a one-section turn is a one-element array. **The phase-2 keys are a read path only:** `spoken_summary` (a string, the one summary) and `spoken_summary_start` (its rune offset, written beside it and never alone) are **no longer written**; a turn committed before phase 3 keeps them (turns are never rewritten) and the portal reads `spoken_sections` first, falling back to those scalars only when the array is absent or empty (a turn with `spoken_summary` alone falls back to cutting its first occurrence, an offset that does not line up takes the same fallback). All of it is metadata only: it survives an audio retention prune (which rewrites only `content`) and is never part of an LLM history. The assistant message's `ttftMs` of a voice turn is, since phase 2, the text leg's time to its first LLM token.

**No migration for diarized transcription** ([ADR-082](../09-architecture-decisions.md#adr-082--diarized-transcription-a-one-shot-v1audiotranscriptionsdetails-relay-a-result-driven-speaker-view-with-no-capability-verdict-and-a-speaker_transcript-content-part), issue #295). The `diarize` thread setting is one more `omitempty` key of `settings.transcription` (`ChatTranscriptionSettings`), declared last and omitted when false, so a stored chat's serialized bytes do not move, and a diarized answer is a `speaker_transcript` content part (`{"type":"speaker_transcript","text":…,"turns":[{"speaker":…,"start"?:…,"end"?:…,"text":…}]}`, the turn's only part, times in seconds) inside the sealed chat document's `messages[]`, so it adds no table, column or `chat_blobs` row. The details route adds no usage column: it records the existing `audio_second` pair with a `provider_path` of `/v1/audio/transcriptions/details`.

Field semantics in these tables that are **not** self-evident, and where a
plausible-looking validation rule would break the normal case:

- **Every VRAM value is megabytes, stored as `integer`** (2³¹ MB ≈ 2 PB), and
  every new float column is `double precision` from the start — the ADR-005
  lesson applied so the int4-overflow class cannot recur here. `vram_mb`,
  `ram_mb`, `budget_mb`, `vram_estimate_mb`, `vram_measured_mb`, `ram_estimate_mb`
  and `ram_measured_mb` are MB everywhere, on
  the wire and in the database, while live GPU telemetry reports **bytes** and
  must be converted at the boundary. Mixing the two silently makes the admission
  arithmetic wrong by a factor of a million.
- **The binary column is `binary_path`, not `binary`** (`BINARY` is a reserved
  PostgreSQL keyword), while the Go field stays `RuntimeSpec.Binary` and the wire
  field stays `binary`. Do not rename it to match.
- `agent_runtime_specs` holds **exactly one spec per mapping** (`mapping_id`
  unique, `on delete cascade`). `enabled` defaults **off**, so a half-finished row
  triggers nothing. `args` is an opaque JSON-array string and `env` an opaque JSON
  object (the `netbird_group_ids` pattern — the store never parses either); a
  stored value that fails to unmarshal surfaces as a **400**
  (`runtime_spec.args_invalid` / `runtime_spec.env_invalid`), never a raw JSON
  error or a 500. **`env` must never hold a secret value** — only
  `${AGENT_ENV:…}` references (see [ADR-027](../09-architecture-decisions.md#adr-027--model-secrets-never-enter-the-gateway)).
  **`agent_runtime_specs.api_token` is the one column on this table that
  *does* hold a secret**, a deliberate, scoped exception to that rule
  (ADR-035): unlike `env`, it is never a placeholder, it is the actual
  upstream token — but it is always the **sealed** envelope
  (`capture.SealSecret`), the same scheme `applications.api_token` already
  uses, never plaintext, and never read back by anything other than the
  gateway's own push-time decrypt (see
  [ADR-035](../09-architecture-decisions.md#adr-035--the-gateway-owns-the-runtime-spec-upstream-token)).
- **`agent_runtime_specs.api_token_mode` defaults to `'app'`, not `'off'`,
  and that default is load-bearing across the migration 74 upgrade.** Every
  mapping already sends `Application.APIToken` at the edge before this
  feature exists; backfilling to `app` is what makes that continue to be
  true for every row with no operator action, while a default of `off`
  would have silently turned upstream authentication off for every
  already-authenticated `server_agent` application the moment the migration
  ran.
- **`agent_runtime_specs.type` defaults to `''`, meaning auto-detect, not a
  fifth `type` value.** Every pre-feature row is `''`, and `''` resolves
  through `routing.DetectRuntimeSpecType(binary_path)` to exactly the server
  kind an operator would have picked by hand from the binary's own name — so
  an existing spec gets correctly-derived metrics/context-probe endpoints for
  free on upgrade, with no migration-time backfill needed to make that true.
  `metrics_path`/
  `context_probe_path` follow the same "empty means let the type decide"
  rule as every other optional override column in this table, one layer up:
  `''` there does not mean *no endpoint*, it means *the resolved type's own
  default*, and that default can itself legitimately be empty (`ollama` has
  no metrics endpoint; `custom` has neither) — a validator that treated an
  empty resolved path as an error would refuse every `ollama` spec.
- **`decisions_mode`/`systemone_mode` (`applications`, `agent_runtime_specs`) are
  `text` like the pair below**, storing the lowercase `EndpointMode` string, with no CHECK
  constraint: `decisions_mode` is `auto`, `translate`, `passthrough`, `emulate` or `disabled` (`auto`
  exists for the two decision modes only), `systemone_mode` takes the same values (the four since Phase 4, ADR-100;
  `emulate` since #380 part 2, ADR-123, which needed no migration either: the columns are plain text). The scan
  normalizes a blank value to the read-time default (`auto` for `decisions_mode`, `passthrough` for `systemone_mode`, which keeps a pre-Phase-4 blank column behaving as before), migration 107 backfills every existing row, and
  the portal and API write `auto`/`auto` for a blank request field on a **new** row; existing rows keep their stored value.
  `decisions_mode = 'passthrough'` is never stored for a `llama_cpp` application or spec
  (refused at save, reset to `auto` on a retype), and `emulate` (either mode) never for a type that is not
  `routing.DecisionEmulationCapableKind` (a `server_agent` application row included: emulate on such a mapping lives on its
  runtime spec), but nothing in the schema enforces either
  ([API Surface](api-surface.md#decision-endpoint-modes-decisions_mode--systemone_mode)).
- **`responses_mode`/`messages_mode` (`applications`, `agent_runtime_specs`)
  are `text`, not an integer enum**, storing the lowercase `EndpointMode`
  string (`disabled`/`translate`/`passthrough`) directly, scanned straight into
  the typed Go field — there is no CHECK constraint; validation is the
  portal's alone
  ([API Surface](api-surface.md#api-variant-endpoint-modes-responses_mode--messages_mode)).
  Nothing should ever store `''` post-migration: migration 72 backfills every
  existing row, and the portal substitutes `passthrough` for a blank request
  field before the write, never after — on an application's create and on
  every runtime-spec write. `agent_runtime_specs.api_flavors`
  reuses `applications.api_flavors`' own shape (opaque JSON-array `text`,
  migration 72) and is a **snapshot**, not a live reference: once a spec is
  created it never re-reads its parent application's row, by design
  ([ADR-033](../09-architecture-decisions.md#adr-033--endpoint-modes-replace-the-native_-booleans-independent-per-endpoint-disable-per-spec-snapshot)).
- **Five zero-values mean "unbounded" or "automatic", not "off":**
  `listen_port` 0 = the agent picks a free loopback port (the normal case);
  `idle_timeout_seconds` 0 = never unload; `admission_wait_timeout_seconds` 0 =
  wait until the client disconnects; `ai_servers.runtime_max_processes` 0 =
  unlimited; `ai_server_gpu_budgets.budget_mb` 0 = no budget for that GPU, i.e.
  unconstrained, **identical to an absent row** (which is why the portal's write
  validation rejects only negative values, and why the agent's admission policy
  skips any GPU index whose budget is `<= 0`). A validator that rejects 0 as
  unset breaks all five; one that reads `budget_mb` 0 as a literal ceiling of
  zero refuses every model on that card. (A different zero again: `ram_estimate_mb`,
  `ram_measured_mb` and a GPU row's `vram_estimate_mb`/`vram_measured_mb` of 0 mean
  **unknown**, never "needs none". Note too that on a host whose GPU totals the
  agent can read, a `budget_mb` of 0 is *in effect* replaced by the detected device
  total, [ADR-083](../09-architecture-decisions.md#adr-083--resource-accounting-is-on-by-default-vram-budgets-auto-detect-from-device-totals-and-an-operator-budget-overrides);
  the store and `Admit` still read it as unconstrained.)
- `pinned` means "starts with the agent and is never evicted"; `admin_state` is
  `''` | `force_running` | `force_stopped`. There is no per-spec VRAM lock any
  more (the `vram_locked` column was dropped by migration 97): the effective demand
  is `max(measured, estimate)` on both axes, so the operator's figure is a floor and
  a measurement can only raise it ([ADR-084](../09-architecture-decisions.md#adr-084--the-effective-resource-value-is-maxmeasured-manual-the-manual-figure-is-a-floor-and-the-per-spec-vram-lock-is-retired)).
  `metrics_locked` (a policy over the mapping's numeric metrics) is unrelated and
  stays.
- **`model_mapping_capabilities` has no "unknown" verdict, because the ROW is
  the verdict.** `verdict` is `yes` or `no` and nothing else — unknown is the
  absence of a row, and `ValidateCapabilityRow` (shared by both drivers)
  rejects anything else, an empty `capability` and an empty `source` included.
  That is what makes "an undetermined verdict must never overwrite an
  established one" structural rather than a convention every writer has to
  remember: there is no empty verdict for a writer to pass in the first place.
  The only way back to unknown is `DeleteMappingCapability`, and the operator
  reaches it through the mapping PATCH: an EMPTY value in
  `capability_verdicts`, the map keyed by capability name that also carries the
  `yes`/`no` verdicts themselves, so a reset rides on the same request as
  everything else and cannot be undone by the next save (the mapping form
  seeds once and never re-syncs). Stating a capability whose legacy
  `is_mtp`/`vision_capable` boolean the same request also sends is rejected —
  two instructions about one row, read by two different rules — and so are two
  keys that name the same capability once trimmed, which is that same conflict
  in another shape: both intents would reach one last-write-wins upsert, so
  the verdict that landed would follow Go's map iteration order. Rejected too
  are a blank name and a value outside `yes`/`no`/`''`, both of which the
  store would otherwise treat as a no-op or as a delete nobody asked for.
  Every OTHER shape IS a benign no-op in both implementations — an unknown
  mapping id and an unknown capability name alike — and the driver conformance
  suite proves it on all three legs (memory, sqlite, postgres), unlike
  `UpsertMappingCapabilities`, whose real FK makes an unknown mapping an
  error. That asymmetry is why the
  portal path carries its own authorization — the store hands it no existence
  signal to lean on. What remains open is not the way back but MINTING a
  `manual` verdict by accident from an edit form gone stale mid-save, recorded
  in
  [11.1 Operational risks](../11-risks-and-technical-debt.md#111-operational-risks).
  A capability NAME
  is validated only for emptiness; the vocabulary is otherwise open on purpose
  (`vision`,
  `video`, `audio`, `tools`, `mtp`, `live_progress`,
  `speculation_observed`, `image`, `speech` (the verdict `POST /v1/audio/speech`
  is gated on, distinct from `audio`, which means a model *accepts* audio),
  `transcription` (the verdict `POST /v1/audio/transcriptions` is gated on,
  distinct from both `audio` and `speech`), `transcription_streaming` (**not** a gate
  capability — no endpoint requires it; it decides up front whether the gateway streams or
  buffers a transcription, from the model's `mode` and for ASR models only,
  [ADR-065](../09-architecture-decisions.md#adr-065--streaming-transcription-the-gateway-relays-the-sse-for-a-streaming-model-gated-by-a-transcription_streaming-verdict-with-a-retry-buffered-on-500-safety-net-bills-the-streamed-call-from-the-wav-header-and-the-portal-chat-run-streams-the-transcript)),
  `speech_clone` (also **not** a gate capability — it refines `speech` the way
  `transcription_streaming` refines `transcription`, from the audio.cpp task
  (`clon` → yes, `tts` → no) and for speech models only; the portal chat picker
  reads it to EXCLUDE a voice-clone model **without configured presets**, which a text-only composer cannot give
  a reference voice (the portal's `speech_clone_voices` DTO flag, not a column or a capability row,
  re-opens one whose every clone mapping has a non-empty `voices` cache row, [ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred)),
  while the direct `/v1/audio/speech` endpoint still serves it,
  [ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs) (h), issue #252),
  `speech_streaming` (also **not** a gate capability — `transcription_streaming`'s twin on the
  synthesiser's side: it decides up front whether the gateway streams a speech synthesis or
  answers the buffered WAV, from the model's `mode` (`streaming` → yes, `offline` → no) and for
  speech models only, [ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives))
  `embedding` and `rerank` (neither is a gate capability, and **no probe writes
  either**: they are the *operator's* statement that a model is a vector encoder or
  a reranker, set on two controls of the mapping form as an ordinary manual verdict
  with `no` selectable, and neither is on the portal's reserved manual verdicts or
  the agent ingest's reserved names, because there is no dedicated probe whose answer
  a manual `no` could outrank. They exist for the derived model role,
  `routing.DeriveRole`, where they make the `embedding` and `reranker` roles,
  [ADR-088](../09-architecture-decisions.md#adr-088--a-model-has-one-derived-role-one-value-is-both-the-editor-group-and-the-eviction-type); the one incidental source is Ollama's declared `embedding`
  capability, which the open pass-through below already writes as a `yes` row),
  and
  `image_edit` are the names the code itself reasons
  about — `image_edit` is **derived** from `image` at the gate and its only
  stored row is an operator's `no` opt-out, [ADR-057](../09-architecture-decisions.md#adr-057--image-edit-a-derived-image_edit-capability-a-multipart-passthrough-and-the-attached-image-as-the-edit-affordance)
  — while an
  upstream may report others — since #54 the agent's Ollama probe actually
  produces such rows, carrying `insert`,
  `thinking`, `embedding`, `image` and any manifest-declared publisher string
  through verbatim, `image` deliberately as itself because in Ollama it means
  image GENERATION rather than vision), so a name-checking validator would
  silently drop the very verdicts the open shape exists to keep. What DOES
  constrain a write is three producer-scoped rules at three DIFFERENT layers —
  none of them the store, and only one of them the gateway. Two of the three
  are about the NAME; the third, added last, narrows a VERDICT instead, which
  is what lets it coexist with the open vocabulary above:
  - The COUNT and LENGTH clamp is in the **agent's own detector**
    (`server-agent/internal/collector/probe.go`,
    `detectOllamaCapabilities`): one `/api/show` document contributes at most
    64 open-vocabulary names of at most 128 bytes each. That is 68 names for
    the pass in all — the four structured verdicts
    (`vision`/`video`/`audio`/`tools`) have fields of their own and sit
    outside the clamp.
  - The RESERVED-name refusal is at the **gateway's agent ingest**
    (`internal/gateway/agent_ingest.go`): no probe-sourced pass, under either
    probe source, may report `mtp`, `live_progress`,
    `speculation_observed` or `image_edit` — the four names this codebase
    reasons about that no probe can observe (`image_edit` is derived, so an
    agent has no legitimate row to write: a rank-1 `no` would silently disable
    edit and re-assert itself over the operator's reset). The agent's detector skips the first two as defence
    in depth; the gateway's list is the load-bearing one, because a buggy or
    hostile agent puts a name straight into the verdicts it sends and no
    agent-side filter is in that path.
  - The RESERVED-VERDICT refusal is at the **portal's own write path**
    (`internal/portal.reservedManualVerdicts`, issue #81): an operator may not
    STATE `live_progress: "no"`, nor either verdict on
    `speculation_observed` — `mapping.capability_reserved`, a `400`. It is
    keyed on the (name, verdict) PAIR rather than the name, and the two
    asymmetries are the rule rather than exceptions to it. `live_progress:
    "yes"` stays allowed because `internal/provider`'s `wantsLiveProgress`
    reads that verdict in BOTH directions while the `/props` detectors are
    document-keyed rather than type-keyed — so a manual `yes` is the only
    opt-in for a tolerant upstream that serves no `/props` document (`tgi`, a
    forwarding `litellm`) or a mapping with no probe path, and elsewhere it is
    the rank-3 override of a rank-1 probe verdict; and the RESET (`""`) is never refused, which is
    what keeps a row an older build stored correctable and is the only reason
    a name check is admissible here at all
    ([ADR-039](../09-architecture-decisions.md#adr-039--per-model-capabilities-are-child-rows-with-ranked-provenance-and-the-eleven-columns-are-dropped)).
    Unlike the two rules above it is about an ordinary, reasonable-looking
    admin request rather than a probe's bytes — which is exactly why it narrows
    a VERDICT instead of banning a name: an admin has legitimate reasons to
    write most of these rows, so only the pair that causes the harm is refused.
    The two lists are not kept in step: `image_edit: "no"` is on the agent list
    above and **not** on this one, because it is the operator's own opt-out
    (`(image, no)`, by contrast, is reserved here).

  Where each rule is NOT matters as much: the ingest enforces **no** count or
  length bound of its own, so what bounds an arriving pass is the honest
  agent's clamp and, behind it, the 1 MiB telemetry frame — not anything the
  gateway checks on receipt ([Telemetry, Usage Analytics & Observability
  §8.4.3](../cross-cutting/telemetry-usage-observability.md#843-running-connections-active-requests)).
- **`source` is a precedence RANK, and it is what this table has instead of
  `metrics_locked`.** `manual` (3) outranks `vision_benchmark` (2), which
  outranks
  `llama_cpp_props`/`ollama_api_show`/`legacy`/**any unrecognised source**
  (1); no stored row at all is rank 0. A write is permitted iff
  `rank(incoming) >= rank(current)` — so an operator's verdict is permanent
  against both the benchmark and every probe with no lock involved, while an
  equal rank stays writable and a probe can still repair its own drift after
  an upstream build changes. An unrecognised source ranking 1 is the fail-safe
  direction: it is treated as a probe rather than silently handed manual's
  immunity. `legacy` marks a verdict migration 78 inherited from a column
  whose real origin is unknowable, and it ranks alongside a probe deliberately
  — treating a guess as authoritative would freeze it in forever. The rule
  lives in `WritableCapabilityRows`, applied by each writer as the primary
  check because only a writer knows what rank its own evidence carries; the
  store repeats the same `rank(incoming) >= rank(current)` inside its upsert as
  a backstop for the check-then-act interleaving the writer cannot see (issue
  #79, [ADR-039](../09-architecture-decisions.md#adr-039--per-model-capabilities-are-child-rows-with-ranked-provenance-and-the-eleven-columns-are-dropped)).
  The four PROBE sources an agent reports are `llama_cpp_props` (a `GET` of
  llama.cpp's `/props`), `ollama_api_show` (a `POST` of Ollama's `/api/show`,
  since #54), `sdcpp_capabilities` (a `GET` of an agent-launched
  `stable_diffusion_cpp` child's own `/sdcpp/v1/capabilities`, since #154,
  accepted for the `image` row only; the agent reports it only while the
  gateway declares the agent feature `capability_source_sdcpp`, as the agent
  last read it (up to about 30 s old), and the
  ingest's acceptance does not depend on the feature), and `audiocpp_models` (a
  `GET` of an agent-launched `audio_cpp` child's own `/v1/models`, since #255,
  accepted for the `speech`, `transcription`, `transcription_streaming`, `speech_clone`
  and `speech_streaming` rows only (the last three added on this same source with no new
  feature flag — transcription streaming by agent 0.9.2, #262, `speech_clone` by agent 0.10.1,
  #252, and `speech_streaming` by agent 0.11.1, #263); the agent
  reports it
  only while the gateway declares the agent feature `capability_source_audiocpp`,
  on the same terms as the sdcpp one). The gateway's own
  passes write `llama_cpp_props` too, and, for an **external** `stable_diffusion_cpp`
  application, `sdcpp_capabilities` directly — the only source that answers
  `image` in both directions, whichever of its two producers wrote it — and, for a
  static `audio_cpp` application, `audiocpp_models` directly (a `GET` of its
  `/v1/models`, the only source of the `speech`, `transcription`,
  `transcription_streaming`, `speech_clone` and `speech_streaming` rows — the first two in both
  directions from the one `task` of the listed model, the third from its `mode`
  (`streaming`/`offline`, ASR models only), the fourth from that same `task` (`clon`/`tts`,
  speech models only, #252), the fifth from its `mode` again (speech models only, #263) —
  whichever of its two producers wrote it; a vocabulary addition only, with no
  schema change), plus two probe-ranked sources no agent may report:
  `llama_cpp_timings` (read off a completion it relayed) and `strata_models` (a `strata`
  application's `/v1/models` entry whose `architecture.input_modalities` lists `image`,
  written as `vision: yes` only, never `no`, #424, [ADR-111](../09-architecture-decisions.md#adr-111--strata-one-type-string-for-an-application-and-a-runtime-spec-a-main-last-gpu-placeholder-and-an-opt-in-windows-job-object-process-tree)). The audio rows:
  [ADR-061](../09-architecture-decisions.md#adr-061--speech-is-the-second-endpoint-on-the-capability-gate-a-distinct-speech-capability-a-coarse-openai_audio-flavor-the-audio_cpp-kind-and-a-binary-relay-that-serves-wav-only),
  [ADR-062](../09-architecture-decisions.md#adr-062--transcription-is-multipart-in-and-json-out-on-the-shared-openai_audio-flavor-a-distinct-transcription-capability-billing-read-from-the-response-body-and-every-divergence-from-speech-keyed-on-the-endpoint),
  [ADR-065](../09-architecture-decisions.md#adr-065--streaming-transcription-the-gateway-relays-the-sse-for-a-streaming-model-gated-by-a-transcription_streaming-verdict-with-a-retry-buffered-on-500-safety-net-bills-the-streamed-call-from-the-wav-header-and-the-portal-chat-run-streams-the-transcript),
  [ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives).
  The probing agent REPORTS which of its four
  produced a verdict set rather than the gateway inferring it, and the
  ingest boundary accepts exactly those four from an agent — a sample
  claiming `manual` or `vision_benchmark` writes nothing at all, since an
  agent has no standing to put "an operator said so" in front of an operator
  or to lock a real benchmark out of its own row
  ([Telemetry, Usage Analytics & Observability
  §8.4.3](../cross-cutting/telemetry-usage-observability.md#843-running-connections-active-requests)).
- **No capability writer consults `metrics_locked` or touches
  `metrics_source`/`metrics_updated_at`.** `metrics_locked` exists so an
  operator can pin a NUMBER they are answering for (throughput, context
  size); a capability is not that kind of number — pinning it could only ever
  produce a wrong answer, and unlike a pinned throughput figure a wrong
  capability has a silent cost: the feature it gates stays off, with no
  visible reason, until someone thinks to unlock the mapping. And because a
  capability is not a metric, writing one must not restamp the metrics
  provenance columns, or this mapping's throughput figures would be
  misattributed to a capability probe. `checked_at` is operator diagnostics
  and the portal tooltip only — no decision logic anywhere reads it.
- **VRAM ownership is split and must stay split.**
  `agent_runtime_spec_gpus.vram_estimate_mb` is operator-owned (written by the
  portal) and `vram_measured_mb` is agent-owned (written only by the telemetry
  write-back). The portal's write reads the existing GPU rows first and copies
  each GPU's measured value forward (by (vendor, index), an empty vendor and the
  server's legacy vendor at one index being one card), ignoring whatever the
  request carries there; a new GPU starts at measured 0. The write-back keys a
  measurement the same way and skips a key the spec has no row for. **RAM follows the same split at spec
  level**: `agent_runtime_specs.ram_estimate_mb` is operator-owned (written by the
  portal) and `ram_measured_mb` is agent-owned (written only by the telemetry
  write-back, `UpdateRuntimeSpecRAMMeasured`); the portal's write ignores any
  measurement, `UpsertRuntimeSpec`'s update list never touches `ram_measured_mb`,
  and the portal's own response keeps the stored value rather than echoing the
  request's `0`. Neither side is ever rewritten by the derived value the agent is
  pushed, `max(measured, estimate)` for each GPU row and for the spec's RAM (the
  concept doc §5.1; `agentRuntimeSpecDTO`), which is stored nowhere. A future
  handler that starts trusting `vram_measured_mb` or `ram_measured_mb` from the
  request lets a UI round-trip erase real measurements, after which the agent does
  admission arithmetic on estimates it has already disproved. **The instance
  settings follow the same split** (migration 100): `replicable`,
  `min_instances`, `max_instances` and `instance_parallelism` are operator-owned,
  `startup_measured_ms` is agent-owned (written only by the telemetry write-back,
  `UpdateRuntimeSpecStartupMeasured`, the largest instance's startup in a sample
  and only when it moved by more than 10 %). The idle timeout a replicable spec is
  pushed is derived from it and from the mapping's `load_time_ms` and is stored
  nowhere; a benchmark that holds a replicable spec as one process writes
  `replicable = false` for the run and the override lease's `restore_replicable`
  list owes the write back.
- `agent_coresidency_rules` has PK `(application_id, mapping_a_id, mapping_b_id)`
  with the canonical order `mapping_a_id < mapping_b_id` enforced at **write**
  time — one row per unordered pair, making double occupancy structurally
  impossible. A row is an **explicit** statement and carries a `verdict`
  (`allow` or `forbid`, migration 98); the **absence** of a row is the third
  state, *default*, which the application's `coresidency_mode` (migration 99)
  resolves: `opt_out` allows it, `opt_in` forbids it. The effective
  co-residency of a pair is therefore **derived** (the explicit verdict, else
  the mode's default) and stored nowhere: the gateway computes it when it builds
  the agent's document (`effectiveAllowedPairs`) and sends the allowed pairs on
  the unchanged `coresident` field. The table thus holds only what an operator
  said, a mode switch never rewrites a row, and an explicit "forbidden" is now
  distinguishable from "never considered" (before migration 98 a forbid could not
  be recorded at all). The row carries no `updated_at`. The diagonal stays empty
  — multiple instances of one spec is a concurrency question
  (`model_mappings.max_concurrency`), not a co-residency one. The **store is a
  dumb pair table**: it never sorts, rejects or rewrites an out-of-order or
  reversed pair, and validates only the verdict (an empty one is stored as
  `allow`, anything else rejected before the set is touched, by the one
  `NormalizeCoResidencyVerdict` behind memory, SQLite and PostgreSQL).
  Canonicalisation and rejection of a reversed duplicate live only in the portal
  service, so anything writing these rows outside it — a fixture, an import path —
  must canonicalise itself or the table silently holds both directions.
- **`applications.coresidency_mode` is read and written only through
  `GetCoResidencyMode` / `SetCoResidencyMode`.** It is deliberately not a field of
  `routing.Application`, so no application create/update/list statement can
  overwrite an operator's choice with a stale struct; the memory driver keeps it in a
  map of its own, keyed by application id, that dies with the application (an
  application with no entry reads `opt_out`, the DDL default). `SetCoResidencyMode`
  changes that one column and nothing else: it touches no pair row and bumps no
  timestamp, which is why the portal service notifies the agent itself after the
  write (the mode changes the effective list even when no row did). A mode other
  than `opt_in`/`opt_out` is rejected before any write.
- `ai_server_gpu_budgets` snapshots `expected_uuid` and `expected_name` **at
  creation only**, from the server's single newest telemetry sample's card of the
  same (vendor, index) (an empty vendor read as the server's legacy vendor), and copies
  them (with `created_at`) forward verbatim on every later write; the request's
  own values are never read — those fields exist on the DTO only because it
  doubles as the response shape. A mismatch against live telemetry is a
  **warning, never a blocker**: a driver update that renumbers cards must not take
  a server out of service. AMD with pre-4.0 rocm-smi (`cardN`, no UUID) and
  Apple (always index 0, unified memory) report no UUID and skip the check
  entirely rather than warning falsely; AMD with rocm-smi 4.x reports its
  `Unique ID` and is checked like NVIDIA. Refreshing the snapshot from the
  latest sample, or honouring the client's values, destroys the detector.
- `server_runtime_reports.report_json` is an **opaque string to the store**: it
  validates nothing. All sanitisation, env-value masking and `parse_error`
  redaction happen in the gateway's ingest before the upsert, so anyone adding a
  second writer of this table must repeat them — the store will happily persist
  unredacted secrets.
- **`applications.proxy_excluded = 1` implies `proxy_listen_port = 0`.**
  Participation in the gateway TLS proxy is operator-owned and orthogonal to
  `scheme`. The invariant is enforced **only** by `applyProxyExclusion` in the
  portal service — never by SQL (migration 70 adds no CHECK, index or trigger) and
  never by the memory driver. Note what it does **not** say: `proxy_excluded = 0`
  together with `proxy_listen_port = 0` is the normal **pre-assignment** state of a
  participating `http` application, and a validation rule that rejected it would
  break every application between creation and the agent's next routes fetch. See
  [ADR-030](../09-architecture-decisions.md#adr-030--proxy-participation-is-an-operator-owned-flag-with-a-port-invariant-not-an-encoding),
  [Certificates & TLS §7](../cross-cutting/certificates-tls.md#7-automatic-https-switch-of-applications)
  for the three-way write contract, and
  [Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks) for what a
  violating row costs.

Read shapes and store-level behaviour worth knowing:

- `ServerRuntimeReportByServer`, `RuntimeSpecByMapping` and `RuntimeSpecByID`
  return `(zero, false, nil)` when absent — a found-bool, not `ErrNotFound`.
- **A capability read distinguishes "no rows" from "no key", and both mean
  unknown.** `MappingCapabilities` returns an empty, non-nil slice for a
  mapping with no rows; `MappingCapabilitiesForMappings` — the repo's **only**
  batch child-collection reader, every other child collection being an N+1
  loop in Go — omits such a mapping from its map entirely, so a zero-value
  lookup through `CapabilityRowsByName` is "every capability unknown" rather
  than a case to special-case. It exists because the model-servers listing has
  two multipliers on it: the SSE stream recomputes the whole listing on every
  loaded-registry change, and the model-group endpoint calls the listing once
  per group member. It chunks its bound parameters at 1000 per query, under
  both `SQLITE_MAX_VARIABLE_NUMBER` and PostgreSQL's 65535.
- **`UpsertMappingCapabilities` validates every row before it writes any, and
  writes the set in one transaction** (the `SetCoResidencyRules` discipline):
  a caller passing several verdicts must never leave a half-written capability
  picture behind, which is worse than an unchanged one. It applies **no**
  precedence — that is the caller's step, since only the caller knows what
  rank its own evidence carries. An unknown `mapping_id` is the one place it
  is *not* the benign no-op the 0-rows-affected metric writers promise: the FK
  is real (SQLite runs with `foreign_keys=ON`), so the insert fails, and
  `MemoryStore` mirrors that with its own existence check (`ErrNotFound`) —
  the drivers differ in the error value, not in refusing. In practice it is
  reachable only through a TOCTOU (the mapping deleted between a caller's
  resolve and this write), and every current caller is best-effort, so it
  surfaces as one log line and never rejects the request or telemetry sample
  behind it.
- `UpsertRuntimeSpec`'s SQL is `insert … on conflict(mapping_id) do update`, and
  the update set-list **never touches `id`**. An upsert against a mapping that
  already has a spec therefore keeps the **stored** id (and `created_at`),
  discarding a different id supplied by the caller; the portal's write relies on
  this, reading the existing row first and preserving id/`created_at` while
  bumping `updated_at`. Code that assumes "upsert writes the id I passed" will
  build broken cross-references.
- **Deleting a model mapping on a `server_agent` application is a real
  runtime-config change, not bookkeeping.** The delete cascades the mapping's
  runtime spec, its per-spec GPU rows, its co-residency pairs, its capability
  rows and its `model_mapping_cache` rows (by FK on the SQL drivers, by hand in
  the memory driver), so it removes a whole `specs[]` entry from the agent's
  document — and the agent must be told. Reasoning about mapping deletion as a
  routing-only concern misses every one of them.
- **`model_mapping_cache` is read and written by `(mapping, type)`, and a
  missing row means "never fetched", which is not the same as an empty
  payload.** `ModelMappingCache` returns an empty, non-nil slice for a mapping
  with no rows of the type; `ModelMappingCacheForMappings` is the bulk reader
  (one query per chunk of 1000 distinct ids, the capability reader's chunk size)
  and, like `MappingCapabilitiesForMappings`, **omits** a mapping with no rows
  from its map. A row whose `payload` is `''` or `[]` is the writer's "I asked,
  and there is nothing to offer", which the health loop deliberately writes (a
  model with no built-in voices is a fact worth keeping; a reference-only voice-clone
  model's empty list is exactly this fact, and it is what keeps that model hidden from the portal
  pickers, [ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred)), so a reader that
  conflates the two cannot tell a model with no voices from one never loaded.
  `UpsertModelMappingCache` is one `insert … on conflict(mapping_id, cache_type,
  scope_key) do update`, validated first (`ValidateModelMappingCacheRow`); an
  unknown `mapping_id` is not a benign no-op (the foreign key is real), the
  violation is reclassified to `ErrNotFound`, and `MemoryStore` refuses it with
  its own existence check, the same arrangement as the capability upsert. **The
  rename invalidation lives in the store, not in the caller:**
  `UpdateMapping` and `UpdateMappingEditable` delete the mapping's cache rows,
  in the same transaction and before the update, when the incoming
  `app_model_name` differs from the stored one (the database compares them), so
  a refused update rolls the delete back and a no-op save drops nothing. The
  voices payload is canonical (deduplicated, bytewise sorted, blanks dropped,
  `[]` for none), which is what lets the writer compare the stored text with the
  new text and skip an unchanged write. `routing.FirstPresetVoice` reads the
  smallest non-blank name (it does not rely on the stored order): the preset the
  speech benchmark synthesizes a configured clone model with, and the one definition
  of "has presets" ([ADR-076](../09-architecture-decisions.md#adr-076--a-configured-preset-clone-streams-in-the-portal-the-speech-benchmark-names-a-cached-preset-voice-both-exclusion-layers-relax-for-a-clone-model-with-presets-only-and-the-output-byte-rate-is-assumed-voice-independent)). The `output_byte_rate` payload is a plain
  decimal integer and nothing else (the billing path parses it with
  `routing.ParseOutputByteRate`, which also reads an **empty** payload as "no
  rate": that is how a rate known to be stale is retired without deleting the
  row), and the identity that vouches for it is a **separate** row
  (`output_byte_rate_model`), never a field inside it
  ([ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives)).
  The `speech_language` payload is the JSON object `{"accepts":<bool>,"default":"<code>"}`
  (`routing.SpeechLanguagePayload`, read back only through `routing.ParseSpeechLanguage`) and, like
  the voices list and unlike the byte rate, has **two reader states**: no row is *unknown* (never
  observed loaded) and a row is a *known* fact, `accepts:false` being a real "this model declares no
  `language` param". There is no empty-payload retirement: the next loaded read overwrites it and the
  rename invalidation above drops it, and the writer skips an unchanged write by comparing the
  canonical text
  ([ADR-074](../09-architecture-decisions.md#adr-074--portal-speech-language-a-per-thread-composer-control-injected-as-a-top-level-language-gated-by-a-cached-include_params-fact-with-a-fail-closed-agent-v1models-passthrough)).

## See also

- [Persistence](../cross-cutting/persistence.md) — the store boundary,
  driver selection, the migration runner, and the narrow-type and
  secrets-at-rest rules that this schema is built under.
- [Agent-Managed Model Runtime](../cross-cutting/agent-runtime-manager.md) —
  what the runtime tables are *for*: the admission rule they feed, the document
  assembled from them, and the portal screen that edits them.
- [Certificates & TLS §7](../cross-cutting/certificates-tls.md#7-automatic-https-switch-of-applications)
  — the automatic HTTPS switch, and the write contract behind
  `applications.proxy_excluded` / `proxy_listen_port`.
- [ADR-030](../09-architecture-decisions.md#adr-030--proxy-participation-is-an-operator-owned-flag-with-a-port-invariant-not-an-encoding)
  — why participation is its own column rather than an encoding, and why
  migration 70 backfills rather than deriving forever. It links *to* this file;
  this is the way back.
