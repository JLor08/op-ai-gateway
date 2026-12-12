// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package agent runs the collect→merge→post ticker loop: it gathers a host
// sample plus every detected GPU collector (and an optional inference scrape)
// into one sample.Sample and pushes it to the gateway on the configured
// interval, surviving individual collector/push failures and shutting down
// cleanly when its context is cancelled.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"op-ai-server-agent/internal/certinstall"
	"op-ai-server-agent/internal/collector"
	"op-ai-server-agent/internal/config"
	"op-ai-server-agent/internal/proxy"
	"op-ai-server-agent/internal/sample"

	// runtimectl is internal/runtime, aliased because this file already
	// imports the standard library's "runtime" package (used for
	// runtime.GOOS/runtime.GOARCH below) -- internal/runtime's own package
	// doc calls out this exact collision and names "runtimectl" as the
	// alias every importer that needs both should use.
	runtimectl "op-ai-server-agent/internal/runtime"
	"op-ai-server-agent/internal/transfer"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Version is the agent's self-reported version, sent as agent_version.
// Bump rule (design spec §9, feature negotiation): MINOR when Features
// gains a new entry (as with 0.1.0 -> 0.2.0 for "runtime_manager"), PATCH
// for anything else. TestFeatureRegistry enforces the MINOR case by failing
// if any Feature.Since outruns Version; it cannot catch a forgotten PATCH
// bump after a plain bugfix, which stays a process rule.
//
// 0.2.1 -> 0.2.2 is the single PATCH bump for the runtime-policy-and-mapping
// branch: LocalPolicy's work_dir handling changed observably (an empty
// work_dir now runs beside the binary; a trailing "<dir>/*" is accepted as a
// subtree synonym; a new runtime_allow_binary_dirs toggle auto-allows each
// allowed binary's parent directory), but no agent.Features entry was added,
// so it is PATCH, not MINOR.
//
// 0.2.2 -> 0.3.0 is the single bump for the windows-vram-measurer branch,
// covering everything the branch ships:
//
//   - Windows per-process VRAM measurement. The agent now attributes
//     per-process, per-GPU VRAM through PDH performance counters instead of
//     reporting nothing, because nvidia-smi's per-process query returns
//     [N/A] under WDDM.
//   - The measured-zero guard. A measured value of 0 no longer overrides the
//     operator's estimate in the admission snapshot -- "unknown" used to
//     become "this model needs no VRAM".
//   - ADR-032's admission precedence. An occupant whose own VRAM demand is
//     unknown now blocks the cards it holds, and a candidate of unknown
//     demand no longer evicts a known-demand occupant but waits, naming the
//     spec and the card it waits for in its last_error. That changes which
//     specs start, which get evicted, and what an operator reads --
//     observable on every platform, not only Windows.
//   - The runtime-config acknowledgement: the applied document's ETag rides
//     on every sample as the top-level runtime_config_applied_etag, and
//     agent.Features declares "runtime_config_ack" so a gateway knows
//     whether that acknowledgement will ever arrive.
//
// MINOR, not PATCH, and the last item alone decides it: the rule is MINOR
// whenever agent.Features gains an entry, because a new name is a new
// capability the fleet can negotiate, and a gateway must be able to tell a
// binary that can acknowledge from one that cannot. Everything above it in
// this list would have been PATCH on its own -- measurement is a hardware
// capability and admission is local policy, neither a negotiated flag
// (ADR-025) -- and none of them earns a bump of its own here, because one
// branch is one bump however many commits it contains.
//
// 0.3.0 -> 0.4.0 is the single bump for the gpu-selection branch: the agent
// now preserves the operator's explicit GPU array order instead of sorting
// it ascending, expands the ${CUDA_DEVICES}/${VULKAN_DEVICES}/
// ${METAL_DEVICES} placeholders in launch args, and honors
// visible_devices_mode="args" by injecting no visibility env var at all. The
// agent gates none of this on the flag -- it always honors what it
// receives -- but agent.Features declares "gpu_selection" anyway, MINOR, so
// a gateway/portal that talks to an older agent can warn that a custom
// order will be silently re-sorted and an args-mode spec will fail to
// launch (the placeholder passes through literally) rather than let the
// operator discover it from a misbehaving model.
//
// 0.4.0 -> 0.5.0 is the single bump for the runtime-spec-api-token branch:
// the agent now resolves the ${API_TOKEN} placeholder from the gateway's
// runtime-config api_token field into the managed child process's env/args,
// masks it in the reported launch command, and redacts it in file-mode
// reports. The agent gates none of this on the flag -- it always resolves
// and masks what it receives -- but agent.Features declares
// "runtime_api_token" anyway, MINOR, so a gateway/portal talking to an older
// agent can tell that a runtime-spec API token will not actually be honored
// (or masked) rather than let the operator discover it from a leaked
// credential.
//
// 0.5.0 -> 0.6.0 is the single bump for the runtime-spec-type-metrics-context
// branch: the agent now probes each managed child model server for its
// context size (once) and live request metrics (per telemetry cycle) and
// reports them in the per-runtime telemetry sample
// (sample.RuntimeSample.ContextSize/ActiveRequests/QueueDepth). The agent
// gates none of this on the flag -- it always probes what it can reach --
// but agent.Features declares "runtime_model_probe" anyway, MINOR, so a
// gateway/portal talking to an older agent can tell that a runtime panel
// will stay blank rather than let the operator mistake missing data for a
// broken model server.
//
// 0.6.0 -> 0.7.0 is the single bump for the router-upstream-props branch
// (issue #58): the runtime router now serves GET /upstream/{model}/props,
// the GET-only allowlisted passthrough the gateway probes an
// api-key-protected child's live-progress capability through.
// agent.Features declares "runtime_upstream_props", MINOR -- a flag whose
// entire reason for existing is the gateway's fail-closed gate on this
// probing (the PushRuntimeConfig precedent), so deploying this agent is
// what turns the gateway-side probing on.
//
// 0.7.0 -> 0.7.1 is the single bump for the ollama-capabilities branch
// (issue #54): the context probe for an "ollama"-typed spec now POSTs
// /api/show instead of GETting it (upstream answers a GET with a 405, so
// that probe could never succeed), a second capability probe reads Ollama's
// declared "capabilities" array from that same endpoint, both per-child
// caches invalidate on a changed st.Model, and the capability sample names
// the probe that produced it as sample.Capabilities.Source.
//
// PATCH, not MINOR, and the rule decides it rather than the size of the
// change: agent.Features gains NO entry. A feature flag exists so a gateway
// can tell "this binary will never answer" from "the answer is still
// coming", and nothing waits on any of the above. The new Source field is
// additive and its absence keeps the gateway's historical default; an older
// agent asked to probe an Ollama child GETs /props, which that child
// answers with a 404, so it reports no verdicts and the gateway writes no
// rows at all -- there is nothing for a gateway to gate, and nothing for it
// to wait for. Note the deliberate asymmetry with
// runtime_upstream_props' own Since ("0.7.0", unchanged): a Since records
// the version a feature SHIPPED in, and this bump ships no feature.
//
// 0.7.1 -> 0.7.2 is the single bump for the router-mode probe branch (issue
// #55): the context probe now reports "router" (a new value on the existing
// context_probe telemetry field) when a llama.cpp multi-model router answers
// /props with its role-router dummy, instead of collapsing it onto
// "unreachable"; and the metrics scrape now rejects a non-2xx reply rather
// than recording a router server's 400 as an idle active=0/queue=0 "ok".
// PATCH, and the rule decides it: agent.Features gains no entry. This is a
// bugfix plus one additional observable value on a field the gateway already
// passes through untouched -- nothing negotiates on it, and an older agent
// simply keeps reporting "unreachable" for a router server, the pre-fix
// behaviour.
//
// 0.7.2 -> 0.7.3 is the single bump for the respec-relaunch branch (issue
// #63): when a RUNNING child's spec changes a launch-affecting field (binary,
// args, env, work_dir, GPU set, visible-devices toggle/mode, listen port, api
// token, or upstream_model via ${MODEL}), the agent now drains and relaunches
// the child with the new shape instead of storing the new spec but leaving the
// old process running until it restarts for some unrelated reason. In-flight
// requests drain first; a metadata-only edit (idle timeout, pinned, admin
// state, health/probe paths, model name) still takes effect in place with no
// relaunch. PATCH, and the rule decides it: agent.Features gains no entry --
// this is an observable runtime-behaviour change, not a negotiated capability.
//
// 0.7.3 -> 0.7.4 is the single bump for the agent-sdcpp-capabilities branch
// (issue #154): for a "stable_diffusion_cpp" child the capability probe now
// reads stable-diffusion.cpp's own /sdcpp/v1/capabilities document instead
// of /props, and reports the image verdict, "yes" or "no", under the new
// sample.CapabilitySourceSdcppCapabilities source -- but only while the
// gateway declares "capability_source_sdcpp". While it does not, such a
// child is not probed at all, and a verdict cached while it did is not sent.
// The agent asks at most once per gatewayFeatureRecheckInterval (30s) for all
// such children together. The spec type also joined the capability cache
// key, so a child whose type changes while it runs is probed again for the
// document its new type names. PATCH, and the rule decides it: agent.Features
// gains NO entry. The negotiation runs the other way, through the gateway's
// declared feature list rather than the agent's, because it is the gateway
// that must be able to accept the new source; nothing on the gateway side
// waits on the agent. The same reasoning made #54's ollama_api_show source,
// 0.7.0 -> 0.7.1, a PATCH.
//
// 0.7.4 -> 0.8.0: the runtime router serves POST /ensure/{model}, which
// starts a managed child and answers once it is healthy without forwarding a
// request to it -- the gateway's way to load a child that answers no chat
// completion. MINOR, and the rule decides it: agent.Features gains
// "runtime_ensure", the name the gateway checks before it sends the route,
// because a router without it cannot be told apart by trying (it answers 404
// runtime.model_not_managed, as for an unmanaged model).
//
// 0.8.0 -> 0.8.1: a runtime-config wake that arrives while a sync runs is
// no longer dropped. triggerRuntimeSync owes one trailing sync with the
// latest payload, so two pushed documents closer together than one sync
// end on the second instead of resting on the first until the next push
// or the 60 s poll. And a start that finishes wakes admission for queued
// requests and pinned specs (the runtime owner's wakeAfterStart), so a
// request queued behind an unpinned start that had no waiter of its own,
// or a pinned spec waiting behind it, is admitted once that start is up,
// instead of waiting for an unrelated release, exit or Apply (and failing
// with runtime.admission_blocked at its admission wait). PATCH, and the
// rule decides it: agent.Features gains no entry. Both are bugfixes an
// operator observes, and nothing on the gateway waits on either: an older
// agent rests on the older document until the next push or the poll, and
// leaves such a request queued until the next release, exit or Apply.
//
// 0.8.1 -> 0.8.2 is the single bump for the image-model-options branch: for
// a "stable_diffusion_cpp" child the agent now also reports the image
// options its /sdcpp/v1/capabilities document states -- the sampler and
// scheduler names, the img_gen output formats, the size and batch limits and
// the server's own defaults -- as the new sample.RuntimeSample.ImageOptions
// field (the "image_options" key), read from the same document and cached in
// the same entry as the image verdict. PATCH, and the rule decides it:
// agent.Features gains NO entry. The field rides the existing
// "capability_source_sdcpp" gate, a feature name the GATEWAY declares, not
// one the agent does: while the gateway does not declare it the child is not
// probed and nothing is sent, exactly as for the image verdict, and a
// gateway that predates the field ignores the unknown key. Nothing on the
// gateway side waits on the agent, so there is nothing for a feature flag to
// gate. The same reasoning made 0.7.3 -> 0.7.4 (#154) a PATCH.
//
// 0.8.2 -> 0.9.0 is the single bump for the multipart branch (#69), written for
// the image edit and reused unchanged by the audio transcription (the gateway's
// POST /v1/audio/transcriptions needed no agent change: the router is blind to
// the path and the response): the runtime router serves a multipart/form-data
// request -- the gateway's POST /v1/images/edits, and later /v1/audio/transcriptions
// -- by reading the model out of the form's "model" part
// (mime/multipart, the parser the gateway peeks the same form with) instead of
// out of a JSON document, starting that model's child, and relaying the
// client's multipart body to it unchanged under the client's own Content-Type.
// A multipart request is always a plain, non-streaming relay, and a body with
// no usable model part, or a malformed one, is refused with the same 404
// runtime.model_not_managed as a JSON body that names no managed model, before
// any child starts. MINOR, and the rule decides it: agent.Features gains
// "multipart_proxy", the name the gateway checks before it relays an edit or a
// transcription to an agent-launched child, because a router without the branch
// cannot be told apart by trying (it answers 404 runtime.model_not_managed, as
// for an unmanaged model). The same reasoning made 0.7.4 -> 0.8.0
// (runtime_ensure) a MINOR.
//
// 0.9.0 -> 0.9.1 is the single bump for the audio-cpp-capabilities branch
// (issue #255): for an "audio_cpp" child the capability probe now reads
// audio.cpp's own /v1/models listing and reports the speech and transcription
// verdicts, "yes" or "no", under the new sample.CapabilitySourceAudioCppModels
// source -- but only while the gateway declares "capability_source_audiocpp".
// While it does not, such a child is not probed at all, and a verdict cached
// while it did is not sent; it is sent again once the gateway declares the
// source again, without asking the child a second time. PATCH, and the rule
// decides it: agent.Features gains NO entry. The negotiation runs through the
// gateway's declared feature list rather than the agent's, because it is the
// gateway that must be able to accept the new source and nothing on the
// gateway side waits on the agent. The same reasoning made 0.7.3 -> 0.7.4
// (#154, the sdcpp_capabilities source) and 0.8.1 -> 0.8.2 (the image
// options on that gate) a PATCH.
//
// 0.9.1 -> 0.9.2 is the single bump for the streaming-transcription branch
// (issue #262): the same audio_cpp probe of /v1/models now also reads the
// listed model's "mode" and, for an asr model, reports it as the
// "transcription_streaming" verdict ("yes" for streaming, "no" for offline,
// nothing for any other mode), so the gateway can answer a stream=true
// transcription up front -- streamed or buffered -- instead of discovering a
// refusal from the child. It rides the same sample.CapabilitySourceAudioCppModels
// source, gated on the same gateway-declared "capability_source_audiocpp", and
// is cached with the other verdicts of the same document. PATCH, and the rule
// decides it: agent.Features gains NO entry, and no wire shape changes (an
// open-vocabulary verdict name on an existing source).
//
// 0.9.2 -> 0.10.0 is the single bump for the agent-config-files branch (issue
// #257): a runtime launch spec gains a config_files facet -- named,
// placeholder-expanded text files the agent writes into an agent-owned
// directory before it execs the model process -- plus a ${CONFIG_DIR}
// placeholder in args and env that resolves to that directory, and a
// file-mode upward report now masks each config file's content (keeping its
// name) the way it already masks env values. MINOR, and the rule decides it:
// agent.Features gains "runtime_config_files", the name the gateway/portal
// checks to warn that a connected agent predates the facet (an older agent
// ignores the unknown field and launches the child without the file, which
// cannot be told apart by trying). The agent itself gates nothing on it. The
// same reasoning made 0.7.4 -> 0.8.0 (runtime_ensure) and 0.8.2 -> 0.9.0
// (multipart_proxy) a MINOR.
//
// 0.10.0 -> 0.10.1 is the single bump for the clone-speech-picker branch (issue
// #252): the same audio_cpp probe of /v1/models now also reads the listed
// model's "task" for a speech model and reports it as the "speech_clone"
// verdict ("yes" for a clone model, which needs a reference voice a text chat
// cannot supply, "no" for a plain tts one, nothing for any other task), so the
// portal's chat speech picker can leave out the models it cannot drive. It
// rides the same sample.CapabilitySourceAudioCppModels source, gated on the same
// gateway-declared "capability_source_audiocpp", and is cached with the other
// verdicts of the same document. PATCH, and the rule decides it: agent.Features
// gains NO entry, and no wire shape changes (an open-vocabulary verdict name on
// an existing source), the reasoning of 0.9.1 -> 0.9.2 above.
//
// 0.10.1 -> 0.10.2 is the single bump for the clon-task spelling fix (issue #272
// prerequisite): audio.cpp spells the clone task "clon", not "clone" (its load API
// rejects "clone" and /v1/models reports "clon", verified against v0.9.1), but the
// collector's parser matched "clone", so a clon child fell to the default branch and
// was reported (speech, no) -- refused everywhere -- and its speech_clone verdict
// never fired. Correcting the string to "clon" changes what the agent reports for a
// clon child (now (speech, yes) + (speech_clone, yes)), which the gateway observes, so
// the rule makes it a PATCH: agent.Features gains NO entry and no wire shape changes
// (the same open-vocabulary verdict on the same source, only the task string it keys
// on is corrected).
//
// 0.10.2 -> 0.11.0 is the single bump for the voices-model-cache branch (issue
// #251): the runtime router gains GET /upstream/{model}/v1/audio/voices, a
// read-only, never-start passthrough to a running audio.cpp child's voice
// listing, so the gateway can cache the voices an agent-launched TTS model offers
// (the gateway talks to the router, never to the child). MINOR, and the rule
// decides it: agent.Features gains "runtime_voices", the name the gateway checks,
// fail-closed, before it fetches a child's voices -- an older router never
// serves the route and answers a 404 (runtime.upstream_endpoint_not_allowed from
// 0.7.0 on, runtime.model_not_managed before 0.7.0), so the read cannot succeed
// there. The agent itself gates nothing on it. The same
// reasoning made 0.7.0 (runtime_upstream_props), 0.8.0 (runtime_ensure), 0.9.0
// (multipart_proxy) and 0.10.0 (runtime_config_files) a MINOR.
//
// 0.11.0 -> 0.11.1 is the single bump for the streamed-speech-metering branch
// (issues #253/#263): the same audio_cpp probe of /v1/models now also reads the
// listed model's "mode" for a speech model (task "tts" or "clon", where 0.9.2
// read it for an asr one) and reports it as the "speech_streaming" verdict ("yes"
// for streaming, "no" for offline, nothing for any other mode), so the gateway can
// answer a stream=true speech request up front -- streamed or buffered -- instead
// of discovering a refusal from the child. It rides the same
// sample.CapabilitySourceAudioCppModels source, gated on the same gateway-declared
// "capability_source_audiocpp", and is cached with the other verdicts of the same
// document. PATCH, and the rule decides it: agent.Features gains NO entry, and no
// wire shape changes (an open-vocabulary verdict name on an existing source), the
// reasoning of 0.9.1 -> 0.9.2 above. An older agent never reports the name, which
// the gateway reads as unknown and answers buffered, the correct default.
//
// 0.11.1 -> 0.12.0 is the single bump for the live-transcription branch (issue
// #266, phase 1). The branch adds a full-duplex chunked request body relay in the
// runtime router to a child's streaming endpoint, which the gateway negotiates on
// before it sends a live stream through the router. MINOR, and the rule decides
// it: agent.Features gains "fullduplex_proxy", the name the gateway checks before
// it relies on that relay. The same reasoning made 0.7.0 (runtime_upstream_props)
// through 0.11.0 (runtime_voices) MINOR.
//
// 0.12.0 -> 0.13.0 is the single bump for the speech-language branch. The runtime
// router gains GET /upstream/{model}/v1/models, a read-only, never-start
// passthrough to a running audio.cpp child's model listing that relays the inbound
// query (so ?include_params=true reaches the child), which the gateway reads to
// learn the request params -- notably language -- each model declares. MINOR, and
// the rule decides it: agent.Features gains "runtime_model_params", the name the
// gateway checks, fail-closed, before it pulls that listing through the router --
// an older router answers a 404 (runtime.upstream_endpoint_not_allowed) for the
// route. The agent itself gates nothing on it. This is the ONE bump for the whole
// branch; later commits on it do not bump again.
//
// 0.13.0 -> 0.14.0 is the single bump for the RunSpec RAM-accounting branch. The
// agent now samples the host's available RAM, auto-detects each GPU's VRAM budget
// from the device total, and measures each managed child's resident host RAM (RSS
// off Windows, the private working set on it), reporting it as the runtime
// sample's spec-level ram_measured_mb. MINOR, and the rule decides it:
// agent.Features gains "runtime_ram_measurement", the name the gateway and portal
// read to know a connected agent reports that figure -- an older agent sends none,
// which cannot otherwise be told apart from a spec with no process. The agent
// itself gates nothing on it. This is the ONE bump for the whole branch; later
// commits on it do not bump again.
//
// The same branch's later wire commit -- the runtime-config document gains a
// spec-level ram_mb (runtime.Spec.RAMMB) carrying each spec's host-RAM demand --
// adds "runtime_ram_accounting" to agent.Features with Since 0.14.0 and does NOT
// bump again: a bump is per shipped change, and 0.14.0 had not yet shipped when
// that commit landed, so it rode the same bump.
//
// 0.14.0 -> 0.15.0 is the single bump for the co-residency rework branch. The
// agent now reads each spec's pushed model role (runtime.Spec.Role), keeps a
// model used within the eviction grace window (OP_AGENT_EVICTION_GRACE_SECONDS,
// default 30 s) out of the eviction victim set, and prefers a same-role victim
// over the least-recently-used one. MINOR, and the rule decides it:
// agent.Features gains "runtime_role_eviction", declared for the portal's
// visibility only (it gates nothing; see its comment in features.go). It is also
// a change to how the agent reads its own configuration (a new env setting) and
// to observable runtime behaviour (what an admission may evict). This is the ONE
// bump for the whole branch; later commits on it do not bump again.
//
// 0.15.0 -> 0.16.0 is the single bump for the model-instance autoscaling branch
// (#340). MINOR, and the rule decides it: agent.Features gains
// "runtime_instances". The agent also accepts new spec-level wire fields
// (replicable, min_instances, max_instances), reports new status fields
// (instance, startup_ms) and runs several processes of one spec under the
// instance address "m#k" -- a change to its wire contract and to observable
// runtime behaviour. This is the ONE bump for the whole branch; later commits on
// it do not bump again.
//
// 0.16.0 -> 0.17.0 is the single bump for the live-status row actions branch.
// MINOR, and the rule decides it: agent.Features gains "runtime_stop". The
// router serves a new route, POST /stop/{model}, which drains one instance on
// the operator's request without persisting anything -- a change to the wire
// contract and to observable runtime behaviour. This is the ONE bump for the
// whole branch; later commits on it do not bump again.
//
// 0.17.0 -> 0.18.0 is the single bump for the llama.cpp RPC cluster mode branch.
// MINOR, and the rule decides it: the agent accepts new spec-level wire fields
// (kind, device_backend, cluster, rpc) and honours them only while the gateway
// declares rpc_cluster, runs rpc-server members and cluster heads, reports new
// status fields (kind, rpc, cluster, admission_blocked_by, last_error.code),
// serves new router routes (/rpc/...) and gains an agent.Features entry. This is
// the ONE bump for the whole branch; later commits on it do not bump again.
//
// 0.18.0 -> 0.18.1 is the single bump for the RPC cluster follow-up branch.
// PATCH: no agent.Features entry changes (rpc_cluster keeps Since 0.18.0), but
// what an operator and the gateway observe does -- an unreachable member's
// exit is classified before the device error it causes
// (runtime.cluster_member_unreachable, non-terminal, instead of a terminal
// device_backend_mismatch), and a member's reported command carries the
// arguments and environment the agent adds.
//
// 0.18.1 -> 0.18.2 is the single bump for the vLLM Semantic Router worker
// (#373 Phase 3). PATCH: no agent.Features entry changes, but a vllm_sr child's
// context size is read from data[].limits.max_input_tokens, its
// vllm_srun_queue_depth gauge feeds queue_depth, its /v1/models api_version
// rides the runtime sample as runtime_api_version, and the /props capability
// probe is skipped for it.
//
// 0.18.2 -> 0.19.0 is the single bump for the WSL2 execution mode (#381).
// MINOR: agent.Features gains the runtime_exec_wsl entry, and a spec's
// execution block (mode "wsl", a distro) is parsed, validated and launch-
// affecting. This is the ONE bump for the whole branch; later commits on it do
// not bump again.
//
// 0.19.0 -> 0.19.1 is the single bump for the unified binary allowlist: a WSL
// binary or directory is a wsl://<distro>/<path> entry of
// runtime_allowed_binaries / runtime_allowed_dirs, and the three
// runtime_wsl_allowed_* settings are gone. PATCH: no agent.Features entry
// changes (runtime_exec_wsl keeps Since 0.19.0).
//
// 0.19.1 -> 0.19.2 is the single bump for the sglang and sglang_omni runtime
// spec types (#395). PATCH: no agent.Features entry changes, but a sglang
// child's sglang:num_queue_reqs / sglang:num_running_reqs gauges (the largest
// series of each dp_rank group, summed over the groups) feed queue_depth and
// active, its context size is read from /v1/models data[].max_model_len (else the
// best-effort scan), and the /props capability probe is skipped for both types.
//
// 0.19.2 -> 0.20.0 is the single bump for the /v1/realtime WebSocket relay
// (#395 Phase 3). MINOR: agent.Features gains the realtime_proxy entry, and the
// runtime router serves a new route, GET /realtime/{model}, which relays a
// WebSocket to a managed child's /v1/realtime and holds the spec admitted for
// the session. This is the ONE bump for the whole branch; later commits on it
// do not bump again.
//
// 0.20.1 -> 0.21.0 is the single bump for Strata support (#424). MINOR:
// agent.Features gains the runtime_gpu_main_last entry (the
// ${HOST_GPU_IDS_MAIN_LAST} placeholder) and the runtime_process_tree_job
// entry (process-tree job supervision). This is the ONE bump for the whole
// branch; later commits on it do not bump again.
//
// 0.21.0 -> 0.21.1 is a PATCH: the AMD Linux VRAM telemetry fix (#432) reads
// rocm-smi 4.x output and adds a KFD per-process VRAM measurer. Hardware
// capability, not a negotiated feature, so no agent.Features entry.
//
// 0.21.1 -> 0.22.0 is the single bump for the VM CPU power share. MINOR: a new
// `server-agent hostpower` mode runs on a Proxmox VE host and publishes a
// per-VM synthetic RAPL tree attributed by CPU time, and the agent gains the
// powercap_root option (OP_AGENT_POWERCAP_ROOT / -powercap-root) so the
// existing RAPL collector can read that tree mounted into a Linux guest. This
// is the ONE bump for the whole branch; later commits on it do not bump again.
//
// 0.22.0 -> 0.23.0 is the single bump for the hostpower transports. MINOR: the
// hostpower service gains a colon-free Windows virtiofs tree
// (<vmid>/windows/intel-rapl_0), an optional HTTP endpoint (-listen, -auth,
// -tokens) that identifies a VM by the bridge port its connection entered (MAC
// mode) or by a per-VM token (token mode), and a `hostpower token` subcommand;
// the agent gains the hostpower_url and hostpower_token options, a hostpower
// HTTP power collector between the native and LHM collectors, and reads
// powercap_root on Windows. This is the ONE bump for the whole branch; later
// commits on it do not bump again.
//
// 0.23.0 -> 0.24.0 is the single bump for the privileged helper. MINOR: a new
// `server-agent helper` mode runs as root and serves the RAPL counters and
// SMBIOS memory modules over a peer-checked Unix socket, and the agent gains
// the helper_socket option so an unprivileged Linux agent reads CPU/system
// watts and memory modules from it. No wire change: the samples and system
// reports keep their shape, so no agent.Features entry. This is the ONE bump
// for the whole branch; later commits on it do not bump again.
//
// 0.24.0 -> 0.25.0 is the single bump for hostpower TLS. MINOR: the hostpower
// service gains -tls, -tls-cert and -tls-key (TLS 1.3 with a self-generated or
// operator-provided certificate) and a `hostpower tls fingerprint` subcommand;
// the agent gains the hostpower_tls_fingerprint option, which pins the
// hostpower endpoint's certificate by SHA-256. No wire change, so no
// agent.Features entry. This is the ONE bump for the whole branch; later
// commits on it do not bump again.
//
// 0.25.0 -> 0.25.1 is the single bump for the agent key and the LAN
// interfaces. PATCH: the agent gains the agent_key option (OP_AGENT_AGENT_KEY),
// seals each spec's api_token in its runtime-config disk cache with a subkey
// of it (closes #61), and reports its LAN interface candidates on the
// telemetry sample (`interfaces`, keyed ids with a key, name ids without).
// The gateway reads the new sample field when present and an old agent simply
// sends none, so nothing is negotiated and no agent.Features entry is added.
// This is the ONE bump for the whole branch; later commits on it do not bump
// again.
//
// 0.25.1 -> 0.25.2 is the single bump for the RPC protocol probe. PATCH: the
// agent starts each native ggml-rpc-server once on a loopback port with
// `-d CPU`, reads its protocol version from the startup banner and reports it
// as `rpc_protocol` on the binaries[] entries of the rpc_server and the
// llama_server in its directory (#441). The gateway reads the field when
// present and an old agent simply sends none, so nothing is negotiated and no
// agent.Features entry is added. This is the ONE bump for the whole branch;
// later commits on it do not bump again.
//
// 0.25.2 -> 0.26.0 is the single bump for runtime log files. MINOR:
// agent.Features gains runtime_log_files. The agent tails a spec's declared
// log_files (a ${CONFIG_DIR} file or one under the agent-local
// runtime_allowed_log_dirs, behind a path policy) into a live-log stream of
// their own per file, masks the generation's own resolved secrets in every
// stream, process output included, and adds log_file_tails to a failed
// generation's last_error (#430). The gateway reads the new fields when present
// and an old agent simply sends none. This is the ONE bump for the whole
// branch; later commits on it do not bump again.
//
// 0.26.0 -> 0.26.1 is the single bump for the rpc_cluster flip under an
// unchanged ETag. PATCH: the manager's same-ETag short circuit now also
// compares the set of spec IDs, so a change of the gateway's rpc_cluster
// declaration starts or drains rpc_server members and cluster heads at once
// (in file mode it waited for the document's next etag), and a drain while
// runtime_manager is inactive restarts the once-per-transition Warn for
// withheld cluster specs. No agent.Features entry is added.
//
// 0.26.1 -> 0.27.0 is the single bump for mixed NVIDIA+AMD hosts. MINOR: the
// agent reports a `vendor` (nvidia, amd, apple) on every GPU it describes --
// telemetry, hardware report and runtime GPU samples -- plus the optional
// hardware fields vram_measurable, vulkan_ordinal and vulkan_device_count, so
// GPU indices that collide across vendors can be told apart (#434). The branch
// adds the feature flags gpu_vendor_identity and rpc_cluster_same_host, both
// with Since 0.27.0. The gateway reads the new fields when present and an old
// agent simply sends none. This is the ONE bump for the whole branch; later
// commits on it do not bump again.
//
// 0.27.0 -> 0.27.1 is the single bump for the GPU inventory boot race. PATCH:
// a GPU collector that fails during the hardware inventory is now logged, and
// when telemetry sees GPUs (by vendor and index) the cached inventory lacks,
// the agent re-collects the inventory and re-sends the system report (at most
// gpuInventoryRetryMax times, one per gpuInventoryRetryInterval) instead of
// leaving the report GPU-less until a restart. No agent.Features entry is
// added.
//
// 0.27.1 -> 0.28.0 is the single bump for the storage-server work. MINOR: the
// agent gains the optional settings storage_binaries_dir, storage_models_dir,
// install_binaries_dir and install_models_dir (absolute paths, file or
// environment only) and, when any is set, reports `disks` on every sample --
// per volume its mount point or drive, the directory kinds on it, total and
// free bytes and cumulative read/write byte counters -- declared as the
// feature flag disk_telemetry (Since 0.28.0). The directory paths never leave
// the host and nothing is read or written there yet. This is the ONE bump for
// the whole branch; later commits on it do not bump again.
//
// 0.28.0 -> 0.29.0 is the single bump for installable packages. MINOR: a
// binary package may carry an op-package.json descriptor (platform, entry
// points, an optional install script); the agent runs the script at the
// final path under the agent-local install_allow_scripts opt-in
// (install_script_timeout bounds it), seals and snapshots the tree into the
// install ledger and reports `scripting`, a script log and the snapshot
// digest. It declares install_scripts (Since 0.29.0) and reports the host's
// platform and the effective opt-in in Sample.Install. A Windows agent gains
// WSL install targets (install_wsl_roots, install_wsl_helpers, through the
// install helper in each distro), declared as install_wsl_targets (Since
// 0.29.0) and listed in Sample.Install.Targets beside the native target.
// This is the ONE bump for the whole branch; later commits on it do not bump
// again.
//
// 0.29.0 -> 0.30.0 is the single bump for the storage mirror. MINOR: the
// agent gains the optional settings mirror_dir, mirror_allow_internet,
// mirror_max_bytes and mirror_tool_uv (a storage server's mirror) and
// mirror_client, mirror_client_port (an AI server's forwarder), file or
// environment only; the transfer document gains storage.mirror and a
// top-level mirror section, the report a mirror part. It declares
// mirror_serve and mirror_client (Since 0.30.0) -- each only while its role
// is configured -- reports Sample.Mirror and Sample.MirrorClient, and the
// disk telemetry kind storage_mirror. This is the ONE bump for the whole
// branch; later commits on it do not bump again.
//
// 0.30.0 -> 0.31.0 is the single bump for storage mirror phase 2 (the
// huggingface and files source types, integrity checks for git blobs and
// unverified files).
//
// 0.31.0 -> 0.32.0 is the single bump for storage mirror phase 3 (the apt
// and oci source types; the optional settings mirror_tool_apt_get and
// mirror_client_oci_base_port, file or environment only; the feature
// mirror_oci_ports; the mirror-setup flags apt, oci and docker).
//
// 0.32.0 -> 0.32.1 is the single bump for the mirror-setup setup status
// fixes. PATCH: mirror-setup refuses a daemon.json that is no longer a plain
// JSON object before its restore changes any file (it used to fail only
// after the apt twin, the system files and the /etc/environment block were
// gone); every state written while a run is under way (restore's journal
// before its first change, apply's journal writes) and the state of a run
// that failed carries "incomplete", which the setup status reports as
// outdated instead of current; and a daemon.json left unchanged (abandoned
// because it changed during the edit, not a JSON object, no /etc/docker)
// records neither the --docker source nor the container access its
// insecure-registries entries were for; a missing /etc/docker is created
// (recorded in created_dirs) when docker0 shows Docker is installed and it
// is not the snap package, so such a host converges. This is the ONE bump
// for the branch. No agent.Features entry is added.
const Version = "0.32.1"

