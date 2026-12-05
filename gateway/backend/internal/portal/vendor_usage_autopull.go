// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The traffic-coupled usage pull: a vendor request served for an account asks the
// vendor for the account's usage in the background, so the figures follow the
// account's own traffic instead of waiting for someone to open the account view.

// vendorUsageAutoPullInterval is the least time between two pulls of one account
// that the traffic starts (an attempt counts, successful or not).
const vendorUsageAutoPullInterval = 10 * time.Minute

// vendorCreditReadingRetention is how long a credit reading is kept.
const vendorCreditReadingRetention = 90 * 24 * time.Hour

// vendorCreditPruneEvery is the least time between two retention prunes.
const vendorCreditPruneEvery = time.Hour

// vendorAutoPullTimeout bounds one background pull (the Service has no lifecycle
// context of its own to hang it on).
const vendorAutoPullTimeout = 15 * time.Second

// vendorAutoPullState holds the in-flight account ids (single-flight), the
// WaitGroup of the detached pulls (tests wait on it) and the time of the last
// credit-reading prune. The zero value is ready to use.
type vendorAutoPullState struct {
	mu         sync.Mutex
	inflight   map[string]struct{}
	lastPrune  time.Time
	background sync.WaitGroup
}

// claim marks id in flight; false when a pull for it already runs.
func (st *vendorAutoPullState) claim(id string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, busy := st.inflight[id]; busy {
		return false
	}
	if st.inflight == nil {
		st.inflight = make(map[string]struct{})
	}
	st.inflight[id] = struct{}{}
	return true
}

func (st *vendorAutoPullState) release(id string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.inflight, id)
}

// pruneDue reports whether a prune is due at now and, if so, books it.
func (st *vendorAutoPullState) pruneDue(now time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.lastPrune.IsZero() && now.Sub(st.lastPrune) >= 0 && now.Sub(st.lastPrune) < vendorCreditPruneEvery {
		return false
	}
	st.lastPrune = now
	return true
}

// AutoRefreshVendorAccountUsage starts one background usage pull for accountID
// when the gateway just served a request for it. It never blocks and never
// errors: it returns at once unless the vendor-accounts master flag is on, the
// account exists with its auto-refresh switch on and an active usage pull, its
// last pull is older than vendorUsageAutoPullInterval and no pull for it is in
// flight. The pull is system-initiated (no principal) and is exactly the manual
// refresh's pull body: it renews an expired token through the gateway's locked
// refresher like that one, and adds no auth logic. The attempt is recorded by the
// pull itself, so a failing vendor is asked at most once per interval; a pull whose
// context ended is recorded here, for the same reason.
func (s *Service) AutoRefreshVendorAccountUsage(accountID string) {
	if accountID == "" || s.vendorUsagePulls.within(accountID, s.clock(), vendorUsageAutoPullInterval) {
		return
	}
	ctx := context.Background()
	if !s.VendorAccountsEnabled(ctx) {
		return
	}
	acc, err := s.routes.VendorAccountByID(ctx, accountID)
	if err != nil || !acc.AutoUsageRefresh || !hasActiveVendorUsagePull(acc) {
		return
	}
	if !s.vendorAutoPulls.claim(accountID) {
		return
	}
	// A pull that finished between the first check and the claim has recorded
	// itself by now: do not repeat it.
	if s.vendorUsagePulls.within(accountID, s.clock(), vendorUsageAutoPullInterval) {
		s.vendorAutoPulls.release(accountID)
		return
	}
	s.vendorAutoPulls.background.Add(1)
	go func() {
		defer s.vendorAutoPulls.background.Done()
		defer s.vendorAutoPulls.release(accountID)
		pullCtx, cancel := context.WithTimeout(context.Background(), vendorAutoPullTimeout)
		defer cancel()
		status, _, err := s.pullVendorAccountUsage(pullCtx, acc)
		if pullCtx.Err() != nil {
			// The vendor may never have answered, so the pull did not record
			// itself; the attempt still waits out the interval.
			s.vendorUsagePulls.record(accountID, s.clock())
		}
		if err != nil || status != VendorUsageRefreshOK {
			slog.Debug("vendor usage auto pull did not store a snapshot", "account", accountID, "status", status, "err", err)
		}
	}()
}

// waitVendorAutoPulls blocks until every detached auto pull has finished.
// Test-only.
func (s *Service) waitVendorAutoPulls() { s.vendorAutoPulls.background.Wait() }

// recordCreditReading appends one credit reading for a stored usage snapshot that
// carries a spend control (SpendUsed and SpendLimit both parse as decimals) and
// prunes readings older than the retention at most once per hour. Best effort: a
// repeated (account, timestamp) is harmless, and any failure is Debug-logged with
// the account id only and never fails the pull.
func (s *Service) recordCreditReading(ctx context.Context, snap routing.VendorAccountUsage) {
	used, usedOK := parseCreditAmount(snap.SpendUsed)
	limit, limitOK := parseCreditAmount(snap.SpendLimit)
	if !usedOK || !limitOK {
		return
	}
	now := s.clock().UTC()
	reading := routing.VendorCreditReading{AccountID: snap.AccountID, At: now, SpendUsed: used, SpendLimit: limit}
	if snap.SpendResetAt != nil {
		reset := snap.SpendResetAt.UTC().Truncate(time.Second)
		reading.SpendResetAt = &reset
	}
	if err := s.routes.AppendVendorCreditReading(ctx, reading); err != nil && !errors.Is(err, storeerr.ErrConflict) {
		slog.Debug("vendor credit reading write failed", "account", snap.AccountID, "err", err)
	}
	if s.vendorAutoPulls.pruneDue(now) {
		if err := s.routes.PruneVendorCreditReadings(ctx, now.Add(-vendorCreditReadingRetention)); err != nil {
			slog.Debug("vendor credit reading prune failed", "err", err)
		}
	}
}

// parseCreditAmount parses a vendor's raw amount string as a finite decimal.
func parseCreditAmount(raw string) (float64, bool) {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}
