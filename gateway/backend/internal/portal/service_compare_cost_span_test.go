// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"fmt"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
	"path/filepath"
	"testing"
	"time"
)

// compareSpanFrom is the lower created_at bound the page-boundary and
// group-sum tests read with, so the store's time-bounded chain read is
// exercised.
var compareSpanFrom = time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)

// compareSpanEvents holds more rows than one page (the smallest page is 25
// rows), so session P lands on two pages of the list, newest first.
//
//   - Session P of usr_1 (claude-code, model m): p00 finished two minutes
//     before compareSpanFrom (a predecessor outside the filter), p01..p30 one
//     every 20 s after it; p15's prompt shrank, p23 starts after a gap longer
//     than the TTL, p30 is above the long-context threshold.
//   - Session P of usr_2: w1..w4 share the session id and model, in a chain
//     of their own.
//   - Session Q of usr_1 (codex, model m2): q1..q8.
//   - n1..n3 of usr_1 have no session (model m2); v1 is a vendor row of
//     usr_1 with a recorded cache write; i1 is an image row of usr_2.
func compareSpanEvents() []usage.Event {
	f := compareSpanFrom
	ev := func(id, user, session, source, model string, finished time.Time, input int) usage.Event {
		return usage.Event{
			ID: id, UserID: user, SessionID: session, SessionSource: source, Model: model, RequestedModel: model,
			InputTokens: input, OutputTokens: 10, LatencyMS: 1000, CreatedAt: finished,
		}
	}
	out := []usage.Event{ev("p00", "usr_1", "P", "claude-code", "m", f.Add(-2*time.Minute), 900)}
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
		out = append(out, ev(fmt.Sprintf("p%02d", i), "usr_1", "P", "claude-code", "m", finished, input))
	}
	for i := 1; i <= 4; i++ {
		out = append(out, ev(fmt.Sprintf("w%d", i), "usr_2", "P", "claude-code", "m", f.Add(time.Duration(i)*50*time.Second+11*time.Second), 5000+i))
	}
	for i := 1; i <= 8; i++ {
		out = append(out, ev(fmt.Sprintf("q%d", i), "usr_1", "Q", "codex", "m2", f.Add(time.Duration(i)*75*time.Second+7*time.Second), 2000+10*i))
	}
	for i := 1; i <= 3; i++ {
		out = append(out, ev(fmt.Sprintf("n%d", i), "usr_1", "", "", "m2", f.Add(time.Duration(i)*100*time.Second+3*time.Second), 800))
	}
	v := ev("v1", "usr_1", "V", "claude-code", "m", f.Add(333*time.Second), 100)
	v.AccountID, v.CachedTokens, v.CacheWriteTokens = "acc", 500, 400
	img := ev("i1", "usr_2", "", "", "img", f.Add(444*time.Second), 0)
	img.OutputTokens, img.BillingUnit, img.BillingQuantity = 0, usage.BillingUnitImage, 1
	return append(out, v, img)
}

// forEachCompareUsageLeg runs run with a Service over each usage store the
// portal can reach: memory, a migrated SQLite file and, when
// OP_AI_GATEWAY_TEST_POSTGRES_DSN is set, a PostgreSQL database of the test's
// own (openOwnPostgresStore). events are recorded and the compare overrides
// set.
func forEachCompareUsageLeg(t *testing.T, events []usage.Event, run func(t *testing.T, svc *Service)) {
	legs := map[string]func(t *testing.T) usage.Store{
		"memory": func(*testing.T) usage.Store { return usage.NewRecorder() },
		"sqlite": func(t *testing.T) usage.Store {
			st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "usage.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { st.Close() })
			if err := st.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			return st
		},
		"postgres": func(t *testing.T) usage.Store { return openOwnPostgresStore(t, "op_portal_compare_") },
	}
	for _, name := range []string{"memory", "sqlite", "postgres"} {
		t.Run(name, func(t *testing.T) {
			st := legs[name](t)
			for _, e := range events {
				if err := st.Record(e); err != nil {
					t.Fatalf("record %s: %v", e.ID, err)
				}
			}
			settings := NewMemorySystemSettings()
			if err := settings.SetSystemSetting(context.Background(), vendorModelPriceOverridesKey, compareTestOverrides, fixedClock()()); err != nil {
				t.Fatal(err)
			}
			run(t, NewService(ServiceDeps{Usage: st, SystemSettings: settings, Clock: fixedClock()}))
		})
	}
}

// compareRowValue is what a row or group shows in the compare column.
type compareRowValue struct {
	usd       *float64
	estimated bool
}

func comparePageValues(t *testing.T, svc *Service, tok auth.Token, q usage.Query, page, limit int) (map[string]compareRowValue, map[string]string) {
	t.Helper()
	q.Page, q.Limit = page, limit
	p, err := svc.Usage(tok, q)
	if err != nil {
		t.Fatalf("Usage page %d/%d: %v", page, limit, err)
	}
	values := make(map[string]compareRowValue, len(p.Data))
	sessions := make(map[string]string, len(p.Data))
	for _, r := range p.Data {
		values[r.ID] = compareRowValue{usd: r.CompareCostUSD, estimated: r.CompareCostEstimated}
		sessions[r.ID] = r.SessionID
	}
	return values, sessions
}

