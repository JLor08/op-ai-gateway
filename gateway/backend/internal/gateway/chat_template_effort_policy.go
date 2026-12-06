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
// direct or agent-managed) carries per-mapping reasoning levels:
//
//   - levels set: the request is mapped onto them (routing.MapReasoningLevel:
//     exact match, off without an off level to the lowest level, else the
//     nearest level, the higher one on a tie) and sent through
//     chat_template_kwargs (ReasoningEffortViaTemplateKwargs). A request that
//     is no known level is dropped, so the model default applies.
//   - no levels (explicit "none", never probed, or an unreadable row): the
//     effort is dropped, so a value the backend does not know can never make
//     it fail.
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
	if req.ReasoningEffort == "" {
		return
	}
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
	if !ok || len(rs.Levels) == 0 {
		return
	}
	applied, ok := routing.MapReasoningLevel(requested, rs.Levels)
	if !ok {
		return
	}
	req.ReasoningEffort = applied
	req.ReasoningEffortViaTemplateKwargs = true
	if normalized, _ := routing.NormalizeReasoningLevel(requested); normalized != applied {
		slog.Debug("reasoning effort mapped onto the mapping's levels", "requested", requested, "applied", applied, "mapping", target.RouteID, "model", req.Model)
	}
}
