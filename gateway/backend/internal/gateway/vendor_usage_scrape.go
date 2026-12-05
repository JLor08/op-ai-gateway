// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"op-ai-gateway/internal/routing"
	"strconv"
	"strings"
	"time"
)

// Vendor rate-limit response-header names (lowercased), REVERSE-ENGINEERED from
// the Claude subscription and Codex CLI traffic -- VERIFY-LIVE, they may be
// renamed or rotated by the vendor at any time. Matched case-insensitively
// against the upstream response headers (Go canonicalizes header keys, so the
// lookup is tolerant of any casing the vendor sends).
//
// Anthropic reports a 0..1 UTILIZATION FRACTION for a five-hour ("unified-5h")
// and a seven-day ("unified-7d") window, each with its own unix-epoch reset (plus a
// top-level reset that belongs to the representative claim); OpenAI/
// Codex reports a 0..100 USED-PERCENT for a "primary" (five-hour) and a
// "secondary" (weekly) window, each with its own unix-epoch reset, plus a raw
// credit-balance string. Both are normalized onto VendorAccountUsage's 0..100
// percent scale (-1 = unknown) and five-hour/weekly slots.
const (
	hdrAnthropicFiveHourUtil  = "anthropic-ratelimit-unified-5h-utilization"
	hdrAnthropicWeeklyUtil    = "anthropic-ratelimit-unified-7d-utilization"
	hdrAnthropicFiveHourReset = "anthropic-ratelimit-unified-5h-reset"
	hdrAnthropicWeeklyReset   = "anthropic-ratelimit-unified-7d-reset"
	// The top-level reset belongs to the representative claim (the window that is
	// currently binding), named by hdrAnthropicClaim.
	hdrAnthropicReset = "anthropic-ratelimit-unified-reset"
	hdrAnthropicClaim = "anthropic-ratelimit-unified-representative-claim"

	anthropicClaimFiveHour = "five_hour"
	anthropicClaimSevenDay = "seven_day"

	hdrCodexPrimaryPct     = "x-codex-primary-used-percent"
	hdrCodexPrimaryReset   = "x-codex-primary-reset-at"
	hdrCodexSecondaryPct   = "x-codex-secondary-used-percent"
	hdrCodexSecondaryReset = "x-codex-secondary-reset-at"
	hdrCodexCredits        = "x-codex-credits-balance"
)

// scrapeVendorAccountUsage parses the vendor rate-limit headers off a served
// vendor-account response and upserts the per-account usage snapshot, MERGED over
// the stored one so a field the response does not carry (e.g. the credit balance)
// keeps its stored value instead of being blanked. Entirely BEST-EFFORT: it runs
// only for a vendor target (VendorAccountID != ""), never upserts an all-unknown
// snapshot (so a response that carries NONE of the recognized headers leaves the
// previous snapshot intact), and swallows every parse/store failure with a Debug
// log -- it must NEVER fault the inference request (the client already has its
// answer by the time recordUsage runs). It logs only the account id, never a
// header value or a token.
func (s *Server) scrapeVendorAccountUsage(target routing.Target, h http.Header) {
	if s.Routes == nil || target.VendorAccountID == "" || len(h) == 0 {
		return
	}
	snapshot, ok := parseVendorAccountUsage(target.Provider, target.VendorAccountID, h, time.Now().UTC())
	if !ok {
		// No recognizable rate-limit headers (e.g. a platform OpenAI api-key
		// response, which carries no x-codex-* headers). Do not overwrite a good
		// snapshot with all-unknowns.
		return
	}
	ctx := context.Background()
	// MERGE over the stored snapshot rather than overwrite it: UpsertVendorAccountUsage
	// replaces the whole row, so a response that omits a field (typically the
	// credit-balance header, or one window) would otherwise blank what an earlier
	// scrape or the active usage fetch already stored. A read error is as
	// best-effort as the rest: fall back to upserting the parsed snapshot as-is.
	switch existing, found, err := s.Routes.VendorAccountUsageByID(ctx, target.VendorAccountID); {
	case err != nil:
		slog.Debug("vendor account usage read for merge failed", "account", target.VendorAccountID, "err", err)
	case found:
		snapshot = routing.MergeVendorAccountUsage(existing, snapshot)
	}
	if err := s.Routes.UpsertVendorAccountUsage(ctx, snapshot); err != nil {
		slog.Debug("vendor account usage upsert failed", "account", target.VendorAccountID, "err", err)
	}
}

