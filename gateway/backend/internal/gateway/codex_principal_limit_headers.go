// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"net/http"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"strconv"
	"time"
)

// codexLimitBlockedBody is the 429 body the Codex CLI parses: error.type
// "usage_limit_reached" plus resets_at selects its usage-limit message.
type codexLimitBlockedBody struct {
	Error codexLimitBlockedError `json:"error"`
}

type codexLimitBlockedError struct {
	Type     string `json:"type"`
	Code     string `json:"code"`
	Message  string `json:"message"`
	ResetsAt int64  `json:"resets_at"`
}

// codexWindowMinutes maps a limit period onto the window length the Codex CLI
// renders. An empty result means the header is omitted.
func codexWindowMinutes(period string) string {
	switch period {
	case "hour":
		return "60"
	case "day":
		return "1440"
	case "week":
		return "10080"
	case "month":
		return "43200"
	default:
		return ""
	}
}

// codexLimitName is the limit name the Codex CLI shows for the gateway's own limit
// on a success response.
func codexLimitName(kind LimitKind) string {
	return "OP AI Gateway " + limitBlockedLabel(kind)
}

// codexPromoMessage is the ASCII-only sentence the Codex CLI shows on a block.
func codexPromoMessage(kind LimitKind) string {
	return "OP AI Gateway " + limitBlockedLabel(kind) + " reached; ask your gateway administrator to raise it"
}

// writeCodexPrimaryWindow writes the primary window (usedPercent, window length,
// reset) and, unless offerModelSwitch, the two credits flags. has-credits true
// suppresses the CLI's gpt-5.4-mini switch-model popup; unlimited false with no
// balance avoids showing a fabricated credit figure. offerModelSwitch is the token's
// codex_model_switch_prompt opt-in (#420): the popup is then wanted, so the gateway
// writes no credits headers of its own.
func writeCodexPrimaryWindow(h http.Header, r LimitReading, usedPercent int, offerModelSwitch bool) {
	h.Set("X-Codex-Primary-Used-Percent", strconv.Itoa(usedPercent))
	if minutes := codexWindowMinutes(r.Period); minutes != "" {
		h.Set("X-Codex-Primary-Window-Minutes", minutes)
	}
	h.Set("X-Codex-Primary-Reset-At", strconv.FormatInt(r.Reset.Unix(), 10))
	if offerModelSwitch {
		return
	}
	h.Set("X-Codex-Credits-Has-Credits", "true")
	h.Set("X-Codex-Credits-Unlimited", "false")
}

// codexWarningBandPercent is the primary window a vendor reading in its tolerance
// band is written at. The Codex CLI 0.137.0 keeps sending requests after a 200 that
// carries the primary window at 100 % (stub check, vendor cost limits task 5), so
// the band shows as the full window rather than a figure past it. That holds
// without the credits flags too (codex_model_switch_prompt on): the CLI then offers
// its model-switch popup, as it does from 90 %, and keeps sending once the user
// keeps the model.
const codexWarningBandPercent = 100

// codexStandingPercent is the primary-window percent the success headers write for
// r: codexWarningBandPercent for a vendor reading in its tolerance band and for a
// hidden reading (hiddenWarning picks one only at or past its limit, and the
// constant carries that status, no figure), otherwise overageUtilizationCents.
func codexStandingPercent(r LimitReading) int {
	if r.inWarningBand() || r.HideFigures {
		return codexWarningBandPercent
	}
	return overageUtilizationCents(r.Utilization())
}

// writeCodexLimitStanding writes the success-path headers describing r in the Codex
// CLI's default x-codex family, with the limit name so the CLI labels the bar.
// offerModelSwitch (the token's codex_model_switch_prompt switch) leaves the credits
// flag out, so Codex may offer its model-switch prompt; otherwise the credits flag
// suppresses it.
func writeCodexLimitStanding(dst http.Header, r LimitReading, offerModelSwitch bool) {
	writeCodexPrimaryWindow(dst, r, codexStandingPercent(r), offerModelSwitch)
	dst.Set("X-Codex-Limit-Name", codexLimitName(r.Kind))
}

// attachCodexPrincipalLimitStanding lays the principal's fullest limit onto a
// response header set dst. It does nothing when ctx has no describable standing or
// when the reset is not after now. When dst already carries Codex rate-limit
// headers (fresh upstream figures of a vendor subscription), those win, unless the
// reading is a vendor cost limit at or past its limit (codexTakesOverFreshWindows):
// then the whole Codex family is removed from dst and the gateway's reading written
// instead, as the cached-window takeover leaves only the gateway's window (ruling
// R4, vendor cost limits). offerModelSwitch is passed through to
// writeCodexLimitStanding.
func attachCodexPrincipalLimitStanding(ctx context.Context, dst http.Header, now time.Time, offerModelSwitch bool) {
	r, ok := codexPrincipalLimitReading(ctx, now)
	if !ok {
		return
	}
	if hasCodexRateLimitHeader(dst) {
		if !codexTakesOverFreshWindows(r) {
			return
		}
		for name := range dst {
			if isCodexRateLimitHeader(name) {
				delete(dst, name)
			}
		}
	}
	writeCodexLimitStanding(dst, r, offerModelSwitch)
}

