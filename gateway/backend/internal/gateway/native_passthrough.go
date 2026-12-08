// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// jsonContentType is the usage-record ContentType this file's translate-path
// error/mismatch branches stamp below (the actual client body is always JSON
// here, unlike the native-proxy path which forwards the upstream's own
// Content-Type).
const jsonContentType = "application/json"

// Stable error codes (AGENTS.md: dotted lowercase noun.reason; the code string is
// the wire contract) for a coding-agent endpoint the resolved app/spec has
// DISABLED. Written inline like model.not_allowed — not sentinel-mapped.
const (
	codeResponsesEndpointDisabled = "responses.endpoint_disabled"
	codeMessagesEndpointDisabled  = "messages.endpoint_disabled"
	msgEndpointDisabled           = "endpoint disabled for this model"
	// statusEndpointDisabled: "this model does not serve this endpoint here"
	// (absence) — 404, matching the codebase's model-scoped-not-found posture.
	// (Alternative aligned with model.not_allowed: http.StatusForbidden.)
	statusEndpointDisabled = http.StatusNotFound
)

// endpointDisabledError returns the stable code + HTTP status for a disabled
// coding-agent endpoint, per client API flavor.
func endpointDisabledError(apiFlavor string) (string, int) {
	if apiFlavor == "anthropic_messages" {
		return codeMessagesEndpointDisabled, statusEndpointDisabled
	}
	return codeResponsesEndpointDisabled, statusEndpointDisabled
}

// endpointModeFor returns the upstream native path for the given client API flavor
// and the EFFECTIVE EndpointMode the resolved Target carries for it. The Target's
// mode is the resolved runtime spec's value for a server_agent app (resolved before
// dispatch), else the application's — targetFrom (routing/resolver.go) sets it.
// Codex uses the OpenAI Responses API (/v1/responses); Claude Code uses the
// Anthropic Messages API (/v1/messages). A flavor that is neither yields ("", ""),
// which every caller treats as translate.
//
// images (apiFlavorImages) is deliberately absent: there is no per-application
// images mode to read (unlike ResponsesMode/MessagesMode, no EndpointMode field
// exists for it), so there is nothing this function could return for it. That
// is not the same as "falls through and is treated as translate" -- there is
// no translate path for images at all, see images_handler.go -- so images
// never reaches this function; its own upstream path is decided directly in
// upstreamPath, before the mode lookup this function answers. Speech
// (apiFlavorSpeech) is absent for the identical reason.
//
// A passthrough mode on a target whose effective kind is sglang_omni is answered
// as translate (sglangOmniPassthroughAsTranslate), so the relay decision
// (relayPassthroughTarget, and reselectPassthrough through it) and the usage
// row's provider_path (upstreamPath) both see the mode the request is served by.
func endpointModeFor(target routing.Target, apiFlavor string) (string, routing.EndpointMode) {
	path, mode := storedEndpointModeFor(target, apiFlavor)
	return path, sglangOmniPassthroughAsTranslate(target, mode)
}

// isSGLangOmniTarget reports whether target's effective kind (routing.Target.EffectiveKind)
// is sglang_omni: in practice an agent-launched child whose runtime spec type is
// sglang_omni, since no application type is ever that name. Every rule the gateway keeps
// for that upstream -- its media guards, its passthrough rule, its speech stream contract
// and the benchmark's reading of it -- asks this one question, so none of them can come to
// mean a different set of targets than the others.
func isSGLangOmniTarget(target routing.Target) bool {
	return target.EffectiveKind() == string(routing.RuntimeSpecTypeSGLangOmni)
}

// sglangOmniPassthroughAsTranslate returns translate for a passthrough mode on a
// target whose effective kind (routing.Target.EffectiveKind) is sglang_omni, and mode
// unchanged otherwise. A raw /v1/responses or /v1/messages body would reach
// sglang-omni unexamined, and sglang-omni reads a bare image path from the model host,
// fetches any URL and authenticates nothing; served as translate, the request passes
// the media guard (resolveTranslateTarget, mediaURLsRefused) like a chat one. The
// portal's sglang_omni defaults disable both modes, but an Auto-typed spec, a spec
// written through the API and a row stored before the type existed keep the stock
// passthrough, so the rule is the gateway's own (sglang-omni v0.2.0 serves neither
// route either).
func sglangOmniPassthroughAsTranslate(target routing.Target, mode routing.EndpointMode) routing.EndpointMode {
	if mode == routing.EndpointModePassthrough && isSGLangOmniTarget(target) {
		return routing.EndpointModeTranslate
	}
	return mode
}

// storedEndpointModeFor is endpointModeFor before the sglang_omni rule: the path and
// the mode exactly as the Target carries them.
func storedEndpointModeFor(target routing.Target, apiFlavor string) (string, routing.EndpointMode) {
	switch apiFlavor {
	case inference.APIFlavorOpenAIResponses:
		// An OpenAI SUBSCRIPTION target (Milestone 5b) forwards to the ChatGPT
		// backend, whose Responses endpoint is .../backend-api/codex/responses — the
		// Codex CLI's own path, NOT the OpenAI-platform /v1/responses. The Endpoint
		// already carries the .../codex prefix, so the path is the bare /responses.
		// Every other Responses upstream (self-hosted llama.cpp/vLLM, an api_key
		// OpenAI vendor account or app) keeps the standard /v1/responses.
		//
		// The trigger is the explicit Subscription flag plus an OpenAI vendor provider
		// (ProviderVendorOpenAI or the M5c ProviderVendorOpenAISubscription), NOT
		// VendorAccountID: M6a now sets VendorAccountID on api-key OpenAI vendor
		// targets too (for usage attribution), so keying on it here would also route an
		// api-key OpenAI target to the Codex backend -- the exact conflation
		// Target.Subscription removed.
		if target.Subscription && routing.IsOpenAIVendorProvider(target.Provider) {
			return "/responses", target.ResponsesMode
		}
		return "/v1/responses", target.ResponsesMode
	case "anthropic_messages":
		return "/v1/messages", target.MessagesMode
	}
	return "", ""
}

// targetServesFlavor reports whether target's effective APIFlavors (the resolved
// application's, or — for a server_agent mapping — the resolved runtime spec's;
// see targetFrom) includes the request's COARSE api flavor ("openai",
// "anthropic" or "openai_images").
// This is the other half of the effective-served rule the docs promise (§6 /
// ADR-033): "served iff flavor ∈ APIFlavors AND mode != disabled" — endpointModeFor
// only ever reads the mode half. For an ORDINARY app this is a no-op check
// (candidacy already excluded a flavor-less app before dispatch ever saw it — see
// applicationServesEndpoint); for a server_agent app it is what enforces the
// spec's (possibly narrower than the app's) flavor set in full, since
// candidacy deliberately gates that app type on its own coarser, app-level
// flavors only (the spec is the per-model authority, knowable only post-resolve).
// Its two callers are tryProxyNative (the coding-agent endpoints) and
// resolveImagesTarget (the generations and the edits relays). The text
// translate dispatch does not call it: it applies only the narrower
// targetIsImagesOnly and targetIsAudioOnly below.
func targetServesFlavor(target routing.Target, apiFlavor string) bool {
	coarse := routing.NormalizeAPIFlavor(apiFlavor)
	for _, f := range target.APIFlavors {
		if f == coarse {
			return true
		}
	}
	return false
}

// targetIsImagesOnly reports whether target's effective APIFlavors (as for
// targetServesFlavor) are images-only -- see routing.FlavorsAreImagesOnly.
//
// With its speech twin targetIsAudioOnly it is the one spec-flavor check the
// text translate dispatch makes (see resolveTranslateTarget), and the pair is
// deliberately NARROWER than the general effective-served rule
// targetServesFlavor answers (§6 / ADR-033): an agent-managed child whose spec
// keeps a text flavor -- one narrowed to [anthropic] included -- or is stored
// as [] serves /v1/chat/completions, and only a child that can do nothing but
// generate images, or nothing but speech, is refused (an empty list is never
// images-only or audio-only). The model listings apply the same pair: the
// openai row of routing.MappingServesAPIFlavor is candidacy's chat-completions
// predicate plus FlavorsAreImagesOnly and FlavorsAreAudioOnly on the mapping's
// routing.EffectiveFields, whose flavors this target carries, so a mapping is
// listed for chat exactly when candidacy admits it for chat completions and
// this dispatch then accepts it. Holding this path to the general rule would
// refuse chat completions to children those listings offer for chat.
//
// For an ordinary application this never fires: its flavors are its
// candidacy, so an application listing only openai_images is never a
// candidate for a text request in the first place (applicationServesEndpoint).
// Nor for a server_agent mapping without a spec, which resolves to the
// application's flavors candidacy just admitted. Only a runtime spec can
// narrow a text candidate down to images (or speech).
func targetIsImagesOnly(target routing.Target) bool {
	return routing.FlavorsAreImagesOnly(target.APIFlavors)
}

// targetIsAudioOnly is targetIsImagesOnly's speech twin: whether target's
// effective APIFlavors (as for targetServesFlavor) are audio-only -- see
// routing.FlavorsAreAudioOnly. The text translate dispatch refuses such a
// target exactly as it refuses an images-only one (resolveTranslateTarget), and
// the model listings agree (routing.MappingServesAPIFlavor's openai row), for
// the reasons targetIsImagesOnly gives.
func targetIsAudioOnly(target routing.Target) bool {
	return routing.FlavorsAreAudioOnly(target.APIFlavors)
}

// targetIsDecisionsOnly is targetIsAudioOnly's decision twin: whether target's
// effective APIFlavors are decisions-only -- see routing.FlavorsAreDecisionsOnly.
// The text translate dispatch refuses such a target like an images-only or
// audio-only one (resolveTranslateTarget), and the model listings agree
// (routing.MappingServesAPIFlavor's openai row).
func targetIsDecisionsOnly(target routing.Target) bool {
	return routing.FlavorsAreDecisionsOnly(target.APIFlavors)
}

// upstreamPath returns the endpoint PATH the gateway calls on the upstream for a
// RESOLVED target + client API flavor: the native passthrough path when the
// effective mode for that flavor is passthrough, otherwise the built-in
// translation's chat-completions path (per provider — ollama speaks /api/chat, the
// native Anthropic vendor client speaks /v1/messages, all OpenAI-compatible
// providers speak {prefix}/chat/completions, the prefix being
// Target.OpenAIPathPrefixOrDefault -- "/v1" unless a vendor preset configures
// another). It returns "" for an
// unresolved target (e.g. a resolve failure, where no upstream was called). This
// mirrors the paths hardcoded in the provider clients (openai_compatible.go,
// ollama.go, anthropic_messages.go) and in proxyNative, kept here in one gateway-visible place so the
// persisted usage row + the live ActiveRequest agree on the value.
//
// endpoint is the client endpoint the request arrived on, and it matters for
// exactly two flavors. openai_images covers two endpoints, generations and edits,
// so for that flavor the endpoint -- not the flavor -- picks the upstream path
// (endpointImagesEdit -> /v1/images/edits, anything else -> generations).
// openai_audio covers several endpoints as well, speech and the two
// transcriptions, and again the endpoint picks the path (endpointTranscription ->
// /v1/audio/transcriptions, endpointTranscriptionDetails ->
// /v1/audio/transcriptions/details, anything else -> /v1/audio/speech). For every other
// flavor it is ignored, which is why the translate handlers (which can never
// serve images or audio, and do not know which of the three text endpoints they
// were reached from) pass endpointChat as a placeholder that cannot change the
// answer.
//
// KNOWN LIMIT (cosmetic, diagnostic field only): a translate handler derives the
// value from its own (re-)resolved target. If, on the same request, routing flips
// to a passthrough-mode application between tryProxyNative's resolve and the
// handler's resolve (the documented idempotent double-resolve — requires two
// applications for one model with different endpoint modes), this reports the
// native path while the provider actually called the translate path. Not
// client-reachable in practice and only mislabels one column.
func upstreamPath(target routing.Target, apiFlavor string, endpoint sessionEndpoint) string {
	if target.Provider == "" {
		return ""
	}
	// images has no EndpointMode to look up (see endpointModeFor's doc comment)
	// and no translate fallback either, so it is answered here, before the
	// mode lookup and the provider fallbacks below apply -- both of which
	// are chat/responses/messages concerns that do not exist for images.
	if apiFlavor == apiFlavorImages {
		if endpoint == endpointImagesEdit {
			return "/v1/images/edits"
		}
		return "/v1/images/generations"
	}
	// transcription is answered here for the same reason as images and speech
	// (no EndpointMode to look up, no translate fallback, none of the provider
	// fallbacks below applies), and it MUST be answered before the speech
	// branch: it shares the openai_audio flavor with speech, so the flavor
	// cannot tell the two upstream paths apart and the endpoint has to. The
	// one-shot diarized transcription (the details endpoint) shares that flavor
	// too, and is told from the plain transcription by the endpoint alone.
	if endpoint == endpointTranscriptionDetails {
		return "/v1/audio/transcriptions/details"
	}
	// A realtime session shares the openai_audio flavor too and is told apart by its
	// endpoint alone. Its row names the endpoint the agent relays it to, the child's
	// /v1/realtime (the agent route it is dialed at is the active request's path).
	if endpoint == endpointRealtime {
		return realtimeUsagePath
	}
	if endpoint == endpointTranscription {
		return "/v1/audio/transcriptions"
	}
	// speech is answered here for the same reason: no EndpointMode to look up,
	// no translate fallback, and none of the provider fallbacks below applies.
	if apiFlavor == apiFlavorSpeech {
		return "/v1/audio/speech"
	}
	// System One has a mode, but not one endpointModeFor reads: like OpenAI
	// Decisions below, the handler resolves the effective systemone mode to its
	// concrete route after the target is chosen and stores it on its copy of the
	// target (ADR-100). Translate calls the upstream's OpenAI /v1/decisions, any
	// other route its own /v1/systemone; none of the provider fallbacks below
	// applies (they would answer {prefix}/chat/completions).
	// An emulated decision request (#380) is one buffered chat call, whichever
	// decision endpoint it arrived on: the path is the one the provider client's
	// chat call posts to (chatProviderPath: /responses on the ChatGPT backend,
	// /api/chat on Ollama, {prefix}/chat/completions on an OpenAI-compatible
	// server), never a decision path.
	if target.DecisionEmulated && (apiFlavor == apiFlavorSystemOne || apiFlavor == apiFlavorOpenAIDecisions) {
		return chatProviderPath(target)
	}
	if apiFlavor == apiFlavorSystemOne {
		if target.SystemOneMode == routing.EndpointModeTranslate {
			return "/v1/decisions"
		}
		return "/v1/systemone"
	}
	// OpenAI Decisions has a mode, but not one endpointModeFor reads: the
	// handler resolves the effective decisions mode to its concrete route after
	// the target is chosen and stores it on its copy of the target (ADR-098), so
	// DecisionsMode here is translate or passthrough. Translate calls the
	// upstream's System One endpoint, passthrough its own /v1/decisions; the
	// usage row's provider_path is what records the route taken.
	if apiFlavor == apiFlavorOpenAIDecisions {
		if target.DecisionsMode == routing.EndpointModeTranslate {
			return "/v1/systemone"
		}
		return "/v1/decisions"
	}
	if p, mode := endpointModeFor(target, apiFlavor); mode == routing.EndpointModePassthrough {
		return p
	}
	return chatProviderPath(target)
}