// parseVendorAccountUsage builds a VendorAccountUsage from the upstream response
// headers for the given provider. It is TOLERANT: unknown/absent/garbage values
// are left at the snapshot's unknown defaults (-1 percent, nil reset, "" credit),
// NEVER a fabricated 0. ok is false when NONE of the provider's recognized
// headers were present (so the caller skips the upsert) or the provider is not a
// vendor one.
func parseVendorAccountUsage(provider, accountID string, h http.Header, now time.Time) (routing.VendorAccountUsage, bool) {
	hdr := lowerHeaderValues(h)
	snapshot := routing.VendorAccountUsage{
		AccountID:    accountID,
		FiveHourPct:  -1, // unknown until a header says otherwise
		WeeklyPct:    -1,
		SpendUsedPct: -1, // the response headers never carry spend control: unknown, so the merge keeps the stored one
		UpdatedAt:    now,
	}
	// Normalize the OpenAI subscription provider to the OpenAI vendor case: both
	// scrape the same Codex rate-limit headers off the ChatGPT backend's response.
	if routing.IsOpenAIVendorProvider(provider) {
		provider = routing.ProviderVendorOpenAI
	}
	var found bool
	switch provider {
	case routing.ProviderVendorAnthropic:
		found = scrapeAnthropicUsage(hdr, &snapshot)
	case routing.ProviderVendorOpenAI:
		found = scrapeCodexUsage(hdr, &snapshot)
	default:
		return routing.VendorAccountUsage{}, false
	}
	return snapshot, found
}

// scrapeAnthropicUsage fills the Anthropic rate-limit fields from the (lower-cased)
// response headers and reports whether any were present. Anthropic utilization is a
// 0..1 fraction, scaled to percent here.
func scrapeAnthropicUsage(hdr map[string]string, snapshot *routing.VendorAccountUsage) bool {
	found := false
	if pct, ok := parseScaledPercent(hdr[hdrAnthropicFiveHourUtil], 100); ok {
		snapshot.FiveHourPct = pct
		found = true
	}
	if pct, ok := parseScaledPercent(hdr[hdrAnthropicWeeklyUtil], 100); ok {
		snapshot.WeeklyPct = pct
		found = true
	}
	fiveReset, hasFiveReset := parseEpochSeconds(hdr[hdrAnthropicFiveHourReset])
	weekReset, hasWeekReset := parseEpochSeconds(hdr[hdrAnthropicWeeklyReset])
	// The top-level reset only fills a window whose own reset is absent, and only
	// for the window the representative claim names; without a claim it is
	// ambiguous and is ignored.
	if top, ok := parseEpochSeconds(hdr[hdrAnthropicReset]); ok {
		switch hdr[hdrAnthropicClaim] {
		case anthropicClaimFiveHour:
			if !hasFiveReset {
				fiveReset, hasFiveReset = top, true
			}
		case anthropicClaimSevenDay:
			if !hasWeekReset {
				weekReset, hasWeekReset = top, true
			}
		}
	}
	if hasFiveReset {
		snapshot.FiveHourResetAt = &fiveReset
		found = true
	}
	if hasWeekReset {
		snapshot.WeeklyResetAt = &weekReset
		found = true
	}
	return found
}

// scrapeCodexUsage fills the Codex rate-limit fields from the (lower-cased) response
// headers and reports whether any were present. Codex used-percent is already a
// 0..100 value.
func scrapeCodexUsage(hdr map[string]string, snapshot *routing.VendorAccountUsage) bool {
	found := false
	if pct, ok := parseScaledPercent(hdr[hdrCodexPrimaryPct], 1); ok {
		snapshot.FiveHourPct = pct
		found = true
	}
	if ts, ok := parseEpochSeconds(hdr[hdrCodexPrimaryReset]); ok {
		snapshot.FiveHourResetAt = &ts
		found = true
	}
	if pct, ok := parseScaledPercent(hdr[hdrCodexSecondaryPct], 1); ok {
		snapshot.WeeklyPct = pct
		found = true
	}
	if ts, ok := parseEpochSeconds(hdr[hdrCodexSecondaryReset]); ok {
		snapshot.WeeklyResetAt = &ts
		found = true
	}
	if cb := strings.TrimSpace(hdr[hdrCodexCredits]); cb != "" {
		snapshot.CreditBalance = cb
		found = true
	}
	return found
}

