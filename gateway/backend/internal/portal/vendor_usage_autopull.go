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

// vendorUsageStoreTimeout bounds the store writes of a pull, which run on their
// own context so a vendor that answers just before the fetch deadline does not
// lose its snapshot.
const vendorUsageStoreTimeout = 5 * time.Second

// vendorAutoPullTimeout bounds one background pull (the Service has no lifecycle
// context of its own to hang it on).
const vendorAutoPullTimeout = 15 * time.Second

// vendorAutoPullState holds the in-flight account ids (single-flight), the
// WaitGroup of the detached pulls (tests wait on it) and the time of the last
// credit-reading prune. The zero value is ready to use.
type vendorAutoPullState struct {
	mu         sync.Mutex
	inflight   map[string]struct{}
	last       map[string]time.Time
	lastPrune  time.Time
	background sync.WaitGroup
}

// claim books the attempt slot of id at now: false while a pull for it runs or
// the last attempt (any outcome, an ineligible account included) is younger than
// vendorUsageAutoPullInterval. In-memory only.
func (st *vendorAutoPullState) claim(id string, now time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, busy := st.inflight[id]; busy {
		return false
	}
	if last, ok := st.last[id]; ok {
		if age := now.Sub(last); age >= 0 && age < vendorUsageAutoPullInterval {
			return false
		}
	}
	if st.inflight == nil {
		st.inflight = make(map[string]struct{})
	}
	if st.last == nil {
		st.last = make(map[string]time.Time)
	}
	st.inflight[id] = struct{}{}
	st.last[id] = now
	return true
}

// forget drops id's attempt slot (the account was deleted, or its switch was
// turned on): the next request may start a pull at once.
func (st *vendorAutoPullState) forget(id string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.last, id)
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
// when the gateway just served a request for it. The caller side is in memory
// only and never blocks: it books a per-account attempt slot (one per
// vendorUsageAutoPullInterval, also single-flight) and starts one goroutine. The
// goroutine, under its own 15 s context, checks that the vendor-accounts master
// flag is on and that the account exists with its auto-refresh switch on and an
// active usage pull, then runs exactly the manual refresh's pull body (it renews
// an expired token through the gateway's locked refresher like that one; no new
// auth logic). An ineligible account (the switch is off by default) therefore
// costs one goroutine and two reads per interval, and a failing vendor or token
// refresh is retried at most once per interval too. A pull that was started by
// someone else within the interval (the manual refresh, the models refresh) also
// suppresses it. Turning the switch on must call vendorAutoPulls.forget so the
// next request pulls at once.
func (s *Service) AutoRefreshVendorAccountUsage(accountID string) {
	if accountID == "" {
		return
	}
	now := s.clock()
	if s.vendorUsagePulls.within(accountID, now, vendorUsageAutoPullInterval) {
		return
	}
	if !s.vendorAutoPulls.claim(accountID, now) {
		return
	}
	s.vendorAutoPulls.background.Add(1)
	go func() {
		defer s.vendorAutoPulls.background.Done()
		defer s.vendorAutoPulls.release(accountID)
		ctx, cancel := context.WithTimeout(context.Background(), vendorAutoPullTimeout)
		defer cancel()
		if !s.VendorAccountsEnabled(ctx) {
			return
		}
		acc, err := s.routes.VendorAccountByID(ctx, accountID)
		if err != nil || !acc.AutoUsageRefresh || !hasActiveVendorUsagePull(acc) {
			return
		}
		status, _, err := s.pullVendorAccountUsage(ctx, acc)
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
