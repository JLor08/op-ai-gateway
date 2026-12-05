// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Unified-header suffixes appended to unifiedRateLimitPrefix.
const (
	unifiedStatus                    = "status"
	unifiedReset                     = "reset"
	unifiedOverageStatus             = "overage-status"
	unifiedOverageReset              = "overage-reset"
	unifiedOverageUtilization        = "overage-utilization"
	unifiedOverageSurpassedThreshold = "overage-surpassed-threshold"
)

// limitBlockedBody is the one gateway error body that carries a top-level "type":
// Claude Code reads error.type and error.message of an Anthropic-shaped error, and
// only a "billing_error" with this envelope shows our sentence. Every other gateway
// error keeps the apierror shape (design spec §6), except the Codex
// usage_limit_reached body (codexLimitBlockedBody in codex_principal_limit_headers.go).
type limitBlockedBody struct {
	Type  string            `json:"type"`
	Error limitBlockedError `json:"error"`
}

type limitBlockedError struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// limitBlockedCode maps a limit kind to its stable error code.
func limitBlockedCode(kind LimitKind) string {
	switch kind {
	case LimitKindRequestQuota:
		return codeLimitRequestQuotaExceeded
	case LimitKindTokenQuota:
		return codeLimitTokenQuotaExceeded
	default:
		return codeLimitCostBudgetExceeded
	}
}

// limitBlockedLabel is the human name of a limit kind in the block sentence, and in
// the Codex limit name of a success (codexLimitName), which is where a vendor_cost
// reading is named: a vendor cost refusal writes its own sentence
// (writeVendorCostRefusal), so the block sentence never names one.
func limitBlockedLabel(kind LimitKind) string {
	switch kind {
	case LimitKindRequestQuota:
		return "request quota"
	case LimitKindTokenQuota:
		return "token quota"
	case LimitKindVendorCost:
		return "vendor cost limit"
	default:
		return "cost budget"
	}
}

// limitBlockedPeriod maps a limit period onto the unified family's period name. The
// hour has none: the client accepts a missing period.
func limitBlockedPeriod(period string) string {
	switch period {
	case "day":
		return "daily"
	case "week":
		return "weekly"
	case "month":
		return "monthly"
	default:
		return ""
	}
}

// limitBlockedMessage is the fixed English sentence Claude Code shows for a block:
// which limit, when it resets (UTC) and whom to ask.
func limitBlockedMessage(r LimitReading) string {
	return limitBlockedLabel(r.Kind) + " reached · resets " + r.Reset.UTC().Format("Jan 2, 15:04") +
		" UTC · ask your gateway administrator to raise it"
}

// limitRetryAfterSeconds is the Retry-After value for a block: the seconds until
// reset, rounded up, at least 1.
func limitRetryAfterSeconds(reset, now time.Time) int {
	return max(int(math.Ceil(reset.Sub(now).Seconds())), 1)
}

// writeLimitBlocked answers a quota or budget denial on the Anthropic Messages
// flavor (design spec §6): 429 with a billing_error body. With a JWT-shaped token
// Claude Code prints the body's sentence verbatim, with an opaque token as
// "API Error: Request rejected (429) · <message>" (ADR-107). Either way the retries
// stop, through X-Should-Retry false; Retry-After is the seconds until the reset,
// rounded up, at least 1. Those two headers and the body are unconditional. The
// unified headers are written only with sendUsage (the token's send_usage_limits
// opt-in, #420); they carry status rejected and the reset; representative-claim and
// overage-status stay absent on purpose: with them the client composes its own line
// and drops ours.
func writeLimitBlocked(w http.ResponseWriter, r LimitReading, now time.Time, sendUsage bool) {
	writeLimitBlockedAs(w, r, limitBlockedCode(r.Kind), limitBlockedMessage(r), now, sendUsage)
}