// collectTimeout bounds each individual collector invocation so a wedged
// external CLI (nvidia-smi/rocm-smi/ioreg) cannot block the single-goroutine
// loop indefinitely. It is comfortably above a healthy collect (tens of ms) and
// well below "forever"; a hung collector is cancelled and the loop advances.
const collectTimeout = 2 * time.Second

// poster is the minimal telemetry sink the loop needs; *client.Client satisfies
// it and tests inject a fake.
type poster interface {
	Post(context.Context, *sample.Sample) error
}

// reporter is the one-time static-hardware-inventory sink. Both *client.Client and
// *client.WSSender satisfy it (the same object the poster interface refers to), so
// New derives it from the poster via a type assertion.
type reporter interface {
	PostSystemReport(ctx context.Context, r *sample.SystemReport) error
}

// certSyncer is the Phase 2 certificate-distribution contract Agent needs;
// *certinstall.Installer satisfies it. It is an interface (not the concrete
// type) so a nil value is a well-typed, panic-free no-op -- every call site
// that reads a.certSync guards it with a plain "!= nil" check -- and so tests
// can inject a fake that counts Sync calls instead of a real installer talking
// HTTP to a gateway.
type certSyncer interface {
	Sync(ctx context.Context) (certinstall.Report, bool, error)
	Report() certinstall.Report
}

// certWaker is the optional interface a poster may additionally implement to
// signal "check for a new certificate now": a cert_update doorbell arriving
// over the WebSocket transport, or the connection being (re)established. Only
// *client.WSSender implements it today -- the POST transport has no server->
// agent channel at all, so certificate sync there relies solely on
// newCertTicker's periodic cadence. New derives it via a type assertion,
// mirroring how reporter is derived from the same poster value.
type certWaker interface {
	CertUpdates() <-chan struct{}
}

type trustSyncer interface {
	Refresh(context.Context) error
	DurableFingerprints() []string
}

type trustWaker interface {
	TrustUpdates() <-chan struct{}
}

// certProxyDriver is the optional cert_mode=proxy hook set: on each
// certificate-poll tick the agent refreshes its TLS-proxy routes from the
// gateway (SyncRoutes) and, after the installer reports a real leaf install,
// hot-swaps that leaf into the running proxy listeners (ReloadCert). Status
// (Certificates P4 Task 4) reports the observed state of those routes for the
// outgoing telemetry sample. *proxy.Driver satisfies it. It is an interface
// (not the concrete type) so a nil value is a well-typed no-op and tests can
// inject a counting fake; main.go constructs a real driver ONLY for
// cert_mode=proxy, so off/files leave it nil (and collectOnce's nil check
// below is what keeps ProxyRoutes absent from those agents' samples).
type certProxyDriver interface {
	SyncRoutes(ctx context.Context)
	ReloadCert()
	Status() []proxy.RouteStatus
}

// runtimeDriver is the optional agent-managed model runtime hook set,
// symmetric with certProxyDriver above: *runtimectl.Driver satisfies it.
// Sync fetches/reconciles the desired runtime-config document (see
// runtimectl.Driver.Sync's own doc for the exact three-step contract);
// Status reports the live per-spec state for the outgoing telemetry
// sample. It is an interface (not the concrete type) so a nil value is a
// well-typed no-op -- every call site below guards it with a plain
// "!= nil" check -- and so tests can inject a counting fake instead of a
// real process-supervision stack.
//
// Fix round 1, I3: main.go now constructs the driver UNCONDITIONALLY
// (never gated on a one-shot startup features probe, which used to freeze
// "inactive" for the whole process on any transient failure at boot).
// Active reports the driver's OWN current feature-negotiation outcome
// (its Sync's own step 1, re-checked on every call) -- collectOnce below
// gates the Runtimes/LoadedModels override on Active(), NOT merely on this
// interface being non-nil, precisely because "a driver exists" no longer
// implies "this agent's runtime feature is doing anything right now". A
// nil runtimeDriver (still possible: a test, or a hypothetical build that
// never wires one at all) is the only remaining case that keeps a legacy
// agent's telemetry sample byte-identical purely by construction (no
// "runtimes" key at all, see collectOnce below); an inactive-but-non-nil
// driver reaches the identical byte-neutral outcome via the Active() gate
// instead.
type runtimeDriver interface {
	Sync(ctx context.Context, pushed json.RawMessage)
	Status() []runtimectl.Status
	Active() bool
}

// hostInfoSink receives the freshest hardware figures from the collect loop:
// *runtimectl.Manager satisfies it. Admission runs on the manager's owner
// goroutine and must decide on cached numbers (it may not poll hardware or
// shell out), so the collect loop -- which already gathers the device totals
// and the available RAM every cycle -- PUSHES them here once per cycle.
//
// It is a separate, optional hook rather than a fourth runtimeDriver method on
// purpose: runtimeDriver is the Driver's surface and the Driver does not own
// the Manager, and a nil sink (every test, any build that never wires the
// runtime) simply means nothing is published. main.go assigns only a
// proven-non-nil *runtimectl.Manager, never a possibly-nil pointer, so a nil
// check here is a real nil check (the typed-nil-interface trap Deps documents).
type hostInfoSink interface {
	SetHostInfo(runtimectl.HostInfo)
}

// runtimeReportResender is the optional interface a runtimeDriver may
// additionally implement to accept a periodic, unconditional resend of its
// file-mode report (fix round 1, I5): design spec §10.2 requires this as a
// POST-transport backstop (the WS transport already gets it for free on
// every reconnect via WSSender's own cached-frame resend). Rather than
// teaching this package or the driver which transport is in use, Run
// piggybacks the call on the EXISTING system-report ticker cadence --
// exactly the same transport-agnostic mechanism the system report itself
// already relies on. *runtimectl.Driver implements it; a fake that omits
// it (or a nil runtimeDriver) simply never gets this call.
type runtimeReportResender interface {
	ResendReport(ctx context.Context)
}

// runtimeConfigAcknowledger is the optional interface a runtimeDriver may
// additionally implement to report WHICH gateway runtime-config document it
// has applied, for the telemetry sample's top-level
// runtime_config_applied_etag (see sample.Sample.RuntimeConfigAppliedETag
// for what the value does and does not promise). *runtimectl.Driver
// implements it; a fake that omits it -- or a nil runtimeDriver -- simply
// never contributes the field, and the sample keeps the pre-feature
// shape.
//
// OPTIONAL rather than a fourth method on runtimeDriver, following
// runtimeReportResender exactly: the required trio (Sync/Status/Active) is
// what a driver must do for the feature to function at all, while this is
// a report ABOUT that work, useful to one gateway-side consumer. Keeping it
// optional also keeps the interface honest about what a caller may assume.
type runtimeConfigAcknowledger interface {
	AppliedConfigETag() string
}

