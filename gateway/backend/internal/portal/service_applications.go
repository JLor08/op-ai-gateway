// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"regexp"
	"sort"
	"strings"
	"time"
)

// CodeApplicationNotFound/CodeMappingNotFound are ErrApplicationNotFound's/
// ErrMappingNotFound's API error codes, exported so the gateway's error
// mapper/handlers (internal/gateway/portal_application_endpoints.go,
// portal_mapping_endpoints.go) can share the exact value instead of
// re-hardcoding it.
const (
	CodeApplicationNotFound = "application.not_found"
	CodeMappingNotFound     = "mapping.not_found"
)

var (
	ErrApplicationNotFound      = errors.New(CodeApplicationNotFound)
	ErrApplicationTypeInvalid   = errors.New("application.type_invalid")
	ErrApplicationSchemeInvalid = errors.New("application.scheme_invalid")
	ErrApplicationPortInvalid   = errors.New("application.port_invalid")
	ErrApplicationFlavorInvalid = errors.New("application.flavor_invalid")
	// ErrApplicationEndpointModeInvalid rejects a responses_mode/messages_mode
	// that is not one of the three EndpointMode values. HTTP 400 (a malformed
	// request), mirroring ErrApplicationFlavorInvalid.
	ErrApplicationEndpointModeInvalid = errors.New("application.endpoint_mode_invalid")
	// ErrApplicationDecisionsPassthroughUnsupported rejects decisions_mode
	// "passthrough" for an application type whose server has no /v1/decisions
	// route (llama_cpp; ADR-098), where the request itself supplied the type:
	// every create and any update that sends "type". HTTP 400.
	ErrApplicationDecisionsPassthroughUnsupported = errors.New("application.decisions_passthrough_unsupported")
	// ErrApplicationDecisionsPassthroughConflict is the same refusal when the
	// incapable type is the STORED one and the update does not send "type":
	// well-formed, but it collides with the application's own state (the
	// live-timings conflict pattern). HTTP 409.
	ErrApplicationDecisionsPassthroughConflict = errors.New("application.decisions_passthrough_conflict")
	// ErrApplicationSystemOneTranslateUnsupported rejects systemone_mode
	// "translate" for a type that has no OpenAI /v1/decisions to translate to
	// (llama_cpp, vllm_sr; ADR-100), where the request supplied the type. HTTP 400.
	ErrApplicationSystemOneTranslateUnsupported = errors.New("application.systemone_translate_unsupported")
	// ErrApplicationSystemOneTranslateConflict is the same refusal when the
	// incapable type is the STORED one. HTTP 409.
	ErrApplicationSystemOneTranslateConflict = errors.New("application.systemone_translate_conflict")
	// ErrApplicationDecisionEmulationUnsupported rejects decisions_mode or
	// systemone_mode "emulate" for an application type whose server is no chat
	// engine that can emulate a decision endpoint
	// (routing.DecisionEmulationCapableKind is false: vllm_sr, strata, the
	// image/audio servers, server_agent itself, mock; #380), where the request
	// supplied the type. HTTP 400. Emulate on a server_agent mapping is set on
	// its runtime spec.
	ErrApplicationDecisionEmulationUnsupported = errors.New("application.decision_emulation_unsupported")
	// ErrApplicationDecisionEmulationConflict is the same refusal when the
	// incapable type is the STORED one. HTTP 409.
	ErrApplicationDecisionEmulationConflict = errors.New("application.decision_emulation_conflict")
	ErrApplicationStatusInvalid             = errors.New("application.status_invalid")
	ErrApplicationTuningInvalid             = errors.New("application.tuning_invalid")
	ErrApplicationHealthPathInvalid         = errors.New("application.health_path_invalid")
	ErrApplicationHealthIntervalInvalid     = errors.New("application.health_interval_invalid")
	ErrApplicationHealthModeInvalid         = errors.New("application.health_mode_invalid")
	// ErrApplicationBenchmarkIntervalInvalid rejects a negative or absurdly large
	// scheduled-benchmark interval (0 = off is allowed).
	ErrApplicationBenchmarkIntervalInvalid = errors.New("application.benchmark_interval_invalid")
	// ErrPathSuffixInvalid rejects a server/app path suffix that looks like a
	// scheme/host rather than a path (it is appended to the origin, so it must be
	// path-only). Shared by the server + application create/update paths. HTTP 400.
	ErrPathSuffixInvalid = errors.New("application.path_suffix_invalid")
	// ErrApplicationTokenHeaderInvalid rejects a custom upstream-token header name
	// that is not a simple HTTP field-name. HTTP 400.
	ErrApplicationTokenHeaderInvalid = errors.New("application.token_header_invalid")
	ErrApplicationConflict           = errors.New("application.port_conflict")
	ErrApplicationSyncFailed         = errors.New("application.sync_failed")
	// ErrApplicationProxyListenPortInvalid rejects a ProxyListenPort outside the
	// valid TCP port range (1..65535); 0 ("auto-assign") is always allowed.
	ErrApplicationProxyListenPortInvalid = errors.New("application.proxy_listen_port_invalid")
	// ErrApplicationProxyListenPortConflict rejects a non-zero ProxyListenPort
	// already used by another application on the same server.
	ErrApplicationProxyListenPortConflict = errors.New("application.proxy_listen_port_conflict")
	// ErrApplicationProxyExcludedPortConflict rejects proxy_excluded:true sent
	// together with an EXPLICIT non-zero proxy_listen_port. Silently zeroing
	// what the caller asked for in the same breath would be a lie; the STORED
	// port is a different matter and IS cleared, because that is the completion
	// of the instruction rather than a contradiction of it.
	ErrApplicationProxyExcludedPortConflict = errors.New("application.proxy_excluded_port_conflict")
	// ErrApplicationProxyEntryScheme rejects an EXPLICIT proxy_excluded:false
	// whose resulting state is https with no proxy port. The agent's proxy
	// forwards decrypted traffic to http://127.0.0.1:<Port>, so a PARTICIPATING
	// application must serve plaintext on its own port. Set scheme http; the
	// gateway flips it to https itself once the agent's TLS listener is
	// confirmed.
	ErrApplicationProxyEntryScheme = errors.New("application.proxy_entry_scheme")
	// ErrApplicationResponsesLiveTimingsUnsupported rejects an EXPLICIT
	// responses_live_timings_enabled:true whose RESULTING application type is
	// not a live-timings-capable kind (routing.LiveTimingsCapableKind), in the
	// case where the REQUEST ITSELF supplied that type: every create (whose
	// "type" is always the request's own) and any PATCH that sends "type"
	// alongside the flag. HTTP 400 -- such a body is internally contradictory
	// and can be judged without reading the stored row at all.
	//
	// The message names the offending type: the caller asserted something
	// about this row that its kind cannot carry, and storing false while
	// answering 200 would be a write that lies about its result. That is
	// ErrApplicationProxyExcludedPortConflict's argument above, applied to a
	// second field: "silently zeroing what the caller asked for in the same
	// breath would be a lie."
	//
	// An ABSENT field is never this error. It is the kind-dependent default on
	// create, and on update it is a CLEAR when the resulting type cannot
	// honour the flag -- clearing overrides nothing the operator said, because
	// a request that does not mention the field says nothing about it.
	ErrApplicationResponsesLiveTimingsUnsupported = errors.New("application.responses_live_timings_unsupported")
	// ErrApplicationResponsesLiveTimingsConflict rejects the SAME explicit
	// true when the incapable type is the one already STORED and the request
	// does not send "type" at all. HTTP 409, not 400: the request is
	// well-formed -- it would be accepted verbatim against a capable
	// application -- and it collides with this application's own state, which
	// is exactly the line ErrServerManagedRuntimeOnly and the three proxy
	// sentinels above already draw ("the request SHAPE is fine, it conflicts
	// with the target's own state", gateway/portal_application_endpoints.go:220-221).
	//
	// The distinction is drawn on req.Type != nil, NOT on whether the type
	// changed: a PATCH restating the same incapable type still supplied the
	// type it is judged against, so that is the 400 above. It reaches exactly
	// this one shape -- there is no create path to it, since a create always
	// carries its own type.
	ErrApplicationResponsesLiveTimingsConflict = errors.New("application.responses_live_timings_conflict")

	// CodeMappingNotFound is ErrMappingNotFound's API error code, exported for
	// the same reason as CodeApplicationNotFound above (portal_mapping_endpoints.go).
	ErrMappingNotFound            = errors.New(CodeMappingNotFound)
	ErrMappingGatewayNameRequired = errors.New("mapping.gateway_name_required")
	ErrMappingAppNameRequired     = errors.New("mapping.app_name_required")
	ErrMappingGatewayNameConflict = errors.New("mapping.gateway_name_conflict")
	ErrMappingStatusInvalid       = errors.New("mapping.status_invalid")
	ErrMappingMetricInvalid       = errors.New("mapping.metric_invalid")
	// ErrMappingCapabilityNameRequired rejects an empty (or whitespace-only)
	// KEY in a CapabilityVerdicts map. The store neither trims nor validates a
	// capability name -- on the DELETE path an unknown name, an unknown
	// mapping id and an empty name are all a benign nil on both drivers -- so
	// without this check a blank key would return 200 having done nothing at
	// all.
	ErrMappingCapabilityNameRequired = errors.New("mapping.capability_name_required")
	// ErrMappingCapabilityVerdictInvalid rejects a CapabilityVerdicts VALUE
	// that is not one of the three the field can carry ("yes", "no" or "" for
	// unknown). Without it a typo -- "true", "Yes", "unknown" -- would fall
	// into whichever branch the code treats as its default, and the only
	// sensible default is the reset: a mistyped verdict would silently DELETE
	// an established row instead of being refused.
	//
	// Unlike the name, the value is NOT trimmed. The name comes from an open
	// vocabulary an upstream may pad; the value is a closed three-item
	// enumeration this codebase defines, so whitespace in it is a client bug,
	// and reading " " as "hand this capability back to detection" would
	// destroy a verdict on a typo.
	ErrMappingCapabilityVerdictInvalid = errors.New("mapping.capability_verdict_invalid")
	// ErrMappingCapabilityConflict rejects a request that states a capability
	// in CapabilityVerdicts while ALSO sending that capability's LEGACY
	// boolean (vision_capable <-> "vision", is_mtp <-> "mtp"). The two fields
	// are read by different rules -- the map against the stored row, the
	// boolean against the two-state fold -- so one request carrying both is
	// two different instructions about one row, and guessing which the caller
	// meant would silently write or silently keep a verdict nobody asked for.
	// The portal's own form sends only the map (see MappingForm's submit); a
	// client that sends both has a bug worth surfacing.
	ErrMappingCapabilityConflict = errors.New("mapping.capability_conflict")
	// ErrMappingCapabilityDuplicate rejects a CapabilityVerdicts map holding
	// TWO keys that name the SAME capability once trimmed --
	// `{"vision": "no", " vision": "yes"}`. That is the boolean conflict above
	// in another shape: the caller has told us two different things about one
	// row, and there is nothing to choose between them. Silently picking one
	// would be the worse answer, because WHICH one is arbitrary: both intents
	// survive normalization, both compare equal in its sort (sort.Slice is not
	// stable), and the single upsert they reach is last-write-wins, so the
	// stored verdict follows Go's map iteration order.
	//
	// An exactly-duplicate JSON key -- `{"vision":"no","vision":"yes"}` -- is
	// NOT this case and is not rejected: encoding/json collapses it to one map
	// entry (the last value wins) before any of this code sees it.
	ErrMappingCapabilityDuplicate = errors.New("mapping.capability_duplicate")
	// ErrMappingCapabilityReserved rejects a request that states a verdict a
	// manual row must not carry -- see reservedManualVerdicts. It is the one
	// narrowing of the otherwise open name vocabulary, and it is deliberately
	// narrow in TWO ways: it refuses a verdict rather than a name, and it never
	// refuses the RESET (""). A refusal that also blocked the reset would leave
	// a row a pre-reservation deployment already stores permanently
	// uncorrectable -- the very objection normalizeCapabilityVerdicts' own doc
	// raises against name-whitelisting, and the reason §11.1 can record "a
	// manual verdict has no way back" as closed.
	ErrMappingCapabilityReserved = errors.New("mapping.capability_reserved")
)

// reservedManualVerdicts are the (capability, verdict) pairs an operator may not
// state, because a `manual` row is rank 3 -- above every automated source -- and
// nothing re-derives one, so each of these would permanently override the only
// writer entitled to establish it. (image, no) was the first entry added before
// its writer existed; that writer is now the sdcpp_capabilities probe
// (routing.CapabilitySourceSdcppCapabilities).
//
// It is keyed on the PAIR, not on the name, and that is the whole design. A
// name-keyed list was the first cut and it was wrong: this row has TWO consumers
// that read it with OPPOSITE semantics, so "an operator may not touch this name"
// removes real capability on the consumer #81 was not about.
//
//   - routing.CapabilityLiveProgress + CapabilityNo is the pair issue #81 named,
//     and the only one with a silent, permanent, cross-endpoint cost. The row
//     reaches routing.Target.LiveProgressSupport through the source-blind
//     candidate join, a "no" becomes "unsupported", and gateway's Responses
//     passthrough gate reads exactly that string as a VETO. So a manual "no"
//     disables the operator's own responses_live_timings_enabled switch on a
//     DIFFERENT endpoint from the one they were thinking about, invisibly and
//     for good: no /props probe can repair it (rank 1 loses to rank 3), and the
//     mapping form cannot clear it either, since that form submits "mtp" and
//     "vision" only.
//
//     Its cost is recorded rather than hidden, and it is NARROW -- narrower
//     than an earlier cut of this comment claimed. A manual "no" only ever
//     bought anything where something else would otherwise have SENT the
//     parameters, and on the translate path that is wantsLiveProgress's shape
//     clause, which holds only llama_cpp and vllm. So:
//
//     For every kind off that clause -- llama_swap, litellm, tgi, ollama,
//     custom -- the absence of a row ALREADY means "do not send", so a manual
//     "no" was redundant. vLLM tolerates both parameters (its request models
//     allow unknown fields and continuous_usage_stats is a first-class field),
//     so it has nothing to refuse. And for a llama_cpp upstream that really
//     does refuse them, the /props detector writes "unsupported" ITSELF at
//     rank 1, off a document whose params object lacks timings_per_token --
//     which is precisely the older-build case.
//
//     What is left is one row of that table: a llama_cpp-typed upstream that
//     refuses the parameters and has NO probe path configured, which is the
//     portal's default (CreateApplication takes ContextProbePath verbatim and
//     app_health skips a probe when it is empty). There, and only there, a
//     manual "no" was the single durable way to stop paying one wasted round
//     trip per mapping per memo TTL -- neither rejection path persists
//     anything, both write only the in-process memo. That operator now has a
//     better remedy than the pin they lost: configuring the probe path lets the
//     detector answer authoritatively at rank 1, and unlike a manual row it is
//     re-derived when the build changes.
//
//     The trade is deliberate either way: a silent permanent veto on a control
//     the operator explicitly switched ON is worse than a bounded,
//     self-healing round trip on one configuration that has its own fix.
//
//   - CapabilityLiveProgress + CapabilityYes is deliberately ALLOWED, and an
//     earlier cut of this rule refused it on a justification that was false.
//     The claim was that an operator cannot attest a server build's request
//     schema "which the probe would otherwise establish honestly". The second
//     half of that is true for less of the population than it sounds: the
//     detectors are DOCUMENT-keyed, not type-keyed, so a probe establishes this
//     row for anything that answers the configured probe path with a llama.cpp
//     /props document -- including a server_agent child whose resolved type is
//     "custom" but whose binary is llama-server (collector.LiveProgressProbePath
//     says so outright: the path is deliberately not type-derived, "exactly the
//     case this detector exists to recover"), and a proxy an operator pointed at
//     /props. Where it holds is the rest: a tolerant upstream that serves no such
//     document (tgi, or a litellm forwarding elsewhere) and any mapping with no
//     probe path configured at all.
//
//     For THAT population a manual "yes" is the only opt-in that ever existed,
//     because internal/provider's wantsLiveProgress decides on this verdict in
//     BOTH directions ("supported" returns true AHEAD of its shape clause, which
//     covers only llama_cpp and vllm). And even where a probe does answer, the
//     manual row is rank 3 against its rank 1, so allowing "yes" is also how an
//     operator overrides a detector they have reason to distrust -- the same
//     thing every other manual verdict is for. It is harmless on the Responses
//     side either way, where condition 5 is a veto and a positive verdict
//     permits nothing the veto has not already allowed.
//
//   - routing.CapabilitySpeculationObserved is reserved in BOTH directions,
//     because it loses nothing: its only writer is the gateway's own observation
//     of drafted tokens on relayed traffic, at rank 1 and at most once per
//     mapping per PROCESS lifetime, so a manual row is never repaired even by a
//     restart; nothing routes, scores or filters on it, so no operator control
//     is being taken away; and its verdict is structurally positive-only -- the
//     absence of drafted tokens is "no evidence", never "does not speculate" --
//     so a "no" states something the vocabulary cannot mean.
//
// "mtp" is on NEITHER list, and that asymmetry is the rule rather than a habit:
// it is the one internal name that HAS an operator control, on the mapping form,
// whose rank-3 manual row is exactly how the operator is meant to pin it
// (nothing re-derives "mtp" either, which is why it needs that permanence).
// Reserving it would break a shipped control.
//
// routing.CapabilityImageEdit is on NEITHER list either, and for the opposite
// reason from "mtp"'s permanence: this is a DENY list, and the pair
// (image_edit, no) is the operator's opt-out from the derived capability
// (routing.ImpliedImageEdit -- image:yes and no such row). It is the whole
// mechanism by which an operator removes edit from a model that generates
// images, so reserving it would forbid the one row the design needs. The
// (image, no) entry above is exactly why the opt-out is a SEPARATE image_edit
// row instead of a "no" on image itself: that pair is reserved, and a "no" on
// image would take generation away as well. (image_edit, yes) stays writable
// too, though inert -- the gate derives yes from image -- since refusing it
// would say something the gate does not. Nothing here needs a change for the
// capability to work: the name vocabulary is open (routing.ValidateCapabilityRow,
// normalizeCapabilityVerdicts), which TestManualImageEditNoIsAWritableOptOutAndResettable
// pins. The agent side is the mirror image: reservedAgentCapabilityNames DOES
// list the name, because no agent has any business writing it.
//
// This is the portal's own rule, not a shared one. The gateway's agent-ingest
// boundary refuses these NAMES outright from a reported verdict
// (reservedAgentCapabilityNames), and there a name is the right key because the
// threat is a buggy or hostile agent's bytes rather than an admin request that
// looks entirely reasonable. internal/portal may not import internal/gateway (a
// frozen forbidden edge), so the two are separate lists keyed on the same
// routing.Capability* constants.
var reservedManualVerdicts = map[string]map[string]bool{
	routing.CapabilityLiveProgress: {routing.CapabilityNo: true},
	routing.CapabilitySpeculationObserved: {
		routing.CapabilityYes: true,
		routing.CapabilityNo:  true,
	},
	// routing.CapabilityImage + CapabilityNo was reserved BEFORE its writer
	// existed, which was unusual for this list and bought at zero cost. Under
	// ADR-042 an absent row already refuses, so an operator loses no
	// expressiveness: "cannot generate images" is saying nothing. What it
	// prevents is a permanent veto -- a manual row is rank 3, outranks every
	// automated source, and nothing re-derives it, so a manual `no` would
	// outrank the writer entitled to establish it forever, against a
	// genuinely capable model. That writer is a read of stable-diffusion.cpp's
	// own /sdcpp/v1/capabilities (routing.CapabilitySourceSdcppCapabilities),
	// by either of its two producers: the gateway health loop's, for a
	// stable_diffusion_cpp application, and the agent's, for an sd-server
	// child it launched. It is the first source whose image "no" is real,
	// because its supported_modes list is exhaustive (Ollama's
	// declared-capability array, the only other probe that reports image at
	// all, is not, so it can only say yes). (image, yes) stays writable: it
	// is the operator's override of that probe, and it remains the
	// enablement path where no probe verdict exists -- an agent-launched
	// sd-server child that has never run, so nothing has read its document
	// yet, or one whose agent predates the source and so never reports it.
	routing.CapabilityImage: {routing.CapabilityNo: true},
	// routing.CapabilitySpeech + CapabilityNo is reserved for the same reason
	// and on the same terms as (image, no): an absent row already refuses a
	// speech request, so "cannot synthesise speech" costs the operator nothing to
	// leave unsaid, while a manual no is rank 3 and would outrank forever the
	// writer entitled to establish it -- a read of audio.cpp's own /v1/models
	// listing (routing.CapabilitySourceAudioCppModels), by either of its two
	// producers: the gateway health loop's, for an audio_cpp application, and
	// the agent's, for an audio.cpp child it launched. The listing's per-model
	// task is authoritative for a model it names, so its no is real.
	// (speech, yes) stays writable: it is the operator's override of that probe
	// and the enablement path for a model the listing does not name (the listing
	// was first taken to name loaded models only, so that was every model not
	// currently loaded; audio.cpp v0.9.1 also names an unloaded one).
	routing.CapabilitySpeech: {routing.CapabilityNo: true},
	// routing.CapabilityTranscription + CapabilityNo is reserved for the same
	// reason and on the same terms as (speech, no): an absent row already refuses
	// a transcription request, so "cannot transcribe audio" costs the operator
	// nothing to leave unsaid, while a manual no is rank 3 and would outrank
	// forever the writer entitled to establish it -- a read of audio.cpp's own
	// /v1/models listing, by either of the same two producers (the gateway health
	// loop and the agent), whose per-model task ("asr" for transcription) is
	// authoritative, so its no is real. (transcription, yes) stays writable: it
	// is the operator's override of that probe and the enablement path for a
	// model the listing does not name or does not give a task, or one whose
	// agent predates the source and so never reports it.
	routing.CapabilityTranscription: {routing.CapabilityNo: true},
	// routing.CapabilityTranscriptionStreaming + CapabilityNo is reserved on the same
	// terms as (transcription, no): an absent row already answers a streamed
	// transcription with the buffered one-shot, so "cannot stream" costs the operator
	// nothing to leave unsaid, while a manual no is rank 3 and would outrank forever
	// the writer entitled to establish it -- a read of audio.cpp's own /v1/models
	// listing (routing.CapabilitySourceAudioCppModels), whose per-model mode
	// ("offline" or "streaming") is authoritative for a model it names. A stale manual
	// no would otherwise keep a model that streams buffered, with nothing to show
	// why. (transcription_streaming, yes) stays writable: it is the operator's
	// override of that probe and the enablement path for a model whose mode the
	// listing does not state, or one whose agent predates the verdict.
	routing.CapabilityTranscriptionStreaming: {routing.CapabilityNo: true},
	// routing.CapabilitySpeechStreaming + CapabilityNo is reserved on the same
	// terms as (transcription_streaming, no), its transcriber-side twin: an absent
	// row already answers a streamed speech request with the buffered one-shot, so
	// "cannot stream" costs the operator nothing to leave unsaid, while a manual no
	// is rank 3 and would outrank forever the writer entitled to establish it -- a
	// read of audio.cpp's own /v1/models listing (routing.CapabilitySourceAudioCppModels),
	// whose per-model mode ("offline" or "streaming") is authoritative for a speech
	// model it names. A stale manual no would otherwise keep a model that streams
	// buffered, with nothing to show why. (speech_streaming, yes) stays writable: it
	// is the operator's override of that probe and the enablement path for a model
	// whose mode the listing does not state, or one whose agent predates the verdict.
	routing.CapabilitySpeechStreaming: {routing.CapabilityNo: true},
	// routing.CapabilitySpeechClone + CapabilityNo is reserved on the same terms as
	// the audio.cpp axes above. An absent speech_clone row already reads as "not a
	// clone model" (speechCloneFlagsByName folds false, so the chat picker offers
	// it), so "is not a clone model" costs the operator nothing to leave unsaid,
	// while a manual no is rank 3 and would outrank forever the writer entitled to
	// establish the fact -- a read of audio.cpp's own /v1/models listing
	// (routing.CapabilitySourceAudioCppModels), whose per-model task ("clon") is
	// authoritative for a model it names. A stale manual no would permanently
	// FORCE-OFFER a genuine clone model into the chat speech picker, where every
	// send fails for want of a reference voice -- exactly the broken affordance #252
	// removes. (speech_clone, yes) stays writable: it is the operator's override to
	// hide a clone model the listing has not classified, or a non-audio.cpp speech
	// model they know needs a reference voice.
	routing.CapabilitySpeechClone: {routing.CapabilityNo: true},
	// routing.CapabilityDecision + CapabilityNo is reserved on the same terms as
	// (speech, no): an absent row already refuses a decision request, so "is not
	// a decision model" costs the operator nothing to leave unsaid, while a manual
	// no is rank 3 and would outrank forever the writer entitled to establish the
	// fact -- the gateway's systemone_probe (routing.CapabilitySourceSystemOneProbe).
	// (decision, yes) stays writable as the operator's override of that probe.
	routing.CapabilityDecision: {routing.CapabilityNo: true},
	// routing.CapabilityDecisionOpenAI + CapabilityNo likewise: the gateway's
	// decisions_probe (routing.CapabilitySourceDecisionsProbe) is the writer
	// entitled to establish the fact; (decision_openai, yes) stays writable as
	// the operator's override. routing.CapabilityAnyDecision is derived and
	// never a row name at all: see normalizeCapabilityVerdicts.
	routing.CapabilityDecisionOpenAI: {routing.CapabilityNo: true},
	// routing.CapabilityImageEdit is deliberately ABSENT: see the doc comment above.
}