// chatProviderPath is the path the target's provider client posts a translated
// (buffered or streamed) chat call to: upstreamPath's fallback for the text
// flavors and the emulated decision route's path.
func chatProviderPath(target routing.Target) string {
	switch target.Provider {
	case routing.ProviderOllama:
		return "/api/chat"
	case routing.ProviderVendorAnthropic:
		return "/v1/messages"
	case routing.ProviderVendorOpenAISubscription:
		// The OpenAI subscription translate path (chat -> Responses) POSTs to the
		// ChatGPT backend's bare /responses, not /v1/chat/completions (the backend has
		// no chat-completions surface) -- provider.OpenAIResponsesClient's path. This
		// keeps the usage label consistent with endpointModeFor's passthrough answer.
		return "/responses"
	case routing.ProviderVendorGemini:
		// The native Gemini client POSTs to a per-model :generateContent (or
		// :streamGenerateContent) URL; this function takes no model or stream
		// argument, so the usage-row label is a fixed cosmetic string.
		return "/v1beta/models/*:generateContent"
	}
	return target.OpenAIPathPrefixOrDefault() + "/chat/completions"
}

// effectiveProviderModel is the model name actually sent to the upstream AI-server
// application: the per-model provider override (target.ProviderModel) when set,
// else the requested model passed through unchanged. It mirrors the provider
// layer's providerModel() (translate path) and rewriteModelField()'s fallback
// (native passthrough), so the provider_model shown in Activity always reflects
// what the application received — never blank.
func effectiveProviderModel(target routing.Target, requested string) string {
	if target.ProviderModel != "" {
		return target.ProviderModel
	}
	return requested
}

// sniffRoutingModel tolerantly extracts the routing model (+ stream flag) from
// a raw request body via a minimal untyped probe, BEFORE any flavor-specific
// (compat) parse. This is what lets the admission gate (inferencePreflight)
// run ahead of tryProxyNative even for a rich Codex/Claude Code body that the
// lossy compat parser would reject outright.
//
// Tolerant: a malformed body (or one whose "model" field doesn't survive this
// probe, e.g. a JSON type mismatch) yields an empty model. The caller must
// treat that as "the gate cannot run yet" — never call inferencePreflight or
// resolveModelOverride with it — and fall straight through to the real,
// flavor-specific parse for a proper request-error response; see the callers
// in inference_handlers.go for exactly how that bail is structured.
func sniffRoutingModel(raw []byte) (model string, stream bool) {
	var probe struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	_ = json.Unmarshal(raw, &probe)
	return strings.TrimSpace(probe.Model), probe.Stream
}

// tryProxyNative decides whether to handle the request via native passthrough,
// given a preflight the caller already computed for this request (see
// inferencePreflight — override resolution, server-override re-authorization,
// the model allowlist, admission, and session extraction all ran EXACTLY ONCE
// there, before this was ever called; tryProxyNative no longer runs any of its
// own copy of that gate). It resolves the target from pf.Req and — only if the
// resolved application has the matching native flag — proxies the raw body to
// the upstream and returns true. On any resolve failure or a non-native
// application it returns false, leaving the caller's existing translate path
// to handle (and properly error-record) the request, reusing the SAME pf
// rather than re-running the gate a second time.
//
// apiFlavor and endpoint are two different axes the caller already knows and
// this function must not blur: apiFlavor drives target-flavor/mode lookups
// (endpointModeFor, targetServesFlavor), while endpoint is the
// session-extraction discriminator forwarded to proxyNative unchanged. They
// used to coincide (proxyNative derived one from the other), but a flavor
// does not identify an endpoint: "openai_responses" and
// "openai_chat_completions" both normalize to the coarse "openai", so no
// derivation from the flavor can tell every endpoint apart. Passing endpoint
// through explicitly is the smaller change against threading a new inference
// chain into proxyNative.
func (s *Server) tryProxyNative(w http.ResponseWriter, r *http.Request, token *auth.Token, raw []byte, apiFlavor string, endpoint sessionEndpoint, pf preflight) bool {
	start := time.Now()
	pr := passthroughRequest{token: token, raw: raw, apiFlavor: apiFlavor, endpoint: endpoint, pf: pf}
	req := pf.Req
	model := req.Model
	// The native decision must be made BEFORE the lossy compat parse (which would
	// reject rich Codex/Claude bodies), so it resolves here. When the app is NOT
	// native, the caller's translate path resolves once more — an extra, idempotent
	// resolve on the /v1/responses + /v1/messages non-native path only (chat
	// completions is untouched). We accept that over threading a pre-resolved target
	// through the battle-tested complete/completeStream* functions.
	//
	// token is the caller's own snapshot (a pointer), so resolveTarget's
	// last-used-model refresh on this first resolve lands on the handler's token;
	// the translate path then copies that refreshed value and its second resolve
	// suppresses the redundant marker write (issue #96). Only the marker write is
	// deduped this way — the resolve itself still runs twice, as documented above.
	target, err := s.resolveTarget(r.Context(), token, req)
	if err != nil {
		// A vendor cost limit refusal is terminal too: the translate path would
		// resolve and refuse again. It is answered here, in the request's flavor,
		// and records no usage row.
		if writeVendorCostRefusal(w, *token, apiFlavor, err) {
			return true
		}
		// An admission-queue rejection (CP4: timeout or full) is TERMINAL for the request —
		// surface the 503 here rather than returning false, otherwise the translate path
		// would re-resolve and WAIT on the queue a second time (up to 2x the timeout). We
		// record it exactly like the translate error path so the usage row + capture are
		// consistent. Mark the request handled (true).
		if errors.Is(err, routing.ErrAdmissionQueueTimeout) || errors.Is(err, routing.ErrAdmissionQueueFull) {
			slog.Warn("native passthrough admission rejected", "path", r.URL.Path, "api_flavor", apiFlavor, "model", model, "code", completionErrorCode(err), "status", completionHTTPStatus(err))
			s.failPassthrough(w, r, pr, start, routing.Target{}, err)
			return true
		}
		// Routing failed (no route for the model, or the application is currently
		// unreachable). Passthrough can't apply; the translate path will re-resolve
		// and record the proper error (or, for a rich Codex/Claude body, fail at
		// parse). Surface WHY here so the cause is visible in the portal Logs view.
		slog.Debug("native passthrough not applied: routing failed", "path", r.URL.Path, "api_flavor", apiFlavor, "model", model, "err", err)
		return false
	}
	return s.relayPassthroughTarget(w, r, pr, target, start)
}

// passthroughRequest is one /v1/responses or /v1/messages request tryProxyNative handles:
// the caller's token snapshot, the client's raw body, the request's flavor and session
// endpoint (tryProxyNative says why those are two), and its preflight.
type passthroughRequest struct {
	token     *auth.Token
	raw       []byte
	apiFlavor string
	endpoint  sessionEndpoint
	pf        preflight
}

// passthroughModeFor is the upstream path and the mode in which relayPassthroughTarget
// serves apiFlavor's endpoint on target (failoverPassthrough asks it too).
//
// The effective-served rule is a CONJUNCT (§6 / ADR-033): flavor ∈ APIFlavors
// AND mode != disabled. endpointModeFor only ever answers the mode half;
// for a coding-agent endpoint (path != "") whose coarse flavor the resolved
// target no longer serves, treat it as disabled here — the one place a
// server_agent app's per-model spec flavor is enforceable for these two
// endpoints (candidacy only checked the app-level flavor; see
// targetServesFlavor). It runs BEFORE the mode decides anything, so it holds
// a translate-mode endpoint to the full rule too -- but only for the target
// it judged: a request it finds lacking its flavor never reaches the
// translate dispatch. What does reach that dispatch unjudged (a body whose
// model the routing probe could not read, a request whose resolve failed in
// tryProxyNative, and every translate-path re-resolve) is checked there only by
// targetIsImagesOnly and targetIsAudioOnly (resolveTranslateTarget), with
// neither this flavor check nor the mode read. A no-op for an ordinary app, whose flavor-less
// state already excluded it at candidacy.
func passthroughModeFor(target routing.Target, apiFlavor string) (string, routing.EndpointMode) {
	path, mode := endpointModeFor(target, apiFlavor)
	if path != "" && mode != routing.EndpointModeDisabled && !targetServesFlavor(target, apiFlavor) {
		mode = routing.EndpointModeDisabled
	}
	return path, mode
}

// relayPassthroughTarget is tryProxyNative past its resolve: it relays pr's request to
// target, already resolved, when target passes this endpoint through, refuses it when
// the endpoint is disabled there, and returns false -- having written nothing -- when
// target serves the endpoint by translate.
func (s *Server) relayPassthroughTarget(w http.ResponseWriter, r *http.Request, pr passthroughRequest, target routing.Target, start time.Time) bool {
	token, raw, apiFlavor := pr.token, pr.raw, pr.apiFlavor
	req := pr.pf.Req
	model := req.Model
	path, mode := passthroughModeFor(target, apiFlavor)
	switch mode {
	case routing.EndpointModePassthrough:
		// The raw body reaches the upstream unexamined, so a strata target's image
		// references are checked here (the translate path's guard never runs).
		if isStrataTarget(target) && strataPassthroughMediaRefused(raw) {
			slog.Warn("native passthrough rejected: image reference this target would resolve on the model host",
				"path", r.URL.Path, "api_flavor", apiFlavor, "model", model,
				"server", s.serverName(target.ServerID), "route_id", target.RouteID)
			s.failPassthrough(w, r, pr, start, target, errMediaPathUnsupported)
			return true
		}
		s.proxyNative(w, r, nativeRelay{
			token:    *token,
			target:   target,
			path:     path,
			raw:      raw,
			pfReq:    req,
			endpoint: pr.endpoint,
			reselect: func(lost routing.Target, gone error) {
				s.reselectPassthrough(w, r, pr, lost, gone)
			},
			vendorFailover: func(lost routing.Target, h http.Header, retryAfter time.Duration, release func()) bool {
				return s.failoverPassthrough(w, r, pr, lost, h, retryAfter, release)
			},
		})
		return true
	case routing.EndpointModeDisabled:
		// The resolved application (or, for a server_agent app, the resolved runtime
		// spec whose effective mode targetFrom surfaced onto the Target) has this
		// coding-agent endpoint turned OFF. For an ordinary app, candidate
		// eligibility already excluded it; for a server_agent app the per-model
		// disabled state is only knowable HERE, after model resolution — so this is
		// the one place that rejects it, with a stable error code + 4xx, and WITHOUT
		// falling through to the (lossy) translate path. Recorded as a failed usage
		// event against the resolved target so the rejection is visible in
		// Activity/Logs, mirroring the admission-timeout terminal branch above.
		id := nextRequestID()
		capturing := s.capturingEnabled(*token)
		code, status := endpointDisabledError(apiFlavor)
		slog.Debug("native passthrough rejected: endpoint disabled",
			"path", r.URL.Path, "api_flavor", apiFlavor, "model", model,
			"server", s.serverName(target.ServerID), "code", code, "status", status)
		body := writeJSONCaptured(w, status, apierror.Response(code, msgEndpointDisabled, ""))
		s.recordUsage(start, *token, req, target, provider.Response{}, code, "error", usageMeta{ReqPath: r.URL.Path, HTTPStatus: status, ContentType: jsonContentType}, id, buildCaptureInput(capturing, token.UserID, token.Secret, r, raw, w.Header(), body, status, apiFlavor), nil)
		return true
	default:
		// translate (or an unpopulated "" mode — treated as translate, the safe
		// fall-back; or a passthrough mode on an sglang_omni target, which
		// endpointModeFor answers as translate): hand off to the compat translate path
		// exactly as a non-native app did before. The rich-body reject happens at that
		// path's parse.
		slog.Debug("native passthrough not applied: endpoint mode is translate",
			"path", r.URL.Path, "api_flavor", apiFlavor, "model", model,
			"server", s.serverName(target.ServerID), "mode", string(mode),
			"responses_mode", string(target.ResponsesMode), "messages_mode", string(target.MessagesMode))
		return false
	}
}

// reselectPassthrough moves a /v1/responses or /v1/messages passthrough whose instance
// lost was refused as gone (gone, the refusal as an error) to another instance: it
// resolves pr's request again with lost excluded and relays it there
// (relayPassthroughTarget), and always answers. A re-resolve that routing refuses -- no
// host left, a full or timed-out queue -- is answered with that routing error. A
// re-selected instance that serves this endpoint by translate (another mapping of the
// model, or a spec switched meanwhile) cannot take a relay that has already chosen to
// pass the client's body through, and the translate path's lossy parse may refuse a
// body this one accepted, so the request is answered with gone's own gateway error
// (provider.unavailable) -- never with the agent's envelope, whose runtime.* code is the
// agent's internals.
func (s *Server) reselectPassthrough(w http.ResponseWriter, r *http.Request, pr passthroughRequest, lost routing.Target, gone error) {
	start := time.Now()
	again := pr
	again.pf.Req = withLostInstance(pr.pf.Req, lost)
	target, err := s.resolveTarget(r.Context(), again.token, again.pf.Req)
	if err != nil {
		slog.Warn("native passthrough: the routed instance is gone and re-selection failed", "path", r.URL.Path, "api_flavor", again.apiFlavor, "model", again.pf.Req.Model, "instance", lost.InstanceKey, "code", completionErrorCode(err), "err", err)
		s.failPassthrough(w, r, again, start, routing.Target{}, err)
		return
	}
	if s.relayPassthroughTarget(w, r, again, target, start) {
		return
	}
	slog.Warn("native passthrough: the routed instance is gone and the instance re-selected serves this endpoint by translate only", "path", r.URL.Path, "api_flavor", again.apiFlavor, "model", again.pf.Req.Model, "lost", lost.InstanceKey, "instance", target.InstanceKey)
	s.failPassthrough(w, r, again, start, lost, gone)
}