// runtimeWaker is the optional interface a poster may additionally
// implement to signal "a new runtime-config document is available now":
// a WS-pushed runtime_config frame, or this connection being (re)established
// (a nil payload in that case -- "resync over HTTP", see
// client.WSSender.RuntimeUpdates' own doc). Only *client.WSSender
// implements it today, mirroring certWaker/trustWaker exactly -- the POST
// transport has no server->agent channel at all, so runtime-config
// reconciliation there relies solely on newRuntimeTicker's periodic
// cadence. NewFromDeps derives it via a type assertion on d.Poster, exactly
// like certWaker/trustWaker.
type runtimeWaker interface {
	RuntimeUpdates() <-chan json.RawMessage
}

// runtimeTransitionsWaker is the optional interface a runtimeDriver may
// additionally implement to expose an immediate-resample doorbell: a spec
// state transition, or a row leaving the runtime status (a retired burst
// instance, a removed spec) (design spec §7: "reverse direction latency" -- a
// portal click should feel like network latency, not the next 1s telemetry
// tick... let alone the 60s runtime-config poll). *runtimectl.Driver
// implements it (delegating to its Manager's own Transitions() channel).
// NewFromDeps derives it via a type assertion on d.RuntimeDriver, mirroring
// how certWaker/trustWaker are derived from d.Poster.
type runtimeTransitionsWaker interface {
	Transitions() <-chan struct{}
}

// hardwareVulkanProbe overrides the hardware inventory's vulkaninfo probe
// (nil = the real one); tests set it so no test runs the host's vulkaninfo.
var hardwareVulkanProbe func(context.Context) ([]collector.VulkanDevice, bool)

// runtimeLogWaker is the optional interface a poster may additionally
// implement to deliver the gateway's runtime_log_config command (T3): the
// full set of spec IDs whose managed-process output the gateway currently
// wants streamed. Only *client.WSSender implements it, and that is the whole
// story for log streaming under the POST transport: with no server->agent
// direction there is no way to ask for a stream, so a POST-transport agent
// never streams and the portal says so rather than showing an empty window.
type runtimeLogWaker interface {
	LogWatchUpdates() <-chan json.RawMessage
}

// runtimeLogPoster is the optional interface a poster may additionally
// implement to carry one runtime_log frame upward. Deliberately separate from
// `reporter` so a poster can support the state reports without also
// supporting live log frames.
type runtimeLogPoster interface {
	PostRuntimeLog(ctx context.Context, raw json.RawMessage) error
}

// runtimeLogPort is the optional interface a runtimeDriver may additionally
// implement to accept the watch command and hand back the frames queued since
// the last flush. *runtimectl.Driver implements it; a fake that omits it (or a
// nil runtimeDriver) simply never gets these calls, and the log-flush ticker
// below is never even created.
type runtimeLogPort interface {
	SetLogWatch(raw json.RawMessage)
	DrainLogFrames() []json.RawMessage
}

// transferDriver is the optional storage-transfer hook: *transfer.Driver
// satisfies it. Sync reconciles the transfer document (a pushed payload, or nil
// to fetch over HTTP); Report returns the merged upward report, false when it
// is empty. A nil Deps.Transfers leaves Run exactly as it was: no poll, no
// report ticker, no wake.
type transferDriver interface {
	Sync(ctx context.Context, pushed json.RawMessage)
	Report() (json.RawMessage, bool)
}

// storageHook is the optional storage-server role: its capabilities and live
// state travel on every sample, its package inventory as a delta (the
// binaryInventory.pending contract). *storage.Server satisfies it.
type storageHook interface {
	Caps() *sample.StorageCaps
	PendingInventory() (*[]sample.StoragePackageInventory, func())
	ResendInventory()
}

// installHook is the optional copy-target role: its capabilities travel on
// every sample, its installed-package inventory as a delta (the binaries
// convention: nil = unchanged, [] = none). *install.Installer satisfies it.
type installHook interface {
	Caps() *sample.InstallCaps
	PendingInstalledPackages() (*[]sample.InstalledPackage, func())
	ResendInstalledPackages()
}

// mirrorHook is the optional mirror: the storage-side serving capabilities
// and the AI-side client capabilities, each nil while its role is absent.
// Sample.Mirror and Sample.MirrorClient travel only while their role is also
// configured (config.MirrorConfigured, config.MirrorClientEnabled).
type mirrorHook interface {
	MirrorCaps() *sample.MirrorCaps
	MirrorClientCaps() *sample.MirrorClientCaps
}

// transferWaker is the optional interface a poster may implement to deliver
// the transfer document's doorbell: a pushed transfer_config document or a nil
// payload on every (re)connect. Only *client.WSSender implements it.
type transferWaker interface {
	TransferUpdates() <-chan json.RawMessage
}

// transferReportPoster is the optional interface a poster may implement to
// carry the transfer report upward: *client.WSSender (a frame) and
// *client.Client (POST /api/agent/v1/transfer-report) both do.
type transferReportPoster interface {
	PostTransferReport(ctx context.Context, raw json.RawMessage) error
}

// gatewayFeatureSource is the gateway's declared feature set, as
// runtimectl.FeaturesClient serves it (Fetch returns the last known-good set
// on a transient failure, and an empty set for a gateway that predates the
// endpoint).
type gatewayFeatureSource interface {
	Fetch(ctx context.Context) ([]string, error)
}

// gatewayFeatureCapabilitySourceSdcpp is the gateway-declared feature that
// says the gateway's capability ingest accepts the sdcpp_capabilities
// source (the gateway's capabilitySourceSdcppFeature). The agent sends that
// source only when the gateway declares it: a gateway that knows the
// stable_diffusion_cpp spec type but not the source would otherwise drop the
// capability rows of every sample from such a child, with a warning each
// time.
const gatewayFeatureCapabilitySourceSdcpp = "capability_source_sdcpp"

// gatewayFeatureCapabilitySourceAudioCpp is the gateway-declared feature that
// says the gateway's capability ingest accepts the audiocpp_models source (the
// gateway's capabilitySourceAudioCppFeature). The agent sends that source only
// when the gateway declares it: a gateway that knows the audio_cpp spec type
// but not the source would otherwise drop the capability rows of every sample
// from such a child, with a warning each time.
const gatewayFeatureCapabilitySourceAudioCpp = "capability_source_audiocpp"

// gatewayFeatureRecheckInterval is how long gatewayDeclares answers from the
// feature set it last fetched before it asks the gateway again. Every
// stable_diffusion_cpp and audio_cpp child in every collect cycle shares that
// one answer, so the question costs at most one conditional GET per interval
// per agent, however many such children run, instead of one per child per
// collect cycle (1s by default). The runtime driver reads the same endpoint
// for runtime_manager at least every runtimePollInterval (60s), and sooner on
// a wake. 30s is half that backstop: it adds at most two requests a minute per
// agent, and a gateway upgrade or rollback reaches the capability probe on
// the first collect cycle at least 30s after the agent last asked, so within
// about 30s of the gateway serving it.
const gatewayFeatureRecheckInterval = 30 * time.Second

// gatewayFeatureMemo is one answer to "which features does the gateway
// declare": the names, when they were fetched, and whether a fetch has
// happened at all (the zero value has not).
type gatewayFeatureMemo struct {
	names     []string
	fetchedAt time.Time
	fetched   bool
}

var trustRefreshInterval = 15 * time.Minute

// runtimePollInterval is the periodic backstop cadence for the runtime
// driver's Sync (analogous to certPollInterval, but a single fixed const
// rather than a transport-dependent choice): the WS wake/reconnect and the
// Transitions() doorbell already cover the common cases promptly, so this
// is purely a safety net against a missed wake -- no test needs to shrink
// it (every runtime-driver test in this package drives Sync directly via
// the wake/transitions channels or a direct triggerRuntimeSync call, never
// by waiting out this ticker), so unlike this file's other timing knobs it
// stays a plain const.
const runtimePollInterval = 60 * time.Second

// transferPollInterval is the transfer document's periodic backstop, the same
// cadence and reasoning as runtimePollInterval.
const transferPollInterval = 60 * time.Second

// transferReportInterval is how often Run posts the transfer report while it is
// non-empty. It is a var so a test can shrink it. The report is re-sent whole
// every tick (terminal outcomes included, until the job leaves the document),
// which is what repairs a dropped frame or a reconnect without any resend
// bookkeeping.
var transferReportInterval = time.Second

// runtimeLogFlushInterval is how often Run drains whatever managed-process
// output has been queued for the specs someone is watching, and writes one
// frame per spec.
//
// It is a var so a test can shrink it, and it is the feature's RATE LIMIT as
// much as its latency budget. Batching over a window is what keeps a chatty
// model server from turning into a frame per line on the single WebSocket
// that telemetry also uses. What one window can actually produce, stated as
// internal/runtime's Drain enforces it rather than as it was once claimed here:
// at most ONE frame per watched spec, carrying at most logDrainBudget bytes of
// live output across all of them, plus at most ONE history-replay chunk
// fleet-wide -- each frame itself bounded by maxLogBatchBytes, which is derived
// from the gateway's read limit rather than from the retention setting. 250 ms
// is below the threshold at which a human reading a scrolling log perceives lag,
// and four wakeups a second on a loop that already samples once a second is not
// a cost worth optimizing.
var runtimeLogFlushInterval = 250 * time.Millisecond

// certPollIntervalWS/POST are the AUTOMATIC certificate-poll cadences (used
// when cfg.CertPollInterval == 0) selected by transport. WebSocket already
// gets a push (a cert_update doorbell) plus a wake on every (re)connect, so its
// periodic poll is only a distant backstop; POST has neither of those signals,
// so it must poll far more often to keep "installed" from lagging an issued
// certificate for long. An explicitly configured positive CertPollInterval
// (already floored at 1m by config.Load) always overrides both.
const (
	certPollIntervalWS   = 6 * time.Hour
	certPollIntervalPOST = 15 * time.Minute
)

// certPollInterval resolves cfg's certificate-poll cadence: an explicit,
// already-validated positive value wins outright; otherwise (0 = automatic)
// the concrete duration is chosen by cfg.Transport per the constants above.
func certPollInterval(cfg config.Config) time.Duration {
	if cfg.CertPollInterval > 0 {
		return cfg.CertPollInterval
	}
	if cfg.Transport == config.TransportWebSocket {
		return certPollIntervalWS
	}
	return certPollIntervalPOST
}

// certModeOff reports whether certificate distribution is disabled for this
// agent. Config.Load always normalizes an empty CertMode to config.CertModeOff
// before Agent ever sees it, but a config.Config built directly (every
// existing test in this package and the wider module) leaves CertMode at its
// Go zero value (""); treating "" the same as the explicit "off" constant
// keeps the ticker/fetch gate correct in both cases without requiring every
// test fixture to spell out CertMode.
func (a *Agent) certModeOff() bool {
	return a.cfg.CertMode == "" || a.cfg.CertMode == config.CertModeOff
}

// defaultSystemReportInterval is a safety fallback for a directly-constructed Agent
// whose cfg did not set SystemReportInterval (config.Load always sets a positive
// value). Keep in sync with config.defaultSystemReportInterval.
const defaultSystemReportInterval = 30 * time.Minute

// wattsLog renders a nullable watt pointer for a log attribute: the value, or
// "none" when unavailable this cycle (a *float64 would otherwise log as a pointer).
func wattsLog(v *float64) any {
	if v == nil {
		return "none"
	}
	return *v
}

// tempLog renders a nullable Celsius pointer for a log attribute. Celsius and
// watts render identically (the value, or "none" when unavailable), so this
// delegates to wattsLog rather than keeping a byte-identical copy; the two
// names stay separate so each call site documents its own unit.
func tempLog(v *float64) any {
	return wattsLog(v)
}

// hardwareCollectBudget bounds the whole one-shot hardware collection (its sub-
// sources are individually bounded inside collector.CollectHardware).
const hardwareCollectBudget = 15 * time.Second

// defaultMemoryRetryInterval is how often Run retries the helper's memory
// modules after the startup inventory came without them (the helper may start
// seconds after the agent). Far below the 30 min system-report cadence on
// purpose: that one would leave the inventory incomplete for half an hour.
const defaultMemoryRetryInterval = 30 * time.Second

// memoryRetryTimeout bounds one retried helper fetch. It runs on Run's
// goroutine, so a wedged helper delays telemetry by at most this much.
const memoryRetryTimeout = 2 * time.Second

// memoryRetryInterval is defaultMemoryRetryInterval; a variable so tests need
// no real 30 s waits.
var memoryRetryInterval = defaultMemoryRetryInterval

// defaultGPUInventoryRetryInterval spaces the hardware inventory re-collects
// Run makes while telemetry sees GPUs the cached inventory lacks (amdgpu, for
// one, can finish initializing its cards seconds after the agent collected
// its startup inventory). Telemetry notices every second; a full inventory
// collect is far heavier than a sample, so not more often than this.
const defaultGPUInventoryRetryInterval = 10 * time.Second

// gpuInventoryRetryMax bounds those re-collects over the agent's lifetime: a
// GPU that telemetry reports but the inventory collect never does (both read
// the same collector, so this needs a persistently failing inventory call)
// costs at most this many collects, then one warning.
const gpuInventoryRetryMax = 6

// gpuInventoryRetryInterval is defaultGPUInventoryRetryInterval; a variable
// so tests need no real 10 s waits.
var gpuInventoryRetryInterval = defaultGPUInventoryRetryInterval

// helperMemoryModulesNeeded decides whether Run retries the helper fetch; a
// variable so tests can drive the retry on a host that is not unprivileged
// Linux.
var helperMemoryModulesNeeded = collector.HelperMemoryModulesNeeded

// Agent composes the host + GPU collectors, an optional scraper, and a poster
// into a periodic telemetry loop.
type Agent struct {
	cfg     config.Config
	host    collector.HostCollector
	gpus    []collector.GPUCollector
	scraper collector.Scraper
	loaded  collector.LoadedModelLister
	power   collector.PowerCollector
	temp    collector.TempCollector
	disks   collector.DiskCollector
	poster  poster
	report  reporter
	hw      *sample.SystemReport
	// hwOpts carries the settings the hardware inventory depends on.
	hwOpts collector.HardwareOptions
	// vulkan is the Vulkan mapping from the hardware inventory (seedHostInfo);
	// every pushHostInfo carries it. SetHostInfo deep-copies it.
	vulkan runtimectl.VulkanMap
	// fetchMemoryModules asks the privileged helper for the memory modules;
	// nil without a helper socket. Run uses it to fill a.hw when the helper
	// was not ready at startup. a.hw is touched only on Run's goroutine, so
	// the retry runs there too.
	fetchMemoryModules func(context.Context) ([]sample.MemoryModule, error)
	// telemetryGPUs are the GPUs (vendor+index) the last collectOnce saw;
	// refreshInventoryForMissingGPUs compares them with a.hw. Run's
	// goroutine only, like a.hw.
	telemetryGPUs []runtimectl.GPUKey
	// gpuRetries / gpuRetryLast / gpuRetryGaveUp are that re-collect's
	// lifetime budget, rate limit, and one-time give-up warning.
	gpuRetries     int
	gpuRetryLast   time.Time
	gpuRetryGaveUp bool

	// certSync is the Phase 2 certificate installer/syncer; nil when the
	// caller has none to offer (every pre-Phase-2 test construction in this
	// module), in which case certificate distribution is a complete no-op:
	// no ticker, no wake handling, no fields set on the outgoing Sample.
	certSync certSyncer
	// certWake is the optional wake channel derived from the poster (see
	// certWaker); nil when the poster does not support it (the POST
	// transport, or a test poster). A nil channel in a select case simply
	// never becomes ready -- Run's hot loop needs no conditional branch for
	// this case being disabled.
	certWake <-chan struct{}
	// certSyncing serializes certificate syncs: the periodic ticker and the
	// wake channel can fire arbitrarily close together, and this
	// CompareAndSwap guarantees at most one syncCert goroutine runs at a
	// time, coalescing any signal that arrives while one is already in
	// flight into a no-op (the in-flight sync will simply be re-triggered by
	// the next tick/wake once it finishes).
	certSyncing atomic.Bool
	// certReportMu guards certReport, the last certinstall.Report produced by
	// either seedCertReport (a synchronous, network-free disk read at
	// startup) or syncCert (after a background sync completes).
	// collectOnce reads it under the lock to populate the outgoing Sample's
	// four cert_* fields; this is the ONLY channel between the background
	// sync goroutine and the telemetry loop, so a sync running for a long
	// time (a slow or stuck gateway) never blocks a single sample from being
	// built and pushed.
	certReportMu sync.Mutex
	certReport   certinstall.Report

	trustSync    trustSyncer
	trustWake    <-chan struct{}
	trustSyncing atomic.Bool

	// proxy drives the agent-side TLS reverse proxy when cert_mode=proxy; nil
	// (off/files, and every pre-existing test) disables it entirely. It is
	// exercised only from syncCert, which already runs single-flight on the
	// certificate-poll cadence, so no extra synchronization is needed here (the
	// proxy.Manager it wraps is itself concurrency-safe regardless).
	proxy certProxyDriver

	// certReloaders are Deps.CertReloaders, run from syncCert on a changed
	// install.
	certReloaders []func()

	// runtimeDriver is the optional agent-managed model runtime hook set;
	// nil (main.go's default, and every pre-Task-18 test construction)
	// disables the feature entirely -- no ticker, no wake handling, no
	// "runtimes" field on the outgoing Sample, no LoadedModels override.
	// See the runtimeDriver interface doc above for the exact contract.
	runtimeDriver runtimeDriver
	// hostInfo is the optional receiver of each cycle's device totals and
	// available RAM (see hostInfoSink); nil = nothing is published.
	hostInfo hostInfoSink
	// gpuTotalsMB is the last-known total memory per GPU (MB), keyed by vendor
	// and index: on a mixed host NVIDIA 0 and AMD 0 are two cards. It is
	// seeded from the hardware inventory at the top of Run (seedHostInfo) and
	// refreshed by publishHostInfo, and is touched only from Run's own
	// goroutine (collectOnce runs there) -- the same access pattern as
	// runtimeCapabilityCache, so no mutex. It is carried across cycles because
	// a device's total is static hardware: one cycle whose GPU collector failed
	// must not erase it (see publishHostInfo). nil until the first GPU total is
	// seen.
	gpuTotalsMB map[runtimectl.GPUKey]int
	// runtimeWake is the optional wake channel derived from the poster (see
	// runtimeWaker); nil when the poster does not support it (the POST
	// transport, or a test poster). A nil channel in a select case simply
	// never becomes ready, mirroring certWake/trustWake exactly.
	runtimeWake <-chan json.RawMessage
	// runtimeTransitions is the optional immediate-resample doorbell derived
	// from runtimeDriver (see runtimeTransitionsWaker); nil when there is no
	// driver, or the driver does not implement it.
	runtimeTransitions <-chan struct{}
	// runtimeSync serializes runtime-config syncs and owes one more sync to
	// a wake that arrives during one: the periodic ticker, the wake channel
	// and the startup call can all fire arbitrarily close together. See
	// runtimeSyncState and triggerRuntimeSync.
	runtimeSync runtimeSyncState
	// transfers is the optional storage-transfer driver; nil = feature absent.
	// transferWake and transferPoster are derived from the poster (nil when it
	// does not support them), and transferSync is the single-flight state of
	// triggerTransferSync, the same type and rules as runtimeSync.
	transfers      transferDriver
	storage        storageHook
	install        installHook
	mirror         mirrorHook
	transferWake   <-chan json.RawMessage
	transferPoster transferReportPoster
	transferSync   runtimeSyncState
	// transferWG counts the transfer sync goroutine, so Run returns only once
	// no Sync (and so no consumer Apply) is in flight: main closes the
	// consumers right after Run. Add runs on Run's goroutine only (every
	// triggerTransferSync call is Run's), never concurrently with the Wait.
	transferWG sync.WaitGroup
	// runtimeReportResender is the optional periodic file-mode-report
	// resend hook derived from runtimeDriver (see the interface doc above);
	// nil when there is no driver, or the driver does not implement it.
	// Invoked from the same reportTicker cadence sendSystemReport already
	// uses (fix round 1, I5) -- never on its own ticker.
	runtimeReportResender runtimeReportResender
	// runtimeConfigAck is the optional applied-document reporter derived
	// from runtimeDriver (see runtimeConfigAcknowledger); nil when there is
	// no driver, or the driver does not implement it -- in which case the
	// sample simply carries no runtime_config_applied_etag.
	runtimeConfigAck runtimeConfigAcknowledger

	// runtimeCtxCache caches each running child's probed context size
	// (Task 9), keyed by the row's instance key (runtimeProbeKey: SpecID, and
	// "SpecID#k" for instance k) -- see runtimeCtxEntry and
	// probeRuntimeChild. collectOnce is the only method that touches this
	// map, and it runs exclusively from the single Run goroutine (Run's
	// three call sites, agent.go ~639/672/700), so no mutex is needed here.
	// Left nil until the first running child with a context probe path is
	// seen; probeRuntimeChild lazy-inits it.
	runtimeCtxCache map[string]runtimeCtxEntry

	// runtimeCapabilityCache caches every /props-derived verdict for a
	// running child's current pid generation, keyed by the row's instance key
	// (runtimeProbeKey) -- see
	// runtimeCapabilityEntry and probeRuntimeChildProps. It started as just
	// the live-progress-capability verdict (task 4 of #51) and was widened
	// (#49-2) to the full collector.PropsVerdicts (live-progress plus the
	// llama.cpp capability verdicts) once both began riding the same single
	// /props fetch. Deliberately a SEPARATE cache from runtimeCtxCache
	// above, not a field added to runtimeCtxEntry: the context probe and the
	// capability probe succeed and fail independently, so a context-probe
	// cache hit must never be read as proof the capability was ever
	// determined. Same single-goroutine access pattern as runtimeCtxCache --
	// no mutex needed. Left nil until the first running child is seen;
	// probeRuntimeChildProps lazy-inits it.
	runtimeCapabilityCache map[string]runtimeCapabilityEntry

	// gatewayFeatures is the gateway's declared feature set, consulted by
	// probeRuntimeChildProps before it sends a capability source that an
	// older gateway would refuse (see gatewayDeclares); nil (every test
	// construction that has nothing to say about it) reads as "declares
	// nothing", the behaviour such a gateway expects.
	gatewayFeatures gatewayFeatureSource
	// gatewayFeatureMemo is the set gatewayDeclares last fetched from
	// gatewayFeatures, shared by every child of every collect cycle until
	// gatewayFeatureRecheckInterval has passed. Same single-goroutine access
	// pattern as runtimeCapabilityCache -- no mutex needed.
	gatewayFeatureMemo gatewayFeatureMemo
	// gatewayFeatureMu guards gatewayFeatureMemo: the collect cycle and the
	// transfer driver's sync goroutine (via TransferGate) both ask.
	gatewayFeatureMu sync.Mutex
	// now is the clock gatewayDeclares reads: time.Now from NewFromDeps, a
	// fake in a test (the same seam as the WebSocket sender's clock). nil,
	// in an Agent built as a struct literal, reads as time.Now.
	now func() time.Time

	// --- T3, live managed-process log streaming -------------------------
	//
	// All three are optional and derived by type assertion at construction,
	// exactly like their cert/runtime siblings. Log streaming happens only
	// when ALL THREE are present: something to ask for it (runtimeLogWake),
	// something to produce it (runtimeLogPort), and something to carry it
	// (runtimeLogPoster). Any one missing -- the POST transport, a driver
	// fake, a test poster -- disables the whole path, including its ticker,
	// with no conditional anywhere in the hot loop.
	runtimeLogWake   <-chan json.RawMessage
	runtimeLogPort   runtimeLogPort
	runtimeLogPoster runtimeLogPoster

	// relays runs the relays of this host's relay-mode RPC cluster members
	// (see relayLink); nil when there is no runtime driver or no member sink
	// to report holds to, which disables relay mode entirely. Its own locks
	// make it safe from every goroutine that drives it.
	relays *relayLink
	// rpcObs watches the connections of direct-mode members and resolves
	// head domains for both transports; nil whenever relays is.
	rpcObs *rpcObserver
	// cacheSizes measures the members' on-disk caches off the collect loop.
	cacheSizes *cacheSizer
	// binaries inventories the allowed runtime binaries off the collect loop.
	binaries *binaryInventory
	// netifCollector enumerates the LAN interfaces; nil disables reporting.
	netifCollector *collector.InterfaceCollector
	// ifaces decides when the interface list rides on the sample.
	ifaces *interfaceInventory
}