// writeLimitBlockedAs is writeLimitBlocked with the body's code and sentence given
// by the caller; r supplies only the period and the reset. The vendor cost limit
// refusal (writeVendorCostRefusal) uses it with its own code and per-kind sentence.
func writeLimitBlockedAs(w http.ResponseWriter, r LimitReading, code, message string, now time.Time, sendUsage bool) {
	reset := strconv.FormatInt(r.Reset.Unix(), 10)
	h := w.Header()
	h.Set("Retry-After", strconv.Itoa(limitRetryAfterSeconds(r.Reset, now)))
	h.Set("X-Should-Retry", "false")
	if sendUsage {
		h.Set(unifiedRateLimitPrefix+unifiedStatus, "rejected")
		h.Set(unifiedRateLimitPrefix+unifiedReset, reset)
		h.Set(unifiedRateLimitPrefix+unifiedOverageReset, reset)
		h.Set(unifiedRateLimitPrefix+unifiedOverageUtilization, "1")
		h.Set(unifiedRateLimitPrefix+unifiedOverageSurpassedThreshold, "1")
		if period := limitBlockedPeriod(r.Period); period != "" {
			h.Set(unifiedRateLimitPrefix+"overage-period", period)
		}
		h.Set(unifiedRateLimitPrefix+"overage-disabled-reason", "org_spend_cap_reached")
	}
	writeJSON(w, http.StatusTooManyRequests, limitBlockedBody{
		Type: "error",
		Error: limitBlockedError{
			Type:    "billing_error",
			Code:    code,
			Message: message,
		},
	})
}

// overageUtilizationCents is the success-header utilization in whole percent:
// floor(u * 100), clamped to 0..99. The small epsilon keeps a binary fraction such
// as 0.29 (28.999999999999996 after the multiplication) from dropping a cent. The
// cap at 99 keeps an admitted request below 1: concurrent Record bumps can push the
// cached figure to 1 or above while requests are still allowed.
func overageUtilizationCents(u float64) int {
	cents := int(math.Floor(u*100 + 1e-9))
	return min(max(cents, 0), 99)
}

// overageUtilizationValue formats a utilization as the overage-utilization header
// value: two decimals, floored, at most 0.99 (design spec §5).
func overageUtilizationValue(u float64) string {
	return fmt.Sprintf("0.%02d", overageUtilizationCents(u))
}

// standingUtilizationCents is the whole percent the success headers write for r:
// overageUtilizationCents, except for a vendor reading inside its tolerance band,
// which keeps its true floored percent (100 or more). Claude Code 2.1.335 shows
// such a figure as "You've used 105% of your usage credits" and keeps sending
// (stub check, vendor cost limits task 5); the band is where requests pass with a
// warning, so the figure past 100 is the truth, not a race artefact as it is for
// an energy reading.
func standingUtilizationCents(r LimitReading) int {
	if r.inWarningBand() {
		return max(int(math.Floor(r.Utilization()*100+1e-9)), 100)
	}
	return overageUtilizationCents(r.Utilization())
}

// overageSurpassedThreshold is the threshold the written utilization has reached:
// 0.95 from 95 %, 0.75 from 75 %, otherwise none. It is derived from the formatted
// value, so a written 0.75 always carries threshold 0.75.
func overageSurpassedThreshold(cents int) string {
	switch {
	case cents >= 95:
		return "0.95"
	case cents >= 75:
		return "0.75"
	default:
		return ""
	}
}

