// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"math"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/pricing"
	"op-ai-gateway/internal/usage"
	"testing"
	"time"
)

// compareTestOverrides prices "cmp" per 1M tokens at input 1, output 2, cache
// read 0.1, cache write 1.25; "cmp-nowrite" has no cache-write price,
// "cmp-noread" no cache-read price, and "cmp-zero" is priced at zero both
// ways (no usable price).
const compareTestOverrides = `{"cmp":{"input":1,"output":2,"cache_read":0.1,"cache_write":1.25},` +
	`"cmp-nowrite":{"input":1,"output":2,"cache_read":0.1},` +
	`"cmp-noread":{"input":1,"output":2,"cache_write":1.25},` +
	`"cmp-zero":{"input":0,"output":0}}`

func compareTestToken() auth.Token {
	return auth.Token{UserID: "usr_1", Scopes: []string{"gateway:use"}}
}

// compareTestService seeds the events of one user into a memory store and the
// compare overrides into the system settings.
func compareTestService(t *testing.T, events []usage.Event) *Service {
	t.Helper()
	rec := usage.NewRecorder()
	for _, e := range events {
		if err := rec.Record(e); err != nil {
			t.Fatal(err)
		}
	}
	settings := NewMemorySystemSettings()
	if err := settings.SetSystemSetting(context.Background(), vendorModelPriceOverridesKey, compareTestOverrides, fixedClock()()); err != nil {
		t.Fatal(err)
	}
	return NewService(ServiceDeps{Usage: rec, SystemSettings: settings, Clock: fixedClock()})
}

// compareTestEvents is the Task 1 fixture, reduced to what the portal layer
// needs: session S is a chain (r1, r2 continues it with read 1000 and write
// 500, r3 shrank), r5 has no session, r7 is a vendor row with a recorded
// write, r8 is an image row, and session I holds an image row only.
func compareTestEvents() []usage.Event {
	t0 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	s := func(id string, created time.Time, latencyMS int64, input, cached int) usage.Event {
		return usage.Event{
			ID: id, UserID: "usr_1", SessionID: "S", SessionSource: "claude-code", Model: "m", RequestedModel: "m",
			InputTokens: input, CachedTokens: cached, OutputTokens: 10, LatencyMS: latencyMS, CreatedAt: created,
		}
	}
	return []usage.Event{
		s("r1", at(0), 1000, 1000, 0),
		s("r2", at(62), 2000, 200, 1300), // starts t0+60 s
		s("r3", at(121), 1000, 400, 0),   // the prompt shrank
		{ID: "r5", UserID: "usr_1", Model: "m", InputTokens: 800, OutputTokens: 10, CreatedAt: at(10)},
		{
			ID: "r7", UserID: "usr_1", SessionID: "V", SessionSource: "claude-code", AccountID: "acc", Model: "m",
			InputTokens: 100, CachedTokens: 500, CacheWriteTokens: 400, OutputTokens: 10, CreatedAt: at(40),
		},
		{ID: "r8", UserID: "usr_1", Model: "img", BillingUnit: usage.BillingUnitImage, BillingQuantity: 1, CreatedAt: at(50)},
		{
			ID: "i1", UserID: "usr_1", SessionID: "I", SessionSource: "claude-code", Model: "img",
			BillingUnit: usage.BillingUnitImage, BillingQuantity: 1, CreatedAt: at(60),
		},
	}
}

func compareRows(t *testing.T, svc *Service, q usage.Query) map[string]usage.Row {
	t.Helper()
	q.Page, q.Limit = 1, 100
	page, err := svc.Usage(compareTestToken(), q)
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	out := make(map[string]usage.Row, len(page.Data))
	for _, r := range page.Data {
		out[r.ID] = r
	}
	return out
}

func approx12(t *testing.T, what string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s = nil, want %v", what, want)
	}
	if math.Abs(*got-want) > 1e-12 {
		t.Fatalf("%s = %v, want %v", what, *got, want)
	}
}

