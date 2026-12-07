// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"log/slog"
	"op-ai-gateway/internal/routing"
)

// reasoningFor returns the reasoning levels the routed mapping offers
// (target.RouteID is the mapping id): its row, a row with empty Levels being
// the operator's explicit "no reasoning". Without a row -- never probed, reset
// to automatic, or no store or mapping id to read one by -- it is the target
// kind's built-in setting (routing.BuiltinReasoningForKind: Strata's levels,
// no default) where there is one, and not-ok otherwise. A failed read is
// not-ok whatever the kind: it cannot rule out a manual "kein Reasoning" row.
// The caller treats every not-ok answer like empty levels: the requested
// effort is dropped, never forwarded unmapped.
//
// Not cached. The read is one primary-key lookup (about 10 µs on SQLite), the
// request path already makes a couple of dozen routing reads per request, and
// it runs only for a covered target: on the translate path when the request
// carries an effort, on native passthrough for every JSON relay (the body is
// parsed after the read). Reading it live means an operator's manual change
// applies to the very next request.
func (s *Server) reasoningFor(ctx context.Context, target routing.Target) (routing.ReasoningSetting, bool) {
	if s.Routes == nil || target.RouteID == "" {
		return routing.BuiltinReasoningForKind(targetReasoningKind(target))
	}
	rs, ok, err := s.Routes.MappingReasoning(ctx, target.RouteID)
	if err != nil {
		slog.Warn("reading the mapping's reasoning levels failed; the requested effort is dropped", "mapping", target.RouteID, "err", err)
		return routing.ReasoningSetting{}, false
	}
	if !ok {
		return routing.BuiltinReasoningForKind(targetReasoningKind(target))
	}
	return rs, true
}