// writeOverageStanding writes the success-path unified headers that describe the
// principal's own fullest limit r as the overage window (design spec §5). The
// top-level status is allowed_warning when the overage window warns, or when a
// subscription window already in dst warns or is rejected; otherwise allowed. No
// -overage-period: the contract does not list it on a success. A vendor reading in
// its tolerance band is written with its true utilization (standingUtilizationCents).
func writeOverageStanding(dst http.Header, r LimitReading) {
	cents := standingUtilizationCents(r)
	threshold := overageSurpassedThreshold(cents)
	reset := strconv.FormatInt(r.Reset.Unix(), 10)

	status := "allowed"
	if threshold != "" {
		status = "allowed_warning"
	}
	topStatus := status
	if topStatus == "allowed" && subscriptionWindowWarns(dst) {
		topStatus = "allowed_warning"
	}

	dst.Set(unifiedRateLimitPrefix+unifiedOverageUtilization, fmt.Sprintf("%d.%02d", cents/100, cents%100))
	if threshold != "" {
		dst.Set(unifiedRateLimitPrefix+unifiedOverageSurpassedThreshold, threshold)
	} else {
		dst.Del(unifiedRateLimitPrefix + unifiedOverageSurpassedThreshold)
	}
	dst.Set(unifiedRateLimitPrefix+unifiedOverageStatus, status)
	dst.Set(unifiedRateLimitPrefix+unifiedOverageReset, reset)
	dst.Set(unifiedRateLimitPrefix+unifiedReset, reset)
	dst.Set(unifiedRateLimitPrefix+"representative-claim", "overage")
	dst.Set(unifiedRateLimitPrefix+unifiedStatus, topStatus)
	dst.Del(unifiedRateLimitPrefix + "overage-period")
}

// writeStatusOnlyStanding writes the success-path unified headers for a reading the
// principal may see as a status only (HideFigures, at or past its limit): status
// allowed_warning and the reset, with no utilization. The surpassed threshold 1 is
// what keeps the warning: Claude Code 2.1.335 downgrades an allowed_warning that
// carries neither a utilization nor a threshold to allowed, and with threshold 1 it
// shows "Approaching usage credit limit · resets ..." without a figure (stub check,
// vendor cost limits task 5). 1 states only that the limit is reached, which is the
// status itself.
func writeStatusOnlyStanding(dst http.Header, r LimitReading) {
	reset := strconv.FormatInt(r.Reset.Unix(), 10)
	dst.Del(unifiedRateLimitPrefix + unifiedOverageUtilization)
	dst.Set(unifiedRateLimitPrefix+unifiedOverageSurpassedThreshold, "1")
	dst.Set(unifiedRateLimitPrefix+unifiedOverageStatus, "allowed_warning")
	dst.Set(unifiedRateLimitPrefix+unifiedOverageReset, reset)
	dst.Set(unifiedRateLimitPrefix+unifiedReset, reset)
	dst.Set(unifiedRateLimitPrefix+"representative-claim", "overage")
	dst.Set(unifiedRateLimitPrefix+unifiedStatus, "allowed_warning")
	dst.Del(unifiedRateLimitPrefix + "overage-period")
}

// subscriptionWindowWarns reports whether a subscription window carried in h has a
// status of allowed_warning or rejected.
func subscriptionWindowWarns(h http.Header) bool {
	for _, w := range rateLimitWindowNames {
		switch h.Get(unifiedRateLimitPrefix + w + "-status") {
		case "allowed_warning", "rejected":
			return true
		}
	}
	return false
}

// isSubscriptionWindowHeader reports whether name is one of the per-window fields
// of the subscription windows #407 relays (-5h-, -7d-, -7d_oi-), matched
// case-insensitively like isUnifiedRateLimitHeader.
func isSubscriptionWindowHeader(name string) bool {
	if !isUnifiedRateLimitHeader(name) {
		return false
	}
	rest := strings.ToLower(name[len(unifiedRateLimitPrefix):])
	for _, w := range rateLimitWindowNames {
		for _, f := range rateLimitWindowFields {
			if rest == w+"-"+f {
				return true
			}
		}
	}
	return false
}

// limitStandingKey carries the principal's standing on the request context, from
// handleAnthropicMessages and handleOpenAIResponses to the attach points.
type limitStandingKey struct{}

