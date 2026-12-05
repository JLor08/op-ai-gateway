// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package usage

import (
	"context"
	"sort"
	"testing"
	"time"
)

func TestRecorderVendorTokenSums(t *testing.T) {
	r := NewRecorder()
	now := time.Now()
	for _, e := range []Event{
		{ID: "v1", UserID: "u1", AccountID: "acc-1", Model: "gpt", ProviderModel: "gpt-5", InputTokens: 100, OutputTokens: 10, CachedTokens: 5, CreatedAt: now},
		{ID: "v2", UserID: "u1", AccountID: "acc-1", Model: "gpt", ProviderModel: "gpt-5", InputTokens: 200, OutputTokens: 20, CacheWriteTokens: 7, CreatedAt: now},
		{ID: "v3", UserID: "u1", AccountID: "acc-2", Model: "claude", ProviderModel: "claude-x", InputTokens: 50, OutputTokens: 5, CreatedAt: now},
		{ID: "v4", UserID: "u1", AccountID: "acc-1", Model: "gpt", ProviderModel: "gpt-5", InputTokens: 250000, OutputTokens: 1, CreatedAt: now},
		{ID: "s1", UserID: "u1", Model: "local", InputTokens: 999, CreatedAt: now},
		{ID: "n1", UserID: "u1", AccountID: "acc-1", Model: "img", BillingUnit: BillingUnitImage, BillingQuantity: 1, CreatedAt: now},
		{ID: "o1", UserID: "u2", AccountID: "acc-1", Model: "gpt", ProviderModel: "gpt-5", InputTokens: 1, CreatedAt: now},
	} {
		_ = r.Record(e)
	}
	ctx := context.Background()
	got, err := r.VendorTokenSums(ctx, Query{UserID: "u1"}, "")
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
	b := got[0]
	if b.AccountID != "acc-1" || b.ProviderModel != "gpt-5" || b.LongContext || b.Requests != 2 ||
		b.InputTokens != 300 || b.OutputTokens != 30 || b.CachedTokens != 5 || b.CacheWriteTokens != 7 || b.WindowResetAt != nil {
		t.Fatalf("short bucket = %+v", b)
	}
	if l := got[1]; !l.LongContext || l.Requests != 1 || l.InputTokens != 250000 {
		t.Fatalf("long bucket = %+v", l)
	}
	byModel, err := r.VendorTokenSums(ctx, Query{UserID: "u1"}, "model")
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
	acc, err := r.VendorTokenSums(ctx, Query{ScopeAll: true, AccountID: "acc-2"}, "")
	if err != nil || len(acc) != 1 || acc[0].AccountID != "acc-2" {
		t.Fatalf("account filter = %+v, %v", acc, err)
	}
	st, _ := r.Stats(Query{ScopeAll: true, AccountID: "acc-2"})
	if st.Totals.TotalRequests != 1 {
		t.Fatalf("Stats account filter = %d", st.Totals.TotalRequests)
	}
	own, err := r.VendorTokenSums(ctx, Query{UserID: "u2"}, "")
	if err != nil || len(own) != 1 || own[0].InputTokens != 1 {
		t.Fatalf("scoped = %+v, %v", own, err)
	}
	if _, err := r.VendorTokenSums(ctx, Query{ScopeAll: true}, "bogus"); err == nil {
		t.Fatal("invalid group_by must error")
	}
}