func TestUsageCompareCostRows(t *testing.T) {
	svc := compareTestService(t, compareTestEvents())
	rows := compareRows(t, svc, usage.Query{CompareModel: "cmp"})

	approx12(t, "r2", rows["r2"].CompareCostUSD, 1000*1e-7+500*1.25e-6+10*2e-6)
	if !rows["r2"].CompareCostEstimated {
		t.Fatal("r2 (simulated split) must be estimated")
	}
	approx12(t, "r5", rows["r5"].CompareCostUSD, 800*1e-6+10*2e-6)
	if rows["r5"].CompareCostEstimated {
		t.Fatal("r5 (no chain, plain input) must not be estimated")
	}
	approx12(t, "r1", rows["r1"].CompareCostUSD, 1000*1.25e-6+10*2e-6) // chained without a predecessor: all written
	approx12(t, "r7", rows["r7"].CompareCostUSD, 100*1e-6+500*1e-7+400*1.25e-6+10*2e-6)
	if rows["r7"].CompareCostEstimated {
		t.Fatal("r7 (recorded split) must not be estimated")
	}
	if rows["r8"].CompareCostUSD != nil || rows["r8"].CompareCostEstimated {
		t.Fatalf("r8 (image row) = %v, want nil", rows["r8"].CompareCostUSD)
	}

	// Without a comparison model no row carries a value.
	for id, r := range compareRows(t, svc, usage.Query{}) {
		if r.CompareCostUSD != nil {
			t.Fatalf("%s has a compare cost without a compare model", id)
		}
	}
}

// TestUsageCompareCostChainSpansFilter proves a row still reads a predecessor
// that the filter leaves out: the filter only restricts which rows are
// returned, never the chain. r1 finished before the time range starts.
func TestUsageCompareCostChainSpansFilter(t *testing.T) {
	svc := compareTestService(t, compareTestEvents())
	from := time.Date(2026, 11, 1, 10, 0, 30, 0, time.UTC)
	rows := compareRows(t, svc, usage.Query{CompareModel: "cmp", SessionIDExact: "S", HasSessionIDExact: true, TimeFrom: from})
	if _, ok := rows["r1"]; ok || len(rows) != 2 {
		t.Fatalf("rows = %d (r1 present: %v), want r2 and r3 only", len(rows), ok)
	}
	approx12(t, "r2", rows["r2"].CompareCostUSD, 1000*1e-7+500*1.25e-6+10*2e-6)
}

func TestUsageCompareCostWritesAsInputWithoutWritePrice(t *testing.T) {
	svc := compareTestService(t, compareTestEvents())
	rows := compareRows(t, svc, usage.Query{CompareModel: "cmp-nowrite"})
	approx12(t, "r2", rows["r2"].CompareCostUSD, 1000*1e-7+500*1e-6+10*2e-6)
}

func TestUsageCompareCostReadsAsInputWithoutReadPrice(t *testing.T) {
	svc := compareTestService(t, compareTestEvents())
	rows := compareRows(t, svc, usage.Query{CompareModel: "cmp-noread"})
	// r2 reads 1000 and writes 500: the read is billed at the input price.
	approx12(t, "r2", rows["r2"].CompareCostUSD, 1000*1e-6+500*1.25e-6+10*2e-6)
	// r7 keeps its recorded split (read 500, write 400).
	approx12(t, "r7", rows["r7"].CompareCostUSD, 100*1e-6+500*1e-6+400*1.25e-6+10*2e-6)
}

// TestUsageCompareModelZeroPriced proves an override priced at zero both ways,
// which the picker does not list, is refused like an unknown model instead of
// answering a cost of 0.
func TestUsageCompareModelZeroPriced(t *testing.T) {
	svc := compareTestService(t, compareTestEvents())
	if _, err := svc.Usage(compareTestToken(), usage.Query{CompareModel: "cmp-zero"}); !errors.Is(err, ErrCompareModelUnknown) {
		t.Fatalf("Usage err = %v, want ErrCompareModelUnknown", err)
	}
	if _, err := svc.UsageGroups(compareTestToken(), usage.Query{CompareModel: "cmp-zero"}, "session"); !errors.Is(err, ErrCompareModelUnknown) {
		t.Fatalf("UsageGroups err = %v, want ErrCompareModelUnknown", err)
	}
	models, err := svc.CompareModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range models {
		if m.ID == "cmp-zero" {
			t.Fatal("CompareModels lists cmp-zero")
		}
	}
}

func TestUsageGroupsCompareCostEqualsRowSum(t *testing.T) {
	svc := compareTestService(t, compareTestEvents())
	groups, err := svc.UsageGroups(compareTestToken(), usage.Query{CompareModel: "cmp"}, "session")
	if err != nil {
		t.Fatalf("UsageGroups: %v", err)
	}
	if len(groups) == 0 {
		t.Fatal("no groups")
	}
	for _, g := range groups {
		rows := compareRows(t, svc, usage.Query{CompareModel: "cmp", SessionIDExact: g.Key, HasSessionIDExact: true})
		var sum float64
		var metered, estimated bool
		for _, r := range rows {
			if r.CompareCostUSD != nil {
				sum += *r.CompareCostUSD
				metered = true
			}
			estimated = estimated || r.CompareCostEstimated
		}
		if !metered {
			if g.CompareCostUSD != nil {
				t.Fatalf("group %q = %v, want nil (no token-metered row)", g.Key, *g.CompareCostUSD)
			}
			continue
		}
		approx12(t, "group "+g.Key, g.CompareCostUSD, sum)
		if g.CompareCostEstimated != estimated {
			t.Fatalf("group %q estimated = %v, want %v", g.Key, g.CompareCostEstimated, estimated)
		}
	}
}

