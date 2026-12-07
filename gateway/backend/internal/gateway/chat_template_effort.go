// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import "op-ai-gateway/internal/routing"

// targetUsesChatTemplateKwargs reports whether the resolved target is a
// covered reasoning backend: llama.cpp or vLLM, whether registered directly or
// launched by an agent-managed runtime, and llama-swap, which fronts
// llama-server (or vLLM), forwards chat_template_kwargs and is probed through
// its {model} /props path -- all three honor
// chat_template_kwargs.reasoning_effort -- and Strata, direct or
// agent-managed, which reads the top-level reasoning_effort on its chat path
// and the client's own field on native passthrough
// (routing.KindRewritesEffortInPlace). These targets carry per-model
// reasoning levels (a Strata mapping without a row the built-in Strata set,
// routing.BuiltinReasoningForKind); every other target keeps its own effort
// behaviour.
//
// The kind under test is the EFFECTIVE upstream kind, found the same way
// wantsResponsesLiveTimings finds it: target.Provider for an ordinary
// application, and target.LiveProgressSpecType -- the resolved spec's
// routing.EffectiveRuntimeSpecType, filled by routing.Resolver.targetFrom for a
// server_agent mapping only -- when Provider is the literal "server_agent",
// which says nothing about what actually serves. Both reads are load-bearing:
// a DIRECT llama.cpp or vLLM application has an empty LiveProgressSpecType, so
// testing that field alone would miss it.
//
// Membership lives in routing.KindUsesChatTemplateKwargs, shared with the
// app-health /props probe that writes the levels, so the request path and the
// probe cannot disagree about which mappings have them. It is exact string
// equality, not a substring or family match: ollama, TGI, custom runtimes,
// generic providers and the vendor APIs do not read the kwarg. This is NOT
// routing.LiveTimingsCapableKind: that is a different policy (which upstreams
// accept llama.cpp's live-progress parameters). The equality relies on
// routing.RuntimeSpecTypeLlamaCpp, routing.RuntimeSpecTypeVLLM and
// routing.RuntimeSpecTypeStrata spelling the same strings as
// routing.ProviderLlamaCPP, routing.ProviderVLLM and routing.ProviderStrata,
// which TestChatTemplateKwargsKindsShareOneStringAcrossBothVocabularies pins.
func targetUsesChatTemplateKwargs(target routing.Target) bool {
	return routing.KindUsesChatTemplateKwargs(targetReasoningKind(target))
}

// targetTakesTopLevelNoneForOff reports whether off is sent to the target with
// the top-level reasoning_effort "none" beside enable_thinking=false: a
// llama.cpp kind, direct or agent-managed (routing.KindTakesTopLevelNoneForOff).
func targetTakesTopLevelNoneForOff(target routing.Target) bool {
	return routing.KindTakesTopLevelNoneForOff(targetReasoningKind(target))
}

// targetReasoningKind is the target's effective upstream kind as described on
// targetUsesChatTemplateKwargs: target.Provider, or the resolved spec type for
// a server_agent mapping.
func targetReasoningKind(target routing.Target) string {
	if target.Provider == routing.ProviderServerAgent {
		return target.LiveProgressSpecType
	}
	return target.Provider
}
