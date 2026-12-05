// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"fmt"
	"math"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"sync/atomic"
	"testing"
	"time"
)

// The fixtures use vendorCostService's subscription account acc_1 (OpenAI)
// and its override x-model at 8 $/M output tokens, so a row's USD is set by
// its output tokens alone.

const weekMinutes = 10080

var (
	resW1     = time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)  // a 7-day window starting Dec 1
	resW2     = time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC) // the next one, starting Dec 8
	priceFrom = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
)

func at(day, hour, minute int) time.Time {
	return time.Date(2026, 12, day, hour, minute, 0, 0, time.UTC)
}

// subRow is a request of acc_1 costing usd at x-model's list price, with the
// window reading pct (-1 none), reset and minutes it carried.
func subRow(id string, created time.Time, usd, pct float64, reset *time.Time, minutes int) usage.Event {
	return usage.Event{
		ID: id, UserID: "u1", AccountID: "acc_1", Model: "x-model", ProviderModel: "x-model",
		OutputTokens: int(math.Round(usd / 8e-6)), CreatedAt: created,
		VendorWindowPct: pct, VendorWindowResetAt: reset, VendorWindowMinutes: minutes,
	}
}

// learnedWindow is seven $1 requests one minute apart from start whose
// readings rise by factor points each: six segments of $1 and factor points,
// so the window's learned factor is factor (established: $6, 6*factor points).
func learnedWindow(prefix string, start, reset time.Time, minutes int, factor float64) []usage.Event {
	out := make([]usage.Event, 0, 7)
	for i := range 7 {
		r := reset
		out = append(out, subRow(fmt.Sprintf("%s%d", prefix, i), start.Add(time.Duration(i)*time.Minute), 1, float64(i)*factor, &r, minutes))
	}
	return out
}

// wantWindowPrice is the spec's window price, monthly * minutes /
// (30.4375 * 1440), computed independently of the code under test.
func wantWindowPrice(monthly float64, minutes int) float64 {
	return monthly * float64(minutes) / (30.4375 * 1440)
}

func eurPrice(id string, from time.Time, monthly float64, manual *float64) routing.VendorAccountPrice {
	return routing.VendorAccountPrice{ID: id, ValidFrom: from, MonthlyPrice: monthly, Currency: "EUR", ManualFactor: manual}
}

// subscriptionService is vendorStatsService for the subscription account with
// the given price history.
func subscriptionService(t *testing.T, usdPerEUR float64, prices []routing.VendorAccountPrice, events ...usage.Event) *Service {
	t.Helper()
	svc := vendorStatsService(t, routing.VendorAuthSubscription, usdPerEUR, events...)
	for _, p := range prices {
		p.AccountID = "acc_1"
		if err := svc.routes.AddVendorAccountPrice(context.Background(), p); err != nil {
			t.Fatal(err)
		}
	}
	return svc
}

func subAccount(t *testing.T, svc *Service) routing.VendorAccount {
	t.Helper()
	acc, err := svc.routes.VendorAccountByID(context.Background(), "acc_1")
	if err != nil {
		t.Fatal(err)
	}
	return acc
}

// windowCostFor prices the window (or credit period) a request of acc at at
// with the given window reading belongs to, through the pricer's own plan,
// slot and share path (what attachVendorCost uses per row).
func windowCostFor(svc *Service, acc routing.VendorAccount, resetAt *time.Time, minutes int, at time.Time) windowCost {
	vp := svc.newVendorPricer(context.Background())
	plan := vp.plan(vendorAccountInfo{acc: acc, found: true})
	if plan == nil {
		return windowCost{Method: vendorCostNone}
	}
	return vp.share(plan, vp.slotFor(plan, at, resetAt, minutes))
}