// reservedManualVerdict reports whether stating verdict for capability is
// refused. An empty verdict is a RESET and is never refused: see
// ErrMappingCapabilityReserved.
func reservedManualVerdict(capability, verdict string) bool {
	if verdict == "" {
		return false
	}
	return reservedManualVerdicts[capability][verdict]
}

const (
	defaultApplicationTimeoutMS          = 30000
	defaultApplicationAffinityTTLSeconds = 1800
	defaultApplicationHealthCheckPath    = "/v1/health"
	// defaultServerAgentTimeoutMS is the TimeoutMS default for
	// routing.ProviderServerAgent applications. For a non-streaming request
	// Application.TimeoutMS is a TOTAL request deadline: it starts when the
	// provider adapter is entered and is never reset by upstream activity,
	// covering the dial, the request write, the silent wait for response
	// headers, and the full body read. An agent-managed runtime's very first
	// request for a cold model must wait for that model process to start and
	// load, which for a large model can take minutes -- with the stock 30s
	// default every cold start would reproducibly fail with 502
	// provider.timeout. It also sets a benchmark stream's first-data budget
	// (a Load, the context and VRAM probes, a benchmark, the model warmer):
	// such a stream may wait max(TimeoutMS, the benchmark stream idle budget:
	// the stream idle timeout, or 2 minutes when it is disabled) for its
	// first data while the upstream keeps the connection alive
	// (gateway.coldStartBudget), within any outer bound of its caller (the
	// model warmer's own 60s ceiling ends a warm first).
	defaultServerAgentTimeoutMS = 600000
	// defaultStableDiffusionTimeoutMS is the TimeoutMS default for
	// ProviderStableDiffusionCpp, for the same reason as the server_agent
	// value above: for a non-streaming (image) request, TimeoutMS is a TOTAL
	// request deadline. A 512x512 generation measured ~17s against a real
	// sd-server, and that server's own reported limits permit 4096x4096,
	// which is far slower. With the stock 30s default an ordinary image
	// request fails as 502 provider.timeout. Its benchmark streams take
	// their first-data budget from TimeoutMS the same way as server_agent's
	// above.
	defaultStableDiffusionTimeoutMS = 600000
	// defaultAudioCppTimeoutMS is the TimeoutMS default for ProviderAudioCpp,
	// for the same reason as the image value above: a speech synthesis is a
	// non-streaming request, so TimeoutMS is a TOTAL request deadline, and a
	// long input can take longer than the stock 30s to render. With that
	// default it would fail as 502 provider.timeout.
	defaultAudioCppTimeoutMS = 600000
	// defaultVllmSRTimeoutMS is the TimeoutMS default for ProviderVllmSR: a
	// decision request may wait on a cold model load or a first-start model
	// download in the router, which routinely exceeds the stock 30s.
	defaultVllmSRTimeoutMS = 600000
)

// ApplicationDTO is the portal-facing representation of a routing.Application.
// Endpoint is derived (never stored) from the owning server's domain.
type ApplicationDTO struct {
	ID                 string   `json:"id"`
	ServerID           string   `json:"server_id"`
	Type               string   `json:"type"`
	Port               int      `json:"port"`
	Scheme             string   `json:"scheme"`
	Endpoint           string   `json:"endpoint"`
	APIFlavors         []string `json:"api_flavors"`
	Priority           int      `json:"priority"`
	Weight             int      `json:"weight"`
	TimeoutMS          int      `json:"timeout_ms"`
	AffinityTTLSeconds int      `json:"affinity_ttl_seconds"`
	// AdmissionQueueTimeoutSeconds bounds how long an unpinned request -- or a pinned one
	// that needs a free live slot on this application's server -- waits in the CP4
	// admission queue for a free concurrency slot; 0 = wait until the client aborts.
	AdmissionQueueTimeoutSeconds int    `json:"admission_queue_timeout_seconds"`
	Status                       string `json:"status"`
	AlwaysReachable              bool   `json:"always_reachable"`
	HealthCheckPath              string `json:"health_check_path"`
	// HealthCheckMode is the resolved (effective) mode — always_reachable |
	// health_path | model_sync — never empty on the wire even for pre-mode rows.
	HealthCheckMode string `json:"health_check_mode"`
	// HealthCheckIntervalSeconds is the per-application probe cadence in seconds;
	// 0 means "follow the system-wide setting" (Default in the UI), > 0 is Custom.
	HealthCheckIntervalSeconds int `json:"health_check_interval_seconds"`
	// ResponsesMode / MessagesMode are the per-endpoint EndpointMode
	// (disabled | translate | passthrough) for Codex /v1/responses resp.
	// Claude Code /v1/messages. Serialized as the lowercase enum string.
	ResponsesMode string `json:"responses_mode"`
	MessagesMode  string `json:"messages_mode"`
	// DecisionsMode (auto | translate | passthrough | emulate | disabled) and
	// SystemOneMode (auto | passthrough | translate | emulate | disabled) are the
	// modes of POST /v1/decisions and POST /v1/systemone (ADR-098, ADR-100, #380).
	DecisionsMode string `json:"decisions_mode"`
	SystemOneMode string `json:"systemone_mode"`
	// LoadedModelsPath / LoadedModelsFormat configure the optional loaded-model
	// probe: the upstream endpoint path to poll + the response-parser hint
	// ("" / "auto" / "openai" / "llama_swap" / "llama_cpp"). Empty path = off.
	LoadedModelsPath   string `json:"loaded_models_path"`
	LoadedModelsFormat string `json:"loaded_models_format"`
	// ContextProbePath is the optional upstream path GET to learn context size
	// (llama.cpp /props). Empty = off.
	ContextProbePath string `json:"context_probe_path"`
	// CapacityProbePath is the optional upstream path GET to learn the saturation
	// signal used by the capacity benchmark (llama.cpp /metrics, or /props|/slots).
	// Empty = off.
	CapacityProbePath string `json:"capacity_probe_path"`
	// AppPathSuffix is an optional URL path segment appended to the origin (after
	// the server's path suffix) when composing the reachable base URL. Empty = none.
	AppPathSuffix string `json:"app_path_suffix"`
	// APITokenSet reports whether an upstream API token is stored for this
	// application. The token VALUE is write-only and NEVER returned on the wire.
	APITokenSet bool `json:"api_token_set"`
	// APITokenHeader is the optional custom header name used for the upstream token;
	// empty ⇒ "Authorization: Bearer <token>".
	APITokenHeader string `json:"api_token_header"`
	// BenchmarkScheduleEnabled + BenchmarkScheduleIntervalSeconds configure the P5
	// scheduled benchmark mode (0 seconds = unset). OpportunisticMetricsEnabled
	// turns on the P5 opportunistic-EWMA mode. All default false/0 = feature OFF.
	BenchmarkScheduleEnabled         bool `json:"benchmark_schedule_enabled"`
	BenchmarkScheduleIntervalSeconds int  `json:"benchmark_schedule_interval_seconds"`
	OpportunisticMetricsEnabled      bool `json:"opportunistic_metrics_enabled"`
	// ResponsesLiveTimingsEnabled is the operator's opt-in to asking a capable
	// upstream for mid-stream timings on a passthrough /v1/responses stream
	// (migration 80). Set from the RAW column and always the STORED value --
	// which, given the write paths' refusal rule, is also always a value this
	// application's TYPE can honour: a create/update that asks for true on a
	// kind that cannot is refused -- 400 when the request supplied that kind,
	// 409 when it is the stored one -- and never stored as false.
	ResponsesLiveTimingsEnabled bool `json:"responses_live_timings_enabled"`
	// ProxyListenPort is the gateway-managed TLS port the agent's local proxy
	// listens on for this application (P4 HTTPS-switch); 0 = not yet assigned
	// (the gateway auto-assigns it once the app needs one). Not user-editable
	// in the portal UI — surfaced read-only for operator visibility.
	ProxyListenPort int `json:"proxy_listen_port"`
	// ProxyExcluded is the operator's opt-out from the gateway-guided TLS proxy
	// (migration 70). Set from the RAW column, never derived: the backfill plus
	// the normalization in Create/UpdateApplication make the column
	// authoritative for every row this service can produce.
	ProxyExcluded bool `json:"proxy_excluded"`
	// Reachable + LastCheckedAt are operational reachability metadata enriched
	// from the app-health registry on the servers/applications endpoints (not on
	// model DTOs). A nil reader or a never-probed application reports
	// Reachable=true with a nil LastCheckedAt.
	Reachable     bool       `json:"reachable"`
	LastCheckedAt *time.Time `json:"last_checked_at"`
	CreatedAt     time.Time  `json:"created_at"`
}

type ApplicationListResponse struct {
	Data []ApplicationDTO `json:"data"`
}

type CreateApplicationRequest struct {
	Type                             string   `json:"type"`
	Port                             int      `json:"port"`
	Scheme                           string   `json:"scheme"`
	APIFlavors                       []string `json:"api_flavors"`
	Priority                         int      `json:"priority"`
	Weight                           int      `json:"weight"`
	TimeoutMS                        int      `json:"timeout_ms"`
	AffinityTTLSeconds               int      `json:"affinity_ttl_seconds"`
	AdmissionQueueTimeoutSeconds     int      `json:"admission_queue_timeout_seconds"`
	Status                           string   `json:"status"`
	AlwaysReachable                  bool     `json:"always_reachable"`
	HealthCheckPath                  string   `json:"health_check_path"`
	HealthCheckMode                  string   `json:"health_check_mode"`
	HealthCheckIntervalSeconds       int      `json:"health_check_interval_seconds"`
	ResponsesMode                    string   `json:"responses_mode"`
	MessagesMode                     string   `json:"messages_mode"`
	DecisionsMode                    string   `json:"decisions_mode"`
	SystemOneMode                    string   `json:"systemone_mode"`
	LoadedModelsPath                 string   `json:"loaded_models_path"`
	LoadedModelsFormat               string   `json:"loaded_models_format"`
	ContextProbePath                 string   `json:"context_probe_path"`
	CapacityProbePath                string   `json:"capacity_probe_path"`
	AppPathSuffix                    string   `json:"app_path_suffix"`
	APIToken                         string   `json:"api_token"`
	APITokenHeader                   string   `json:"api_token_header"`
	BenchmarkScheduleEnabled         bool     `json:"benchmark_schedule_enabled"`
	BenchmarkScheduleIntervalSeconds int      `json:"benchmark_schedule_interval_seconds"`
	OpportunisticMetricsEnabled      bool     `json:"opportunistic_metrics_enabled"`
	// ResponsesLiveTimingsEnabled opts this application in to the
	// live-timings request parameter on its passthrough /v1/responses streams.
	//
	// A POINTER, like ProxyExcluded below, and for both of that field's
	// reasons at once. First, absent must be distinguishable from an explicit
	// false, because absent is what gets the kind-dependent default (ON for
	// llama_cpp) and false is a deliberate off; with a plain bool the
	// default could never fire for any client that sends the key -- which
	// includes every portal form, since they send one whole body for create
	// and update alike. Second, absent is what distinguishes a NON-MENTION
	// from an ASSERTION: an explicit true on a kind that cannot honour it is
	// refused (ErrApplicationResponsesLiveTimingsUnsupported), while an absent
	// field on such a kind simply takes the default. A plain bool collapses
	// those into one request and neither rule can be written.
	ResponsesLiveTimingsEnabled *bool `json:"responses_live_timings_enabled,omitempty"`
	// ProxyListenPort: 0 = auto-assign (default; gateway-managed). A caller may
	// set it explicitly, validated unique per server + in the TCP port range.
	ProxyListenPort int `json:"proxy_listen_port"`
	// ProxyExcluded opts the application out of the gateway-guided TLS proxy.
	//
	// A POINTER, unlike the other plain create-path fields beside it, and
	// deliberately so: the normalization below must distinguish "the
	// caller said false" from "the caller said nothing", which is what keeps a
	// pre-70 API client producing exactly the state it always produced.
	ProxyExcluded *bool `json:"proxy_excluded,omitempty"`
}

type UpdateApplicationRequest struct {
	Type                         *string   `json:"type,omitempty"`
	Port                         *int      `json:"port,omitempty"`
	Scheme                       *string   `json:"scheme,omitempty"`
	APIFlavors                   *[]string `json:"api_flavors,omitempty"`
	Priority                     *int      `json:"priority,omitempty"`
	Weight                       *int      `json:"weight,omitempty"`
	TimeoutMS                    *int      `json:"timeout_ms,omitempty"`
	AffinityTTLSeconds           *int      `json:"affinity_ttl_seconds,omitempty"`
	AdmissionQueueTimeoutSeconds *int      `json:"admission_queue_timeout_seconds,omitempty"`
	Status                       *string   `json:"status,omitempty"`
	AlwaysReachable              *bool     `json:"always_reachable,omitempty"`
	HealthCheckPath              *string   `json:"health_check_path,omitempty"`
	HealthCheckMode              *string   `json:"health_check_mode,omitempty"`
	HealthCheckIntervalSeconds   *int      `json:"health_check_interval_seconds,omitempty"`
	ResponsesMode                *string   `json:"responses_mode,omitempty"`
	MessagesMode                 *string   `json:"messages_mode,omitempty"`
	DecisionsMode                *string   `json:"decisions_mode,omitempty"`
	SystemOneMode                *string   `json:"systemone_mode,omitempty"`
	LoadedModelsPath             *string   `json:"loaded_models_path,omitempty"`
	LoadedModelsFormat           *string   `json:"loaded_models_format,omitempty"`
	ContextProbePath             *string   `json:"context_probe_path,omitempty"`
	CapacityProbePath            *string   `json:"capacity_probe_path,omitempty"`
	// AppPathSuffix / APIToken / APITokenHeader use the keep/clear/replace sentinel:
	// nil = keep the stored value, "" = clear, a value replaces. The token value is
	// write-only (sealed on write, never returned in the DTO).
	AppPathSuffix                    *string `json:"app_path_suffix,omitempty"`
	APIToken                         *string `json:"api_token,omitempty"`
	APITokenHeader                   *string `json:"api_token_header,omitempty"`
	BenchmarkScheduleEnabled         *bool   `json:"benchmark_schedule_enabled,omitempty"`
	BenchmarkScheduleIntervalSeconds *int    `json:"benchmark_schedule_interval_seconds,omitempty"`
	OpportunisticMetricsEnabled      *bool   `json:"opportunistic_metrics_enabled,omitempty"`
	// ResponsesLiveTimingsEnabled: nil = keep the stored value, the house
	// sentinel -- except that a nil against a resulting type that cannot
	// honour the flag CLEARS it, and a non-nil true against such a type is
	// refused. Whether the request ALSO sends Type above decides which of the
	// two refusal sentinels comes back (400 vs 409). See UpdateApplication.
	ResponsesLiveTimingsEnabled *bool `json:"responses_live_timings_enabled,omitempty"`
	// ProxyListenPort: nil = keep the stored value (gateway-managed; the portal
	// UI never sends this). 0 resets to auto-assign; a positive value sets it
	// explicitly, validated unique per server + in the TCP port range.
	ProxyListenPort *int `json:"proxy_listen_port,omitempty"`
	// ProxyExcluded: nil = keep the stored value, the house sentinel. See the
	// create request's field for why participation is a pointer on BOTH paths.
	ProxyExcluded *bool `json:"proxy_excluded,omitempty"`
}

// ListApplications returns every application on serverID for an owner-or-admin principal.
func (s *Service) ListApplications(ctx context.Context, principal auth.Token, serverID string) (ApplicationListResponse, error) {
	server, err := s.authorizeServer(ctx, principal, serverID)
	if err != nil {
		return ApplicationListResponse{}, err
	}
	apps, err := s.routes.ApplicationsByServer(ctx, server.ID)
	if err != nil {
		return ApplicationListResponse{}, err
	}
	out := make([]ApplicationDTO, 0, len(apps))
	for _, app := range apps {
		out = append(out, s.enrichReachability(applicationDTO(server, app)))
	}
	return ApplicationListResponse{Data: out}, nil
}