func TestUsageCompareImageOnlyGroupNil(t *testing.T) {
	svc := compareTestService(t, compareTestEvents())
	groups, err := svc.UsageGroups(compareTestToken(), usage.Query{CompareModel: "cmp"}, "session")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, g := range groups {
		if g.Key == "I" {
			found = true
			if g.CompareCostUSD != nil || g.CompareCostEstimated {
				t.Fatalf("image-only group = %v, want nil", g.CompareCostUSD)
			}
		}
	}
	if !found {
		t.Fatal("image-only group I missing")
	}
}

func TestUsageCompareModelUnknown(t *testing.T) {
	svc := compareTestService(t, compareTestEvents())
	if _, err := svc.Usage(compareTestToken(), usage.Query{CompareModel: "no-such-model"}); !errors.Is(err, ErrCompareModelUnknown) {
		t.Fatalf("Usage err = %v, want ErrCompareModelUnknown", err)
	}
	if _, err := svc.UsageGroups(compareTestToken(), usage.Query{CompareModel: "no-such-model"}, "session"); !errors.Is(err, ErrCompareModelUnknown) {
		t.Fatalf("UsageGroups err = %v, want ErrCompareModelUnknown", err)
	}
}

func TestUsageCompareEmptyPage(t *testing.T) {
	svc := compareTestService(t, compareTestEvents())
	page, err := svc.Usage(compareTestToken(), usage.Query{CompareModel: "cmp", Model: "nothing-matches", Page: 1, Limit: 10})
	if err != nil || len(page.Data) != 0 {
		t.Fatalf("page = %+v, err = %v; want an empty page", page, err)
	}
}

func TestCompareModels(t *testing.T) {
	svc := compareTestService(t, nil)
	models, err := svc.CompareModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]CompareModelDTO{}
	for i, m := range models {
		byID[m.ID] = m
		if i > 0 && models[i-1].ID >= m.ID {
			t.Fatalf("not sorted at %q", m.ID)
		}
	}
	if m := byID["cmp"]; !m.HasCacheRead || !m.HasCacheWrite {
		t.Fatalf("cmp = %+v, want both cache prices", m)
	}
	if m := byID["cmp-nowrite"]; !m.HasCacheRead || m.HasCacheWrite {
		t.Fatalf("cmp-nowrite = %+v, want a read price only", m)
	}
	near := func(got, want float64) bool { return math.Abs(got-want) < 1e-9 }
	if m := byID["cmp"]; !near(m.InputPerMTok, 1) || !near(m.OutputPerMTok, 2) ||
		!near(m.CacheReadPerMTok, 0.1) || !near(m.CacheWritePerMTok, 1.25) {
		t.Fatalf("cmp prices = %+v, want 1 / 2 / 0.1 / 1.25 per 1M", m)
	}
	// No cache-write price: the effective write price is the input price.
	if m := byID["cmp-nowrite"]; !near(m.CacheReadPerMTok, 0.1) || !near(m.CacheWritePerMTok, 1) {
		t.Fatalf("cmp-nowrite prices = %+v, want write billed as input (1)", m)
	}
	// No cache-read price: the effective read price is the input price.
	if m := byID["cmp-noread"]; m.HasCacheRead || !m.HasCacheWrite || !near(m.CacheReadPerMTok, 1) || !near(m.CacheWritePerMTok, 1.25) {
		t.Fatalf("cmp-noread = %+v, want read billed as input (1) and a write price of 1.25", m)
	}
	if len(models) < 10 {
		t.Fatalf("only %d models; the snapshot models are missing", len(models))
	}
}

func TestPriceCompareBucketsTierPerBucket(t *testing.T) {
	p := pricing.Price{InputPerToken: 1e-6, OutputPerToken: 2e-6, InputPerTokenAbove200k: 3e-6}
	got := priceCompareBuckets(p, []usage.CompareBucket{
		{Key: "g", Requests: 1, InputTokens: 100},
		{Key: "g", LongContext: true, Requests: 1, Estimated: 1, InputTokens: 250000},
	})["g"]
	if !got.metered || !got.estimated {
		t.Fatalf("sum = %+v", got)
	}
	if want := 100*1e-6 + 250000*3e-6; math.Abs(got.usd-want) > 1e-12 {
		t.Fatalf("usd = %v, want %v", got.usd, want)
	}
}
