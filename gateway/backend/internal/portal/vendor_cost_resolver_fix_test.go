// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"sync/atomic"
	"testing"
	"time"
)

// Fix round 1 of the subscription cost resolver: credit unit, R9 (earliest
// price backwards), split bounds and upper bound, cache key and TTL, and
// non-finite guards.

// creditSnapshot stores acc_1's usage snapshot with a spend control.
func creditSnapshot(t *testing.T, svc *Service, unit string, reset time.Time) {
	t.Helper()
	if err := svc.routes.UpsertVendorAccountUsage(context.Background(), routing.VendorAccountUsage{
		AccountID: "acc_1", FiveHourPct: -1, WeeklyPct: -1, SpendUsedPct: -1,
		SpendUnit: unit, SpendLimit: "6000", SpendUsed: "10", SpendResetAt: &reset,
	}); err != nil {
		t.Fatal(err)
	}
}

// creditPeriodRows are n window-less $usd requests, one finishing a minute
// before each of the readings seedCreditReadings(start, ...) takes after its first.
func creditPeriodRows(prefix string, start time.Time, n int, usd float64) []usage.Event {
	out := make([]usage.Event, 0, n)
	for i := 1; i <= n; i++ {
		out = append(out, subRow(fmt.Sprintf("%s%d", prefix, i), start.Add(time.Duration(5*i-1)*time.Minute), usd, -1, nil, 0))
	}
	return out
}

// seedCreditReadings stores n+1 readings 5 minutes apart from start, perSeg
// credits apart, for the period ending at reset.
func seedCreditReadings(t *testing.T, svc *Service, start, reset time.Time, n int, perSeg float64) {
	t.Helper()
	for i := 0; i <= n; i++ {
		r := reset
		if err := svc.routes.AppendVendorCreditReading(context.Background(), routing.VendorCreditReading{
			AccountID: "acc_1", At: start.Add(time.Duration(5*i) * time.Minute),
			SpendUsed: float64(i) * perSeg, SpendLimit: 6000, SpendResetAt: &r,
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// statsAndGroupsTotal asserts the stats total, the one model group and the
// sum of the row costs all equal want, and returns the stats total.
func assertSubscriptionTotal(t *testing.T, svc *Service, want float64) {
	t.Helper()
	stats, err := svc.UsageStats(vendorStatsPrincipal, usage.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(stats.Totals.TotalVendorCostEUR-want) > 1e-9 {
		t.Fatalf("stats total = %v, want %v", stats.Totals.TotalVendorCostEUR, want)
	}
	groups, err := svc.UsageGroups(vendorStatsPrincipal, usage.Query{}, "model")
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || math.Abs(groups[0].VendorCostEUR-want) > 1e-9 {
		t.Fatalf("groups = %+v, want one group at %v", groups, want)
	}
	if rows := sumRowCosts(t, svc); math.Abs(rows-want) > 1e-9 {
		t.Fatalf("sum of row costs = %v, want %v", rows, want)
	}
}

func TestResolveCreditPlanNeedsCreditUnit(t *testing.T) {
	events := learnedWindow("a", at(2, 10, 0), resW1, weekMinutes, 2)
	events = append(events, subRow("t", at(2, 10, 30), 0.80, -1, &resW1, weekMinutes))
	svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)}, events...)
	// A capped USD spend (OpenRouter/Kilo style) is no credit plan.
	creditSnapshot(t, svc, "USD", time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	wantRowCost(t, usageRowsByID(t, svc)["t"], 0.80*2/100*wantWindowPrice(100, weekMinutes), "EUR", vendorCostLearned)

	for _, unit := range []string{"credit", "Credits"} {
		svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, floatPtr(0.5))}, events...)
		creditSnapshot(t, svc, unit, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
		// No credit readings: the manual factor in credits per USD, at the
		// snapshot's limit.
		wantRowCost(t, usageRowsByID(t, svc)["t"], 0.80*0.5*100/6000, "EUR", vendorCostManual)
	}
}

// TestResolveFirstPriceAppliesBackwards pins ruling R9: a first price entered
// after the subscription's use prices the earlier rows too.
func TestResolveFirstPriceAppliesBackwards(t *testing.T) {
	svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", at(20, 0, 0), 100, floatPtr(1.5))},
		subRow("w", at(2, 10, 0), 0.80, -1, &resW1, weekMinutes),
		subRow("nw", at(3, 10, 0), 0.80, -1, nil, 0))
	rows := usageRowsByID(t, svc)
	wantRowCost(t, rows["w"], 0.80*1.5/100*wantWindowPrice(100, weekMinutes), "EUR", vendorCostManual)
	wantRowCost(t, rows["nw"], 0.80*1.5/100*wantWindowPrice(100, weekMinutes), "EUR", vendorCostManual)
}