// CreateApplication validates and persists a new application under serverID.
//
// Managed-runtime-only gate (Task 6): a server with ManagedRuntimeOnly set
// may only host agent-managed model processes, so any create whose type is
// not routing.ProviderServerAgent is rejected with ErrServerManagedRuntimeOnly
// (409 -- a conflict with the server's own configuration, not a malformed
// request). The comparison uses the RAW requested type, deliberately checked
// BEFORE normalizeApplicationType below: "server_agent" itself is exempt from
// this gate -- and, since Task 10 registered "server_agent" as a creatable
// type, that exemption now lets a ManagedRuntimeOnly server actually accept
// the server_agent creates the flag exists to allow (before Task 10,
// normalizeApplicationType did not accept "server_agent" at all, so every
// create on such a server still failed one way or another; this ordering
// only guaranteed the failure was ErrApplicationTypeInvalid, never the
// misleading ErrServerManagedRuntimeOnly).
func (s *Service) CreateApplication(ctx context.Context, principal auth.Token, serverID string, req CreateApplicationRequest) (ApplicationDTO, error) {
	server, err := s.authorizeServer(ctx, principal, serverID)
	if err != nil {
		return ApplicationDTO{}, err
	}
	if server.ManagedRuntimeOnly && strings.TrimSpace(req.Type) != routing.ProviderServerAgent {
		return ApplicationDTO{}, ErrServerManagedRuntimeOnly
	}
	appType, err := normalizeApplicationType(req.Type)
	if err != nil {
		return ApplicationDTO{}, err
	}
	scheme, err := normalizeApplicationScheme(req.Scheme)
	if err != nil {
		return ApplicationDTO{}, err
	}
	port, err := normalizeApplicationPort(req.Port)
	if err != nil {
		return ApplicationDTO{}, err
	}
	flavors, err := normalizeApplicationFlavors(req.APIFlavors)
	if err != nil {
		return ApplicationDTO{}, err
	}
	// Every supported upstream now serves both native endpoints (spec §6), so
	// an absent responses_mode/messages_mode defaults to passthrough rather
	// than Go's bool zero value (the old native_*=false/"translate" default).
	responsesMode := routing.EndpointModePassthrough
	if strings.TrimSpace(req.ResponsesMode) != "" {
		m, ok := validEndpointMode(req.ResponsesMode)
		if !ok {
			return ApplicationDTO{}, ErrApplicationEndpointModeInvalid
		}
		responsesMode = m
	}
	messagesMode := routing.EndpointModePassthrough
	if strings.TrimSpace(req.MessagesMode) != "" {
		m, ok := validEndpointMode(req.MessagesMode)
		if !ok {
			return ApplicationDTO{}, ErrApplicationEndpointModeInvalid
		}
		messagesMode = m
	}
	decisionsMode, systemOneMode, err := createDecisionModes(req.DecisionsMode, req.SystemOneMode, appType)
	if err != nil {
		return ApplicationDTO{}, err
	}
	status, err := normalizeApplicationStatus(req.Status)
	if err != nil {
		return ApplicationDTO{}, err
	}
	if err := validateApplicationTuning(req.Priority, req.Weight, req.TimeoutMS, req.AffinityTTLSeconds, req.AdmissionQueueTimeoutSeconds); err != nil {
		return ApplicationDTO{}, err
	}
	healthCheckPath, err := normalizeApplicationHealthCheckPath(req.HealthCheckPath)
	if err != nil {
		return ApplicationDTO{}, err
	}
	healthMode, err := normalizeHealthCheckMode(req.HealthCheckMode)
	if err != nil {
		return ApplicationDTO{}, err
	}
	// Back-compat: a legacy client that sets only always_reachable (no explicit
	// mode) means the always-reachable mode.
	if strings.TrimSpace(req.HealthCheckMode) == "" && req.AlwaysReachable {
		healthMode = routing.HealthCheckModeAlwaysReachable
	}
	if err := validateApplicationHealthCheckInterval(req.HealthCheckIntervalSeconds); err != nil {
		return ApplicationDTO{}, err
	}
	if err := validateApplicationBenchmarkInterval(req.BenchmarkScheduleIntervalSeconds); err != nil {
		return ApplicationDTO{}, err
	}
	appPath, err := checkPathSuffix(req.AppPathSuffix)
	if err != nil {
		return ApplicationDTO{}, err
	}
	apiTokenHeader, err := checkHeaderName(req.APITokenHeader)
	if err != nil {
		return ApplicationDTO{}, err
	}
	proxyListenPort, err := normalizeApplicationProxyListenPort(req.ProxyListenPort)
	if err != nil {
		return ApplicationDTO{}, err
	}
	proxyPortTaken, err := s.proxyListenPortTakenOnServer(ctx, server.ID, proxyListenPort, "")
	if err != nil {
		return ApplicationDTO{}, err
	}
	if proxyPortTaken {
		return ApplicationDTO{}, ErrApplicationProxyListenPortConflict
	}
	if memberPort, err := s.rpcMemberPortTaken(ctx, server.ID, port); err != nil {
		return ApplicationDTO{}, err
	} else if memberPort {
		// The store's unique (server_id, port) sees applications only; an
		// llama.cpp RPC cluster member on the server holds this port.
		return ApplicationDTO{}, ErrApplicationConflict
	}
	if appType == routing.ProviderServerAgent {
		exists, err := s.serverAgentApplicationExistsOnServer(ctx, server.ID, "")
		if err != nil {
			return ApplicationDTO{}, err
		}
		if exists {
			return ApplicationDTO{}, ErrServerAgentApplicationExists
		}
	}
	// Seal the upstream token up front so a disk-store-without-key rejection surfaces
	// BEFORE anything is persisted ("" seals to "" = no token).
	sealedToken, err := capture.SealSecret(s.cipher, s.settingsVolatile, req.APIToken)
	if err != nil {
		return ApplicationDTO{}, err
	}
	now := s.clock().UTC()
	app := routing.Application{
		ID:                               "app_" + compactRandomHex(16),
		ServerID:                         server.ID,
		Type:                             appType,
		Port:                             port,
		Scheme:                           scheme,
		APIFlavors:                       flavors,
		Priority:                         req.Priority,
		Weight:                           req.Weight,
		TimeoutMS:                        normalizeApplicationTimeoutMS(appType, req.TimeoutMS),
		AffinityTTLSeconds:               normalizeApplicationAffinityTTLSeconds(req.AffinityTTLSeconds),
		AdmissionQueueTimeoutSeconds:     req.AdmissionQueueTimeoutSeconds,
		Status:                           status,
		AlwaysReachable:                  healthMode == routing.HealthCheckModeAlwaysReachable,
		HealthCheckPath:                  healthCheckPath,
		HealthCheckMode:                  healthMode,
		HealthCheckIntervalSeconds:       req.HealthCheckIntervalSeconds,
		ResponsesMode:                    responsesMode,
		MessagesMode:                     messagesMode,
		DecisionsMode:                    decisionsMode,
		SystemOneMode:                    systemOneMode,
		LoadedModelsPath:                 strings.TrimSpace(req.LoadedModelsPath),
		LoadedModelsFormat:               normalizeLoadedModelsFormat(req.LoadedModelsFormat),
		ContextProbePath:                 strings.TrimSpace(req.ContextProbePath),
		CapacityProbePath:                strings.TrimSpace(req.CapacityProbePath),
		AppPathSuffix:                    appPath,
		APIToken:                         sealedToken,
		APITokenHeader:                   apiTokenHeader,
		BenchmarkScheduleEnabled:         req.BenchmarkScheduleEnabled,
		BenchmarkScheduleIntervalSeconds: req.BenchmarkScheduleIntervalSeconds,
		OpportunisticMetricsEnabled:      req.OpportunisticMetricsEnabled,
		ProxyListenPort:                  proxyListenPort,
		CreatedAt:                        now,
		UpdatedAt:                        now,
	}
	// LAST, after every other field is settled, so no field ordering above can
	// bypass the invariant it establishes. req.ProxyListenPort is a plain int on
	// this path, so "explicitly requested" is simply "non-zero".
	if err := applyProxyExclusion(&app, req.ProxyExcluded, req.ProxyListenPort); err != nil {
		return ApplicationDTO{}, err
	}
	// Decision (d): a newly created application on an upstream kind whose
	// request schema tolerates the parameter starts with the opt-in ON; every
	// other kind gets the DDL default. A server_agent application is NOT such a
	// kind at this point and cannot be: it has no binary, no spec type and no
	// mappings yet -- runtime specs are per-mapping and are created later by
	// PutRuntimeSpec, which applies the per-kind default from the spec's own
	// resolved type.
	//
	// Decision (e), create half: an EXPLICIT true on a kind that cannot honour
	// it is REFUSED, not stored as false. Nothing has been persisted at this
	// point -- the first store write is s.routes.CreateApplication below -- so
	// a refused create leaves nothing behind. An explicit false is honoured on
	// every kind (it asks for nothing the kind cannot do), and an ABSENT field
	// is never refused: that is what the pointer buys, and it is why a caller
	// who says nothing gets the default rather than an error.
	//
	// POSITION, deliberately: after EVERY check on this path that can refuse
	// the body -- the managed-runtime gate, type, scheme, port, flavors, the
	// two endpoint modes, status, tuning, the health-check fields and
	// interval, the benchmark interval, the app-path suffix, the token header,
	// the proxy-port 400 and 409, the one-server_agent-per-server 409, the
	// token seal (capture.ErrKeyRequired) and applyProxyExclusion's own two
	// 409s -- and immediately before the single store write. Each of those
	// returns rather than falling through, so this brand-new refusal cannot
	// rewrite the answer to a body that was already invalid for a SHIPPED
	// reason. The only refusal left downstream is CreateApplication's own
	// conflict classification, which by definition cannot precede the write it
	// classifies. No residue remains on this path.
	//
	// That last position is what the trailing assignment buys, and the reason
	// to keep it. liveTimings used to be a FIELD in the routing.Application
	// literal above, which pinned this block above applyProxyExclusion and
	// reported two shipped 409s -- application.proxy_excluded_port_conflict
	// and application.proxy_entry_scheme -- as this 400 instead. A literal
	// field is not an immovable consumer: written as a statement after the
	// call, it frees the block to sit below it. Assigning AFTER
	// applyProxyExclusion cannot bypass the invariant that function's own
	// "LAST" comment protects, because it reads and writes only
	// ProxyExcluded, ProxyListenPort and Scheme and never looks at this field.
	// Keep it that way: the moment this block needs a field
	// applyProxyExclusion does read, the field goes back in the literal and
	// the ordering question reopens.
	//
	// ALWAYS the 400 sentinel here, never the 409 one. req.Type is a plain
	// string on this request, so the type this refusal names is always the
	// caller's own, and there is no prior state for anything to conflict with:
	// a create body that pairs an incapable type with true is contradictory on
	// its own terms. The stored-state shape exists only on UpdateApplication.
	//
	// appType has already been through normalizeApplicationType, so the %q can
	// only ever print one of its six accepted values. Keep the message a
	// statement about the type the caller sent; do NOT grow it into a list of
	// capable-versus-incapable kinds, because such a list would have to mention
	// "mock", which is a routing provider constant but NOT an accepted
	// application type -- a body with "type":"mock" is already dead on
	// ErrApplicationTypeInvalid above.
	liveTimingsCapable := routing.LiveTimingsCapableKind(appType)
	liveTimings := liveTimingsCapable
	if req.ResponsesLiveTimingsEnabled != nil {
		if *req.ResponsesLiveTimingsEnabled && !liveTimingsCapable {
			return ApplicationDTO{}, fmt.Errorf("%w: responses_live_timings_enabled cannot be true for an application of type %q",
				ErrApplicationResponsesLiveTimingsUnsupported, appType)
		}
		liveTimings = *req.ResponsesLiveTimingsEnabled
	}
	app.ResponsesLiveTimingsEnabled = liveTimings
	if err := s.routes.CreateApplication(ctx, app); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return ApplicationDTO{}, s.classifyApplicationWriteConflict(ctx, app, "")
		}
		return ApplicationDTO{}, err
	}
	// Best-effort: a new server_agent application IS the agent's router-port
	// configuration, so tell any connected agent immediately instead of
	// leaving it to the 60 s poll backstop. No previous type (the row did not
	// exist). Fired BEFORE reconcileServerPolicy so a slow NetBird round trip
	// cannot delay the push this fix exists to make prompt.
	s.notifyRuntimeChangedForApplication(server.ID, "", app.Type)
	// A server_agent application is what a cluster member's document needs at
	// all, so a head withheld for a member without one can now be pushed.
	if app.Type == routing.ProviderServerAgent {
		s.NotifyClustersOfServer(ctx, server.ID)
	}
	// Best-effort: a new application changes the server's active port set, so its
	// NetBird access policy (if managed) may need to grow. reconcileServerPolicy
	// gates internally on the module + policy management and never errors.
	s.reconcileServerPolicy(ctx, server.ID)
	return s.enrichReachability(applicationDTO(server, app)), nil
}

// GetApplication returns the application dto for an owner-or-admin principal.
func (s *Service) GetApplication(ctx context.Context, principal auth.Token, appID string) (ApplicationDTO, error) {
	app, server, err := s.authorizeApplication(ctx, principal, appID)
	if err != nil {
		return ApplicationDTO{}, err
	}
	return s.enrichReachability(applicationDTO(server, app)), nil
}

// UpdateApplication partially updates an application, re-validating any changed fields.
func (s *Service) UpdateApplication(ctx context.Context, principal auth.Token, appID string, req UpdateApplicationRequest) (ApplicationDTO, error) {
	app, server, err := s.authorizeApplication(ctx, principal, appID)
	if err != nil {
		return ApplicationDTO{}, err
	}
	// Captured before the mutation block below reassigns app.Type: the runtime
	// notification needs BOTH sides of a retype (see
	// notifyRuntimeChangedForApplication -- retyping AWAY from server_agent
	// must notify too).
	previousType := app.Type
	// The server's clusters, read before a retype away from server_agent
	// hides its own heads from clusterServersOfServer: a server_agent
	// application decides whether the server's member processes and heads can
	// be pushed, so a retype either way notifies every server of them. A
	// retype TO server_agent is read after the write instead, once the
	// application's heads are visible; one read covers every case.
	var clusterServers []string
	if previousType == routing.ProviderServerAgent {
		clusterServers = s.clusterServersOfServer(ctx, server.ID)
	}
	// Captured for the same reason, and read only by the warning below: once
	// applyProxyExclusion has run, the port it released is gone from app.
	previousProxyListenPort := app.ProxyListenPort
	// Validate everything that can fail BEFORE mutating the loaded application.
	var appType, scheme, status, healthCheckPath string
	var port int
	var flavors []string
	if req.Type != nil {
		appType, err = normalizeApplicationType(*req.Type)
		if err != nil {
			return ApplicationDTO{}, err
		}
	}
	if req.Scheme != nil {
		scheme, err = normalizeApplicationScheme(*req.Scheme)
		if err != nil {
			return ApplicationDTO{}, err
		}
	}
	if req.Port != nil {
		port, err = normalizeApplicationPort(*req.Port)
		if err != nil {
			return ApplicationDTO{}, err
		}
	}
	if req.APIFlavors != nil {
		flavors, err = normalizeApplicationFlavors(*req.APIFlavors)
		if err != nil {
			return ApplicationDTO{}, err
		}
	}
	if req.Status != nil {
		status, err = normalizeApplicationStatus(*req.Status)
		if err != nil {
			return ApplicationDTO{}, err
		}
	}
	if req.Priority != nil && *req.Priority < 0 {
		return ApplicationDTO{}, ErrApplicationTuningInvalid
	}
	if req.Weight != nil && *req.Weight < 0 {
		return ApplicationDTO{}, ErrApplicationTuningInvalid
	}
	if req.TimeoutMS != nil && *req.TimeoutMS < 0 {
		return ApplicationDTO{}, ErrApplicationTuningInvalid
	}
	if req.AffinityTTLSeconds != nil && *req.AffinityTTLSeconds < 0 {
		return ApplicationDTO{}, ErrApplicationTuningInvalid
	}
	if req.AdmissionQueueTimeoutSeconds != nil && *req.AdmissionQueueTimeoutSeconds < 0 {
		return ApplicationDTO{}, ErrApplicationTuningInvalid
	}
	if req.HealthCheckPath != nil {
		healthCheckPath, err = normalizeApplicationHealthCheckPath(*req.HealthCheckPath)
		if err != nil {
			return ApplicationDTO{}, err
		}
	}
	var healthMode string
	if req.HealthCheckMode != nil {
		healthMode, err = normalizeHealthCheckMode(*req.HealthCheckMode)
		if err != nil {
			return ApplicationDTO{}, err
		}
	}
	if req.HealthCheckIntervalSeconds != nil {
		if err := validateApplicationHealthCheckInterval(*req.HealthCheckIntervalSeconds); err != nil {
			return ApplicationDTO{}, err
		}
	}
	// Validate-before-mutate for the two endpoint modes: nil keeps the stored
	// value, and a non-nil unknown value (including explicit "") is rejected
	// -- there is no "clear to empty" for a three-state enum, and nil already
	// means keep (Task A3).
	var responsesMode, messagesMode routing.EndpointMode
	if req.ResponsesMode != nil {
		m, ok := validEndpointMode(*req.ResponsesMode)
		if !ok {
			return ApplicationDTO{}, ErrApplicationEndpointModeInvalid
		}
		responsesMode = m
	}
	if req.MessagesMode != nil {
		m, ok := validEndpointMode(*req.MessagesMode)
		if !ok {
			return ApplicationDTO{}, ErrApplicationEndpointModeInvalid
		}
		messagesMode = m
	}
	// The decision modes: nil keeps the stored value (never blanked), a non-nil
	// value is validated here and applied below. The type guard needs the
	// RESULTING type, so it runs after the mutation block.
	var decisionsMode, systemOneMode routing.EndpointMode
	if req.DecisionsMode != nil {
		m, ok := validDecisionsMode(*req.DecisionsMode)
		if !ok {
			return ApplicationDTO{}, ErrApplicationEndpointModeInvalid
		}
		decisionsMode = m
	}
	if req.SystemOneMode != nil {
		m, ok := validSystemOneMode(*req.SystemOneMode)
		if !ok {
			return ApplicationDTO{}, ErrApplicationEndpointModeInvalid
		}
		systemOneMode = m
	}
	if req.BenchmarkScheduleIntervalSeconds != nil {
		if err := validateApplicationBenchmarkInterval(*req.BenchmarkScheduleIntervalSeconds); err != nil {
			return ApplicationDTO{}, err
		}
	}
	var proxyListenPort int
	if req.ProxyListenPort != nil {
		proxyListenPort, err = normalizeApplicationProxyListenPort(*req.ProxyListenPort)
		if err != nil {
			return ApplicationDTO{}, err
		}
		proxyPortTaken, err := s.proxyListenPortTakenOnServer(ctx, server.ID, proxyListenPort, app.ID)
		if err != nil {
			return ApplicationDTO{}, err
		}
		if proxyPortTaken {
			return ApplicationDTO{}, ErrApplicationProxyListenPortConflict
		}
	}
	if req.Port != nil && port != app.Port {
		if memberPort, err := s.rpcMemberPortTaken(ctx, server.ID, port); err != nil {
			return ApplicationDTO{}, err
		} else if memberPort {
			return ApplicationDTO{}, ErrApplicationConflict
		}
	}
	// The same "at most one server_agent application per server" invariant the
	// create path enforces. Gated on req.Type being present AND resolving to
	// server_agent: an update that does not touch the type is never refused
	// here, so ordinary edits to an application on a server that already
	// violates the invariant (only reachable on a pre-invariant dev database)
	// keep working instead of becoming un-editable. app.ID is excluded, so
	// re-sending the same type on the server's own server_agent application is
	// not a self-collision.
	if req.Type != nil && appType == routing.ProviderServerAgent {
		exists, err := s.serverAgentApplicationExistsOnServer(ctx, server.ID, app.ID)
		if err != nil {
			return ApplicationDTO{}, err
		}
		if exists {
			return ApplicationDTO{}, ErrServerAgentApplicationExists
		}
	}
	if req.Type != nil {
		app.Type = appType
	}
	if req.Scheme != nil {
		app.Scheme = scheme
	}
	if req.Port != nil {
		app.Port = port
	}
	if req.APIFlavors != nil {
		app.APIFlavors = flavors
	}
	if req.Status != nil {
		app.Status = status
	}
	if req.Priority != nil {
		app.Priority = *req.Priority
	}
	if req.Weight != nil {
		app.Weight = *req.Weight
	}
	if req.TimeoutMS != nil {
		// app.Type has already been reassigned above if req.Type != nil, so this
		// picks up the application's OWN (post-mutation) type -- see
		// normalizeApplicationTimeoutMS's doc comment.
		app.TimeoutMS = normalizeApplicationTimeoutMS(app.Type, *req.TimeoutMS)
	}
	if req.AffinityTTLSeconds != nil {
		app.AffinityTTLSeconds = normalizeApplicationAffinityTTLSeconds(*req.AffinityTTLSeconds)
	}
	if req.AdmissionQueueTimeoutSeconds != nil {
		app.AdmissionQueueTimeoutSeconds = *req.AdmissionQueueTimeoutSeconds
	}
	if req.HealthCheckPath != nil {
		app.HealthCheckPath = healthCheckPath
	}
	if req.HealthCheckIntervalSeconds != nil {
		app.HealthCheckIntervalSeconds = *req.HealthCheckIntervalSeconds
	}
	if req.ResponsesMode != nil {
		app.ResponsesMode = responsesMode
	}
	if req.MessagesMode != nil {
		app.MessagesMode = messagesMode
	}
	if req.DecisionsMode != nil {
		app.DecisionsMode = decisionsMode
	}
	if req.SystemOneMode != nil {
		app.SystemOneMode = systemOneMode
	}
	// A stored passthrough on a type that cannot carry it (llama-server has no
	// /v1/decisions route) is reset to auto, the same "clear when the type
	// cannot carry it" rule as the live-timings flag; an explicit passthrough
	// request is refused further below instead.
	if !routing.DecisionsPassthroughCapableKind(app.Type) {
		if req.DecisionsMode == nil && app.DecisionsMode == routing.EndpointModePassthrough {
			app.DecisionsMode = routing.EndpointModeAuto
		}
		if req.SystemOneMode == nil && app.SystemOneMode == routing.EndpointModeTranslate {
			app.SystemOneMode = routing.EndpointModeAuto
		}
	}
	// The same rule for a stored emulate (#380) on a type that cannot emulate:
	// reset to auto; an explicit emulate request is refused below.
	if !routing.DecisionEmulationCapableKind(app.Type) {
		if req.DecisionsMode == nil && app.DecisionsMode == routing.EndpointModeEmulate {
			app.DecisionsMode = routing.EndpointModeAuto
		}
		if req.SystemOneMode == nil && app.SystemOneMode == routing.EndpointModeEmulate {
			app.SystemOneMode = routing.EndpointModeAuto
		}
	}
	if req.LoadedModelsPath != nil {
		app.LoadedModelsPath = strings.TrimSpace(*req.LoadedModelsPath)
	}
	if req.LoadedModelsFormat != nil {
		app.LoadedModelsFormat = normalizeLoadedModelsFormat(*req.LoadedModelsFormat)
	}
	if req.ContextProbePath != nil {
		app.ContextProbePath = strings.TrimSpace(*req.ContextProbePath)
	}
	if req.CapacityProbePath != nil {
		app.CapacityProbePath = strings.TrimSpace(*req.CapacityProbePath)
	}
	if req.AppPathSuffix != nil {
		v, err := checkPathSuffix(*req.AppPathSuffix)
		if err != nil {
			return ApplicationDTO{}, err
		}
		app.AppPathSuffix = v
	}
	if req.APITokenHeader != nil {
		h, err := checkHeaderName(*req.APITokenHeader)
		if err != nil {
			return ApplicationDTO{}, err
		}
		app.APITokenHeader = h
	}
	if req.APIToken != nil {
		// nil = keep the loaded (sealed) token untouched; "" seals to "" = clear;
		// a value replaces. Sealing here surfaces a disk-without-key rejection.
		sealed, err := capture.SealSecret(s.cipher, s.settingsVolatile, *req.APIToken)
		if err != nil {
			return ApplicationDTO{}, err
		}
		app.APIToken = sealed
	}
	if req.BenchmarkScheduleEnabled != nil {
		app.BenchmarkScheduleEnabled = *req.BenchmarkScheduleEnabled
	}
	if req.BenchmarkScheduleIntervalSeconds != nil {
		app.BenchmarkScheduleIntervalSeconds = *req.BenchmarkScheduleIntervalSeconds
	}
	if req.OpportunisticMetricsEnabled != nil {
		app.OpportunisticMetricsEnabled = *req.OpportunisticMetricsEnabled
	}
	// Decision (e), update half. The pointer separates an ASSERTION from a
	// NON-MENTION and the two get opposite treatment:
	//
	//   - non-nil: the caller's value, STAGED here and validated BELOW. The
	//     refusal that rejects an impossible true runs after
	//     applyProxyExclusion now, so at this line a true has NOT been
	//     checked yet and this arm may legitimately stage one an incapable
	//     type cannot honour. That is safe only because nothing between here
	//     and the refusal persists anything.
	//
	//     This arm's position is NOT load bearing on its own, and neither is
	//     the refusal's read. The four combinations are symmetric, and each
	//     single change was measured on the FULL internal/portal and
	//     internal/gateway packages: with the refusal reading
	//     req.ResponsesLiveTimingsEnabled, swapping these two arms leaves
	//     both packages ok (fix round 4); with the arms in this order,
	//     rewriting the refusal to read the STAGED flag also leaves both
	//     packages ok (fix round 5). Only the two changes TOGETHER break, and
	//     then they break loudly (fix round 3's (H2)). The arms can disagree
	//     only on an incapable resulting type, where this arm stages the
	//     caller's value and a swapped incapable arm stages false -- and the
	//     caller's value is then either false (same row) or the true a
	//     request-reading refusal below rejects (no row at all).
	//
	//     So the order and the read are ALTERNATIVE guards, not two halves of
	//     one, and "keep the order and the read is free" is exactly as true
	//     as "keep the read and the order is free". This file picks the read,
	//     and that is a PREFERENCE among symmetric alternatives rather than a
	//     measured asymmetry. The reason is reach, not correctness: reading
	//     the request keeps the refusal independent of ANY later edit to this
	//     switch -- a third arm, a different predicate, the clear moved
	//     somewhere else -- while keeping the arm order guards only the one
	//     edit that swaps these two. Change the read and this arm's position
	//     becomes load bearing for real, which is what the refusal's HAZARD
	//     note says and why it says it conditionally;
	//   - nil with an incapable resulting type: the stored value is CLEARED,
	//     so a retype away from llama_cpp cannot leave a stale true
	//     behind for a kind that can never honour it (LiteLLM, for one,
	//     forwards unknown body keys downstream and OpenAI/Azure answer 400).
	//     This overrides nothing the operator said in THIS request -- they
	//     said nothing about the flag -- which is exactly why a clear is
	//     legitimate here while a silent rewrite of an explicit true is not.
	//
	// It reads app.Type, the POST-mutation type (assigned in the mutation block
	// above), for the same reason normalizeApplicationTimeoutMS reads it. That
	// also makes the condition a property of the RESULTING ROW rather than of
	// the request's shape -- the distinction applyProxyExclusion's RULE 4
	// spells out, where a request-shape-only check turned out to be the hole
	// the bad state arrived through. A retype TO a capable kind deliberately
	// does NOT switch it on: decision (d) scopes the kind-dependent 1 to
	// create.
	switch {
	case req.ResponsesLiveTimingsEnabled != nil:
		app.ResponsesLiveTimingsEnabled = *req.ResponsesLiveTimingsEnabled
	case !routing.LiveTimingsCapableKind(app.Type):
		app.ResponsesLiveTimingsEnabled = false
	}
	if req.ProxyListenPort != nil {
		app.ProxyListenPort = proxyListenPort
	}
	// health_check_mode is authoritative; a legacy client sending only
	// always_reachable maps it to the matching mode so the two stay coherent.
	if req.HealthCheckMode != nil {
		app.HealthCheckMode = healthMode
		app.AlwaysReachable = healthMode == routing.HealthCheckModeAlwaysReachable
	} else if req.AlwaysReachable != nil {
		app.AlwaysReachable = *req.AlwaysReachable
		if *req.AlwaysReachable {
			app.HealthCheckMode = routing.HealthCheckModeAlwaysReachable
		} else {
			app.HealthCheckMode = routing.HealthCheckModeHealthPath
		}
	}
	// LAST in the mutation block, after health_check_mode and everything else,
	// so no field ordering above can bypass the invariant it establishes. An
	// explicitly requested port is nil-or-value here, and only a non-zero value
	// contradicts an exclusion.
	explicitProxyListenPort := 0
	if req.ProxyListenPort != nil {
		explicitProxyListenPort = proxyListenPort
	}
	if err := applyProxyExclusion(&app, req.ProxyExcluded, explicitProxyListenPort); err != nil {
		return ApplicationDTO{}, err
	}
	// The live-timings opt-in's refusal, judged over the RESULTING type. By
	// this point app.Type IS the resulting type -- the mutation block above
	// assigned it from appType when this PATCH sends one and left the stored
	// value otherwise -- so the rule reads app.Type directly and needs no
	// resultingType of its own. The type is the authority on whether the flag
	// can be honest, so a body that retypes AND asserts true in one breath is
	// refused on the NEW type rather than accepted against the old one.
	//
	// POSITION, deliberately: after EVERY check on this path that can refuse
	// the body -- the pre-mutation normalizers and validators (type, scheme,
	// port, flavors, status, the five tuning bounds, the health-check path,
	// mode and interval, the two endpoint modes, the benchmark interval and
	// the proxy-port 400), the proxy-port 409, the
	// one-server_agent-per-server 409 and, inside the mutation block,
	// checkPathSuffix, checkHeaderName, the token seal and
	// applyProxyExclusion's own two 409s -- and immediately before the store
	// write. Downstream there is only warnProxyExclusionOwnTLS (which logs and
	// returns nothing), the UpdatedAt stamp, and UpdateApplication's conflict
	// classification, which cannot precede the write it classifies. No residue
	// remains on this path, and the create half says the same of its own: the
	// two are symmetric again.
	//
	// It took four positions to get here, which is the useful part of the
	// history. It started MIDWAY through the pre-mutation block, immediately
	// after the two endpoint modes, where it masked the NINE checks below it:
	// the benchmark interval, the proxy-port 400 and 409, the
	// one-server_agent-per-server 409, checkPathSuffix, checkHeaderName, the
	// seal and applyProxyExclusion's two 409s. (Not the whole list -- type,
	// scheme, port, flavors, status, the tuning bounds, the health-check
	// fields and the endpoint modes already ran above it.)
	//
	// At the END of that block it still masked FIVE: checkPathSuffix,
	// checkHeaderName, the seal and applyProxyExclusion's own two 409s. The
	// first three because they run from INSIDE the mutation block -- each
	// validates its own field before staging that field, but only after
	// earlier fields have been staged -- so a check that stays outside the
	// mutation block necessarily runs ahead of all three; the two 409s
	// because applyProxyExclusion runs at the very END of the mutation block,
	// below its two-arm clear. Moved inside the block but still above that
	// clear, only applyProxyExclusion's two 409s were left, and that residue
	// is what made the fourth move necessary. Below applyProxyExclusion it
	// masks nothing.
	//
	// It sits BEFORE warnProxyExclusionOwnTLS deliberately, not incidentally:
	// that warning tells the operator their application has left the TLS
	// proxy, and emitting it for a request that is about to be refused would
	// describe a state this call never reaches.
	//
	// Being INSIDE the mutation block -- now past the two-arm clear as well --
	// costs nothing: the block mutates a LOCAL copy of the application and the
	// only persistence is s.routes.UpdateApplication below, so a refusal from
	// here still leaves the stored row untouched, exactly the property
	// TestUpdateApplicationRetypeAndAssertTrueInOneBodyIsRejected asserts by
	// reloading after a refused PATCH. checkPathSuffix, checkHeaderName and
	// the seal already validate from in here for the same reason, so this sets
	// no new precedent.
	//
	// HAZARD the position creates, and the reason the reads below are what
	// they are: this refusal reads req.ResponsesLiveTimingsEnabled, req.Type
	// and app.Type, and must NEVER be rewritten to read the STAGED
	// app.ResponsesLiveTimingsEnabled the clear has just assigned. app.Type is
	// safe -- nothing after the mutation block's first line writes it, so it
	// is still the resulting type here (the clear touches only the flag;
	// applyProxyExclusion only ProxyExcluded, ProxyListenPort and Scheme). The
	// FLAG is not safe. Reading it happens to be equivalent today, purely
	// because the clear's value arm comes first and therefore stages an
	// explicit true unchanged; swap the clear's two arms and the incapable arm
	// stages false instead, a staged-state refusal sees false, refuses
	// nothing, and the impossible true answers 200 with a stored false.
	// Measured -- but measured as the COMPOUND of both changes (fix round 3's
	// (H2)), and the compound is the only thing the suite catches. Neither
	// half alone is caught, and the two halves are SYMMETRIC: on the full
	// internal/portal and internal/gateway packages the staged read alone
	// leaves both ok (fix round 5), and so does the arm swap alone (fix round
	// 4). So "never read the staged flag" is a CONVENTION this file adopts,
	// not an asymmetry the code has -- pinning the arm order instead would be
	// equally correct today. It is preferred because it reaches further:
	// reading the REQUEST makes the refusal independent of the clear
	// altogether, and stays so through any later edit of that switch, while
	// reading the staged flag couples the two silently and rests the whole
	// guarantee on the clear's internal order.
	//
	// WHETHER to refuse is a property of the resulting ROW; WHICH sentinel to
	// refuse with is a property of the REQUEST, and the two must not be
	// conflated:
	//
	//   - the request sent "type", so it supplied the incapable type itself
	//     and the body is contradictory on its own terms -> ...Unsupported,
	//     400;
	//   - the request did not, so the incapable type is the stored one and
	//     this PATCH leaves it exactly as it was -> ...Conflict, 409. The
	//     request is well-formed; it collides with this application's state.
	//
	// Read off req.Type != nil -- nothing in this function reassigns req, so
	// the mutation block above cannot blur it -- and deliberately NOT off a
	// comparison of the sent type against the type this row used to have: a
	// PATCH restating the type it already had still SUPPLIED the type it is
	// being judged against, so it belongs in the 400 arm. A value comparison
	// would also drop the portal's own saves into the 409 arm, since
	// ApplicationSection.tsx's buildBody() restates "type" on every save.
	//
	// Note where such a comparison would have to come FROM at this position.
	// app.Type is the RESULTING type here, so *req.Type != app.Type is no
	// longer the round-0 slip: normalizeApplicationType only trims, so the two
	// differ solely for a type padded with whitespace, which leaves the 400
	// arm all but unreachable and fails four test cases at once -- two test
	// functions in internal/portal plus two subtests of internal/gateway's
	// wire refusal test, re-measured in fix round 4. The type this row
	// used to have survives only in previousType, so *req.Type != previousType
	// is the shape a future editor would actually reach for -- the same
	// mistake, respelled. The pointer is the whole test.
	liveTimingsRefusal := ErrApplicationResponsesLiveTimingsConflict
	if req.Type != nil {
		liveTimingsRefusal = ErrApplicationResponsesLiveTimingsUnsupported
	}
	if req.ResponsesLiveTimingsEnabled != nil && *req.ResponsesLiveTimingsEnabled &&
		!routing.LiveTimingsCapableKind(app.Type) {
		return ApplicationDTO{}, fmt.Errorf("%w: responses_live_timings_enabled cannot be true for an application of type %q",
			liveTimingsRefusal, app.Type)
	}
	// decisionsMode / systemOneMode are blank unless the request sent them, so
	// only an explicit request is refused here.
	decisionsRefusal, systemOneRefusal := ErrApplicationDecisionsPassthroughConflict, ErrApplicationSystemOneTranslateConflict
	if req.Type != nil {
		decisionsRefusal, systemOneRefusal = ErrApplicationDecisionsPassthroughUnsupported, ErrApplicationSystemOneTranslateUnsupported
	}
	if err := refuseIncapableDecisionModes(decisionsMode, systemOneMode, app.Type, "an application of type",
		decisionsRefusal, systemOneRefusal); err != nil {
		return ApplicationDTO{}, err
	}
	emulationRefusal := ErrApplicationDecisionEmulationConflict
	if req.Type != nil {
		emulationRefusal = ErrApplicationDecisionEmulationUnsupported
	}
	if err := refuseIncapableDecisionEmulation(decisionsMode, systemOneMode, app.Type, "an application of type", emulationRefusal); err != nil {
		return ApplicationDTO{}, err
	}
	warnProxyExclusionOwnTLS(server, app, previousProxyListenPort)
	app.UpdatedAt = s.clock().UTC()
	if err := s.routes.UpdateApplication(ctx, app); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return ApplicationDTO{}, s.classifyApplicationWriteConflict(ctx, app, app.ID)
		}
		return ApplicationDTO{}, err
	}
	// Best-effort: an edit to a server_agent application changes the agent's
	// runtime config (its Port is router_listen), and retyping one away from
	// server_agent means the agent must tear that router down. Both directions
	// notify; so does an edit that touches no runtime-relevant field at all --
	// see notifyRuntimeChangedForApplication for why over-notifying is the
	// deliberate choice here.
	s.notifyRuntimeChangedForApplication(server.ID, previousType, app.Type)
	if previousType != routing.ProviderServerAgent && app.Type == routing.ProviderServerAgent {
		clusterServers = s.clusterServersOfServer(ctx, server.ID)
	}
	for _, id := range clusterServers {
		s.notifyRuntimeChanged(id)
	}
	// Only a server that takes part in a cluster has RPC grants for this
	// write to move; the pass waits on NetBird, which no other application
	// edit should.
	if len(clusterServers) > 0 {
		s.reconcileRPCPolicies(ctx)
	}
	// Best-effort: a port/status change may alter the server's active port set, so
	// its NetBird access policy (if managed) may need to be updated. Gates
	// internally on the module + policy management and never errors.
	s.reconcileServerPolicy(ctx, server.ID)
	return s.enrichReachability(applicationDTO(server, app)), nil
}

