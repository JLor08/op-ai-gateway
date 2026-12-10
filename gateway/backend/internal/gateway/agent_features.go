// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
)

// gatewayAgentFeatures is the gateway's declared feature set for agents
// (design spec §9, feature negotiation): behavior hangs exclusively on
// string-equal feature NAMES, never on version comparison -- a version gate
// breaks under forks, backports, and custom builds, while a name says what
// the binary can actually do. A name both sides declare is ACTIVE iff BOTH
// the gateway and the agent declare it; each side computes that intersection
// independently. A name that states a fact about one side alone need only be
// on that side's list: capability_source_sdcpp and capability_source_audiocpp
// are on this list only, and the agent-declared gpu_selection,
// runtime_api_token, runtime_model_probe, runtime_upstream_props
// (RuntimeUpstreamPropsFeature), runtime_ensure (runtimeEnsureFeature) and
// multipart_proxy (multipartProxyFeature) are on the agent's only.
// Append-only: once shipped, a name is never removed or renamed here, only
// added to.
// runtime_logs is declared here for completeness of the negotiation contract
// -- this gateway does understand runtime_log frames and does issue
// runtime_log_config commands -- but note where the decision it gates actually
// lives. Unlike runtime_manager, which the AGENT checks against this list
// before managing anything (runtime.Driver.featureActive), runtime_logs is
// checked in the other direction: the gateway consults the agent's DECLARED
// set before telling a portal log view that a live stream is possible
// (Server.runtimeLogState). An agent needs no permission to answer a command
// it was sent.
//
// runtime_config_ack is the same shape as runtime_logs: declared for
// completeness, decided in the other direction. The gateway consults the
// AGENT's declared set before it will wait for an applied-config
// acknowledgement instead of blindly waiting out the agent's poll interval
// (runtimeConfigAckFeature, agent_runtime.go).
//
// capability_source_sdcpp is one-sided, so the intersection rule above does
// not apply to it: the agent's declared set has no counterpart. It is this
// gateway's statement of what its capability ingest accepts, the
// sdcpp_capabilities source for the image row only (rowSource,
// runtimeSampleCapabilityRows), and the AGENT reads it as a precondition. It
// checks this list for the name, as it does for runtime_manager, before it
// reports a stable_diffusion_cpp child's image verdict under that source at
// all. The ingest's acceptance does not consult the name; a gateway build
// without the name simply has no such acceptance, which is why the agent
// does not send the source there.
//
// capability_source_audiocpp is the same shape, for the audiocpp_models source
// and an audio.cpp child: one-sided, this gateway's statement of what its
// ingest accepts (rowSource, runtimeSampleCapabilityRows), read by the agent as
// a precondition before it reports a child's speech, transcription,
// transcription_streaming, speech_clone and speech_streaming verdicts under that
// source. It is a separate name
// rather than a reuse of the sdcpp one because the two acceptances are
// independent facts: a gateway build can accept one source and not the other,
// and the agent must not send a source its gateway would drop.
//
// runtime_instances is one-sided on this list too, even though the agent's
// declared set carries the same string: the two declarations state different
// facts, and each side reads the OTHER side's as a precondition, so the
// intersection rule above is not what decides either behaviour. The agent's
// declaration says it runs several instances of a replicable spec and serves
// them as "m#k"; this gateway reads it before it ever expands a mapping into
// instance candidates. This gateway's declaration (runtimeInstancesFeature)
// says it understands what such an agent reports -- one status row per
// instance, several rows under one spec_id -- and the AGENT reads it as a
// precondition: it honours a document's replicable flag only while this list
// carries the name, in file mode as well as gateway mode, and otherwise runs
// every spec as its one process (runtime.Driver.Sync). A gateway build without
// the name therefore never receives two rows for one spec, which it would read
// as one spec flapping between them.
//
// rpc_cluster is one-sided the same way: the agent declares the identical
// string for what it runs, and each side reads the other's. This gateway's
// declaration (rpcClusterFeature) says its runtime documents may carry
// rpc_server member specs and cluster heads; the agent honours a document's
// kind, cluster and rpc fields only while this list carries the name, so a
// file-mode document or an older gateway can never start a member as a model.
var gatewayAgentFeatures = []string{"runtime_manager", runtimeLogsFeature, runtimeConfigAckFeature, capabilitySourceSdcppFeature, capabilitySourceAudioCppFeature, runtimeInstancesFeature, rpcClusterFeature, runtimeLogFilesFeature, storageTransfersFeature, storageMirrorFeature}