// hdrCodexSecondaryMinutes is the length of the Codex secondary (long) window.
const hdrCodexSecondaryMinutes = "x-codex-secondary-window-minutes"

// anthropicWeeklyWindowMinutes is the fixed length of Anthropic's seven-day window.
const anthropicWeeklyWindowMinutes = 7 * 24 * 60

// vendorWindowReading is the long-window (weekly) usage reading a vendor
// response carried, stored on the usage row so a cost factor can be learned
// from it later. Pct is 0..100; ResetAt is normalised to whole seconds (UTC) so
// one window is one group key; Minutes is 0 when the vendor did not say;
// FamilyOther marks a response that also carried another Codex model family.
//
// VERIFY-LIVE: the reading is assumed to reflect the request START (response
// headers precede a stream's output); see windowReadingAtStart (Task 10).
type vendorWindowReading struct {
	Pct         float64
	ResetAt     *time.Time
	Minutes     int
	FamilyOther bool
}

// parseVendorWindowReading extracts the long-window reading from the upstream
// response headers. ok is false for a non-vendor provider or when the response
// carries no usable long-window percent.
func parseVendorWindowReading(provider string, h http.Header) (vendorWindowReading, bool) {
	var r vendorWindowReading
	var reset time.Time
	var hasReset bool
	if routing.IsOpenAIVendorProvider(provider) {
		provider = routing.ProviderVendorOpenAI
	}
	switch provider {
	case routing.ProviderVendorAnthropic:
		hdr := lowerHeaderValues(h)
		pct, ok := parseScaledPercent(hdr[hdrAnthropicWeeklyUtil], 100)
		if !ok {
			return vendorWindowReading{}, false
		}
		r.Pct, r.Minutes = pct, anthropicWeeklyWindowMinutes
		reset, hasReset = parseEpochSeconds(hdr[hdrAnthropicWeeklyReset])
	case routing.ProviderVendorOpenAI:
		lower, families := collectCodexHeaders(h)
		pct, ok := parseScaledPercent(lower[hdrCodexSecondaryPct], 1)
		if !ok {
			return vendorWindowReading{}, false
		}
		r.Pct = pct
		if m, err := strconv.Atoi(strings.TrimSpace(lower[hdrCodexSecondaryMinutes])); err == nil && m > 0 {
			r.Minutes = m
		}
		reset, hasReset = parseEpochSeconds(lower[hdrCodexSecondaryReset])
		for fam := range families {
			if fam != codexDefaultFamily {
				r.FamilyOther = true
			}
		}
	default:
		return vendorWindowReading{}, false
	}
	if hasReset {
		t := reset.UTC().Truncate(time.Second)
		r.ResetAt = &t
	}
	return r, true
}

// lowerHeaderValues flattens h into a lowercased-key -> first-value map, so the
// vendor header lookups are case/canonicalization tolerant.
func lowerHeaderValues(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for k, v := range h {
		if len(v) == 0 {
			continue
		}
		out[strings.ToLower(k)] = v[0]
	}
	return out
}

// parseScaledPercent parses a numeric header value and multiplies it by scale
// (100 for an Anthropic 0..1 fraction, 1 for a Codex 0..100 percent). ok is false
// for a missing or non-numeric value. A negative or NaN result is rejected (-1 is
// the reserved unknown sentinel, so a real reading must never be negative, and a
// NaN would make the usage DTO unmarshalable as JSON), and the
// scaled result is clamped to <=100 so a malformed over-range value (e.g. an
// Anthropic fraction >1 scaling past 100) cannot report an impossible percent.
func parseScaledPercent(s string, scale float64) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 0 || math.IsNaN(f) {
		return 0, false
	}
	pct := f * scale
	if pct > 100 {
		pct = 100
	}
	return pct, true
}

// parseEpochSeconds parses a unix-epoch-seconds header value (integer or
// fractional) into a UTC time. ok is false for a missing, non-numeric or
// non-positive value.
func parseEpochSeconds(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f <= 0 {
		return time.Time{}, false
	}
	sec := int64(f)
	nsec := int64((f - float64(sec)) * float64(time.Second))
	return time.Unix(sec, nsec).UTC(), true
}
