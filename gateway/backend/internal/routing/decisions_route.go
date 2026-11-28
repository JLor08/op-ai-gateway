// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

// DecisionsPassthroughCapableKind reports whether an application type or runtime
// spec type can serve POST /v1/decisions natively. llama-server has no such
// route (ADR-098). The vLLM Semantic Router's /v1/decisions is its alias of
// System One, not the OpenAI shape (ADR-099), so an OpenAI-shaped body must
// never be passed through to it. Every other kind may (the probe decides per
// model). Strata has no /v1/decisions either. ProviderLlamaCPP ==
// RuntimeSpecTypeLlamaCpp, ProviderVllmSR == RuntimeSpecTypeVllmSR and
// ProviderStrata == RuntimeSpecTypeStrata, so one comparison covers both
// vocabularies.
func DecisionsPassthroughCapableKind(kind string) bool {
	return kind != ProviderLlamaCPP && kind != ProviderVllmSR && kind != ProviderStrata
}

// DecisionEmulationCapableKind reports whether a mapping of the effective
// upstream kind (the runtime spec type for a server_agent mapping with a spec,
// else the application type) may answer a decision request by emulation on
// its chat model (#380): a stored emulate decisions or systemone mode routes
// there. The kinds are the self-hosted chat engines that take an
// OpenAI-compatible response_format (or Ollama's format): the application
// types vllm, llama_cpp, llama_swap, litellm and ollama, and the runtime spec
// types vllm, llama_cpp, sglang, tgi, ollama and custom (ProviderVLLM ==
// RuntimeSpecTypeVLLM, ProviderLlamaCPP == RuntimeSpecTypeLlamaCpp and
// ProviderOllama == RuntimeSpecTypeOllama, so one switch covers both
// vocabularies). Every other kind is not: vllm_sr and strata, the image and
// audio servers, sglang_omni (a multimodal server whose structured-output
// support is not established), mock, server_agent itself (a server_agent
// mapping without a spec has no engine to name), and every vendor type
// (vendor accounts keep the account switch, withVendorDecisionEmulation).
func DecisionEmulationCapableKind(kind string) bool {
	switch kind {
	case ProviderVLLM, ProviderLlamaCPP, ProviderLlamaSwap, ProviderLiteLLM, ProviderOllama,
		string(RuntimeSpecTypeSGLang), string(RuntimeSpecTypeTGI), string(RuntimeSpecTypeCustom):
		return true
	}
	return false
}

// EffectiveDecisionsRoute computes the concrete route of an OpenAI Decisions
// request from the effective decisions mode and the mapping's two verdicts
// (ADR-098): decision (System One yes) and decisionOpenAI (native /v1/decisions
// yes). A blank mode behaves as auto.
//
//   - disabled: (disabled, true); the caller answers the endpoint-disabled error.
//   - auto: passthrough when the mapping answers /v1/decisions natively, else
//     translate when it answers System One, else no route.
//   - translate: translate, ok only with the decision verdict.
//   - passthrough: passthrough, ok only with the decision_openai verdict.
//   - emulate (#380): (emulate, DecisionEmulationCapableKind(kind)), verdicts
//     ignored: the mapping answers by emulation on its chat model. The route
//     functions stay token-free; every caller that admits or lists a mapping
//     additionally requires the token's DecisionsEmulation opt-in for it.
//
// kind is the effective upstream kind (the runtime spec type for a server_agent
// mapping with a spec, else the application type). For a kind that is not
// DecisionsPassthroughCapableKind a decisionOpenAI verdict is ignored, so auto
// resolves to translate, and a forced passthrough (a stale row; the save guards
// refuse it) is not ok rather than sent to an upstream that cannot parse it.
//
// ok == false means the mapping has no verdict for the route; the handler
// answers routing.model_not_capable.
func EffectiveDecisionsRoute(kind string, mode EndpointMode, decision, decisionOpenAI bool) (route EndpointMode, ok bool) {
	if !DecisionsPassthroughCapableKind(kind) {
		decisionOpenAI = false
	}
	switch mode {
	case EndpointModeDisabled:
		return EndpointModeDisabled, true
	case EndpointModeEmulate:
		return EndpointModeEmulate, DecisionEmulationCapableKind(kind)
	case EndpointModeTranslate:
		return EndpointModeTranslate, decision
	case EndpointModePassthrough:
		return EndpointModePassthrough, decisionOpenAI
	default: // auto and blank
		switch {
		case decisionOpenAI:
			return EndpointModePassthrough, true
		case decision:
			return EndpointModeTranslate, true
		}
		return "", false
	}
}

