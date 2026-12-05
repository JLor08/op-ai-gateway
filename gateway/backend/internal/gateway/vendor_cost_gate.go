// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"slices"
	"time"
)

// Vendor cost limits are enforced once routing knows the serving vendor account
// (design spec 2026-12-05 §4.3). resolveTarget runs vendorCostGate on every
// target it resolves, so every inference path that can be served by a vendor
// account is covered by the one seam. A self-hosted target is never checked.
//
// The gate reads the limits that apply to the principal on the target's account
// (portal.API.VendorLimitsFor: the principal's vendor budget, the account's
// per-user cap, the account's total cap; cached there) and acts on the first
// blocked one in the order budget, per_user, total:
//
//   - budget: the principal's vendor cost is capped, not its use. The request is
//     resolved again with every vendor account skipped
//     (inference.Request.SkipVendorAccounts); a self-hosted target of the same
//     model serves it. Otherwise it is refused.
//   - per_user or total on a group member: the request is resolved again with the
//     member excluded (withExcludedVendorAccount), and only another member of the
//     SAME group that is not excluded is accepted, as in the 429 failover
//     (vendorGroupFailover). The re-resolve probes first (nextVendorGroupMember),
//     so a group out of members is refused at once and leaves no affinity pin or
//     demand signal behind; that member is checked in turn. Each round excludes
//     one more distinct account, so the loop ends within the group's size. When no
//     member is left the request is refused. It never falls through to another
//     account or to a self-hosted model.
//   - per_user or total on a single account: refused, no fallback.
//
// A reading whose spend could not be read (Failed) never blocks, and an error
// from VendorLimitsFor (a limit configuration that could not be read) lets the
// request through without readings: the check fails open.

// codeLimitVendorCostExceeded is API surface: clients branch on it.
const codeLimitVendorCostExceeded = "limit.vendor_cost_exceeded"

// VendorCostLimitError is the refusal of a request whose vendor cost limit is
// used up past its tolerance and which has no allowed target left. Kind is the
// blocking limit's kind and Reading its reading (period and reset). Operator is
// set when the caller operates the blocked account (its owner or a community
// manager, vendorAccountOperator); it is asked only for an account total, the one
// account limit an operator is subject to and can raise.
type VendorCostLimitError struct {
	Kind     portal.VendorLimitKind
	Reading  portal.VendorLimitReading
	Operator bool
}

func (e *VendorCostLimitError) Error() string {
	return codeLimitVendorCostExceeded + ": " + e.Message()
}

// Message is the refusal sentence the client is shown (vendorCostLimitMessage).
func (e *VendorCostLimitError) Message() string {
	return vendorCostLimitMessage(e.Kind, e.Operator)
}

// vendorCostLimitMessage is the refusal sentence of a block of kind. It names
// the limit and whom to ask, never an amount: another user's spend must not
// leak through it. An operator of the account blocked by its total is told to
// raise it in the account's limits instead of asking the owner. A kind this
// gateway does not know gets a neutral sentence.
func vendorCostLimitMessage(kind portal.VendorLimitKind, operator bool) string {
	switch kind {
	case portal.VendorLimitBudget:
		return "vendor cost budget exceeded; ask your gateway administrator to raise it"
	case portal.VendorLimitPerUser:
		return "your share of this vendor account is used up; ask the account owner to raise it"
	case portal.VendorLimitTotal:
		if operator {
			return "this vendor account's cost limit is reached; raise it in the account's limits"
		}
		return "this vendor account's cost limit is reached; ask the account owner to raise it"
	default:
		return "a vendor cost limit is reached; ask your gateway administrator"
	}
}

// vendorLimitRank orders the kinds for the choice of the blocking reading:
// budget, per_user, total, then any kind this gateway does not know.
func vendorLimitRank(kind portal.VendorLimitKind) int {
	switch kind {
	case portal.VendorLimitBudget:
		return 0
	case portal.VendorLimitPerUser:
		return 1
	case portal.VendorLimitTotal:
		return 2
	default:
		return 3
	}
}