// SetCertProxyDriver installs the optional cert_mode=proxy driver. Call it once
// after New and before Run; nil (the default) leaves proxy behavior disabled.
// Kept for callers (agent_test.go) that build an Agent via New and attach the
// driver afterward; NewFromDeps sets the equivalent Deps.ProxyDriver field at
// construction time instead, so main.go no longer needs this setter.
func (a *Agent) SetCertProxyDriver(d certProxyDriver) {
	a.proxy = d
}

// Deps names every optional capability an Agent can be given, for use with
// NewFromDeps. A nil field disables that capability exactly as the
// corresponding argument to New (or, for ProxyDriver, a call to
// SetCertProxyDriver) always has: no ticker, no wake handling, no cert_*/
// ProxyRoutes fields on the outgoing Sample. Host, GPUs, Scraper, Loaded,
// Power, and Temp are the base collectors; Poster is the telemetry sink;
// CertSync/TrustSync are the Phase 2 certificate/trust syncers; ProxyDriver
// is the cert_mode=proxy hook set; RuntimeDriver is the agent-managed model
// runtime hook set (nil = feature absent, the no-op invariant -- see the
// runtimeDriver interface doc above); GatewayFeatures is the gateway's
// declared feature set (nil = the gateway declares nothing, so no capability
// source a gateway must opt into is ever sent -- see gatewayDeclares). See
// New's and SetCertProxyDriver's docs above for the exact per-field disabled
// behavior each one preserves.
type Deps struct {
	Host    collector.HostCollector
	GPUs    []collector.GPUCollector
	Scraper collector.Scraper
	Loaded  collector.LoadedModelLister
	Power   collector.PowerCollector
	Temp    collector.TempCollector
	// Disks reports the volumes of the configured storage/install
	// directories; nil reports none.
	Disks  collector.DiskCollector
	Poster poster
	// Interfaces reports the host's LAN interfaces on the telemetry sample;
	// nil (the default) reports none.
	Interfaces    *collector.InterfaceCollector
	CertSync      certSyncer
	TrustSync     trustSyncer
	ProxyDriver   certProxyDriver
	RuntimeDriver runtimeDriver
	// Transfers is the storage-transfer hook (nil = feature absent; assign only
	// a proven-non-nil value). Its gate is Agent.TransferGate. main builds it
	// whenever a consumer runs -- the storage server, the installer, the
	// mirror service or the mirror client -- so its poll, push and report run
	// for storage_role, storage_target, mirror_serve and mirror_client agents
	// alike.
	Transfers transferDriver
	// Storage is the storage-server role (nil = absent; assign only a
	// proven-non-nil value).
	Storage storageHook
	// Install is the copy-target role (nil = absent, e.g. the installer
	// failed to open its dirs; assign only a proven-non-nil value).
	Install installHook
	// Mirror reports the mirror's serving and client capabilities (nil =
	// absent; assign only a proven-non-nil value).
	Mirror mirrorHook
	// InstalledBinaries adds the install ledger's entry points to the
	// binary inventory (verified before any probe). main sets it exactly when
	// it sets the local policy's InstalledBinaries: the operator's
	// runtime_allow_installed_binaries is on, an install binaries dir is
	// configured and the ledger opened. nil (the default) lists only the
	// allowlist. Assign only a proven-non-nil value.
	InstalledBinaries InstalledBinarySource
	// CertReloaders run after every certificate sync that installed a new
	// leaf (syncCert, changed), so listeners holding the leaf -- the storage
	// listener today -- pick it up. Each must be safe to call from the sync
	// goroutine and must not block for long.
	CertReloaders []func()
	// HostInfo receives each collect cycle's device totals and available RAM
	// for runtime admission (see hostInfoSink). Same typed-nil caveat as
	// TrustSync: assign only a proven-non-nil value (main.go's
	// *runtimectl.Manager always is); nil publishes nothing.
	HostInfo hostInfoSink
	// VRAMMeasurable reports which per-process VRAM sources work per vendor
	// (the measurer's Measurable); it feeds the hardware report. Nil = none.
	VRAMMeasurable func() map[string][]string
	// GPULegacyVendor is the runtime's legacy GPU vendor (main.go's
	// runtimeGPUVendor); the hardware report carries it as
	// gpu_legacy_vendor. "" = no GPU tool detected.
	GPULegacyVendor string
	// GatewayFeatures carries the same typed-nil caveat as TrustSync: assign
	// only a proven-non-nil value (main.go's *runtimectl.FeaturesClient
	// always is), never a possibly-nil concrete pointer.
	GatewayFeatures gatewayFeatureSource
	// RPCMembers receives the relay's member holds and installs its
	// readiness gate (see rpcMemberSink); with RuntimeDriver set it enables
	// the relays of relay-mode RPC members. Same typed-nil caveat: assign
	// only a proven-non-nil value (main.go's *runtimectl.Manager always is).
	RPCMembers rpcMemberSink
}

// New builds an Agent from the resolved config and its collectors/poster. The
// loaded-model lister, power collector, and temp collector are optional; a nil
// (or unavailable) one simply reports nothing. certSync is the Phase 2
// certificate installer/syncer (typically *certinstall.Installer); nil
// disables certificate distribution entirely (no ticker, no wake, no cert_*
// Sample fields) rather than panicking, so every pre-existing test
// construction that has nothing to say about certificates stays valid by
// passing nil for this argument.
//
// Deprecated: prefer NewFromDeps, which names every capability (including
// the optional trust syncer below and the cert_mode=proxy driver otherwise
// attached via SetCertProxyDriver) as a Deps field instead of positional
// args plus a trailing variadic. New is kept as a thin wrapper purely to
// avoid rewriting this package's and client/ws_e2e_test.go's many existing
// call sites; it delegates to NewFromDeps unchanged.
//
// trustSync is variadic (0 or 1 values) rather than a plain trustSyncer
// parameter so a caller with no trust syncer can omit the argument entirely
// instead of passing a value through it: a caller holding a possibly-nil
// concrete *trust.Refresher must never convert that pointer to the
// trustSyncer interface when it is nil, because doing so wraps a typed nil
// pointer in a non-nil interface value (the classic typed-nil-interface
// trap) -- every "!= nil" guard in this file (see triggerTrustSync,
// newTrustTicker) would then see a falsely non-nil trustSync and start a
// ticker that panics the first time Refresh is called on the nil receiver.
// Passing zero variadic args keeps a.trustSync a genuine nil interface;
// NewFromDeps's d.TrustSync field carries forward this exact same
// contract -- the caller must only ever assign a proven-non-nil value to it,
// never convert a possibly-nil concrete pointer into the field.
func New(cfg config.Config, host collector.HostCollector, gpus []collector.GPUCollector, scraper collector.Scraper, loaded collector.LoadedModelLister, power collector.PowerCollector, temp collector.TempCollector, c poster, certSync certSyncer, trustSync ...trustSyncer) *Agent {
	d := Deps{Host: host, GPUs: gpus, Scraper: scraper, Loaded: loaded, Power: power, Temp: temp, Poster: c, CertSync: certSync}
	if len(trustSync) > 0 {
		d.TrustSync = trustSync[0]
	}
	return NewFromDeps(cfg, d)
}

// NewFromDeps builds an Agent from cfg and d, per Deps's field-by-field
// disabled-when-nil contract (see the Deps doc above). It supersedes New's
// positional-args-plus-variadic shape and SetCertProxyDriver's
// post-construction setter: every capability, including the cert_mode=proxy
// driver, is named and available at construction time, so main.go no longer
// needs to branch on whether to include a trust syncer, or call a separate
// setter for the proxy driver.
func NewFromDeps(cfg config.Config, d Deps) *Agent {
	a := &Agent{
		cfg:             cfg,
		host:            d.Host,
		gpus:            d.GPUs,
		scraper:         d.Scraper,
		loaded:          d.Loaded,
		power:           d.Power,
		temp:            d.Temp,
		disks:           d.Disks,
		poster:          d.Poster,
		certSync:        d.CertSync,
		trustSync:       d.TrustSync,
		proxy:           d.ProxyDriver,
		runtimeDriver:   d.RuntimeDriver,
		hostInfo:        d.HostInfo,
		gatewayFeatures: d.GatewayFeatures,
		now:             time.Now,
		netifCollector:  d.Interfaces,
		ifaces:          newInterfaceInventory(),
		binaries:        newBinaryInventory(cfg.RuntimeAllowedBinaries, wslProbeConfig{Exe: cfg.RuntimeWSLExe, User: cfg.RuntimeWSLUser}).withInstalled(d.InstalledBinaries),
		hwOpts:          collector.HardwareOptions{HelperSocket: cfg.HelperSocket, VRAMMeasurable: d.VRAMMeasurable, Vulkan: hardwareVulkanProbe, GPULegacyVendor: d.GPULegacyVendor},
	}
	if cfg.HelperSocket != "" {
		helper := collector.NewHelperHTTPClient(cfg.HelperSocket)
		a.fetchMemoryModules = func(ctx context.Context) ([]sample.MemoryModule, error) {
			return collector.FetchHelperMemoryModules(ctx, helper)
		}
	}
	if r, ok := d.Poster.(reporter); ok {
		a.report = r
	}
	if w, ok := d.Poster.(certWaker); ok {
		a.certWake = w.CertUpdates()
	}
	if w, ok := d.Poster.(trustWaker); ok {
		a.trustWake = w.TrustUpdates()
	}
	if w, ok := d.Poster.(runtimeWaker); ok {
		a.runtimeWake = w.RuntimeUpdates()
	}
	a.transfers = d.Transfers
	a.storage = d.Storage
	a.install = d.Install
	a.mirror = d.Mirror
	a.certReloaders = d.CertReloaders
	if w, ok := d.Poster.(transferWaker); ok && d.Transfers != nil {
		a.transferWake = w.TransferUpdates()
	}
	if p, ok := d.Poster.(transferReportPoster); ok {
		a.transferPoster = p
	}
	if w, ok := d.RuntimeDriver.(runtimeTransitionsWaker); ok {
		a.runtimeTransitions = w.Transitions()
	}
	if r, ok := d.RuntimeDriver.(runtimeReportResender); ok {
		a.runtimeReportResender = r
	}
	if r, ok := d.RuntimeDriver.(runtimeConfigAcknowledger); ok {
		a.runtimeConfigAck = r
	}
	// The log-streaming trio is derived ALL-OR-NOTHING on purpose. Wiring
	// only the wake channel would leave Run's select ready to fire on a
	// command with no port to apply it to, and wiring only the ticker would
	// have it drain frames it has no way to send. Requiring all three makes
	// every partial combination (a WS poster with a driver fake, a driver
	// with a POST poster) a complete, panic-free no-op rather than a case
	// each call site has to guard.
	logWaker, hasLogWake := d.Poster.(runtimeLogWaker)
	logPoster, hasLogPoster := d.Poster.(runtimeLogPoster)
	logPort, hasLogPort := d.RuntimeDriver.(runtimeLogPort)
	if hasLogWake && hasLogPoster && hasLogPort {
		a.runtimeLogWake = logWaker.LogWatchUpdates()
		a.runtimeLogPoster = logPoster
		a.runtimeLogPort = logPort
	}
	if d.RuntimeDriver != nil && d.RPCMembers != nil {
		a.relays = newRelayLink(d.RuntimeDriver.Status, d.RPCMembers)
		d.RPCMembers.SetMemberRelayGate(a.relays.ready)
		a.rpcObs = newMemberObserver(d.RuntimeDriver.Status, d.RPCMembers, a.relays)
		a.cacheSizes = newCacheSizer(nil)
	}
	return a
}

// observerShutdownWait bounds how long Run waits for the RPC observer and head
// resolver goroutines when it shuts down.
const observerShutdownWait = 5 * time.Second

// transferShutdownWait bounds how long Run waits for a transfer sync in
// flight when it shuts down: Sync's fetch ends with the context, so only a
// consumer's Apply can hold it. A variable so a test can shorten it.
var transferShutdownWait = 10 * time.Second

// waitBounded waits for wg, giving up after d with a warning naming what.
func waitBounded(wg *sync.WaitGroup, d time.Duration, what string) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(d):
		slog.Warn("agent: " + what + " still running at shutdown")
	}
}

// Run collects the static hardware inventory once, sends it, then collects+pushes
// telemetry immediately and on every cfg.Interval tick. A slow ticker re-sends the
// cached hardware inventory (POST self-heal; WS re-sends on reconnect regardless).
// Returns nil on graceful shutdown; a single failed collect/push/report never stops
// the loop.
func (a *Agent) Run(ctx context.Context) error {
	// The relays close with the run: every session ends and every hold the
	// relay reported is released while the runtime is still there to hear it.
	defer a.relays.close()
	// A transfer sync in flight finishes (bounded) before Run returns, so the
	// consumers main closes after Run see no Apply racing their Close.
	defer waitBounded(&a.transferWG, transferShutdownWait, "transfer sync")
	if a.rpcObs != nil {
		// The observer and the head resolver reach into the relays and the
		// runtime, so Run waits (bounded: a wedged connection listing must not
		// hold the shutdown) for them before it returns and closes the relays.
		obsCtx, stopObs := context.WithCancel(ctx)
		var obsWG sync.WaitGroup
		obsWG.Add(2)
		go func() {
			defer obsWG.Done()
			a.rpcObs.run(obsCtx)
		}()
		go func() {
			defer obsWG.Done()
			a.rpcObs.heads.run(obsCtx, a.rpcObs.headDomains)
		}()
		defer func() {
			stopObs()
			waitBounded(&obsWG, observerShutdownWait, "rpc observer goroutines")
		}()
	}
	if a.binaries != nil {
		go a.binaries.run(ctx)
	}
	hw := collectHardware(ctx, a.gpus, a.hardwareOptions())
	a.hw = &hw
	// Push the device totals BEFORE anything below triggers the runtime sync,
	// so the pinned/force_running specs it admits at boot already see their
	// detected VRAM budgets (see seedHostInfo).
	a.seedHostInfo(&hw)
	a.sendSystemReport(ctx)

	// Phase 2 certificate distribution: seed the report synchronously from
	// whatever is already on disk (a pure, network-free read -- see
	// seedCertReport -- so the very first sample below is correct even before
	// any sync has run), then kick off one sync in the background right after
	// the system report, exactly like the ticker/wake cases do.
	a.seedCertReport()
	a.triggerCertSync(ctx)
	a.triggerTrustSync(ctx)
	// Agent-managed model runtime (Task 18): kick off one reconciliation in
	// the background right after cert/trust, exactly like those do -- the
	// very first sample below should reflect whatever the runtime driver
	// can determine promptly, rather than waiting up to runtimePollInterval
	// for the first tick. A nil pushed payload here means "resync over
	// HTTP", the same convention client.WSSender.RuntimeUpdates uses for a
	// fresh connect.
	a.triggerRuntimeSync(ctx, nil)
	a.triggerTransferSync(ctx, nil)

	a.collectOnce(ctx)
	ticker := time.NewTicker(a.cfg.Interval)
	defer ticker.Stop()

	reportInterval := a.cfg.SystemReportInterval
	if reportInterval <= 0 {
		reportInterval = defaultSystemReportInterval
	}
	reportTicker := time.NewTicker(reportInterval)
	defer reportTicker.Stop()

	certTicker, certTickerC := a.newCertTicker()
	if certTicker != nil {
		defer certTicker.Stop()
	}
	trustTicker, trustTickerC := a.newTrustTicker()
	if trustTicker != nil {
		defer trustTicker.Stop()
	}
	runtimeTicker, runtimeTickerC := a.newRuntimeTicker()
	if runtimeTicker != nil {
		defer runtimeTicker.Stop()
	}
	transferPoll, transferPollC := a.newTransferTicker(transferPollInterval)
	if transferPoll != nil {
		defer transferPoll.Stop()
	}
	transferReport, transferReportC := a.newTransferReportTicker()
	if transferReport != nil {
		defer transferReport.Stop()
	}
	logTicker, logTickerC := a.newRuntimeLogTicker()
	if logTicker != nil {
		defer logTicker.Stop()
	}
	memRetry, memRetryC := a.newMemoryRetryTicker()
	if memRetry != nil {
		defer memRetry.Stop()
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			a.collectOnce(ctx)
			a.refreshInventoryForMissingGPUs(ctx)
		case <-reportTicker.C:
			a.sendSystemReport(ctx)
			a.resendRuntimeReport(ctx)
			a.resendBinaries()
			a.resendStorageInventory()
			a.resendInstalledPackages()
			a.resendInterfaces()
		case <-certTickerC:
			a.triggerCertSync(ctx)
		case <-a.certWake:
			a.triggerCertSync(ctx)
		case <-trustTickerC:
			a.triggerTrustSync(ctx)
		case <-a.trustWake:
			a.triggerTrustSync(ctx)
		case <-runtimeTickerC:
			a.triggerRuntimeSync(ctx, nil)
		case data := <-a.runtimeWake:
			if data == nil {
				// A nil wake is the transport's (re)connect: whatever was
				// in flight on the old connection may never have arrived.
				a.resendBinaries()
				a.resendStorageInventory()
				a.resendInstalledPackages()
				a.resendInterfaces()
			}
			a.triggerRuntimeSync(ctx, data)
		case <-transferPollC:
			a.triggerTransferSync(ctx, nil)
		case data := <-a.transferWake:
			a.triggerTransferSync(ctx, data)
		case <-transferReportC:
			a.postTransferReport(ctx)
		case data := <-a.runtimeLogWake:
			// Applying the gateway's watch command is a bounded, purely
			// in-memory map swap (internal/runtime.LogStore.SetWatch), so
			// unlike the sync triggers around it there is nothing here worth
			// a goroutine and a single-flight flag.
			a.runtimeLogPort.SetLogWatch(data)
		case <-logTickerC:
			a.flushRuntimeLogs(ctx)
		case <-memRetryC:
			if a.retryMemoryModules(ctx) {
				memRetry.Stop()
				memRetryC = nil
			}
		case <-a.runtimeTransitions:
			// A member that started, stopped or began draining gains or
			// loses its relay first: a drain must close the head's session
			// before anything else.
			a.relays.sync()
			// Immediate coalesced sample on a spec state transition or a row
			// leaving the runtime status (design spec §7): a portal click
			// should feel like network latency, not the next 1s telemetry
			// tick, and the gateway must not keep routing to a retired
			// instance until then.
			a.collectOnce(ctx)
		}
	}
}