// codexTakesOverFreshWindows reports whether r replaces Codex figures an upstream
// sent on the same reply: a vendor reading in its tolerance band, or a hidden one
// (codexPrincipalLimitReading returns a HideFigures reading only when it is at or
// past its limit). A request in the band passes with a warning, and the next one may
// be refused, so the warning must not be hidden behind the subscription's own
// windows. Below its limit, and for any energy reading, the upstream figures win
// (ADR-109).
func codexTakesOverFreshWindows(r LimitReading) bool {
	return r.inWarningBand() || r.HideFigures
}

// codexGatewayTakeoverPercent is the written percent from which the gateway's own
// limit replaces the cached subscription windows on a reply. 75 is the first step
// at which the Codex CLI warns about a rate-limit window, so the gateway's limit is
// visible from the moment Codex would start warning.
const codexGatewayTakeoverPercent = 75

// codexPrincipalLimitReading selects the reading the gateway describes to the Codex
// CLI: a hidden reading at or past its limit (hiddenWarning: Codex has no status
// field, so it shows as codexWarningBandPercent) unless the fullest limit is itself a
// vendor reading in its tolerance band, otherwise the principal's fullest limit;
// either only while its reset still lies after now. ok is false when there is no
// describable standing (none, a failed energy reading, or a reset that has passed).
// The standing writer and the takeover predicate share it so both judge the same
// reading.
func codexPrincipalLimitReading(ctx context.Context, now time.Time) (LimitReading, bool) {
	s := limitStandingFrom(ctx)
	r, ok := s.Fullest()
	if hidden, warns := s.hiddenWarning(); warns && (!ok || !r.inWarningBand()) && hidden.Reset.After(now) {
		return hidden, true
	}
	if !ok || !r.Reset.After(now) {
		return LimitReading{}, false
	}
	return r, true
}

// codexGatewayLimitTakesOver decides whether the cached subscription windows yield
// to the gateway's own limit on a reply (ADR-109 amendment): true when the
// principal's describable reading would be written at codexGatewayTakeoverPercent
// or more. It compares the written percent (codexStandingPercent), so it agrees with
// what the CLI would show.
func codexGatewayLimitTakesOver(ctx context.Context, now time.Time) bool {
	r, ok := codexPrincipalLimitReading(ctx, now)
	return ok && codexStandingPercent(r) >= codexGatewayTakeoverPercent
}

// attachTranslatedCodexUsageLimits fills the client header set of a translated
// /v1/responses success served by target: the Codex windows last observed for the
// caller (none, and the entry dropped, for a vendor group member: see
// attachCodexRateLimitWindows), then the principal's own fullest limit unless those
// windows already put figures there.
// When the gateway's own limit takes over (codexGatewayLimitTakesOver) the cached
// windows are skipped and the standing is written instead.
// A token without the send_usage_limits opt-in (#420) gets nothing.
func (s *Server) attachTranslatedCodexUsageLimits(r *http.Request, token auth.Token, target routing.Target, dst http.Header) {
	if !token.SendUsageLimits {
		return
	}
	now := time.Now()
	if !codexGatewayLimitTakesOver(r.Context(), now) {
		s.attachCodexRateLimitWindows(token, target, dst)
	}
	attachCodexPrincipalLimitStanding(r.Context(), dst, now, token.CodexModelSwitchPrompt)
}

// writeCodexLimitBlocked answers a quota or budget denial on the Codex flavor: 429,
// usage_limit_reached body, primary window at 100. x-codex-limit-name stays absent
// on purpose: with a limit name the CLI composes its own line and drops the promo
// sentence. X-Should-Retry false stops the retry loop. Retry-After, X-Should-Retry,
// the promo sentence (the only text the CLI prints for the block) and the body are
// unconditional; the primary window goes out only when sendUsage (the token's
// send_usage_limits opt-in, #420) is set, and its credits flags only without
// offerModelSwitch (codex_model_switch_prompt).
func writeCodexLimitBlocked(w http.ResponseWriter, r LimitReading, now time.Time, sendUsage, offerModelSwitch bool) {
	writeCodexLimitBlockedAs(w, r, codexBlock{code: limitBlockedCode(r.Kind), promo: codexPromoMessage(r.Kind), message: limitBlockedMessage(r)}, now, sendUsage, offerModelSwitch)
}

// codexBlock is the text of a Codex block: the body's code and message, and the
// promo sentence the CLI prints (ASCII only).
type codexBlock struct {
	code, promo, message string
}

// writeCodexLimitBlockedAs is writeCodexLimitBlocked with the code and both
// sentences given by the caller; r supplies only the period and the reset. The
// vendor cost limit refusal (writeVendorCostRefusal) uses it with its own code and
// per-kind sentence.
func writeCodexLimitBlockedAs(w http.ResponseWriter, r LimitReading, b codexBlock, now time.Time, sendUsage, offerModelSwitch bool) {
	h := w.Header()
	h.Set("Retry-After", strconv.Itoa(limitRetryAfterSeconds(r.Reset, now)))
	h.Set("X-Should-Retry", "false")
	h.Set("X-Codex-Promo-Message", b.promo)
	if sendUsage {
		writeCodexPrimaryWindow(h, r, 100, offerModelSwitch)
	}
	writeJSON(w, http.StatusTooManyRequests, codexLimitBlockedBody{
		Error: codexLimitBlockedError{
			Type:     "usage_limit_reached",
			Code:     b.code,
			Message:  b.message,
			ResetsAt: r.Reset.Unix(),
		},
	})
}