func sameCompareValue(a, b compareRowValue) bool {
	if a.estimated != b.estimated || (a.usd == nil) != (b.usd == nil) {
		return false
	}
	return a.usd == nil || *a.usd == *b.usd
}

// TestUsageCompareCostPageBoundary is spec §6.4: a session whose rows land on
// two pages of the flat list gets the same values on each page as with every
// row on one page, and the session's rows sum to its group value. The list is
// read from a time bound on, so the store's bounded chain read decides.
func TestUsageCompareCostPageBoundary(t *testing.T) {
	forEachCompareUsageLeg(t, compareSpanEvents(), func(t *testing.T, svc *Service) {
		tok := compareTestToken()
		q := usage.Query{CompareModel: "cmp", TimeFrom: compareSpanFrom}
		all, sessions := comparePageValues(t, svc, tok, q, 1, 100)
		first, _ := comparePageValues(t, svc, tok, q, 1, 25)
		second, _ := comparePageValues(t, svc, tok, q, 2, 25)
		if len(first)+len(second) != len(all) {
			t.Fatalf("pages hold %d + %d rows, one page %d", len(first), len(second), len(all))
		}
		var onFirst, onSecond bool
		for page, values := range []map[string]compareRowValue{first, second} {
			for id, v := range values {
				if sessions[id] == "P" {
					onFirst, onSecond = onFirst || page == 0, onSecond || page == 1
				}
				if !sameCompareValue(v, all[id]) {
					t.Fatalf("%s on page %d = %+v, on one page %+v", id, page+1, v, all[id])
				}
			}
		}
		if !onFirst || !onSecond {
			t.Fatalf("session P is not split across the pages (page 1: %v, page 2: %v)", onFirst, onSecond)
		}
		// p01 reads p00, which finished before the time bound: read 900, write 200.
		approx12(t, "p01", all["p01"].usd, 900*1e-7+200*1.25e-6+10*2e-6)

		groups, err := svc.UsageGroups(tok, q, "session")
		if err != nil {
			t.Fatal(err)
		}
		var sum float64
		for id, v := range all {
			if sessions[id] == "P" && v.usd != nil {
				sum += *v.usd
			}
		}
		for _, g := range groups {
			if g.Key == "P" {
				approx12(t, "group P", g.CompareCostUSD, sum)
				return
			}
		}
		t.Fatal("no group P")
	})
}

// TestUsageGroupsCompareCostEqualsRowSumByDimension holds every group of the
// session, model and user dimensions, on the all-users scope from a time
// bound on, to the sum of its member rows (fetched the way the Activity view
// opens a group), and an image-only group to nil.
func TestUsageGroupsCompareCostEqualsRowSumByDimension(t *testing.T) {
	admin := auth.Token{UserID: "usr_admin", Scopes: []string{"gateway:use", "admin"}}
	members := map[string]func(q usage.Query, key string) usage.Query{
		"session": func(q usage.Query, key string) usage.Query {
			q.SessionIDExact, q.HasSessionIDExact = key, true
			return q
		},
		"model": func(q usage.Query, key string) usage.Query {
			q.ModelExact, q.HasModelExact = key, true
			return q
		},
		"user": func(q usage.Query, key string) usage.Query {
			q.FilterUserID = key
			return q
		},
	}
	forEachCompareUsageLeg(t, compareSpanEvents(), func(t *testing.T, svc *Service) {
		q := usage.Query{ScopeAll: true, CompareModel: "cmp", TimeFrom: compareSpanFrom}
		for _, groupBy := range []string{"session", "model", "user"} {
			groups, err := svc.UsageGroups(admin, q, groupBy)
			if err != nil {
				t.Fatalf("%s: %v", groupBy, err)
			}
			if len(groups) < 2 {
				t.Fatalf("%s: %d groups, want several", groupBy, len(groups))
			}
			for _, g := range groups {
				rows, _ := comparePageValues(t, svc, admin, members[groupBy](q, g.Key), 1, 100)
				var sum float64
				var metered, estimated bool
				for _, r := range rows {
					if r.usd != nil {
						sum += *r.usd
						metered = true
					}
					estimated = estimated || r.estimated
				}
				what := groupBy + " " + g.Key
				if !metered {
					if g.CompareCostUSD != nil {
						t.Fatalf("%s = %v, want nil (no token-metered row)", what, *g.CompareCostUSD)
					}
					continue
				}
				approx12(t, what, g.CompareCostUSD, sum)
				if g.CompareCostEstimated != estimated {
					t.Fatalf("%s estimated = %v, want %v", what, g.CompareCostEstimated, estimated)
				}
			}
		}
		// The image row is model img's only row.
		groups, err := svc.UsageGroups(admin, q, "model")
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range groups {
			if g.Key == "img" && g.CompareCostUSD != nil {
				t.Fatalf("image-only group = %v, want nil", *g.CompareCostUSD)
			}
		}
	})
}