// limitStandingBox is the standing a request context carries. It is appendable:
// admission fills it (withLimitStanding) and every resolve of the request sets the
// served target's vendor readings (setServedVendorStanding), which the success
// writers read after the upstream answered. The mutex keeps a reader from seeing a
// half-written update.
type limitStandingBox struct {
	mu sync.Mutex
	s  LimitStanding
}

// withLimitStanding returns ctx carrying a standing that starts as a copy of the
// admission standing s (which may be empty: vendor readings join it later).
func withLimitStanding(ctx context.Context, s LimitStanding) context.Context {
	return context.WithValue(ctx, limitStandingKey{}, &limitStandingBox{s: slices.Clone(s)})
}

// limitStandingFrom returns a copy of the standing ctx carries, or nil.
func limitStandingFrom(ctx context.Context) LimitStanding {
	b, _ := ctx.Value(limitStandingKey{}).(*limitStandingBox)
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.s)
}

// appendLimitStanding appends readings to the standing ctx carries. Without one
// (a path whose success writers describe no standing) it does nothing.
func appendLimitStanding(ctx context.Context, readings ...LimitReading) {
	b, _ := ctx.Value(limitStandingKey{}).(*limitStandingBox)
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.s = append(b.s, readings...)
}

// setServedVendorStanding replaces the vendor readings of the standing ctx carries
// with readings, the served target's. A request can resolve more than once (a
// native passthrough that declines to the translate path, a vendor group failover),
// and the standing describes the target that finally serves it: none for a
// self-hosted one.
func setServedVendorStanding(ctx context.Context, readings []LimitReading) {
	b, _ := ctx.Value(limitStandingKey{}).(*limitStandingBox)
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.s = append(slices.DeleteFunc(b.s, func(r LimitReading) bool { return r.Kind == LimitKindVendorCost }), readings...)
}

// carriesLimitStanding reports whether ctx carries a standing at all, so a caller
// can skip building readings nobody will describe.
func carriesLimitStanding(ctx context.Context) bool {
	b, _ := ctx.Value(limitStandingKey{}).(*limitStandingBox)
	return b != nil
}

// attachPrincipalLimitStanding lays the principal's own fullest limit over a 2xx
// /v1/messages response's client header set dst (design spec §5 and §8): every
// unified header except the subscription windows' per-window fields is removed, then
// the overage standing is written, so the gateway's cap owns the top-level fields
// and the windows stay beside it. A hidden reading at or past its limit
// (hiddenWarning) is written as a status only instead (writeStatusOnlyStanding),
// unless the fullest reading is itself a vendor reading in its tolerance band: a
// limit past its line says more than one approaching it. It does nothing unless ctx
// carries a standing with something to describe, which keeps the #407 headers
// exactly as they were for a principal without limits or with a failed energy
// read. dst must be the client header set, never an upstream or capture set.
func attachPrincipalLimitStanding(ctx context.Context, dst http.Header) {
	s := limitStandingFrom(ctx)
	r, ok := s.Fullest()
	hidden, warns := s.hiddenWarning()
	statusOnly := warns && (!ok || !r.inWarningBand())
	if !ok && !statusOnly {
		return
	}
	for name := range dst {
		if isUnifiedRateLimitHeader(name) && !isSubscriptionWindowHeader(name) {
			delete(dst, name)
		}
	}
	if statusOnly {
		writeStatusOnlyStanding(dst, hidden)
		return
	}
	writeOverageStanding(dst, r)
}

// attachTranslatedUsageLimits is the last header step of a translated /v1/messages
// success served by target: #407's cached subscription windows (none, and the entry
// dropped, for a vendor group member: see attachRateLimitWindows), then the
// principal's limit standing from the request context. It writes nothing for a
// token without send_usage_limits (#420).
func (s *Server) attachTranslatedUsageLimits(r *http.Request, token auth.Token, target routing.Target, dst http.Header) {
	if !token.SendUsageLimits {
		return
	}
	s.attachRateLimitWindows(token, target, dst)
	attachPrincipalLimitStanding(r.Context(), dst)
}