// DeleteApplication removes the application (and, at the store layer, its mappings).
func (s *Service) DeleteApplication(ctx context.Context, principal auth.Token, appID string) error {
	app, server, err := s.authorizeApplication(ctx, principal, appID)
	if err != nil {
		return err
	}
	// Read before the delete, which cascades the server's cluster heads: their
	// member servers' documents lose the members derived from them, and a
	// server_agent application is what a member's document needs at all.
	clusterServers := s.clusterServersOfServer(ctx, server.ID)
	if err := s.routes.DeleteApplication(ctx, app.ID); err != nil {
		return err
	}
	if app.Type == routing.ProviderServerAgent {
		for _, id := range clusterServers {
			if id != server.ID {
				s.notifyRuntimeChanged(id)
			}
		}
		if len(clusterServers) > 0 {
			s.reconcileRPCPolicies(ctx)
		}
	}
	// Best-effort: deleting the server_agent application empties the server's
	// runtime-config document (AgentRuntimeConfig's "no server_agent
	// application" case), which the agent must act on by tearing its router
	// and every managed process down. No current type (the row is gone).
	s.notifyRuntimeChangedForApplication(server.ID, app.Type, "")
	// Best-effort: removing an application may drop ports from the server's active
	// set, so its NetBird access policy (if managed) may need to shrink or be
	// deleted. server was captured BEFORE the delete; reconcileServerPolicy
	// re-loads it by id and re-derives the active ports from the now-updated
	// application set. Gates internally on the module + policy management and
	// never errors.
	s.reconcileServerPolicy(ctx, server.ID)
	return nil
}

// authorizeApplication loads the application, resolves its owning server, and
// authorizes the principal as admin-or-owner of that server. Any failure
// (missing application, missing server, failed authorization) collapses to
// ErrApplicationNotFound so the caller never learns whether the application
// or its server exists (no existence leak).
func (s *Service) authorizeApplication(ctx context.Context, principal auth.Token, appID string) (routing.Application, routing.AIServer, error) {
	appID = strings.TrimSpace(appID)
	if appID == "" {
		return routing.Application{}, routing.AIServer{}, ErrApplicationNotFound
	}
	app, err := s.routes.ApplicationByID(ctx, appID)
	if err != nil {
		return routing.Application{}, routing.AIServer{}, ErrApplicationNotFound
	}
	server, err := s.authorizeServer(ctx, principal, app.ServerID)
	if err != nil {
		return routing.Application{}, routing.AIServer{}, ErrApplicationNotFound
	}
	return app, server, nil
}

func applicationDTO(server routing.AIServer, app routing.Application) ApplicationDTO {
	flavors := make([]string, len(app.APIFlavors))
	copy(flavors, app.APIFlavors)
	return ApplicationDTO{
		ID:                           app.ID,
		ServerID:                     app.ServerID,
		Type:                         app.Type,
		Port:                         app.Port,
		Scheme:                       app.Scheme,
		Endpoint:                     routing.ApplicationEndpoint(server, app),
		APIFlavors:                   flavors,
		Priority:                     app.Priority,
		Weight:                       app.Weight,
		TimeoutMS:                    app.TimeoutMS,
		AffinityTTLSeconds:           app.AffinityTTLSeconds,
		AdmissionQueueTimeoutSeconds: app.AdmissionQueueTimeoutSeconds,
		Status:                       app.Status,
		AlwaysReachable:              app.AlwaysReachable,
		HealthCheckPath:              app.HealthCheckPath,
		HealthCheckMode:              routing.EffectiveHealthCheckMode(app),
		HealthCheckIntervalSeconds:   app.HealthCheckIntervalSeconds,
		ResponsesMode:                string(app.ResponsesMode),
		MessagesMode:                 string(app.MessagesMode),
		DecisionsMode:                string(app.DecisionsMode),
		SystemOneMode:                string(app.SystemOneMode),
		LoadedModelsPath:             app.LoadedModelsPath,
		LoadedModelsFormat:           app.LoadedModelsFormat,
		ContextProbePath:             app.ContextProbePath,
		CapacityProbePath:            app.CapacityProbePath,
		AppPathSuffix:                app.AppPathSuffix,
		// APITokenSet reports presence only; the token VALUE is never on the wire.
		APITokenSet:                      app.APIToken != "",
		APITokenHeader:                   app.APITokenHeader,
		BenchmarkScheduleEnabled:         app.BenchmarkScheduleEnabled,
		BenchmarkScheduleIntervalSeconds: app.BenchmarkScheduleIntervalSeconds,
		OpportunisticMetricsEnabled:      app.OpportunisticMetricsEnabled,
		ResponsesLiveTimingsEnabled:      app.ResponsesLiveTimingsEnabled,
		ProxyListenPort:                  app.ProxyListenPort,
		ProxyExcluded:                    app.ProxyExcluded,
		// Default to reachable; enrichReachability overrides it only when the
		// registry has actually probed this application.
		Reachable:     true,
		LastCheckedAt: nil,
		CreatedAt:     app.CreatedAt,
	}
}

// enrichReachability fills the reachable + last_checked_at fields from the
// app-health reader, best-effort: a nil reader or an unknown (never-probed)
// application keeps the default (reachable=true, last_checked_at=nil). Only the
// servers/applications DTO endpoints enrich; model DTOs never do.
func (s *Service) enrichReachability(dto ApplicationDTO) ApplicationDTO {
	if s.reachability == nil {
		return dto
	}
	reachable, lastCheckedAt, known := s.reachability.ApplicationHealth(dto.ID)
	if !known {
		return dto
	}
	dto.Reachable = reachable
	checkedAt := lastCheckedAt
	dto.LastCheckedAt = &checkedAt
	return dto
}

// validateApplicationHealthCheckInterval accepts 0 (Default: follow the
// system-wide health_check_interval_seconds) or a custom value within the same
// [min,max] bounds the system setting uses; anything else (incl. negatives) is
// rejected.
func validateApplicationHealthCheckInterval(seconds int) error {
	if seconds == 0 {
		return nil
	}
	if seconds < MinHealthCheckIntervalSeconds || seconds > MaxHealthCheckIntervalSeconds {
		return ErrApplicationHealthIntervalInvalid
	}
	return nil
}

// MaxBenchmarkScheduleIntervalSeconds caps the scheduled-benchmark cadence at 30
// days; anything larger is almost certainly a mistake.
const MaxBenchmarkScheduleIntervalSeconds = 30 * 24 * 3600

// validateApplicationBenchmarkInterval accepts 0 (scheduled benchmark off /
// unset) or any positive value up to MaxBenchmarkScheduleIntervalSeconds; a
// negative or absurdly large value is rejected.
func validateApplicationBenchmarkInterval(seconds int) error {
	if seconds < 0 || seconds > MaxBenchmarkScheduleIntervalSeconds {
		return ErrApplicationBenchmarkIntervalInvalid
	}
	return nil
}

// tokenHeaderNamePattern matches a simple HTTP field-name (letters, digits,
// hyphen) — the allowed shape for a custom upstream-token header.
var tokenHeaderNamePattern = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

// checkPathSuffix trims a URL path suffix and rejects anything containing "://"
// (it is appended to the origin, so it must be a path, not a scheme/host). The
// trimmed value is returned; an empty suffix is valid (⇒ none).
func checkPathSuffix(s string) (string, error) {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "://") {
		return "", ErrPathSuffixInvalid
	}
	return s, nil
}

// checkHeaderName trims a custom upstream-token header name. Empty is allowed
// (⇒ the default "Authorization: Bearer <token>"); a non-empty value must be a
// simple HTTP field-name (letters/digits/hyphen) else ErrApplicationTokenHeaderInvalid.
func checkHeaderName(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if !tokenHeaderNamePattern.MatchString(s) {
		return "", ErrApplicationTokenHeaderInvalid
	}
	return s, nil
}

// normalizeLoadedModelsFormat lowercases/trims the loaded-models parser hint and
// coerces anything outside the known set to "auto" (the tolerant multi-shape
// parser). An empty value stays "" (meaning auto at probe time). This is lenient
// by design: a bad value degrades to auto-detect rather than erroring the save.
func normalizeLoadedModelsFormat(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "openai":
		return "openai"
	case "llama_swap":
		return "llama_swap"
	case "llama_cpp":
		return "llama_cpp"
	case "litellm":
		return "litellm"
	case "sdcpp_models":
		return "sdcpp_models"
	case "", "auto":
		return strings.ToLower(strings.TrimSpace(format)) // "" or "auto"
	default:
		return "auto"
	}
}

// normalizeApplicationHealthCheckPath trims the raw path, defaults an empty
// value to "/v1/health", and requires an absolute path (must start with "/").
func normalizeApplicationHealthCheckPath(raw string) (string, error) {
	path := strings.TrimSpace(raw)
	if path == "" {
		return defaultApplicationHealthCheckPath, nil
	}
	if !strings.HasPrefix(path, "/") {
		return "", ErrApplicationHealthPathInvalid
	}
	return path, nil
}

// normalizeHealthCheckMode trims the raw mode, defaults an empty value to the
// health-path mode (today's default reachability check), and rejects anything
// that is not one of the three known modes.
func normalizeHealthCheckMode(raw string) (string, error) {
	switch strings.TrimSpace(raw) {
	case "":
		return routing.HealthCheckModeHealthPath, nil
	case routing.HealthCheckModeAlwaysReachable:
		return routing.HealthCheckModeAlwaysReachable, nil
	case routing.HealthCheckModeHealthPath:
		return routing.HealthCheckModeHealthPath, nil
	case routing.HealthCheckModeModelSync:
		return routing.HealthCheckModeModelSync, nil
	default:
		return "", ErrApplicationHealthModeInvalid
	}
}

func normalizeApplicationType(raw string) (string, error) {
	switch strings.TrimSpace(raw) {
	case routing.ProviderOllama:
		return routing.ProviderOllama, nil
	case routing.ProviderVLLM:
		return routing.ProviderVLLM, nil
	case routing.ProviderLlamaCPP:
		return routing.ProviderLlamaCPP, nil
	case routing.ProviderLlamaSwap:
		return routing.ProviderLlamaSwap, nil
	case routing.ProviderLiteLLM:
		return routing.ProviderLiteLLM, nil
	case routing.ProviderServerAgent:
		return routing.ProviderServerAgent, nil
	case routing.ProviderStableDiffusionCpp:
		return routing.ProviderStableDiffusionCpp, nil
	case routing.ProviderAudioCpp:
		return routing.ProviderAudioCpp, nil
	case routing.ProviderVllmSR:
		return routing.ProviderVllmSR, nil
	case routing.ProviderStrata:
		return routing.ProviderStrata, nil
	default:
		return "", ErrApplicationTypeInvalid
	}
}

func normalizeApplicationScheme(raw string) (string, error) {
	switch strings.TrimSpace(raw) {
	case "http":
		return "http", nil
	case "https":
		return "https", nil
	default:
		return "", ErrApplicationSchemeInvalid
	}
}

func normalizeApplicationPort(port int) (int, error) {
	if port < 1 || port > 65535 {
		return 0, ErrApplicationPortInvalid
	}
	return port, nil
}

// applyProxyExclusion resolves the operator's PARTICIPATION decision and
// establishes the invariant the rest of this change rests on:
//
//	ProxyExcluded == true  =>  ProxyListenPort == 0
//
// It is called LAST in the mutation block of BOTH CreateApplication and
// UpdateApplication -- one function rather than two copies, so the two paths
// cannot drift -- and it is the ONLY place in the tree that writes
// Application.ProxyExcluded outside a direct store write.
//
// The invariant is what keeps this change small. Every other spelling of
// "proxied" in the tree tests scheme == "https" && ProxyListenPort != 0 --
// routing.ApplicationEndpoint, activePortStrings, revertScopeExit,
// HTTPSSwitchUnreachableApps -- and an excluded application can satisfy none of
// them, so none of them needs to learn about this field.
//
// requested is the caller's proxy_excluded (nil = said nothing).
// explicitProxyListenPort is the port the SAME request explicitly asked for (0
// when it asked for none), which is not the same thing as the port already
// stored on app.
func applyProxyExclusion(app *routing.Application, requested *bool, explicitProxyListenPort int) error {
	switch {
	case requested != nil && *requested:
		// RULE 1 -- EXPLICIT EXCLUSION. Refuse a request that asks for both a
		// non-participating application and a listener for it: silently zeroing
		// a port the caller named in the same breath would be a lie. Clearing
		// the STORED port is a different matter and is done here, because that
		// is the completion of the instruction rather than a contradiction of
		// it -- and it is what releases the port back to the free pool.
		if explicitProxyListenPort != 0 {
			return ErrApplicationProxyExcludedPortConflict
		}
		app.ProxyExcluded = true
		app.ProxyListenPort = 0
	case requested != nil:
		// RULE 2 -- EXPLICIT PARTICIPATION. Validated before it is applied, so a
		// refused request leaves nothing half-written. A participating
		// application must serve PLAINTEXT on its own port: the agent's proxy
		// terminates TLS and forwards to http://127.0.0.1:<Port>, so https with
		// no proxy port describes an application the proxy cannot front. Only
		// the gateway assigns a proxy port, and only to candidates, so http is
		// the only re-entry.
		if effectiveScheme(*app) == "https" && app.ProxyListenPort == 0 {
			return ErrApplicationProxyEntryScheme
		}
		app.ProxyExcluded = false
	default:
		// RULE 3 -- NORMALIZATION, the one back-compat translation, and the ONLY
		// place the retired implicit encoding is read anywhere in the tree. A
		// caller that says NOTHING about participation and asks for https with
		// no proxy port is describing the own-TLS state, which is exactly what
		// the flag now names -- the same shape of translation the
		// always_reachable -> health_check_mode back-compat above carries.
		//
		// Applying it on every write (rather than inferring at the API edge
		// forever) is what keeps the column authoritative for every stored row:
		// a pre-70 client can go on speaking the old encoding and still produce
		// a row every reader understands without re-deriving anything.
		if effectiveScheme(*app) == "https" && app.ProxyListenPort == 0 && !app.ProxyExcluded {
			app.ProxyExcluded = true
		}
	}

	// RULE 4 -- THE POST-STATE CHECK, and the reason it cannot be folded into the
	// arms above: every one of them branches on the SHAPE OF THE REQUEST, and the
	// invariant is a property of the RESOLVED ROW. Rule 1 refuses an explicit port
	// only when the same request also excludes; rule 3 is guarded on
	// !app.ProxyExcluded and therefore does nothing at all for an already-excluded
	// row. So two ordinary PATCHes -- exclude, then set a port while saying
	// nothing about participation -- reached ProxyExcluded=true WITH a port, and
	// the earlier claim that only a direct store write could do that was wrong.
	//
	// That state is a silent total outage rather than an inconsistency:
	// ApplicationEndpoint routes to https://<domain>:<port> while
	// isProxySwitchCandidate is false, so no route is published, no listener
	// exists there, and HTTPSSwitchUnreachableApps cannot even name the row --
	// its filter begins with the candidate predicate. Nothing reports it and
	// nothing repairs it short of a later scope exit.
	//
	// Refuse when the caller NAMED the port (rule 1's own reasoning: zeroing a
	// port someone asked for in the same breath would be a lie), clear it
	// otherwise (the completion of an instruction, not a contradiction of one).
	if app.ProxyExcluded && app.ProxyListenPort != 0 {
		if explicitProxyListenPort != 0 {
			return ErrApplicationProxyExcludedPortConflict
		}
		app.ProxyListenPort = 0
	}
	return nil
}