// failoverPassthrough is the vendorFailover hook of a /v1/responses or /v1/messages
// passthrough: lost, a vendor group member, answered pr's request with a limit (h its
// headers, retryAfter its Retry-After). It fails the request over (vendorGroupFailover,
// resolving like tryProxyNative) and, when another member of the group takes it and
// passes this endpoint through as lost did, ends the refused attempt (release) and
// relays the request there through relayPassthroughTarget, reporting true. A member
// that would serve the endpoint by translate cannot take a relay that has already
// chosen to pass the client's body through, so it is no failover either: on false
// nothing was written and the caller relays lost's refusal.
func (s *Server) failoverPassthrough(w http.ResponseWriter, r *http.Request, pr passthroughRequest, lost routing.Target, h http.Header, retryAfter time.Duration, release func()) bool {
	resolve := func(token *auth.Token, req inference.Request) (routing.Target, error) {
		return s.resolveTarget(r.Context(), token, req)
	}
	next, target, ok := s.vendorGroupFailover(r.Context(), pr.token, pr.pf.Req, lost, h, retryAfter, resolve)
	if !ok {
		return false
	}
	if _, mode := passthroughModeFor(target, pr.apiFlavor); mode != routing.EndpointModePassthrough {
		slog.Warn("native passthrough: the vendor group member failed over to does not pass this endpoint through; relaying the limit answer", "path", r.URL.Path, "api_flavor", pr.apiFlavor, "model", pr.pf.Req.Model, "group", lost.VendorGroupID, "lost", lost.VendorAccountID, "account", target.VendorAccountID, "mode", string(mode))
		return false
	}
	release()
	again := pr
	again.pf.Req = next
	return s.relayPassthroughTarget(w, r, again, target, time.Now())
}

// failPassthrough answers a /v1/responses or /v1/messages request that ends before any
// relay -- an admission refusal, or a re-selection off a gone instance that found
// nothing it can relay to -- with the gateway's error for err, and records its usage row
// against target (routing.Target{} when routing resolved none). A vendor cost limit
// refusal is answered in the request's flavor and records no row.
func (s *Server) failPassthrough(w http.ResponseWriter, r *http.Request, pr passthroughRequest, start time.Time, target routing.Target, err error) {
	token, req, raw, apiFlavor := *pr.token, pr.pf.Req, pr.raw, pr.apiFlavor
	if writeVendorCostRefusal(w, token, apiFlavor, err) {
		return
	}
	id := nextRequestID()
	capturing := s.capturingEnabled(token)
	body := writeCompletionErrorCaptured(w, err)
	s.recordUsage(start, token, req, target, provider.Response{}, completionErrorCode(err), "error", usageMeta{ReqPath: r.URL.Path, HTTPStatus: completionHTTPStatus(err), ContentType: jsonContentType}, id, buildCaptureInput(capturing, token.UserID, token.Secret, r, raw, w.Header(), body, completionHTTPStatus(err), apiFlavor), nil)
}