// runtimeLogFilesFeature says this gateway's runtime documents may carry a
// spec's log_files (#430) and that it accepts the agent's file-tail events and
// log_file_tails in a failure record. The agent's declaration of the same
// string says it tails them, and the agent reads this declaration as a
// precondition, in file mode too (runtime.Driver.Sync): an older gateway, which
// would relay a file's text as process output, never receives a file stream.
// An agent that does not declare it, or a gateway that does not, leaves the
// process stream exactly as it was.
const runtimeLogFilesFeature = "runtime_log_files"

// rpcClusterFeature says this gateway derives llama.cpp RPC cluster heads and
// their rpc_server members into runtime documents; the agent's declaration of
// the same string says it runs them, and a cluster is derived only while every
// agent of it declares it (portal.AgentFeatureRPCCluster, the module's one
// spelling, through which the document reads the agent's declaration).
const rpcClusterFeature = portal.AgentFeatureRPCCluster

// runtimeInstancesFeature says this gateway understands the status of an agent
// that runs several instances of one replicable runtime spec (#340): one status
// row per instance, sharing the spec's spec_id and told apart by the instance
// index. The agent honours a spec's replicable flag only when this name is
// declared (its gatewayFeatureRuntimeInstances), so an older gateway never sees
// those rows. The agent declares the identical string for its own capability
// (server-agent/internal/agent/features.go, FeatureRuntimeInstances); the agent
// module cannot import this package, so both spell it, and
// TestAgentFeaturesDeclaresRuntimeInstances pins this side's literal.
//
// Within this module the name has one source, the portal's
// AgentFeatureRuntimeInstances, which the runtime-config document reads the
// agent's declaration by: this gateway's own declaration, the ingest's push on
// a changed declaration and the portal's document cannot spell it apart.
const runtimeInstancesFeature = portal.AgentFeatureRuntimeInstances

// capabilitySourceSdcppFeature says this gateway's capability ingest accepts
// the sdcpp_capabilities source from an agent (rowSource), for the image row
// only. The agent sends that source only when this name is declared (its
// gatewayFeatureCapabilitySourceSdcpp).
const capabilitySourceSdcppFeature = "capability_source_sdcpp"

// capabilitySourceAudioCppFeature says this gateway's capability ingest accepts
// the audiocpp_models source from an agent (rowSource), for the speech,
// transcription, transcription_streaming, speech_clone and speech_streaming rows
// only. The agent sends that source only when this name is declared (its
// gatewayFeatureCapabilitySourceAudioCpp). The streaming verdicts ride this
// same declaration rather than a flag of their own: an agent that does not send
// one states nothing about it, which the gateway reads as unknown.
const capabilitySourceAudioCppFeature = "capability_source_audiocpp"

// RuntimeUpstreamPropsFeature is the agent-declared capability naming the
// runtime router's GET /upstream/{model}/props passthrough
// (routing.AgentRouterContextProbePath). It is on the agent's list only, not
// on gatewayAgentFeatures. A probe through that route goes only to an agent
// with positive evidence the route exists -- fail-closed, the
// PushRuntimeConfig precedent -- because an older agent answers 404
// runtime.model_not_managed for every such probe, forever, and silent no-op
// traffic each cadence tick is exactly what a capability gate exists to
// prevent. It is exported for the app-health loop in cmd/gateway, which
// checks it too.
const RuntimeUpstreamPropsFeature = "runtime_upstream_props"

// RuntimeVoicesFeature is the agent-declared capability naming the runtime
// router's GET /upstream/{model}/v1/audio/voices passthrough: a Status-only,
// never-start read of a RUNNING audio.cpp child's voice listing (#251). It is
// on the agent's list only, not on gatewayAgentFeatures. The health loop's
// agent-child voices pass fetches through that route only from an agent with
// positive evidence the route exists (AgentFeatures.Has) -- fail-closed, the
// RuntimeUpstreamPropsFeature precedent -- because an older router never serves
// the route and answers a 404 (runtime.upstream_endpoint_not_allowed from 0.7.0
// on, runtime.model_not_managed before 0.7.0), so the read cannot succeed there
// and would only add silent no-op traffic each tick. It is exported, like
// RuntimeUpstreamPropsFeature, for that loop in cmd/gateway, which checks it too
// (hasAgentFeature).
//
// The agent module cannot import this package, so the agent names the
// identical string in its own registry
// (server-agent/internal/agent/features.go) -- the same arrangement as
// runtimeEnsureFeature. The two spellings must stay equal;
// TestRuntimeVoicesFeatureIsAgentDeclaredOnly pins this side.
const RuntimeVoicesFeature = "runtime_voices"

