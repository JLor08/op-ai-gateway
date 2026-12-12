// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package agent

import (
	"encoding/json"
	"op-ai-server-agent/internal/config"
	"slices"
)

// Feature is one named capability this agent binary ships. Behavior gates on
// NAME EQUALITY against the gateway's declared set -- NEVER on version
// compare: a version gate breaks under forks, backports, and custom builds,
// while a name states plainly what the binary can actually do. A feature
// both sides declare is active only when BOTH this agent and the connected
// gateway declare its name; an unknown name on either side is ignored --
// that is forward compatibility, not an error. A name that states a fact
// about one side alone need only be on that side's list, which is why the
// gateway-only capability_source_sdcpp (gatewayFeatureCapabilitySourceSdcpp)
// is read from the gateway's list and has no entry here.
//
// This side of the negotiation only DECLARES: FeatureNames() rides on every
// telemetry sample as capabilities.features (capabilitiesJSON below), less
// the two mirror features while their role is not configured. The
// intersection itself is computed where the behavior it gates actually
// lives -- runtime.Driver.featureActive, against runtime.FeaturesClient's
// fetch of GET /api/agent/v1/features. internal/runtime cannot import this
// package (internal/agent already imports internal/runtime for the runtime
// driver seam, so the reverse edge would be an import cycle), which is why
// runtime declares its own runtimeManagerFeature constant naming the
// identical string rather than referencing this registry.
type Feature struct {
	Name  string // snake_case, unique across Features
	Since string // SemVer ("x.y.z") at which the feature shipped; must be <= Version
}

// sinceStorageServers is the release that shipped the storage-server
// features (disk telemetry, the storage and copy-target roles, installed
// binaries): the branch's single MINOR bump.
const sinceStorageServers = "0.28.0"

// sinceInstallPackages is the release that shipped installable packages
// (descriptors, install scripts, snapshots): the branch's single MINOR bump.
const sinceInstallPackages = "0.29.0"

// sinceStorageMirror is the release that shipped the storage mirror (serving
// package indexes from storage servers, the AI-server forwarder): the
// branch's single MINOR bump.
const sinceStorageMirror = "0.30.0"

// sinceMirrorPhase2 is the release that shipped the storage mirror's second
// phase (cache listing and the further source types).
const sinceMirrorPhase2 = "0.31.0"

// sinceMirrorPhase3 is the release that shipped the storage mirror's third
// phase (apt and oci sources, one forwarder port per oci source).
const sinceMirrorPhase3 = "0.32.0"