// proxyNative forwards the raw client body to the upstream's native endpoint and
// streams the raw response back byte-for-byte, so protocol-specific content (Codex
// tool calls, reasoning items, Claude Code content blocks) is preserved exactly. It
// mirrors completeStream's idle-watchdog / write-deadline / capture / usage-record
// machinery. Exactly three body edits are possible HERE, all value-lossless and
// all described at the body-building step below: the `model` field is rewritten
// to the upstream's mapped name; -- only where the operator switched it on for
// a capable upstream -- llama.cpp's `timings_per_token` is added; and -- only
// on a chat_template_kwargs-capable target -- the client's reasoning effort
// fields are replaced by the level mapped onto the routed mapping's levels, in
// `chat_template_kwargs`. Every other field reaches the upstream as the client
// wrote it. One more edit can happen
// below this layer, in the provider client rather than here: an Anthropic
// subscription target (Masquerade == claude_code) has the Claude-Code system
// block injected by AnthropicClient.ProxyNative (also value-lossless, idempotent);
// an api-key target's body is never touched.
//
// Everything the caller decides about the relay arrives in rel; see
// nativeRelay below for what each of its fields is and why it cannot be
// derived here.
func (s *Server) proxyNative(w http.ResponseWriter, r *http.Request, rel nativeRelay) {
	start := time.Now()
	id := nextRequestID()
	capturing := s.capturingEnabled(rel.token)
	// SessionID mirrors the translate path so usage/activity rows carry it for
	// native-passthrough traffic too (it's also what keyed the routing affinity).
	si := extractClientSession(r.Header, rel.raw, rel.endpoint)
	req := inference.Request{
		Model:           rel.pfReq.Model,
		RequestedModel:  rel.pfReq.RequestedModel,
		APIFlavor:       rel.pfReq.APIFlavor,
		Stream:          rel.pfReq.Stream,
		SessionID:       si.ExplicitHeader,
		ClientSessionID: si.ClientSession,
		SessionSource:   si.Source,
		AgentID:         si.AgentID,
	}
	serverName := s.serverName(rel.target.ServerID)
	// The request's identity, assembled once so the helpers that finish it (and
	// record its usage row) take one value rather than repeating this list --
	// see nativeExchange.
	ex := nativeExchange{
		token:      rel.token,
		req:        req,
		target:     rel.target,
		raw:        rel.raw,
		endpoint:   rel.endpoint,
		serverName: serverName,
		start:      start,
		id:         id,
		capturing:  capturing,
	}

	proxyClient, ok := s.Provider.(provider.NativeProxyClient)
	if !ok {
		body := writeJSONCaptured(w, http.StatusBadGateway, apierror.Response("provider.unavailable", "native passthrough not supported", ""))
		// BillingUnit is read from pfReq.APIFlavor via billingUnitFor
		// (images_handler.go): this branch is shared by every native-
		// passthrough flavor, so the images unit must come from the CALLER's
		// own endpoint identity here too, not only in images_handler.go's own
		// two call sites.
		s.recordUsage(start, rel.token, req, rel.target, provider.Response{}, "provider.unavailable", "error", usageMeta{ReqPath: r.URL.Path, HTTPStatus: http.StatusBadGateway, ContentType: jsonContentType, BillingUnit: billingUnitFor(rel.pfReq.APIFlavor), Endpoint: rel.endpoint}, id, buildCaptureInput(capturing, rel.token.UserID, rel.token.Secret, r, rel.raw, w.Header(), body, http.StatusBadGateway, rel.pfReq.APIFlavor), nil)
		return
	}

	// The only edits ever made to a relayed body. Passthrough still means
	// the client's bytes reach the upstream as the client wrote them, apart
	// from the mapped model name, -- under the operator's opt-in below --
	// llama.cpp's `timings_per_token`, -- on a chat-template target, third
	// below -- the client's effort mapped into `chat_template_kwargs`,
	// and the removal of replayed reasoning the target cannot read (the
	// provider-switch edit, last). The first two are described here; the other
	// two have their own paragraphs after them.
	//
	// That flag is what makes llama.cpp attach a top-level `timings` object to
	// PARTIAL frames, and such an object is the only thing that can put a live
	// tokens/sec figure on an /v1/responses passthrough row while generation is
	// still running. That its Responses implementation does attach one is
	// MEASURED rather than carried over from its chat streams: one flagged
	// 48-frame stream carried `timings` on 39 of its frames while the same
	// prompt replayed WITHOUT the flag carried exactly one, the terminal
	// `response.completed` (usageScanner's doc comment in
	// passthrough_usage_scan.go records the measurement and its scope caveat).
	// Note "while still running": that terminal frame carries its own `timings`
	// with or without the flag, so a rate does arrive at the END regardless --
	// the flag buys the mid-stream figure and nothing else (see the per-flavor
	// table under "Native passthrough is on this panel too" in
	// docs/architecture/cross-cutting/telemetry-usage-observability.md §8.4.3).
	//
	// Adding it is not the silent rewriting of a client request that this path
	// refuses to do, because every part of it is the operator's own decision and
	// none of it overrides the client's. wantsResponsesLiveTimings requires the
	// per-endpoint opt-in, a llama.cpp upstream, the Responses flavor and a
	// streaming request, and lets a recorded live-progress rejection veto the
	// lot; injectTimingsPerToken then tests for the key's PRESENCE rather than
	// its value, so a client that sent `timings_per_token: false` keeps it --
	// llama.cpp treats an explicit false exactly as it treats an absent key.
	// What the client does pay is fields it did not ask for on frames it has to
	// parse, and that cost is measured rather than guessed: in a separate
	// flagged/unflagged pair of the same prompt, both terminating at the same
	// `output_tokens`, the flagged run carried 2.49x the wire bytes -- the pair
	// is recorded in §8.4.3 of
	// docs/architecture/cross-cutting/telemetry-usage-observability.md. The
	// operator accepted that by switching this on, which is the whole reason
	// this is an operator's switch and not a default. No retry accompanies the
	// injection: the endpoint was measured accepting unknown top-level keys, so
	// a retry's trigger could not be exercised against any upstream this
	// repository can point at (issue #81).
	//
	// The payload capture keeps recording the CLIENT's bytes, so the debug line
	// below is where an operator debugging a 400 learns that the gateway added
	// a key at all.
	//
	// All three edits are JSON edits. A relay that carries a distinct upstream
	// body or a non-JSON content type (the multipart image edit; see
	// nativeRelay) is handed to the upstream exactly as its caller built it:
	// rewriteModelField reads a JSON object, and the caller that chose a
	// multipart body has already decided what the upstream sees as the model.
	relayContentType := rel.contentType
	if relayContentType == "" {
		relayContentType = jsonContentType
	}
	upstreamBody := rel.raw
	if rel.upstreamBody != nil {
		upstreamBody = rel.upstreamBody
	}
	if relayContentType == jsonContentType {
		upstreamBody = rewriteModelField(upstreamBody, rel.target.ProviderModel)
	}

	// The operator's opt-in, applied as the SECOND of the three edits and as a
	// separate one rather than folded into the rewrite above. rewriteModelField
	// returns the client's own slice unchanged from three no-op branches, and
	// one of them -- a provider model that already equals the body's model --
	// is an ordinary configuration the portal's application auto-sync
	// produces, so an injection placed inside that helper would silently never
	// fire for those mappings.
	//
	// The argument order matters: the injection runs over the REWRITTEN body,
	// so a request that needs both edits gets both (the third edit, below, runs
	// over their output in the same way). Every one of the three helpers returns
	// a fresh slice when it changes anything and the original otherwise, so `raw`
	// -- still read further down to build the payload capture, and handed to the
	// HTTP transport as `upstreamBody` while the request is in flight -- is
	// never written to.
	//
	// injectedLiveTimings is false for a request the gate refused AND for one
	// whose client already sent the key -- two different reasons for a panel
	// cell that stays blank with the switch on, which is why it is recorded
	// from the helper's own answer rather than inferred from the gate.
	//
	// The memo check is the SIXTH condition and lives here, not in the
	// predicate: the predicate answers what the operator's configuration
	// permits and stays pure so its table test covers the whole of that, while
	// liveProgressRejectedFor answers what this process has already observed.
	// Same construction as internal/provider's own guard,
	// `wantsLiveProgress(target) && !c.liveProgress.rejects(target.RouteID)`.
	injectedLiveTimings := false
	if relayContentType == jsonContentType && wantsResponsesLiveTimings(rel.target, rel.pfReq.APIFlavor, rel.pfReq.Stream) && !liveProgressRejectedFor(s.Provider, rel.target) {
		upstreamBody, injectedLiveTimings = injectTimingsPerToken(upstreamBody)
	}

	// The THIRD edit: the reasoning effort, rewritten onto the routed mapping's
	// levels for a covered backend (llama.cpp, vLLM, llama-swap, Strata, direct
	// or agent-managed; see wantsChatTemplateEffort). The client states its
	// effort in its own format's field -- Responses reasoning.effort, Anthropic
	// output_config.effort or thinking:disabled, a top-level reasoning_effort or
	// its own chat_template_kwargs.reasoning_effort -- and a chat-template model
	// reads it only from chat_template_kwargs, and only in a level its template
	// knows. So every effort field is removed and the RESOLVED level is written
	// in their place (chat_template_kwargs.reasoning_effort, or
	// enable_thinking=false for off, with the top-level "none" for llama.cpp;
	// for Strata, which reads the client's own field, the Messages
	// output_config.effort or thinking disabled, or the Responses
	// reasoning.effort -- nativeEffortWriteFormat),
	// the same rule the translate path applies in applyReasoningPolicy: the
	// requested level mapped onto the mapping's levels, or -- on a Responses or
	// Messages relay that requests none -- the mapping's default. With no
	// levels, or neither a request nor a default, nothing is written and the
	// model default applies. The token plays no part.
	//
	// The mapping's levels are read live (reasoningFor, one primary-key
	// lookup), after the body is decoded and only when the answer can change
	// it: a level was requested, or a default may apply (every Responses and
	// Messages relay without a client enable_thinking off). An operator's
	// change applies to the very next request. The requested effort is logged
	// canonical (routing.ReasoningLogLevel), never as the raw client string.
	// An uncovered target's body is never inspected, so it keeps today's
	// behaviour, Responses reasoning.effort included.
	//
	// Applied last, over the body the two edits above produced, and like them
	// via a helper that returns a fresh slice when it changes anything and the
	// original otherwise, so `raw` is never written to.
	//
	// It is the only one of the three edits that can REJECT: two effort fields
	// that disagree, a non-object chat_template_kwargs beside an effort and a
	// non-string output_config.effort are invalid requests the gateway refuses
	// to guess at. They are refused here -- before the deadline policy, before
	// the active row is added, before anything is sent upstream -- so a
	// rejection costs the upstream nothing; see rejectInvalidOutputConfig.
	var requestedEffort, appliedEffort string
	if relayContentType == jsonContentType && wantsChatTemplateEffort(rel.target, rel.pfReq.APIFlavor) {
		var requested string
		var effortErr error
		upstreamBody, requested, appliedEffort, effortErr = rewriteNativeReasoningEffort(upstreamBody, nativeEffortTarget{
			lookup:          func() (routing.ReasoningSetting, bool) { return s.reasoningFor(r.Context(), rel.target) },
			defaultApplies:  nativeEffortDefaultApplies(rel.pfReq.APIFlavor),
			offTopLevelNone: targetTakesTopLevelNoneForOff(rel.target),
			kind:            targetReasoningKind(rel.target),
			write:           nativeEffortWriteFormat(rel.target, rel.pfReq.APIFlavor),
		})
		if effortErr != nil {
			s.rejectInvalidOutputConfig(w, r, ex, effortErr)
			return
		}
		requestedEffort = routing.ReasoningLogLevel(requested)
	}

	// The provider-switch edit (switch_history.go), applied after the three above
	// and, like them, only to a JSON relay and through helpers that return a fresh
	// slice when they change anything and the original otherwise, so `raw` is never
	// written to and a body that needs nothing reaches the upstream byte for byte.
	// A conversation that moved between targets replays reasoning items the new
	// target cannot read. Step 1 removes the ones it provably cannot (a gateway-
	// minted item, readable text the vendor refuses, an opaque blob a local server
	// cannot use); step 3 removes the blobs this target already rejected for this
	// session (the memo, parsed only when the session has an entry for the target).
	// Step 2, the one retry on a recognised refusal, follows the upstream call below.
	switchFlavor := rel.pfReq.APIFlavor
	switchApplies := relayContentType == jsonContentType && isSwitchHistoryFlavor(switchFlavor)
	switchClass := switchTargetClassOf(rel.target)
	useSwitchMemo := switchApplies && s.switchMemo != nil && si.ClientSession != ""
	var switchKey rejectedBlobKey
	if switchApplies {
		var dropped, stripped, converted int
		upstreamBody, dropped, stripped, converted = sanitizeSwitchHistory(upstreamBody, switchFlavor, switchClass)
		if dropped+stripped+converted > 0 {
			slog.Debug("native passthrough: edited replayed history for the target", "api_flavor", switchFlavor, "target_class", switchClass, "dropped", dropped, "stripped", stripped, "converted", converted)
		}
	}
	if useSwitchMemo {
		switchKey = switchMemoKey(si.ClientSession, rel.target, switchFlavor)
		if s.switchMemo.Has(switchKey) {
			var removed int
			upstreamBody, removed = removeBlobs(upstreamBody, switchFlavor, s.switchMemo.Match(switchKey, opaqueBlobHashes(upstreamBody, switchFlavor)))
			if removed > 0 {
				slog.Debug("native passthrough: removed reasoning the target rejected earlier in this session", "api_flavor", switchFlavor, "target_class", switchClass, "removed", removed)
			}
		}
	}

	// Deadline policy: a stream uses an idle watchdog (cancel on no upstream
	// activity for `idle`), a buffered completion uses a total timeout. Both cancel
	// the upstream request context.
	//
	// A stream's watchdog is armed from the request, so what it allows BEFORE the
	// first byte is its first-byte budget -- idle itself, except for a transcription
	// (see streamFirstByteBudget); every byte of the body re-arms it to idle (the
	// copier's writeChunk).
	idle := s.streamIdleTimeout
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var idledOut atomic.Bool
	var watchdog *time.Timer
	// The instant a total timeout counts from, whether it is armed here or -- for a
	// stream answered with a plain document -- once that answer is seen.
	deadlineBase := time.Now()
	switch {
	case rel.pfReq.Stream && idle > 0:
		watchdog = time.AfterFunc(streamFirstByteBudget(rel, idle), func() { idledOut.Store(true); cancel() })
		defer watchdog.Stop()
	case !rel.pfReq.Stream && rel.target.Timeout > 0:
		var tcancel context.CancelFunc
		ctx, tcancel = context.WithTimeout(ctx, rel.target.Timeout)
		defer tcancel()
	}

	// Live counters for the running-connections row, mirroring stream_session.go's
	// shape on the translate path: allocated here, attached to the ActiveRequest
	// by POINTER (the registry stores rows by value, so the copy shares the one
	// counter), and written only by this request's own goroutine as the scanner
	// sees frames.
	//
	// A BUFFERED passthrough response deliberately gets none. There are no frames
	// to time: the whole body arrives as one payload, no first-content stamp can
	// form, and a TTFT would be the total request duration — a different quantity
	// wearing this one's label. An allocated-but-always-zero struct would say
	// "measured 0" where nil says "nothing to measure", which is the distinction
	// this whole feature is built on (see liveProgressDTO and formatLiveTps).
	var progress *requestProgress
	if rel.pfReq.Stream {
		progress = &requestProgress{}
	}

	s.Active.Add(ActiveRequest{ID: id, UserID: rel.token.UserID, TokenID: rel.token.ID, TokenName: rel.token.Name, ServiceID: rel.token.ServiceID, ServiceName: rel.token.ServiceName, ServerName: serverName, ServerID: rel.target.ServerID, InstanceKey: rel.target.InstanceKey, Model: rel.pfReq.Model, RequestedModel: rel.pfReq.RequestedModel, APIFlavor: rel.pfReq.APIFlavor, BillingUnit: billingUnitFor(rel.pfReq.APIFlavor), ReqPath: r.URL.Path, ProviderPath: rel.path, ProviderModel: effectiveProviderModel(rel.target, rel.pfReq.Model), SessionID: si.ClientSession, SessionSource: si.Source, AgentID: si.AgentID, Stream: rel.pfReq.Stream, StartedAt: start, Progress: progress})
	defer s.Active.Remove(id)

	slog.Debug("inference request (native passthrough)", "path", r.URL.Path, "api_flavor", rel.pfReq.APIFlavor, "model", rel.pfReq.Model, "stream", rel.pfReq.Stream, "server", serverName, "upstream_path", rel.path, "token_id", rel.token.ID, "user_id", rel.token.UserID, "timings_per_token_injected", injectedLiveTimings, "reasoning_effort_requested", requestedEffort, "reasoning_effort_applied", appliedEffort)

	// Attach the resolved application's per-app upstream credential (fail-open),
	// plus -- for an Anthropic passthrough only -- the client's anthropic-beta
	// merged with the target's own (anthropicPassthroughHeaderOverrides is nil
	// everywhere else, which leaves the call exactly as upstreamAuthCtx builds it).
	ctx = s.upstreamAuthCtxWithHeaders(ctx, rel.target, anthropicPassthroughHeaderOverrides(rel.target, r.Header))
	// The send timestamp opens the time-to-first-content window of the
	// gateway-measured prompt rate (usageScanner.setUpstreamSentAt, #426).
	upstreamSentAt := time.Now()
	resp, err := proxyClient.ProxyNative(ctx, rel.target, rel.path, upstreamBody, relayContentType)
	if err != nil {
		// Pre-response failure: nothing written to the client yet, so return a JSON error.
		// Same reasoning as the provider.unavailable branch above: this is a pre-response
		// failure (nothing came back from sd-server at all), and it is still a non-token
		// images request when pfReq.APIFlavor says so.
		s.failNativeExchange(w, r, ex, err)
		return
	}
	defer resp.Body.Close()

	// An instance k >= 1 the agent refuses as gone (instance_reselect.go): nothing has
	// been written to the client and nothing recorded. Under the once-rule the request
	// is re-selected: this attempt leaves the instance first -- its active row removed,
	// which frees its count and wakes a request parked for its server -- and the
	// caller's path (rel.reselect) runs again with the instance excluded and answers in
	// this attempt's place. A request that may not be re-selected again is answered with
	// the gateway's own error for the refusal (goneError), not the agent's envelope.
	if rel.target.Instance() >= 1 && peekInstanceGone(resp) {
		if watchdog != nil {
			watchdog.Stop()
		}
		gone := goneError(resp)
		if rel.reselect != nil && reselectable(rel.target, rel.pfReq) {
			slog.Info("inference native passthrough: the routed instance is gone; re-selecting once", "path", r.URL.Path, "model", rel.pfReq.Model, "server", serverName, "instance", rel.target.InstanceKey, "status", resp.StatusCode)
			s.Active.Remove(id)
			rel.reselect(rel.target, gone)
			return
		}
		s.failNativeExchange(w, r, ex, gone)
		return
	}

	// A vendor group member that answered a limit (vendor_group_failover.go): nothing
	// has been written to the client and nothing recorded. rel.vendorFailover moves the
	// request to the group's next member; it ends this attempt first (release: the
	// refusal's body closed, the watchdog stopped, the upstream context cancelled, the
	// active row removed -- the new attempt registers its own), then that member
	// answers and records in this attempt's place. When no member can take it, nothing
	// has changed and the refusal is relayed below as it came, header allowlist and
	// entitlement included.
	if rel.vendorFailover != nil && rel.target.VendorGroupID != "" && provider.IsLimitStatus(resp.StatusCode) {
		release := func() {
			_ = resp.Body.Close()
			if watchdog != nil {
				watchdog.Stop()
			}
			cancel()
			s.Active.Remove(id)
		}
		if rel.vendorFailover(rel.target, resp.Header, provider.ParseRetryAfter(resp.Header, time.Now()), release) {
			return
		}
	}

	// A STREAMED audio request (bufferedRetry is set only for a transcription or a speech
	// synthesis) that the upstream refuses because the mapped model is not in streaming
	// mode -- the refusal's sentence, which streamRefusal names, in a 500 -- is sent once
	// more, buffered: the request that was just refused is replaced by its one-shot twin
	// and run through this whole function again, so the retry gets everything a plain
	// request of its endpoint gets -- the total timeout instead of the idle watchdog, the
	// buffered relay, the billing from the response's own measure (a transcription's timing
	// block, a speech WAV's duration header), one usage row. The refused attempt records
	// nothing and writes nothing (the client has not been sent a byte) and its resources
	// are released first. bufferedRetry is not set on the retry, so there is exactly one.
	// Any other answer, and a twin that cannot be built, falls through to the relays below
	// with the upstream's own answer.
	if rel.bufferedRetry != nil && peekStreamingRefusal(resp, rel.streamRefusal) {
		body, contentType, buildErr := rel.bufferedRetry()
		if buildErr == nil {
			slog.Debug("audio upstream refused to stream; retrying buffered", "path", r.URL.Path, "model", rel.pfReq.Model, "server", serverName)
			resp.Body.Close()
			if watchdog != nil {
				watchdog.Stop()
			}
			cancel()
			s.Active.Remove(id)
			rel.pfReq.Stream = false
			rel.bufferedRetry = nil
			rel.upstreamBody, rel.contentType = body, contentType
			s.proxyNative(w, r, rel)
			return
		}
		slog.Error("audio upstream refused to stream and the buffered retry could not be built; relaying the refusal", "path", r.URL.Path, "model", rel.pfReq.Model, "server", serverName, "err", buildErr)
	}

	// A target that refuses a replayed reasoning blob it cannot verify (a blob
	// another account or vendor produced: OpenAI's invalid_encrypted_content, or
	// Anthropic's invalid thinking signature -- see isForeignReasoningRefusal) gets
	// the request once more without every opaque blob of the history, exactly like
	// the audio retry above: nothing has been written to the client, the refused
	// attempt records nothing, its resources are released first, and the retry runs
	// through this whole function again so it gets one usage row. The blobs are
	// recorded in the session memo first, so a follow-up request of the session is
	// filtered before its first send (the recorded set is safe: the first refused
	// request after a switch only carries blobs from before it; after a restart, another instance or TTL expiry the next refusal records the new target's own earlier blobs too, so they are filtered for the grace window). foreignRetried
	// keeps it to one retry; a body with nothing to remove is not sent again, and
	// any other answer -- every 429, 5xx and other 400 -- is relayed as it came.
	if switchApplies && !rel.foreignRetried && peekForeignReasoningRefusal(resp) {
		hashes := opaqueBlobHashes(upstreamBody, switchFlavor)
		if useSwitchMemo {
			s.switchMemo.Record(switchKey, hashes)
		}
		filtered, removed := removeBlobs(upstreamBody, switchFlavor, blobSet(hashes))
		if removed > 0 && !bytes.Equal(filtered, upstreamBody) {
			slog.Debug("native passthrough: target refused replayed reasoning; retrying once without it", "api_flavor", switchFlavor, "target_class", switchClass, "removed", removed)
			resp.Body.Close()
			if watchdog != nil {
				watchdog.Stop()
			}
			cancel()
			s.Active.Remove(id)
			rel.foreignRetried = true
			rel.upstreamBody = filtered
			s.proxyNative(w, r, rel)
			return
		}
	}

	// A decisions response that must be rewritten (translated, or normalized for
	// a token that opted in) is read whole, bounded, before a byte is written --
	// see relayDecisionsResponse. A decisions request never streams, so no
	// watchdog was armed for it; the total timeout above bounds the read.
	if rel.decisionsRewrite != nil {
		s.relayDecisionsResponse(w, r, ex, resp, rel.decisionsRewrite)
		return
	}

	// A non-2xx from the IMAGES upstream (sd-server) needs its error shape
	// normalised into an OpenAI-compatible object before the client sees it --
	// see normalizeImagesUpstreamError's own doc comment for why the type/code
	// it adds are the gateway's, never sd-server's. Gated strictly to this one
	// flavor: every other native-passthrough error (openai_responses,
	// anthropic_messages) still streams through the copier below, byte-for-
	// byte, exactly as before this existed.
	//
	// Reading the whole body here rather than through the streaming
	// nativeCopier changes no accepted behavior for images specifically:
	// Stream is pinned false for this flavor (images_handler.go), so
	// sd-server's response is always a single buffered payload, whichever
	// code path reads it.
	if needsImagesErrorRelay(rel.pfReq.APIFlavor, resp.StatusCode) {
		s.relayImagesUpstreamError(w, r, ex, resp)
		return
	}

	// The same for a non-2xx from the SPEECH upstream (audio.cpp), gated just as
	// narrowly: a 2xx audio/wav still streams through the copier below. audio.cpp
	// already answers with an OpenAI-shaped object, which the relay passes through
	// untouched; the gateway's own type/code are added only to a shape that is not
	// one -- see normalizeSpeechUpstreamError. An audio.cpp error is always a single
	// small buffered body, so reading it whole changes nothing the client can see
	// beyond the normalisation.
	if needsSpeechErrorRelay(rel.pfReq.APIFlavor, rel.endpoint, resp.StatusCode) {
		s.relaySpeechUpstreamError(w, r, ex, resp)
		return
	}

	// The TRANSCRIPTION upstream (audio.cpp) shares the openai_audio flavor with speech,
	// so its response-side paths are keyed on the endpoint, never the flavor
	// (needsSpeechErrorRelay above is carved the other way for the same reason). That
	// covers the plain transcription and the one-shot diarized one (the details
	// endpoint, isTranscriptionEndpoint) alike; only the plain one can stream. A non-2xx is
	// normalised like speech's -- a transcription-specific code, see
	// normalizeTranscriptionUpstreamError. A one-shot 2xx cannot stream: the billable
	// duration is the TRAILING timing block of a JSON body, so the whole body is read,
	// bounded, before a byte is written, and then written verbatim -- see
	// relayTranscriptionResponse. Both return. The one 2xx that is NOT buffered is the
	// event stream a streamed request was answered with (isStreamedTranscription): it
	// falls through to the copier below, which relays it frame by frame, flushed as it
	// arrives, like any other stream. (Speech's Content-Length forwarding and
	// metering-header capture stay speech's: see speechRelay.)
	if needsTranscriptionErrorRelay(rel.endpoint, resp.StatusCode) {
		s.relayTranscriptionUpstreamError(w, r, ex, resp)
		return
	}
	if isTranscriptionEndpoint(rel.endpoint) && !isStreamedTranscription(rel.endpoint, rel.pfReq.Stream, resp.Header) {
		// A stream request that was answered with a plain document is no stream, and
		// the idle watchdog armed for it above must not run on a buffered read. It is
		// a buffered read all the same, so it gets what every buffered request has: the
		// total timeout. That was never armed for it -- the stream case above armed the
		// watchdog in its place -- and with the watchdog stopped nothing would bound a
		// body the upstream never finishes. It counts from the same instant the total
		// timeout of a request made as a one-shot one does.
		if watchdog != nil {
			watchdog.Stop()
		}
		if rel.pfReq.Stream && rel.target.Timeout > 0 {
			total := time.AfterFunc(max(rel.target.Timeout-time.Since(deadlineBase), 0), cancel)
			defer total.Stop()
		}
		s.relayTranscriptionResponse(w, r, ex, resp)
		return
	}

	// A body carrying the key WE added was refused the way an upstream refuses a
	// body it cannot accept. Two things happen, and both are the whole of issue
	// #81's rejection residual:
	//
	//  1. It is SAID OUT LOUD, at Warn. The per-request line above carries
	//     `timings_per_token_injected` too, but it is Debug and
	//     OP_AI_GATEWAY_LOG_LEVEL defaults to "info", so in a default deployment
	//     the operator's "one grep" for an unexplained upstream 4xx found
	//     nothing. Warn is this package's level for a refused or dropped request
	//     with a nameable subject, and this is a separate CONDITIONAL line rather
	//     than a promotion of the per-request one, which would be per-request
	//     spam. It is distinct from nativeTerminalStatus's own upstream-error
	//     Warn, which fires for EVERY non-2xx and says nothing about the
	//     injection: this one fires only when the gateway's own key was on the
	//     wire, and it names the suppression that follows. Neither asserts a
	//     cause -- see the paragraph below.
	//  2. It is REMEMBERED, in the same memo internal/provider's CompleteStream
	//     consults, so neither endpoint asks this mapping again until the memo's
	//     TTL expires. There is still no retry -- this request keeps the
	//     upstream's own status and body, relayed verbatim below -- so the
	//     residual narrows from "every request on that application" to "the
	//     first request per serving mapping per TTL", plus whatever was already
	//     in flight when the record was written (it is written only once the
	//     upstream response has arrived) and again after a restart, the memo
	//     being in-process. The canonical statement, with the memo's entry cap,
	//     is the telemetry architecture document's §8.4.3.
	//
	// Both are guarded on injectedLiveTimings, which is false when the CLIENT
	// sent the key itself: a refusal that body earned says nothing about the
	// gateway's key, and recording it would cost an uninvolved mapping its live
	// figure. provider.SchemaRejectionStatus is the same 400/422 class the
	// translate path's retry uses; anything wider (401, 404, 429) would blame the
	// key for a refusal it had no part in, and this path has no retry to discover
	// the mistake.
	//
	// What the two guards do NOT establish is that the key CAUSED the refusal.
	// Every other field of a passthrough body is the client's, so an over-length
	// prompt earns a 400 that satisfies both conjuncts. The message therefore
	// reports the observation -- a 400/422 answered to a body that carried the
	// key -- and never asserts the cause, because residual 4 exists to make one
	// grep TRUSTWORTHY at the default level, and a line naming a false cause for
	// an ordinary client 400 is worse than the silence it replaced. Suppressing
	// on that evidence is still right: the memo records a self-healing NEGATIVE
	// whose worst case is a missing advisory number for one TTL, which is the
	// same standard the translate path's retry has always applied.
	if injectedLiveTimings && provider.SchemaRejectionStatus(resp.StatusCode) {
		slog.Warn("upstream answered 400/422 to a body carrying the injected live timings parameter; suppressing it for this mapping until the memo expires (not retried)",
			"path", r.URL.Path, "api_flavor", rel.pfReq.APIFlavor, "model", rel.pfReq.Model, "server", serverName,
			"route_id", rel.target.RouteID, "status", resp.StatusCode)
		recordLiveProgressRejection(s.Provider, rel.target)
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = jsonContentType
	}
	// The speech scan exists only for a speech request that asked for a stream AND was
	// answered with one (newSpeechStreamScan reads the answer's Content-Type): a stream
	// request answered with a plain audio/wav is no stream, and is relayed and billed like
	// any one-shot synthesis. The target tells it an sglang-omni stream, whose format
	// headers state a byte rate and whose event stream the relay ends itself.
	speechRelay := rel.pfReq.APIFlavor == apiFlavorSpeech && !isTranscriptionEndpoint(rel.endpoint)
	var speechScan *speechStreamScan
	if speechRelay && rel.pfReq.Stream {
		speechScan = newSpeechStreamScan(resp.Header, rel.target)
	}

	// A one-shot pcm request (rel.speechPCMStrip, set only by relaySpeech, never on a stream
	// or its buffered downgrade): audio.cpp answered with a WAV and the client asked for its
	// raw PCM. wavStripToData walks the RIFF/WAVE header through a counting reader and stops
	// at the first data byte, so counting.n is how many header bytes it consumed. The clip
	// is served as PCM only when the format is 16-bit mono PCM AND the declared data chunk
	// fits the upstream's own Content-Length (header bytes + data size <= declared): a format
	// that cannot be served, or a data size that overruns the body -- a garbled or streaming
	// writer's 0xFFFFFFFF, never trusted audio.cpp -- is refused with
	// recordSpeechPCMUnavailable (502) rather than relayed truncated or under a lying length,
	// and that refusal returns in the copier's place. On success the client Content-Type
	// becomes application/octet-stream and its Content-Length the data size, and only the
	// data chunk (io.LimitReader) reaches the copier. Metering is untouched:
	// setSpeechBillingQuantity below still reads the upstream WAV's duration header, which the
	// strip leaves in resp.Header; a target with no such header is measured from the PCM
	// relayed and the stripped WAV's byte rate (speechTally).
	relayBody := io.Reader(resp.Body)
	// A one-shot speech body is also measured as it is relayed (speechWavTally), only when
	// the upstream sent no duration header (not audio.cpp): setSpeechBillingQuantity falls
	// back to it. An audio.cpp response is not tallied at all.
	var speechTally *speechWavTally
	noSpeechHeader := speechDurationHeaderAbsent(resp.Header)
	if speechRelay && speechScan == nil && noSpeechHeader {
		speechTally = newSpeechWavTally()
	}
	if rel.speechPCMStrip {
		counting := &wavCountingReader{r: resp.Body}
		format, dataSize, ok := wavStripToData(counting)
		declared, haveLen := declaredContentLength(resp.Header)
		if !ok || !format.isMono16PCM() || !haveLen || counting.n+dataSize > declared {
			s.recordSpeechPCMUnavailable(w, r, ex)
			return
		}
		contentType = "application/octet-stream"
		w.Header().Set(contentLengthHeader, strconv.FormatInt(dataSize, 10))
		relayBody = io.LimitReader(resp.Body, dataSize)
		if noSpeechHeader {
			speechTally = newSpeechPCMTally(format.ByteRate)
		}
	}

	markServedInstance(w, rel.pfReq, rel.target)
	w.Header().Set("Content-Type", contentType)
	if rel.pfReq.Stream {
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
	}
	// A speech response is one binary audio file the client wants sized (a player
	// can show the duration and a download its progress), so the upstream's own
	// Content-Length is forwarded when it has one. The copier below relays the
	// body byte for byte, so the declared length is the length written; net/http
	// then frames the response by it, while the per-chunk Flush keeps streaming
	// the bytes. An upstream that declared none (a genuinely streamed body) is
	// left chunked.
	//
	// Speech only: every other flavor keeps relaying chunked, exactly as before. (A
	// transcription shares the openai_audio flavor this test reads; speechRelay
	// carves it out, and the only transcription that gets here is a stream, which has
	// no length to declare.) Nor does a STREAMED speech call get it (speechScan): a
	// stream is relayed chunked, whatever length an intermediary declared for it, since
	// it is not the one file a size describes. The pcm strip is excluded too: it already
	// set the client's Content-Length to the data chunk's size above, and the upstream's
	// full-WAV length would overstate the headerless body the copier now writes.
	// provider.ProxyResponse carries no ContentLength field, so the declared
	// length is read off the header; Go's client drops that header both for a
	// chunked response and for one it decompressed itself, so a value that
	// survives is the length of the bytes the copier will write.
	if speechRelay && speechScan == nil && !rel.speechPCMStrip {
		if n, ok := declaredContentLength(resp.Header); ok {
			w.Header().Set(contentLengthHeader, strconv.FormatInt(n, 10))
		}
	}
	if rel.pfReq.APIFlavor == inference.APIFlavorAnthropicMessages {
		// The unified family reaches the client only when the token opts in
		// (send_usage_limits, #420) and, for vendor figures, is entitled. The switch is
		// checked first so the entitlement lookup stays lazy. Retry-After and
		// X-Should-Retry always pass.
		sendUsage := rel.token.SendUsageLimits
		var gated func(string) bool
		if sendUsage && hasUnifiedRateLimitHeader(resp.Header) && s.rateLimitFiguresEntitled(r.Context(), rel.token, rel.target) {
			gated = isUnifiedRateLimitHeader
		}
		forwardRateLimitHeaders(w.Header(), resp.Header, gated)
		// A success from a provider that reports no subscription windows of its own
		// (a local model) carries the caller's last observed ones, so Claude Code
		// keeps its usage display -- unless a vendor group member served it, which
		// drops them instead (attachRateLimitWindows). Fresh upstream windows are
		// never overlaid.
		if sendUsage && resp.StatusCode >= 200 && resp.StatusCode < 300 && resp.Header.Get(unifiedRateLimitPrefix+"status") == "" {
			s.attachRateLimitWindows(rel.token, rel.target, w.Header())
		}
		// A principal with quotas or budgets then has its own fullest limit laid over
		// the top-level fields, on any 2xx whatever the upstream sent. It writes the
		// client header set only: resp.Header stays what recordUsage and the window
		// cache observe.
		if sendUsage && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			attachPrincipalLimitStanding(r.Context(), w.Header())
		}
	} else if rel.pfReq.APIFlavor == inference.APIFlavorOpenAIResponses {
		// The Codex family is gated like the unified one: it reaches the client only
		// when the token opts in (send_usage_limits, #420) and, for vendor figures, is
		// entitled; the lookup runs only when the upstream sent a family header.
		// retry-after and x-should-retry always pass.
		sendUsage := rel.token.SendUsageLimits
		var gated func(string) bool
		if sendUsage && hasCodexRateLimitHeader(resp.Header) && s.rateLimitFiguresEntitled(r.Context(), rel.token, rel.target) {
			gated = isCodexRateLimitHeader
		}
		forwardRateLimitHeaders(w.Header(), resp.Header, gated)
		// A success from a provider that reports no Codex windows of its own (a local
		// model) carries the caller's last observed ones, so the Codex CLI keeps its
		// usage display, unless the gateway's own limit takes over (written percent at
		// codexGatewayTakeoverPercent or more): then the cached windows are skipped and
		// the standing below is the only figure. A vendor group member's success drops
		// them instead (attachCodexRateLimitWindows). Fresh upstream windows are not
		// overlaid by the cache, and an error response keeps exactly what the upstream
		// said.
		now := time.Now()
		success := resp.StatusCode >= 200 && resp.StatusCode < 300
		if sendUsage && success && !hasCodexRateLimitHeader(resp.Header) && !codexGatewayLimitTakesOver(r.Context(), now) {
			s.attachCodexRateLimitWindows(rel.token, rel.target, w.Header())
		}
		// A principal with quotas, budgets or vendor cost limits then has its own
		// fullest limit written in the default x-codex family on any 2xx that carries
		// no Codex figures yet (including a vendor family withheld from a non-entitled
		// caller, and the cached windows a takeover skipped). Fresh upstream figures
		// yield only to a vendor cost limit at or past its limit
		// (codexTakesOverFreshWindows). It writes the client header set only.
		if sendUsage && success {
			attachCodexPrincipalLimitStanding(r.Context(), w.Header(), now, rel.token.CodexModelSwitchPrompt)
		}
	}
	w.WriteHeader(resp.StatusCode)

	flusher, _ := w.(http.Flusher)
	rc := http.NewResponseController(w)

	// Copy the upstream body to the client, flushing each chunk (so SSE frames
	// reach the client live), and re-arming the idle watchdog + write deadline on
	// activity. respBuf tees a bounded copy (~1 MB) for CAPTURE ONLY (only used when
	// enabled — buildCaptureInput drops it otherwise); it has its own budget and its
	// own purpose. Usage/timings are scanned incrementally by scanner as chunks pass
	// (independently of that cap), so a response larger than it still yields its
	// real — and, for the terminal frame, its FINAL — token count. See
	// usageScanner's doc comment (passthrough_usage_scan.go) for why the two must
	// not share a budget. The same pass publishes this request's live progress
	// (TTFT, and whatever count/rate the upstream itself reports) into `progress`
	// when there is one — display only: nothing on this path writes a routing
	// input, which stays where it was, on the end-of-request recordUsage below.
	// An images or speech response gets NO usage scanner at all (newUsageScanner
	// answers nil): there is nothing in either that scan could extract, and the
	// buffered branch of feed would retain megabytes of base64 or audio to find
	// that out — see newUsageScanner's own doc comment.
	// imgCounter counts KEY occurrences of the `"b64_json"` marker as bytes
	// stream through the copier — which is what it takes to be a count of
	// data[]'s produced images, not the same thing as parsing data[] — for
	// images only (nil, and never fed, for every other flavor; see
	// imagesDataCounter's own doc comment in images_handler.go for the
	// key-versus-value check and for why it must not read the capped respBuf
	// above instead).
	imgCounter := newImagesDataCounter(rel.pfReq.APIFlavor)
	var respBuf bytes.Buffer
	scanner := newUsageScanner(rel.pfReq.APIFlavor, s.captureMaxBytes, progress)
	scanner.setUpstreamSentAt(upstreamSentAt)
	// The transcription endpoint is the one openai_audio endpoint that streams a
	// 2xx through here, and the only one with a scan of its own: it reads the event
	// stream for the completion that bills it and the transcript that is captured
	// (transcriptionStreamScan). Nil, and so inert, for every other relay.
	transcriptScan := s.newTranscriptionStreamScan(rel.endpoint, capturing)
	// That relay's capture is built from the scan (stampCapture below), which keeps the
	// transcript itself, so it gets no tee of the event framing: respBuf stays empty
	// and the copier is handed none. A streamed speech call gets none either: its capture
	// is the redacted audio summary, built from the byte count the copier keeps, so a
	// megabyte of base64 audio teed for it would be spent on nothing.
	teeBuf := &respBuf
	if transcriptScan != nil || speechScan != nil {
		teeBuf = nil
	}
	// A streamed relay to an agent-managed target gets the filter that turns the
	// agent's terminal error frame into the client flavor's error event (nil, and
	// so inert, for every other relay); see agentStreamErrorFilter.
	agentErrors := newAgentStreamErrorFilter(rel.target, rel.pfReq.APIFlavor, rel.pfReq.Stream, id)
	copier := &nativeCopier{w: w, rc: rc, flusher: flusher, watchdog: watchdog, idle: idle, respBuf: teeBuf, capBytes: s.captureMaxBytes, scanner: scanner, imgCounter: imgCounter, transcript: transcriptScan, speech: speechScan, speechWav: speechTally, agentErrors: agentErrors}
	// relayBody is resp.Body for every relay but the pcm strip, which already consumed the
	// WAV header above and hands the copier only the data chunk (io.LimitReader).
	copyErr := copier.run(relayBody)

	status, errorCode := s.nativeTerminalStatus(r, resp.StatusCode, rel.pfReq, serverName, idledOut.Load(), copyErr, start)
	// The agent ended an otherwise clean stream with its terminal error frame: the
	// request failed, under the agent's own code, though the wire status stays the
	// 200 the agent had already committed.
	if failure := agentErrors.recordedFailure(); failure != nil && status == "success" {
		status, errorCode = "error", failure.code
		slog.Warn("inference native passthrough agent stream failure", "path", r.URL.Path, "api_flavor", rel.pfReq.APIFlavor, "model", rel.pfReq.Model, "server", serverName, "code", failure.code, "message", failure.message)
	}

	usg := scanner.usage()
	meta := usageMeta{ReqPath: r.URL.Path, HTTPStatus: resp.StatusCode, ContentType: contentType, BillingUnit: billingUnitFor(rel.pfReq.APIFlavor), Endpoint: rel.endpoint}
	// The images measure, for an images request that finished cleanly and for
	// nothing else -- see setImagesBillingQuantity (images_handler.go) for why
	// the count comes off the RESPONSE and why a counted zero is logged rather
	// than quietly recorded.
	setImagesBillingQuantity(&meta, ex, imgCounter, status)
	// The speech measure, likewise for a speech request that finished cleanly and
	// for nothing else. Its quantity is the upstream's own duration header, so
	// resp.Header is passed alongside the exchange -- see
	// setSpeechBillingQuantity (speech_handler.go), or, with no header at all, the
	// WAV measured as it was relayed (speechTally). A STREAMED speech call has no such
	// header: what it bills is what the scan counted on a completed stream, and
	// setSpeechBillingQuantity -- which would log every streamed success as one that
	// reported no duration -- is not asked. See setStreamedSpeechBillingQuantity.
	if speechScan != nil {
		s.setStreamedSpeechBillingQuantity(ctx, &meta, ex, speechScan, status)
	} else {
		setSpeechBillingQuantity(&meta, ex, resp.Header, speechTally, status)
	}
	// The transcription measure, for the one transcription that gets this far: a
	// streamed one, which states no audio_duration_ms -- it is read off the upload's
	// WAV header, or, where that measures nothing, from the usage seconds the done
	// event states (sglang-omni's), and only for a stream that completed. See
	// setStreamedTranscriptionBillingQuantity.
	setStreamedTranscriptionBillingQuantity(&meta, ex, r.Header.Get(contentTypeHeader), transcriptScan, status)
	// The capture is told how many bytes were actually relayed, and (speech only)
	// which metering headers the upstream sent: an audio body is not stored (see
	// captureResponseBody), so these are all of it a capture keeps, and neither can
	// be read off what it does hold -- respBuf is clipped at the capture cap, and
	// the client's own response headers carry none of the upstream's metering.
	capIn := buildCaptureInput(capturing, rel.token.UserID, rel.token.Secret, r, rel.raw, w.Header(), respBuf.Bytes(), resp.StatusCode, rel.pfReq.APIFlavor)
	if capIn != nil {
		capIn.RespBytes = copier.written
		if speechRelay {
			capIn.RespMetering = speechMeteringHeaders(resp.Header)
		}
		// A streamed transcription is captured as its transcript (respBuf is empty for
		// it, see teeBuf), not as the event framing nor as speech's redacted audio
		// summary. A streamed speech call IS captured as that summary, however its body is
		// framed: the stamp is what makes the binary-speech backstop redact an event stream.
		transcriptScan.stampCapture(capIn)
		speechScan.stampCapture(capIn)
	}
	// resp.Header is the UPSTREAM provider response headers (the native-passthrough
	// path holds them directly), threaded in for the best-effort vendor rate-limit
	// scrape -- a no-op for a non-vendor target.
	s.recordUsage(start, rel.token, req, rel.target, provider.Response{Usage: usg}, errorCode, status, meta, id, capIn, resp.Header)
}

