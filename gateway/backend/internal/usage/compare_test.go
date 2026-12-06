// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package usage

import (
	"testing"
	"time"
)

func TestCompareSplit(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	prev := func(prompt int64, finished time.Time) *ComparePrev {
		return &ComparePrev{Prompt: prompt, FinishedAt: finished}
	}
	type want struct {
		input, read, write int64
		estimated, ok      bool
	}
	for _, tc := range []struct {
		name  string
		row   CompareRowTokens
		start time.Time
		prev  *ComparePrev
		want  want
	}{
		{
			name: "vendor with a recorded write keeps the recorded split",
			row:  CompareRowTokens{AccountID: "acc", Input: 100, Cached: 500, CacheWrite: 400, Output: 7},
			want: want{input: 100, read: 500, write: 400, ok: true},
		},
		{
			name: "vendor without a write derives the write",
			row:  CompareRowTokens{AccountID: "acc", Input: 700, Cached: 300, Output: 7},
			want: want{input: 0, read: 300, write: 700, estimated: true, ok: true},
		},
		{
			name:  "chained without a predecessor writes the whole prompt",
			row:   CompareRowTokens{Input: 1000, Chained: true},
			start: t0,
			want:  want{input: 0, read: 0, write: 1000, estimated: true, ok: true},
		},
		{
			name:  "chained continuation reads the previous prompt",
			row:   CompareRowTokens{Input: 200, Cached: 1300, Chained: true},
			start: t0.Add(60 * time.Second),
			prev:  prev(1000, t0),
			want:  want{input: 0, read: 1000, write: 500, estimated: true, ok: true},
		},
		{
			name:  "a gap of exactly the TTL still reads",
			row:   CompareRowTokens{Input: 1500, Chained: true},
			start: t0.Add(CompareTTL),
			prev:  prev(1000, t0),
			want:  want{input: 0, read: 1000, write: 500, estimated: true, ok: true},
		},
		{
			name:  "a shrunk prompt reads nothing",
			row:   CompareRowTokens{Input: 400, Chained: true},
			start: t0.Add(60 * time.Second),
			prev:  prev(1500, t0),
			want:  want{input: 0, read: 0, write: 400, estimated: true, ok: true},
		},
		{
			name:  "a gap above the TTL reads nothing",
			row:   CompareRowTokens{Input: 1500, Chained: true},
			start: t0.Add(301 * time.Second),
			prev:  prev(1000, t0),
			want:  want{input: 0, read: 0, write: 1500, estimated: true, ok: true},
		},
		{
			name:  "an empty prompt is never chained",
			row:   CompareRowTokens{Output: 0, Chained: true},
			start: t0.Add(60 * time.Second),
			prev:  prev(1000, t0),
			want:  want{ok: true},
		},
		{
			name: "no chain is plain input",
			row:  CompareRowTokens{Input: 800, Output: 3},
			want: want{input: 800, read: 0, write: 0, ok: true},
		},
		{
			name: "no chain ignores a recorded local cache read",
			row:  CompareRowTokens{Input: 300, Cached: 500},
			want: want{input: 800, read: 0, write: 0, ok: true},
		},
		{
			name: "an image row is not token-metered",
			row:  CompareRowTokens{BillingUnit: BillingUnitImage, Input: 10, Chained: true},
			want: want{ok: false},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input, read, write, estimated, ok := CompareSplit(tc.row, tc.start, tc.prev)
			got := want{input: input, read: read, write: write, estimated: estimated, ok: ok}
			if got != tc.want {
				t.Fatalf("CompareSplit = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestCompareChainFrom(t *testing.T) {
	early := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	late := early.Add(24 * time.Hour)
	for name, tc := range map[string]struct {
		q    Query
		want time.Time
	}{
		"no bound":      {Query{}, time.Time{}},
		"upper ignored": {Query{To: late, TimeTo: late}, time.Time{}},
		"From":          {Query{From: early}, early.Add(-CompareChainLookback)},
		"TimeFrom":      {Query{TimeFrom: early}, early.Add(-CompareChainLookback)},
		"later wins":    {Query{From: early, TimeFrom: late}, late.Add(-CompareChainLookback)},
		"later From":    {Query{From: late, TimeFrom: early}, late.Add(-CompareChainLookback)},
		"in UTC":        {Query{From: early.In(time.FixedZone("CET", 3600))}, early.Add(-CompareChainLookback)},
	} {
		if got := CompareChainFrom(tc.q); !got.Equal(tc.want) || (!got.IsZero() && got.Location() != time.UTC) {
			t.Fatalf("%s: CompareChainFrom = %v, want %v (UTC)", name, got, tc.want)
		}
	}
	if CompareChainLookback != CompareTTL+time.Hour {
		t.Fatalf("CompareChainLookback = %v, want the TTL plus one hour", CompareChainLookback)
	}
}