// Features is the append-only registry of every named capability this agent
// binary ships. Adding an entry REQUIRES a MINOR version bump to Version in
// the same change -- TestFeatureRegistry (features_test.go) enforces this by
// failing whenever an entry's Since outruns Version, turning a forgotten
// version bump into a failing test instead of a review comment. That guard
// cannot catch a forgotten PATCH bump after an unrelated change; keeping
// PATCH bumps honest for non-feature changes stays a process rule.
//
// Never remove or rename an entry once shipped: an older agent binary or a
// gateway that remembers a stale name must keep resolving it the same way.
// Retire a feature by simply having the gateway stop declaring it.
var Features = []Feature{
	{Name: "runtime_manager", Since: "0.2.0"},
	// runtime_logs: this agent understands the gateway's runtime_log_config
	// command and streams a watched spec's managed-process stdout+stderr back
	// as runtime_log frames.
	//
	// It is declared for the PORTAL's benefit rather than the agent's. An
	// older agent already ignores an unknown frame type harmlessly, so
	// nothing breaks without this name -- what breaks is the diagnosis: the
	// operator opens a log view, nothing ever arrives, and an empty window is
	// indistinguishable from "this model prints nothing", which is exactly
	// the question they opened it to answer. The gateway checks this name
	// before telling the portal a live view is possible.
	//
	// Since is 0.2.0, not a further bump, because this repository's rule is
	// one version bump per SHIPPED CHANGE and not per commit: 0.2.0 is this
	// feature branch's bump and has not shipped, so the binary that first
	// carries this name is the same 0.2.0 that first carries runtime_manager.
	{Name: "runtime_logs", Since: "0.2.0"},
	// runtime_config_ack: this agent reports the ETag of the gateway
	// runtime-config document it has APPLIED, as the telemetry sample's
	// top-level runtime_config_applied_etag
	// (sample.Sample.RuntimeConfigAppliedETag).
	//
	// Like runtime_logs, it is declared for the GATEWAY's benefit rather
	// than the agent's -- the agent gates nothing on it and sends the field
	// unconditionally -- but the failure it prevents is worse than a blank
	// window, which is why it is a flag at all rather than "just a new
	// field an older agent omits". The gateway's VRAM benchmark writes
	// admin_state: force_stopped to every spec and must not trust its
	// measurement until the agent has applied that document. With this
	// name declared it can WAIT for the matching ETag, which is a fact. An
	// agent that never declares it also never sends the field, so waiting
	// for the ETag would hang forever -- there is no timeout that
	// distinguishes "still draining" from "will never answer". The name is
	// what lets the gateway choose between waiting for the acknowledgement
	// and falling back to its fixed, unconditional delay. Absent the flag,
	// the two are indistinguishable and the gateway must either hang or
	// abandon the acknowledgement for everyone.
	//
	// Since is 0.3.0, this branch's SINGLE bump (see the Version constant's
	// own comment block), not a further one: this repository's rule is one
	// bump per SHIPPED CHANGE, never per commit, and 0.3.0 has not shipped
	// -- the binary that first carries this name is the same 0.3.0 that
	// first carries the Windows VRAM measurement and ADR-032's admission
	// precedence.
	{Name: "runtime_config_ack", Since: "0.3.0"},
	// gpu_selection: this agent honors the operator's explicit GPU array order
	// (no longer sorting spec.GPUs ascending) in the visibility variable and
	// ${HOST_GPU_IDS}, expands the ${CUDA_DEVICES}/${VULKAN_DEVICES}/
	// ${METAL_DEVICES} device placeholders, and honors
	// visible_devices_mode="args" (inject no visibility env var; the operator
	// selects devices via a --device placeholder). ONE flag for both behaviors:
	// they ship together. Declared for the PORTAL's benefit -- the agent gates
	// none of its own behavior on it, it always honors what it receives -- so
	// the portal can warn that an older agent will ignore a custom order and
	// will fail to launch an args-mode spec (the placeholder passes through
	// literally). Since 0.4.0: agent.Features gains an entry, so the rule is a
	// MINOR bump (see agent.go's Version block).
	{Name: "gpu_selection", Since: "0.4.0"},
	// runtime_api_token: this agent understands the gateway's runtime-config
	// api_token wire field, resolves the ${API_TOKEN} placeholder from it into
	// the managed child process's env/args, masks it in the reported launch
	// command, and redacts it in file-mode reports.
	//
	// Like runtime_logs and runtime_config_ack, it is declared for the
	// GATEWAY/PORTAL's benefit rather than the agent's -- the agent gates
	// nothing of its own behavior on it, it always honors what it receives --
	// so the portal can tell the operator that a runtime-spec API token will
	// actually be honored by the connected agent, rather than passed through
	// literally in an env var or args, or leaked unmasked into a command
	// report or file-mode report by an older agent that predates this
	// resolution.
	//
	// Since is 0.5.0, this branch's single bump (see agent.go's Version
	// block): the rule is one bump per SHIPPED CHANGE, never per commit, and
	// 0.5.0 has not shipped -- the binary that first carries this name is the
	// same 0.5.0 that first carries ${API_TOKEN} resolution and masking.
	{Name: "runtime_api_token", Since: "0.5.0"},
	// runtime_model_probe: this agent probes each managed child model server
	// for its context size (once, at process start) and live request metrics
	// (once per telemetry cycle) and reports them in the per-runtime
	// telemetry sample (sample.RuntimeSample.ContextSize/ActiveRequests/
	// QueueDepth).
	//
	// Like runtime_logs, runtime_config_ack, gpu_selection, and
	// runtime_api_token, it is declared for the GATEWAY/PORTAL's benefit
	// rather than the agent's -- the agent gates nothing of its own behavior
	// on it, it always probes what it can reach -- so the portal can tell
	// the operator whether the connected agent actually reports context size
	// and live metrics, rather than showing a runtime panel that silently
	// stays blank on an older agent that predates this probing.
	//
	// Since is 0.6.0, this branch's single bump (see agent.go's Version
	// block): the rule is one bump per SHIPPED CHANGE, never per commit, and
	// 0.6.0 has not shipped -- the binary that first carries this name is
	// the same 0.6.0 that first carries the context-size and live-metrics
	// probing.
	{Name: "runtime_model_probe", Since: "0.6.0"},
	// runtime_upstream_props: this agent's runtime router serves
	// GET /upstream/{model}/props -- the GET-only, allowlisted passthrough to
	// a RUNNING managed child's /props (issue #58; it never starts a child,
	// and the allowlist was exactly /props when this flag shipped; it is two
	// endpoints since runtime_voices below). Unlike most entries above, the
	// GATEWAY gates real behavior on this flag, fail-closed (the
	// PushRuntimeConfig precedent): its app-health {model} probe pass only
	// sends /upstream/{model}/props probes at an agent with positive
	// evidence the route exists -- an older agent would answer 404
	// runtime.model_not_managed for every such probe, forever.
	//
	// Since is 0.7.0, this branch's single bump (see agent.go's Version
	// block): the rule is one bump per SHIPPED CHANGE, never per commit, and
	// the binary that first carries this name is the same 0.7.0 that first
	// carries the route.
	{Name: "runtime_upstream_props", Since: "0.7.0"},
	// runtime_ensure: this agent's runtime router serves POST /ensure/{model}
	// -- a bodiless request that starts the model's managed child if it is
	// not running, waits until it is healthy, and answers 200
	// {"status":"running"} without forwarding anything to the child. Like
	// runtime_upstream_props, the GATEWAY gates real behavior on this flag,
	// fail-closed: the Load and the VRAM probe of an images-only child (a
	// server that answers no chat completion, such as stable-diffusion.cpp's
	// sd-server) use the route only on an agent that declares this name, and
	// are refused for any other. Trying the route instead cannot tell the two
	// apart: a router without it answers the bodiless POST with 404
	// runtime.model_not_managed, the same status and code it answers an
	// unmanaged model with.
	//
	// Since is 0.8.0: agent.Features gains an entry, so the rule is a MINOR
	// bump (see agent.go's Version block).
	{Name: "runtime_ensure", Since: "0.8.0"},
	// multipart_proxy: this agent's runtime router takes a multipart/form-data
	// request -- POST /v1/images/edits or POST /v1/audio/transcriptions, the
	// router does not look at the path -- and routes it on the model in the
	// form: it reads the part whose form-data name is "model" with
	// mime/multipart (the parser the gateway reads the same form with, so both
	// start the same model), starts that model's managed child, and relays the
	// client's body to it byte for byte under the client's own Content-Type.
	// A multipart request is always relayed as one buffered, non-streaming
	// exchange. Like runtime_upstream_props and runtime_ensure, the GATEWAY
	// gates real behavior on this flag, fail-closed: an image edit or a
	// transcription is relayed to an agent-launched target only on positive
	// evidence the agent declared it, because a router without the branch
	// json-unmarshals the body, finds
	// no model, and answers 404 runtime.model_not_managed -- the same status
	// and code it answers an unmanaged model with -- so trying the route cannot
	// tell the two apart. The gateway spells the identical string in its own
	// constant (multipartProxyFeature) for the same reason runtimeManagerFeature
	// is duplicated: this module cannot import it.
	//
	// Since is 0.9.0: agent.Features gains an entry, so the rule is a MINOR
	// bump (see agent.go's Version block).
	{Name: "multipart_proxy", Since: "0.9.0"},
	// runtime_config_files: this agent's runtime manager writes a launch
	// spec's config_files (#257) -- named, placeholder-expanded text files --
	// into an agent-owned directory before it execs the model process, and
	// resolves ${CONFIG_DIR} in the spec's args and env to that directory.
	// Unlike runtime_upstream_props, runtime_ensure and multipart_proxy, this
	// flag gates nothing on the agent: the agent always honors the config_files
	// it receives. It is declared for the GATEWAY/PORTAL's benefit -- the portal
	// warns when the connected agent predates it, because an older agent
	// ignores the unknown config_files field and launches the child with the
	// file missing, which no probe of the agent can tell apart from a spec that
	// never asked for one.
	//
	// Since is 0.10.0: agent.Features gains an entry, so the rule is a MINOR
	// bump (see agent.go's Version block).
	{Name: "runtime_config_files", Since: "0.10.0"},
	// runtime_voices: this agent's runtime router serves
	// GET /upstream/{model}/v1/audio/voices -- a read-only passthrough to a
	// RUNNING audio.cpp child's voice listing (issue #251; it never starts a
	// child, and the outbound path is exactly /v1/audio/voices, relayed
	// byte-verbatim with the spec's token forwarded). Like runtime_upstream_props,
	// this flag gates nothing on the agent -- the route is simply there or not
	// -- but it is declared for the GATEWAY's benefit: its health loop fetches an
	// agent child's voices only from an agent with positive evidence the route
	// exists, fail-closed, because an older router never serves the route and
	// answers a 404 (runtime.upstream_endpoint_not_allowed from 0.7.0 on,
	// runtime.model_not_managed before 0.7.0) for every such read, forever, and a
	// read that cannot succeed is exactly the traffic a capability gate exists to
	// prevent.
	//
	// Since is 0.11.0: agent.Features gains an entry, so the rule is a MINOR
	// bump (see agent.go's Version block).
	{Name: "runtime_voices", Since: "0.11.0"},
	// fullduplex_proxy: the runtime router can relay a full-duplex chunked
	// request body to a child's streaming endpoint (live transcription).
	//
	// Like runtime_voices, this flag gates nothing on the agent -- it is
	// declared for the GATEWAY's benefit, which negotiates on the name before
	// it sends a full-duplex request body through the router. An older router
	// has no such relay, so the name is the only evidence the gateway can use
	// to tell the two apart.
	//
	// Since is 0.12.0: agent.Features gains an entry, so the rule is a MINOR
	// bump (see agent.go's Version block).
	{Name: "fullduplex_proxy", Since: "0.12.0"},
	// runtime_model_params: this agent's runtime router serves
	// GET /upstream/{model}/v1/models -- a read-only passthrough to a
	// RUNNING audio.cpp child's model listing, relayed with the inbound query
	// so ?include_params=true reaches the child and the gateway reads each
	// model's declared request params (e.g. language); it never starts a child.
	//
	// Like runtime_voices and fullduplex_proxy, this flag gates nothing on the
	// agent -- the route is simply there or not -- it is declared for the
	// GATEWAY's benefit, which negotiates on the name before it pulls
	// /v1/models through the router, fail-closed. An older router answers a
	// 404 (runtime.upstream_endpoint_not_allowed) for the route, which is
	// exactly the read the gateway must not attempt without evidence.
	//
	// Since is 0.13.0: agent.Features gains an entry, so the rule is a MINOR
	// bump (see agent.go's Version block).
	{Name: "runtime_model_params", Since: "0.13.0"},
	// runtime_ram_measurement: this agent measures each managed child's
	// resident host RAM -- RSS off Windows, the private working set on it --
	// and reports it as the runtime sample's spec-level ram_measured_mb
	// (sample.RuntimeSample.RAMMeasuredMB), beside the per-GPU
	// gpus[].vram_measured_mb.
	//
	// Like runtime_voices, runtime_model_params and fullduplex_proxy, this
	// flag gates nothing on the agent -- it always reports what it can read --
	// and is declared for the GATEWAY/PORTAL's benefit: an older agent sends no
	// ram_measured_mb, which no probe of the agent can tell apart from a spec
	// with no process, so the name is the only evidence the gateway has that a
	// missing figure means "not reported by this agent" rather than "not
	// running". Reporting is omitted for an unknown (0) figure, so the flag
	// says the agent CAN report it, not that every spec carries one.
	//
	// Since is 0.14.0: agent.Features gains an entry, so the rule is a MINOR
	// bump (see agent.go's Version block).
	{Name: "runtime_ram_measurement", Since: "0.14.0"},
	// runtime_ram_accounting: this agent receives each spec's host-RAM demand
	// as the runtime-config document's spec-level ram_mb (runtime.Spec.RAMMB,
	// the gateway's max(measured, estimate); 0 = unknown) and accounts for it
	// when admitting a spec.
	//
	// Like runtime_ram_measurement, this flag is declared for the
	// GATEWAY/PORTAL's benefit: an older agent decodes the document without
	// error and silently ignores the unknown ram_mb key, which no probe of the
	// agent can tell apart from one that honours it, so the name is the only
	// evidence the gateway has that a pushed RAM demand is actually enforced
	// rather than dropped.
	//
	// Since is 0.14.0, not a newer version: a bump is per shipped change, and
	// this flag rides the same RunSpec RAM-accounting branch as
	// runtime_ram_measurement, whose single MINOR bump to 0.14.0 covers both
	// entries (see agent.go's Version block).
	{Name: "runtime_ram_accounting", Since: "0.14.0"},
	// runtime_role_eviction: this agent captures each spec's pushed model role
	// (the runtime-config document's per-spec role, runtime.Spec.Role) onto its
	// admission snapshot, and keeps a model used within the eviction grace window
	// (OP_AGENT_EVICTION_GRACE_SECONDS) off the victim list however hard the
	// pressure -- role-aware, grace-protected eviction.
	//
	// Unlike the capability flags above that the gateway negotiates on, this one
	// is declared for TELEMETRY AND VISIBILITY only: it lets the portal show that
	// a connected agent evicts this way. It gates nothing, on either side. The
	// runtime-config document stays one shared, non-feature-gated document per
	// server, the role field is additive and an agent that ignores it falls back
	// to least-recently-used eviction (a safe degradation, never an OOM), and
	// co-residency stays on the existing coresident wire field, so an agent
	// without the flag still gets a correct allow-list.
	//
	// Since is 0.15.0: agent.Features gains an entry, so the rule is a MINOR bump
	// (see agent.go's Version block).
	{Name: "runtime_role_eviction", Since: "0.15.0"},
	// runtime_instances: this agent runs several instances (processes) of one
	// runtime spec (#340). It reads the spec-level replicable/min_instances/
	// max_instances fields of the runtime-config document, serves each extra
	// instance under the model address "m#k" (k = 1...) -- its router hands the
	// child the base name m in the address's place -- and reports one status
	// row per instance (runtime.Status.Instance, with the process's measured
	// startup_ms).
	//
	// The precondition runs the other way as well: the agent honours a spec's
	// replicable flag only while the GATEWAY declares runtime_instances in its
	// own feature set (runtime.Driver.Sync clears the flag otherwise, in file
	// mode too, and applies the document again when the declaration changes).
	// Several status rows under one spec_id are something only such a gateway
	// knows how to fold, so instances run only when both sides declare the name;
	// against any other gateway every spec runs as its single process.
	//
	// Unlike runtime_role_eviction, the GATEWAY gates real behavior on this flag,
	// fail-closed: it expands a replicable model into "m#k" candidates, routes to
	// them and starts one only on positive evidence the agent declared this name.
	// An older agent decodes the document without error and silently ignores the
	// unknown fields, which no probe of the agent can tell apart from one that
	// honours them -- it would answer 404 runtime.model_not_managed for every
	// "m#k", exactly the traffic a capability gate exists to prevent. The gateway
	// spells the same string in its own constant for the reason
	// runtimeManagerFeature is duplicated: this module cannot import it.
	//
	// Since is 0.16.0: agent.Features gains an entry, so the rule is a MINOR bump
	// (see agent.go's Version block).
	{Name: FeatureRuntimeInstances, Since: "0.16.0"},
	// runtime_stop: this agent's runtime router serves POST /stop/{model} -- a
	// bodiless request that begins a graceful drain of ONE instance ("m" or
	// "m#k") and persists nothing: no admin state, no pin, nothing in the
	// runtime-config document. Demand may start the instance again afterwards,
	// exactly as after an idle unload. It refuses an instance inside the
	// spec's protected floor (409 runtime.instance_protected: the agent would
	// restart it at once) and one with a higher sibling that still has a
	// process (409 runtime.instance_not_highest: the highest index leaves
	// first), and is idempotent -- an instance with no process answers 200
	// {"state":"stopped"}.
	//
	// Like runtime_ensure, the GATEWAY gates real behavior on this flag,
	// fail-closed: the portal's transient Stop action calls the route only on
	// an agent that declares this name. Trying the route instead cannot tell
	// the two apart: a router without it hands the bodiless POST to the
	// model-routed proxy, which answers 404 runtime.model_not_managed, the same
	// status and code it answers an unmanaged model with. The gateway spells
	// the same string in its own constant for the reason runtimeManagerFeature
	// is duplicated: this module cannot import it.
	//
	// Since is 0.17.0: agent.Features gains an entry, so the rule is a MINOR bump
	// (see agent.go's Version block).
	{Name: FeatureRuntimeStop, Since: "0.17.0"},

	// rpc_cluster: the agent runs llama.cpp RPC cluster members (rpc_server
	// specs) and heads (specs with a cluster block), serves the /rpc/* member
	// routes and the X-OP-Cluster-Start head start, and reports member and head
	// state in telemetry (kind, rpc, cluster, admission_blocked_by, last_error
	// code). The gateway sends cluster documents only to an agent declaring it.
	//
	// Since is 0.18.0: agent.Features gains an entry, so the rule is a MINOR bump.
	{Name: FeatureRPCCluster, Since: "0.18.0"},

	// runtime_exec_wsl: the agent runs specs whose execution block says "wsl"
	// inside a WSL2 distribution on a Windows host, and reports their state and
	// resource use like any other spec. The gateway sends such specs only to an
	// agent declaring it.
	//
	// Since is 0.19.0: agent.Features gains an entry, so the rule is a MINOR bump.
	{Name: FeatureRuntimeExecWSL, Since: "0.19.0"},

	// realtime_proxy: the runtime router serves GET /realtime/{model}, a
	// WebSocket relay to a managed child's /v1/realtime (sglang-omni with
	// --enable-realtime) that holds the spec admitted for the whole session and
	// ends it on an idle timeout, a message over 4 MiB, or the router closing.
	//
	// Like fullduplex_proxy, this flag gates nothing on the agent -- the route
	// is simply there or not -- and is declared for the GATEWAY's benefit, which
	// dials the route only on an agent that declares this name, fail-closed. A
	// router without the route hands the bodiless upgrade to the model-routed
	// proxy, which answers 404 runtime.model_not_managed, the same answer as an
	// unmanaged model, so only the declaration tells the two apart. The gateway
	// spells the same string in its own constant; this module cannot import it.
	//
	// Since is 0.20.0: agent.Features gains an entry, so the rule is a MINOR bump.
	{Name: FeatureRealtimeProxy, Since: "0.20.0"},

	// runtime_gpu_main_last: the agent resolves ${HOST_GPU_IDS_MAIN_LAST} (the
	// spec's host GPU indices with the first declared GPU moved last) in args,
	// env and config-file content. The gateway gates nothing on it: it pushes a
	// spec using the placeholder to any agent, and the portal warns when the
	// connected agent does not declare it (an older agent leaves the token
	// literal).
	//
	// Since is 0.21.0: agent.Features gains an entry, so the rule is a MINOR bump.
	{Name: FeatureRuntimeGPUMainLast, Since: "0.21.0"},

	// runtime_process_tree_job: the agent can supervise a spec's whole process
	// tree (a Windows Job Object) so a launcher that spawns the real server is
	// stopped as one. Declared unconditionally on every OS, like
	// runtime_exec_wsl; the gateway checks the agent's reported OS separately.
	//
	// Since is 0.21.0: agent.Features gains an entry, so the rule is a MINOR bump.
	{Name: FeatureRuntimeProcessTreeJob, Since: "0.21.0"},

	// runtime_log_files: the agent tails a spec's declared log_files (#430):
	// each accepted file becomes a live-log stream of its own (entries carry
	// `stream`), tailed per generation, and a failed generation's last_error
	// gains log_file_tails. The agent alone decides which files it may read
	// (its path policy and runtime_allowed_log_dirs, never gateway-supplied).
	// An agent without this name ignores log_files; the gateway keeps the
	// field in the runtime document regardless, and the portal reads the name
	// to explain an empty file tab. The gateway declares the same string (its
	// own constant; this module cannot import it) for a fact of its own -- it
	// understands the streams -- and the agent honours log_files only while
	// the gateway declares it (runtime.Driver.Sync, withoutLogFiles), in file
	// mode too, so an older gateway never receives a file stream.
	//
	// Since is 0.26.0: agent.Features gains an entry, so the rule is a MINOR bump.
	{Name: FeatureRuntimeLogFiles, Since: "0.26.0"},
	// gpu_vendor_identity: this agent identifies each GPU's vendor (NVIDIA,
	// AMD or Apple) and acts on it. It reports `vendor` on every GPU
	// (telemetry, hardware report, runtime samples), accepts `vendor` on spec
	// GPUs and GPU budgets (empty = the host's legacy vendor, the first
	// detected of NVIDIA, AMD, Apple), measures per-process VRAM per vendor
	// (NVIDIA compute-apps and AMD DRM fdinfo), reports each GPU's
	// vram_measurable and Vulkan ordinal, and decides device backend and
	// visibility per spec, including GGML_VK_VISIBLE_DEVICES.
	//
	// The GATEWAY gates its vendor-aware saves on this flag: it persists a
	// spec's or budget's vendor only when the connected agent declared the
	// name, so a gateway never relies on vendor handling an agent does not
	// have.
	//
	// Since is 0.27.0: agent.Features gains an entry, so the rule is a MINOR
	// bump (see agent.go's Version block). This is the branch's single bump.
	{Name: FeatureGPUVendorIdentity, Since: "0.27.0"},
	// rpc_cluster_same_host: this agent tells a loopback-bound RPC member's
	// own readiness probe apart from a same-host head, using a two-poll
	// debounce, so a cluster member may run on the head's own server.
	//
	// The GATEWAY gates the same-host cluster save on this flag: it accepts a
	// member bound to loopback on the head's host only when the connected
	// agent declared the name.
	//
	// Since is 0.27.0: agent.Features gains an entry, so the rule is a MINOR
	// bump (see agent.go's Version block). This is the branch's single bump.
	{Name: FeatureRPCClusterSameHost, Since: "0.27.0"},
	// disk_telemetry: with storage_binaries_dir, storage_models_dir,
	// install_binaries_dir or install_models_dir configured, this agent reports
	// `disks` on its telemetry sample: per volume the mount point or drive, the
	// directory kinds on it, total and free bytes and cumulative read/write byte
	// counters. The directory paths themselves never travel.
	//
	// The GATEWAY decodes `disks` regardless; the flag tells it (and the portal)
	// whether an agent can ever send them.
	//
	// Since is 0.28.0: agent.Features gains an entry, so the rule is a MINOR
	// bump (see agent.go's Version block). This is the branch's single bump.
	{Name: FeatureDiskTelemetry, Since: sinceStorageServers},
	// storage_role: this agent can act as a storage server (serving and
	// receiving package files from its storage directories). Whether a storage
	// directory is configured travels in Sample.Storage, not here: the
	// registry is static.
	//
	// Since is 0.28.0 (the branch's single bump).
	{Name: FeatureStorageRole, Since: sinceStorageServers},
	// storage_target: this agent can act as a copy target (pull a package from
	// a storage server into its install directories). Whether an install
	// directory is configured travels in Sample.Install, not here: the
	// registry is static.
	//
	// Since is 0.28.0 (the branch's single bump).
	{Name: FeatureStorageTarget, Since: sinceStorageServers},
	// runtime_installed_binaries: this agent can run a binary it installed
	// through a verified copy job, under the agent-local opt-in
	// runtime_allow_installed_binaries, re-verifying every file of the package
	// against the install ledger before each start. Whether the opt-in is on
	// travels in Sample.Install.AllowInstalledBinaries, not here: the registry
	// is static.
	//
	// Since is 0.28.0 (the branch's single bump).
	{Name: FeatureRuntimeInstalledBinaries, Since: sinceStorageServers},
	// install_scripts: this agent installs a binary package whose
	// op-package.json names an install script: it renames the verified tree
	// onto its final path, runs the script there (sh, a minimal environment,
	// never as uid 0, bounded by install_script_timeout), seals the tree,
	// snapshots it into the install ledger and reports the snapshot digest
	// and a bounded script log. Whether scripts may run here travels in
	// Sample.Install.AllowScripts (the agent-local install_allow_scripts
	// opt-in), not here: the registry is static.
	//
	// Since is 0.29.0 (the install-packages branch's single bump).
	{Name: FeatureInstallScripts, Since: sinceInstallPackages},
	// install_wsl_targets: a Windows agent installs copies into WSL distros
	// through the install helper (install_wsl_roots, install_wsl_helpers)
	// and lists every copy target in Sample.Install.Targets: native first,
	// then wsl:<distro> with the helper's platform, its status (ok, missing,
	// version_mismatch, unavailable, stopped) and the root's space. Which
	// targets exist travels in that list, not here: the registry is static.
	//
	// Since is 0.29.0 (the install-packages branch's single bump).
	{Name: FeatureInstallWSLTargets, Since: sinceInstallPackages},
	// mirror_serve: this storage server serves the mirror -- the document's
	// storage.mirror section, /v1/mirror/ on the storage listener, prefill
	// runs, fills and cache deletes -- and reports Sample.Mirror. Unlike the
	// entries above it is declared only while the operator configured it
	// (mirror_dir, config.MirrorConfigured): the gateway offers mirror
	// sources only to a server that declares it.
	//
	// Since is 0.30.0 (the storage-mirror branch's single bump).
	{Name: FeatureMirrorServe, Since: sinceStorageMirror},
	// mirror_client: this agent runs the mirror forwarder and the generated
	// client config for the document's top-level mirror section, and reports
	// Sample.MirrorClient. Declared only while the operator opted in
	// (mirror_client, config.MirrorClientEnabled): the gateway pushes a
	// mirror section only to an agent that declares it.
	//
	// Since is 0.30.0 (the storage-mirror branch's single bump).
	{Name: FeatureMirrorClient, Since: sinceStorageMirror},
	// mirror_cache_list: this storage server lists its mirror cache on
	// request (the document's storage.mirror.cache_lists, answered in the
	// report's mirror.cache_lists) and deletes one exact entry (the
	// document's storage.mirror.cache_entry_deletes, answered in the
	// report's mirror.cache_deletes by id). Declared with mirror_serve, only
	// while the mirror is configured: the gateway sends lists and entry
	// deletes only to a server that declares it.
	//
	// Since is 0.31.0 (the storage-mirror phase 2 bump).
	{Name: FeatureMirrorCacheList, Since: sinceMirrorPhase2},
	// mirror_oci_ports: the client gives each oci source of the document's
	// mirror section that carries a port_offset its own forwarder port
	// (mirror_client_oci_base_port + offset) and reports it in the source's
	// status row. Declared with mirror_client: the gateway sends offsets
	// only to a client that declares it.
	//
	// Since is 0.32.0 (the storage-mirror phase 3 bump).
	{Name: FeatureMirrorOCIPorts, Since: sinceMirrorPhase3},
}