// resendBinaries makes the next sample carry the binary inventory again
// (binaryInventory.resend); a no-op without one.
func (a *Agent) resendBinaries() {
	if a.binaries != nil {
		a.binaries.resend()
	}
}

// resendInstalledPackages makes the next sample carry the installed-package
// inventory again; a no-op without the copy-target role.
func (a *Agent) resendInstalledPackages() {
	if a.install != nil {
		a.install.ResendInstalledPackages()
	}
}

// resendStorageInventory makes the next sample carry the storage package
// inventory again; a no-op without the storage role.
func (a *Agent) resendStorageInventory() {
	if a.storage != nil {
		a.storage.ResendInventory()
	}
}

// resendInterfaces makes the next sample carry the LAN interface list again
// (interfaceInventory.resend); a no-op without a collector.
func (a *Agent) resendInterfaces() {
	if a.netifCollector != nil && a.ifaces != nil {
		a.ifaces.resend()
	}
}

func (a *Agent) newTrustTicker() (*time.Ticker, <-chan time.Time) {
	if a.trustSync == nil {
		return nil, nil
	}
	t := time.NewTicker(trustRefreshInterval)
	return t, t.C
}

func (a *Agent) triggerTrustSync(ctx context.Context) {
	if a.trustSync == nil || !a.trustSyncing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer a.trustSyncing.Store(false)
		if err := a.trustSync.Refresh(ctx); err != nil {
			slog.Warn("gateway CA refresh failed", "err", err)
		} else {
			slog.Debug("gateway CA trust refreshed")
		}
	}()
}

// newRuntimeTicker builds the periodic runtime-config poll ticker, or --
// when there is no runtime driver at all -- returns a nil ticker and a nil
// channel. A nil channel in Run's select never becomes ready, so the hot
// loop needs no conditional branch to keep this case disabled; the caller
// is responsible for Stop()ing a non-nil ticker. Unlike newCertTicker there
// is no separate "mode off" check here: a.runtimeDriver's mere presence
// already means feature negotiation decided runtime_manager is active for
// this agent at startup (main.go only ever sets Deps.RuntimeDriver inside
// that check) -- the only thing that can change AFTER startup is whether
// the GATEWAY still declares it, which runtimeDriver.Sync itself re-checks
// on every call.
func (a *Agent) newRuntimeTicker() (*time.Ticker, <-chan time.Time) {
	if a.runtimeDriver == nil {
		return nil, nil
	}
	t := time.NewTicker(runtimePollInterval)
	return t, t.C
}

// newTransferTicker builds the transfer document's poll ticker, or a nil
// ticker and channel when there is no transfer driver.
func (a *Agent) newTransferTicker(every time.Duration) (*time.Ticker, <-chan time.Time) {
	if a.transfers == nil {
		return nil, nil
	}
	t := time.NewTicker(every)
	return t, t.C
}

// newTransferReportTicker builds the report ticker, or a nil ticker and channel
// unless there is both a driver to report from and a poster to carry it.
func (a *Agent) newTransferReportTicker() (*time.Ticker, <-chan time.Time) {
	if a.transfers == nil || a.transferPoster == nil {
		return nil, nil
	}
	t := time.NewTicker(transferReportInterval)
	return t, t.C
}

// postTransferReport posts the transfer driver's current report when it is
// non-empty. It runs INLINE on Run's goroutine for the reason flushRuntimeLogs
// documents: the WebSocket frames are meant to come from one goroutine. A
// failure is logged without the payload (it names jobs) and left to the next
// tick, which re-sends the whole report.
func (a *Agent) postTransferReport(ctx context.Context) {
	if a.transfers == nil || a.transferPoster == nil {
		return
	}
	raw, ok := a.transfers.Report()
	if !ok {
		return
	}
	pctx, cancel := context.WithTimeout(ctx, collectTimeout)
	defer cancel()
	if err := a.transferPoster.PostTransferReport(pctx, raw); err != nil {
		slog.Debug("transfer report not delivered", "err", err)
	}
}

// TransferGate returns the gate a transfer.Driver is built with: whether the
// gateway currently declares transfer.GatewayFeature. It answers from
// gatewayDeclares' memo, so it costs at most one conditional GET per
// gatewayFeatureRecheckInterval however often it is asked.
func (a *Agent) TransferGate() func(context.Context) bool {
	return func(ctx context.Context) bool { return a.gatewayDeclares(ctx, transfer.GatewayFeature) }
}

// triggerTransferSync is triggerRuntimeSync for the transfer document: at most
// one Sync at a time, never blocking Run, and every wake that arrives during a
// sync coalesces into ONE trailing sync carrying the last wake's payload.
func (a *Agent) triggerTransferSync(ctx context.Context, data json.RawMessage) {
	if a.transfers == nil {
		return
	}
	s := &a.transferSync
	s.mu.Lock()
	if s.running {
		s.owed = true
		s.next = data
		s.mu.Unlock()
		return
	}
	s.running = true
	s.mu.Unlock()
	a.transferWG.Add(1)
	go func() {
		defer a.transferWG.Done()
		a.runTransferSyncs(ctx, data)
	}()
}

// runTransferSyncs is runRuntimeSyncs for the transfer driver, including the
// one-critical-section rule: running is cleared in the same critical section
// that finds nothing owed.
func (a *Agent) runTransferSyncs(ctx context.Context, data json.RawMessage) {
	s := &a.transferSync
	for {
		a.transfers.Sync(ctx, data)
		s.mu.Lock()
		if !s.owed || ctx.Err() != nil {
			s.running, s.owed, s.next = false, false, nil
			s.mu.Unlock()
			return
		}
		data = s.next
		s.owed, s.next = false, nil
		s.mu.Unlock()
	}
}

// newRuntimeLogTicker builds the managed-process log flush ticker, or a nil
// ticker and a nil channel when the log-streaming trio is not fully wired
// (see NewFromDeps). A nil channel in Run's select never becomes ready, so
// the hot loop needs no conditional branch to keep this case disabled --
// the same shape as newCertTicker/newRuntimeTicker.
//
// The ticker runs unconditionally once wired, even with nothing watched: it
// is a wakeup, not traffic. Drain returns nil on an unwatched fleet and
// flushRuntimeLogs writes nothing, so a fleet nobody is looking at produces
// no frames at all -- which is the point of the on-demand design.
func (a *Agent) newRuntimeLogTicker() (*time.Ticker, <-chan time.Time) {
	if a.runtimeLogPort == nil || a.runtimeLogPoster == nil {
		return nil, nil
	}
	t := time.NewTicker(runtimeLogFlushInterval)
	return t, t.C
}

// flushRuntimeLogs writes one runtime_log frame per watched spec that has
// produced output since the last flush.
//
// It runs INLINE on Run's goroutine, never in a goroutine of its own, and
// that is the load-bearing detail: Post and PostSystemReport are written from
// this same loop, and spawning here would add a writer racing them -- the
// precise defect class the client package's one-writer rule exists to prevent.
//
// Note the rule is a discipline, not a property the transport enforces: the
// broader claim this comment used to make -- "this transport allows exactly one
// writer per connection" -- is false in transport=websocket + runtime_source=file,
// where PostRuntimeReport is written from the goroutine triggerRuntimeSync
// spawns. WSSender.PostRuntimeLog carries the full correction and what it costs.
// Keeping this flush on the run loop is what stops a THIRD writer being added to
// that, so the reasoning survives the correction intact.
//
// A write failure is dropped, not retried and not logged with any content:
// the frames carry managed-process output, which may include prompt text and
// must never reach a log line.
//
// Dropping is affordable only because of what happens on the NEXT connection,
// and that deserves stating precisely, because the previous statement of it was
// true for one of the two cases and false for the other. DrainLogFrames has
// already removed these records from the send queue by the time the write fails,
// and their drop counters with them, so nothing downstream will ever emit a
// gap marker for them. What repairs the hole is the gateway restating the watch
// set on every fresh agent connection WITH A BUMPED SNAPSHOT EPOCH: the agent
// then re-snapshots from its retention buffer -- which Drain never touches -- and
// the operator gets the missing output back as a fresh scrollback, with anything
// the buffer evicted meanwhile counted in that scrollback's dropped_bytes.
// Before the epoch existed this held only when the AGENT had restarted (an empty
// watch map re-snapshots by definition); across a plain WebSocket reconnect the
// map survived, the restate named the same specs, and the agent skipped the
// snapshot -- so the operator read the output before the drop and the output
// after it as one contiguous run.
//
// Skipping the drain entirely while disconnected was the alternative, and it is
// worse: the bytes would sit in the per-spec queue, overflow it, and be reported
// as a gap the operator can see -- for output that is still perfectly intact in
// the retention buffer and about to be replayed.
func (a *Agent) flushRuntimeLogs(ctx context.Context) {
	if a.runtimeLogPort == nil || a.runtimeLogPoster == nil {
		return
	}
	for _, frame := range a.runtimeLogPort.DrainLogFrames() {
		if err := a.runtimeLogPoster.PostRuntimeLog(ctx, frame); err != nil {
			slog.Debug("runtime log frame not delivered", "err", err)
			// One failure means the connection is gone; the rest of this
			// batch would fail identically.
			return
		}
	}
}

// runtimeSyncState is triggerRuntimeSync's bookkeeping. All three fields
// change only under mu.
//
// THE ONE-CRITICAL-SECTION RULE. runRuntimeSyncs clears running in the SAME
// critical section that finds nothing owed. Split in two, a wake that lands
// between "nothing owed" and "no longer running" is recorded as owed with
// no goroutine left to run it, and the agent rests on an older document
// until a later wake or the poll. The window is a few instructions wide, so no
// test can force a wake into it. TestTriggerRuntimeSyncEndsOnTheLaterOfTwoOrderedWakes
// aims a wake at it in every one of its rounds, which catches a split in
// nearly every plain go test run on a machine with more than one CPU;
// TestTriggerRuntimeSyncEndsOnTheLastWakeUnderABurst catches one only by
// chance, more often under -race.
type runtimeSyncState struct {
	mu      sync.Mutex
	running bool            // a sync goroutine exists
	owed    bool            // a wake arrived while it ran
	next    json.RawMessage // that wake's payload; latest wins, and nil means "resync over HTTP"
}

// triggerRuntimeSync starts a runtime-config sync in its own goroutine, or,
// when one is already running, owes it exactly one more sync. Two rules
// hold, and both are load-bearing:
//
//   - At most one Sync runs at a time, and Run's select loop never waits on
//     one: a slow or stuck gateway must not stall the telemetry cadence.
//   - A wake that arrives during a sync is not dropped. Until 0.8.1 it was:
//     the trigger used triggerCertSync's single-flight CompareAndSwap, whose
//     wake is a doorbell without content, but a runtime-config wake carries
//     a whole document. The running sync applied the document it started
//     with, and the agent rested on that one until the next push or the
//     60 s poll, so of two pushed documents closer together than one sync
//     (at least one features round trip) the second was lost.
//
// Any number of wakes during one sync coalesce into ONE trailing sync, with
// the payload of the LAST of them. Latest-wins is the wake channel's own rule
// (client.WSSender.wakeRuntimeConfig drains, then sends) carried across the
// sync: every pushed document is a whole desired state, so the newest one
// received supersedes the rest, and a nil (a reconnect, the poll ticker) is
// "resync over HTTP", which must win over an earlier pushed document because
// a reconnect may have missed pushes. The trailing sync is therefore exactly
// the sync the last wake would have started had it arrived a moment later.
// The agent does not order documents itself: it applies the last one it
// received.
//
// A cancelled ctx ends the chain: ctx is Run's, so Run is returning (it does
// not wait for the sync goroutine), and a trailing sync then would only
// reconcile a runtime that is being shut down.
func (a *Agent) triggerRuntimeSync(ctx context.Context, data json.RawMessage) {
	if a.runtimeDriver == nil {
		return
	}
	s := &a.runtimeSync
	s.mu.Lock()
	if s.running {
		s.owed = true
		s.next = data
		s.mu.Unlock()
		return
	}
	s.running = true
	s.mu.Unlock()
	go a.runRuntimeSyncs(ctx, data)
}

// runRuntimeSyncs runs one Sync, then each sync owed to a wake that arrived
// during the previous one, and exits with nothing owed. Only
// triggerRuntimeSync starts it, and only while no other one runs.
func (a *Agent) runRuntimeSyncs(ctx context.Context, data json.RawMessage) {
	s := &a.runtimeSync
	for {
		a.runtimeDriver.Sync(ctx, data)
		// An applied document can change a member's relay settings in place
		// (its allowlist) without any state transition.
		a.relays.sync()
		s.mu.Lock()
		if !s.owed || ctx.Err() != nil {
			s.running, s.owed, s.next = false, false, nil
			s.mu.Unlock()
			return
		}
		data = s.next
		s.owed, s.next = false, nil
		s.mu.Unlock()
	}
}

// newCertTicker builds the periodic certificate-poll ticker, or -- when
// certificate distribution is disabled (certModeOff) or there is no syncer to
// drive (certSync == nil) -- returns a nil ticker and a nil channel. A nil
// channel in Run's select never becomes ready, so the hot loop needs no
// conditional branch to keep this case disabled; the caller is responsible for
// Stop()ing a non-nil ticker.
func (a *Agent) newCertTicker() (*time.Ticker, <-chan time.Time) {
	if a.certModeOff() || a.certSync == nil {
		return nil, nil
	}
	t := time.NewTicker(certPollInterval(a.cfg))
	return t, t.C
}

// triggerCertSync starts one certificate sync in its own goroutine unless one
// is already running. The atomic.Bool CompareAndSwap is what lets Run's
// select loop call this from BOTH the periodic ticker case and the wake case
// without ever running two syncs concurrently, and without ever blocking the
// select loop itself on however long a sync takes (a slow or stuck gateway
// must never stall this agent's ~1s telemetry cadence).
//
// The certModeOff check here (not just at newCertTicker, which only disables
// the TICKER) is load-bearing: the wake channel (a.certWake) is driven by the
// WebSocket connection's own reconnect/cert_update signal, which fires
// regardless of this agent's LOCAL cert_mode -- the gateway has no way to know
// it. Without this guard, an agent configured with cert_mode=off but the
// websocket transport would still call Sync on every reconnect, violating the
// absolute "the agent never asks" contract for cert_mode=off (see the Task 5b
// plan's Global Constraints).
func (a *Agent) triggerCertSync(ctx context.Context) {
	if a.certSync == nil || a.certModeOff() {
		return
	}
	if !a.certSyncing.CompareAndSwap(false, true) {
		return // a sync is already in flight; this signal is coalesced into it
	}
	go func() {
		defer a.certSyncing.Store(false)
		a.syncCert(ctx)
	}()
}

// syncCert runs exactly one certificate sync and records the resulting report
// for collectOnce to read. Always call it via triggerCertSync (never
// directly from Run's select), which is what keeps it off the hot loop.
//
// Sync returns a non-nil error ONLY for a genuine on-disk write failure
// during install; every other outcome (a transport error, a non-2xx status, a
// decode failure) is already swallowed inside Sync and returns a nil error --
// so logging the error here is the whole response needed. The next tick or
// wake retries regardless, and a failed install leaves whatever was
// previously installed untouched (Sync's own continuity guarantee), so there
// is nothing to roll back here.
func (a *Agent) syncCert(ctx context.Context) {
	rep, changed, err := a.certSync.Sync(ctx)
	switch {
	case err != nil:
		slog.Warn("certificate sync failed", "err", err)
	case changed:
		slog.Debug("certificate installed", "fingerprint", rep.Fingerprint, "not_after", rep.NotAfter)
	default:
		slog.Debug("certificate sync: no change")
	}
	// cert_mode=proxy: reuse this same poll cadence to drive the TLS proxy. A
	// real leaf install (changed) hot-swaps it into the running listeners and
	// brings up any route that was pending for want of a leaf; then refresh the
	// desired route set from the gateway on every tick regardless of the cert
	// outcome (routes are independent of an install, and stay pending inside the
	// Manager until a leaf exists). nil for off/files. ReloadCert precedes
	// SyncRoutes so a freshly installed leaf is loaded before routes bind.
	if a.proxy != nil {
		if changed {
			a.proxy.ReloadCert()
		}
		a.proxy.SyncRoutes(ctx)
	}
	if changed {
		for _, reload := range a.certReloaders {
			reload()
		}
	}
	a.certReportMu.Lock()
	a.certReport = rep
	a.certReportMu.Unlock()
}

// seedCertReport populates certReport synchronously from certSync.Report() --
// a pure, network-free disk read (even with cert_mode == off, which returns
// Report{Mode: "off"} immediately, never touching disk) -- so the very first
// sample already carries whatever is truthfully on disk (including a prior
// agent run's installed certificate, or the bare cert_mode when nothing is
// installed) without waiting for the first background sync to complete.
func (a *Agent) seedCertReport() {
	if a.certSync == nil {
		return
	}
	a.certReportMu.Lock()
	a.certReport = a.certSync.Report()
	a.certReportMu.Unlock()
}

// hardwareOptions is the option set the hardware inventory is collected with.
func (a *Agent) hardwareOptions() collector.HardwareOptions { return a.hwOpts }

// collectHardware gathers the static inventory once, bounded by hardwareCollectBudget.
func collectHardware(ctx context.Context, gpus []collector.GPUCollector, opts collector.HardwareOptions) sample.SystemReport {
	cctx, cancel := context.WithTimeout(ctx, hardwareCollectBudget)
	defer cancel()
	return collector.CollectHardware(cctx, gpus, Version, opts)
}

// newMemoryRetryTicker starts the helper memory-module retry when the startup
// inventory lacks modules the helper could supply; nil ticker and channel
// otherwise (a nil channel never fires in Run's select).
func (a *Agent) newMemoryRetryTicker() (*time.Ticker, <-chan time.Time) {
	if a.fetchMemoryModules == nil || a.hw == nil || !helperMemoryModulesNeeded(*a.hw, a.hwOpts) {
		return nil, nil
	}
	t := time.NewTicker(memoryRetryInterval)
	return t, t.C
}

// retryMemoryModules fetches the memory modules from the helper once and
// reports whether the retry is done. A failure is logged at Debug (the helper
// may not be installed) and keeps the retry going. A success ends it; when it
// carries modules they replace the cached inventory's, which is sent again.
func (a *Agent) retryMemoryModules(ctx context.Context) bool {
	fctx, cancel := context.WithTimeout(ctx, memoryRetryTimeout)
	defer cancel()
	mods, err := a.fetchMemoryModules(fctx)
	if err != nil {
		slog.Debug("helper memory modules not available yet", "err", err)
		return false
	}
	if len(mods) == 0 {
		slog.Info("helper reports no memory modules")
		return true
	}
	// A fresh copy rather than an in-place edit: the reporter got the old
	// pointer and must not see it change under it.
	hw := *a.hw
	hw.Memory.Modules = mods
	a.hw = &hw
	slog.Info("memory modules received from the helper", "modules", len(mods))
	a.sendSystemReport(ctx)
	return true
}

