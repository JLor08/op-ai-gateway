// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package usage

import (
	"context"
	"testing"
	"time"
)

func TestRecorderVendorTokenSumsSplitsByWindow(t *testing.T) {
	r := NewRecorder()
	now := time.Now()
	w1 := now.Add(time.Hour)
	w2 := now.Add(6 * time.Hour)
	for _, e := range []Event{
		{ID: "w1a", UserID: "u1", AccountID: "acc-1", Model: "m", InputTokens: 10, CreatedAt: now, VendorWindowResetAt: &w1},
		{ID: "w1b", UserID: "u1", AccountID: "acc-1", Model: "m", InputTokens: 20, CreatedAt: now, VendorWindowResetAt: &w1},
		{ID: "w2a", UserID: "u1", AccountID: "acc-1", Model: "m", InputTokens: 40, CreatedAt: now, VendorWindowResetAt: &w2},
	} {
		_ = r.Record(e)
	}
	got, err := r.VendorTokenSums(context.Background(), Query{UserID: "u1"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("buckets = %+v, want one per window", got)
	}
	for _, b := range got {
		switch {
		case b.WindowResetAt == nil:
			t.Fatalf("bucket without WindowResetAt: %+v", b)
		case b.WindowResetAt.Equal(w1):
			if b.Requests != 2 || b.InputTokens != 30 {
				t.Errorf("window 1 bucket = %+v", b)
			}
		case b.WindowResetAt.Equal(w2):
			if b.Requests != 1 || b.InputTokens != 40 {
				t.Errorf("window 2 bucket = %+v", b)
			}
		}
	}
}

func TestRecorderVendorTokenSumsWindowMinutesAndSpan(t *testing.T) {
	r := NewRecorder()
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	w := t0.Add(48 * time.Hour)
	for _, e := range []Event{
		{ID: "a", UserID: "u1", AccountID: "acc-1", Model: "m", CreatedAt: t0, VendorWindowResetAt: &w, VendorWindowMinutes: 10080},
		{ID: "b", UserID: "u1", AccountID: "acc-1", Model: "m", CreatedAt: t0.Add(time.Hour), VendorWindowResetAt: &w, VendorWindowMinutes: 10080},
		{ID: "c", UserID: "u1", AccountID: "acc-1", Model: "m", CreatedAt: t0.Add(2 * time.Hour), VendorWindowResetAt: &w},
	} {
		_ = r.Record(e)
	}
	got, err := r.VendorTokenSums(context.Background(), Query{UserID: "u1"}, "")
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
}

func TestRecorderVendorAccountEvents(t *testing.T) {
	r := NewRecorder()
	now := time.Now().UTC().Truncate(time.Second)
	for _, e := range []Event{
		{ID: "b", UserID: "u1", AccountID: "acc-1", Model: "m", CreatedAt: now},
		{ID: "a", UserID: "u1", AccountID: "acc-1", Model: "m", CreatedAt: now.Add(-time.Hour)},
		{ID: "c", UserID: "u2", AccountID: "acc-1", Model: "m", CreatedAt: now.Add(time.Minute)},
		{ID: "other", UserID: "u1", AccountID: "acc-2", Model: "m", CreatedAt: now},
		{ID: "img", UserID: "u1", AccountID: "acc-1", Model: "i", BillingUnit: BillingUnitImage, BillingQuantity: 1, CreatedAt: now},
		{ID: "self", UserID: "u1", Model: "local", CreatedAt: now},
		{ID: "late", UserID: "u1", AccountID: "acc-1", Model: "m", CreatedAt: now.Add(3 * time.Hour)},
	} {
		_ = r.Record(e)
	}
	ids := func(from, to time.Time) []string {
		got, err := r.VendorAccountEvents(context.Background(), "acc-1", from, to)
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
}
