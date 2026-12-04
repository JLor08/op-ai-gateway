// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"testing"
	"time"
)

func TestConformancePriceListRoundTrip(t *testing.T) {
	forEachDialect(t, func(t *testing.T, st *SQLStore) {
		ctx := context.Background()
		if _, ok, err := st.ActivePriceList(ctx); err != nil || ok {
			t.Fatalf("fresh store: ok=%v err=%v", ok, err)
		}
		first := PriceList{
			Source: "url", SourceRef: "https://example.test/p.json",
			LoadedAt: time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC), ModelCount: 3, Body: `{"models":{}}`,
		}
		if err := st.SetActivePriceList(ctx, first); err != nil {
			t.Fatal(err)
		}
		got, ok, err := st.ActivePriceList(ctx)
		if err != nil || !ok {
			t.Fatalf("get: ok=%v err=%v", ok, err)
		}
		if got.Source != first.Source || got.SourceRef != first.SourceRef || !got.LoadedAt.Equal(first.LoadedAt) ||
			got.ModelCount != 3 || got.Body != first.Body {
			t.Fatalf("round trip = %+v", got)
		}

		second := PriceList{
			Source: "upload", SourceRef: "prices.json",
			LoadedAt: first.LoadedAt.Add(time.Hour), ModelCount: 7, Body: `{"models":{"a":{}}}`,
		}
		if err := st.SetActivePriceList(ctx, second); err != nil {
			t.Fatal(err)
		}
		got, _, _ = st.ActivePriceList(ctx)
		if got.Source != "upload" || got.ModelCount != 7 || got.Body != second.Body {
			t.Fatalf("second set did not replace: %+v", got)
		}
		var rows int
		if err := st.queryRow(ctx, `select count(*) from pricing_price_list`).Scan(&rows); err != nil || rows != 1 {
			t.Fatalf("rows = %d err=%v", rows, err)
		}

		if err := st.ClearActivePriceList(ctx); err != nil {
			t.Fatal(err)
		}
		if _, ok, _ := st.ActivePriceList(ctx); ok {
			t.Fatal("list still present after clear")
		}
		if err := st.ClearActivePriceList(ctx); err != nil {
			t.Fatalf("clearing an empty store: %v", err)
		}
	})
}
