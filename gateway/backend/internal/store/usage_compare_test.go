// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"op-ai-gateway/internal/usage"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// compareFixtureT0 is when r1, the first request of session S, finished.
var compareFixtureT0 = time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)

// compareFixture is the one CompareTokenSums fixture: forEachCompareStore
// holds the SQL stores (SQLite, Postgres) and the memory store to it.
//
// Session S (claude-code, user u) is one chain on model m: r1 and r2 differ in
// how the model is recorded (r1 has no requested_model) but share the chain.
// r11 (another user) and r12 (another model) share S's session id and would
// break r2's continuation if the partition missed the user or the model. r13
// is a failed request without usage between r1 and r2: it must not become
// r2's predecessor.
//
// Session T (codex) holds t1 and t2, whose starts differ by less than a
// millisecond in the opposite order of their ids. Both stores truncate to the
// millisecond, so the starts tie and the id decides: t1 comes first.
func compareFixture() []usage.Event {
	t0 := compareFixtureT0
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	s := func(id string, created time.Time, latencyMS int64, input, cached, write int) usage.Event {
		return usage.Event{
			ID: id, UserID: "u", SessionID: "S", SessionSource: "claude-code", Model: "m", RequestedModel: "m",
			InputTokens: input, CachedTokens: cached, CacheWriteTokens: write, OutputTokens: 10,
			LatencyMS: latencyMS, CreatedAt: created,
		}
	}
	r1 := s("r1", at(0), 1000, 1000, 0, 0)
	r1.RequestedModel = ""
	r2 := s("r2", at(62), 2000, 200, 1300, 0) // starts t0+60 s
	r2.Model = "m-q4"
	r11 := s("r11", at(31), 1000, 5000, 0, 0)
	r11.UserID = "u2"
	r12 := s("r12", at(31), 1000, 5000, 0, 0)
	r12.Model, r12.RequestedModel = "small", ""
	r13 := s("r13", at(30), 500, 0, 0, 0)
	r13.OutputTokens, r13.Status, r13.HTTPStatus = 0, "error", 503
	t := func(id string, created time.Time, input int) usage.Event {
		e := s(id, created, 1000, input, 0, 0)
		e.SessionID, e.SessionSource = "T", "codex"
		return e
	}
	return []usage.Event{
		r1,
		r2,
		s("r3", at(121), 1000, 400, 0, 0),     // starts t0+120 s; the prompt shrank
		s("r4", at(482), 1000, 600, 0, 0),     // starts 6 min after r3 finished
		s("r10", at(517), 5000, 250000, 0, 0), // starts 30 s after r4 finished; long context
		{ID: "r5", UserID: "u", Model: "m", InputTokens: 800, OutputTokens: 10, CreatedAt: at(10)},
		{
			ID: "r6", UserID: "u", SessionID: "V", SessionSource: "claude-code", AccountID: "acc", Model: "m",
			InputTokens: 700, CachedTokens: 300, OutputTokens: 10, CreatedAt: at(20),
		},
		{
			ID: "r7", UserID: "u", SessionID: "V", SessionSource: "claude-code", AccountID: "acc", Model: "m",
			InputTokens: 100, CachedTokens: 500, CacheWriteTokens: 400, OutputTokens: 10, CreatedAt: at(40),
		},
		{ID: "r8", UserID: "u", Model: "img", BillingUnit: usage.BillingUnitImage, BillingQuantity: 1, CreatedAt: at(50)},
		{
			ID: "r9", UserID: "u", SessionID: "S2", SessionSource: "openai", Model: "m",
			InputTokens: 900, OutputTokens: 10, CreatedAt: at(70),
		},
		r11,
		r12,
		r13,
		t("t1", at(600).Add(600*time.Microsecond), 2000), // starts t0+599 s + 0.6 ms
		t("t2", at(600).Add(400*time.Microsecond), 3000), // starts t0+599 s + 0.4 ms
	}
}

// compareFixtureQuery scopes the fixture to user u, which leaves out r11.
func compareFixtureQuery() usage.Query { return usage.Query{UserID: "u"} }