// usageRowsByID runs the Activity list as u1 and indexes its rows.
func usageRowsByID(t *testing.T, svc *Service) map[string]usage.Row {
	t.Helper()
	page, err := svc.Usage(vendorStatsPrincipal, usage.Query{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]usage.Row{}
	for _, r := range page.Data {
		out[r.ID] = r
	}
	return out
}

func wantRowCost(t *testing.T, r usage.Row, cost float64, unit string, method vendorCostMethod) {
	t.Helper()
	if r.VendorCostMethod != string(method) || r.VendorCost == nil || math.Abs(*r.VendorCost-cost) > 1e-9 || r.VendorCostUnit != unit {
		got := "nil"
		if r.VendorCost != nil {
			got = fmt.Sprint(*r.VendorCost)
		}
		t.Fatalf("row %s: cost %s %q %q, want %v %q %q", r.ID, got, r.VendorCostUnit, r.VendorCostMethod, cost, unit, method)
	}
}

func TestWindowPrice(t *testing.T) {
	if got := windowPrice(100, weekMinutes); math.Abs(got-22.997946611909651) > 1e-9 {
		t.Fatalf("windowPrice(100, 10080) = %v, want 100*7/30.4375", got)
	}
	if got := windowPrice(100, 1440); math.Abs(got-100/30.4375) > 1e-9 {
		t.Fatalf("windowPrice(100, 1440) = %v", got)
	}
	if got := windowPrice(100, 0); got != 0 {
		t.Fatalf("windowPrice(100, 0) = %v, want 0", got)
	}
}

func TestPriceAt(t *testing.T) {
	prices := []routing.VendorAccountPrice{
		eurPrice("p1", priceFrom, 100, nil),
		eurPrice("p2", at(3, 0, 0), 200, nil),
	}
	if p, ok := priceAt(prices, at(2, 23, 59)); !ok || p.ID != "p1" {
		t.Fatalf("Dec 2 -> %+v %v, want p1", p, ok)
	}
	if p, ok := priceAt(prices, at(3, 0, 0)); !ok || p.ID != "p2" {
		t.Fatalf("Dec 3 -> %+v %v, want p2 (ValidFrom <= at)", p, ok)
	}
	// R9: the subscription existed before its first price was entered, so a
	// time before every price takes the earliest one.
	if p, ok := priceAt(prices, priceFrom.Add(-time.Second)); !ok || p.ID != "p1" {
		t.Fatalf("before every price -> %+v %v, want the earliest (p1)", p, ok)
	}
	if _, ok := priceAt(nil, at(2, 0, 0)); ok {
		t.Fatal("no prices found one")
	}
}

func TestResolveLearned(t *testing.T) {
	events := learnedWindow("a", at(2, 10, 0), resW1, weekMinutes, 2)
	events = append(events, subRow("t", at(2, 10, 30), 0.80, -1, &resW1, weekMinutes))
	svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)}, events...)

	wc := windowCostFor(svc, subAccount(t, svc), &resW1, weekMinutes, at(2, 10, 30))
	if wc.Method != vendorCostLearned || !near(wc.Factor, 2) || !near(wc.WindowPrice, wantWindowPrice(100, weekMinutes)) ||
		wc.Currency != "EUR" || !wc.Calibration.Established || !near(wc.Calibration.SumUSD, 6) {
		t.Fatalf("window cost = %+v", wc)
	}

	r := usageRowsByID(t, svc)["t"]
	if r.APIEquivUSD == nil || !near(*r.APIEquivUSD, 0.80) {
		t.Fatalf("APIEquivUSD = %v, want 0.80", r.APIEquivUSD)
	}
	wantRowCost(t, r, 0.80*2/100*wantWindowPrice(100, weekMinutes), "EUR", vendorCostLearned)
	if math.Abs(*r.VendorCost-0.3680) > 1e-4 {
		t.Fatalf("cost = %v, want about 0.3680", *r.VendorCost)
	}
	if r.CostEUR != 0 {
		t.Fatalf("CostEUR (energy) touched: %v", r.CostEUR)
	}
}

