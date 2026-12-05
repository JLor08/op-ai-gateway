// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"op-ai-gateway/internal/usage"
	"testing"
	"time"
)

// TestMigration122UpgradeDefaults runs migration 122 against a genuine
// version-121 database holding a usage row and a vendor account and pins the
// upgrade: the old usage row reads back "window unknown" (-1 / nil / 0 / false),
// the old account reads auto-pull off, and a new row round-trips all four
// window fields through every reader.
func TestMigration122UpgradeDefaults(t *testing.T) {
	forEachDialectMigratedTo(t, 121, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
		if err := createUserAtBaseline(ctx, s, newTestUser("u_m122", "m122@example.test", now)); err != nil {
			t.Fatalf("seed user: %v", err)
		}
		seedBaselineToken(ctx, t, s, "tok_pre122", "u_m122", "Pre", "hash-pre122", now)
		mustExec(ctx, t, s, `insert into vendor_accounts
			(id, owner_user_id, vendor, auth_type, name, status, api_key, oauth_tokens, model_prefix, base_url, created_at, updated_at)
			values (?, ?, ?, ?, ?, ?, '', '', '', '', ?, ?)`,
			"va_pre122", "u_m122", routing.VendorAnthropic, routing.VendorAuthSubscription, "Pre", routing.VendorAccountStatusActive, now, now)
		mustExec(ctx, t, s, `insert into usage_events
			(id, request_id, user_id, token_id, session_id, api_flavor, model, provider, host, status, error_code, http_status,
			 input_tokens, output_tokens, total_tokens, latency_ms, created_at)
			values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			"ue_pre122", "ue_pre122", "u_m122", "tok_pre122", "", "", "m1", "p1", "h1", "success", "", 200,
			1, 2, 3, 4, now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}

		old := s.All()
		if len(old) != 1 || old[0].VendorWindowPct != -1 || old[0].VendorWindowResetAt != nil ||
			old[0].VendorWindowMinutes != 0 || old[0].VendorWindowFamilyOther {
			t.Fatalf("pre-upgrade usage row = %+v, want -1/nil/0/false", old)
		}
		acc, err := s.VendorAccountByID(ctx, "va_pre122")
		if err != nil || acc.AutoUsageRefresh {
			t.Fatalf("pre-upgrade account: err=%v AutoUsageRefresh=%v, want false", err, acc.AutoUsageRefresh)
		}

		reset := now.Add(3 * time.Hour)
		if err := s.Record(usage.Event{
			ID: "ue_new122", UserID: "u_m122", TokenID: "tok_pre122", AccountID: "va_pre122", Model: "m", CreatedAt: now.Add(time.Minute),
			VendorWindowPct: 12.5, VendorWindowResetAt: &reset, VendorWindowMinutes: 300, VendorWindowFamilyOther: true,
		}); err != nil {
			t.Fatalf("record: %v", err)
		}
		check := func(where string, e usage.Event) {
			t.Helper()
			if e.VendorWindowPct != 12.5 || e.VendorWindowResetAt == nil || !e.VendorWindowResetAt.Equal(reset) ||
				e.VendorWindowMinutes != 300 || !e.VendorWindowFamilyOther {
				t.Errorf("%s: window fields = %v/%v/%d/%v", where, e.VendorWindowPct, e.VendorWindowResetAt, e.VendorWindowMinutes, e.VendorWindowFamilyOther)
			}
		}
		for _, e := range s.All() {
			if e.ID == "ue_new122" {
				check("All", e)
			}
		}
		for _, e := range s.ByUser("u_m122") {
			if e.ID == "ue_new122" {
				check("ByUser", e)
			}
		}
		page, err := s.Query(usage.Query{UserID: "u_m122"})
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		found := false
		for _, r := range page.Data {
			if r.ID == "ue_new122" {
				found = true
				check("Query", r.Event)
			}
		}
		if !found {
			t.Fatal("Query did not return the new row")
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("re-migrate: %v", err)
		}
	})
}

// TestRoutingStoreVendorCostStorage covers the per-account price history, the
// credit readings and the auto-pull switch on the memory and both SQL drivers.
func TestRoutingStoreVendorCostStorage(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	seedSQL := func(t *testing.T, s *SQLStore) {
		if err := s.CreateUser(context.Background(), newTestUser("u_vc", "vc@example.test", now)); err != nil {
			t.Fatalf("seed user: %v", err)
		}
	}
	forEachRoutingStoreSeeded(t, seedSQL, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		for _, id := range []string{"va_vc", "va_vc_other"} {
			if err := s.CreateVendorAccount(ctx, routing.VendorAccount{
				ID: id, OwnerUserID: "u_vc", Vendor: routing.VendorAnthropic, AuthType: routing.VendorAuthSubscription,
				Name: id, Status: routing.VendorAccountStatusActive, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatalf("create %s: %v", id, err)
			}
		}

		// Prices: ascending by ValidFrom regardless of insert order.
		factor := 1.5
		for _, p := range []routing.VendorAccountPrice{
			{ID: "p2", AccountID: "va_vc", ValidFrom: now.Add(48 * time.Hour), MonthlyPrice: 200, Currency: "USD", ManualFactor: &factor, CreatedAt: now, CreatedBy: "u_vc"},
			{ID: "p1", AccountID: "va_vc", ValidFrom: now, MonthlyPrice: 20, Currency: "EUR", CreatedAt: now},
			{ID: "p3", AccountID: "va_vc_other", ValidFrom: now, MonthlyPrice: 5, Currency: "EUR", CreatedAt: now},
		} {
			if err := s.AddVendorAccountPrice(ctx, p); err != nil {
				t.Fatalf("add price %s: %v", p.ID, err)
			}
		}
		prices, err := s.VendorAccountPrices(ctx, "va_vc")
		if err != nil || len(prices) != 2 {
			t.Fatalf("prices = %+v, %v, want 2", prices, err)
		}
		if prices[0].ID != "p1" || prices[0].ManualFactor != nil || prices[0].Currency != "EUR" || prices[0].MonthlyPrice != 20 || prices[0].CreatedBy != "" {
			t.Errorf("first price = %+v", prices[0])
		}
		if prices[1].ID != "p2" || prices[1].ManualFactor == nil || *prices[1].ManualFactor != 1.5 || prices[1].CreatedBy != "u_vc" ||
			!prices[1].ValidFrom.Equal(now.Add(48*time.Hour)) {
			t.Errorf("second price = %+v", prices[1])
		}
		if none, err := s.VendorAccountPrices(ctx, "va_nobody"); err != nil || none == nil || len(none) != 0 {
			t.Errorf("unknown account prices = %#v, %v, want empty non-nil", none, err)
		}

		// Credit readings: ordered by At, range inclusive, prune by time.
		reset := now.Add(24 * time.Hour)
		for i, at := range []time.Duration{2 * time.Hour, 0, time.Hour, 3 * time.Hour} {
			r := routing.VendorCreditReading{AccountID: "va_vc", At: now.Add(at), SpendUsed: float64(i), SpendLimit: 100}
			if i == 0 {
				r.SpendResetAt = &reset
			}
			if err := s.AppendVendorCreditReading(ctx, r); err != nil {
				t.Fatalf("append reading %d: %v", i, err)
			}
		}
		if err := s.AppendVendorCreditReading(ctx, routing.VendorCreditReading{AccountID: "va_vc_other", At: now, SpendLimit: 1}); err != nil {
			t.Fatal(err)
		}
		got, err := s.VendorCreditReadings(ctx, "va_vc", now.Add(30*time.Minute), now.Add(2*time.Hour))
		if err != nil || len(got) != 2 {
			t.Fatalf("readings = %+v, %v, want 2", got, err)
		}
		if !got[0].At.Equal(now.Add(time.Hour)) || !got[1].At.Equal(now.Add(2*time.Hour)) {
			t.Errorf("reading order = %v, %v", got[0].At, got[1].At)
		}
		if got[0].SpendResetAt != nil || got[1].SpendResetAt == nil || !got[1].SpendResetAt.Equal(reset) || got[1].SpendUsed != 0 || got[1].SpendLimit != 100 {
			t.Errorf("reading fields = %+v", got)
		}
		if err := s.PruneVendorCreditReadings(ctx, now.Add(90*time.Minute)); err != nil {
			t.Fatalf("prune: %v", err)
		}
		left, err := s.VendorCreditReadings(ctx, "va_vc", now.Add(-time.Hour), now.Add(24*time.Hour))
		if err != nil || len(left) != 2 || !left[0].At.Equal(now.Add(2*time.Hour)) {
			t.Fatalf("after prune = %+v, %v, want the two newest", left, err)
		}
		if other, _ := s.VendorCreditReadings(ctx, "va_vc_other", now.Add(-time.Hour), now.Add(time.Hour)); len(other) != 0 {
			t.Errorf("prune left the other account's old reading: %+v", other)
		}

		// Auto-pull switch.
		acc, err := s.VendorAccountByID(ctx, "va_vc")
		if err != nil || acc.AutoUsageRefresh {
			t.Fatalf("new account: err=%v AutoUsageRefresh=%v, want false", err, acc.AutoUsageRefresh)
		}
		if err := s.SetVendorAccountAutoUsageRefresh(ctx, "va_vc", true); err != nil {
			t.Fatal(err)
		}
		if acc, _ = s.VendorAccountByID(ctx, "va_vc"); !acc.AutoUsageRefresh {
			t.Error("AutoUsageRefresh = false after enabling")
		}
		if other, _ := s.VendorAccountByID(ctx, "va_vc_other"); other.AutoUsageRefresh {
			t.Error("switch leaked to the other account")
		}
		if err := s.SetVendorAccountAutoUsageRefresh(ctx, "va_nobody", true); !errors.Is(err, storeerr.ErrNotFound) {
			t.Errorf("unknown account err = %v, want ErrNotFound", err)
		}
		if err := s.SetVendorAccountAutoUsageRefresh(ctx, "va_vc", false); err != nil {
			t.Fatal(err)
		}

		// Cascade.
		if err := s.AppendVendorCreditReading(ctx, routing.VendorCreditReading{AccountID: "va_vc", At: now.Add(5 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteVendorAccount(ctx, "va_vc"); err != nil {
			t.Fatal(err)
		}
		if p, _ := s.VendorAccountPrices(ctx, "va_vc"); len(p) != 0 {
			t.Errorf("prices survived the account: %+v", p)
		}
		if r, _ := s.VendorCreditReadings(ctx, "va_vc", now.Add(-time.Hour), now.Add(24*time.Hour)); len(r) != 0 {
			t.Errorf("credit readings survived the account: %+v", r)
		}
		if p, _ := s.VendorAccountPrices(ctx, "va_vc_other"); len(p) != 1 {
			t.Errorf("sibling prices = %+v, want 1", p)
		}
	})
}

// TestConformanceVendorAccountEvents pins usage.Store.VendorAccountEvents on
// the SQL drivers.
func TestConformanceVendorAccountEvents(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		for _, e := range []usage.Event{
			{ID: "b", UserID: "u1", AccountID: "acc-1", Model: "m", InputTokens: 2, CreatedAt: now},
			{ID: "a", UserID: "u1", AccountID: "acc-1", Model: "m", InputTokens: 1, CreatedAt: now.Add(-time.Hour)},
			{ID: "c", UserID: "u2", AccountID: "acc-1", Model: "m", InputTokens: 3, CreatedAt: now.Add(time.Minute)},
			{ID: "other", UserID: "u1", AccountID: "acc-2", Model: "m", CreatedAt: now},
			{ID: "img", UserID: "u1", AccountID: "acc-1", Model: "i", BillingUnit: usage.BillingUnitImage, BillingQuantity: 1, CreatedAt: now},
			{ID: "self", UserID: "u1", Model: "local", CreatedAt: now},
			{ID: "late", UserID: "u1", AccountID: "acc-1", Model: "m", CreatedAt: now.Add(3 * time.Hour)},
		} {
			if err := s.Record(e); err != nil {
				t.Fatalf("record %s: %v", e.ID, err)
			}
		}
		ids := func(from, to time.Time) []string {
			got, err := s.VendorAccountEvents(ctx, "acc-1", from, to)
			if err != nil {
				t.Fatal(err)
			}
			out := make([]string, 0, len(got))
			for _, e := range got {
				out = append(out, e.ID)
			}
			return out
		}
		if got := ids(now.Add(-time.Hour), now.Add(time.Hour)); len(got) != 3 || got[0] != "a" || got[1] != "b" || got[2] != "c" {
			t.Errorf("ids = %v, want [a b c]", got)
		}
		if got := ids(now.Add(-time.Hour), now.Add(-30*time.Minute)); len(got) != 1 || got[0] != "a" {
			t.Errorf("narrow ids = %v, want [a]", got)
		}
	})
}

// TestConformanceVendorTokenSumsSplitsByWindow: two rows of one account in
// different windows land in separate buckets carrying their reset time.
func TestConformanceVendorTokenSumsSplitsByWindow(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		now := time.Now().UTC().Truncate(time.Second)
		w1, w2 := now.Add(time.Hour), now.Add(6*time.Hour)
		for _, e := range []usage.Event{
			{ID: "w1a", UserID: "u1", AccountID: "acc-1", Model: "m", InputTokens: 10, CreatedAt: now, VendorWindowPct: -1, VendorWindowResetAt: &w1},
			{ID: "w1b", UserID: "u1", AccountID: "acc-1", Model: "m", InputTokens: 20, CreatedAt: now, VendorWindowPct: -1, VendorWindowResetAt: &w1},
			{ID: "w2a", UserID: "u1", AccountID: "acc-1", Model: "m", InputTokens: 40, CreatedAt: now, VendorWindowPct: -1, VendorWindowResetAt: &w2},
			{ID: "nw", UserID: "u1", AccountID: "acc-1", Model: "m", InputTokens: 80, CreatedAt: now, VendorWindowPct: -1},
		} {
			if err := s.Record(e); err != nil {
				t.Fatalf("record %s: %v", e.ID, err)
			}
		}
		got, err := s.VendorTokenSums(context.Background(), usage.Query{UserID: "u1"}, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 3 {
			t.Fatalf("buckets = %+v, want 3 (two windows + none)", got)
		}
		var sawNone bool
		for _, b := range got {
			switch {
			case b.WindowResetAt == nil:
				sawNone = true
				if b.InputTokens != 80 {
					t.Errorf("no-window bucket = %+v", b)
				}
			case b.WindowResetAt.Equal(w1):
				if b.Requests != 2 || b.InputTokens != 30 {
					t.Errorf("window 1 bucket = %+v", b)
				}
			case b.WindowResetAt.Equal(w2):
				if b.Requests != 1 || b.InputTokens != 40 {
					t.Errorf("window 2 bucket = %+v", b)
				}
			default:
				t.Errorf("unexpected bucket %+v", b)
			}
		}
		if !sawNone {
			t.Error("no bucket without a window")
		}
	})
}

// TestConformanceVendorTokenSumsWindowMinutesAndSpan: the window length is
// part of a bucket's identity (rows of one window that disagree on it split),
// and each bucket carries the created_at span of its rows, so the portal can
// price a bucket per (account, window) and place window-less rows in time.
func TestConformanceVendorTokenSumsWindowMinutesAndSpan(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
		w := t0.Add(48 * time.Hour)
		for _, e := range []usage.Event{
			{ID: "a", UserID: "u1", AccountID: "acc-1", Model: "m", InputTokens: 10, CreatedAt: t0, VendorWindowPct: 5, VendorWindowResetAt: &w, VendorWindowMinutes: 10080},
			{ID: "b", UserID: "u1", AccountID: "acc-1", Model: "m", InputTokens: 20, CreatedAt: t0.Add(time.Hour), VendorWindowPct: 6, VendorWindowResetAt: &w, VendorWindowMinutes: 10080},
			{ID: "c", UserID: "u1", AccountID: "acc-1", Model: "m", InputTokens: 40, CreatedAt: t0.Add(2 * time.Hour), VendorWindowPct: 7, VendorWindowResetAt: &w},
		} {
			if err := s.Record(e); err != nil {
				t.Fatalf("record %s: %v", e.ID, err)
			}
		}
		got, err := s.VendorTokenSums(context.Background(), usage.Query{UserID: "u1"}, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 {
			t.Fatalf("buckets = %+v, want 2 (known and unknown minutes)", got)
		}
		for _, b := range got {
			switch b.WindowMinutes {
			case 10080:
				if b.Requests != 2 || !b.FirstAt.Equal(t0) || !b.LastAt.Equal(t0.Add(time.Hour)) {
					t.Errorf("10080 bucket = %+v", b)
				}
			case 0:
				if b.Requests != 1 || !b.FirstAt.Equal(t0.Add(2*time.Hour)) || !b.LastAt.Equal(t0.Add(2*time.Hour)) {
					t.Errorf("unknown-minutes bucket = %+v", b)
				}
			default:
				t.Errorf("unexpected bucket %+v", b)
			}
		}
	})
}