// warnProxyExclusionOwnTLS is loud about the one genuinely dangerous shape this
// feature can produce: an application that WAS behind the gateway's TLS proxy,
// is now excluded, and is left on https. The gateway addresses it on its own
// port from this moment on and expects it to terminate TLS there itself -- and
// nothing reverts that, by design (the gateway never writes a scheme on the
// exclusion path; see ADR-030).
//
// A refusal was considered and rejected: the portal always sends scheme, so a
// "participation change must carry a scheme" rule would be ceremony there, and
// an API caller could only satisfy it by re-sending what it already has. Being
// loud on the dangerous shape is this branch's posture instead.
//
// It also names the RELEASED port, which is not decoration: the port goes back
// to the free pool immediately (a sibling can draw it on the next routes fetch)
// and re-including this application later draws a fresh lowest-free port, not
// this one. An operator with a hand-written firewall rule pinned to it has to
// know the number.
func warnProxyExclusionOwnTLS(server routing.AIServer, app routing.Application, previousProxyListenPort int) {
	if !app.ProxyExcluded || previousProxyListenPort == 0 || effectiveScheme(app) != "https" {
		return
	}
	slog.Warn("application excluded from the gateway TLS proxy while staying on https; the gateway now addresses it on its OWN port and expects it to terminate TLS there",
		"server", server.ID,
		"server_name", server.Name,
		"app", app.ID,
		"app_type", app.Type,
		"released_proxy_listen_port", previousProxyListenPort,
		"app_port", app.Port,
		"action", "serve TLS on this application's own port with a leaf valid for "+server.Domain+", trusted by the system store or the gateway's internal CA; the released proxy port returns to the free pool and re-including the application later draws a fresh one")
}

// normalizeApplicationProxyListenPort validates the gateway-managed TLS
// proxy-listen port: 0 ("auto-assign", the default) is always allowed; a
// non-zero value must be a valid TCP port (1..65535).
func normalizeApplicationProxyListenPort(port int) (int, error) {
	if port == 0 {
		return 0, nil
	}
	if port < 1 || port > 65535 {
		return 0, ErrApplicationProxyListenPortInvalid
	}
	return port, nil
}

// proxyListenPortTakenOnServer reports whether a non-zero port is already
// used as another application's ProxyListenPort on serverID, excluding
// excludeAppID (used when updating an application to keep its own port).
// port == 0 ("auto-assign"/unassigned) never conflicts — many applications
// may share the unassigned state before the gateway auto-assigns each one.
func (s *Service) proxyListenPortTakenOnServer(ctx context.Context, serverID string, port int, excludeAppID string) (bool, error) {
	if port == 0 {
		return false, nil
	}
	apps, err := s.routes.ApplicationsByServer(ctx, serverID)
	if err != nil {
		return false, err
	}
	for _, app := range apps {
		if app.ID == excludeAppID {
			continue
		}
		if app.ProxyListenPort == port {
			return true, nil
		}
	}
	// An llama.cpp RPC cluster member on the server listens there too.
	return s.rpcMemberPortTaken(ctx, serverID, port)
}

// serverAgentApplicationExistsOnServer reports whether serverID already has a
// routing.ProviderServerAgent application other than excludeAppID (pass "" on
// the create path; the updated application's own id on the update path, so a
// no-op retype of the server's own server_agent application is not a
// self-collision).
//
// Mirrors proxyListenPortTakenOnServer above: one ApplicationsByServer read,
// no store-layer support needed. Callers gate on the requested type first, so
// the extra read only happens for a write that actually targets
// server_agent. See ErrServerAgentApplicationExists for why the invariant
// matters.
//
// NOT race-free, by construction: this reads, returns, and the caller then
// calls Create/UpdateApplication in no transaction, so two concurrent POSTs
// can both pass it. This is the gate that produces the HONEST error code, not
// the one that guarantees the invariant -- that is the store's job (migration
// 68's partial unique index on SQL, MemoryStore's
// serverAgentApplicationExistsLocked on memory), and the loser of the race
// gets its ErrConflict classified back into the honest sentinel by
// classifyApplicationWriteConflict.
func (s *Service) serverAgentApplicationExistsOnServer(ctx context.Context, serverID, excludeAppID string) (bool, error) {
	apps, err := s.routes.ApplicationsByServer(ctx, serverID)
	if err != nil {
		return false, err
	}
	for _, app := range apps {
		if app.ID == excludeAppID {
			continue
		}
		if app.Type == routing.ProviderServerAgent {
			return true, nil
		}
	}
	return false, nil
}

// classifyApplicationWriteConflict turns the store's opaque ErrConflict from
// Create/UpdateApplication into the sentinel that names the condition which
// actually holds. `app` is the application as it was written (Type/Port/
// ServerID post-mutation on the update path); excludeAppID is "" on create
// and the application's own id on update.
//
// Two constraints on `applications` can produce ErrConflict, and they mean
// completely different things to an operator: unique(server_id, port), and
// migration 68's partial unique index on (server_id) where type =
// 'server_agent' (MemoryStore.serverAgentApplicationExistsLocked on the
// memory driver). Reporting the port code for the second one told the
// operator "application port already in use" on a request where no port
// collided.
//
// Classified by RE-READING the server's applications rather than by parsing
// the driver's error text: sqlite, postgres and memory all surface the same
// bare store.ErrConflict with no constraint name, and the text that does
// exist is dialect-specific. The read is only paid on a request that has
// already failed.
//
// Port first, deliberately: it is the constraint MemoryStore checks first,
// SQL leaves the order undefined when both hold, and a request that really
// does collide on a port must keep hearing so. When neither condition is
// visible (a duplicate id -- unreachable with 32 hex of randomness -- or a
// read failure) the answer stays ErrApplicationConflict, the behaviour before
// this classification existed.
func (s *Service) classifyApplicationWriteConflict(ctx context.Context, app routing.Application, excludeAppID string) error {
	apps, err := s.routes.ApplicationsByServer(ctx, app.ServerID)
	if err != nil {
		return ErrApplicationConflict
	}
	serverAgentTaken := false
	for _, existing := range apps {
		if existing.ID == excludeAppID {
			continue
		}
		if existing.Port == app.Port {
			return ErrApplicationConflict
		}
		if existing.Type == routing.ProviderServerAgent {
			serverAgentTaken = true
		}
	}
	if app.Type == routing.ProviderServerAgent && serverAgentTaken {
		return ErrServerAgentApplicationExists
	}
	return ErrApplicationConflict
}

// normalizeFlavors validates + dedups api-flavor entries (defaults empty ->
// both text flavors; openai_images and openai_audio are opt-in and never part
// of the default), returning errInvalid on any unrecognized value so each
// caller keeps its own honest error code: normalizeApplicationFlavors below reports
// ErrApplicationFlavorInvalid, and the runtime-spec path (service_runtime.go)
// reports its own ErrRuntimeSpecFlavorInvalid rather than borrowing this
// package's application-scoped code.
func normalizeFlavors(raw []string, errInvalid error) ([]string, error) {
	if len(raw) == 0 {
		return []string{routing.APIFlavorOpenAI, routing.APIFlavorAnthropic}, nil
	}
	out := make([]string, 0, len(raw))
	seen := map[string]struct{}{}
	for _, candidate := range raw {
		flavor := strings.TrimSpace(candidate)
		switch flavor {
		case routing.APIFlavorOpenAI, routing.APIFlavorAnthropic, routing.APIFlavorOpenAIImages, routing.APIFlavorOpenAIAudio, routing.APIFlavorDecisions:
		default:
			return nil, errInvalid
		}
		if _, dup := seen[flavor]; dup {
			continue
		}
		seen[flavor] = struct{}{}
		out = append(out, flavor)
	}
	return out, nil
}

func normalizeApplicationFlavors(raw []string) ([]string, error) {
	return normalizeFlavors(raw, ErrApplicationFlavorInvalid)
}

// validEndpointMode reports whether raw (trimmed) is one of the three
// endpoint modes, returning the typed value. Callers wrap their own domain
// error so the application and runtime-spec write paths keep DISTINCT stable
// error codes.
func validEndpointMode(raw string) (routing.EndpointMode, bool) {
	switch m := routing.EndpointMode(strings.TrimSpace(raw)); m {
	case routing.EndpointModeDisabled, routing.EndpointModeTranslate, routing.EndpointModePassthrough:
		return m, true
	default:
		return "", false
	}
}

// validDecisionsMode accepts the five decisions_mode values: auto (valid only
// for the two decision modes, ADR-098) and emulate (the chat-model emulation,
// #380; stored for the two decision modes only, never for responses/messages,
// which validEndpointMode keeps refusing). Case-sensitive and rejecting "" like
// validEndpointMode. Whether the type can emulate is the save guard's question
// (refuseIncapableDecisionEmulation), not this one's.
func validDecisionsMode(raw string) (routing.EndpointMode, bool) {
	switch m := routing.EndpointMode(strings.TrimSpace(raw)); m {
	case routing.EndpointModeAuto, routing.EndpointModeDisabled, routing.EndpointModeTranslate, routing.EndpointModePassthrough,
		routing.EndpointModeEmulate:
		return m, true
	default:
		return "", false
	}
}

// validSystemOneMode accepts the five systemone_mode values, the same set as
// decisions_mode (ADR-100, #380).
func validSystemOneMode(raw string) (routing.EndpointMode, bool) {
	return validDecisionsMode(raw)
}

// resolveDecisionModes resolves a decisions_mode / systemone_mode pair as a
// create or a runtime-spec write takes it: absent or "" defaults to auto for
// both, and any other value must be valid for its field, else invalid
// (the caller's endpoint-mode sentinel) is returned.
func resolveDecisionModes(rawDecisions, rawSystemOne string, invalid error) (decisions, systemOne routing.EndpointMode, err error) {
	decisions = routing.EndpointModeAuto
	if strings.TrimSpace(rawDecisions) != "" {
		m, ok := validDecisionsMode(rawDecisions)
		if !ok {
			return "", "", invalid
		}
		decisions = m
	}
	systemOne = routing.EndpointModeAuto
	if strings.TrimSpace(rawSystemOne) != "" {
		m, ok := validSystemOneMode(rawSystemOne)
		if !ok {
			return "", "", invalid
		}
		systemOne = m
	}
	return decisions, systemOne, nil
}

// createDecisionModes resolves decisions_mode and systemone_mode of a create:
// absent or "" defaults to auto / auto, any other value must be valid, and an
// explicit decisions passthrough or systemone translate on an incapable type is
// refused (400).
func createDecisionModes(rawDecisions, rawSystemOne, appType string) (decisions, systemOne routing.EndpointMode, err error) {
	decisions, systemOne, err = resolveDecisionModes(rawDecisions, rawSystemOne, ErrApplicationEndpointModeInvalid)
	if err != nil {
		return "", "", err
	}
	if err := refuseIncapableDecisionModes(decisions, systemOne, appType, "an application of type",
		ErrApplicationDecisionsPassthroughUnsupported, ErrApplicationSystemOneTranslateUnsupported); err != nil {
		return "", "", err
	}
	if err := refuseIncapableDecisionEmulation(decisions, systemOne, appType, "an application of type",
		ErrApplicationDecisionEmulationUnsupported); err != nil {
		return "", "", err
	}
	return decisions, systemOne, nil
}

// refuseIncapableDecisionEmulation is the emulate save guard shared by
// applications and runtime specs (#380): an emulate decisions_mode or
// systemone_mode needs a chat engine whose buffered chat call can carry a JSON
// schema, which a kind that is not routing.DecisionEmulationCapableKind lacks.
// A blank mode (not sent) is never refused. One sentinel covers both modes;
// subject completes "... not available for <subject> %q".
func refuseIncapableDecisionEmulation(decisions, systemOne routing.EndpointMode, kind, subject string, sentinel error) error {
	if routing.DecisionEmulationCapableKind(kind) {
		return nil
	}
	badDecisions := decisions == routing.EndpointModeEmulate
	badSystemOne := systemOne == routing.EndpointModeEmulate
	switch {
	case badDecisions && badSystemOne:
		return fmt.Errorf("%w: decisions_mode emulate and systemone_mode emulate are not available for %s %q", sentinel, subject, kind)
	case badDecisions:
		return fmt.Errorf("%w: decisions_mode emulate is not available for %s %q", sentinel, subject, kind)
	case badSystemOne:
		return fmt.Errorf("%w: systemone_mode emulate is not available for %s %q", sentinel, subject, kind)
	}
	return nil
}

// refuseIncapableDecisionModes is the save guard shared by applications and
// runtime specs: a decisions_mode passthrough or a systemone_mode translate
// needs an OpenAI /v1/decisions upstream, which a kind that is not
// routing.DecisionsPassthroughCapableKind lacks (ADR-098, ADR-100). A blank
// mode (not sent) is never refused. subject completes "... not available for
// <subject> %q"; decisionsErr and systemOneErr are the sentinels to wrap.
func refuseIncapableDecisionModes(decisions, systemOne routing.EndpointMode, kind, subject string, decisionsErr, systemOneErr error) error {
	if routing.DecisionsPassthroughCapableKind(kind) {
		return nil
	}
	badDecisions := decisions == routing.EndpointModePassthrough
	badSystemOne := systemOne == routing.EndpointModeTranslate
	switch {
	case badDecisions && badSystemOne:
		return &bothDecisionModesRefusedError{
			decisionsErr: decisionsErr, systemOneErr: systemOneErr,
			msg: fmt.Sprintf("decisions_mode passthrough and systemone_mode translate are not available for %s %q", subject, kind),
		}
	case badDecisions:
		return fmt.Errorf("%w: decisions_mode passthrough is not available for %s %q", decisionsErr, subject, kind)
	case badSystemOne:
		return fmt.Errorf("%w: systemone_mode translate is not available for %s %q", systemOneErr, subject, kind)
	}
	return nil
}

// bothDecisionModesRefusedError reports a save that sends both an incapable
// decisions_mode and an incapable systemone_mode. It unwraps to both sentinels
// (errors.Is holds for each, as with errors.Join) but prints one message that
// leads with the decisions sentinel: the HTTP mappings match the decisions row
// first and trim exactly that prefix, so the client sees one clean sentence
// naming both modes.
type bothDecisionModesRefusedError struct {
	decisionsErr, systemOneErr error
	msg                        string
}

func (e *bothDecisionModesRefusedError) Error() string { return e.decisionsErr.Error() + ": " + e.msg }

func (e *bothDecisionModesRefusedError) Unwrap() []error {
	return []error{e.decisionsErr, e.systemOneErr}
}

func normalizeApplicationStatus(raw string) (string, error) {
	status := strings.TrimSpace(raw)
	if status == "" {
		return routing.ServerStatusActive, nil
	}
	switch status {
	case routing.ServerStatusActive, routing.ServerStatusDisabled:
		return status, nil
	default:
		return "", ErrApplicationStatusInvalid
	}
}

// validateApplicationTuning rejects negative routing-tuning values. Zero is
// permitted (create/update apply the established defaults for timeout/affinity;
// 0 admission-queue timeout is a valid "wait until the client aborts").
func validateApplicationTuning(priority, weight, timeoutMS, affinityTTLSeconds, admissionQueueTimeoutSeconds int) error {
	if priority < 0 || weight < 0 || timeoutMS < 0 || affinityTTLSeconds < 0 || admissionQueueTimeoutSeconds < 0 {
		return ErrApplicationTuningInvalid
	}
	return nil
}

// applicationTimeoutDefaultFor is the TimeoutMS default for an application
// type. Four types override the stock value because for them it is a
// correctness matter rather than tuning: an agent-managed cold model load, an
// image generation and a long speech synthesis all routinely exceed 30s (see
// each constant's doc).
func applicationTimeoutDefaultFor(appType string) int {
	switch appType {
	case routing.ProviderServerAgent:
		return defaultServerAgentTimeoutMS
	case routing.ProviderStableDiffusionCpp:
		return defaultStableDiffusionTimeoutMS
	case routing.ProviderAudioCpp:
		return defaultAudioCppTimeoutMS
	case routing.ProviderVllmSR:
		return defaultVllmSRTimeoutMS
	default:
		return defaultApplicationTimeoutMS
	}
}

// normalizeApplicationTimeoutMS maps a zero TimeoutMS to the type-appropriate
// default (see applicationTimeoutDefaultFor). A non-zero value is always
// preserved as given. Both CreateApplication and UpdateApplication call this
// -- UpdateApplication passes the application's own (already mutated, if
// req.Type changed in the same request) type so that a PATCH combining a
// retype to/from server_agent with timeout_ms:0 applies the NEW type's
// default rather than a stale one.
func normalizeApplicationTimeoutMS(appType string, timeoutMS int) int {
	if timeoutMS != 0 {
		return timeoutMS
	}
	return applicationTimeoutDefaultFor(appType)
}

func normalizeApplicationAffinityTTLSeconds(affinityTTLSeconds int) int {
	if affinityTTLSeconds == 0 {
		return defaultApplicationAffinityTTLSeconds
	}
	return affinityTTLSeconds
}

// ModelMappingDTO is the portal-facing representation of a routing.ModelMapping.
type ModelMappingDTO struct {
	ID                           string  `json:"id"`
	ApplicationID                string  `json:"application_id"`
	GatewayModelName             string  `json:"gateway_model_name"`
	AppModelName                 string  `json:"app_model_name"`
	Status                       string  `json:"status"`
	GenTokensPerSecond           float64 `json:"gen_tokens_per_second"`
	PromptTokensPerSecond        float64 `json:"prompt_tokens_per_second"`
	LoadTimeMS                   int     `json:"load_time_ms"`
	ContextSize                  int     `json:"context_size"`
	MaxConcurrency               int     `json:"max_concurrency"`
	RecommendedConcurrency       int     `json:"recommended_concurrency"`
	GenTokensPerSecondAtCapacity float64 `json:"gen_tokens_per_second_at_capacity"`
	// IsMtp/VisionCapable are the two-state FOLD of the "mtp"/"vision"
	// capability rows (capabilityVerdictBool: only "yes" is true, so a "no"
	// row and a MISSING row both read as false). They cannot express the third
	// state, which is exactly why Capabilities below exists beside them --
	// they are kept because the portal still renders this pair as the mapping
	// list's MTP and vision columns (shared/mappingColumns.tsx, on both the
	// mapping and the runtime-admin screens).
	IsMtp         bool `json:"is_mtp"`
	VisionCapable bool `json:"vision_capable"`
	// Capabilities is every DETERMINED capability row for this mapping, in the
	// SAME wire shape ModelServerDTO publishes (ModelServerCapabilityDTO is
	// reused rather than re-declared, so the two cannot drift): one entry per
	// (mapping, capability) that has ever been established, alphabetical by
	// capability name, ALWAYS an array and never `null`.
	//
	// The absence of an entry is UNKNOWN. That is the whole reason this array
	// is on the mapping DTO at all: the folded booleans above cannot tell a
	// verdict of "no" apart from no row, so a form seeded from them can only
	// ever offer two states -- it could neither state a negative verdict nor
	// hand a capability back to detection (UpdateMappingRequest.
	// CapabilityVerdicts). A consumer must not read a missing capability as
	// "no" beyond its own fail-closed intent.
	Capabilities     []ModelServerCapabilityDTO `json:"capabilities"`
	EnergyWhPerToken float64                    `json:"energy_wh_per_token"`
	MetricsLocked    bool                       `json:"metrics_locked"`
	MetricsSource    string                     `json:"metrics_source"`
	MetricsUpdatedAt *time.Time                 `json:"metrics_updated_at,omitempty"`
	// The audio metrics (#340; routing.ModelMapping carries their meaning), written
	// by the audio benchmark and editable through UpdateMappingRequest. 0 and "" are
	// unknown, except the count beside a limit. AudioMetricsUpdatedAt is when a run
	// or an edit last wrote them, null for never; read-only.
	AudioRateX               float64    `json:"audio_rate_x"`
	AudioTTFAMS              int64      `json:"audio_ttfa_ms"`
	AudioRealtimeConcurrency int        `json:"audio_realtime_concurrency"`
	AudioConcurrencyLimit    string     `json:"audio_concurrency_limit"`
	AudioMetricsUpdatedAt    *time.Time `json:"audio_metrics_updated_at"`
	CreatedAt                time.Time  `json:"created_at"`
	// ImagesOnly reports that the mapping's effective flavors
	// (routing.EffectiveFields: its runtime spec's for a server_agent mapping
	// that has one, its application's otherwise) are images-only
	// (routing.FlavorsAreImagesOnly). The gateway refuses to send such a
	// mapping a chat prompt, and the marker lets the portal disable the
	// context probe and the speed, capacity, both and vision benchmarks for
	// it up front. It is advisory: a failed spec read reports false, and the
	// gateway's own check still refuses.
	ImagesOnly bool `json:"images_only"`
	// AudioOnly is ImagesOnly's speech twin: the mapping's effective flavors
	// (the same routing.EffectiveFields) are audio-only
	// (routing.FlavorsAreAudioOnly), so the gateway refuses to send it a chat
	// prompt, and the portal can disable the jobs that would send one up front:
	// the context probe and the vision benchmark (409 benchmark.audio_only).
	// Its speed, capacity and both benchmarks measure its audio instead, when
	// it has a speech or transcription verdict. A list naming both non-text
	// flavors is both. Advisory in the same way, and always present: false is
	// sent, not omitted. Both markers come out of one spec read
	// (mappingFlavorMarkers).
	AudioOnly bool `json:"audio_only"`
	// DecisionsOnly is AudioOnly's decision twin: the mapping's effective
	// flavors are decisions-only (routing.FlavorsAreDecisionsOnly), so the
	// gateway refuses to send it a chat prompt (409 benchmark.decisions_only).
	// Advisory and always present, like the other markers.
	DecisionsOnly bool `json:"decisions_only"`
	// DecisionsRoute is the route POST /v1/decisions takes for this mapping
	// (ADR-098): "" when its effective flavors do not list decisions, or when
	// the effective mode needs a verdict the mapping lacks; "disabled" when the
	// effective decisions_mode is disabled; "emulate" when it is a stored
	// emulate on a kind that can emulate (#380: no verdict needed, and served
	// only to a token with the decisions_emulation opt-in); otherwise
	// "translate" or "passthrough" (routing.EffectiveDecisionsRoute over the
	// decision and decision_openai verdicts). Advisory and always present.
	DecisionsRoute string `json:"decisions_route"`
	// SystemOneRoute is DecisionsRoute's twin for POST /v1/systemone (ADR-100):
	// "passthrough", "translate", "emulate" or "disabled" by
	// routing.EffectiveSystemOneRoute over the effective systemone_mode and the
	// decision and decision_openai verdicts, "" when the flavors do not list
	// decisions or no route exists.
	SystemOneRoute string `json:"systemone_route"`
	// Reasoning is the mapping's stored reasoning row (manual or probed from
	// llama.cpp /props), omitted when there is none -- unknown, or "automatisch"
	// with nothing probed yet. MappingForm seeds its "Reasoning-Stufen" field
	// from it and shows its source.
	Reasoning *MappingReasoningDTO `json:"reasoning,omitempty"`
}