func TestResolveFallbackChain(t *testing.T) {
	w2 := []usage.Event{
		subRow("b0", at(9, 10, 0), 1, 0, &resW2, weekMinutes),
		subRow("b1", at(9, 10, 1), 1, 1, &resW2, weekMinutes), // $1, 1 point: not established
	}
	target := subRow("t", at(9, 10, 30), 0.80, -1, &resW2, weekMinutes)
	wp := wantWindowPrice(100, weekMinutes)

	t.Run("previous window", func(t *testing.T) {
		events := append(learnedWindow("a", at(2, 10, 0), resW1, weekMinutes, 2), w2...)
		events = append(events, target)
		svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, floatPtr(1.5))}, events...)
		wantRowCost(t, usageRowsByID(t, svc)["t"], 0.80*2/100*wp, "EUR", vendorCostFallbackLearn)
	})
	t.Run("manual factor", func(t *testing.T) {
		svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, floatPtr(1.5))}, append(w2, target)...)
		wantRowCost(t, usageRowsByID(t, svc)["t"], 0.80*1.5/100*wp, "EUR", vendorCostManual)
	})
	t.Run("none", func(t *testing.T) {
		svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)}, append(w2, target)...)
		r := usageRowsByID(t, svc)["t"]
		if r.VendorCostMethod != "none" || r.VendorCost != nil || r.APIEquivUSD == nil || !near(*r.APIEquivUSD, 0.80) {
			t.Fatalf("row = %v %v %q", r.APIEquivUSD, r.VendorCost, r.VendorCostMethod)
		}
	})
	t.Run("no price", func(t *testing.T) {
		events := append(learnedWindow("a", at(2, 10, 0), resW1, weekMinutes, 2), target)
		svc := subscriptionService(t, 1.10, nil, events...)
		r := usageRowsByID(t, svc)["t"]
		if r.VendorCostMethod != "none" || r.VendorCost != nil || r.APIEquivUSD == nil {
			t.Fatalf("row = %v %v %q", r.APIEquivUSD, r.VendorCost, r.VendorCostMethod)
		}
	})
}

// TestResolveRowWithoutWindow pins ruling R7: a row without a usable window
// (no reset, or a reset without a length) takes the most recent established
// window ending at or before it, priced at that window's length; failing that
// the manual factor with an assumed 7-day window; failing that none.
func TestResolveRowWithoutWindow(t *testing.T) {
	day := 1440
	events := learnedWindow("a", at(7, 10, 0), resW1, day, 2) // a one-day window ending Dec 8
	before := subRow("before", at(6, 12, 0), 0.80, -1, nil, 0)
	after := subRow("after", at(9, 12, 0), 0.80, -1, nil, 0)
	unknownLen := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	noMinutes := subRow("nomin", at(10, 12, 0), 0.80, 30, &unknownLen, 0)
	events = append(events, before, after, noMinutes)

	t.Run("manual set", func(t *testing.T) {
		svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, floatPtr(1.5))}, events...)
		rows := usageRowsByID(t, svc)
		wantRowCost(t, rows["before"], 0.80*1.5/100*wantWindowPrice(100, weekMinutes), "EUR", vendorCostManual)
		wantRowCost(t, rows["after"], 0.80*2/100*wantWindowPrice(100, day), "EUR", vendorCostFallbackLearn)
		wantRowCost(t, rows["nomin"], 0.80*2/100*wantWindowPrice(100, day), "EUR", vendorCostFallbackLearn)
		wantRowCost(t, rows["a0"], 1.0*2/100*wantWindowPrice(100, day), "EUR", vendorCostLearned)
	})
	t.Run("no manual", func(t *testing.T) {
		svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)}, events...)
		r := usageRowsByID(t, svc)["before"]
		if r.VendorCostMethod != "none" || r.VendorCost != nil || r.APIEquivUSD == nil {
			t.Fatalf("row = %v %v %q", r.APIEquivUSD, r.VendorCost, r.VendorCostMethod)
		}
	})
}