// declaredContentLength reports the body length an upstream response declared in
// its Content-Length header, and whether it declared a usable one: absent,
// non-numeric and negative values all answer false, so the caller leaves the
// relay chunked rather than forwarding something net/http would then reject.
func declaredContentLength(h http.Header) (int64, bool) {
	v := strings.TrimSpace(h.Get(contentLengthHeader))
	if v == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// wavCountingReader wraps a reader and counts the bytes read through it. The pcm strip
// (proxyNative) reads a WAV header from the upstream body through one so it learns how
// many header bytes wavStripToData consumed: the declared data-chunk size is believed only
// when those header bytes plus the data size fit the upstream's declared Content-Length, so
// a garbled or streaming writer's 0xFFFFFFFF data size (far past the body) is caught before
// any Content-Length is forwarded. It counts only; it never bounds a read.
type wavCountingReader struct {
	r io.Reader
	n int64
}

func (c *wavCountingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// nativeRelay is everything, beyond the HTTP pair, that describes ONE native
// passthrough relay its caller has already decided on: which principal, which
// resolved destination, which client bytes, and which endpoint identity. Its
// callers (tryProxyNative above, relayImages in images_handler.go and
// relayImageEdit in images_edit_handler.go) each hold the first six as locals
// by the time they call, so this groups values that already travel together
// rather than unrelated ones bundled to shorten a signature.
//
// pfReq is the PREFLIGHT request (inferencePreflight's own pf.Req), deliberately
// named apart from the session-enriched inference.Request proxyNative builds
// from it: the two are not interchangeable -- only four fields are copied
// across -- and they stay separate values for the whole of proxyNative.
//
// path is the upstream path the CALLER derived -- from endpointModeFor on the
// coding-agent passthrough path, from upstreamPath on the images path -- so it
// travels rather than being recomputed here.
//
// endpoint is the session-extraction discriminator, likewise supplied by the
// caller rather than inferred from pfReq.APIFlavor (see tryProxyNative's doc
// comment for why the coarse flavor stopped being able to carry that inference
// once a second, non-translate native endpoint — images — shared "openai" with
// responses).
//
// contentType and upstreamBody describe the request the UPSTREAM is sent, for the
// one caller whose body is not JSON (the multipart image edit). Both are
// optional and both default to "what every other relay does": an empty
// contentType means application/json, and a nil upstreamBody means "relay raw
// (JSON: with its model rewritten to the mapped name and, where their own gates
// pass, the other two body edits proxyNative documents -- llama.cpp's
// timings_per_token and the token-level effort delivery as
// chat_template_kwargs.reasoning_effort)". raw is always the
// CLIENT's bytes -- it is what the payload capture and the session extractor
// read -- so a caller that must send something else (a multipart form rebuilt
// with the mapped model name) supplies it as upstreamBody rather than replacing
// raw, which keeps the capture a record of what the client sent. contentType
// belongs to whichever of the two is relayed: the client's own for a verbatim
// relay, the new body's (with its new boundary) for a rebuilt one.
type nativeRelay struct {
	token        auth.Token
	target       routing.Target
	path         string
	raw          []byte
	pfReq        inference.Request
	endpoint     sessionEndpoint
	contentType  string
	upstreamBody []byte
	// bufferedRetry is set only on the relay of a STREAMED audio request (a
	// transcription or a speech synthesis, pfReq.Stream): it builds the body and
	// Content-Type of the one-shot request proxyNative sends instead when the upstream
	// refuses to stream (peekStreamingRefusal). Nil on every other relay, and on the
	// retry itself, which is what keeps it to one.
	bufferedRetry func() (body []byte, contentType string, err error)
	// streamRefusal is the sentence the upstream's 500 carries when it refuses to
	// stream this endpoint's request (transcriptionStreamingRefusal,
	// speechStreamingRefusal): set beside bufferedRetry, and what peekStreamingRefusal
	// looks for. The two audio endpoints' sentences differ, so the relay carries its own.
	streamRefusal string
	// speechPCMStrip marks a one-shot speech request that asked for response_format=pcm
	// (#253). audio.cpp always answers a one-shot request with a WAV, so proxyNative's 2xx
	// path strips that WAV's RIFF/WAVE header and relays only its data chunk, as raw PCM
	// (application/octet-stream), when the format is 16-bit mono PCM; a non-conforming
	// format is refused with recordSpeechPCMUnavailable. Set only by relaySpeech, only for
	// a request the client did not ask to stream, and never on a streamed relay or its
	// buffered downgrade (which relays the WAV as it is). Nil/false everywhere else.
	speechPCMStrip bool
	// reselect sends the request again, through the caller's whole resolve-and-relay
	// path, with lost's instance excluded (withLostInstance), when the upstream refuses
	// an instance k >= 1 as gone (peekInstanceGone) and the once-rule allows it
	// (reselectable on pfReq: no exclusion yet). gone is that refusal as an error
	// (goneError). It always answers: it writes the response and records the usage row
	// itself -- the re-selected attempt's, the routing error when the re-resolve is
	// refused, or gone's own gateway error when it finds only an instance this relay
	// cannot take. Set by every relay caller; nil for a relay that is never re-selected,
	// whose gone refusal proxyNative answers with gone's error itself.
	reselect func(lost routing.Target, gone error)
	// vendorFailover moves the request to the next member of its vendor group when
	// the upstream answered a group target (VendorGroupID set) with a limit (429 or
	// 402) before anything was written (vendor_group_failover.go): lost is the
	// refusing member, h the refusal's headers, retryAfter its parsed Retry-After.
	// When another member can take the request it first calls release, which ends
	// this attempt -- the refusal's body closed, the watchdog stopped, the upstream
	// context cancelled, the active row removed -- then relays the request to that
	// member, which answers and records the usage row, and returns true. On false it
	// has written nothing and called nothing, and proxyNative relays the refusal as it
	// came. Set by relayPassthroughTarget (/v1/messages and /v1/responses); nil on
	// every other relay.
	vendorFailover func(lost routing.Target, h http.Header, retryAfter time.Duration, release func()) bool
	// decisionsRewrite hands a decisions response to the buffered
	// relayDecisionsResponse instead of the streaming copier: set on every
	// translated /v1/decisions or /v1/systemone relay (the answer must be
	// rewritten into the client's dialect), and on a /v1/decisions or
	// /v1/systemone passthrough only for a token that opted into confidence
	// normalization. Nil on every other relay, which keeps them on the copier
	// byte for byte.
	decisionsRewrite *decisionsRewrite
	// foreignRetried marks the one retry proxyNative sends after a target refused
	// a replayed reasoning blob (peekForeignReasoningRefusal): set on that retry,
	// whose upstreamBody is the history without the opaque blobs, so a second
	// refusal is relayed rather than retried again.
	foreignRetried bool
}

// failNativeExchange answers a relay that ends before any upstream answer reached the
// client -- the upstream call failed, or a gone instance's refusal could not be moved
// to another instance -- with the gateway's error for err, and records its usage row
// against the relay's target, in the caller's billing unit and endpoint.
func (s *Server) failNativeExchange(w http.ResponseWriter, r *http.Request, ex nativeExchange, err error) {
	code := completionErrorCode(err)
	httpStatus := completionHTTPStatus(err)
	slog.Error("inference native passthrough failed", "path", r.URL.Path, "api_flavor", ex.req.APIFlavor, "model", ex.req.Model, "server", ex.serverName, "code", code, "err", err)
	body := writeCompletionErrorCaptured(w, err)
	s.recordUsage(ex.start, ex.token, ex.req, ex.target, provider.Response{}, code, "error", usageMeta{ReqPath: r.URL.Path, HTTPStatus: httpStatus, ContentType: jsonContentType, BillingUnit: billingUnitFor(ex.req.APIFlavor), Endpoint: ex.endpoint}, ex.id, buildCaptureInput(ex.capturing, ex.token.UserID, ex.token.Secret, r, ex.raw, w.Header(), body, httpStatus, ex.req.APIFlavor), nil)
}

// nativeExchange is the request-scoped state proxyNative COMPUTES once and then
// forwards to the helpers that finish the request — as opposed to nativeRelay
// above, which is what the caller handed in. req is the session-enriched
// inference.Request (its Model/RequestedModel/APIFlavor/Stream are copied
// verbatim from the relay's pfReq, so either answers the same flavor and model),
// endpoint the client endpoint the relay was built for (nativeRelay.endpoint,
// which req cannot carry: a flavor does not identify an endpoint, and
// recordUsage needs it to record the right ProviderPath), serverName the
// resolved server's display name, and start/id/capturing the per-request
// bookkeeping that every recordUsage + buildCaptureInput pair on this path
// needs.
//
// It exists so a helper that finishes a request on its own —
// relayImagesUpstreamError and its speech twin relaySpeechUpstreamError, which
// write the client's response AND record its usage row — can take that identity
// as one value instead of eight positional parameters.
type nativeExchange struct {
	token      auth.Token
	req        inference.Request
	target     routing.Target
	raw        []byte
	endpoint   sessionEndpoint
	serverName string
	start      time.Time
	id         string
	capturing  bool
}

// streamFirstByteBudget is how long a stream may stay silent before its FIRST byte:
// the idle timeout, which then governs every gap after it (nativeCopier.writeChunk
// re-arms the watchdog to idle on each chunk). A streamed audio request -- a
// transcription or a speech synthesis -- is the one stream that gets more: the larger
// of the application's own timeout (what a one-shot request of it is allowed end to end)
// and the idle timeout, coldStartBudget. Its first frame is its time to first token: a
// streaming model's cold start, or a model still loading, can run far past an idle
// timeout sized for a stream that is already flowing, and cutting it would turn a slow
// start into a failed request.
func streamFirstByteBudget(rel nativeRelay, idle time.Duration) time.Duration {
	if rel.endpoint == endpointTranscription || rel.endpoint == endpointSpeech {
		return coldStartBudget(rel.target, idle)
	}
	return idle
}

// nativeCopier bundles everything proxyNative's body-copy needs: the client
// writer (+ flusher/write-deadline controller), the idle watchdog to re-arm on
// activity, the bounded tee buffer feeding capture, the usage scanner fed
// independently of that buffer's cap (see usageScanner), for images
// only — the imgCounter fed the same way (see imagesDataCounter,
// images_handler.go) — for a streamed transcription only its event-stream
// scan (see transcriptionStreamScan), and for a streamed speech call only its
// audio scan (see speechStreamScan). Scanner, imgCounter, transcript and speech
// are nil-safe: a nativeCopier built without one — several tests here do, when
// they only care about the copy mechanics, and every non-images flavor never
// builds an imgCounter at all — simply skips that scan.
type nativeCopier struct {
	w        http.ResponseWriter
	rc       *http.ResponseController
	flusher  http.Flusher
	watchdog *time.Timer
	idle     time.Duration
	// respBuf is nil for a relay whose capture is not built from the raw bytes (a
	// streamed transcription's is the scan's transcript): nothing is teed then.
	respBuf    *bytes.Buffer
	capBytes   int
	scanner    *usageScanner
	imgCounter *imagesDataCounter
	// transcript is the scan of a streamed transcription's event stream (nil for every
	// other relay, like the two above). It is fed after each chunk has reached the
	// client, so it never delays a frame.
	transcript *transcriptionStreamScan
	// speech is the scan of a streamed speech call's body (nil for every other relay).
	// Fed like transcript, and told at a clean EOF that the upstream closed the body
	// (the raw shape's completion); an sglang-omni event stream is then ended with the
	// frame the scan asks for (endFrame).
	speech *speechStreamScan
	// speechWav measures a one-shot speech body for billing when the upstream sends no
	// duration header (nil for every other relay).
	speechWav *speechWavTally
	// agentErrors translates an agent-managed target's terminal error frame into
	// the client flavor's error event (nil for every other relay); run passes each
	// upstream chunk through it before writeChunk.
	agentErrors *agentStreamErrorFilter
	// written counts every body byte the client's writer took, past the capture
	// cap too (respBuf stops growing there), so a capture that does not store the
	// body can still say how large it was.
	written int64
}

// run streams the upstream body to the client chunk by chunk and returns the
// terminal copy error (nil on a clean EOF, unless the [DONE] it then writes to end
// an sglang-omni speech stream fails to reach the client). Extracted from proxyNative
// with the same read/write order and the same error precedence (a write error
// terminates before the read error is inspected); the one thing it adds is that end
// frame, written at a clean EOF and only for an sglang-omni speech event stream that
// asks for it (speechStreamScan.endFrame), so every other relay's bytes are exactly
// what proxyNative relayed before -- apart from a streamed relay to an agent-managed
// target, whose chunks pass through its agentStreamErrorFilter (relayChunk) and whose
// agent terminal error frame becomes the client flavor's error event. The deferred
// scanner.finish call runs exactly once no matter how run() returns, so the
// final frame — which, for a buffered non-streaming response, normally never
// gets its own trailing newline — is still scanned; see usageScanner.finish.
func (c *nativeCopier) run(body io.Reader) error {
	defer func() {
		c.scanner.finish(time.Now())
		c.transcript.finish()
		c.speech.finish()
	}()
	buf := make([]byte, 32*1024)
	for {
		n, readErr := body.Read(buf)
		if n > 0 {
			if writeErr := c.relayChunk(buf[:n]); writeErr != nil {
				return writeErr
			}
		}
		if readErr != nil {
			// A partial event the agent filter still holds when the body ends is
			// relayed as it stands, as the bytes before a read error always were.
			if held := c.agentErrors.flush(); len(held) > 0 {
				if writeErr := c.writeChunk(held); writeErr != nil {
					return writeErr
				}
			}
			if readErr != io.EOF {
				return readErr
			}
			// A clean close is the raw speech shape's completion, and the moment an
			// sglang-omni event stream, which ends at its done event, gets the [DONE] it
			// lacks (speechStreamScan.endFrame, ADR-103). The frame goes out through
			// writeChunk, so it is flushed and fed to the scan like any upstream byte;
			// a write that fails is the client going away, returned as the copy error.
			c.speech.cleanClose()
			if end := c.speech.endFrame(); end != nil {
				return c.writeChunk(end)
			}
			return nil
		}
	}
}

// relayChunk forwards one upstream chunk: straight to writeChunk, or, on a relay
// with an agent error filter, the bytes the filter releases. A chunk the filter
// holds whole still counts as upstream activity for the idle watchdog.
func (c *nativeCopier) relayChunk(chunk []byte) error {
	if c.agentErrors == nil {
		return c.writeChunk(chunk)
	}
	out := c.agentErrors.push(chunk)
	if len(out) == 0 {
		if c.watchdog != nil {
			c.watchdog.Reset(c.idle)
		}
		return nil
	}
	return c.writeChunk(out)
}

// writeChunk forwards one chunk to the client -- an upstream chunk, or the end frame
// the gateway itself writes to close an sglang-omni speech event stream (run), which
// takes the same path so it is flushed and scanned like the upstream's bytes: re-arm
// the idle watchdog + write deadline (streams only), write, flush (so SSE frames reach
// the client live),
// feed the usage scanner and (images only) the image-count scanner, and tee
// into the bounded respBuf. Both scanners are fed BEFORE the capture-cap check
// so their accounting never depends on the capture budget — that check bounds
// respBuf only, a separate, capture-only buffer with its own purpose (see
// usageScanner and imagesDataCounter).
func (c *nativeCopier) writeChunk(chunk []byte) error {
	if c.watchdog != nil {
		c.watchdog.Reset(c.idle)
		_ = c.rc.SetWriteDeadline(time.Now().Add(c.idle))
	}
	n, err := c.w.Write(chunk)
	c.written += int64(n)
	if err != nil {
		return err
	}
	if c.flusher != nil {
		c.flusher.Flush()
	}
	c.scanner.feed(chunk, time.Now())
	c.imgCounter.feed(chunk)
	c.transcript.feed(chunk)
	c.speech.feed(chunk)
	c.speechWav.feed(chunk)
	if c.respBuf != nil && c.respBuf.Len() <= c.capBytes {
		c.respBuf.Write(chunk)
	}
	return nil
}

// nativeTerminalStatus classifies a finished native-passthrough exchange into
// the (status, errorCode) pair recordUsage stores, with the same precedence
// the translate path uses: idle timeout > client disconnect > copy error >
// non-2xx upstream > success. Extracted verbatim from proxyNative —
// behavior-identical, including the log lines and their levels.
func (s *Server) nativeTerminalStatus(r *http.Request, upstreamStatus int, pfReq inference.Request, serverName string, idledOut bool, copyErr error, start time.Time) (string, string) {
	// The idle-timeout log line reports the configured watchdog interval, which
	// is always the server-wide streamIdleTimeout (proxyNative arms the watchdog
	// from exactly this value).
	idle := s.streamIdleTimeout
	status := "success"
	errorCode := ""
	upstreamOK := upstreamStatus >= 200 && upstreamStatus < 300
	clientGone := r.Context().Err() != nil && !idledOut
	switch {
	case idledOut:
		status = "error"
		errorCode = "provider.stream_idle_timeout"
		slog.Error("inference native passthrough idle timeout", "path", r.URL.Path, "api_flavor", pfReq.APIFlavor, "model", pfReq.Model, "server", serverName, "idle", idle.String())
	case clientGone:
		status = "error"
		errorCode = "provider.client_disconnected"
		slog.Debug("inference native passthrough client disconnected", "path", r.URL.Path, "api_flavor", pfReq.APIFlavor, "model", pfReq.Model, "server", serverName)
	case copyErr != nil:
		status = "error"
		errorCode = "provider.stream_copy_error"
		slog.Error("inference native passthrough copy error", "path", r.URL.Path, "api_flavor", pfReq.APIFlavor, "model", pfReq.Model, "server", serverName, "err", copyErr)
	case !upstreamOK:
		// The upstream error body was forwarded verbatim; just record the status.
		status = "error"
		errorCode = fmt.Sprintf("upstream.%d", upstreamStatus)
		slog.Warn("inference native passthrough upstream error", "path", r.URL.Path, "api_flavor", pfReq.APIFlavor, "model", pfReq.Model, "server", serverName, "status", upstreamStatus)
	default:
		slog.Debug("inference native passthrough ok", "path", r.URL.Path, "api_flavor", pfReq.APIFlavor, "model", pfReq.Model, "server", serverName, "status", upstreamStatus, "duration_ms", time.Since(start).Milliseconds())
	}
	return status, errorCode
}

// anthropicBetaHeader is the Anthropic opt-in header for beta API features. The
// value is a comma-separated token list (a client may also repeat the header).
const anthropicBetaHeader = "anthropic-beta"

// mergeAnthropicBeta returns the de-duplicated, order-stable union of the target's
// static anthropic-beta value (its tokens come first) and the client's header
// value(s): each value is split on commas, each token trimmed of surrounding
// whitespace, empty tokens dropped, and a token kept only the first time it
// appears (an exact, case-sensitive match). The result is comma-joined with no
// spaces, and is "" when neither side carries a token.
//
// The client's tokens are forwarded VERBATIM -- there is deliberately no allow-list
// (Anthropic's guidance is open-ended: a client may send any beta the API knows,
// including ones newer than this gateway). The merge only exists so a target that
// needs its own token (a subscription's oauth-2025-04-20) keeps it alongside the
// client's, once.
func mergeAnthropicBeta(static string, clientHeader []string) string {
	seen := make(map[string]struct{})
	var out []string
	add := func(list string) {
		for _, tok := range strings.Split(list, ",") {
			tok = strings.TrimSpace(tok)
			if tok == "" {
				continue
			}
			if _, dup := seen[tok]; dup {
				continue
			}
			seen[tok] = struct{}{}
			out = append(out, tok)
		}
	}
	add(static)
	for _, v := range clientHeader {
		add(v)
	}
	return strings.Join(out, ",")
}

// anthropicPassthroughHeaderOverrides returns the per-request upstream header
// overrides for a request relayed to target, keyed by the header name to Set on the
// upstream call. Today that is one entry: the client's anthropic-beta, merged with
// the target's static one (mergeAnthropicBeta), so a beta the client opted into
// (extended thinking interleaving, 1M context, ...) reaches Anthropic instead of
// being silently dropped.
//
// It answers nil -- change nothing -- unless target is an ANTHROPIC passthrough
// (Provider vendor_anthropic AND MessagesMode passthrough): the client's header is
// never forwarded to an OpenAI or self-hosted target, nor on a translate path (a
// translated request is the gateway's own rendering, which has no use for the
// client's beta). nil is also the answer when the client sent no beta token, so
// such a request goes out exactly as it did before this existed. The inbound
// anthropic-version is never forwarded: the version is pinned by the Anthropic
// client (the body format it relays is tied to it).
func anthropicPassthroughHeaderOverrides(target routing.Target, clientHeader http.Header) map[string]string {
	if target.Provider != routing.ProviderVendorAnthropic || target.MessagesMode != routing.EndpointModePassthrough {
		return nil
	}
	client := clientHeader.Values(anthropicBetaHeader)
	// Merged against an empty static value first purely to ask "does the client
	// carry any real token?" (blank, whitespace-only and comma-only values do
	// not); the real merge with the target's own beta follows below.
	if mergeAnthropicBeta("", client) == "" {
		return nil
	}
	static := strings.Join(headerValuesFold(target.ExtraHeaders, anthropicBetaHeader), ",")
	return map[string]string{anthropicBetaHeader: mergeAnthropicBeta(static, client)}
}

// headerValuesFold returns the values of every entry of m whose key equals name
// ignoring case, in sorted-key order (so the result is deterministic even for a
// map that spells one header two ways). Target.ExtraHeaders is a plain map, not an
// http.Header, so its keys carry whatever spelling their author used.
func headerValuesFold(m map[string]string, name string) []string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if strings.EqualFold(k, name) {
			out = append(out, m[k])
		}
	}
	return out
}