type MappingListResponse struct {
	Data []ModelMappingDTO `json:"data"`
}

type CreateMappingRequest struct {
	GatewayModelName             string  `json:"gateway_model_name"`
	AppModelName                 string  `json:"app_model_name"`
	Status                       string  `json:"status"`
	GenTokensPerSecond           float64 `json:"gen_tokens_per_second"`
	PromptTokensPerSecond        float64 `json:"prompt_tokens_per_second"`
	LoadTimeMS                   int     `json:"load_time_ms"`
	ContextSize                  int     `json:"context_size"`
	MaxConcurrency               int     `json:"max_concurrency"`
	RecommendedConcurrency       int     `json:"recommended_concurrency"`
	GenTokensPerSecondAtCapacity float64 `json:"gen_tokens_per_second_at_capacity"`
	// IsMTP/VisionCapable are the LEGACY two-state fields. They are plain
	// bools, so an unset `false` is indistinguishable from "the operator never
	// looked at this control" and only the `true` direction writes a row --
	// which is why a stated NEGATIVE verdict needs CapabilityVerdicts below.
	IsMTP            bool    `json:"is_mtp"`
	VisionCapable    bool    `json:"vision_capable"`
	EnergyWhPerToken float64 `json:"energy_wh_per_token"`
	MetricsLocked    bool    `json:"metrics_locked"`
	// CapabilityVerdicts states a capability's verdict outright, keyed by
	// capability name: "yes" or "no" writes a `manual` row, "" writes none
	// (there is nothing on file to relinquish under an id that did not exist a
	// moment ago) -- but a present "" is still a STATEMENT, and it suppresses
	// the legacy boolean and the MTP name heuristic for that capability just
	// as a verdict does. "Writes no row" and "says nothing" are not the same
	// thing here.
	//
	// Unlike the booleans above this can express a NEGATIVE verdict, which is
	// a real and useful thing to state at create time: a `manual` "no" is what
	// stops a later llama_cpp_props probe from writing "yes" on a model whose
	// vision an operator has already judged unusable.
	//
	// A capability named here is the operator's own statement and WINS over
	// both the legacy boolean and the MTP name heuristic for that capability
	// (see CreateMapping). It is not a 400 the way the same pair is on the
	// update path: there a boolean is a `*bool` and its presence is
	// unambiguous, here a `false` cannot be told from an absent key at all, so
	// there is nothing to reject on.
	//
	// Same validation as the update path: names are trimmed and a blank one is
	// ErrMappingCapabilityNameRequired; a value that is not "yes", "no" or ""
	// is ErrMappingCapabilityVerdictInvalid; two keys naming the same
	// capability once trimmed are ErrMappingCapabilityDuplicate; and a
	// reservedManualVerdicts pair -- `live_progress: "no"`, or either verdict on
	// `speculation_observed` -- is ErrMappingCapabilityReserved. The vocabulary
	// is otherwise open, and an empty verdict is accepted for every name (it is
	// a reset, and on this path a no-op -- a brand-new mapping has no row to
	// relinquish).
	CapabilityVerdicts map[string]string `json:"capability_verdicts,omitempty"`
	// Reasoning sets the new mapping's reasoning levels (MappingReasoningInput):
	// mode levels or none writes a manual row, auto writes nothing. Levels and
	// none are refused with ErrMappingReasoningUnsupportedKind unless the
	// application's kind reads chat_template_kwargs -- a server_agent mapping
	// has no runtime spec yet at create, so they are refused there too.
	Reasoning *MappingReasoningInput `json:"reasoning,omitempty"`
}

type UpdateMappingRequest struct {
	GatewayModelName             *string  `json:"gateway_model_name,omitempty"`
	AppModelName                 *string  `json:"app_model_name,omitempty"`
	Status                       *string  `json:"status,omitempty"`
	GenTokensPerSecond           *float64 `json:"gen_tokens_per_second,omitempty"`
	PromptTokensPerSecond        *float64 `json:"prompt_tokens_per_second,omitempty"`
	LoadTimeMS                   *int     `json:"load_time_ms,omitempty"`
	ContextSize                  *int     `json:"context_size,omitempty"`
	MaxConcurrency               *int     `json:"max_concurrency,omitempty"`
	RecommendedConcurrency       *int     `json:"recommended_concurrency,omitempty"`
	GenTokensPerSecondAtCapacity *float64 `json:"gen_tokens_per_second_at_capacity,omitempty"`
	// The audio metrics (#340; routing.ModelMapping carries their meaning),
	// editable like the text metrics above: a present key is the operator's
	// value, written with manual provenance whatever metrics_locked says, and the
	// lock then keeps the benchmark from overwriting it. The real-time count and
	// its limit are one pair (applyAudioMetrics): a count needs one of the three
	// limits beside it, and a limit of "" sent alone clears both. A value no
	// measurement could yield is ErrMappingMetricInvalid.
	AudioRateX               *float64 `json:"audio_rate_x,omitempty"`
	AudioTTFAMS              *int64   `json:"audio_ttfa_ms,omitempty"`
	AudioRealtimeConcurrency *int     `json:"audio_realtime_concurrency,omitempty"`
	AudioConcurrencyLimit    *string  `json:"audio_concurrency_limit,omitempty"`
	// IsMTP/VisionCapable are the LEGACY two-state fields, kept as the
	// COMPATIBILITY path for a client that submits every field on every save
	// -- an old cached portal bundle during a rollout, or a script. They are
	// compared against capabilityVerdictBool, the two-state FOLD such a client
	// was seeded with, so a submitted `false` against no row is an unchanged
	// submission and writes nothing.
	//
	// That fold is why they cannot express the third state, and why they must
	// NOT be re-pointed at the stored verdict: with "no row" and a verdict of
	// "no" folding to the same `false`, comparing against the row would turn
	// every unconditional `vision_capable: false` into a permanent `manual`
	// "no" on a mapping that had none. An operator who means "no" states it
	// through CapabilityVerdicts below, which is compared against the row
	// precisely because a present key there is never an artefact of the form
	// having been submitted.
	IsMTP            *bool    `json:"is_mtp,omitempty"`
	VisionCapable    *bool    `json:"vision_capable,omitempty"`
	EnergyWhPerToken *float64 `json:"energy_wh_per_token,omitempty"`
	MetricsLocked    *bool    `json:"metrics_locked,omitempty"`
	// CapabilityVerdicts is the AUTHORITATIVE per-capability field, keyed by
	// capability name, and the only one of the three that can express all
	// three states a stored capability has:
	//
	//   "yes"/"no" -> the operator's verdict. Written as a `manual` row when
	//                 it DIFFERS from the stored row's verdict, where "no row"
	//                 counts as different -- which is what makes
	//                 unknown -> "no" a real transition rather than a silent
	//                 no-op.
	//   ""         -> return the capability to UNKNOWN by DELETING its row,
	//                 the only way back out of a `manual` verdict (which
	//                 outranks every probe and the vision benchmark for as
	//                 long as it stands -- manualCapabilityRow). A no-op when
	//                 there is no row.
	//   absent     -> no statement at all. Nothing is written, so a save made
	//                 for an unrelated reason cannot touch a capability.
	//
	// A PRESENT key is an explicit operator intent, so it is compared against
	// the STORED ROW rather than against the two-state fold the legacy
	// booleans are compared against. That distinction is the whole reason both
	// fields exist: see IsMTP/VisionCapable above.
	//
	// It rides on the MAPPING UPDATE rather than on an endpoint of its own, and
	// that is a correctness requirement rather than a saving. MappingForm seeds
	// once and never re-syncs from props: a delete fired from inside the open
	// form would be undone by the operator's next unrelated edit, which would
	// re-establish a permanent `manual` row with an ordinary 200 and nothing to
	// notice. Carrying the intent in the same request removes that race
	// structurally -- the response is the post-write DTO, so the form's next
	// render re-seeds from truth.
	//
	// The NAME vocabulary is OPEN: any name is accepted, not just the ones this
	// codebase has constants for, because an Ollama/agent-reported name
	// gets its own row like any other and must be correctable like any other.
	// The one narrowing is keyed on the (name, verdict) PAIR rather than the
	// name -- reservedManualVerdicts: `live_progress: "no"` and either verdict
	// on `speculation_observed` are ErrMappingCapabilityReserved, because a
	// rank-3 `manual` row would permanently override the only writer entitled
	// to establish them. `live_progress: "yes"` stays allowed on purpose (it is
	// the only way to opt a tolerant-but-unlisted upstream into an exact
	// mid-stream count on /v1/chat/completions), and an empty verdict always
	// resets, so no stored row is ever uncorrectable.
	// Names are trimmed; a blank one is ErrMappingCapabilityNameRequired. A
	// value outside the three above is ErrMappingCapabilityVerdictInvalid, a
	// capability named here whose legacy boolean is ALSO sent is
	// ErrMappingCapabilityConflict, and two keys that name the same capability
	// once trimmed are ErrMappingCapabilityDuplicate.
	//
	// A JSON `null` on the booleans could not have carried the third state:
	// IsMTP/VisionCapable are `*bool` with `omitempty`, so
	// `{"vision_capable": null}` is indistinguishable from an absent key.
	CapabilityVerdicts map[string]string `json:"capability_verdicts,omitempty"`
	// Reasoning changes the mapping's reasoning levels (MappingReasoningInput);
	// absent leaves the row unchanged. Mode levels or none writes a manual row,
	// auto deletes the row, on any kind (so a stale row can always be
	// cleared). Levels and none are refused with
	// ErrMappingReasoningUnsupportedKind unless the mapping's effective kind
	// reads chat_template_kwargs.
	Reasoning *MappingReasoningInput `json:"reasoning,omitempty"`
}

// SyncResultDTO summarizes a SyncApplicationModels reconciliation.
type SyncResultDTO struct {
	Added      int `json:"added"`
	Disabled   int `json:"disabled"`
	Unchanged  int `json:"unchanged"`
	Conflicted int `json:"conflicted"`
}

// ListMappings returns every mapping under appID for an owner-or-admin principal.
func (s *Service) ListMappings(ctx context.Context, principal auth.Token, appID string) (MappingListResponse, error) {
	app, _, err := s.authorizeApplication(ctx, principal, appID)
	if err != nil {
		return MappingListResponse{}, err
	}
	mappings, err := s.routes.MappingsByApplication(ctx, app.ID)
	if err != nil {
		return MappingListResponse{}, err
	}
	mappingIDs := make([]string, len(mappings))
	for i, mapping := range mappings {
		mappingIDs[i] = mapping.ID
	}
	// ONE capability query for the whole listing, never one per mapping (the
	// same N+1 guard Service.ModelServers documents at length).
	//
	// Deliberately NOT best-effort, unlike the model-servers listing's read:
	// this listing is what MappingForm.tsx SEEDS its two capability selects
	// from -- each from the matching row in Capabilities, and the seed is what
	// the save is diffed against. A read failure that degraded to "nothing
	// determined" would seed UNKNOWN over a stored verdict, so the operator's
	// next choice would look like a change from unknown and write a PERMANENT
	// manual row (see manualCapabilityRow). An error the operator can see and
	// retry is strictly better than a form that quietly mis-states what is
	// stored.
	capsByMapping, err := s.routes.MappingCapabilitiesForMappings(ctx, mappingIDs)
	if err != nil {
		return MappingListResponse{}, err
	}
	// Not best-effort either, for the same seeding reason: the form's
	// "Reasoning-Stufen" field is seeded from this row.
	reasoningByMapping, err := s.routes.MappingReasoningForMappings(ctx, mappingIDs)
	if err != nil {
		return MappingListResponse{}, err
	}
	markers := s.mappingsFlavorMarkers(ctx, app, mappings)
	out := make([]ModelMappingDTO, 0, len(mappings))
	for _, mapping := range mappings {
		dto := mappingDTO(mapping, routing.CapabilityRowsByName(capsByMapping[mapping.ID]), markers[mapping.ID])
		rs, ok := reasoningByMapping[mapping.ID]
		dto.Reasoning = withBuiltinMappingReasoning(mappingReasoningDTO(rs, ok), markers[mapping.ID].DecisionsKind)
		out = append(out, dto)
	}
	return MappingListResponse{Data: out}, nil
}

// CreateMapping validates and persists a new mapping under appID.
func (s *Service) CreateMapping(ctx context.Context, principal auth.Token, appID string, req CreateMappingRequest) (ModelMappingDTO, error) {
	app, server, err := s.authorizeApplication(ctx, principal, appID)
	if err != nil {
		return ModelMappingDTO{}, err
	}
	gatewayName := strings.TrimSpace(req.GatewayModelName)
	if gatewayName == "" {
		return ModelMappingDTO{}, ErrMappingGatewayNameRequired
	}
	appModelName := strings.TrimSpace(req.AppModelName)
	if appModelName == "" {
		return ModelMappingDTO{}, ErrMappingAppNameRequired
	}
	status, err := normalizeMappingStatus(req.Status)
	if err != nil {
		return ModelMappingDTO{}, err
	}
	// sentBooleans is nil here: CreateMappingRequest's two capability fields
	// are plain bools, so a `false` cannot be told from an absent key and
	// there is no presence to reject a conflict on. The map WINS instead --
	// see the capability rows further down.
	capIntents, err := normalizeCapabilityVerdicts(req.CapabilityVerdicts, nil)
	if err != nil {
		return ModelMappingDTO{}, err
	}
	// A brand-new mapping has no runtime spec, so its kind is the
	// application's (custom for a server_agent application).
	reasoningIntent, err := normalizeMappingReasoning(req.Reasoning,
		routing.EffectiveMappingKind(app, routing.RuntimeSpec{}), s.clock().UTC())
	if err != nil {
		return ModelMappingDTO{}, err
	}
	if err := validateMappingMetrics(mappingMetrics{
		genTPS: req.GenTokensPerSecond, promptTPS: req.PromptTokensPerSecond,
		loadMS: req.LoadTimeMS, contextSize: req.ContextSize,
		maxConcurrency: req.MaxConcurrency, recommendedConcurrency: req.RecommendedConcurrency,
		genTPSAtCapacity: req.GenTokensPerSecondAtCapacity, energyWhPerToken: req.EnergyWhPerToken,
	}); err != nil {
		return ModelMappingDTO{}, err
	}
	taken, err := s.gatewayNameTakenOnServer(ctx, server.ID, gatewayName, "")
	if err != nil {
		return ModelMappingDTO{}, err
	}
	if taken {
		return ModelMappingDTO{}, ErrMappingGatewayNameConflict
	}
	// A mapping must not take the name of a model group (global models ∪ groups
	// namespace uniqueness — a group name is offered as a synthetic model).
	groupTaken, err := s.groupNameExists(ctx, gatewayName)
	if err != nil {
		return ModelMappingDTO{}, err
	}
	if groupTaken {
		return ModelMappingDTO{}, ErrMappingGatewayNameConflict
	}
	now := s.clock().UTC()
	// Default the MTP verdict from the model NAME when the caller did not
	// explicitly set it. The two origins DO stay apart below -- an explicit
	// operator setting writes a manual capability row, the name heuristic a
	// legacy (probe-overwritable) one -- but neither participates in the
	// numeric metrics' provenance stamp any more (see metricValuesPresent's
	// own doc-comment); the row carries its own Source.
	isMTP := req.IsMTP
	if !isMTP {
		isMTP = routing.IsMTPModelName(appModelName)
	}
	mapping := routing.ModelMapping{
		ID:                           "map_" + compactRandomHex(16),
		ApplicationID:                app.ID,
		GatewayModelName:             gatewayName,
		AppModelName:                 appModelName,
		Status:                       status,
		GenTokensPerSecond:           req.GenTokensPerSecond,
		PromptTokensPerSecond:        req.PromptTokensPerSecond,
		LoadTimeMS:                   req.LoadTimeMS,
		ContextSize:                  req.ContextSize,
		MaxConcurrency:               req.MaxConcurrency,
		RecommendedConcurrency:       req.RecommendedConcurrency,
		GenTokensPerSecondAtCapacity: req.GenTokensPerSecondAtCapacity,
		EnergyWhPerToken:             req.EnergyWhPerToken,
		MetricsLocked:                req.MetricsLocked,
		CreatedAt:                    now,
		UpdatedAt:                    now,
	}
	if metricValuesPresent(mappingMetrics{
		genTPS: req.GenTokensPerSecond, promptTPS: req.PromptTokensPerSecond,
		loadMS: req.LoadTimeMS, contextSize: req.ContextSize,
		maxConcurrency: req.MaxConcurrency, recommendedConcurrency: req.RecommendedConcurrency,
		genTPSAtCapacity: req.GenTokensPerSecondAtCapacity, energyWhPerToken: req.EnergyWhPerToken,
	}) {
		mapping.MetricsSource = "manual"
		mapping.MetricsUpdatedAt = &now
	}
	if err := s.routes.CreateMapping(ctx, mapping); err != nil {
		return ModelMappingDTO{}, err
	}
	// The capability rows this create ESTABLISHES, written in one upsert
	// below. A create only ever ADDS rows under a brand-new mapping id, so
	// there is nothing stored for them to outrank and no precedence check is
	// needed here -- unlike UpdateMapping, which must prove the operator
	// actually said what the form submitted before it writes anything.
	capRows := make([]routing.CapabilityRow, 0, 2+len(capIntents))
	// The operator's OWN stated verdicts first, "no" exactly as effective as
	// "yes" -- the whole reason this field exists beside the two booleans,
	// which cannot express a negative at all. A stated "" writes nothing:
	// unknown is the absence of a row, and under an id that did not exist a
	// moment ago there is nothing to relinquish.
	//
	// A capability stated here is settled, so neither the legacy boolean nor
	// the MTP name heuristic below may add a second row for it. Both of those
	// are weaker signals -- one an unset-vs-false guess, the other a guess
	// about the model NAME -- and letting either win would answer 200 with a
	// verdict that contradicts what the caller asked for.
	stated := make(map[string]bool, len(capIntents))
	for _, intent := range capIntents {
		stated[intent.Capability] = true
		if intent.Verdict == "" {
			continue
		}
		capRows = append(capRows, manualCapabilityRow(intent.Capability, intent.Verdict == routing.CapabilityYes, now))
	}
	if req.VisionCapable && !stated[routing.CapabilityVision] {
		// The operator's vision_capable checkbox becomes the AUTHORITATIVE
		// "vision" capability row (source manual) -- see manualCapabilityRow's
		// own doc-comment for why this outranks every probe and the vision
		// benchmark permanently.
		//
		// Only the `true` direction writes here: CreateMappingRequest.
		// VisionCapable is a plain bool, so an unset `false` at CREATE time is
		// indistinguishable from "the operator never touched this field" --
		// the overwhelming common case, since most mappings are created
		// without ever looking at this checkbox. Writing a manual "no" for
		// every one of them would permanently close off the vision benchmark
		// and every probe from ever determining the real answer, which is a
		// regression this codebase's own IsMTP-default reasoning two lines
		// above already rejects for the same reason. `true` has no such
		// ambiguity: an operator had to actively check the box.
		capRows = append(capRows, manualCapabilityRow(routing.CapabilityVision, true, now))
	}
	switch {
	case stated[routing.CapabilityMTP]:
		// Already settled by CapabilityVerdicts above. The name heuristic
		// below must not write its `legacy` row over an operator statement --
		// including a stated "", which asks for no row at all.
	case req.IsMTP:
		// An EXPLICIT operator setting -- manual, exactly like vision above
		// and with the same true-only asymmetry for the same reason.
		capRows = append(capRows, manualCapabilityRow(routing.CapabilityMTP, true, now))
	case isMTP:
		// The NAME HEURISTIC said MTP. It still writes a row, but the reason
		// is no longer routing: the scorer's flat MTP bonus is gone (it
		// duplicated, worse, the measured tokens-per-second term already
		// sitting in the same tiebreak), so nothing downstream of this row
		// scores a request differently because of it.
		//
		// What is left is DISPLAY and an OPERATOR SEED. The row is the only
		// place this guess is recorded, so the portal's mapping list can
		// show an "mtp" chip with its source in the tooltip, and the
		// operator's own three-state control (CapabilityVerdicts) has a
		// starting value to confirm or overturn instead of an unlabelled
		// blank. A false positive now costs a wrong chip an operator can
		// flip in the UI -- not a wrong route.
		//
		// Source LEGACY, not manual: a name heuristic is still a GUESS, and
		// it must stay beatable by anything that ranks alongside a probe
		// (rank(incoming) >= rank(current) lets a same-rank write replace
		// this row -- a manual one it could never touch). That is also
		// exactly how migration 78 recorded the same guess when it lifted it
		// off the column. See legacyMTPCapabilityRow -- reconcileApplicationModels
		// applies the identical heuristic on its own write path and shares
		// this builder rather than re-deriving it.
		capRows = append(capRows, legacyMTPCapabilityRow(now))
	}
	// What mappingDTO reports back to the form: the rows that actually landed
	// (an empty map when the write failed or there was nothing to write --
	// never a claim the store does not hold).
	capsByName := map[string]routing.CapabilityRow{}
	if s.writeOperatorCapabilities(ctx, mapping.ID, capRows) {
		capsByName = routing.CapabilityRowsByName(capRows)
	}
	// The reasoning row, best-effort like the capability rows above and for
	// the same reason: the mapping itself has landed, and the DTO reports only
	// what the store holds. Mode auto has nothing to delete under a new id.
	var reasoning *MappingReasoningDTO
	if reasoningIntent != nil && !reasoningIntent.clear {
		if err := s.applyMappingReasoning(ctx, mapping.ID, reasoningIntent); err != nil {
			slog.Warn("portal: reasoning row write failed for a new mapping; it starts without one",
				"mapping_id", mapping.ID, "err", err)
		} else {
			reasoning = mappingReasoningDTO(reasoningIntent.setting, true)
		}
	}
	// Best-effort, after the successful store write: a mapping under the
	// server_agent application is a runtime-config input (its two model-name
	// fields are a spec's model/upstream_model). See
	// notifyRuntimeChangedForMapping -- the gate is the owning application's
	// type, not which field this request set.
	s.notifyRuntimeChangedForMapping(server.ID, app.Type)
	markers := s.mappingFlavorMarkersFor(ctx, app, mapping.ID)
	dto := mappingDTO(mapping, capsByName, markers)
	dto.Reasoning = withBuiltinMappingReasoning(reasoning, markers.DecisionsKind)
	return dto, nil
}

