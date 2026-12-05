// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"op-ai-gateway/internal/usage"
	"sort"
	"testing"
	"time"
)

func vendorTokenEvents(now time.Time) []usage.Event {
	return []usage.Event{
		{ID: "v1", UserID: "u1", AccountID: "acc-1", Model: "gpt", ProviderModel: "gpt-5", InputTokens: 100, OutputTokens: 10, CachedTokens: 5, CreatedAt: now},
		{ID: "v2", UserID: "u1", AccountID: "acc-1", Model: "gpt", ProviderModel: "gpt-5", InputTokens: 200, OutputTokens: 20, CacheWriteTokens: 7, CreatedAt: now},
		{ID: "v3", UserID: "u1", AccountID: "acc-2", Model: "claude", ProviderModel: "claude-x", InputTokens: 50, OutputTokens: 5, CreatedAt: now},
		{ID: "v4", UserID: "u1", AccountID: "acc-1", Model: "gpt", ProviderModel: "gpt-5", InputTokens: 250000, OutputTokens: 1, CreatedAt: now},
		// Self-hosted (no account) and non-token vendor rows never count.
		{ID: "s1", UserID: "u1", Model: "local", InputTokens: 999, CreatedAt: now},
		{ID: "n1", UserID: "u1", AccountID: "acc-1", Model: "img", BillingUnit: usage.BillingUnitImage, BillingQuantity: 1, CreatedAt: now},
		{ID: "o1", UserID: "u2", AccountID: "acc-1", Model: "gpt", ProviderModel: "gpt-5", InputTokens: 1, CreatedAt: now},
	}
}

func TestConformanceVendorTokenSums(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		for _, e := range vendorTokenEvents(now) {
			s.Record(e)
			if err := s.LastUsageError(); err != nil {
				t.Fatalf("record %s: %v", e.ID, err)
			}
		}
		got, err := s.VendorTokenSums(ctx, usage.Query{UserID: "u1"}, "")
		if err != nil {
			t.Fatal(err)
		}
		sort.Slice(got, func(i, j int) bool {
			a, b := got[i], got[j]
			if a.AccountID != b.AccountID {
				return a.AccountID < b.AccountID
			}
			return !a.LongContext && b.LongContext
		})
		if len(got) != 3 {
			t.Fatalf("buckets = %+v, want 3", got)
		}
		b := got[0] // acc-1 short
		if b.AccountID != "acc-1" || b.ProviderModel != "gpt-5" || b.LongContext || b.Requests != 2 ||
			b.InputTokens != 300 || b.OutputTokens != 30 || b.CachedTokens != 5 || b.CacheWriteTokens != 7 || b.WindowResetAt != nil {
			t.Fatalf("short bucket = %+v", b)
		}
		if l := got[1]; !l.LongContext || l.Requests != 1 || l.InputTokens != 250000 {
			t.Fatalf("long bucket = %+v", l)
		}
		if c := got[2]; c.AccountID != "acc-2" || c.Requests != 1 {
			t.Fatalf("acc-2 bucket = %+v", c)
		}

		byModel, err := s.VendorTokenSums(ctx, usage.Query{UserID: "u1"}, "model")
		if err != nil {
			t.Fatal(err)
		}
		keys := map[string]int{}
		for _, b := range byModel {
			keys[b.Key] += b.Requests
		}
		if keys["gpt"] != 3 || keys["claude"] != 1 || len(keys) != 2 {
			t.Fatalf("group keys = %v", keys)
		}

		// AccountID exact filter.
		acc, err := s.VendorTokenSums(ctx, usage.Query{ScopeAll: true, AccountID: "acc-2"}, "")
		if err != nil || len(acc) != 1 || acc[0].AccountID != "acc-2" {
			t.Fatalf("account filter = %+v, %v", acc, err)
		}
		page, err := s.Query(usage.Query{ScopeAll: true, AccountID: "acc-2", Limit: 50, Page: 1})
		if err != nil || len(page.Data) != 1 || page.Data[0].ID != "v3" {
			t.Fatalf("Query account filter = %+v, %v", page.Data, err)
		}
		st, err := s.Stats(usage.Query{ScopeAll: true, AccountID: "acc-2"})
		if err != nil || st.Totals.TotalRequests != 1 {
			t.Fatalf("Stats account filter = %+v, %v", st.Totals, err)
		}

		// A non-admin scope sees only their own rows.
		own, err := s.VendorTokenSums(ctx, usage.Query{UserID: "u2"}, "")
		if err != nil || len(own) != 1 || own[0].Requests != 1 || own[0].InputTokens != 1 {
			t.Fatalf("scoped = %+v, %v", own, err)
		}
		if _, err := s.VendorTokenSums(ctx, usage.Query{ScopeAll: true}, "bogus"); err == nil {
			t.Fatal("invalid group_by must error")
		}
	})
}

// vendorDayEvents are three rows of acc-1 around midnight UTC and one row of
// another account (never counted under the acc-1 filter).
func vendorDayEvents() []usage.Event {
	return []usage.Event{
		{ID: "d1", UserID: "u1", AccountID: "acc-1", Model: "m", InputTokens: 1, CreatedAt: time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC)},
		{ID: "d2", UserID: "u1", AccountID: "acc-1", Model: "m", InputTokens: 2, CreatedAt: time.Date(2026, 12, 5, 23, 30, 0, 0, time.UTC)},
		{ID: "d3", UserID: "u2", AccountID: "acc-1", Model: "m", InputTokens: 4, CreatedAt: time.Date(2026, 12, 6, 0, 30, 0, 0, time.UTC)},
		{ID: "x1", UserID: "u1", AccountID: "acc-2", Model: "m", InputTokens: 8, CreatedAt: time.Date(2026, 12, 6, 0, 30, 0, 0, time.UTC)},
	}
}

// TestConformanceVendorTokenSumsByLocalDay: groupBy "day" keys each bucket by
// the local calendar day (YYYY-MM-DD) of created_at at Query.TZOffsetMinutes
// (minutes east of UTC), so a cost report's day rows follow the viewer's
// midnight. Want maps day -> input tokens (each row's are distinct powers of 2).
func TestConformanceVendorTokenSumsByLocalDay(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		for _, e := range vendorDayEvents() {
			if err := s.Record(e); err != nil {
				t.Fatalf("record %s: %v", e.ID, err)
			}
		}
		for offset, want := range map[int]map[string]int64{
			0:    {"2026-12-05": 3, "2026-12-06": 4},
			60:   {"2026-12-05": 1, "2026-12-06": 6},
			-120: {"2026-12-04": 1, "2026-12-05": 6},
			-90:  {"2026-12-04": 1, "2026-12-05": 6},
			330:  {"2026-12-05": 1, "2026-12-06": 6},
		} {
			got, err := s.VendorTokenSums(context.Background(), usage.Query{ScopeAll: true, AccountID: "acc-1", TZOffsetMinutes: offset}, "day")
			if err != nil {
				t.Fatalf("offset %d: %v", offset, err)
			}
			days := map[string]int64{}
			for _, b := range got {
				days[b.Key] += b.InputTokens
			}
			if len(days) != len(want) {
				t.Errorf("offset %d: days = %v, want %v", offset, days, want)
				continue
			}
			for k, v := range want {
				if days[k] != v {
					t.Errorf("offset %d: days = %v, want %v", offset, days, want)
					break
				}
			}
		}
	})
}