// RuntimeModelParamsFeature is the agent-declared capability naming the runtime
// router's GET /upstream/{model}/v1/models passthrough: a Status-only,
// never-start read of a RUNNING audio.cpp child's model listing, relayed with
// the inbound query so ?include_params=true reaches the child and the gateway
// reads each model's declared request params -- the `language` axis among them
// (#282). It is on the agent's list only, not on gatewayAgentFeatures. The
// health loop's agent-child speech-language pull fetches through that route only
// from an agent with positive evidence the route exists (AgentFeatures.Has) --
// fail-closed, the RuntimeVoicesFeature precedent -- because an older router
// never serves the route and answers a 404
// (runtime.upstream_endpoint_not_allowed), so the read cannot succeed there and
// would only add silent no-op traffic each tick. It is exported, like
// RuntimeVoicesFeature, for that loop in cmd/gateway, which checks it too
// (hasAgentFeature).
//
// The agent module cannot import this package, so the agent names the identical
// string in its own registry (server-agent/internal/agent/features.go) -- the
// same arrangement as RuntimeVoicesFeature. The two spellings must stay equal;
// TestRuntimeModelParamsFeatureName pins this side.
const RuntimeModelParamsFeature = "runtime_model_params"

// RuntimeRAMMeasurementFeature is the agent-declared capability naming that the
// agent measures each managed child's resident host RAM (RSS off Windows, the
// private working set on it) and reports it as the runtime sample's spec-level
// ram_measured_mb, beside the per-GPU gpus[].vram_measured_mb. It is on the
// agent's list only, not on gatewayAgentFeatures: it states a fact about the
// agent alone, and the gateway reads it off the agent's declared set
// (AgentFeatures.Has, fail-closed) because an older agent sends no
// ram_measured_mb, which no probe can tell apart from a spec with no process --
// the name is the only evidence that an absent figure means "this agent does not
// report it". The agent gates nothing on it. It is exported, like
// RuntimeModelParamsFeature, for the portal service that reads the connected
// agent's features.
//
// The agent module cannot import this package, so the agent names the identical
// string in its own registry (server-agent/internal/agent/features.go) -- the
// same arrangement as RuntimeModelParamsFeature. The two spellings must stay
// equal; TestRuntimeRAMMeasurementFeatureName pins this side.
const RuntimeRAMMeasurementFeature = "runtime_ram_measurement"

// RuntimeRAMAccountingFeature is the agent-declared capability naming that the
// agent receives each spec's host-RAM demand as the runtime-config document's
// spec-level ram_mb (the gateway pushes max(measured, estimate), 0 = unknown)
// and accounts for it when admitting a spec. It is on the agent's list only, not
// on gatewayAgentFeatures: it states a fact about the agent alone, and the
// gateway reads it off the agent's declared set (AgentFeatures.Has, fail-closed)
// because an older agent decodes the document without error and silently ignores
// the unknown ram_mb key, which no probe can tell apart from one that honours it
// -- the name is the only evidence that a pushed RAM demand is enforced rather
// than dropped. The agent gates nothing on it. It is exported, like
// RuntimeRAMMeasurementFeature, for the portal service that reads the connected
// agent's features.
//
// The agent module cannot import this package, so the agent names the identical
// string in its own registry (server-agent/internal/agent/features.go) -- the
// same arrangement as RuntimeRAMMeasurementFeature. The two spellings must stay
// equal; TestRuntimeRAMAccountingFeatureName pins this side.
const RuntimeRAMAccountingFeature = "runtime_ram_accounting"

// RuntimeRoleEvictionFeature is the agent-declared capability naming that the
// agent captures each spec's pushed model role (AgentRuntimeSpecDTO.Role) and
// protects a model used within its eviction grace window from being evicted,
// ordering the remaining victims by role. It is on the agent's list only, not on
// gatewayAgentFeatures: it states a fact about the agent alone, and it is
// declared for VISIBILITY only -- the portal reads it off the agent's declared
// set (AgentFeatures.Has, fail-closed) to show that a connected agent evicts this
// way. Unlike the other agent-declared names it gates nothing on the gateway: the
// runtime-config document is one shared document per server, the role is an
// additive field an older agent ignores (falling back to least-recently-used
// eviction), and co-residency rides the unchanged coresident list, so every agent
// gets a correct config without it. It is exported, like RuntimeRAMAccountingFeature,
// for the portal service that reads the connected agent's features.
//
// The agent module cannot import this package, so the agent names the identical
// string in its own registry (server-agent/internal/agent/features.go) -- the
// same arrangement as RuntimeRAMAccountingFeature. The two spellings must stay
// equal; TestRuntimeRoleEvictionFeatureName pins this side.
const RuntimeRoleEvictionFeature = "runtime_role_eviction"