// refreshInventoryForMissingGPUs re-collects the hardware inventory when the
// last telemetry sample saw GPUs (by vendor and index) the cached inventory
// lacks, and re-sends the report when the fresh collect has them. The startup
// inventory is collected once; without this a GPU whose driver was not ready
// at that moment would be missing from the system report until the agent
// restarts, while telemetry reports it every second.
//
// Bounded (gpuInventoryRetryMax collects per agent lifetime, at most one per
// gpuInventoryRetryInterval) and a no-op once the inventory covers what
// telemetry sees. Runs on Run's goroutine like the startup collect: a.hw is
// owned there, and the GPU collectors are not called concurrently. A collect
// takes about as long as the startup one (bounded by hardwareCollectBudget),
// which delays the next telemetry tick by as much -- rare by construction.
func (a *Agent) refreshInventoryForMissingGPUs(ctx context.Context) {
	if a.hw == nil {
		return
	}
	missing := gpusMissingFrom(a.hw, a.telemetryGPUs)
	if len(missing) == 0 {
		return
	}
	if a.gpuRetries >= gpuInventoryRetryMax {
		if !a.gpuRetryGaveUp {
			a.gpuRetryGaveUp = true
			slog.Warn("hardware inventory still lacks GPUs that telemetry reports; giving up re-collecting",
				"missing", gpuKeysLog(missing), "attempts", a.gpuRetries)
		}
		return
	}
	if !a.gpuRetryLast.IsZero() && time.Since(a.gpuRetryLast) < gpuInventoryRetryInterval {
		return
	}
	a.gpuRetries++
	a.gpuRetryLast = time.Now()
	hw := collectHardware(ctx, a.gpus, a.hardwareOptions())
	// Only an improvement replaces the cache: the fresh collect must still
	// miss nothing the cache had (a collector can time out on this attempt,
	// e.g. while the driver initializes another card) and miss fewer.
	stillMissing := gpusMissingFrom(&hw, a.telemetryGPUs)
	if len(stillMissing) >= len(missing) || !allIn(stillMissing, missing) {
		slog.Debug("hardware inventory re-collect is no improvement; keeping the cached inventory",
			"missing", gpuKeysLog(missing), "fresh_missing", gpuKeysLog(stillMissing), "attempt", a.gpuRetries)
		return
	}
	// The helper retry may have filled in modules a fresh collect cannot
	// read right now (helper down): keep those rather than lose them.
	if len(hw.Memory.Modules) == 0 {
		hw.Memory.Modules = a.hw.Memory.Modules
	}
	a.hw = &hw
	// The runtime's Vulkan ordinals come from the inventory only; the GPU
	// totals already arrive with every sample (publishHostInfo), and the
	// next one carries this mapping too.
	a.vulkan = vulkanMapFromReport(&hw)
	slog.Info("hardware inventory re-collected: telemetry reported GPUs it lacked",
		"missing", gpuKeysLog(missing), "gpus", len(hw.GPUs), "attempt", a.gpuRetries)
	a.sendSystemReport(ctx)
}

// gpusMissingFrom returns the keys in seen that hw has no GPU for.
func gpusMissingFrom(hw *sample.SystemReport, seen []runtimectl.GPUKey) []runtimectl.GPUKey {
	var missing []runtimectl.GPUKey
	for _, k := range seen {
		if !slices.ContainsFunc(hw.GPUs, func(g sample.GPUInfo) bool { return gpuKeyOf(g.Vendor, g.Index) == k }) {
			missing = append(missing, k)
		}
	}
	return missing
}

// allIn reports whether every key in keys is also in set.
func allIn(keys, set []runtimectl.GPUKey) bool {
	for _, k := range keys {
		if !slices.Contains(set, k) {
			return false
		}
	}
	return true
}

// gpuKeysLog renders GPU keys for a log attribute as vendor:index strings.
func gpuKeysLog(keys []runtimectl.GPUKey) []string {
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k.String()
	}
	return parts
}

// sendSystemReport pushes the cached inventory (best-effort; a failure is logged).
func (a *Agent) sendSystemReport(ctx context.Context) {
	if a.report == nil || a.hw == nil {
		return
	}
	if err := a.report.PostSystemReport(ctx, a.hw); err != nil {
		slog.Warn("system report send failed", "err", err)
	} else {
		slog.Debug("system report sent")
	}
}

// resendRuntimeReport re-sends the runtime driver's current file-mode
// report unconditionally, piggybacking on the SAME ticker cadence as
// sendSystemReport (fix round 1, I5: design spec §10.2's POST-transport
// periodic backstop) rather than teaching this loop -- or the driver --
// which transport is in use. A nil runtimeReportResender (no driver, or a
// driver/fake that does not implement it) makes this a no-op.
func (a *Agent) resendRuntimeReport(ctx context.Context) {
	if a.runtimeReportResender == nil {
		return
	}
	a.runtimeReportResender.ResendReport(ctx)
}

// appliedConfigETag is the ETag of the gateway runtime-config document this
// agent has actually applied, or "" when nothing here can report one -- no
// driver, or a driver/fake that does not implement runtimeConfigAcknowledger.
// "" is exactly what an agent without the feature sends, so the absent case
// needs no separate handling at the call site.
//
// It is its own method for the same reason resendRuntimeReport above is:
// collectOnce is the module's second-largest function (a deliberate,
// documented acceptance in §11.4 of the architecture docs, measured at 62),
// and a nil-guard for an optional interface inlined into its already-nested
// runtime block cost it two cognitive-complexity points for nothing. A
// one-line assignment costs none.
func (a *Agent) appliedConfigETag() string {
	if a.runtimeConfigAck == nil {
		return ""
	}
	return a.runtimeConfigAck.AppliedConfigETag()
}

// runtimeCtxEntry is one cached context-probe result: the PID it was
// measured against (so a restart -- a changed PID -- forces a re-probe,
// since a new process generation may serve a different model/config), the
// specType, contextProbePath, and model it was probed with (so the runtime
// manager's config reconciliation editing a RUNNING spec's Type,
// ContextProbePath, or Model WITHOUT restarting the process -- same PID --
// also forces a re-probe instead of serving a stale size probed under the
// old config forever), and the context size itself.
//
// model joins the invalidation key for the same reason Type and
// ContextProbePath already did, plus one specific to Ollama (issue #54): an
// ollama-typed spec's context probe now POSTs {"model": <probeModel>} (the model
// determines WHICH model's context length /api/show reports, not just how
// the body is shaped), so the runtime manager repointing a running
// `ollama serve` instance at a different model -- same PID, same Type, same
// ContextProbePath -- must still force a re-probe. Without comparing model, a
// cache hit would silently keep serving the PREVIOUS model's context size
// for the new one: nothing about the cached size or the request shape would
// look invalid, so the mistake would never surface as an error.
type runtimeCtxEntry struct {
	pid              int
	specType         string
	contextProbePath string
	model            string
	size             int
	// apiVersion is the vllm_sr api_version read from the same body as size.
	apiVersion string
}

// runtimeCapabilityEntry is one cached capability-probe result: the PID it
// was measured against (mirroring runtimeCtxEntry -- a restart, a changed
// PID, forces a re-probe, since a new process generation may run a different
// build), the spec TYPE and the MODEL it was probed with, the SOURCE naming
// which probe produced it, and the verdict set itself: collector.PropsVerdicts, carrying
// both the live-progress verdict ("supported", "unsupported", or --
// deliberately -- "", see below) and, since #49-2, the capability verdicts
// derived from that same document.
//
// model joins the invalidation key for exactly the reason it joined
// runtimeCtxEntry's in #54, and it bites HARDER here: ONE `ollama serve`
// process serves MANY models, so the runtime manager repointing a running
// spec at a different model -- same PID, same Type, same everything about
// the process -- changes which model's declared capabilities /api/show
// reports. A (SpecID, PID)-only key served the PREVIOUS model's verdicts for
// the entire life of that PID, and nothing about them looked stale: a vision
// model's verdict set read against a text-only model is a perfectly ordinary
// answer, so the mistake surfaced as a wrong routing/capability decision
// rather than as an error. The /props half of the branch does not depend on
// st.Model at all, and the extra comparison costs it nothing -- a llama.cpp
// child's model cannot change without a restart, which already re-arms the
// question through pid.
//
// source is CACHED WITH the verdicts rather than re-derived from st.Type on
// the hit path, and that is the whole point of naming it (#54): it records
// which probe actually produced THESE bytes. The name comes from the branch
// that ran, in one place, and the hit path reads it back rather than
// restating that branch's condition.
//
// specType joined the key in #154. st.Type decides which document is read
// ("ollama" -> /api/show, "stable_diffusion_cpp" ->
// /sdcpp/v1/capabilities, "audio_cpp" -> /v1/models, everything else ->
// /props), and a Type change is launch METADATA: the runtime manager
// applies it to a RUNNING child in place, same PID
// (runtime.sameLaunchShape ignores Type). The case that made it matter: a
// spec with no explicit type and an sd-server binary is
// "custom" under a gateway that predates the stable_diffusion_cpp type and
// "stable_diffusion_cpp" under one that knows it, so a gateway upgrade
// retypes the running child. Without the type in the key, the /props 404
// cached while the child was "custom" kept answering, and the sd document
// was not read until the child restarted. A retyped child is now probed for
// the document its new type names, which is the document a restart would
// read too, since a Type edit does not change the binary. What a wrongly
// set type costs is this pid's cached verdicts, replaced by whatever the new
// type's document says (typically a conclusive 404 and an empty set); the
// gateway keeps the rows it already stored, because an empty set writes no
// row. The probe path needs no place in the key: every probe path is a
// package constant, and an edit to ContextProbePath has no bearing here.
//
// verdicts == (collector.PropsVerdicts{}) is a valid, cached entry here, not
// a zero-value placeholder: it means the probe got a CONCLUSIVE non-answer
// for this pid (a 404, or a well-formed body that simply isn't a llama.cpp
// /props document) -- collector.ProbePropsVerdicts's stable == true case.
// Caching it stops probeRuntimeChildProps from re-asking a question this
// pid's binary can never answer differently, without ever fabricating a
// verdict it did not actually observe. A merely-absent map entry (no key for
// the row's runtimeProbeKey, or a stale pid) is the "never determined, and
// nothing yet says the answer is stable" case, and is NOT the same as a
// present entry holding the zero value.
//
// This cache exists SEPARATELY from runtimeCtxCache on purpose (step 2 of
// task 4): a context-probe cache hit is proof only that the CONTEXT probe
// succeeded on this PID generation, never that the capability verdict was
// ever established -- see probeRuntimeChildProps.
type runtimeCapabilityEntry struct {
	pid      int
	specType string
	model    string
	source   string
	verdicts collector.PropsVerdicts
}

// probeRuntimeChild fills rs's probe-RESULT fields (ActiveRequests,
// QueueDepth, ContextSize) for one StateRunning child with a live port
// (Task 9, design spec §7/§9: context size once per child lifetime + live
// request metrics every cycle, on the existing per-runtime telemetry
// channel), plus (Task 2) rs.MetricsProbe/rs.ContextProbe: each is exactly
// one of "ok" (probe succeeded), "unreachable" (a path was configured but
// the SSRF guard rejected it, the probe errored, or -- context only -- the
// probe returned a non-positive size), "na" (no path was configured for
// this child at all), or -- context only -- "router" (the endpoint answered
// with a llama.cpp multi-model router dummy that has no measurable context;
// issue #55, distinguished so it does not read as a broken server). These
// make a forgotten runtime flag (e.g. llama.cpp
// started without --metrics) visible instead of silently reading as an
// idle 0. client is shared across all children probed this cycle.
//
// Metrics are scraped every call. Context is probed at most once per child
// lifetime: a cache hit for the row's runtimeProbeKey with the SAME st.PID,
// st.Type, st.ContextProbePath, and probe model reuses the stored size (and
// reports "ok" -- a cached size means a prior probe on this exact generation already
// succeeded); a PID mismatch (the child restarted), a
// Type/ContextProbePath/Model mismatch (the runtime manager's config
// reconciliation changed a RUNNING spec's probe config, or repointed it at a
// different model, without restarting the process), or a cache miss all
// re-probe. Model joined the cache key in #54, alongside the fix that
// finally lets an ollama-typed spec's context probe succeed at all: its
// POST body carries the model (probeModel), so a config edit that only
// changes the model (same PID, same Type, same ContextProbePath -- e.g. `ollama serve`
// repointed at a different model) must still force a re-probe, or the cache
// would keep answering with the PREVIOUS model's context length. A failed
// metrics or context probe is logged at debug and leaves the corresponding
// numeric field(s) at zero -- it never fails the collect cycle. A
// context-probe FAILURE, and a context-probe SUCCESS that returns a
// non-positive size (effectively "unknown" -- a JSON field present but
// literally 0, or smaller), are both deliberately never cached, so a
// transient condition (e.g. the child's HTTP server still warming up) is
// retried next cycle instead of sticking at 0 forever.
//
// The capability half (probeRuntimeChildProps) runs for every type but one:
//
//   - "vllm_sr": no capability probe at all -- the vLLM Semantic Router
//     worker serves no /props and no capability document, so a probe would
//     spend a request to learn nothing. Its context probe still runs (the
//     /v1/models read is also where its api_version comes from).
//   - "sglang" and "sglang_omni": no /props either -- neither serves it.
//     (The agent never imports the gateway's routing package; these are
//     literal copies of its type strings.)
func (a *Agent) probeRuntimeChild(ctx context.Context, client *http.Client, st runtimectl.Status, rs *sample.RuntimeSample) {
	base := "http://127.0.0.1:" + strconv.Itoa(st.Port)
	// A spec with a token authenticates every probe below (#424): a keyed
	// child (Strata, an api-key'd llama-server) answers 401 on everything but
	// its health path otherwise. The context and capability probes read the
	// credential from ctx; the metrics scrape takes the same pair explicitly.
	authHeader, authValue := childProbeAuth(st)
	ctx = collector.WithProbeAuth(ctx, authHeader, authValue)

	rs.MetricsProbe = probeRuntimeChildMetrics(ctx, client, base, authHeader, authValue, st, rs)
	rs.ContextProbe = a.probeRuntimeChildContext(ctx, client, base, st, rs)
	if st.Type == "vllm_sr" || st.Type == "sglang" || st.Type == "sglang_omni" {
		// No capability probe: the vLLM Semantic Router worker and the SGLang
		// servers serve no /props and no capability document, so nothing is
		// requested and nothing is sent.
		return
	}
	a.probeRuntimeChildProps(ctx, client, base, st, rs)
}

// childProbeAuth is the credential header the agent's own probes of st's
// child send: none for a spec without a token (today's behaviour), else the
// token in the spec's effective header -- "Authorization: Bearer <token>" when
// the spec names no header, the raw token under a named one, exactly as the
// gateway authenticates its own requests to the child (provider's
// setUpstreamAuth).
func childProbeAuth(st runtimectl.Status) (header, value string) {
	if st.APIToken == "" {
		return "", ""
	}
	if st.APITokenHeader != "" {
		return st.APITokenHeader, st.APIToken
	}
	return "Authorization", "Bearer " + st.APIToken
}

// probeRuntimeChildMetrics runs probeRuntimeChild's metrics-scrape half and
// returns the reachability state to store on rs.MetricsProbe. It fills
// rs.ActiveRequests/rs.QueueDepth only on a successful scrape, exactly as
// probeRuntimeChild did inline before this was split out to match the context
// half's shape -- the debug logging and the never-fatal behaviour are unchanged.
//
// Defense-in-depth SSRF guard (the portal validates these paths on write; this
// is the second layer): a metrics path is only ever appended to the loopback
// base, so an unsafe one -- @userinfo, //authority, a scheme, whitespace --
// could re-parse the URL's Host off-loopback. Skip the probe rather than dial
// it, and report it as unreachable: a path IS configured, it just cannot be
// used.
//
// authHeader/authValue are the credential probeRuntimeChild computed once
// (childProbeAuth); an empty header sends none.
func probeRuntimeChildMetrics(ctx context.Context, client *http.Client, base, authHeader, authValue string, st runtimectl.Status, rs *sample.RuntimeSample) string {
	if st.MetricsPath == "" {
		return "na"
	}
	if !collector.SafeProbePath(st.MetricsPath) {
		slog.Debug("skipping unsafe probe path", "spec_id", st.SpecID, "kind", "metrics", "path", st.MetricsPath)
		return "unreachable"
	}
	cctx, cancel := context.WithTimeout(ctx, collectTimeout)
	active, queue, err := collector.NewPromScraper(base+st.MetricsPath, client, authHeader, authValue).Scrape(cctx)
	cancel()
	if err != nil {
		slog.Debug("runtime metrics probe failed", "spec_id", st.SpecID, "err", err)
		return "unreachable"
	}
	rs.ActiveRequests = active
	rs.QueueDepth = queue
	return "ok"
}

// probeRuntimeChildContext runs probeRuntimeChild's context-probe half and
// returns the reachability state to store on rs.ContextProbe. It also fills
// rs.ContextSize on a cache hit or a successful (size>0) probe, exactly as
// probeRuntimeChild did inline before this was split out for readability --
// the caching semantics (keyed on the row's runtimeProbeKey, invalidated by a
// PID/Type/path/model change -- model joined the key in #54, see
// runtimeCtxEntry), the
// deliberate non-caching of a probe error or a non-positive size, and the
// debug logging are all unchanged.
func (a *Agent) probeRuntimeChildContext(ctx context.Context, client *http.Client, base string, st runtimectl.Status, rs *sample.RuntimeSample) string {
	if st.ContextProbePath == "" {
		return "na"
	}
	if !collector.SafeProbePath(st.ContextProbePath) {
		slog.Debug("skipping unsafe probe path", "spec_id", st.SpecID, "kind", "context", "path", st.ContextProbePath)
		return "unreachable"
	}
	key, model := runtimeProbeKey(st), probeModel(st)
	if entry, ok := a.runtimeCtxCache[key]; ok && entry.pid == st.PID &&
		entry.specType == st.Type && entry.contextProbePath == st.ContextProbePath &&
		entry.model == model {
		// A cached size means a prior probe on this exact (pid, type, path,
		// model) generation already succeeded.
		rs.ContextSize = entry.size
		rs.RuntimeAPIVersion = entry.apiVersion
		return "ok"
	}
	cctx, cancel := context.WithTimeout(ctx, collectTimeout)
	info, err := collector.ProbeContextInfo(cctx, client, base, st.Type, st.ContextProbePath, model)
	cancel()
	size := info.Size
	// A vllm_sr api_version is reported whenever the body was read, even when
	// no context size came out of it; it is cached only with a real size.
	rs.RuntimeAPIVersion = info.APIVersion
	if errors.Is(err, collector.ErrRouterMode) {
		// llama.cpp router mode: /props answered with the router dummy
		// ("role": "router", n_ctx 0). Report the mode itself rather than
		// collapse it onto "unreachable", where it would be indistinguishable
		// from a broken server (issue #55). No size is recorded; the per-model
		// context lives behind /v1/models with a ?model= selector, not here.
		return "router"
	}
	if err != nil {
		slog.Debug("runtime context probe failed", "spec_id", st.SpecID, "err", err)
		return "unreachable"
	}
	if size <= 0 {
		// A non-positive size is effectively "unknown" (a JSON field present
		// but literally 0, or any parse yielding <= 0) -- treat it like a
		// failed probe: do not cache it as final, so it is retried next
		// cycle instead of sticking at 0 forever. rs.ContextSize stays at
		// its zero value.
		slog.Debug("runtime context probe returned non-positive size, not caching", "spec_id", st.SpecID, "size", size)
		return "unreachable"
	}
	if a.runtimeCtxCache == nil {
		a.runtimeCtxCache = make(map[string]runtimeCtxEntry)
	}
	a.runtimeCtxCache[key] = runtimeCtxEntry{
		pid:              st.PID,
		specType:         st.Type,
		contextProbePath: st.ContextProbePath,
		model:            model,
		size:             size,
		apiVersion:       info.APIVersion,
	}
	rs.ContextSize = size
	rs.RuntimeAPIVersion = info.APIVersion
	return "ok"
}

// runtimeProbeKey is the key a status row's probe results are cached under:
// the row's instance key (runtimectl.InstanceKey) -- its SpecID for instance 0,
// which is every row of a spec that never replicates, and "SpecID#k" for
// instance k. A replicable spec reports one row per instance (#340), each its
// own process with its own pid, so under SpecID alone two instances would
// overwrite each other's entry on every cycle -- the pid never matching -- and
// both children would be probed again each time, each answer briefly passing
// for the other instance's. The keys stay bounded as before: an index is at
// most runtimectl.MaxInstanceIndex, and a retired instance's key is the one its
// successor at that index reuses.
func runtimeProbeKey(st runtimectl.Status) string {
	return runtimectl.InstanceKey(st.SpecID, st.Instance)
}

// probeModel is the model a probe names to st's child: the BASE upstream model,
// also on the row of a further instance (#340), whose Model is its instance
// address "m#k". Every instance's child is launched with the base name -- the
// router hands it that name in place of the address on every request -- so the
// address is a model it does not know: Ollama's /api/show would be asked about
// a model it does not serve, and audio.cpp's listing has no entry for it.
func probeModel(st runtimectl.Status) string {
	return runtimectl.InstanceBase(st.Model, st.Instance)
}