// FeatureRuntimeInstances names the runtime_instances feature (see its registry
// entry above): the agent runs several instances of one replicable runtime spec.
const FeatureRuntimeInstances = "runtime_instances"

// FeatureRuntimeStop names the runtime_stop feature (see its registry entry
// above): the router serves POST /stop/{model}, a transient stop of one instance.
const FeatureRuntimeStop = "runtime_stop"

// FeatureRPCCluster names the rpc_cluster feature (see its registry entry
// above): RPC cluster members and heads.
const FeatureRPCCluster = "rpc_cluster"

// FeatureRuntimeExecWSL names the runtime_exec_wsl feature (see its registry
// entry above): specs that run inside a WSL2 distribution.
const FeatureRuntimeExecWSL = "runtime_exec_wsl"

// FeatureRealtimeProxy names the realtime_proxy feature (see its registry entry
// above): the router serves GET /realtime/{model}, a WebSocket relay.
const FeatureRealtimeProxy = "realtime_proxy"

// FeatureRuntimeGPUMainLast names the runtime_gpu_main_last feature (see its
// registry entry above): the ${HOST_GPU_IDS_MAIN_LAST} placeholder.
const FeatureRuntimeGPUMainLast = "runtime_gpu_main_last"

// FeatureRuntimeProcessTreeJob names the runtime_process_tree_job feature (see
// its registry entry above): process-tree supervision of a spec's launcher.
const FeatureRuntimeProcessTreeJob = "runtime_process_tree_job"