// EffectiveSystemOneRoute is EffectiveDecisionsRoute's twin for POST
// /v1/systemone (ADR-100): the concrete route from the effective systemone mode
// and the mapping's two verdicts, decision (System One yes) and decisionOpenAI
// (native /v1/decisions yes). A blank mode behaves as auto.
//
//   - disabled: (disabled, true); the caller answers the endpoint-disabled error.
//   - passthrough: passthrough, ok only with the decision verdict.
//   - translate: translate (System One in, the OpenAI Decisions upstream), ok
//     only with the decisionOpenAI verdict on a DecisionsPassthroughCapableKind.
//   - auto: passthrough when the mapping answers System One, else translate when
//     it answers /v1/decisions on a capable kind, else no route.
//   - emulate: (emulate, DecisionEmulationCapableKind(kind)), as for
//     EffectiveDecisionsRoute.
//
// kind is the effective upstream kind, as for EffectiveDecisionsRoute. For a
// kind that is not DecisionsPassthroughCapableKind a decisionOpenAI verdict is
// ignored, so a stale translate row there (the save guards refuse it) is not ok
// rather than sent to an upstream that cannot parse it.
func EffectiveSystemOneRoute(kind string, mode EndpointMode, decision, decisionOpenAI bool) (route EndpointMode, ok bool) {
	if !DecisionsPassthroughCapableKind(kind) {
		decisionOpenAI = false
	}
	switch mode {
	case EndpointModeDisabled:
		return EndpointModeDisabled, true
	case EndpointModeEmulate:
		return EndpointModeEmulate, DecisionEmulationCapableKind(kind)
	case EndpointModePassthrough:
		return EndpointModePassthrough, decision
	case EndpointModeTranslate:
		return EndpointModeTranslate, decisionOpenAI
	default: // auto and blank
		switch {
		case decision:
			return EndpointModePassthrough, true
		case decisionOpenAI:
			return EndpointModeTranslate, true
		}
		return "", false
	}
}

// DecisionRouteExists reports whether a mapping of the effective upstream kind
// has a route for a decision request of fineFlavor: EffectiveSystemOneRoute
// over systemOneMode for /v1/systemone (the coarse decisions flavor),
// EffectiveDecisionsRoute over decisionsMode for /v1/decisions
// (openai_decisions), each over the decision and decisionOpenAI verdicts. A
// disabled mode is a route here (the endpoint-disabled answer is a separate
// gate), and so is an emulate mode on a DecisionEmulationCapableKind: this rule
// is token-free, and a caller that admits or lists the mapping for a token
// also requires the token's opt-in when the route is emulate (candidateCapable,
// MappingServesDecisionEndpoint). Any other flavor is not a decision request
// and is true. It is the one rule the resolver's candidate filter
// (decisionRouteServes) and the portal's unknown-model redirect share.
func DecisionRouteExists(fineFlavor, kind string, systemOneMode, decisionsMode EndpointMode, decision, decisionOpenAI bool) bool {
	var ok bool
	switch fineFlavor {
	case APIFlavorDecisions:
		_, ok = EffectiveSystemOneRoute(kind, systemOneMode, decision, decisionOpenAI)
	case APIFlavorOpenAIDecisions:
		_, ok = EffectiveDecisionsRoute(kind, decisionsMode, decision, decisionOpenAI)
	default:
		return true
	}
	return ok
}

// DecisionEndpointMode is the effective mode a decision request of fineFlavor
// reads: systemOneMode for /v1/systemone (the coarse decisions flavor),
// decisionsMode for /v1/decisions (openai_decisions). ok is false for any
// other flavor.
func DecisionEndpointMode(fineFlavor string, systemOneMode, decisionsMode EndpointMode) (mode EndpointMode, ok bool) {
	switch fineFlavor {
	case APIFlavorDecisions:
		return systemOneMode, true
	case APIFlavorOpenAIDecisions:
		return decisionsMode, true
	}
	return "", false
}