// gatewayDeclares reports whether the gateway declares name, as of the last
// time the agent asked. It asks at most once per
// gatewayFeatureRecheckInterval and answers every other call, for every
// child, from that answer (a.gatewayFeatureMemo), so a change on the gateway
// -- an upgrade that starts declaring name, or a rollback that stops -- is
// seen on the first call once the interval has passed, not sooner.
//
// A nil source (an agent built without one) reads as "not declared", and so
// does an error returned by the source, so the agent falls back to the
// behaviour an older gateway expects. The production
// runtimectl.FeaturesClient returns no such error: it answers a failed
// fetch with the last known-good set and a nil error. An answer read off an
// error is remembered for the interval like any other, so a failing source
// is not asked on every call either.
//
// The question is a gateway round trip made on the collect loop, so it is
// bounded by collectTimeout like every per-child call there: a slow or
// black-holed gateway must not stall the loop for the features client's own
// HTTP timeout. A question cut short is not a failure for
// runtimectl.FeaturesClient, whose Fetch answers it with the last known-good
// set and a nil error.
func (a *Agent) gatewayDeclares(ctx context.Context, name string) bool {
	if a.gatewayFeatures == nil {
		return false
	}
	now := a.clock()
	a.gatewayFeatureMu.Lock()
	m := a.gatewayFeatureMemo
	a.gatewayFeatureMu.Unlock()
	if !m.fetched || now.Sub(m.fetchedAt) >= gatewayFeatureRecheckInterval {
		// The fetch runs outside the lock: two askers may fetch at once, which
		// costs one extra conditional GET and never a wrong answer.
		m = gatewayFeatureMemo{names: a.fetchGatewayFeatures(ctx), fetchedAt: now, fetched: true}
		a.gatewayFeatureMu.Lock()
		a.gatewayFeatureMemo = m
		a.gatewayFeatureMu.Unlock()
	}
	return slices.Contains(m.names, name)
}

// fetchGatewayFeatures asks the gateway for its declared feature set once,
// bounded by collectTimeout (see gatewayDeclares). An error reads as an empty
// set.
func (a *Agent) fetchGatewayFeatures(ctx context.Context) []string {
	fctx, cancel := context.WithTimeout(ctx, collectTimeout)
	defer cancel()
	names, err := a.gatewayFeatures.Fetch(fctx)
	if err != nil {
		slog.Debug("gateway features fetch failed; treating every feature as not declared until the next check", "error", err)
		return nil
	}
	return names
}

// clock is a.now, or time.Now for an Agent built without NewFromDeps.
func (a *Agent) clock() time.Time {
	if a.now == nil {
		return time.Now()
	}
	return a.now()
}

// probeRuntimeChildProps fills rs.LiveProgressSupport and rs.Capabilities
// with every verdict ONE document yields for st: the live-progress-
// capability verdict, task 4's agent-side half of issue #51 (the gateway's
// half is detectLiveProgressSupport in
// gateway/backend/internal/provider/model_info.go; collector.
// detectLiveProgressSupport is a DELIBERATE duplicate of that exact rule --
// see its doc comment -- and the two must never drift), and, since #49-2,
// the capability verdict set (collector.detectCapabilities, the same
// duplication precedent against gateway/backend's own copy). Both verdict
// kinds ride the SAME single fetch -- the whole point of widening the probe
// was that a child is never asked a second time just to answer a second
// question.
//
// WHICH of four documents is read is what st.Type decides here (and, for
// two of them, whether the gateway lets it be sent at all -- see the gate
// below). A "vllm_sr" child never reaches this function: probeRuntimeChild
// skips the capability probe for it.
//
//   - "ollama": collector.ProbeOllamaVerdicts POSTs /api/show with
//     {"model": <probeModel>} (#54). Ollama serves no /props at all, so probing
//     it would spend a round trip to learn nothing; its capability array is
//     the only surface there is. That verdict set carries capabilities only
//     -- its LiveProgress is ALWAYS "", because Ollama exposes no
//     timings_per_token-style surface and an unknown must never become a
//     denial (see ProbeOllamaVerdicts' own doc).
//   - "stable_diffusion_cpp": collector.ProbeSdcppVerdicts GETs
//     collector.SdcppCapabilitiesPath ("/sdcpp/v1/capabilities"). Its
//     supported_modes list is exhaustive, so it answers the image
//     capability as "yes" or "no" and nothing else; its LiveProgress is
//     ALWAYS "", because sd-server has no timings surface.
//   - "audio_cpp": collector.ProbeAudioCppVerdicts GETs
//     collector.AudioCppModelsPath ("/v1/models"), audio.cpp's only
//     capability signal: each listed model carries a task, and the entry for
//     the probe model (probeModel -- the base model, on an instance's row too)
//     answers the speech and transcription capabilities as "yes" or
//     "no" and, for an asr model, the transcription_streaming capability from
//     its mode (for a tts or clon model, speech_streaming from its mode),
//     and nothing else; its LiveProgress is ALWAYS "", because audio.cpp has no
//     timings surface.
//   - EVERY other type, "custom" INCLUDED: collector.ProbePropsVerdicts
//     GETs collector.LiveProgressProbePath ("/props").
//
// That last branch is deliberately a default, not a list of types -- it
// names no type and does not care whether st.ContextProbePath is even set
// -- and the reason it must stay that way is unchanged by the three named
// branches above: routing.DeriveProbePaths gives a "custom"-typed spec no
// context path at all, and "custom" is the type-detection FALLBACK, so a
// custom-typed llama.cpp child -- exactly the case a type-based rule refuses
// -- would never be probed for this capability if this half were type-gated
// too. A type may therefore be claimed by name only when its binary serves
// no /props, so that claiming it loses nothing a /props probe could have
// found: Ollama serves none, and neither does sd-server or audio.cpp.
// "custom" can never be claimed, whatever binary it turns out to run, or
// that fallback loses its probe. One extra loopback request per child
// lifetime once a verdict set is cached; there is no SSRF guard to apply to
// any of these paths (unlike MetricsPath/ContextProbePath, all are package
// constants, never operator/config-supplied).
//
// The gate: a gateway can know the stable_diffusion_cpp spec type and still
// not accept the sdcpp_capabilities source, and it drops the capability rows
// of every sample that names a source it does not accept. A
// stable_diffusion_cpp child is therefore probed only while the gateway
// declares gatewayFeatureCapabilitySourceSdcpp (gatewayDeclares: a nil
// feature source, or an error returned by it, reads as "not declared"; the
// production FeaturesClient answers a failed fetch with the last known-good
// set instead). While it does not, NOTHING is probed and NOTHING is cached,
// so a gateway upgrade takes effect without restarting the child. The
// /props fallback is no substitute: sd-server serves no /props, so it would
// say nothing anyway. An audio_cpp child is gated the same way on its own
// feature, gatewayFeatureCapabilitySourceAudioCpp, for the audiocpp_models
// source: the two features are independent, and declaring one opens nothing
// for the other.
//
// The gateway's answer is memoized for gatewayFeatureRecheckInterval (30s)
// and shared by every child, so the agent asks at most once per interval
// however many sd children wait on the gate, and an upgrade is picked up on
// the first collect cycle once that interval has passed since the last
// question. The round trip that does happen runs on the collect loop, so
// gatewayDeclares bounds it by collectTimeout, the same bound as the child
// probe that may follow it.
//
// The gate is re-checked on a cache hit too, for an entry whose source is
// sdcpp_capabilities or audiocpp_models: a verdict cached while the gateway
// declared the source is not sent while it no longer does (a rollback),
// since that gateway would drop the sample's capability rows with a warning
// every cycle. The entry is kept and sent again once the gateway declares
// the source again, without asking the child. Inside the memo's interval
// that re-check costs nothing; no other source, and no other type, consults
// the gateway at all.
//
// Caching policy -- STABLE vs TRANSIENT, not "determined" vs "undetermined":
//
// A naive cache keyed only on whether a verdict was determined ("supported"/
// "unsupported" cache, "" never caches) means every child whose document
// yields nothing determinable (vLLM/TGI, or an Ollama build whose /api/show
// declares no capability at all) re-asks for it once per collect cycle,
// forever, for a question whose answer cannot change while that pid lives
// -- a permanent per-cycle cost, not a one-time one. The fix caches on WHY
// no verdict came back, using the probe's stable return
// (collector.ProbePropsVerdicts, collector.ProbeOllamaVerdicts,
// collector.ProbeSdcppVerdicts and collector.ProbeAudioCppVerdicts all
// answer to one identical conclusive/transient contract):
//
//   - STABLE (a real "supported"/"unsupported" verdict and/or real
//     capability verdicts, OR a zero-value collector.PropsVerdicts{} that is
//     conclusive -- a 404, or a well-formed body that simply isn't a
//     llama.cpp /props document): that fact cannot change while st.PID's
//     process keeps running, because the binary behind it does not change.
//     Cache it -- zero value included -- in runtimeCapabilityCache, keyed
//     and invalidated like runtimeCtxCache (a changed st.PID, st.Type or
//     probe model re-arms the question -- see runtimeCapabilityEntry for why
//     the type and the model have to be in that key), so this pid's
//     endpoint is asked at most once per generation, not once per cycle.
//   - TRANSIENT (a connection refused, a timeout, or an unparseable/
//     truncated body): the child may still be warming up, so the SAME
//     silence must not be cached -- retry next cycle, exactly as
//     probeRuntimeChildContext already retries its own failed or
//     non-positive probe rather than sticking at a wrong answer forever.
//
// Do NOT collapse this into "cache every non-empty verdict, retry every
// empty one": that reintroduces the permanent per-cycle /props traffic this
// policy exists to remove. Do NOT collapse it into "cache every verdict
// including every empty one": that would permanently misdiagnose a
// slow-starting child as having no live-progress capability. The two
// failure reasons are why a stable zero-value collector.PropsVerdicts{} is
// cached (via runtimeCapabilityCache) while runtimeCtxCache's cached-size
// path never stores a failure at all -- the two caches answer different
// questions and must not be merged: a cached context size is proof only
// that the CONTEXT probe succeeded on this PID generation, never that the
// capability verdict was ever established (this is also why this cache is
// kept separate from runtimeCtxCache; a lookup here never consults it, and
// vice versa).
//
// The branch also NAMES the probe it took, and that name is reported on the
// wire as sample.Capabilities.Source (#54): the gateway stamps its capability
// rows with it instead of re-deriving the provenance from the spec type it
// pushed. The assignment sits INSIDE each branch on purpose -- the condition
// that picks the endpoint is the same condition that knows its name, so
// there is no second copy of it to drift, here or in the other module.
//
// This never overwrites an already-cached value with a fabricated one:
// rs.LiveProgressSupport, rs.Capabilities and rs.ImageOptions are only ever
// set from a verdict set the probe (or a prior cache write) actually
// produced, and an uncached probe, a stable_diffusion_cpp or audio_cpp child
// the gate skips, or a cached sdcpp_capabilities or audiocpp_models entry the
// gate withholds leaves rs.LiveProgressSupport at its zero value (""), and
// rs.Capabilities and rs.ImageOptions at theirs (nil).
//
// rs.ImageOptions is the stable-diffusion.cpp image options, read from the
// same capability document as the image verdict (collector.PropsVerdicts.
// ImageOptions), cached in the same entry, and therefore behind the same
// capability_source_sdcpp gate on both paths: the cache hit and the cache
// miss both set it after the gate checks above, never before them. No other
// probe sets the collector field, so it stays nil for every other type.
func (a *Agent) probeRuntimeChildProps(ctx context.Context, client *http.Client, base string, st runtimectl.Status, rs *sample.RuntimeSample) {
	key, model := runtimeProbeKey(st), probeModel(st)
	if entry, ok := a.runtimeCapabilityCache[key]; ok && entry.pid == st.PID &&
		entry.specType == st.Type && entry.model == model {
		// A cached verdict set means a prior probe on this exact
		// (pid, type, model) generation already answered conclusively --
		// and entry.source names the probe that answered.
		if entry.source == sample.CapabilitySourceSdcppCapabilities && !a.gatewayDeclares(ctx, gatewayFeatureCapabilitySourceSdcpp) {
			// The gateway no longer accepts this source (a rollback). Send
			// nothing and keep the entry, so the verdict goes out again,
			// without asking the child, once the source is declared again.
			slog.Debug("runtime capability verdict withheld: gateway no longer declares the sdcpp source", "spec_id", st.SpecID)
			return
		}
		if entry.source == sample.CapabilitySourceAudioCppModels && !a.gatewayDeclares(ctx, gatewayFeatureCapabilitySourceAudioCpp) {
			// The same rollback case for the audio.cpp source: send nothing,
			// keep the entry.
			slog.Debug("runtime capability verdict withheld: gateway no longer declares the audiocpp source", "spec_id", st.SpecID)
			return
		}
		rs.LiveProgressSupport = entry.verdicts.LiveProgress
		rs.Capabilities = capabilitiesSample(entry.verdicts.Caps, entry.source)
		rs.ImageOptions = imageOptionsSample(entry.verdicts.ImageOptions)
		return
	}
	if st.Type == "stable_diffusion_cpp" && !a.gatewayDeclares(ctx, gatewayFeatureCapabilitySourceSdcpp) {
		// The gateway cannot accept this child's only document yet. Probe
		// nothing and cache nothing, so a gateway upgrade is picked up once
		// the gate's memo next asks, rather than after the child restarts.
		// sd-server serves no /props, so the fallback document would say
		// nothing anyway.
		slog.Debug("runtime capability probe skipped: gateway does not declare the sdcpp source", "spec_id", st.SpecID)
		return
	}
	if st.Type == "audio_cpp" && !a.gatewayDeclares(ctx, gatewayFeatureCapabilitySourceAudioCpp) {
		// The same for audio.cpp: its /v1/models listing is its only
		// capability document, and the gateway cannot accept the source it
		// would be reported under yet. Probe nothing, cache nothing.
		slog.Debug("runtime capability probe skipped: gateway does not declare the audiocpp source", "spec_id", st.SpecID)
		return
	}
	cctx, cancel := context.WithTimeout(ctx, collectTimeout)
	var (
		verdicts collector.PropsVerdicts
		stable   bool
		source   string
	)
	switch st.Type {
	case "ollama":
		source = sample.CapabilitySourceOllamaAPIShow
		verdicts, stable = collector.ProbeOllamaVerdicts(cctx, client, base, model)
	case "stable_diffusion_cpp":
		source = sample.CapabilitySourceSdcppCapabilities
		verdicts, stable = collector.ProbeSdcppVerdicts(cctx, client, base)
	case "audio_cpp":
		source = sample.CapabilitySourceAudioCppModels
		verdicts, stable = collector.ProbeAudioCppVerdicts(cctx, client, base, model)
	default:
		source = sample.CapabilitySourceLlamaCppProps
		verdicts, stable = collector.ProbePropsVerdicts(cctx, client, base)
	}
	cancel()
	if !stable {
		// Transient: no conclusive answer yet. Do not cache; retry next
		// cycle. rs.LiveProgressSupport stays at its zero value ("").
		slog.Debug("runtime live-progress capability probe undetermined, will retry", "spec_id", st.SpecID)
		return
	}
	if a.runtimeCapabilityCache == nil {
		a.runtimeCapabilityCache = make(map[string]runtimeCapabilityEntry)
	}
	a.runtimeCapabilityCache[key] = runtimeCapabilityEntry{
		pid:      st.PID,
		specType: st.Type,
		model:    model,
		source:   source,
		verdicts: verdicts,
	}
	rs.LiveProgressSupport = verdicts.LiveProgress
	rs.Capabilities = capabilitiesSample(verdicts.Caps, source)
	rs.ImageOptions = imageOptionsSample(verdicts.ImageOptions)
}

// imageOptionsSample converts the collector's decoded image options into
// RuntimeSample.ImageOptions' wire pointer type: nil stays nil (no document
// was read, or the probe is not the stable-diffusion.cpp one, the only one
// that sets collector.PropsVerdicts.ImageOptions), and a non-nil value becomes
// a non-nil wire value, zero or not. The lists are copied, so a sample never
// aliases the cached verdicts it was built from; the sample is rebuilt from
// the cache on every cycle.
//
// It does NOT fold into capabilitiesSample: the options are not keyed
// yes/no verdicts, so they have no place in Capabilities.Verdicts.
func imageOptionsSample(o *collector.SdcppImageOptions) *sample.RuntimeImageOptions {
	if o == nil {
		return nil
	}
	return &sample.RuntimeImageOptions{
		Samplers:      slices.Clone(o.Samplers),
		Schedulers:    slices.Clone(o.Schedulers),
		OutputFormats: slices.Clone(o.OutputFormats),
		Limits: sample.RuntimeImageLimits{
			MinWidth:      o.Limits.MinWidth,
			MaxWidth:      o.Limits.MaxWidth,
			MinHeight:     o.Limits.MinHeight,
			MaxHeight:     o.Limits.MaxHeight,
			MaxBatchCount: o.Limits.MaxBatchCount,
		},
		Defaults: sample.RuntimeImageDefaults{
			Sampler:        o.Defaults.Sampler,
			Scheduler:      o.Defaults.Scheduler,
			OutputFormat:   o.Defaults.OutputFormat,
			NegativePrompt: o.Defaults.NegativePrompt,
			Steps:          o.Defaults.Steps,
			ClipSkip:       o.Defaults.ClipSkip,
			Seed:           o.Defaults.Seed,
			Width:          o.Defaults.Width,
			Height:         o.Defaults.Height,
			CFG:            o.Defaults.CFG,
		},
	}
}

// capabilitiesSample converts one probe's collector.Capabilities into
// RuntimeSample.Capabilities' wire pointer type: each of the ten named
// fields (vision, video, audio, tools, image, speech, transcription,
// transcription_streaming, speech_clone, speech_streaming) becomes one
// CapabilityVerdict entry keyed by its name, every Extra name becomes a "yes" entry (a reported extra capability is
// a positive assertion), and an empty ("" -- undetermined) field is skipped
// entirely rather than carried as an entry, mirroring the store's
// row-absence-means-unknown model.
//
// source is the caller's answer to "which probe produced this document" (a
// sample.CapabilitySource* constant), carried onto the wrapper so the
// gateway attributes its rows to the probe that ran rather than inferring
// it -- see probeRuntimeChildProps. It is set even for an all-empty verdict
// set: "this detector ran and determined nothing" is strictly more than
// "something determined nothing", and it costs no row either way (the
// gateway writes none for an empty set).
//
// THE EMISSION ORDER IS LOAD-BEARING, not a formatting choice: on the gateway
// side the ingest folds this list into capability rows and keeps the FIRST
// entry for a given name, dropping every later one -- so a name that appears
// both as a structured field and in Extra resolves to the STRUCTURED answer.
// The ten named fields therefore go first and Extra after; swapping the two
// blocks silently hands the open list the last word.
//
// Always returns a non-nil pointer whose Verdicts is itself non-nil (though
// possibly empty), even when every field is "" (nothing determined): that
// all-empty Verdicts is the "detection ran, found nothing" wire value,
// distinct from the nil probeRuntimeChildProps leaves in place for an
// uncached, undetermined probe -- see sample.RuntimeSample.Capabilities' own
// doc comment for why that distinction is load-bearing.
func capabilitiesSample(c collector.Capabilities, source string) *sample.Capabilities {
	verdicts := make([]sample.CapabilityVerdict, 0, 10+len(c.Extra))
	if c.Vision != "" {
		verdicts = append(verdicts, sample.CapabilityVerdict{Name: "vision", Verdict: c.Vision})
	}
	if c.Video != "" {
		verdicts = append(verdicts, sample.CapabilityVerdict{Name: "video", Verdict: c.Video})
	}
	if c.Audio != "" {
		verdicts = append(verdicts, sample.CapabilityVerdict{Name: "audio", Verdict: c.Audio})
	}
	if c.Tools != "" {
		verdicts = append(verdicts, sample.CapabilityVerdict{Name: "tools", Verdict: c.Tools})
	}
	if c.Image != "" {
		verdicts = append(verdicts, sample.CapabilityVerdict{Name: "image", Verdict: c.Image})
	}
	if c.Speech != "" {
		verdicts = append(verdicts, sample.CapabilityVerdict{Name: "speech", Verdict: c.Speech})
	}
	if c.Transcription != "" {
		verdicts = append(verdicts, sample.CapabilityVerdict{Name: "transcription", Verdict: c.Transcription})
	}
	// transcription_streaming refines transcription, so it is stated only
	// beside a transcription "yes": a model that does not transcribe has no
	// answer on it, not even a "no" (the gateway holds the same rule when it
	// folds a direct audio_cpp app's verdicts into rows). The audio.cpp probe
	// already sets it for an asr model alone; this keeps the emission itself
	// from putting the name on any other.
	if c.TranscriptionStreaming != "" && c.Transcription == "yes" {
		verdicts = append(verdicts, sample.CapabilityVerdict{Name: "transcription_streaming", Verdict: c.TranscriptionStreaming})
	}
	// speech_clone refines speech the same way: it says whether a speech model
	// synthesises only in a reference voice, so it is stated only beside a
	// speech "yes". A model that does not synthesise has no answer on it, not
	// even a "no". The audio.cpp probe already sets it for a tts or clone model
	// alone; this keeps the emission itself from putting the name on any other.
	if c.SpeechClone != "" && c.Speech == "yes" {
		verdicts = append(verdicts, sample.CapabilityVerdict{Name: "speech_clone", Verdict: c.SpeechClone})
	}
	// speech_streaming refines speech the same way transcription_streaming
	// refines transcription: it says whether a speech model streams its audio,
	// so it is stated only beside a speech "yes". A model that does not
	// synthesise has no answer on it, not even a "no". The audio.cpp probe
	// already sets it for a tts or clone model alone; this keeps the emission
	// itself from putting the name on any other.
	if c.SpeechStreaming != "" && c.Speech == "yes" {
		verdicts = append(verdicts, sample.CapabilityVerdict{Name: "speech_streaming", Verdict: c.SpeechStreaming})
	}
	for _, name := range c.Extra {
		verdicts = append(verdicts, sample.CapabilityVerdict{Name: name, Verdict: "yes"})
	}
	return &sample.Capabilities{Verdicts: verdicts, Source: source}
}

