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