// FeatureRuntimeLogFiles names the runtime_log_files feature (see its registry
// entry above): declared log files tailed into streams of their own.
const FeatureRuntimeLogFiles = "runtime_log_files"

// FeatureGPUVendorIdentity names the gpu_vendor_identity feature (see its
// registry entry above): vendor-aware GPU identity, placement and measurement.
const FeatureGPUVendorIdentity = "gpu_vendor_identity"

// FeatureRPCClusterSameHost names the rpc_cluster_same_host feature (see its
// registry entry above): a loopback RPC member told apart from a same-host head.
const FeatureRPCClusterSameHost = "rpc_cluster_same_host"

// FeatureDiskTelemetry names the disk_telemetry feature (see its registry
// entry above): volume capacity, free space and I/O counters of the
// configured storage/install directories.
const FeatureDiskTelemetry = "disk_telemetry"

// FeatureStorageRole names the storage_role feature (see its registry entry).
const FeatureStorageRole = "storage_role"

// FeatureInstallScripts names the install_scripts feature (see its registry
// entry): scripted installs at the final path, sealed and snapshotted.
const FeatureInstallScripts = "install_scripts"

// FeatureInstallWSLTargets names the install_wsl_targets feature (see its
// registry entry): copy targets inside WSL distros, listed in
// Sample.Install.Targets.
const FeatureInstallWSLTargets = "install_wsl_targets"