// blockingVendorReading returns the blocked reading that decides the request:
// among the blocked readings that did not fail, the first in the order budget,
// per_user, total, unknown. ok is false when none blocks.
func blockingVendorReading(readings []portal.VendorLimitReading) (portal.VendorLimitReading, bool) {
	var best portal.VendorLimitReading
	found := false
	for _, r := range readings {
		if r.Failed || r.Status != portal.VendorLimitBlocked {
			continue
		}
		if !found || vendorLimitRank(r.Kind) < vendorLimitRank(best.Kind) {
			best, found = r, true
		}
	}
	return best, found
}

// reResolvePassesThrough reports whether err, from one of the gate's re-resolves,
// is answered as itself rather than as the cost refusal: an admission queue that
// timed out or is full, or a context that ended (canceled or past its deadline).
// Only "no target" (any other routing error) and "a vendor target again" mean
// the request is refused for its cost limit. The admission errors come from the
// budget fallback's self-hosted resolve; a group member's probe never parks
// (nextVendorGroupMember).
func reResolvePassesThrough(err error) bool {
	return errors.Is(err, routing.ErrAdmissionQueueTimeout) || errors.Is(err, routing.ErrAdmissionQueueFull) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// vendorLimitsReadWarnInterval throttles the gate's "limits could not be read"
// Warn to one per account per interval: a failed configuration read is cached
// only briefly in the portal, and every request during an outage reads that
// cached failure.
const vendorLimitsReadWarnInterval = time.Minute

// shouldLogVendorLimitsReadFailure reports whether the gate logs a failed limits
// read for accountID at now (warnThrottle, ttlcache.go).
func (s *Server) shouldLogVendorLimitsReadFailure(accountID string, now time.Time) bool {
	return s.vendorLimitsWarn.ShouldLog(accountID, now, vendorLimitsReadWarnInterval)
}

// vendorCostGate checks target, as resolved for req, against the vendor cost
// limits of token's principal (see the comment at the top of this file). It
// returns the target that serves the request -- target itself, another member of
// its group, or a self-hosted target -- with the readings of that target's
// account (nil for a self-hosted one), or an error: a *VendorCostLimitError, or
// an admission or context error of a re-resolve (reResolvePassesThrough). token
// is passed to VendorLimitsFor as it is; that derives user or service from it.
//
// When every member of a group is blocked, the refusal names the kind that
// blocked the first account the request resolved to.
func (s *Server) vendorCostGate(ctx context.Context, token *auth.Token, req inference.Request, target routing.Target) (routing.Target, []portal.VendorLimitReading, error) {
	if target.VendorAccountID == "" || s.Portal == nil {
		return target, nil, nil
	}
	next := req
	var first *VendorCostLimitError
	for {
		readings, err := s.Portal.VendorLimitsFor(ctx, *token, target.VendorAccountID)
		if err != nil {
			s.logVendorLimitsReadFailure(target, req, err)
			return target, nil, nil
		}
		blocked, ok := blockingVendorReading(readings)
		if !ok {
			return target, readings, nil
		}
		refusal := s.newVendorCostRefusal(ctx, token, target, blocked, first == nil)
		if first == nil {
			first = refusal
		}
		switch blocked.Kind {
		case portal.VendorLimitBudget:
			return s.vendorBudgetFallback(ctx, token, req, target, refusal)
		case portal.VendorLimitPerUser, portal.VendorLimitTotal:
			// Handled below: another member of the group, or a refusal.
		default:
			// A kind this gateway does not know: refused, with no fallback.
			slog.Info("vendor cost limit of an unknown kind reached; refusing the request", "kind", blocked.Kind, "account", target.VendorAccountID, "model", req.Model)
			return routing.Target{}, nil, refusal
		}
		if target.VendorGroupID == "" {
			slog.Info("vendor cost limit reached; refusing the request", "kind", blocked.Kind, "account", target.VendorAccountID, "model", req.Model)
			return routing.Target{}, nil, refusal
		}
		next = withExcludedVendorAccount(next, target.VendorAccountID)
		member, err := s.nextVendorGroupMember(ctx, token, next, target, first)
		if err != nil {
			return routing.Target{}, nil, err
		}
		slog.Debug("vendor cost limit reached; moving to the next group member", "kind", blocked.Kind, "group", target.VendorGroupID, "lost", target.VendorAccountID, "account", member.VendorAccountID, "model", req.Model)
		target = member
	}
}

// newVendorCostRefusal is the refusal for the blocked reading of target's
// account. Only the first refusal of a request can reach the client with an
// account total's sentence (a later member's ends in the first), so only it
// (isFirst) asks who operates the account.
func (s *Server) newVendorCostRefusal(ctx context.Context, token *auth.Token, target routing.Target, blocked portal.VendorLimitReading, isFirst bool) *VendorCostLimitError {
	refusal := &VendorCostLimitError{Kind: blocked.Kind, Reading: blocked}
	if isFirst && blocked.Kind == portal.VendorLimitTotal {
		refusal.Operator = s.vendorAccountOperator(ctx, *token, target)
	}
	return refusal
}

// logVendorLimitsReadFailure Warns, throttled per account, that the limits of
// target's account could not be read and the request is allowed.
func (s *Server) logVendorLimitsReadFailure(target routing.Target, req inference.Request, err error) {
	if s.shouldLogVendorLimitsReadFailure(target.VendorAccountID, time.Now()) {
		slog.Warn("vendor cost limits could not be read; allowing the request", "account", target.VendorAccountID, "model", req.Model, "err", err)
	}
}

// nextVendorGroupMember re-resolves next (which excludes the accounts already
// lost) for another member of target's group: first as a probe
// (probeOtherGroupMember), which never waits in an admission queue, pins or signals
// demand, then for real only when the probe found a member. A group that has run out
// of members is therefore refused with first, the refusal of the first account, at
// once -- never by the admission timeout of a self-hosted mapping of the same name --
// and without side effects. An admission or context error of either resolve is
// returned as it is (reResolvePassesThrough); the probe can only end with a context
// error, the real resolve of an accepted probe parks only when the routing changed in
// between (fallback_only, a self-hosted route that appeared).
func (s *Server) nextVendorGroupMember(ctx context.Context, token *auth.Token, next inference.Request, target routing.Target, first *VendorCostLimitError) (routing.Target, error) {
	found, err := s.probeOtherGroupMember(ctx, *token, next, target.VendorGroupID)
	if reResolvePassesThrough(err) {
		return routing.Target{}, err
	}
	if !found {
		slog.Info("vendor cost limit reached and no other group member can take the request; refusing it", "kind", first.Kind, "group", target.VendorGroupID, "account", target.VendorAccountID, "model", next.Model, "err", err)
		return routing.Target{}, first
	}
	member, err := s.Resolver.Resolve(ctx, *token, next)
	if reResolvePassesThrough(err) {
		return routing.Target{}, err
	}
	if err != nil || !isOtherGroupMember(member, target.VendorGroupID, next) {
		slog.Info("vendor cost limit reached and the re-resolve did not land on the member the probe found; refusing the request", "kind", first.Kind, "group", target.VendorGroupID, "account", target.VendorAccountID, "model", next.Model, "err", err)
		return routing.Target{}, first
	}
	return member, nil
}

// vendorBudgetFallback serves a request whose principal's vendor budget is used
// up on a self-hosted target of the same model, resolved with every vendor
// account skipped; without one it returns refusal. An admission or context error
// of that resolve is returned as it is (reResolvePassesThrough).
func (s *Server) vendorBudgetFallback(ctx context.Context, token *auth.Token, req inference.Request, blocked routing.Target, refusal *VendorCostLimitError) (routing.Target, []portal.VendorLimitReading, error) {
	selfHosted := req
	selfHosted.SkipVendorAccounts = true
	target, err := s.Resolver.Resolve(ctx, *token, selfHosted)
	if reResolvePassesThrough(err) {
		return routing.Target{}, nil, err
	}
	if err != nil || target.VendorAccountID != "" {
		slog.Info("vendor cost budget reached and no self-hosted route serves the model; refusing the request", "account", blocked.VendorAccountID, "model", req.Model, "err", err)
		return routing.Target{}, nil, refusal
	}
	slog.Debug("vendor cost budget reached; serving the model self-hosted", "account", blocked.VendorAccountID, "model", req.Model, "route_id", target.RouteID)
	return target, nil, nil
}

// vendorLimitStanding turns the served target's vendor readings into standing
// readings (kind vendor_cost, Used/Cap in the limit's currency). An account total
// gets HideFigures unless the principal may see the account's figures: the rule is
// rateLimitFiguresEntitled's (the owner, anyone when the owner shares usage with
// members, a community manager of the shared account; cached), the same audience
// MyVendorLimits shows the total's amounts to. A token without send_usage_limits
// never has its standing rendered, so its total is hidden without the lookup (fail
// closed). Budget and per_user figures are always the principal's own.
func (s *Server) vendorLimitStanding(ctx context.Context, token auth.Token, target routing.Target, readings []portal.VendorLimitReading) []LimitReading {
	if len(readings) == 0 {
		return nil
	}
	hideTotal := true
	if token.SendUsageLimits && slices.ContainsFunc(readings, func(r portal.VendorLimitReading) bool { return r.Kind == portal.VendorLimitTotal }) {
		hideTotal = !s.rateLimitFiguresEntitled(ctx, token, target)
	}
	out := make([]LimitReading, 0, len(readings))
	for _, r := range readings {
		out = append(out, LimitReading{
			Kind: LimitKindVendorCost, Used: r.Spend, Cap: r.Amount, Period: r.Period, Reset: r.Reset,
			Failed: r.Failed, TolerancePct: r.TolerancePct, HideFigures: hideTotal && r.Kind == portal.VendorLimitTotal,
		})
	}
	return out
}

// asVendorCostLimit returns the VendorCostLimitError err carries.
func asVendorCostLimit(err error) (*VendorCostLimitError, bool) {
	var vcl *VendorCostLimitError
	ok := errors.As(err, &vcl)
	return vcl, ok
}

// writeVendorCostRefusal answers err when it is a vendor cost limit refusal and
// reports whether it did; the caller then returns without recording a usage row,
// as for an admission denial. The Anthropic Messages flavor gets the billing_error
// block (writeLimitBlockedAs) and the OpenAI Responses flavor the Codex
// usage_limit_reached block (writeCodexLimitBlockedAs), each with the per-kind
// sentence; every other flavor the JSON error. All are 429 with X-Should-Retry
// false: the limit holds until its period resets. The gate logged the refusal;
// nothing is logged here.
func writeVendorCostRefusal(w http.ResponseWriter, token auth.Token, apiFlavor string, err error) bool {
	vcl, ok := asVendorCostLimit(err)
	if !ok {
		return false
	}
	reading := LimitReading{Period: vcl.Reading.Period, Reset: vcl.Reading.Reset}
	message := vcl.Message()
	now := time.Now()
	switch apiFlavor {
	case inference.APIFlavorAnthropicMessages:
		writeLimitBlockedAs(w, reading, codeLimitVendorCostExceeded, message, now, token.SendUsageLimits)
	case inference.APIFlavorOpenAIResponses:
		writeCodexLimitBlockedAs(w, reading, codexBlock{code: codeLimitVendorCostExceeded, promo: "OP AI Gateway: " + message, message: message}, now, token.SendUsageLimits, token.CodexModelSwitchPrompt)
	default:
		w.Header().Set("X-Should-Retry", "false")
		writeJSON(w, http.StatusTooManyRequests, apierror.Response(codeLimitVendorCostExceeded, message, ""))
	}
	return true
}
