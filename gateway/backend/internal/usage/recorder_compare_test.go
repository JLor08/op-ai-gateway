// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package usage

import (
	"context"
	"reflect"
	"testing"
	"time"
)

// TestRecorderCompareTokenSums covers the memory store's own paths on a small
// chain. The full fixture, which the memory store shares with both SQL
// dialects, is TestConformanceCompareTokenSums in internal/store.
func TestRecorderCompareTokenSums(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	ev := func(id string, created time.Time, input int) Event {
		return Event{
			ID: id, UserID: "u", SessionID: "S", SessionSource: "chat", Model: "m",
			InputTokens: input, OutputTokens: 1, LatencyMS: 1000, CreatedAt: created,
		}
	}
	failed := ev("e2", t0.Add(20*time.Second), 0)
	failed.Status = "error"
	r := NewRecorder()
	for _, e := range []Event{
		ev("e1", t0, 1000),
		failed,                                 // a failed request without usage: no predecessor
		ev("e3", t0.Add(60*time.Second), 1500), // reads e1
		{ID: "x", UserID: "u", Model: "img", BillingUnit: BillingUnitImage, BillingQuantity: 1, CreatedAt: t0},
	} {
		_ = r.Record(e)
	}
	ctx := context.Background()

	got, err := r.CompareTokenSums(ctx, Query{UserID: "u"}, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []CompareBucket{{Requests: 3, Estimated: 2, CacheReadTokens: 1000, CacheWriteTokens: 1500, OutputTokens: 3}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	// e1 lies outside the time range and the id list and still counts.
	q := Query{UserID: "u", IDs: []string{"e3"}, TimeFrom: t0.Add(30 * time.Second)}
	got, err = r.CompareTokenSums(ctx, q, CompareGroupByEvent)
	if err != nil {
		t.Fatal(err)
	}
	want = []CompareBucket{{Key: "e3", Requests: 1, Estimated: 1, CacheReadTokens: 1000, CacheWriteTokens: 500, OutputTokens: 1}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("event: got %+v, want %+v", got, want)
	}

	if got, err := r.CompareTokenSums(ctx, Query{UserID: "u", IDs: []string{}}, ""); err != nil || len(got) != 0 {
		t.Fatalf("empty IDs = %+v, %v; want no bucket", got, err)
	}
	if _, err := r.CompareTokenSums(ctx, Query{UserID: "u"}, "nope"); err == nil {
		t.Fatal("unknown groupBy: want an error")
	}
}
