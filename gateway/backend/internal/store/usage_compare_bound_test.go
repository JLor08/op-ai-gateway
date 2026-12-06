// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"fmt"
	"op-ai-gateway/internal/usage"
	"reflect"
	"testing"
	"time"
)

// compareBoundFrom is the lower created_at bound of the bounded-chain tests.
var compareBoundFrom = time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)

// compareBoundFixture pins the chain read's time bound
// (usage.CompareChainFrom: the filter's lower bound minus CompareTTL and
// CompareLatencyMargin). Each session is one chain of user u on model m whose
// second row starts within CompareTTL of the first row's end, so without a
// bound the second row reads the first row's prompt.
//
//   - Session X: x2 ran 50 min and finished a minute after the bound; x1
//     finished 52 min before the bound, which is before the bound minus the
//     TTL but within the margin, so it still counts.
//   - Session Y: y2 ran 2 h and finished a minute after the bound; y1 finished
//     2 h 1 min before the bound, which is before the bound minus the TTL and
//     the margin, so with the bound y2 has no predecessor and reads nothing.
func compareBoundFixture() []usage.Event {
	ev := func(id, session string, finished time.Time, latency time.Duration, input int) usage.Event {
		return usage.Event{
			ID: id, UserID: "u", SessionID: session, SessionSource: "claude-code", Model: "m", RequestedModel: "m",
			InputTokens: input, OutputTokens: 10, LatencyMS: latency.Milliseconds(), CreatedAt: finished,
		}
	}
	f := compareBoundFrom
	return []usage.Event{
		ev("x1", "X", f.Add(-52*time.Minute), time.Second, 1000),
		ev("x2", "X", f.Add(time.Minute), 50*time.Minute, 1200), // starts 3 min after x1 finished
		ev("y1", "Y", f.Add(-121*time.Minute), time.Second, 2000),
		ev("y2", "Y", f.Add(time.Minute), 2*time.Hour, 2500), // starts 2 min after y1 finished
	}
}

func TestConformanceCompareChainTimeBound(t *testing.T) {
	forEachCompareStore(t, func(t *testing.T, st usage.Store) {
		ctx := context.Background()
		for _, e := range compareBoundFixture() {
			if err := st.Record(e); err != nil {
				t.Fatalf("record %s: %v", e.ID, err)
			}
		}
		bounded := []usage.CompareBucket{
			{Key: "x2", Requests: 1, Estimated: 1, CacheReadTokens: 1000, CacheWriteTokens: 200, OutputTokens: 10},
			{Key: "y2", Requests: 1, Estimated: 1, CacheWriteTokens: 2500, OutputTokens: 10},
		}
		for name, q := range map[string]usage.Query{
			"TimeFrom": {UserID: "u", TimeFrom: compareBoundFrom},
			"From":     {UserID: "u", From: compareBoundFrom},
			// The later of the two bounds counts.
			"both": {UserID: "u", From: compareBoundFrom.Add(-24 * time.Hour), TimeFrom: compareBoundFrom},
		} {
			got, err := st.CompareTokenSums(ctx, q, usage.CompareGroupByEvent)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			sortCompareBuckets(got)
			if !reflect.DeepEqual(got, bounded) {
				t.Fatalf("%s:\n got %+v\nwant %+v", name, got, bounded)
			}
		}
		// Without a lower bound the chain read is unbounded: y2 reads y1.
		got, err := st.CompareTokenSums(ctx, usage.Query{UserID: "u"}, usage.CompareGroupByEvent)
		if err != nil {
			t.Fatal(err)
		}
		sortCompareBuckets(got)
		want := []usage.CompareBucket{
			{Key: "x1", Requests: 1, Estimated: 1, CacheWriteTokens: 1000, OutputTokens: 10},
			{Key: "x2", Requests: 1, Estimated: 1, CacheReadTokens: 1000, CacheWriteTokens: 200, OutputTokens: 10},
			{Key: "y1", Requests: 1, Estimated: 1, CacheWriteTokens: 2000, OutputTokens: 10},
			{Key: "y2", Requests: 1, Estimated: 1, CacheReadTokens: 2000, CacheWriteTokens: 500, OutputTokens: 10},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("unbounded:\n got %+v\nwant %+v", got, want)
		}
	})
}

// compareSpanFrom is the lower created_at bound of compareSpanFixture's reads.
var compareSpanFrom = time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)