// publishHostInfo hands the runtime owner this cycle's device totals and
// available RAM (see hostInfoSink), converting bytes to MB here with a plain
// truncating division so a sub-MB remainder is never rounded into capacity that
// is not there. It does nothing without a sink.
//
// The two figures are deliberately NOT treated alike when a read fails:
//
//   - GPU totals are last-known-good. A device's total memory is static, but
//     the collector that reads it (nvidia-smi) is a subprocess that does time
//     out. Pushing an empty set after one failed cycle would drop every
//     detected VRAM budget and leave admission unconstrained until the next
//     good read -- exactly the over-admission the budgets exist to prevent. So
//     the totals from every earlier cycle are kept, and a GPU is updated only
//     when this cycle reports a positive total for it (an N/A field parses to
//     0, which is "no reading", not "a device with no memory").
//   - Available RAM is live or nothing. It changes second to second, so a
//     stale figure is worse than an honest 0, which the consumer reads as
//     unknown. It is set only from this cycle's host read.
func (a *Agent) publishHostInfo(s *sample.Sample) {
	if a.hostInfo == nil {
		return
	}
	for _, g := range s.GPUs {
		a.noteGPUTotal(gpuKeyOf(g.Vendor, g.Index), g.MemTotalBytes)
	}
	var availableBytes int64
	if s.Host != nil {
		availableBytes = s.Host.MemAvailableBytes
	}
	a.pushHostInfo(availableBytes)
}

// seedHostInfo is publishHostInfo's boot-time counterpart: it pushes the device
// totals from the static hardware inventory Run has just collected, before Run
// triggers the first runtime reconciliation.
//
// That ordering is the point. The first reconciliation (Driver.Sync ->
// Manager.Apply) admits every pinned and force_running spec, and Run triggers
// it before its first collectOnce -- the first place a live sample exists. With
// no seed those always-on specs would be admitted against the zero HostInfo (no
// detected budgets), silently bypassing default-on VRAM enforcement for exactly
// the specs that start at boot, and two of them that together exceed the card
// would both launch. The inventory already carries each GPU's index and total
// memory, so the totals are known before the sync; the first collectOnce, about
// a second later, refreshes them.
//
// No available-RAM figure is seeded: the inventory has none, so it goes out as
// 0 = unknown (the same "no reading" a failed host read produces) and
// collectOnce fills it in.
func (a *Agent) seedHostInfo(hw *sample.SystemReport) {
	if a.hostInfo == nil || hw == nil {
		return
	}
	for _, g := range hw.GPUs {
		a.noteGPUTotal(gpuKeyOf(g.Vendor, g.Index), g.MemoryTotalBytes)
	}
	a.vulkan = vulkanMapFromReport(hw)
	a.pushHostInfo(0)
}

// vulkanMapFromReport is the runtime's view of the report's Vulkan mapping:
// each GPU with a known ordinal, keyed like every runtime GPU map, plus the
// total Vulkan device count (which includes CPU devices).
func vulkanMapFromReport(hw *sample.SystemReport) runtimectl.VulkanMap {
	m := runtimectl.VulkanMap{DeviceCount: hw.VulkanDeviceCount}
	for _, g := range hw.GPUs {
		if g.VulkanOrdinal == nil {
			continue
		}
		if m.Ordinals == nil {
			m.Ordinals = make(map[runtimectl.GPUKey]int)
		}
		m.Ordinals[gpuKeyOf(g.Vendor, g.Index)] = *g.VulkanOrdinal
	}
	return m
}

// gpuKeyOf is the runtime's key for a GPU a collector reported: its vendor
// (the wire value, parsed by runtimectl.ParseGPUVendor; an unknown or empty
// one is GPUVendorNone) and its index.
func gpuKeyOf(vendor string, index int) runtimectl.GPUKey {
	return runtimectl.GPUKey{Vendor: runtimectl.ParseGPUVendor(vendor), Index: index}
}

// noteGPUTotal records a GPU's total memory (bytes in, MB stored, truncating)
// as its last-known total, ignoring a total that is not positive -- an N/A
// field parses to 0, which is "no reading", never "a device with no memory".
// Keyed by vendor and index, so two vendors' card 0 never overwrite each
// other (#434).
func (a *Agent) noteGPUTotal(key runtimectl.GPUKey, totalBytes int64) {
	const bytesPerMB = 1024 * 1024
	mb := int(totalBytes / bytesPerMB)
	if mb <= 0 {
		return
	}
	if a.gpuTotalsMB == nil {
		a.gpuTotalsMB = make(map[runtimectl.GPUKey]int)
	}
	a.gpuTotalsMB[key] = mb
}

// pushHostInfo hands the sink the last-known GPU totals plus the given
// available-RAM reading (bytes; 0 = unknown), truncated to whole MB.
func (a *Agent) pushHostInfo(availableBytes int64) {
	const bytesPerMB = 1024 * 1024
	hi := runtimectl.HostInfo{MemAvailableMB: int(availableBytes / bytesPerMB)}
	if len(a.gpuTotalsMB) > 0 {
		// A copy, so the sink (and the owner behind it) never shares the
		// map this loop keeps editing.
		hi.GPUTotalsMB = maps.Clone(a.gpuTotalsMB)
	}
	hi.Vulkan = a.vulkan
	a.hostInfo.SetHostInfo(hi)
}

// collectOnce builds one sample from the host, GPU, and scrape collectors and
// pushes it. Each collector failure is logged and skipped so a partial sample
// still ships; a push failure is logged but not returned (the loop keeps going).
// Nothing logged here includes the token.
func (a *Agent) collectOnce(ctx context.Context) {
	slog.Debug("collect cycle start")
	s := sample.Sample{
		ReportedAt:   time.Now().UTC(),
		AgentVersion: Version,
		OS:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		// Feature negotiation (design spec §9): declare what this agent
		// binary can do so the gateway can gate agent-only behavior (e.g.
		// runtime_manager) on name equality instead of guessing from
		// AgentVersion.
		Capabilities: capabilitiesJSON(a.cfg),
	}
	if a.host != nil {
		cctx, cancel := context.WithTimeout(ctx, collectTimeout)
		h, err := a.host.Collect(cctx)
		cancel()
		if err != nil {
			slog.Warn("host collect failed", "err", err)
		} else {
			s.Host = h
		}
	}
	if a.power != nil && s.Host != nil {
		// Power scalars ride on the host section. Best-effort: a collector error
		// never fails the sample (bounded by the same collectTimeout as the others).
		cctx, cancel := context.WithTimeout(ctx, collectTimeout)
		cpu, system, err := a.power.Collect(cctx)
		cancel()
		if err != nil {
			slog.Debug("power collect failed", "err", err)
		} else {
			s.Host.CPUPowerW = cpu
			s.Host.SystemPowerW = system
			slog.Debug("power collected", "cpu_w", wattsLog(cpu), "system_w", wattsLog(system))
		}
	}
	if a.temp != nil && s.Host != nil {
		// CPU temperature rides on the host section, same best-effort contract as
		// power: a collector error/unavailability never fails the sample.
		cctx, cancel := context.WithTimeout(ctx, collectTimeout)
		temp, err := a.temp.Collect(cctx)
		cancel()
		if err != nil {
			slog.Debug("temp collect failed", "err", err)
		} else {
			s.Host.CPUTempC = temp
			slog.Debug("temp collected", "cpu_temp_c", tempLog(temp))
		}
	}
	for _, g := range a.gpus {
		// A wedged GPU CLI (e.g. nvidia-smi during a driver/GPU fault) must not
		// hang the single-goroutine loop forever: bound each collect so
		// exec.CommandContext kills the child and the loop advances to the next
		// tick, still shipping host + the other collectors' data.
		cctx, cancel := context.WithTimeout(ctx, collectTimeout)
		gpus, err := g.Collect(cctx)
		cancel()
		if err != nil {
			slog.Warn("gpu collect failed", "collector", g.Name(), "err", err)
			continue
		}
		s.GPUs = append(s.GPUs, gpus...)
	}
	if dirs := a.cfg.DiskDirs(); a.disks != nil && len(dirs) > 0 {
		// Best-effort and bounded like the other collectors: a wedged mount
		// (a hung network filesystem) must not stall the loop.
		cctx, cancel := context.WithTimeout(ctx, collectTimeout)
		s.Disks = a.disks.Collect(cctx, dirs)
		cancel()
	}
	a.telemetryGPUs = a.telemetryGPUs[:0]
	for _, g := range s.GPUs {
		a.telemetryGPUs = append(a.telemetryGPUs, gpuKeyOf(g.Vendor, g.Index))
	}
	// Publish the hardware half of this sample to the runtime owner NOW,
	// before the scrape/model-status/runtime-probe steps below: those can take
	// seconds, and admission should not wait on them for numbers already in
	// hand.
	a.publishHostInfo(&s)
	if a.scraper != nil {
		cctx, cancel := context.WithTimeout(ctx, collectTimeout)
		active, queue, err := a.scraper.Scrape(cctx)
		cancel()
		if err != nil {
			slog.Warn("metrics scrape failed", "err", err)
		} else {
			s.ActiveRequests = active
			s.QueueDepth = queue
		}
	}
	if a.loaded != nil && a.loaded.Available() {
		cctx, cancel := context.WithTimeout(ctx, collectTimeout)
		models, err := a.loaded.Collect(cctx)
		cancel()
		if err != nil {
			slog.Warn("model-status scrape failed", "err", err)
		} else {
			s.LoadedModels = models
		}
	}
	// Agent-managed model runtime (Task 18, design spec §7/§9): when a
	// runtime driver is installed AND currently negotiated active, its
	// Status() is AUTHORITATIVE for both Runtimes and LoadedModels -- this
	// deliberately overrides whatever the a.loaded model-status scraper
	// above just set, per the design's own "the gateway treats a fresh
	// agent report as authoritative" contract applied consistently to the
	// runtime feature's own source of truth.
	//
	// Fix round 1, I3: the gate is Active(), NOT merely "a.runtimeDriver !=
	// nil". main.go now constructs the driver UNCONDITIONALLY (no more
	// one-shot startup probe that used to decide this forever), so a
	// non-nil driver no longer implies the feature is doing anything right
	// now -- gating the LoadedModels override on existence alone would wipe
	// a non-runtime (or not-yet-negotiated, or currently-drained) agent's
	// REAL loaded-model list with an empty one. Active() reflects the
	// driver's own last Sync outcome, re-checked on every call, so this
	// self-heals exactly when negotiation does. A nil driver (still
	// possible: a test, or a hypothetical build that never wires one)
	// short-circuits before even calling Active(), which is what keeps
	// Runtimes completely absent -- nil, thus omitted by the sample's
	// omitempty tag, exactly like ProxyRoutes above -- for every agent
	// that never wires the feature at all: the no-op invariant this whole
	// feature is built around.
	if a.runtimeDriver != nil && a.runtimeDriver.Active() {
		// Read the acknowledgement BEFORE the statuses, deliberately.
		// Both are separate reads of a manager that another goroutine may
		// Apply to in between, so one of the two orders has to be chosen.
		// This one can only ever pair a document with statuses at least as
		// NEW as it -- so a consumer waiting for its own document to be
		// acknowledged is never handed that ETag alongside the previous
		// document's states. The other order carries exactly that risk,
		// and no compensating benefit.
		s.RuntimeConfigAppliedETag = a.appliedConfigETag()
		statuses := a.runtimeDriver.Status()
		var loaded []string
		if len(statuses) > 0 {
			runtimes := make([]sample.RuntimeSample, 0, len(statuses))
			// M5-pattern private transport, keep-alives disabled (mirrors
			// manager.go's pollHealth client): these loopback ports are
			// OS-assigned and recyclable, so a keep-alive connection left
			// open past a child's restart could otherwise be reused against
			// a completely different process later assigned the same port.
			// One client for every child probed this cycle -- cheap to
			// build, and each probe already carries its own short timeout.
			probeClient := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
			for _, st := range statuses {
				rs := sample.RuntimeSample{
					SpecID:    st.SpecID,
					Model:     st.Model,
					Instance:  st.Instance,
					StartupMS: st.StartupMS,
					State:     string(st.State),
					Since:     st.Since,
					PID:       st.PID,
					Port:      st.Port,
					InFlight:  st.InFlight,
					Restarts:  st.Restarts,
				}
				if len(st.MeasuredVRAM) > 0 {
					gpus := make([]sample.RuntimeGPUSample, 0, len(st.MeasuredVRAM))
					for k, mb := range st.MeasuredVRAM {
						gpus = append(gpus, sample.RuntimeGPUSample{Vendor: string(k.Vendor), Index: k.Index, VRAMMeasuredMB: mb})
					}
					// map iteration order is unspecified; sort by (vendor,
					// index) so the wire order is deterministic (easier to
					// diff/read, and avoids flaky-looking test assertions
					// downstream).
					sort.Slice(gpus, func(i, j int) bool {
						if gpus[i].Vendor != gpus[j].Vendor {
							return gpus[i].Vendor < gpus[j].Vendor
						}
						return gpus[i].Index < gpus[j].Index
					})
					rs.GPUs = gpus
				}
				// Spec-level, so it does not ride gpus[]. 0 is the unknown
				// sentinel (never "needs no RAM") and omitempty drops it from
				// the wire; no clamp is needed here because the manager only
				// ever stores a strictly positive measurement (realRAM).
				rs.RAMMeasuredMB = st.MeasuredRAMMB
				if st.LastError != nil {
					rs.LastError = &sample.RuntimeErrorSample{
						Message:    st.LastError.Message,
						At:         st.LastError.At,
						ExitCode:   st.LastError.ExitCode,
						Failures:   st.LastError.Failures,
						StderrTail: st.LastError.StderrTail,
						Code:       st.LastError.Code,
					}
					for _, lt := range st.LastError.LogFileTails {
						rs.LastError.LogFileTails = append(rs.LastError.LogFileTails, sample.LogFileTailSample{Name: lt.Name, Tail: lt.Tail})
					}
				}
				a.fillClusterTelemetry(&rs, st, a.cfg.ConfigFilesDir)
				// Task 9: fill ContextSize/ActiveRequests/QueueDepth from
				// this child's own /metrics and context endpoints. Only a
				// running child with a live port has anything to probe --
				// StateStarting/backoff/crashed/etc. have no healthy
				// endpoint yet, so they correctly stay at the zero value
				// collectOnce would otherwise never touch.
				//
				// An rpc_server member is the exception: its port speaks the
				// ggml RPC protocol, not HTTP, so a probe could only provoke a
				// protocol error in the member. Its readiness is a TCP connect
				// the manager already made.
				if st.State == runtimectl.StateRunning && st.Port > 0 && st.Kind != runtimectl.SpecKindRPCServer {
					a.probeRuntimeChild(ctx, probeClient, st, &rs)
				}
				runtimes = append(runtimes, rs)
				// Routing must never see a cold/loading model as usable
				// (prefer-loaded must not route to a model that cannot
				// answer yet) -- only StateRunning counts, matching the
				// design spec's own §7 "flat loaded_models list carries
				// only truly loaded models" rule and Manager.LoadedModels'
				// identical StateRunning-only filter. An rpc_server member
				// serves no model (its row's model is empty), so it is never
				// one, the same rule Manager.LoadedModels applies.
				if st.State == runtimectl.StateRunning && st.Kind != runtimectl.SpecKindRPCServer {
					loaded = append(loaded, st.Model)
				}
			}
			s.Runtimes = runtimes
		}
		// Authoritative from the manager even when EMPTY (no specs, or
		// none running): overrides whatever a.loaded produced above, since
		// the runtime feature being active means IT owns this server's
		// loaded-model truth now, not the generic model-status scraper.
		s.LoadedModels = loaded
	}
	// Phase 2 certificate distribution: report the LAST report syncCert (or
	// the startup seedCertReport) produced, read under certReportMu. This
	// never blocks on a sync in flight -- the mutex only ever guards a plain
	// struct copy, never the sync call itself -- so a slow or stuck gateway
	// can never delay a single sample from being built and pushed. With no
	// certSync wired at all, certReport stays its zero value (every field
	// empty), which is exactly "nothing to report".
	a.certReportMu.Lock()
	certReport := a.certReport
	a.certReportMu.Unlock()
	s.CertFingerprint = certReport.Fingerprint
	s.CertNotAfter = certReport.NotAfter
	s.CertMode = certReport.Mode
	var trustFingerprints []string
	if a.trustSync != nil {
		trustFingerprints = a.trustSync.DurableFingerprints()
	}
	// Durable gateway trust goes first: the gateway caps reports at eight roots,
	// so a long legacy cert bundle must not displace the currently recoverable
	// transport roots that gate safe leaf rotation.
	s.CertCAFingerprints = sample.MergeUniqueStrings(trustFingerprints, certReport.CAFingerprints)
	// Certificates P4 Task 4: report this agent's TLS-proxy route state. a.proxy
	// is non-nil ONLY for cert_mode=proxy (main.go's SetCertProxyDriver call is
	// itself gated on that mode), so this check alone keeps ProxyRoutes
	// completely absent -- nil, thus omitted by the sample's omitempty tag --
	// for every off/files agent, byte-neutral with the pre-Task-4 wire shape.
	if a.proxy != nil {
		statuses := a.proxy.Status()
		if len(statuses) > 0 {
			routes := make([]sample.ProxyRouteSample, 0, len(statuses))
			for _, rs := range statuses {
				routes = append(routes, sample.ProxyRouteSample{Listen: rs.Listen, TLSActive: rs.TLSActive, State: string(rs.State)})
			}
			s.ProxyRoutes = routes
		}
	}
	// Debug summary of what was collected (no secrets); handy when debugging why a
	// server shows no/partial data in the portal.
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		cores := 0
		if s.Host != nil {
			cores = len(s.Host.CPUCores)
		}
		slog.Debug("collected sample",
			"has_host", s.Host != nil,
			"cpu_cores", cores,
			"gpus", len(s.GPUs),
			"active_requests", s.ActiveRequests,
			"queue_depth", s.QueueDepth,
			"loaded_models", len(s.LoadedModels),
			"cert_mode", s.CertMode,
			"cert_fingerprint_set", s.CertFingerprint != "")
	}
	binDelivered := func() { /* no inventory is attached, so there is no delivery to record */ }
	if a.binaries != nil {
		s.Binaries, binDelivered = a.binaries.pending()
	}
	storageDelivered := func() { /* no storage inventory is attached, so there is no delivery to record */ }
	if a.storage != nil {
		s.Storage = a.storage.Caps()
		s.StorageInventory, storageDelivered = a.storage.PendingInventory()
	}
	// The block comes from the running installer, so a target whose install
	// dirs could not be opened is not offered copies.
	installedDelivered := func() { /* no installed inventory is attached, so there is no delivery to record */ }
	if a.install != nil && a.cfg.InstallConfigured() {
		s.Install = a.install.Caps()
		s.InstalledPackages, installedDelivered = a.install.PendingInstalledPackages()
	}
	if a.mirror != nil {
		if a.cfg.MirrorConfigured() {
			s.Mirror = a.mirror.MirrorCaps()
		}
		if a.cfg.MirrorClientEnabled() {
			s.MirrorClient = a.mirror.MirrorClientCaps()
		}
	}
	ifaceDelivered := func() { /* no interface list is attached, so there is no delivery to record */ }
	if a.netifCollector != nil && a.ifaces != nil {
		a.ifaces.refresh(ctx, a.netifCollector)
		if p := a.ifaces.pending(); p != nil {
			s.Interfaces = p
			sum := interfaceSum(*p)
			ifaceDelivered = func() { a.ifaces.delivered(sum) }
		}
	}
	if err := a.poster.Post(ctx, &s); err != nil {
		slog.Warn("telemetry push failed", "err", err)
	} else {
		binDelivered()
		storageDelivered()
		installedDelivered()
		ifaceDelivered()
		slog.Debug("telemetry pushed")
	}
}