// TestUsageStatsCreditPeriodBoundarySplit: window-less rows of two credit
// periods (factors 0.5 and 1) share one bucket; the total prices each period
// at its own factor, with one split read. A price change inside the second
// period (whose price is fixed at its start) is no boundary.
func TestUsageStatsCreditPeriodBoundarySplit(t *testing.T) {
	resetA := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	resetB := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	startA := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	startB := at(2, 10, 0)
	events := append(creditPeriodRows("a", startA, 6, 2), creditPeriodRows("b", startB, 6, 2)...)
	prices := []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil), eurPrice("p2", at(2, 10, 12), 200, nil)}
	svc := subscriptionService(t, 1.10, prices)
	counter := &countingUsage{Recorder: usage.NewRecorder()}
	for _, e := range events {
		_ = counter.Record(e)
	}
	svc.usage = counter
	creditSnapshot(t, svc, "credit", resetB)
	seedCreditReadings(t, svc, startA, resetA, 6, 1) // $2 per credit: 0.5
	seedCreditReadings(t, svc, startB, resetB, 6, 2) // $2 per 2 credits: 1

	stats, err := svc.UsageStats(vendorStatsPrincipal, usage.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if reads := counter.tokenSums.Load(); reads != 2 {
		t.Fatalf("VendorTokenSums reads = %d, want 2 (aggregate + one split at the period boundary)", reads)
	}
	want := (12*0.5 + 12*1.0) * 100 / 6000
	if math.Abs(stats.Totals.TotalVendorCostEUR-want) > 1e-9 {
		t.Fatalf("stats total = %v, want %v", stats.Totals.TotalVendorCostEUR, want)
	}
	assertSubscriptionTotal(t, svc, want)
}

// TestUsageStatsPriceChangeBoundarySplit: window-less rows on the manual
// factor before and after a price change share one bucket.
func TestUsageStatsPriceChangeBoundarySplit(t *testing.T) {
	prices := []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, floatPtr(1.5)), eurPrice("p2", at(5, 0, 0), 200, floatPtr(1.5))}
	svc := subscriptionService(t, 1.10, prices, subRow("x", at(3, 10, 0), 0.80, -1, nil, 0), subRow("y", at(7, 10, 0), 0.80, -1, nil, 0))
	assertSubscriptionTotal(t, svc, 0.80*1.5/100*(wantWindowPrice(100, weekMinutes)+wantWindowPrice(200, weekMinutes)))
}

// severalBoundsEvents: a one-day window ending Dec 8 (factor 2), a price
// change on Dec 10, and window-less rows on Dec 6 (manual, old price), Dec 9
// (that window, old price) and Dec 11 (that window, new price).
func severalBoundsEvents() []usage.Event {
	events := learnedWindow("a", at(7, 10, 0), resW1, 1440, 2)
	return append(events,
		subRow("d6", at(6, 12, 0), 0.80, -1, nil, 0),
		subRow("d9", at(9, 12, 0), 0.80, -1, nil, 0),
		subRow("d11", at(11, 12, 0), 0.80, -1, nil, 0))
}

func severalBoundsPrices() []routing.VendorAccountPrice {
	return []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, floatPtr(1.5)), eurPrice("p2", at(10, 0, 0), 200, floatPtr(1.5))}
}

func severalBoundsWant() float64 {
	return 7.0*2/100*wantWindowPrice(100, 1440) +
		0.80*1.5/100*wantWindowPrice(100, weekMinutes) +
		0.80*2/100*wantWindowPrice(100, 1440) +
		0.80*2/100*wantWindowPrice(200, 1440)
}

func TestUsageStatsSeveralBoundsInOneBucket(t *testing.T) {
	svc := subscriptionService(t, 1.10, severalBoundsPrices(), severalBoundsEvents()...)
	assertSubscriptionTotal(t, svc, severalBoundsWant())
}

// lateRowUsage records a row created after every bucket's span right before
// the first split read, as a request finishing between the aggregate and the
// split would.
type lateRowUsage struct {
	*usage.Recorder
	sums atomic.Int64
	late usage.Event
}

func (l *lateRowUsage) VendorTokenSums(ctx context.Context, q usage.Query, groupBy string) ([]usage.VendorTokenBucket, error) {
	if l.sums.Add(1) == 2 {
		_ = l.Recorder.Record(l.late)
	}
	return l.Recorder.VendorTokenSums(ctx, q, groupBy)
}