// FeatureMirrorServe names the mirror_serve feature (see its registry entry):
// declared only while config.MirrorConfigured.
const FeatureMirrorServe = "mirror_serve"

// FeatureMirrorCacheList names the mirror_cache_list feature (see its registry
// entry): declared only while config.MirrorConfigured, like mirror_serve.
const FeatureMirrorCacheList = "mirror_cache_list"

// FeatureMirrorOCIPorts names the mirror_oci_ports feature (see its registry
// entry): declared with mirror_client.
const FeatureMirrorOCIPorts = "mirror_oci_ports"

// FeatureMirrorClient names the mirror_client feature (see its registry
// entry): declared only while config.MirrorClientEnabled.
const FeatureMirrorClient = "mirror_client"

// FeatureStorageTarget names the storage_target feature (see its registry entry).
const FeatureStorageTarget = "storage_target"

// FeatureRuntimeInstalledBinaries names the runtime_installed_binaries feature
// (see its registry entry).
const FeatureRuntimeInstalledBinaries = "runtime_installed_binaries"

// FeatureNames returns every feature name in Features, in registry order.
func FeatureNames() []string {
	names := make([]string, len(Features))
	for i, f := range Features {
		names[i] = f.Name
	}
	return names
}

// declaredFeatureNames is FeatureNames without the features whose role is
// not configured: mirror_serve and mirror_cache_list without the serve role,
// mirror_client and mirror_oci_ports without the client role. Every other
// registry entry is declared unconditionally.
func declaredFeatureNames(serve, client bool) []string {
	return slices.DeleteFunc(FeatureNames(), func(name string) bool {
		return ((name == FeatureMirrorServe || name == FeatureMirrorCacheList) && !serve) || ((name == FeatureMirrorClient || name == FeatureMirrorOCIPorts) && !client)
	})
}

