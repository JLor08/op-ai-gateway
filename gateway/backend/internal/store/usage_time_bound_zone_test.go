// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"op-ai-gateway/internal/usage"
	"reflect"
	"sort"
	"testing"
	"time"
)

// TestConformanceUsageTimeBoundsIgnoreZone pins that the From/To and
// TimeFrom/TimeTo bounds select rows by instant, whatever zone the bound
// carries. Rows are recorded in UTC (as the gateway does); the bounds name
// the same instants in a zone east of UTC, one west of it, and as a
// time.Now()-style value that carries a monotonic reading. modernc.org/sqlite
// binds a time.Time as its String() text, which keeps the zone and the
// monotonic suffix, and SQLite compares it with the stored UTC text as text;
// sanitizeArgs binds every time in UTC so the comparison is by instant.
func TestConformanceUsageTimeBoundsIgnoreZone(t *testing.T) {
	base := time.Date(2026, 12, 6, 13, 0, 0, 0, time.UTC)
	east := time.FixedZone("CET", 60*60)
	west := time.FixedZone("EST", -5*60*60)
	// A time.Now()-derived value: local zone, monotonic reading kept by Add.
	mono := time.Now()
	monoAt := func(target time.Time) time.Time { return mono.Add(target.Sub(mono)) }

	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		for i, id := range []string{"r1300", "r1330", "r1400"} {
			e := usage.Event{ID: id, UserID: "u", Model: "m", CreatedAt: base.Add(time.Duration(i) * 30 * time.Minute)}
			if err := s.Record(e); err != nil {
				t.Fatalf("record %s: %v", id, err)
			}
		}
		lo, hi := base.Add(15*time.Minute), base.Add(45*time.Minute) // only r1330 lies between
		want := []string{"r1330"}
		for name, conv := range map[string]func(time.Time) time.Time{
			"utc":       func(v time.Time) time.Time { return v },
			"east":      func(v time.Time) time.Time { return v.In(east) },
			"west":      func(v time.Time) time.Time { return v.In(west) },
			"local":     func(v time.Time) time.Time { return v.In(time.Local) },
			"monotonic": monoAt,
		} {
			for field, q := range map[string]usage.Query{
				"From/To":         {UserID: "u", From: conv(lo), To: conv(hi)},
				"TimeFrom/TimeTo": {UserID: "u", TimeFrom: conv(lo), TimeTo: conv(hi)},
			} {
				page, err := s.Query(q)
				if err != nil {
					t.Fatalf("%s %s: %v", name, field, err)
				}
				got := make([]string, 0, len(page.Data))
				for _, r := range page.Data {
					got = append(got, r.ID)
				}
				sort.Strings(got)
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s %s (bounds %v .. %v): got %v, want %v", name, field, conv(lo), conv(hi), got, want)
				}
			}
		}
	})
}

// TestSanitizeArgsBindsTimesInUTC pins the seam itself: a time.Time and a
// non-nil *time.Time become the same instant in UTC without a monotonic
// reading, a nil *time.Time stays as passed, and the caller's slice is left
// untouched.
func TestSanitizeArgsBindsTimesInUTC(t *testing.T) {
	at := time.Date(2026, 12, 6, 14, 15, 0, 0, time.FixedZone("CET", 60*60))
	mono := time.Now()
	var nilTime *time.Time
	in := []any{at, &at, mono, nilTime, "x"}
	out := sanitizeArgs(in)
	for i, want := range []string{"2026-12-06 13:15:00 +0000 UTC", "2026-12-06 13:15:00 +0000 UTC", mono.UTC().String()} {
		got, ok := out[i].(time.Time)
		if !ok || got.String() != want {
			t.Fatalf("arg %d: got %#v, want %s", i, out[i], want)
		}
	}
	if p, ok := out[3].(*time.Time); !ok || p != nil {
		t.Fatalf("nil *time.Time: got %#v", out[3])
	}
	if in[0] != any(at) || in[1] != any(&at) {
		t.Fatal("sanitizeArgs mutated the caller's slice")
	}
}