func TestUsageStatsSplitIgnoresRowsRecordedAfterTheAggregate(t *testing.T) {
	svc := subscriptionService(t, 1.10, severalBoundsPrices())
	lu := &lateRowUsage{Recorder: usage.NewRecorder(), late: subRow("late", at(12, 12, 0), 50, -1, nil, 0)}
	for _, e := range severalBoundsEvents() {
		_ = lu.Record(e)
	}
	svc.usage = lu
	stats, err := svc.UsageStats(vendorStatsPrincipal, usage.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if want := severalBoundsWant(); math.Abs(stats.Totals.TotalVendorCostEUR-want) > 1e-9 {
		t.Fatalf("stats total = %v, want %v (the late row must not shift the pieces)", stats.Totals.TotalVendorCostEUR, want)
	}
}

func TestCalibrationTTL(t *testing.T) {
	now := at(10, 0, 0)
	if got := calibrationTTL(at(8, 0, 0), now); got != 24*time.Hour {
		t.Fatalf("closed window TTL = %v, want 24h", got)
	}
	if got := calibrationTTL(at(15, 0, 0), now); got != 60*time.Second {
		t.Fatalf("open window TTL = %v, want 60s", got)
	}
}

// TestResolveCalibrationCachedByWindowState: a closed window's calibration is
// reused for a day, an open one's for a minute.
func TestResolveCalibrationCachedByWindowState(t *testing.T) {
	extra := subRow("a7", at(2, 10, 7), 1, 20, &resW1, weekMinutes) // a 7th segment: $1, 8 points
	for _, tc := range []struct {
		name  string
		start time.Time
		short time.Duration // a wait the cache still covers
		long  time.Duration // a wait past the TTL
	}{
		{"closed", at(20, 0, 0), 2 * time.Minute, 25 * time.Hour},
		{"open", at(3, 0, 0), 30 * time.Second, 61 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)},
				learnedWindow("a", at(2, 10, 0), resW1, weekMinutes, 2)...)
			now := tc.start
			svc.clock = func() time.Time { return now }
			acc := subAccount(t, svc)
			factor := func() float64 {
				return svc.resolveWindowCost(context.Background(), acc, &resW1, weekMinutes, at(2, 10, 30)).Factor
			}
			if f := factor(); !near(f, 2) {
				t.Fatalf("factor = %v, want 2", f)
			}
			_ = svc.usage.Record(extra)
			now = now.Add(tc.short)
			if f := factor(); !near(f, 2) {
				t.Fatalf("factor after %v = %v, want the cached 2", tc.short, f)
			}
			now = now.Add(tc.long)
			if f := factor(); !near(f, 20.0/7) {
				t.Fatalf("factor after %v = %v, want the recomputed 20/7", tc.long, f)
			}
		})
	}
}

// TestResolveCalibrationKeyedByModelPrefix: the account's model prefix decides
// a row's price, so changing it re-learns the factor at once.
func TestResolveCalibrationKeyedByModelPrefix(t *testing.T) {
	const model = "acme-gpt-4o"
	events := learnedWindow("a", at(2, 10, 0), resW1, weekMinutes, 2)
	for i := range events {
		events[i].Model, events[i].ProviderModel = model, model
	}
	svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)}, events...)
	if _, ok := svc.priceTable(t.Context()).Lookup(routing.VendorOpenAI, model, "acme"); !ok {
		t.Fatal("test model not priced with the prefix")
	}
	acc := subAccount(t, svc)
	if wc := svc.resolveWindowCost(context.Background(), acc, &resW1, weekMinutes, at(2, 10, 30)); wc.Calibration.Established {
		t.Fatalf("unpriced rows established a factor: %+v", wc)
	}
	acc.ModelPrefix = "acme"
	if err := svc.routes.UpdateVendorAccount(context.Background(), acc); err != nil {
		t.Fatal(err)
	}
	acc = subAccount(t, svc)
	if wc := svc.resolveWindowCost(context.Background(), acc, &resW1, weekMinutes, at(2, 10, 30)); !wc.Calibration.Established {
		t.Fatalf("after the prefix change = %+v, want an established factor", wc)
	}
}

// TestResolveInfinitePriceIsNoCost: a non-finite price, or a finite one whose
// product overflows, never yields a figure.
func TestResolveInfinitePriceIsNoCost(t *testing.T) {
	for name, price := range map[string]routing.VendorAccountPrice{
		"infinite price":   eurPrice("p1", priceFrom, math.Inf(1), floatPtr(1.5)),
		"overflowing cost": eurPrice("p1", priceFrom, math.MaxFloat64, floatPtr(1e10)),
	} {
		t.Run(name, func(t *testing.T) { assertNoVendorCost(t, price) })
	}
}

func assertNoVendorCost(t *testing.T, price routing.VendorAccountPrice) {
	t.Helper()
	svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{price},
		subRow("t", at(2, 10, 0), 0.80, -1, &resW1, weekMinutes), subRow("nw", at(3, 10, 0), 0.80, -1, nil, 0))
	page, err := svc.Usage(vendorStatsPrincipal, usage.Query{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range page.Data {
		if r.VendorCost != nil || r.VendorCostMethod != "none" {
			t.Fatalf("row %s = %v %q, want no cost", r.ID, r.VendorCost, r.VendorCostMethod)
		}
	}
	if _, err := json.Marshal(page); err != nil {
		t.Fatalf("page does not marshal: %v", err)
	}
	stats, err := svc.UsageStats(vendorStatsPrincipal, usage.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Totals.TotalVendorCostEUR != 0 || stats.Totals.TotalVendorCostUSD != 0 {
		t.Fatalf("totals = %+v, want no vendor cost", stats.Totals)
	}
	if _, err := json.Marshal(stats); err != nil {
		t.Fatalf("stats do not marshal: %v", err)
	}
}