// compareSpanFixture holds more rows than one page (the smallest page is 25
// rows), so session P lands on two pages of the list, newest first.
//
//   - Session P of user u (claude-code, model m): p0 finished two minutes
//     before compareSpanFrom (a predecessor outside the filter), p1..p30 one
//     every 20 s after it; p15's prompt shrank, p23 starts after a gap longer
//     than the TTL, p30 is above the long-context threshold.
//   - Session P of user u2: w1..w4 share the session id on the same model, in
//     a chain of their own.
//   - Session Q of user u (codex, model m2): q1..q8.
//   - n1..n3 of user u have no session (model m2); v1 is a vendor row of
//     user u with a recorded cache write.
func compareSpanFixture() []usage.Event {
	f := compareSpanFrom
	ev := func(id, user, session, source, model string, finished time.Time, input int) usage.Event {
		return usage.Event{
			ID: id, UserID: user, SessionID: session, SessionSource: source, Model: model, RequestedModel: model,
			InputTokens: input, OutputTokens: 10, LatencyMS: 1000, CreatedAt: finished,
		}
	}
	out := []usage.Event{ev("p0", "u", "P", "claude-code", "m", f.Add(-2*time.Minute), 900)}
	for i := 1; i <= 30; i++ {
		finished := f.Add(time.Duration(i) * 20 * time.Second)
		if i >= 23 {
			finished = finished.Add(6 * time.Minute)
		}
		input := 1000 + 100*i
		switch i {
		case 15:
			input = 500
		case 30:
			input = 250000
		}
		out = append(out, ev(fmt.Sprintf("p%02d", i), "u", "P", "claude-code", "m", finished, input))
	}
	for i := 1; i <= 4; i++ {
		out = append(out, ev(fmt.Sprintf("w%d", i), "u2", "P", "claude-code", "m", f.Add(time.Duration(i)*50*time.Second+11*time.Second), 5000+i))
	}
	for i := 1; i <= 8; i++ {
		out = append(out, ev(fmt.Sprintf("q%d", i), "u", "Q", "codex", "m2", f.Add(time.Duration(i)*75*time.Second+7*time.Second), 2000+10*i))
	}
	for i := 1; i <= 3; i++ {
		out = append(out, ev(fmt.Sprintf("n%d", i), "u", "", "", "m2", f.Add(time.Duration(i)*100*time.Second+3*time.Second), 800))
	}
	v := ev("v1", "u", "V", "claude-code", "m", f.Add(333*time.Second), 100)
	v.AccountID, v.CachedTokens, v.CacheWriteTokens = "acc", 500, 400
	return append(out, v)
}

// compareBucketsByKey indexes buckets by Key; each key must be unique (one
// bucket per event).
func compareBucketsByKey(t *testing.T, buckets []usage.CompareBucket) map[string]usage.CompareBucket {
	t.Helper()
	out := make(map[string]usage.CompareBucket, len(buckets))
	for _, b := range buckets {
		if _, dup := out[b.Key]; dup {
			t.Fatalf("two buckets for key %q", b.Key)
		}
		out[b.Key] = b
	}
	return out
}

// sumCompareBuckets folds per-event buckets into per-(group key, tier)
// buckets, with key mapping an event id to its group value.
func sumCompareBuckets(events map[string]usage.CompareBucket, key func(id string) string) []usage.CompareBucket {
	type id struct {
		key  string
		long bool
	}
	acc := make(map[id]*usage.CompareBucket)
	for eventID, b := range events {
		k := id{key: key(eventID), long: b.LongContext}
		s := acc[k]
		if s == nil {
			s = &usage.CompareBucket{Key: k.key, LongContext: k.long}
			acc[k] = s
		}
		s.Requests += b.Requests
		s.Estimated += b.Estimated
		s.InputTokens += b.InputTokens
		s.CacheReadTokens += b.CacheReadTokens
		s.CacheWriteTokens += b.CacheWriteTokens
		s.OutputTokens += b.OutputTokens
	}
	out := make([]usage.CompareBucket, 0, len(acc))
	for _, b := range acc {
		out = append(out, *b)
	}
	sortCompareBuckets(out)
	return out
}

