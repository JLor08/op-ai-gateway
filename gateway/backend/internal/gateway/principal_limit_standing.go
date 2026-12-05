// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"slices"
	"time"
)

// LimitKind names one of the three persistent limits a principal may carry. The
// values are deliberately equal to the reason strings Admit returns on a denial,
// so a denial's reason maps straight onto the reading that describes it.
type LimitKind string

const (
	LimitKindRequestQuota LimitKind = "request_quota"
	LimitKindTokenQuota   LimitKind = "token_quota"
	LimitKindCostBudget   LimitKind = "cost_budget"
	// LimitKindVendorCost is a vendor cost limit (budget, per_user or total) of the
	// vendor account that serves the request (vendor_cost_gate.go). Its readings join
	// the standing after the gate (setServedVendorStanding), never at admission, and
	// Used and Cap are in the limit's currency.
	LimitKindVendorCost LimitKind = "vendor_cost"
)

// LimitReading is the state of one configured limit as admission (for a vendor
// reading, the vendor cost gate) saw it (design spec §5): the period aggregate,
// the configured cap, the period and the moment that period ends. Failed marks a
// reading whose aggregate could not be read: Used is then meaningless (zero),
// which must never be mistaken for "0 % used".
//
// TolerancePct (vendor readings only) is the band above Cap in which requests
// still pass with a warning. HideFigures marks an account total its principal may
// see as a status only (a non-operator of the account while the owner does not
// share usage with members): Used and Cap still rate the reading, but no renderer
// may write a figure derived from them.
type LimitReading struct {
	Kind         LimitKind
	Used         float64
	Cap          float64
	Period       string
	Reset        time.Time
	Failed       bool
	TolerancePct float64
	HideFigures  bool
}

// Utilization is Used / Cap. Cap is positive for any configured limit.
func (r LimitReading) Utilization() float64 {
	if r.Cap <= 0 {
		return 0
	}
	return r.Used / r.Cap
}

// breached reports whether the limit is reached. A failed read never counts,
// matching Admit's fail-open treatment of a store error. A vendor reading is
// breached only past its tolerance band (Used/Cap >= 1 + TolerancePct/100),
// compared as the portal rates it (portal.vendorLimitStatus) so the two agree on
// whole-number figures at the band edge.
func (r LimitReading) breached() bool {
	if r.Failed {
		return false
	}
	if r.Kind == LimitKindVendorCost {
		return r.Cap > 0 && r.Used*100 >= r.Cap*(100+r.TolerancePct)
	}
	return r.Used >= r.Cap
}

// inWarningBand reports whether a vendor reading is at or past its limit but
// inside the tolerance band: the request passes with a warning. Never true for an
// energy reading, which has no band, nor for a failed read.
func (r LimitReading) inWarningBand() bool {
	return r.Kind == LimitKindVendorCost && !r.Failed && r.Cap > 0 && r.Used >= r.Cap && !r.breached()
}

// LimitStanding holds the readings of every configured limit in the fixed order
// request quota, token quota, cost budget, followed by the vendor cost readings of
// the account that serves the request (in the order budget, per_user, total). Nil
// or empty means no limit is configured, or the config could not be read.
type LimitStanding []LimitReading

// Fullest returns the reading to describe as a percentage on a success (design
// spec §5): the highest utilization; ties go to the later reset, then to the
// earlier position. A failed vendor reading is skipped (vendor cost limits fail
// open), and so is a reading with HideFigures, whose figures the principal may not
// see. ok is false when nothing describable is left, or when any energy reading
// (quota or budget) failed, because a partial picture could name the wrong limit.
func (s LimitStanding) Fullest() (LimitReading, bool) {
	var best LimitReading
	found := false
	if s.energyFailed() {
		return LimitReading{}, false
	}
	for _, r := range s {
		if r.Failed || r.HideFigures {
			continue
		}
		switch {
		case !found:
			best, found = r, true
		case r.Utilization() > best.Utilization():
			best = r
		case r.Utilization() == best.Utilization() && r.Reset.After(best.Reset):
			best = r
		}
	}
	return best, found
}

// energyFailed reports whether an energy reading (quota or budget) failed. Such a
// standing describes nothing at all, neither a percentage (Fullest) nor a status
// (hiddenWarning): a partial picture could name the wrong limit (design spec §4.3,
// "the energy behaviour stays as it is"). A failed vendor reading is only skipped.
func (s LimitStanding) energyFailed() bool {
	return slices.ContainsFunc(s, func(r LimitReading) bool { return r.Failed && r.Kind != LimitKindVendorCost })
}

// hiddenWarning returns a HideFigures reading that is at or past its limit, to be
// shown as a status only (warning, and its reset); among several the later reset
// wins, then the earlier position. ok is false when no hidden reading warns, or
// when an energy reading failed (energyFailed), exactly as for Fullest.
func (s LimitStanding) hiddenWarning() (LimitReading, bool) {
	var best LimitReading
	found := false
	if s.energyFailed() {
		return LimitReading{}, false
	}
	for _, r := range s {
		if !r.HideFigures || r.Failed || r.Cap <= 0 || r.Used < r.Cap {
			continue
		}
		if !found || r.Reset.After(best.Reset) {
			best, found = r, true
		}
	}
	return best, found
}

// Blocking returns the reading to describe on a denial (design spec §6): among
// the breached readings the one with the latest reset (when the user can work
// again), ties to the earlier position. When none is breached (a
// defensive fallback, not an expected race: Evaluate takes its reason from the
// same standing scans, so a breached reading exists on a quota or budget
// denial) it falls back to the reading of the kind Admit named, failed or not. ok is false when that kind is absent.
func (s LimitStanding) Blocking(fallback LimitKind) (LimitReading, bool) {
	var best LimitReading
	found := false
	for _, r := range s {
		if !r.breached() {
			continue
		}
		if !found || r.Reset.After(best.Reset) {
			best, found = r, true
		}
	}
	if found {
		return best, true
	}
	for _, r := range s {
		if r.Kind == fallback {
			return r, true
		}
	}
	return LimitReading{}, false
}