// rewriteModelField returns raw with its top-level "model" field set to
// providerModel. When a rewrite is needed the body is re-serialized, so it is
// VALUE-lossless (semantically identical JSON: every other field is preserved,
// numbers keep full precision via json.Number) but not byte-identical (keys may be
// reordered and <>& HTML-escaped) — harmless to any JSON parser. If providerModel
// is empty, the body is not a JSON object, or the model already matches, the
// ORIGINAL bytes are returned unchanged (a true no-op).
func rewriteModelField(raw []byte, providerModel string) []byte {
	if providerModel == "" {
		return raw
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return raw
	}
	if cur, _ := obj["model"].(string); cur == providerModel {
		return raw
	}
	obj["model"] = providerModel
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return out
}

// timingsPerTokenKey is llama.cpp's per-token timings request flag. With it set,
// the server attaches a top-level `timings` object to PARTIAL frames; without it
// only the terminal frame carries one. That object is the only thing that can put
// an upstream-reported tokens/sec on a running /v1/responses passthrough row.
// Measured for /v1/responses on ONE llama.cpp build, not a general guarantee: the
// frame counts and the without-flag replay are in §8.4.3 of
// docs/architecture/cross-cutting/telemetry-usage-observability.md.
const timingsPerTokenKey = "timings_per_token"