// UpdateMapping partially updates a mapping, re-validating any changed fields.
func (s *Service) UpdateMapping(ctx context.Context, principal auth.Token, mappingID string, req UpdateMappingRequest) (ModelMappingDTO, error) {
	mapping, app, server, err := s.authorizeMapping(ctx, principal, mappingID)
	if err != nil {
		return ModelMappingDTO{}, err
	}
	// Validate everything that can fail BEFORE mutating the loaded mapping.
	capIntents, err := normalizeCapabilityVerdicts(req.CapabilityVerdicts, map[string]bool{
		routing.CapabilityVision: req.VisionCapable != nil,
		routing.CapabilityMTP:    req.IsMTP != nil,
	})
	if err != nil {
		return ModelMappingDTO{}, err
	}
	var reasoningIntent *mappingReasoningIntent
	if req.Reasoning != nil {
		kind, err := s.mappingReasoningKind(ctx, app, mapping.ID)
		if err != nil {
			return ModelMappingDTO{}, err
		}
		reasoningIntent, err = normalizeMappingReasoning(req.Reasoning, kind, s.clock().UTC())
		if err != nil {
			return ModelMappingDTO{}, err
		}
	}
	var gatewayName, appModelName, status string
	if req.GatewayModelName != nil {
		gatewayName = strings.TrimSpace(*req.GatewayModelName)
		if gatewayName == "" {
			return ModelMappingDTO{}, ErrMappingGatewayNameRequired
		}
	}
	if req.AppModelName != nil {
		appModelName = strings.TrimSpace(*req.AppModelName)
		if appModelName == "" {
			return ModelMappingDTO{}, ErrMappingAppNameRequired
		}
	}
	if req.Status != nil {
		status, err = normalizeMappingStatus(*req.Status)
		if err != nil {
			return ModelMappingDTO{}, err
		}
	}
	if req.GatewayModelName != nil {
		taken, err := s.gatewayNameTakenOnServer(ctx, server.ID, gatewayName, mapping.ID)
		if err != nil {
			return ModelMappingDTO{}, err
		}
		if taken {
			return ModelMappingDTO{}, ErrMappingGatewayNameConflict
		}
		// A mapping must not take the name of a model group (global uniqueness).
		groupTaken, err := s.groupNameExists(ctx, gatewayName)
		if err != nil {
			return ModelMappingDTO{}, err
		}
		if groupTaken {
			return ModelMappingDTO{}, ErrMappingGatewayNameConflict
		}
		mapping.GatewayModelName = gatewayName
	}
	if req.AppModelName != nil {
		mapping.AppModelName = appModelName
	}
	if req.Status != nil {
		mapping.Status = status
	}
	// Compute the effective post-patch numeric metrics (start from the loaded
	// mapping, override with any supplied pointer), validate them, then apply.
	effGen := mapping.GenTokensPerSecond
	effPrompt := mapping.PromptTokensPerSecond
	effLoad := mapping.LoadTimeMS
	effCtx := mapping.ContextSize
	effMaxConc := mapping.MaxConcurrency
	effRecConc := mapping.RecommendedConcurrency
	effGenCap := mapping.GenTokensPerSecondAtCapacity
	effEnergy := mapping.EnergyWhPerToken
	if req.GenTokensPerSecond != nil {
		effGen = *req.GenTokensPerSecond
	}
	if req.PromptTokensPerSecond != nil {
		effPrompt = *req.PromptTokensPerSecond
	}
	if req.LoadTimeMS != nil {
		effLoad = *req.LoadTimeMS
	}
	if req.ContextSize != nil {
		effCtx = *req.ContextSize
	}
	if req.MaxConcurrency != nil {
		effMaxConc = *req.MaxConcurrency
	}
	if req.RecommendedConcurrency != nil {
		effRecConc = *req.RecommendedConcurrency
	}
	if req.GenTokensPerSecondAtCapacity != nil {
		effGenCap = *req.GenTokensPerSecondAtCapacity
	}
	if req.EnergyWhPerToken != nil {
		effEnergy = *req.EnergyWhPerToken
	}
	if err := validateMappingMetrics(mappingMetrics{
		genTPS: effGen, promptTPS: effPrompt,
		loadMS: effLoad, contextSize: effCtx,
		maxConcurrency: effMaxConc, recommendedConcurrency: effRecConc,
		genTPSAtCapacity: effGenCap, energyWhPerToken: effEnergy,
	}); err != nil {
		return ModelMappingDTO{}, err
	}
	mapping.GenTokensPerSecond = effGen
	mapping.PromptTokensPerSecond = effPrompt
	mapping.LoadTimeMS = effLoad
	mapping.ContextSize = effCtx
	mapping.MaxConcurrency = effMaxConc
	mapping.RecommendedConcurrency = effRecConc
	mapping.GenTokensPerSecondAtCapacity = effGenCap
	mapping.EnergyWhPerToken = effEnergy
	audioMask, err := applyAudioMetrics(&mapping, req)
	if err != nil {
		return ModelMappingDTO{}, err
	}
	// req.IsMTP / req.VisionCapable are NOT merged onto the mapping: it has
	// no such field any more (migration 79 dropped the columns). The
	// operative capability write is the differs-from-stored rule further
	// down, which is the ONLY thing an operator's checkbox establishes.
	if req.MetricsLocked != nil {
		mapping.MetricsLocked = *req.MetricsLocked
	}
	// A MEASURED-value change stamps provenance; a MetricsLocked-only change (policy,
	// not a measurement) deliberately does NOT. IsMTP/VisionCapable no longer
	// participate here: they are no longer mapping columns conceptually (a
	// capability row carries its OWN provenance -- see
	// manualCapabilityRow below), and metrics_source/metrics_updated_at
	// describe the numeric metrics' provenance, not a capability's.
	// The mask names exactly the metric columns this request supplied, so the
	// store write leaves every other metric column to its probe/benchmark writer
	// rather than round-tripping the loaded (possibly stale) value (issue #65).
	// A present pointer means "the operator supplied this value" -- for a metric
	// that is an authoritative manual entry, unlike the legacy capability
	// booleans where a present pointer only means "the form was submitted".
	metricsMask := routing.MappingMetricsMask{
		GenTokensPerSecond:           req.GenTokensPerSecond != nil,
		PromptTokensPerSecond:        req.PromptTokensPerSecond != nil,
		LoadTimeMS:                   req.LoadTimeMS != nil,
		ContextSize:                  req.ContextSize != nil,
		EnergyWhPerToken:             req.EnergyWhPerToken != nil,
		MaxConcurrency:               req.MaxConcurrency != nil,
		RecommendedConcurrency:       req.RecommendedConcurrency != nil,
		GenTokensPerSecondAtCapacity: req.GenTokensPerSecondAtCapacity != nil,
		AudioRateX:                   audioMask.AudioRateX,
		AudioTTFAMS:                  audioMask.AudioTTFAMS,
		AudioConcurrencyPair:         audioMask.AudioConcurrencyPair,
	}
	if metricsMask.Any() {
		now2 := s.clock().UTC()
		mapping.MetricsSource = "manual"
		mapping.MetricsUpdatedAt = &now2
		if metricsMask.AnyAudio() {
			mapping.AudioMetricsUpdatedAt = &now2
		}
	}
	// The mapping's STORED capability rows, read BEFORE the write so a read
	// failure aborts the whole update instead of letting it proceed on a
	// guess. Two things need them, and they are the two halves of the same
	// guarantee:
	//
	//  1. The differs-from-stored rule below. A client may submit
	//     vision_capable and is_mtp on EVERY save whatever field the operator
	//     actually came to edit -- MappingForm.tsx did exactly that until it
	//     learnt to send only a control the operator moved, and an old cached
	//     bundle or a script still can -- so a non-nil pointer means "the
	//     form was submitted", NOT "the operator changed this". Writing a
	//     manual row on the pointer alone let an unrelated edit (a
	//     context_size fix, say) replace a probe's verdict with a permanent
	//     manual one, and a manual row outranks every probe AND the benchmark
	//     for as long as it stands (manualCapabilityRow). Only a value that
	//     DIFFERS from what is stored is an operator decision, so only that
	//     writes.
	//  2. mappingDTO's Capabilities array and its is_mtp/vision_capable fold,
	//     which that same form seeds from -- so an untouched control
	//     round-trips the truth rather than a stale snapshot.
	//
	// The LEGACY booleans are compared against capabilityVerdictBool, the
	// exact two-state fold such a client was seeded with, NOT the raw
	// three-state verdict: an absent row folds to `false`, so a submitted
	// `false` against no row is an unchanged submission and must stay absent
	// (still probeable), while a submitted `true` against no row is the
	// operator actively checking the box. CapabilityVerdicts is compared
	// against the ROW instead -- see operatorCapabilityWrites for why the two
	// rules are not redundant and must not be collapsed into one.
	storedCaps, err := s.routes.MappingCapabilities(ctx, mapping.ID)
	if err != nil {
		return ModelMappingDTO{}, err
	}
	capsByName := routing.CapabilityRowsByName(storedCaps)
	// The reasoning row the DTO reports when this request leaves it alone,
	// read before the write for the same reason as the capability rows: a
	// failed read aborts instead of seeding the form with a guess.
	var reasoning *MappingReasoningDTO
	if reasoningIntent == nil {
		rs, ok, err := s.routes.MappingReasoning(ctx, mapping.ID)
		if err != nil {
			return ModelMappingDTO{}, err
		}
		reasoning = mappingReasoningDTO(rs, ok)
	}
	capChangedAt := s.clock().UTC()
	capRows := make([]routing.CapabilityRow, 0, 2+len(capIntents))
	if req.VisionCapable != nil && *req.VisionCapable != capabilityVerdictBool(capsByName, routing.CapabilityVision) {
		capRows = append(capRows, manualCapabilityRow(routing.CapabilityVision, *req.VisionCapable, capChangedAt))
	}
	if req.IsMTP != nil && *req.IsMTP != capabilityVerdictBool(capsByName, routing.CapabilityMTP) {
		capRows = append(capRows, manualCapabilityRow(routing.CapabilityMTP, *req.IsMTP, capChangedAt))
	}
	statedRows, resetCaps := operatorCapabilityWrites(capIntents, capsByName, capChangedAt)
	capRows = append(capRows, statedRows...)
	mapping.UpdatedAt = s.clock().UTC()
	if err := s.routes.UpdateMappingEditable(ctx, mapping, metricsMask); err != nil {
		return ModelMappingDTO{}, err
	}
	// The RESET is not best-effort, and the asymmetry with the upsert two
	// blocks below is deliberate rather than an oversight -- state it here,
	// where both behaviours sit side by side, or the next reader "fixes" it.
	//
	// The upsert is swallowed because the mapping update it accompanies has
	// already landed: the request's primary effect is real, and a lost
	// capability row is a lesser harm than a 500 over a save that worked. A
	// delete has no such accompanying effect to salvage -- returning a
	// capability to unknown IS the whole point of the operator's action, so
	// swallowing its failure would report success for nothing at all and the
	// operator would walk away believing a permanent `manual` verdict was
	// relinquished when it still stands.
	//
	// Two deletes in one request are NOT atomic with each other: the store
	// method is per-capability and takes no transaction, so a failure on the
	// second leaves the first applied. That is safe rather than merely
	// tolerated, because deleting is idempotent -- an already-absent row is a
	// benign no-op on every driver -- so the operator's retry of the same
	// request converges instead of compounding.
	if err := s.resetOperatorCapabilities(ctx, mapping.ID, resetCaps); err != nil {
		return ModelMappingDTO{}, err
	}
	// Post-delete truth for the DTO, so the form's next render re-seeds from
	// what the store now holds rather than from the pre-write read. Without
	// this the reset is SELF-UNDOING: the form would re-seed the old verdict
	// and the operator's next unrelated save would re-establish it as a
	// permanent `manual` row, with an ordinary 200 and nothing to notice.
	for _, capability := range resetCaps {
		delete(capsByName, capability)
	}
	// A manual row is rank 3, the top of routing.WritableCapabilityRows'
	// precedence, so it can never be outranked by what is already stored --
	// which is why this writes directly rather than filtering through that
	// helper the way a probe must. The guard on WHETHER to write is the
	// differs-from-stored rule above, not a rank check.
	if s.writeOperatorCapabilities(ctx, mapping.ID, capRows) {
		// Fold what actually landed into what the DTO reports, so the form
		// re-seeds from the new truth and not from the pre-write read.
		for _, row := range capRows {
			capsByName[row.Capability] = row
		}
	}
	// The reasoning write is NOT best-effort, like the capability reset: the
	// operator's choice is the whole effect, so a failure must not answer 200.
	if reasoningIntent != nil {
		if err := s.applyMappingReasoning(ctx, mapping.ID, reasoningIntent); err != nil {
			return ModelMappingDTO{}, err
		}
		if !reasoningIntent.clear {
			reasoning = mappingReasoningDTO(reasoningIntent.setting, true)
		}
	}
	// Best-effort, after the successful store write: renaming a mapping under
	// the server_agent application rewrites its spec's model/upstream_model in
	// the agent's document, and without this the new gateway model name 404s at
	// the agent's router for up to a minute while the old one still routes. See
	// notifyRuntimeChangedForMapping.
	s.notifyRuntimeChangedForMapping(server.ID, app.Type)
	markers := s.mappingFlavorMarkersFor(ctx, app, mapping.ID)
	dto := mappingDTO(mapping, capsByName, markers)
	dto.Reasoning = withBuiltinMappingReasoning(reasoning, markers.DecisionsKind)
	return dto, nil
}

// DeleteMapping removes the mapping.
func (s *Service) DeleteMapping(ctx context.Context, principal auth.Token, mappingID string) error {
	// app and server are captured here, BEFORE the delete: the notification
	// below needs the owning application's type to gate on, and after the row
	// is gone there is nothing left to resolve it from (authorizeMapping walks
	// mapping -> application -> server).
	mapping, app, server, err := s.authorizeMapping(ctx, principal, mappingID)
	if err != nil {
		return err
	}
	// A cluster head's spec cascades with the mapping, and with it the member
	// processes derived into each member server's document.
	var clusterServers []string
	if spec, ok, err := s.routes.RuntimeSpecByMapping(ctx, mapping.ID); err == nil && ok && spec.ClusterEnabled {
		clusterServers = s.clusterServers(ctx, spec.ID)
	}
	if err := s.routes.DeleteMapping(ctx, mapping.ID); err != nil {
		return err
	}
	for _, id := range clusterServers {
		if id != server.ID {
			s.notifyRuntimeChanged(id)
		}
	}
	if len(clusterServers) > 0 {
		s.reconcileRPCPolicies(ctx)
	}
	// Best-effort, after the successful store write: the store cascades the
	// mapping's runtime spec, its GPU rows and its co-residency pairs, so
	// deleting a mapping under the server_agent application removes a whole
	// spec from the agent's document. See notifyRuntimeChangedForMapping.
	s.notifyRuntimeChangedForMapping(server.ID, app.Type)
	return nil
}

// SyncApplicationModels calls the ModelLister for appID's upstream and
// reconciles the application's mappings against it. On any lister/fetch
// error, NO mapping changes are made and ErrApplicationSyncFailed is
// returned.
func (s *Service) SyncApplicationModels(ctx context.Context, principal auth.Token, appID string) (SyncResultDTO, error) {
	app, server, err := s.authorizeApplication(ctx, principal, appID)
	if err != nil {
		return SyncResultDTO{}, err
	}
	return s.reconcileApplicationModels(ctx, server, app)
}

// SyncApplicationModelsForApp reconciles an application's model mappings without
// a principal, for the background app-health probe loop (model_sync mode). The
// caller supplies the already-loaded server + application, so there is no
// re-load and no ownership check — it is a trusted, process-internal path. It
// returns ErrApplicationSyncFailed when the upstream model listing fails (no
// mapping changes in that case), mirroring the authorized SyncApplicationModels.
func (s *Service) SyncApplicationModelsForApp(ctx context.Context, server routing.AIServer, app routing.Application) (SyncResultDTO, error) {
	return s.reconcileApplicationModels(ctx, server, app)
}