// capabilitiesTemplates holds the capabilities object's bytes, marshaled
// ONCE at package initialization: Features is a compile-time registry and
// the only per-host part is which of the conditional mirror features
// (mirror_serve and mirror_cache_list with the serve role, mirror_client and
// mirror_oci_ports with the client role) are declared, so there is one template per combination (index
// capabilitiesIndex), each identical for the whole process lifetime, and
// nothing per-sample about them.
//
// Each carries ONLY the declared feature names. The agent version is NOT
// repeated here: it already rides on every sample as the top-level
// agent_version field (sample.Sample.AgentVersion), which is what the
// gateway persists (routing.ServerTelemetry.AgentVersion) and what the
// portal renders (hardware section, runtime report). The gateway's own
// capabilities parser reads nothing but "features"
// (gateway/backend/internal/gateway/agent_ingest.go's
// agentCapabilitiesReport). Reporting the same fact through two wire
// fields is the shape that rots -- one eventually gets updated alone -- so
// a version bump now has exactly ONE place to touch: the Version constant
// in agent.go.
//
// mustMarshalCapabilities PANICS instead of falling back to a "{}"
// literal. json.Marshal cannot fail for a struct holding nothing but a
// []string, so the old fallback branch was both unreachable and untestable
// -- and it was the wrong fallback anyway. What shipping "{}" actually
// costs, traced end to end (fix round 1, M4 -- this comment previously
// claimed it "deactivates runtime_manager and stops every managed model
// process", which is FALSE and is exactly the kind of load-bearing,
// compiler-uncheckable cross-module claim a maintainer would consult
// here):
//
//   - Managed processes keep running. The agent's own gate is
//     runtime.Driver.featureActive, which matches against the GATEWAY's
//     declared list (gateway/backend/internal/gateway/agent_features.go's
//     gatewayAgentFeatures, served by handleAgentFeatures) -- never against
//     whatever the gateway derived from this blob. The config POLL path
//     (handleAgentRuntimeConfig's GET) is not feature-gated at all.
//   - Push immediacy is lost. The gateway's agentFeaturesRegistry
//     (s.AgentFeatures, fed by agent_ingest.go's parseAgentCapabilities) has
//     exactly ONE consumer: PushRuntimeConfig's fail-closed gate
//     (agent_runtime.go, s.AgentFeatures.Has(serverID, "runtime_manager")).
//     So a portal spec edit no longer reaches the agent over its open
//     WebSocket; it arrives on the agent's next poll instead. Named as the
//     REGISTRY, not as "the derived feature set" (fix round 2, G4): the
//     gateway derives a per-agent feature list from this same blob a second,
//     independent time, with its own consumer -- which is precisely what the
//     next bullet describes, so the loose phrasing made the two contradict
//     each other.
//   - The portal MISATTRIBUTES an unrelated fault. The report DTO's
//     agent_features would be [] (portal/service_runtime.go's
//     parseRuntimeReportAgentFeatures), and RuntimeAdminSection's
//     featureMismatch banner fires for any silent runtime on a server whose
//     agent IS active -- telling the operator to update an agent that is
//     current, about a silence with some other cause entirely.
//
// Panicking at package init instead runs on every process
// start and in every test binary that touches this package, so a future
// edit that ever makes this payload unmarshalable (a channel, a func, a
// NaN float) fails immediately, loudly, and identically everywhere,
// instead of rotting as a branch nothing can reach.
var capabilitiesTemplates = func() (t [4]json.RawMessage) {
	for i := range t {
		t[i] = mustMarshalCapabilities(declaredFeatureNames(i&1 != 0, i&2 != 0))
	}
	return t
}()