// compareFixtureWant is the expected CompareTokenSums of compareFixture per
// groupBy, sorted by (Key, LongContext).
//
//	r1  chained, no predecessor   read 0     write 1000
//	r2  continuation of r1        read 1000  write 500
//	r3  shrank (400 < 1500)       read 0     write 400
//	r4  gap 360 s > TTL           read 0     write 600
//	r10 continuation of r4        read 600   write 249400 (long context)
//	r12 own chain (model small)   read 0     write 5000
//	r13 empty prompt, no chain    all 0, counted, not estimated
//	t1  chained, no predecessor   read 0     write 2000
//	t2  continuation of t1        read 2000  write 1000
//	r5  no session                input 800
//	r6  vendor, no write          read 300   write 700  (estimated)
//	r7  vendor with a write       input 100  read 500   write 400
//	r9  session source openai     input 900
//	r8  image row                 excluded
var compareFixtureWant = map[string][]usage.CompareBucket{
	"": {
		{Requests: 12, Estimated: 8, InputTokens: 1800, CacheReadTokens: 3800, CacheWriteTokens: 11600, OutputTokens: 110},
		{LongContext: true, Requests: 1, Estimated: 1, CacheReadTokens: 600, CacheWriteTokens: 249400, OutputTokens: 10},
	},
	"session": {
		{Key: "", Requests: 1, InputTokens: 800, OutputTokens: 10},
		{Key: "S", Requests: 6, Estimated: 5, CacheReadTokens: 1000, CacheWriteTokens: 7500, OutputTokens: 50},
		{Key: "S", LongContext: true, Requests: 1, Estimated: 1, CacheReadTokens: 600, CacheWriteTokens: 249400, OutputTokens: 10},
		{Key: "S2", Requests: 1, InputTokens: 900, OutputTokens: 10},
		{Key: "T", Requests: 2, Estimated: 2, CacheReadTokens: 2000, CacheWriteTokens: 3000, OutputTokens: 20},
		{Key: "V", Requests: 2, Estimated: 1, InputTokens: 100, CacheReadTokens: 800, CacheWriteTokens: 1100, OutputTokens: 20},
	},
}

// compareFixtureEventQuery asks for r2 alone, with a time range that starts
// after r1 finished: r2 must still read r1's prompt.
func compareFixtureEventQuery() usage.Query {
	q := compareFixtureQuery()
	q.IDs = []string{"r2"}
	q.TimeFrom = compareFixtureT0.Add(30 * time.Second)
	return q
}

var compareFixtureEventWant = []usage.CompareBucket{
	{Key: "r2", Requests: 1, Estimated: 1, CacheReadTokens: 1000, CacheWriteTokens: 500, OutputTokens: 10},
}

func sortCompareBuckets(b []usage.CompareBucket) {
	sort.Slice(b, func(i, j int) bool {
		if b[i].Key != b[j].Key {
			return b[i].Key < b[j].Key
		}
		return !b[i].LongContext && b[j].LongContext
	})
}

// forEachCompareStore runs run against both SQL dialects (forEachDialect) and
// the memory store, so all of them are held to the same fixture.
func forEachCompareStore(t *testing.T, run func(t *testing.T, st usage.Store)) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) { run(t, s) })
	t.Run("memory", func(t *testing.T) { run(t, usage.NewRecorder()) })
}

func TestConformanceCompareTokenSums(t *testing.T) {
	forEachCompareStore(t, func(t *testing.T, st usage.Store) {
		ctx := context.Background()
		for _, e := range compareFixture() {
			if err := st.Record(e); err != nil {
				t.Fatalf("record %s: %v", e.ID, err)
			}
		}
		for _, groupBy := range []string{"", "session"} {
			got, err := st.CompareTokenSums(ctx, compareFixtureQuery(), groupBy)
			if err != nil {
				t.Fatalf("groupBy %q: %v", groupBy, err)
			}
			sortCompareBuckets(got)
			if want := compareFixtureWant[groupBy]; !reflect.DeepEqual(got, want) {
				t.Fatalf("groupBy %q:\n got %+v\nwant %+v", groupBy, got, want)
			}
		}
		got, err := st.CompareTokenSums(ctx, compareFixtureEventQuery(), usage.CompareGroupByEvent)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, compareFixtureEventWant) {
			t.Fatalf("event:\n got %+v\nwant %+v", got, compareFixtureEventWant)
		}
		// A non-nil empty IDs matches no row, like ProjectIDs.
		none := compareFixtureQuery()
		none.IDs = []string{}
		if got, err := st.CompareTokenSums(ctx, none, ""); err != nil || len(got) != 0 {
			t.Fatalf("empty IDs = %+v, %v; want no bucket", got, err)
		}
		if _, err := st.CompareTokenSums(ctx, compareFixtureQuery(), "nope"); err == nil {
			t.Fatal("unknown groupBy: want an error")
		}
	})
}