// RuntimeExecWSLFeature is the agent-declared capability meaning: this agent can
// run a runtime spec inside a WSL distro on its Windows host. Agent-only, so it
// is not on gatewayAgentFeatures, and the GATEWAY gates on it fail-closed: a spec
// with execution mode wsl is pushed only to an agent that declared it, because an
// older agent ignores the unknown execution block and would run the Linux binary
// path natively. Defined as the portal's constant so the runtime-config document
// and the ingest's declaration check read one spelling; the agent names the same
// string in server-agent/internal/agent/features.go (TestRuntimeExecWSLFeatureName
// pins this side).
const RuntimeExecWSLFeature = portal.AgentFeatureRuntimeExecWSL

// RuntimeGPUMainLastFeature is the agent-declared capability meaning: this agent
// resolves ${HOST_GPU_IDS_MAIN_LAST} (the spec's host GPU indices with the first
// declared GPU moved last) in args, env and config-file content. Agent-only, so
// it is not on gatewayAgentFeatures. The gateway gates nothing on it: a spec
// using the placeholder is pushed to any agent, and the portal warns when the
// connected agent does not declare it, because an older agent would pass the
// token through literally. The agent names the identical string in
// server-agent/internal/agent/features.go (the module cannot import this one);
// TestStrataFeatureNames pins this side.
const RuntimeGPUMainLastFeature = "runtime_gpu_main_last"

// RuntimeProcessTreeJobFeature is the agent-declared capability meaning: this
// agent can supervise a spec's whole process tree as one unit (a Windows Job
// Object). The agent declares it on every OS, like runtime_exec_wsl, so the
// gateway also checks the agent's reported OS before relying on it. Agent-only,
// not on gatewayAgentFeatures. The push gates nothing on it; the portal's
// operator write refuses a move into job for an agent known to lack it, and
// RuntimeWarnings reports an agent that lacks it or cannot be judged yet
// (portal.checkProcessTreeSupported). The agent names the identical
// string in server-agent/internal/agent/features.go; TestStrataFeatureNames pins
// this side.
const RuntimeProcessTreeJobFeature = portal.AgentFeatureRuntimeProcessTreeJob

// gpu_vendor_identity and rpc_cluster_same_host (#434, mixed NVIDIA + AMD
// hosts) are agent-declared only: the gateway declares nothing new for them,
// so neither is on gatewayAgentFeatures. Their one spelling in this module is
// the portal's (portal.AgentFeatureGPUVendorIdentity,
// portal.AgentFeatureRPCClusterSameHost). The runtime-config document carries
// GPU vendors, and a foreign vendor's GPU rows, only for an agent that
// declares gpu_vendor_identity, and the ingest pushes the document when that
// declaration changes; a portal save refuses a vendor other than the server's
// legacy vendor for an agent known to lack it.

// multipartProxyFeature is the agent-declared capability meaning: this agent's
// runtime router peeks the model out of a multipart/form-data body, so it can
// route an image EDIT (POST /v1/images/edits, which is multipart) or an audio
// TRANSCRIPTION (POST /v1/audio/transcriptions and its /details twin, also
// multipart) to the child it keys on that model. It is on the agent's list only, not on
// gatewayAgentFeatures, and the GATEWAY gates real behavior on it, fail-closed:
// an edit or a transcription is relayed to an agent target only on positive
// evidence the agent declared it (imageEditTargetServed,
// transcriptionTargetServed). Trying the route instead cannot work. A
// router without the multipart branch json-unmarshals the body to find the
// model, fails, and answers 404 runtime.model_not_managed -- the same status and
// code it answers an unmanaged model with -- so a request relayed to it is known
// to fail and cannot be told apart from an unknown model.
//
// The agent module cannot import this package, so an agent that serves
// multipart edits names the identical string in its own registry
// (server-agent/internal/agent/features.go) -- the same arrangement as
// runtimeEnsureFeature. The two spellings must stay equal;
// TestMultipartProxyFeatureName pins this side.
const multipartProxyFeature = "multipart_proxy"