// injectTimingsPerToken returns the body with a top-level "timings_per_token": true
// added, and whether it actually added it. It is a pure function of its argument:
// the input slice is never written to, and an injected body is always a FRESH slice
// from json.Marshal. That matters at the call site — proxyNative hands the outgoing
// bytes to the transport, but reads the CLIENT's bytes again after the copy loop to
// build the payload capture, and rewriteModelField returns those same client bytes
// unchanged from its no-op branches. So an in-place edit here would reach the
// capture, which would then record a key the client never sent.
//
// The body is returned unchanged, with false, in three cases:
//
//   - It is not a JSON object, so the decode into map[string]any fails.
//   - It decodes to a nil map, which is what a bare `null` body does WITHOUT
//     reporting an error; assigning into that map would panic with "assignment to
//     entry in nil map". Nothing on this path can deliver such a body today —
//     sniffRoutingModel reads no model out of `null`, and handleOpenAIResponses
//     only reaches tryProxyNative for a non-empty model — but that guard lives in
//     inference_handlers.go, so this helper does not assume it. (rewriteModelField
//     has the same shape and relies on the same distant guard; changing it is not
//     part of this feature.)
//   - The key is ALREADY PRESENT at the top level, whatever its value. Presence,
//     not value: llama.cpp treats an explicit false exactly as it treats an absent
//     key -- measured, in §8.4.3 of
//     docs/architecture/cross-cutting/telemetry-usage-observability.md -- so a
//     client that sent false has made a choice, and overwriting it would
//     be the silent rewriting of a client request that this path refuses to do.
//
// A json.Marshal failure returns the body unchanged as well — a fourth `return raw,
// false`, left out of the list above because no value a JSON decode can put into
// the map is one json.Marshal rejects. rewriteModelField carries the same fallback.
//
// Deliberately NOT folded into rewriteModelField, which returns the original slice
// from three no-op branches — an empty providerModel, a body whose decode into
// map[string]any FAILS, and a provider model that already equals the body's model.
// The last is an ordinary configuration (the portal's model reconciliation writes
// the gateway and provider model names to the same string), so an injection placed
// below it would never fire for those mappings. A bare `null` is NOT one of the
// three: it decodes without error into a nil map, which is why rewriteModelField
// panics on it, exactly as the nil-map case above describes.
//
// Re-serialization costs what rewriteModelField's doc already concedes: key order
// changes and <>& are HTML-escaped. That is value-lossless to any JSON parser, and
// UseNumber keeps it lossless for numbers too — without it a literal such as
// 9007199254740993 would come back as 9007199254740992.
func injectTimingsPerToken(raw []byte) ([]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return raw, false
	}
	if obj == nil {
		return raw, false
	}
	if _, present := obj[timingsPerTokenKey]; present {
		return raw, false
	}
	obj[timingsPerTokenKey] = true
	out, err := json.Marshal(obj)
	if err != nil {
		return raw, false
	}
	return out, true
}