// TestCompareTokenSumsUsesSessionIndex pins the SQLite plan of the chain scan:
// without ANALYZE statistics the planner would drive it from the account_id
// index and join the chain back with a nested loop (seconds on 300k rows).
// It must probe idx_usage_events_session with the sessions of the filtered
// set instead, and with a lower time bound (usage.CompareChainFrom) as a
// range on the index's created_at.
func TestCompareTokenSumsUsesSessionIndex(t *testing.T) {
	st := openMigratedTestSQLite(t)
	defer st.Close()
	ctx := context.Background()
	const (
		probe      = "SEARCH c USING INDEX idx_usage_events_session (session_id=?)"
		rangeProbe = "SEARCH c USING INDEX idx_usage_events_session (session_id=? AND created_at>?)"
	)
	for name, tc := range map[string]struct {
		q    usage.Query
		want string
	}{
		"user":           {usage.Query{UserID: "u"}, probe},
		"admin from":     {usage.Query{ScopeAll: true, From: compareFixtureT0}, rangeProbe},
		"user time from": {usage.Query{UserID: "u", TimeFrom: compareFixtureT0}, rangeProbe},
	} {
		q := tc.q
		query, args, err := compareTokenSumsSQL(st.dl, q, "session")
		if err != nil {
			t.Fatal(err)
		}
		rows, err := st.db.QueryContext(ctx, "explain query plan "+query, args...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, notUsed int
			var detail string
			if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			plan = append(plan, detail)
		}
		if err := rows.Close(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		text := strings.Join(plan, "\n")
		if !strings.Contains(text, tc.want) {
			t.Fatalf("%s: the chain scan does not use idx_usage_events_session as %q:\n%s", name, tc.want, text)
		}
		if strings.Contains(text, "idx_usage_events_account") {
			t.Fatalf("%s: the plan uses the account index:\n%s", name, text)
		}
	}
}

// TestConformanceEpochMillisExpr pins dialect.epochMillisExpr, which the
// compare chain's gap and start rest on, to time.Time.UnixMilli on both
// dialects: with and without fractional seconds, and truncating (not
// rounding) a fraction finer than a millisecond.
func TestConformanceEpochMillisExpr(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		times := map[string]time.Time{
			"whole":    compareFixtureT0,
			"short":    compareFixtureT0.Add(500 * time.Millisecond),
			"fraction": compareFixtureT0.Add(1234 * time.Millisecond).Add(56 * time.Microsecond),
			"truncate": compareFixtureT0.Add(1234 * time.Millisecond).Add(600 * time.Microsecond),
			"nines":    compareFixtureT0.Add(time.Second - time.Microsecond),
		}
		for id, at := range times {
			if err := s.Record(usage.Event{ID: id, UserID: "u", Model: "m", CreatedAt: at}); err != nil {
				t.Fatalf("record %s: %v", id, err)
			}
		}
		for id, at := range times {
			var got int64
			if err := s.db.QueryRowContext(ctx, s.dl.rebind("select "+s.dl.epochMillisExpr("e.created_at")+
				usageEventsFromClause+" where e.id = ?"), id).Scan(&got); err != nil {
				t.Fatalf("%s: %v", id, err)
			}
			if want := at.UnixMilli(); got != want {
				t.Fatalf("%s: epoch ms = %d, want %d", id, got, want)
			}
		}
	})
}