// fullduplexProxyFeature is the agent-declared capability meaning: this agent's
// runtime router relays a full-duplex, chunked request body to the child it keys
// on the model in the path -- its /live/{model} route, the native route behind live
// transcription (POST /v1/audio/transcriptions/live on audio.cpp). Like
// multipartProxyFeature it is on the agent's list only, not on gatewayAgentFeatures,
// and the GATEWAY gates real behavior on it, fail-closed: a live-transcription
// ticket is minted for an agent target only on positive evidence the agent declared
// it (the ticket endpoint, handlePortalLiveTranscriptionTicket). Trying the route
// instead cannot work: a router without it answers 404 for /live/{model}, the same
// status it answers an unmanaged model with, so the failure could not be told from
// an unknown model.
//
// The agent module cannot import this package, so the agent names the identical
// string in its own registry (server-agent/internal/agent/features.go). The two
// spellings must stay equal; TestFullduplexProxyFeatureName pins this side.
const fullduplexProxyFeature = "fullduplex_proxy"

// realtimeProxyFeature is the agent-declared capability meaning: this agent's
// runtime router relays a WebSocket upgrade to the child it keys on the model in
// the path -- its GET /realtime/{model} route, the native route behind the
// gateway's /v1/realtime. Like fullduplexProxyFeature it is on the agent's list
// only, not on gatewayAgentFeatures, and the GATEWAY gates real behavior on it,
// fail-closed (realtimeTargetServed). Trying the route instead cannot work: a
// router without it answers 404 for /realtime/{model}, the same status it
// answers an unmanaged model with, so the failure could not be told from an
// unknown model.
//
// The agent module cannot import this package, so the agent names the identical
// string in its own registry (server-agent/internal/agent/features.go). The two
// spellings must stay equal; TestRealtimeProxyFeatureName pins this side.
const realtimeProxyFeature = "realtime_proxy"

// realtimeTargetServed reports whether target may serve a realtime session. Only
// an agent-launched (server_agent) target can: the WebSocket is relayed through
// the agent's runtime router, whose /realtime/{model} route exists only in an
// agent that has DECLARED realtime_proxy. AgentFeatures.Has is false for a server
// that has never reported (a gateway restart empties the registry until the next
// telemetry sample), for one whose last sample lacked the name, and for a nil
// registry, so the answer fails closed.
//
// Unlike transcriptionTargetServed and liveTranscriptionTargetServed, every other
// provider is NOT served: there is no direct realtime dial, so a target that is
// not behind an agent has no way to reach the model. The /v1/realtime handler
// calls this once the resolver has returned a target (the resolver already
// enforced openai_audio and the realtime:yes row).
func (s *Server) realtimeTargetServed(target routing.Target) bool {
	if target.Provider != routing.ProviderServerAgent {
		return false
	}
	return s.AgentFeatures.Has(target.ServerID, realtimeProxyFeature)
}

// agentFeaturesDTO is the GET /api/agent/v1/features response body. Unlike
// AgentProxyRoutesDTO/AgentRuntimeConfigDTO, the etag is carried ONLY in the
// ETag header (see handleAgentFeatures) -- there is no in-body etag field,
// since the body is nothing but the static feature list itself.
type agentFeaturesDTO struct {
	Features []string `json:"features"`
}

// handleAgentFeatures serves the gateway's declared feature list (spec §9) so
// the agent can compute the feature intersection at startup and on every WS
// reconnect. Deliberately no hello frame: this works identically for POST and
// WS agents, is cacheable, and needs no connection state machine.
//
// Like every other agent-token endpoint, the target server comes ONLY from
// the agent token (authenticateAgent); the response itself does not depend on
// serverID at all (the feature list is a gateway-wide constant), but auth is
// still required so an unauthenticated caller cannot probe the endpoint.
//
// A conditional GET (If-None-Match against the sha256 hex digest of the
// marshaled body) answers 304 with no body -- the steady state, so an agent
// polling before/after every reconnect does not re-fetch an unchanged list.
func (s *Server) handleAgentFeatures(w http.ResponseWriter, r *http.Request) {
	// Set on EVERY response path (before method/auth checks), matching every
	// other Bearer-token agent endpoint (agent_ca.go, agent_proxy_routes.go):
	// this traffic flows through the public listener behind fronting infra by
	// default and must never be cached there.
	w.Header().Set("Cache-Control", "no-store")
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	if _, ok := s.authenticateAgent(w, r); !ok {
		return
	}
	dto := agentFeaturesDTO{Features: gatewayAgentFeatures}
	raw, err := json.Marshal(dto)
	if err != nil {
		// gatewayAgentFeatures is a package-level []string constant: this can
		// only fail if that invariant is ever violated, never on live input.
		writeJSON(w, http.StatusInternalServerError, apierror.Response("agent_features.encode_failed", "could not encode feature list", ""))
		return
	}
	sum := sha256.Sum256(raw)
	etag := hex.EncodeToString(sum[:])
	w.Header().Set("ETag", `"`+etag+`"`)
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}