func TestResolvePriceHistory(t *testing.T) {
	// 100 EUR until Dec 3, then 200 EUR; manual factor 1 on both.
	prices := []routing.VendorAccountPrice{
		eurPrice("p1", priceFrom, 100, floatPtr(1)),
		eurPrice("p2", at(3, 0, 0), 200, floatPtr(1)),
	}
	resLate := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC) // window starting Dec 4
	svc := subscriptionService(t, 1.10, prices,
		subRow("old", at(4, 12, 0), 0.80, -1, &resW1, weekMinutes),
		subRow("new", at(5, 12, 0), 0.80, -1, &resLate, weekMinutes))
	acc := subAccount(t, svc)

	if wc := windowCostFor(svc, acc, &resW1, weekMinutes, at(4, 12, 0)); wc.Method != vendorCostManual || !near(wc.WindowPrice, wantWindowPrice(100, weekMinutes)) {
		t.Fatalf("window started Dec 1 = %+v, want the old price", wc)
	}
	if wc := windowCostFor(svc, acc, &resLate, weekMinutes, at(5, 12, 0)); !near(wc.WindowPrice, wantWindowPrice(200, weekMinutes)) {
		t.Fatalf("window started Dec 4 = %+v, want the new price", wc)
	}
	rows := usageRowsByID(t, svc)
	wantRowCost(t, rows["old"], 0.80/100*wantWindowPrice(100, weekMinutes), "EUR", vendorCostManual)
	wantRowCost(t, rows["new"], 0.80/100*wantWindowPrice(200, weekMinutes), "EUR", vendorCostManual)
}

func TestResolveUSDPriceNoFactor(t *testing.T) {
	price := routing.VendorAccountPrice{ID: "p1", ValidFrom: priceFrom, MonthlyPrice: 20, Currency: "USD", ManualFactor: floatPtr(1)}
	svc := subscriptionService(t, 0, []routing.VendorAccountPrice{price}, subRow("t", at(4, 12, 0), 0.80, -1, &resW1, weekMinutes))
	wantRowCost(t, usageRowsByID(t, svc)["t"], 0.80/100*wantWindowPrice(20, weekMinutes), "USD", vendorCostManual)

	conv := subscriptionService(t, 1.25, []routing.VendorAccountPrice{price}, subRow("t", at(4, 12, 0), 0.80, -1, &resW1, weekMinutes))
	wantRowCost(t, usageRowsByID(t, conv)["t"], 0.80/100*wantWindowPrice(20, weekMinutes)/1.25, "EUR", vendorCostManual)
}

func TestResolveCacheInvalidatedByOverride(t *testing.T) {
	svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)},
		learnedWindow("a", at(2, 10, 0), resW1, weekMinutes, 2)...)
	acc := subAccount(t, svc)
	if wc := windowCostFor(svc, acc, &resW1, weekMinutes, at(2, 10, 30)); !near(wc.Factor, 2) {
		t.Fatalf("factor before = %+v, want 2", wc)
	}
	// Doubling x-model's output price doubles every row's USD: the factor halves
	// at once, though the clock has not moved past any TTL.
	req := UpdateSystemSettingsRequest{VendorModelPriceOverrides: priceOverridePtr(`{"x-model":{"input":2,"output":16}}`)}
	if _, err := svc.UpdateSystemSettings(context.Background(), systemToken(), req); err != nil {
		t.Fatal(err)
	}
	if wc := windowCostFor(svc, acc, &resW1, weekMinutes, at(2, 10, 30)); !near(wc.Factor, 1) {
		t.Fatalf("factor after the override = %+v, want 1", wc)
	}
}

