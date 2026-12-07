// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"log/slog"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/routing"
)

// applyReasoningPolicy turns the reasoning effort a client requested into what
// the routed target is sent, once routing has picked the mapping.
//
// A covered target (targetUsesChatTemplateKwargs: llama.cpp, vLLM, llama-swap,
// Strata, direct or agent-managed) carries per-mapping reasoning levels (a
// Strata mapping without a row the built-in Strata set, see reasoningFor):
//
//   - levels set: routing.ResolveReasoningLevel picks the level -- the
//     request (after the kind's routing.KindRequestAlias: Strata reads
//     minimal as off) mapped onto the levels (exact match, off without an off level
//     to the lowest level, else the nearest level, the higher one on a tie),
//     or, when nothing is requested or the request is no known level, the
//     mapping's default. It is sent through chat_template_kwargs
//     (ReasoningEffortViaTemplateKwargs); off to a llama.cpp kind also carries
//     the top-level "none" (ReasoningOffTopLevelNone; Strata, like vLLM and
//     llama-swap, gets the kwargs enable_thinking=false alone, its documented
//     off switch). With neither a usable
//     request nor a default nothing is sent, so the backend's own default
//     applies.
//   - no levels (explicit "none", never probed without a built-in setting, or
//     an unreadable row): the
//     effort is dropped, so a value the backend does not know can never make
//     it fail.
//
// The row is read for every request to a covered target, with or without an
// effort, because a default can apply to either (one primary-key read; see
// reasoningFor).
//
// Every other target keeps its behaviour from before efforts were read from
// every format: an effort from the chat `reasoning_effort` or the Anthropic
// output_config / thinking is cleared (those fields were not read for it, and
// forwarding them would change vendor cost and behaviour), while a Responses
// `reasoning.effort` and an internally set effort (decision emulation, which
// clears its own off-scope effort) are left as they are.
//
// Like applyAnthropicCachePolicy it is handed the UPSTREAM copy of the request,
// so neither the mapping nor the clear leaks into what is echoed back or
// recorded in usage. The token's claude_effort_compatibility switch plays no
// part.
func (s *Server) applyReasoningPolicy(ctx context.Context, target routing.Target, req *inference.Request) {
	if !targetUsesChatTemplateKwargs(target) {
		switch req.ReasoningEffortSource {
		case inference.ReasoningEffortSourceChat, inference.ReasoningEffortSourceAnthropic:
			req.ReasoningEffort = ""
		}
		return
	}
	requested := req.ReasoningEffort
	req.ReasoningEffort = ""
	rs, ok := s.reasoningFor(ctx, target)
	if !ok {
		return
	}
	applied, ok := routing.ResolveReasoningLevel(routing.KindRequestAlias(targetReasoningKind(target), requested), rs)
	if !ok {
		return
	}
	req.ReasoningEffort = applied
	req.ReasoningEffortViaTemplateKwargs = true
	req.ReasoningOffTopLevelNone = applied == reasoningLevelOff && targetTakesTopLevelNoneForOff(target)
	logReasoningMapping(requested, applied, target.RouteID, req.Model)
}

// reasoningLevelOff is the canonical "thinking off" level.
const reasoningLevelOff = "off"

// logReasoningMapping writes the one structured debug line for a request whose
// effort the gateway changed -- mapped onto another level, or a default applied
// where none was requested. The requested effort is logged as
// routing.ReasoningLogLevel gives it (canonical, "unset" or "unknown"), never
// as the raw client string.
func logReasoningMapping(requested, applied, mapping, model string) {
	logged := routing.ReasoningLogLevel(requested)
	if logged == applied {
		return
	}
	slog.Debug("reasoning effort mapped onto the mapping's levels", "requested", logged, "applied", applied, "mapping", mapping, "model", model)
}