// reconcileApplicationModels is the principal-free core shared by the authorized
// SyncApplicationModels and the system-level SyncApplicationModelsForApp: it
// lists the application's upstream models and reconciles the store mappings
// against them (add new, disable vanished). On any lister/fetch error it makes
// NO mapping changes and returns ErrApplicationSyncFailed (fail-closed).
func (s *Service) reconcileApplicationModels(ctx context.Context, server routing.AIServer, app routing.Application) (SyncResultDTO, error) {
	if s.models == nil {
		return SyncResultDTO{}, ErrApplicationSyncFailed
	}
	target := routing.Target{Provider: app.Type, Endpoint: routing.ApplicationEndpoint(server, app)}
	// Attach the app's stored upstream API token to the model-discovery call so an
	// auth-required upstream (model_sync mode OR the manual "Sync models" button) doesn't
	// 401 and drop the server out of routing. Fail-open: a decrypt failure yields an empty
	// token and WithUpstreamAuth no-ops (same tolerance as the gateway/probe paths).
	discoveryToken, _ := capture.OpenSecret(s.cipher, app.APIToken)
	ctx = provider.WithUpstreamAuth(ctx, app.APITokenHeader, discoveryToken)
	upstream, err := s.models.ListModels(ctx, target)
	if err != nil {
		return SyncResultDTO{}, ErrApplicationSyncFailed
	}
	// De-duplicate upstream model ids (preserve first-seen order, drop exact
	// repeats) so a malformed /v1/models or /api/tags response that lists the
	// same model twice does not create two mappings for one upstream model.
	// Model ids are case-sensitive identifiers, so compare by exact string.
	seen := make(map[string]struct{}, len(upstream))
	deduped := make([]string, 0, len(upstream))
	for _, name := range upstream {
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		deduped = append(deduped, name)
	}
	upstream = deduped
	// Best-effort runtime notification for the FOURTH mapping write path (the
	// manual "Sync models" button and the background model_sync probe loop both
	// land here). Registered BEFORE the lock below so LIFO defer order runs it
	// AFTER reconcileMu is released, and deferred rather than tail-placed so a
	// reconcile that fails halfway still announces the writes it DID make --
	// under-notifying is the bug this whole rule exists to prevent. Gated on
	// having written anything at all: Added and Conflicted each mean one
	// CreateMapping, Disabled one UpdateMapping, Unchanged no write. See
	// notifyRuntimeChangedForMapping (including why this notifies even though
	// neither of the two writes this path makes can change the document today).
	var result SyncResultDTO
	defer func() {
		if result.Added+result.Conflicted+result.Disabled > 0 {
			s.notifyRuntimeChangedForMapping(server.ID, app.Type)
		}
	}()
	// Serialize the store-mutating critical section: the per-server gateway-name
	// uniqueness check below (gatewayNameTakenOnServer -> CreateMapping) is a
	// check-then-act with no DB constraint behind it, and the background
	// model_sync loop reconciles many applications concurrently. Without this,
	// two apps on one server serving the same model id would both see the name as
	// free and both create an ACTIVE mapping. ListModels already ran (above),
	// outside the lock, so only the fast local read+write serializes.
	s.reconcileMu.Lock()
	defer s.reconcileMu.Unlock()
	existing, err := s.routes.MappingsByApplication(ctx, app.ID)
	if err != nil {
		return SyncResultDTO{}, err
	}
	existingByAppName := make(map[string]routing.ModelMapping, len(existing))
	for _, mapping := range existing {
		existingByAppName[mapping.AppModelName] = mapping
	}
	upstreamSet := make(map[string]struct{}, len(upstream))
	for _, model := range upstream {
		upstreamSet[model] = struct{}{}
	}

	now := s.clock().UTC()
	for _, model := range upstream {
		if _, ok := existingByAppName[model]; ok {
			result.Unchanged++
			continue
		}
		taken, err := s.gatewayNameTakenOnServer(ctx, server.ID, model, "")
		if err != nil {
			return SyncResultDTO{}, err
		}
		// A discovered upstream model that collides with a model-group name is
		// created disabled (soft) rather than shadowing the group (global
		// uniqueness). Still under s.reconcileMu; ModelGroups is a fast local read.
		if !taken {
			groupTaken, err := s.groupNameExists(ctx, model)
			if err != nil {
				return SyncResultDTO{}, err
			}
			taken = groupTaken
		}
		status := routing.ServerStatusActive
		if taken {
			status = routing.ServerStatusDisabled
			result.Conflicted++
		} else {
			result.Added++
		}
		isMTP := routing.IsMTPModelName(model)
		mapping := routing.ModelMapping{
			ID:               "map_" + compactRandomHex(16),
			ApplicationID:    app.ID,
			GatewayModelName: model,
			AppModelName:     model,
			Status:           status,
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		if err := s.routes.CreateMapping(ctx, mapping); err != nil {
			return SyncResultDTO{}, err
		}
		if isMTP {
			// Same NAME HEURISTIC, same legacy-sourced row CreateMapping
			// writes for it -- see legacyMTPCapabilityRow and its own comment on
			// why the row is display/operator-seed, not a scoring input, now
			// that the scorer's flat MTP bonus is gone. This row is still the
			// ONLY place the heuristic's verdict lands, so without it a mapping
			// discovered here (the manual "Sync models" button and the
			// background model_sync probe loop, i.e. the automatic path most
			// mappings arrive through) would show no "mtp" chip and give the
			// operator nothing to correct. Best-effort: this is a
			// sync/reconcile loop, and a capability-write failure must not fail
			// the reconcile whose primary effect (the mapping itself) already
			// landed.
			s.writeOperatorCapabilities(ctx, mapping.ID, []routing.CapabilityRow{legacyMTPCapabilityRow(now)})
		}
	}
	for _, mapping := range existing {
		if mapping.Status != routing.ServerStatusActive {
			continue
		}
		if _, ok := upstreamSet[mapping.AppModelName]; ok {
			continue
		}
		mapping.Status = routing.ServerStatusDisabled
		mapping.UpdatedAt = now
		// Config-only edit: an empty metric mask leaves every metric column to
		// its probe/benchmark writer, so disabling a mapping whose upstream went
		// away cannot revert a concurrently probed metric (issue #65).
		if err := s.routes.UpdateMappingEditable(ctx, mapping, routing.MappingMetricsMask{}); err != nil {
			return SyncResultDTO{}, err
		}
		result.Disabled++
	}
	return result, nil
}

// authorizeMapping loads the mapping, resolves its owning application and
// server, and authorizes the principal as admin-or-owner of that server. Any
// failure (missing mapping, missing application, missing server, failed
// authorization) collapses to ErrMappingNotFound so the caller never learns
// whether the mapping, its application, or its server exists (no existence
// leak).
func (s *Service) authorizeMapping(ctx context.Context, principal auth.Token, mappingID string) (routing.ModelMapping, routing.Application, routing.AIServer, error) {
	mappingID = strings.TrimSpace(mappingID)
	if mappingID == "" {
		return routing.ModelMapping{}, routing.Application{}, routing.AIServer{}, ErrMappingNotFound
	}
	mapping, err := s.routes.MappingByID(ctx, mappingID)
	if err != nil {
		return routing.ModelMapping{}, routing.Application{}, routing.AIServer{}, ErrMappingNotFound
	}
	app, server, err := s.authorizeApplication(ctx, principal, mapping.ApplicationID)
	if err != nil {
		return routing.ModelMapping{}, routing.Application{}, routing.AIServer{}, ErrMappingNotFound
	}
	return mapping, app, server, nil
}

// gatewayNameTakenOnServer reports whether gatewayName is already used by
// another mapping on serverID (case-insensitive, trimmed), excluding
// excludeMappingID (used when updating a mapping to keep its own name).
func (s *Service) gatewayNameTakenOnServer(ctx context.Context, serverID string, gatewayName string, excludeMappingID string) (bool, error) {
	mappings, err := s.routes.MappingsByServer(ctx, serverID)
	if err != nil {
		return false, err
	}
	target := strings.ToLower(strings.TrimSpace(gatewayName))
	for _, mapping := range mappings {
		if mapping.ID == excludeMappingID {
			continue
		}
		if strings.ToLower(strings.TrimSpace(mapping.GatewayModelName)) == target {
			return true, nil
		}
	}
	return false, nil
}

// manualCapabilityRow builds the OPERATOR's own verdict for one capability:
// source CapabilitySourceManual, which under the shared precedence rule
// (routing.WritableCapabilityRows / capabilitySourceRank) outranks every
// probe AND the vision benchmark, PERMANENTLY, with no separate lock needed --
// that is the whole trade the capability table makes instead of the
// mapping-wide metrics_locked flag the pre-row-table columns would have
// needed to argue their way out of.
//
// That permanence is the operator's guarantee, and it is equally the reason
// CreateMapping/UpdateMapping write one of these only where they can prove
// the operator actually said it: a manual row talks over every probe and the
// benchmark for as long as it stands, so one written by accident costs a
// capability its detection.
//
// Undoing one is a DELETE rather than a third verdict, because there is no
// third verdict to write: unknown is the ABSENCE of a row. The operator
// reaches it through UpdateMappingRequest.CapabilityVerdicts with an empty
// value, which deletes the row (resetOperatorCapabilities); the form's third
// select state is what produces that entry.
func manualCapabilityRow(capability string, capable bool, at time.Time) routing.CapabilityRow {
	verdict := routing.CapabilityNo
	if capable {
		verdict = routing.CapabilityYes
	}
	return routing.CapabilityRow{
		Capability: capability,
		Verdict:    verdict,
		Source:     routing.CapabilitySourceManual,
		CheckedAt:  at,
	}
}

// legacyMTPCapabilityRow builds the "mtp" capability row for a NAME-HEURISTIC
// match (routing.IsMTPModelName): a DISPLAY and OPERATOR-SEED fact now, not a
// scoring input -- the scorer's flat MTP bonus that once read this verdict is
// gone, so a wrong guess here costs a wrong chip in the portal, never a wrong
// route. Source CapabilitySourceLegacy (rank 1), not manual (rank 3), so the
// operator's own three-state control can still overwrite it at any time --
// see CreateMapping's isMTP case for why that asymmetry matters. Migration 78
// recorded the same column-derived guess the same way.
//
// No probe will ever outrank this row at rank 1 instead: llama.cpp's /slots
// exposes a `speculative` bool, but it is true for EVERY drafting technique,
// plain n-gram lookup included, so it says nothing about MTP specifically.
// The one field that actually names the technique, params["speculative.types"]
// containing "draft-mtp", lives under a slot's `params`, which llama.cpp only
// populates after that slot has served a request -- so it reads empty on any
// server idle since boot, the exact moment a fresh mapping needs a verdict.
// (/slots also needs the child's own API key, which this codebase does not
// always hold, and answers 501 when the endpoint is disabled.) There is no
// forward reference to replace this with; the name heuristic is what this
// capability has.
//
// Shared by CreateMapping and reconcileApplicationModels: both apply the
// identical heuristic to a brand-new mapping, so both write the identical row
// through this one builder rather than each re-deriving it.
func legacyMTPCapabilityRow(at time.Time) routing.CapabilityRow {
	return routing.CapabilityRow{
		Capability: routing.CapabilityMTP,
		Verdict:    routing.CapabilityYes,
		Source:     routing.CapabilitySourceLegacy,
		CheckedAt:  at,
	}
}

// capabilityVerdictBool folds one stored capability row's THREE-state verdict
// ("yes" / "no" / no row at all) onto the two-state boolean the mapping form
// binds to: only CapabilityYes is true, so a "no" row and a MISSING row both
// read as false (the same fail-closed reading ModelServerDTO.IsMtp uses).
//
// This is the fold mappingDTO ships beside the rows, and it is why
// UpdateMapping compares a submitted LEGACY boolean against this value rather
// than against the raw verdict: for a client that submits every field on every
// save, "unchanged" is a statement about the value it was seeded with, not
// about the row's three states.
//
// It is therefore NOT the comparison for UpdateMappingRequest.
// CapabilityVerdicts, whose present keys are explicit statements and are
// compared against the stored row -- the only comparison that can tell
// unknown from a verdict of "no" (operatorCapabilityWrites).
func capabilityVerdictBool(byName map[string]routing.CapabilityRow, capability string) bool {
	return byName[capability].Verdict == routing.CapabilityYes
}

// mappingCapabilityDTOs projects a mapping's stored capability rows -- keyed
// by name, the shape mappingDTO is handed -- onto the wire array, sorted by
// capability name so the response is byte-stable across calls (a Go map's
// iteration order is randomised, and MappingCapabilities' own SQL order is
// alphabetical, so this reproduces it rather than inventing a second order).
//
// ALWAYS returns a non-nil slice, even for zero rows: `capabilities` must be
// `[]` on the wire and never `null`, exactly as ModelServerDTO.Capabilities
// promises -- a `null` would make the frontend branch on nil-vs-empty for a
// distinction that does not exist (both mean "nothing determined").
func mappingCapabilityDTOs(byName map[string]routing.CapabilityRow) []ModelServerCapabilityDTO {
	out := make([]ModelServerCapabilityDTO, 0, len(byName))
	for _, row := range byName {
		out = append(out, ModelServerCapabilityDTO{
			Capability: row.Capability,
			Verdict:    row.Verdict,
			Source:     row.Source,
			CheckedAt:  row.CheckedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Capability < out[j].Capability })
	return out
}

// writeOperatorCapabilities persists the capability rows a mapping create or
// update established, in ONE upsert, and reports whether they landed (a
// caller folds them into the DTO it returns only if they did -- the response
// must never claim a verdict the store does not hold).
//
// Best-effort, mirroring every other capability writer in this codebase
// (agent_ingest.go, benchmark_runner.go, app_health.go): called AFTER the
// mapping create/update has already succeeded, so a failure here must not
// fail a request whose primary effect (the mapping itself) already landed --
// it is logged and swallowed.
func (s *Service) writeOperatorCapabilities(ctx context.Context, mappingID string, rows []routing.CapabilityRow) bool {
	if len(rows) == 0 {
		return false
	}
	if err := s.routes.UpsertMappingCapabilities(ctx, mappingID, rows); err != nil {
		slog.Warn("portal: mapping capability write failed", "mapping_id", mappingID, "rows", len(rows), "err", err)
		return false
	}
	return true
}

// capabilityVerdictIntent is one normalized entry of a request's
// CapabilityVerdicts map: a trimmed capability name and the state the caller
// stated for it, where an empty Verdict is "return this capability to
// UNKNOWN" (delete the row) rather than a third verdict to store.
type capabilityVerdictIntent struct {
	Capability string
	Verdict    string
}

// normalizeCapabilityVerdicts validates a CapabilityVerdicts map and returns
// its entries in a DETERMINISTIC order (a Go map iterates randomly, and the
// order decides which capability's store error a multi-entry request surfaces
// first). sentBooleans says which capabilities the same request also states
// through a legacy boolean -- nil on the create path, where a boolean's
// presence cannot be detected at all.
//
// Five rejections, all 400s, and none of them is something the store would
// catch: ValidateCapabilityRow never sees a reset at all, and on the DELETE
// path an unknown name, an unknown mapping id and an empty name are each a
// benign nil on both drivers -- so a blank key or a mistyped verdict would
// otherwise return 200 having done nothing, or having deleted a row nobody
// asked it to.
//
//   - A blank name after trimming is ErrMappingCapabilityNameRequired. Note
//     what is NOT rejected: any NON-empty name is accepted, including one this
//     codebase has no constant for. The vocabulary is open (an upstream may
//     report anything -- Ollama passes manifest-declared names through
//     verbatim), so a name-whitelisting check would leave exactly those rows
//     uncorrectable.
//   - A reservedManualVerdicts PAIR is ErrMappingCapabilityReserved. This is
//     the one narrowing of the bullet above, and it does not contradict it
//     because it is keyed on the (name, verdict) pair rather than the name:
//     the reset ("") is never refused and still reaches the delete below, so a
//     row a pre-reservation build stored can still be cleared -- which is the
//     only reason any name check is admissible here at all.
//   - A value outside "yes"/"no"/"" is ErrMappingCapabilityVerdictInvalid. The
//     value is deliberately NOT trimmed -- see the sentinel's own comment.
//   - A name whose legacy boolean is ALSO non-nil in the same request is
//     ErrMappingCapabilityConflict: the caller is stating two different things
//     about one row, read by two different rules. The portal's form sends only
//     this map (see MappingForm's submit), so this is a client bug rather than
//     a state to reconcile.
//   - TWO keys that name the same capability once trimmed are
//     ErrMappingCapabilityDuplicate, for the same reason and detected the same
//     way: AFTER trimming (so the padded key is caught) and BEFORE anything is
//     mutated (so a rejected request writes nothing at all). Without it the
//     deterministic order this function promises would not reach the store --
//     both intents pass through, they compare equal in the sort below, and the
//     upsert is last-write-wins, so the verdict that lands would follow Go's
//     map iteration order.
func normalizeCapabilityVerdicts(verdicts map[string]string, sentBooleans map[string]bool) ([]capabilityVerdictIntent, error) {
	if len(verdicts) == 0 {
		return nil, nil
	}
	out := make([]capabilityVerdictIntent, 0, len(verdicts))
	seen := make(map[string]struct{}, len(verdicts))
	for name, verdict := range verdicts {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, ErrMappingCapabilityNameRequired
		}
		if verdict != routing.CapabilityYes && verdict != routing.CapabilityNo && verdict != "" {
			return nil, ErrMappingCapabilityVerdictInvalid
		}
		// AFTER the value check, so an invalid verdict on a reserved pair still
		// reports the error that shipped first -- a new refusal must not mask a
		// validation that preceded it. reservedManualVerdict never refuses the
		// empty verdict: a reset has to keep working on these names, or a row an
		// older build allowed would be uncorrectable forever.
		if reservedManualVerdict(name, verdict) || name == routing.CapabilityAnyDecision {
			return nil, ErrMappingCapabilityReserved
		}
		if sentBooleans[name] {
			return nil, ErrMappingCapabilityConflict
		}
		if _, duplicate := seen[name]; duplicate {
			return nil, ErrMappingCapabilityDuplicate
		}
		seen[name] = struct{}{}
		out = append(out, capabilityVerdictIntent{Capability: name, Verdict: verdict})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Capability < out[j].Capability })
	return out, nil
}

// operatorCapabilityWrites turns one request's normalized verdict intents into
// the rows to UPSERT and the capability names to DELETE, given what the store
// currently holds (keyed by name; an absent key is the legitimate "nothing
// determined").
//
// The comparison is against the stored row's RAW VERDICT, not against
// capabilityVerdictBool's two-state fold, and an absent row counts as
// different from both "yes" and "no". That is the whole point of the field: an
// operator moving a control from unknown to "no" states something the fold
// cannot represent, and comparing against the fold made that transition a
// silent no-op that answered 200. Comparing against the row is only safe
// BECAUSE a present key is an explicit statement -- the legacy booleans, which
// a client may submit unconditionally, keep the fold comparison for exactly
// that reason (see UpdateMappingRequest.IsMTP).
//
// An intent equal to what is stored writes nothing at all, so a save made for
// an unrelated reason stays inert even when the form does restate a control.
func operatorCapabilityWrites(intents []capabilityVerdictIntent, stored map[string]routing.CapabilityRow, at time.Time) (rows []routing.CapabilityRow, resets []string) {
	for _, intent := range intents {
		if intent.Verdict == stored[intent.Capability].Verdict {
			continue
		}
		if intent.Verdict == "" {
			resets = append(resets, intent.Capability)
			continue
		}
		rows = append(rows, manualCapabilityRow(intent.Capability, intent.Verdict == routing.CapabilityYes, at))
	}
	return rows, resets
}

// resetOperatorCapabilities deletes one mapping's named capability rows --
// the names UpdateMappingRequest.CapabilityVerdicts stated an empty verdict
// for, and whose row actually exists -- returning each capability to UNKNOWN.
// Unlike writeOperatorCapabilities above it PROPAGATES its error -- see
// UpdateMapping's own comment at the call site for the full argument, and
// for why two deletes in one request need no transaction.
//
// Authorisation is the caller's: every reset reaches here only past
// authorizeMapping, which collapses an unknown mapping, a mapping the
// principal may not see and an unauthorized principal alike to
// ErrMappingNotFound. That is not belt-and-braces -- the store gives this path
// NO existence signal at all (an unknown mapping id, an unknown capability and
// an empty capability are all nil on both drivers), so the helper is the only
// thing standing between a `gatewayUse` token and blanking another server's
// verdicts.
func (s *Service) resetOperatorCapabilities(ctx context.Context, mappingID string, capabilities []string) error {
	for _, capability := range capabilities {
		if err := s.routes.DeleteMappingCapability(ctx, mappingID, capability); err != nil {
			return err
		}
	}
	return nil
}

// mappingDTO projects a mapping onto the wire shape the portal's mapping form
// binds to. caps is that mapping's stored capability rows keyed by capability
// name (routing.CapabilityRowsByName; an empty/nil map is the legitimate
// "nothing determined"). markers is the mapping's ImagesOnly and AudioOnly
// pair, from mappingsFlavorMarkers or mappingFlavorMarkersFor.
//
// Capabilities is what MappingForm.tsx SEEDS its two capability selects
// from: one entry per determined row, and the ABSENCE of an entry is the
// third state. IsMtp/VisionCapable are the two-state fold of the same rows,
// kept for the mapping list's MTP and vision columns (and for the legacy
// request booleans' differs-from-stored comparison in UpdateMapping) -- a
// control seeded from them could never SHOW unknown, let alone return a
// capability to it, because they read a determined "no" and a missing row as
// the same `false`.
//
// Both halves coming from the ROWS is a CORRECTNESS requirement rather than
// tidiness, and it is why the is_mtp/vision_capable columns #49-3 retired
// every automated writer of could not simply be left inert. A form seeded
// from a column nothing writes any more would show a stale `false`; the
// operator's next choice would then differ from a value the store does not
// hold, and the save would report it as their own verdict -- a manual row
// outranking every probe and the vision benchmark for as long as it stands
// (see manualCapabilityRow). Reading the row is what makes the form's seed
// the truth; UpdateMapping's compare-before-write is the other half of the
// same guarantee, and the way back out is an empty verdict in
// UpdateMappingRequest.CapabilityVerdicts.
func mappingDTO(mapping routing.ModelMapping, caps map[string]routing.CapabilityRow, markers mappingFlavorMarkers) ModelMappingDTO {
	return ModelMappingDTO{
		ID:                           mapping.ID,
		ApplicationID:                mapping.ApplicationID,
		GatewayModelName:             mapping.GatewayModelName,
		AppModelName:                 mapping.AppModelName,
		Status:                       mapping.Status,
		GenTokensPerSecond:           mapping.GenTokensPerSecond,
		PromptTokensPerSecond:        mapping.PromptTokensPerSecond,
		LoadTimeMS:                   mapping.LoadTimeMS,
		ContextSize:                  mapping.ContextSize,
		MaxConcurrency:               mapping.MaxConcurrency,
		RecommendedConcurrency:       mapping.RecommendedConcurrency,
		GenTokensPerSecondAtCapacity: mapping.GenTokensPerSecondAtCapacity,
		IsMtp:                        capabilityVerdictBool(caps, routing.CapabilityMTP),
		VisionCapable:                capabilityVerdictBool(caps, routing.CapabilityVision),
		Capabilities:                 mappingCapabilityDTOs(caps),
		EnergyWhPerToken:             mapping.EnergyWhPerToken,
		MetricsLocked:                mapping.MetricsLocked,
		MetricsSource:                mapping.MetricsSource,
		MetricsUpdatedAt:             mapping.MetricsUpdatedAt,
		AudioRateX:                   mapping.AudioRateX,
		AudioTTFAMS:                  mapping.AudioTTFAMS,
		AudioRealtimeConcurrency:     mapping.AudioRealtimeConcurrency,
		AudioConcurrencyLimit:        mapping.AudioConcurrencyLimit,
		AudioMetricsUpdatedAt:        mapping.AudioMetricsUpdatedAt,
		CreatedAt:                    mapping.CreatedAt,
		ImagesOnly:                   markers.ImagesOnly,
		AudioOnly:                    markers.AudioOnly,
		DecisionsOnly:                markers.DecisionsOnly,
		DecisionsRoute:               mappingDecisionsRoute(markers, caps),
		SystemOneRoute:               mappingSystemOneRoute(markers, caps),
	}
}

// mappingDecisionsRoute is ModelMappingDTO.DecisionsRoute: the effective route
// of POST /v1/decisions for a mapping with these effective flavors, mode and
// verdict rows.
func mappingDecisionsRoute(markers mappingFlavorMarkers, caps map[string]routing.CapabilityRow) string {
	return mappingDecisionRoute(markers, caps, markers.DecisionsMode, routing.EffectiveDecisionsRoute)
}

// mappingSystemOneRoute is ModelMappingDTO.SystemOneRoute, mappingDecisionsRoute's
// twin for POST /v1/systemone (routing.EffectiveSystemOneRoute).
func mappingSystemOneRoute(markers mappingFlavorMarkers, caps map[string]routing.CapabilityRow) string {
	return mappingDecisionRoute(markers, caps, markers.SystemOneMode, routing.EffectiveSystemOneRoute)
}

// mappingDecisionRoute is the shared body of the two route fields: "" when the
// effective flavors do not list decisions or the route function finds no
// route, else the route over the decision and decision_openai verdicts.
func mappingDecisionRoute(markers mappingFlavorMarkers, caps map[string]routing.CapabilityRow, mode routing.EndpointMode,
	route func(kind string, mode routing.EndpointMode, decision, decisionOpenAI bool) (routing.EndpointMode, bool),
) string {
	if !markers.DecisionsListed {
		return ""
	}
	r, ok := route(markers.DecisionsKind, mode,
		capabilityVerdictBool(caps, routing.CapabilityDecision),
		capabilityVerdictBool(caps, routing.CapabilityDecisionOpenAI))
	if !ok {
		return ""
	}
	return string(r)
}

// mappingMetrics bundles the eight numeric per-mapping metric values shared by
// validateMappingMetrics and metricValuesPresent below. CreateMapping builds
// one straight from the request; UpdateMapping builds one from its already
// pointer-merged "effective" values. IsMTP/VisionCapable are deliberately NOT
// bundled here (or passed to metricValuesPresent below) any more: they are no
// longer mapping columns conceptually, and a capability's own provenance now
// lives in its model_mapping_capabilities row (Source/CheckedAt), not in
// this mapping's metrics_source/metrics_updated_at -- see
// manualCapabilityRow.
type mappingMetrics struct {
	genTPS, promptTPS                      float64
	loadMS, contextSize                    int
	maxConcurrency, recommendedConcurrency int
	genTPSAtCapacity, energyWhPerToken     float64
}

// maxMappingMetricInt is the largest value an integer metric of a mapping can
// hold: its columns are int4 (integer), so a larger value would fail the write
// on PostgreSQL. It bounds the four integer text metrics and the audio
// real-time concurrency (audio_ttfa_ms is bigint and takes any int64).
const maxMappingMetricInt = math.MaxInt32

// validateMappingMetrics rejects negative metric values (zero = "unknown" is
// allowed) and integer values past their int4 column (maxMappingMetricInt).
func validateMappingMetrics(m mappingMetrics) error {
	if m.genTPS < 0 || m.promptTPS < 0 || m.loadMS < 0 || m.contextSize < 0 || m.maxConcurrency < 0 || m.recommendedConcurrency < 0 || m.genTPSAtCapacity < 0 || m.energyWhPerToken < 0 {
		return ErrMappingMetricInvalid
	}
	if max(m.loadMS, m.contextSize, m.maxConcurrency, m.recommendedConcurrency) > maxMappingMetricInt {
		return ErrMappingMetricInvalid
	}
	return nil
}

// applyAudioMetrics validates the audio metrics req supplies and lays them over
// mapping, and returns the mask of the columns it supplied (only the audio flags
// are set). Every refusal is ErrMappingMetricInvalid -- the code an invalid text
// metric answers -- and leaves mapping untouched:
//
//   - a rate that is not a finite number of 0 or more, or a negative time to first
//     audio: no measurement yields one (0 is "not measured", as for the text metrics);
//   - a count without a limit beside it: the count means nothing without the reason
//     the ramp stopped, so a count alone would read as a measured ceiling no ramp
//     reported;
//   - a limit other than "" or one of the three stop reasons, or one of the three
//     without a count of 0 to maxMappingMetricInt (the int4 column's range) beside
//     it -- a measured 0 is a result, not a blank;
//   - a limit of "" beside a non-zero count. "" sent alone (or with a count of 0)
//     clears the pair: no ramp, count unknown.
func applyAudioMetrics(mapping *routing.ModelMapping, req UpdateMappingRequest) (routing.MappingMetricsMask, error) {
	var mask routing.MappingMetricsMask
	if req.AudioRateX != nil {
		if r := *req.AudioRateX; math.IsNaN(r) || math.IsInf(r, 0) || r < 0 {
			return mask, ErrMappingMetricInvalid
		}
	}
	if req.AudioTTFAMS != nil && *req.AudioTTFAMS < 0 {
		return mask, ErrMappingMetricInvalid
	}
	count, limit, pair, err := audioConcurrencyPair(req.AudioRealtimeConcurrency, req.AudioConcurrencyLimit)
	if err != nil {
		return mask, err
	}
	if req.AudioRateX != nil {
		mapping.AudioRateX, mask.AudioRateX = *req.AudioRateX, true
	}
	if req.AudioTTFAMS != nil {
		mapping.AudioTTFAMS, mask.AudioTTFAMS = *req.AudioTTFAMS, true
	}
	if pair {
		mapping.AudioRealtimeConcurrency, mapping.AudioConcurrencyLimit, mask.AudioConcurrencyPair = count, limit, true
	}
	return mask, nil
}

// audioConcurrencyPair is applyAudioMetrics' rule for the real-time count and its
// limit: the pair to write and true, nothing and false when the request names
// neither, or ErrMappingMetricInvalid (see applyAudioMetrics for the cases).
func audioConcurrencyPair(count *int, limit *string) (int, string, bool, error) {
	if limit == nil {
		if count != nil {
			return 0, "", false, ErrMappingMetricInvalid
		}
		return 0, "", false, nil
	}
	switch *limit {
	case "":
		if count != nil && *count != 0 {
			return 0, "", false, ErrMappingMetricInvalid
		}
		return 0, "", true, nil
	case routing.AudioLimitPerformance, routing.AudioLimitResources, routing.AudioLimitCap:
		if count == nil || *count < 0 || *count > maxMappingMetricInt {
			return 0, "", false, ErrMappingMetricInvalid
		}
		return *count, *limit, true, nil
	}
	return 0, "", false, ErrMappingMetricInvalid
}

// metricValuesPresent reports whether any MEASURED value was supplied (the lock flag
// alone is policy, not a measurement, so it does not stamp provenance).
// IsMTP/VisionCapable no longer participate (see mappingMetrics' own
// doc-comment): a capability toggle alone must not stamp the mapping's
// metrics provenance any more, now that it carries its own (Source/
// CheckedAt on its model_mapping_capabilities row).
func metricValuesPresent(m mappingMetrics) bool {
	return m.genTPS != 0 || m.promptTPS != 0 || m.loadMS != 0 || m.contextSize != 0 || m.maxConcurrency != 0 || m.recommendedConcurrency != 0 || m.genTPSAtCapacity != 0 || m.energyWhPerToken != 0
}

func normalizeMappingStatus(raw string) (string, error) {
	status := strings.TrimSpace(raw)
	if status == "" {
		return routing.ServerStatusActive, nil
	}
	switch status {
	case routing.ServerStatusActive, routing.ServerStatusDisabled:
		return status, nil
	default:
		return "", ErrMappingStatusInvalid
	}
}
