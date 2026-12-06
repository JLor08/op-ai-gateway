// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"log/slog"
	"op-ai-gateway/internal/routing"
)

// reasoningFor returns the reasoning levels the routed mapping offers
// (target.RouteID is the mapping id). ok is false when the mapping has no
// reasoning row (never probed, or reset to automatic), when there is no store,
// and when the read fails; a row with empty Levels is the operator's explicit
// "no reasoning". The caller treats every not-ok answer like empty levels: the
// requested effort is dropped, never forwarded unmapped.
//
// Not cached. The read is one primary-key lookup (about 10 µs on SQLite), the
// request path already makes a couple of dozen routing reads per request, and
// it runs only for a covered target: on the translate path when the request
// carries an effort, on native passthrough for every JSON relay (the body is
// parsed after the read). Reading it live means an operator's manual change
// applies to the very next request.
func (s *Server) reasoningFor(ctx context.Context, target routing.Target) (routing.ReasoningSetting, bool) {
	if s.Routes == nil || target.RouteID == "" {
		return routing.ReasoningSetting{}, false
	}
	rs, ok, err := s.Routes.MappingReasoning(ctx, target.RouteID)
	if err != nil {
		slog.Warn("reading the mapping's reasoning levels failed; the requested effort is dropped", "mapping", target.RouteID, "err", err)
		return routing.ReasoningSetting{}, false
	}
	return rs, ok
}