// parsePassthroughUsage best-effort extracts token counts (and, for the
// Responses shape, llama.cpp's own reported rate) from a proxied upstream
// response (stream or buffered) so the Activity view still shows tokens. It
// never fails: absent fields yield zero. Responses uses input_tokens/
// output_tokens on response.usage (or top-level for the buffered body), plus
// prompt_per_second/predicted_per_second from a sibling `timings` object
// llama.cpp attaches to the terminal response.completed frame — mirroring the
// Chat Completions shape (openai_compatible.go:97-100), where the SAME server
// bolts `timings` onto whatever JSON envelope it is already emitting, so the
// same top-level placement is assumed here. Anthropic uses message.usage
// (message_start) + top-level usage (message_delta) and carries no timings on
// any frame at all — see usageScanner.usage for its gateway-derived fallback.
//
// This single-shot form is a thin wrapper over mergePassthroughUsage plus the
// TotalTokens default, for a caller with the FULL body already in hand (the
// tests below). The native-passthrough response path itself no longer calls
// this directly — see usageScanner, which needs the merge step WITHOUT the
// default baked in, since it merges fragment by fragment as chunks arrive.
func parsePassthroughUsage(apiFlavor string, body []byte) inference.Usage {
	var u inference.Usage
	mergePassthroughUsage(&u, apiFlavor, body)
	finalizeTotalTokens(&u)
	return u
}

// mergePassthroughUsage scans body's usage/timings payload(s) for apiFlavor and
// merges each field into dst via a running MAX (never a sum, never a plain
// overwrite) — safe to call more than once, and safe to call with overlapping
// or repeated data, which is exactly what usageScanner (passthrough_usage_scan.go)
// does across a stream's chunks.
//
// It deliberately does NOT apply parsePassthroughUsage's "TotalTokens defaults
// to Input+Output" fallback. Anthropic in particular splits input tokens
// (message_start) from the final output tokens (message_delta) across
// DIFFERENT frames/fragments; defaulting per-fragment would let an early
// fragment's partial total (e.g. input-only, output not seen yet) get stuck as
// the running max instead of the true final sum once the later fragment's
// output tokens arrive. Callers finalize exactly once, after every fragment has
// been merged — see finalizeTotalTokens.
func mergePassthroughUsage(dst *inference.Usage, apiFlavor string, body []byte) {
	for _, payload := range jsonPayloads(body) {
		switch apiFlavor {
		case inference.APIFlavorOpenAIResponses:
			mergeResponsesUsage(dst, payload)
		case "anthropic_messages":
			mergeAnthropicUsage(dst, payload)
		case apiFlavorSystemOne:
			// A System One answer carries usage {input_tokens, output_tokens} in the
			// Responses spelling.
			mergeResponsesUsage(dst, payload)
		case apiFlavorOpenAIDecisions:
			// An OpenAI Decisions answer carries Responses-shaped usage, with
			// input_tokens_details.{cached_tokens, cache_write_tokens}.
			mergeResponsesUsage(dst, payload)
		}
	}
}

// mergeResponsesUsage is mergePassthroughUsage's "openai_responses" case,
// split out per-flavor: it applies one payload's usage/timings fields (if any)
// into dst via the same running-MAX merge.
func mergeResponsesUsage(dst *inference.Usage, payload []byte) {
	var m struct {
		Usage    *responsesUsage `json:"usage"`
		Response *struct {
			Usage *responsesUsage `json:"usage"`
		} `json:"response"`
		Timings *struct {
			PromptPerSecond    float64 `json:"prompt_per_second"`
			PredictedPerSecond float64 `json:"predicted_per_second"`
			PredictedN         int     `json:"predicted_n"`
			DraftN             int     `json:"draft_n"`
		} `json:"timings"`
	}
	if json.Unmarshal(payload, &m) != nil {
		return
	}
	for _, uu := range []*responsesUsage{m.Usage, nested(m.Response)} {
		if uu == nil {
			continue
		}
		takeMax(&dst.InputTokens, uu.InputTokens)
		takeMax(&dst.OutputTokens, uu.OutputTokens)
		takeMax(&dst.TotalTokens, uu.TotalTokens)
		// Responses input_tokens ALREADY includes the cached subset (OpenAI
		// semantics), so only the cached count is lifted out — InputTokens is
		// left untouched (matches the translate/chat path).
		takeMax(&dst.CachedTokens, uu.InputTokensDetails.CachedTokens)
		// cache_write_tokens is the prompt-cache WRITE subset of input_tokens,
		// reported by OpenAI Decisions (and absent from every other Responses
		// answer, which leaves it 0); lifted out the same way.
		takeMax(&dst.CacheWriteTokens, uu.InputTokensDetails.CacheWriteTokens)
	}
	if m.Timings != nil {
		takeMaxF(&dst.PromptPerSecond, m.Timings.PromptPerSecond)
		takeMaxF(&dst.TokensPerSecond, m.Timings.PredictedPerSecond)
		// predicted_n lands in its OWN field and never in OutputTokens or
		// TotalTokens. This function writes to TWO destinations -- scan's
		// per-frame scratch Usage, which the live column reads, and the
		// scanner's accumulator, which usage() hands recordUsage -- so whatever
		// is written here reaches the accumulator by construction. A separate
		// field is what makes that harmless: recordUsage assembles usage.Event
		// field by field and has no member for this one. See
		// inference.Usage.LiveOutputTokens for what would be rewritten
		// otherwise.
		takeMax(&dst.LiveOutputTokens, m.Timings.PredictedN)
		takeMax(&dst.DraftTokens, m.Timings.DraftN)
	}
}

// mergeAnthropicUsage is mergePassthroughUsage's "anthropic_messages" case,
// split out per-flavor: it applies one payload's usage fields (if any) into
// dst via the same running-MAX merge.
func mergeAnthropicUsage(dst *inference.Usage, payload []byte) {
	var m struct {
		Usage   *anthropicUsage `json:"usage"`
		Message *struct {
			Usage *anthropicUsage `json:"usage"`
		} `json:"message"`
	}
	if json.Unmarshal(payload, &m) != nil {
		return
	}
	for _, uu := range []*anthropicUsage{m.Usage, nestedAnthropic(m.Message)} {
		if uu == nil {
			continue
		}
		// Anthropic reports input_tokens EXCLUDING the prompt-cache tokens
		// (cache reads + creations are separate buckets). The canonical
		// inference.Usage uses OpenAI semantics where InputTokens INCLUDES the
		// cached subset (see compat.AnthropicInputTokens, the inverse), so the
		// cache buckets are folded back in — keeping the value consistent with
		// the translate path for the same prompt.
		takeMax(&dst.InputTokens, uu.InputTokens+uu.CacheReadInputTokens+uu.CacheCreationInputTokens)
		takeMax(&dst.OutputTokens, uu.OutputTokens)
		takeMax(&dst.CachedTokens, uu.CacheReadInputTokens)
		takeMax(&dst.CacheWriteTokens, uu.CacheCreationInputTokens)
	}
}

// takeMax and takeMaxF implement mergePassthroughUsage's running-MAX merge
// (never a sum, never a plain overwrite) for int and float64 fields
// respectively. Neither closes over anything, so they are plain functions
// shared by mergeResponsesUsage and mergeAnthropicUsage rather than per-call
// closures.
func takeMax(d *int, v int) {
	if v > *d {
		*d = v
	}
}

func takeMaxF(d *float64, v float64) {
	if v > *d {
		*d = v
	}
}

// finalizeTotalTokens fills TotalTokens from Input+Output when the upstream
// reported no explicit total. Applied exactly ONCE, after every usage fragment
// for a response has been merged — see mergePassthroughUsage's doc comment for
// why this cannot happen per-fragment without corrupting an incremental scan.
func finalizeTotalTokens(u *inference.Usage) {
	if u.TotalTokens == 0 {
		u.TotalTokens = u.InputTokens + u.OutputTokens
	}
}

type responsesUsage struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	TotalTokens        int `json:"total_tokens"`
	InputTokensDetails struct {
		// CachedTokens is the prompt-cache-served subset of input_tokens (OpenAI
		// Responses reports it under input_tokens_details; input_tokens already
		// includes it).
		CachedTokens int `json:"cached_tokens"`
		// CacheWriteTokens is the prompt-cache-write subset of input_tokens
		// (OpenAI Decisions reports it beside cached_tokens).
		CacheWriteTokens int `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
}

type anthropicUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	// CacheReadInputTokens / CacheCreationInputTokens are Anthropic's prompt-cache
	// buckets, reported SEPARATELY from (and not included in) input_tokens.
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

func nested(r *struct {
	Usage *responsesUsage `json:"usage"`
},
) *responsesUsage {
	if r == nil {
		return nil
	}
	return r.Usage
}

func nestedAnthropic(m *struct {
	Usage *anthropicUsage `json:"usage"`
},
) *anthropicUsage {
	if m == nil {
		return nil
	}
	return m.Usage
}

// jsonPayloads returns the JSON objects to inspect for usage: every SSE `data:`
// line's payload when the body is an event stream, otherwise the whole body as a
// single payload. SSE detection is per-line (a line that *starts* with `data:`) so
// a buffered JSON body that merely contains the substring "data:" inside a string
// value (a data URI, "metadata:", …) is correctly treated as one JSON object, not
// mistaken for an event stream. (A JSON "data" key serializes as `"data":`, which
// never matches the `data:` line prefix.)
func jsonPayloads(body []byte) [][]byte {
	var payloads [][]byte
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		payload, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		payload = strings.TrimSpace(payload)
		if payload == "" || payload == "[DONE]" {
			continue
		}
		payloads = append(payloads, []byte(payload))
	}
	if len(payloads) == 0 {
		return [][]byte{body}
	}
	return payloads
}