func TestResolveCreditPlan(t *testing.T) {
	periodReset := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	// Readings every 5 minutes, one credit apart; a $2 request finishes in
	// each gap: six segments of $2 and 1 credit -> 0.5 credits per USD.
	var events []usage.Event
	for i := 1; i <= 6; i++ {
		events = append(events, subRow(fmt.Sprintf("c%d", i), at(2, 10, 5*i-1), 2, -1, nil, 0))
	}
	events = append(events, subRow("t", at(3, 10, 0), 2, -1, nil, 0))
	svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)}, events...)
	ctx := context.Background()
	if err := svc.routes.UpsertVendorAccountUsage(ctx, routing.VendorAccountUsage{
		AccountID: "acc_1", FiveHourPct: -1, WeeklyPct: -1, SpendUsedPct: -1,
		SpendUnit: "credit", SpendLimit: "6000", SpendUsed: "106", SpendResetAt: &periodReset,
	}); err != nil {
		t.Fatal(err)
	}
	for i := range 7 {
		r := periodReset
		if err := svc.routes.AppendVendorCreditReading(ctx, routing.VendorCreditReading{
			AccountID: "acc_1", At: at(2, 10, 5*i), SpendUsed: float64(100 + i), SpendLimit: 6000, SpendResetAt: &r,
		}); err != nil {
			t.Fatal(err)
		}
	}

	wantRowCost(t, usageRowsByID(t, svc)["t"], 2*0.5*100/6000.0, "EUR", vendorCostLearned)

	stats, err := svc.UsageStats(vendorStatsPrincipal, usage.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if want := 7 * 2 * 0.5 * 100 / 6000.0; math.Abs(stats.Totals.TotalVendorCostEUR-want) > 1e-9 {
		t.Fatalf("credit total = %v, want %v", stats.Totals.TotalVendorCostEUR, want)
	}
}

// sumRowCosts adds the EUR vendor cost of every row the Activity list shows.
func sumRowCosts(t *testing.T, svc *Service) float64 {
	t.Helper()
	var sum float64
	for _, r := range usageRowsByID(t, svc) {
		if r.VendorCost != nil && r.VendorCostUnit == "EUR" {
			sum += *r.VendorCost
		}
	}
	return sum
}

func TestUsageStatsSubscriptionSumsPerWindow(t *testing.T) {
	events := learnedWindow("a", at(2, 10, 0), resW1, weekMinutes, 2)
	events = append(events, subRow("t1", at(2, 10, 30), 0.80, -1, &resW1, weekMinutes))
	events = append(events, learnedWindow("b", at(9, 10, 0), resW2, weekMinutes, 4)...)
	events = append(events, subRow("t2", at(9, 10, 30), 0.80, -1, &resW2, weekMinutes))
	svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)}, events...)
	wp := wantWindowPrice(100, weekMinutes)
	want := 7.80*2/100*wp + 7.80*4/100*wp

	stats, err := svc.UsageStats(vendorStatsPrincipal, usage.Query{})
	if err != nil {
		t.Fatal(err)
	}
	tt := stats.Totals
	if math.Abs(tt.TotalVendorCostEUR-want) > 1e-9 || !near(tt.TotalAPIEquivUSD, 15.60) || tt.TotalVendorCostUSD != 0 {
		t.Fatalf("totals = %+v, want vendor EUR %v", tt, want)
	}
	if rows := sumRowCosts(t, svc); math.Abs(rows-want) > 1e-9 {
		t.Fatalf("sum of row costs = %v, want the total %v", rows, want)
	}
	groups, err := svc.UsageGroups(vendorStatsPrincipal, usage.Query{}, "model")
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || math.Abs(groups[0].VendorCostEUR-want) > 1e-9 {
		t.Fatalf("groups = %+v, want one x-model group at %v", groups, want)
	}
}