// TestConformanceComparePageBoundary is spec §6.4 on the store: a session
// whose rows land on two pages gets the same per-row values on each page as
// with every row on one page, and those values sum to the session's group,
// with a lower time bound set so the bounded chain read is exercised.
func TestConformanceComparePageBoundary(t *testing.T) {
	forEachCompareStore(t, func(t *testing.T, st usage.Store) {
		ctx := context.Background()
		events := compareSpanFixture()
		session := make(map[string]string, len(events))
		for _, e := range events {
			if err := st.Record(e); err != nil {
				t.Fatalf("record %s: %v", e.ID, err)
			}
			session[e.ID] = e.SessionID
		}
		q := usage.Query{UserID: "u", TimeFrom: compareSpanFrom}
		pageRows := func(page, limit int) map[string]usage.CompareBucket {
			t.Helper()
			lq := q
			lq.Page, lq.Limit = page, limit
			p, err := st.Query(lq)
			if err != nil {
				t.Fatal(err)
			}
			ids := make([]string, len(p.Data))
			for i, r := range p.Data {
				ids[i] = r.ID
			}
			cq := q
			cq.IDs = ids
			got, err := st.CompareTokenSums(ctx, cq, usage.CompareGroupByEvent)
			if err != nil {
				t.Fatal(err)
			}
			return compareBucketsByKey(t, got)
		}
		all := pageRows(1, 100)
		first, second := pageRows(1, 25), pageRows(2, 25)
		if len(first)+len(second) != len(all) {
			t.Fatalf("pages hold %d + %d rows, one page %d", len(first), len(second), len(all))
		}
		var onFirst, onSecond bool
		for id, b := range first {
			onFirst = onFirst || session[id] == "P"
			if b != all[id] {
				t.Fatalf("%s on page 1 = %+v, on one page %+v", id, b, all[id])
			}
		}
		for id, b := range second {
			onSecond = onSecond || session[id] == "P"
			if b != all[id] {
				t.Fatalf("%s on page 2 = %+v, on one page %+v", id, b, all[id])
			}
		}
		if !onFirst || !onSecond {
			t.Fatalf("session P is not split across the pages (page 1: %v, page 2: %v)", onFirst, onSecond)
		}
		// p01 reads p00, which finished before the time bound.
		if want := (usage.CompareBucket{Key: "p01", Requests: 1, Estimated: 1, CacheReadTokens: 900, CacheWriteTokens: 200, OutputTokens: 10}); all["p01"] != want {
			t.Fatalf("p01 = %+v, want %+v", all["p01"], want)
		}
		groups, err := st.CompareTokenSums(ctx, q, "session")
		if err != nil {
			t.Fatal(err)
		}
		sortCompareBuckets(groups)
		if want := sumCompareBuckets(all, func(id string) string { return session[id] }); !reflect.DeepEqual(groups, want) {
			t.Fatalf("session groups:\n got %+v\nwant %+v (sum of the page rows)", groups, want)
		}
	})
}

// TestConformanceCompareGroupEqualsRowSum holds the group buckets of every
// dimension the Activity view groups the comparison by to the sum of their
// member rows' buckets, on the all-users scope with a lower time bound.
func TestConformanceCompareGroupEqualsRowSum(t *testing.T) {
	forEachCompareStore(t, func(t *testing.T, st usage.Store) {
		ctx := context.Background()
		byID := make(map[string]usage.Event)
		for _, e := range compareSpanFixture() {
			if err := st.Record(e); err != nil {
				t.Fatalf("record %s: %v", e.ID, err)
			}
			byID[e.ID] = e
		}
		q := usage.Query{ScopeAll: true, TimeFrom: compareSpanFrom}
		rows, err := st.CompareTokenSums(ctx, q, usage.CompareGroupByEvent)
		if err != nil {
			t.Fatal(err)
		}
		perEvent := compareBucketsByKey(t, rows)
		for groupBy, key := range map[string]func(e usage.Event) string{
			"session": func(e usage.Event) string { return e.SessionID },
			"model":   func(e usage.Event) string { return e.Model },
			"user":    func(e usage.Event) string { return e.UserID },
		} {
			groups, err := st.CompareTokenSums(ctx, q, groupBy)
			if err != nil {
				t.Fatalf("%s: %v", groupBy, err)
			}
			sortCompareBuckets(groups)
			want := sumCompareBuckets(perEvent, func(id string) string { return key(byID[id]) })
			if !reflect.DeepEqual(groups, want) {
				t.Fatalf("%s groups:\n got %+v\nwant %+v (sum of the rows)", groupBy, groups, want)
			}
		}
	})
}