// capabilitiesIndex is the capabilitiesTemplates index of cfg: bit 0 the
// mirror serve role, bit 1 the mirror client role.
func capabilitiesIndex(cfg config.Config) int {
	i := 0
	if cfg.MirrorConfigured() {
		i |= 1
	}
	if cfg.MirrorClientEnabled() {
		i |= 2
	}
	return i
}

func mustMarshalCapabilities(names []string) json.RawMessage {
	raw, err := json.Marshal(struct {
		Features []string `json:"features"`
	}{Features: names})
	if err != nil {
		panic("agent: marshal capabilities: " + err.Error())
	}
	return raw
}

// capabilitiesJSON returns the capabilities object for one telemetry
// sample of an agent configured as cfg: a FRESH copy of cfg's
// capabilitiesTemplates entry on every call, never the package-level slice
// itself. json.RawMessage is a []byte, and the same
// reasoning sample.EmptyCapabilities records applies here -- a caller that
// ever wrote through a Sample.Capabilities value would otherwise corrupt
// the template for every later sample in the process. Copying ~30 bytes is
// far cheaper than the marshal it replaces, so nothing is lost by keeping
// the aliasing bug impossible rather than merely unlikely.
func capabilitiesJSON(cfg config.Config) json.RawMessage {
	tmpl := capabilitiesTemplates[capabilitiesIndex(cfg)]
	out := make(json.RawMessage, len(tmpl))
	copy(out, tmpl)
	return out
}