// TestUsageStatsSubscriptionWindowlessRowsSplitInTime: window-less rows on
// both sides of an established window's end land in one bucket; the total
// still prices each the way its row is priced.
func TestUsageStatsSubscriptionWindowlessRowsSplitInTime(t *testing.T) {
	day := 1440
	events := learnedWindow("a", at(7, 10, 0), resW1, day, 2)
	events = append(events, subRow("before", at(6, 12, 0), 0.80, -1, nil, 0), subRow("after", at(9, 12, 0), 0.80, -1, nil, 0))
	svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, floatPtr(1.5))}, events...)
	want := 7.0*2/100*wantWindowPrice(100, day) + 0.80*2/100*wantWindowPrice(100, day) + 0.80*1.5/100*wantWindowPrice(100, weekMinutes)

	stats, err := svc.UsageStats(vendorStatsPrincipal, usage.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(stats.Totals.TotalVendorCostEUR-want) > 1e-9 {
		t.Fatalf("total = %v, want %v", stats.Totals.TotalVendorCostEUR, want)
	}
	if rows := sumRowCosts(t, svc); math.Abs(rows-want) > 1e-9 {
		t.Fatalf("sum of row costs = %v, want %v", rows, want)
	}
	groups, err := svc.UsageGroups(vendorStatsPrincipal, usage.Query{}, "model")
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || math.Abs(groups[0].VendorCostEUR-want) > 1e-9 {
		t.Fatalf("groups = %+v, want %v", groups, want)
	}
}

// countingUsage counts the reads the resolver issues.
type countingUsage struct {
	*usage.Recorder
	accountEvents, tokenSums atomic.Int64
}

func (c *countingUsage) VendorAccountEvents(ctx context.Context, accountID string, from, to time.Time) ([]usage.Event, error) {
	c.accountEvents.Add(1)
	return c.Recorder.VendorAccountEvents(ctx, accountID, from, to)
}

func (c *countingUsage) VendorTokenSums(ctx context.Context, q usage.Query, groupBy string) ([]usage.VendorTokenBucket, error) {
	c.tokenSums.Add(1)
	return c.Recorder.VendorTokenSums(ctx, q, groupBy)
}

// TestResolveQueriesPerWindowNotPerRow: two windows of 207 rows each cost one
// event read per window on the first aggregate, and none once cached.
func TestResolveQueriesPerWindowNotPerRow(t *testing.T) {
	events := learnedWindow("a", at(2, 10, 0), resW1, weekMinutes, 2)
	events = append(events, learnedWindow("b", at(9, 10, 0), resW2, weekMinutes, 4)...)
	for i := range 200 {
		events = append(events,
			subRow(fmt.Sprintf("x%d", i), at(3, 0, 0).Add(time.Duration(i)*time.Minute), 0.01, -1, &resW1, weekMinutes),
			subRow(fmt.Sprintf("y%d", i), at(10, 0, 0).Add(time.Duration(i)*time.Minute), 0.01, -1, &resW2, weekMinutes))
	}
	svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)})
	counter := &countingUsage{Recorder: usage.NewRecorder()}
	for _, e := range events {
		_ = counter.Record(e)
	}
	svc.usage = counter

	stats, err := svc.UsageStats(vendorStatsPrincipal, usage.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Totals.TotalVendorCostEUR <= 0 {
		t.Fatalf("no subscription share in the totals: %+v", stats.Totals)
	}
	first, sums := counter.accountEvents.Load(), counter.tokenSums.Load()
	t.Logf("first stats call: %d VendorAccountEvents, %d VendorTokenSums for %d rows", first, sums, len(events))
	if first > 2 {
		t.Fatalf("first stats call read events %d times, want at most one per window (2)", first)
	}
	if _, err := svc.UsageGroups(vendorStatsPrincipal, usage.Query{}, "model"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Usage(vendorStatsPrincipal, usage.Query{Limit: 100}); err != nil {
		t.Fatal(err)
	}
	if again := counter.accountEvents.Load(); again != first {
		t.Fatalf("cached calls read events again: %d -> %d", first, again)
	}
	t.Logf("after groups and a list page: %d VendorAccountEvents, %d VendorTokenSums", counter.accountEvents.Load(), counter.tokenSums.Load())
}
