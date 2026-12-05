// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/pricing"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"testing"
	"time"
)

func vendorStatsService(t *testing.T, authType string, usdPerEUR float64, events ...usage.Event) *Service {
	t.Helper()
	svc := vendorCostService(t, authType, usdPerEUR)
	rec := usage.NewRecorder()
	for _, e := range events {
		_ = rec.Record(e)
	}
	svc.usage = rec
	return svc
}

func vendorStatEvent(id, model string) usage.Event {
	return usage.Event{
		ID: id, UserID: "u1", AccountID: "acc_1", Model: model, ProviderModel: model,
		InputTokens: 1000, OutputTokens: 1000, CreatedAt: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC),
	}
}

var vendorStatsPrincipal = auth.Token{UserID: "u1", Scopes: []string{"gateway:use"}}

func TestUsageStatsVendorCost(t *testing.T) {
	svc := vendorStatsService(t, routing.VendorAuthAPIKey, 1.10, vendorStatEvent("e1", "x-model"))
	stats, err := svc.UsageStats(vendorStatsPrincipal, usage.Query{})
	if err != nil {
		t.Fatal(err)
	}
	tt := stats.Totals
	if !near(tt.TotalAPIEquivUSD, 0.010) || !near(tt.TotalVendorCostEUR, 0.010/1.10) || tt.TotalVendorCostUSD != 0 || tt.VendorUnpricedRequests != 0 {
		t.Fatalf("totals = %+v", tt)
	}
	if tt.TotalCostEUR != 0 {
		t.Fatalf("TotalCostEUR (energy only) = %v", tt.TotalCostEUR)
	}
}

func TestUsageStatsVendorCostWithoutFactorStaysUSD(t *testing.T) {
	svc := vendorStatsService(t, routing.VendorAuthAPIKey, 0, vendorStatEvent("e1", "x-model"))
	stats, _ := svc.UsageStats(vendorStatsPrincipal, usage.Query{})
	if !near(stats.Totals.TotalVendorCostUSD, 0.010) || stats.Totals.TotalVendorCostEUR != 0 {
		t.Fatalf("totals = %+v", stats.Totals)
	}
}

func TestUsageStatsVendorUnpriced(t *testing.T) {
	svc := vendorStatsService(t, routing.VendorAuthAPIKey, 1.10, vendorStatEvent("e1", "no-such-model-zz"))
	stats, _ := svc.UsageStats(vendorStatsPrincipal, usage.Query{})
	if stats.Totals.VendorUnpricedRequests != 1 || stats.Totals.TotalAPIEquivUSD != 0 || stats.Totals.TotalVendorCostEUR != 0 {
		t.Fatalf("totals = %+v", stats.Totals)
	}
}

func TestUsageStatsVendorSubscriptionIsAPIEquivOnly(t *testing.T) {
	svc := vendorStatsService(t, routing.VendorAuthSubscription, 1.10, vendorStatEvent("e1", "x-model"), vendorStatEvent("e2", "no-such-model-zz"))
	stats, _ := svc.UsageStats(vendorStatsPrincipal, usage.Query{})
	tt := stats.Totals
	if !near(tt.TotalAPIEquivUSD, 0.010) || tt.TotalVendorCostEUR != 0 || tt.TotalVendorCostUSD != 0 || tt.VendorUnpricedRequests != 1 {
		t.Fatalf("totals = %+v", tt)
	}
}

func TestUsageStatsVendorDeletedAccountIsAPIEquivOnly(t *testing.T) {
	ev := vendorStatEvent("e1", "x-model")
	ev.AccountID = "acc_gone"
	svc := vendorStatsService(t, routing.VendorAuthAPIKey, 1.10, ev)
	stats, _ := svc.UsageStats(vendorStatsPrincipal, usage.Query{})
	if !near(stats.Totals.TotalAPIEquivUSD, 0.010) || stats.Totals.TotalVendorCostEUR != 0 || stats.Totals.TotalVendorCostUSD != 0 {
		t.Fatalf("totals = %+v", stats.Totals)
	}
}

func TestUsageStatsVendorLongContextBucketUsesTierFlag(t *testing.T) {
	// Two requests of 150k input each: neither is long-context, but their sum
	// (300k) would be. The tier must follow the per-row flag.
	svc := vendorCostService(t, routing.VendorAuthAPIKey, 0)
	const model = "gemini-pro-latest" // embedded entry with an above-200k tier
	rec := usage.NewRecorder()
	for _, id := range []string{"a", "b"} {
		e := vendorStatEvent(id, model)
		e.InputTokens, e.OutputTokens = 150000, 0
		_ = rec.Record(e)
	}
	long := vendorStatEvent("c", model)
	long.InputTokens, long.OutputTokens = 250000, 0
	_ = rec.Record(long)
	svc.usage = rec
	stats, _ := svc.UsageStats(vendorStatsPrincipal, usage.Query{})
	price, ok := svc.priceTable(t.Context()).Lookup(routing.VendorOpenAI, model, "")
	if !ok || price.InputPerTokenAbove200k <= price.InputPerToken {
		t.Fatalf("test model has no tier: %+v", price)
	}
	want := 2*price.CostUSD(pricing.Tokens{Input: 150000}) + price.CostUSD(pricing.Tokens{Input: 250000})
	if !near(stats.Totals.TotalAPIEquivUSD, want) {
		t.Fatalf("APIEquiv = %v, want %v", stats.Totals.TotalAPIEquivUSD, want)
	}
}

func TestUsageGroupsVendorCost(t *testing.T) {
	svc := vendorStatsService(t, routing.VendorAuthAPIKey, 1.10,
		vendorStatEvent("e1", "x-model"), vendorStatEvent("e2", "x-model"), vendorStatEvent("e3", "no-such-model-zz"))
	groups, err := svc.UsageGroups(vendorStatsPrincipal, usage.Query{}, "model")
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]UsageGroupDTO{}
	for _, g := range groups {
		byKey[g.Key] = g
	}
	x := byKey["x-model"]
	if !near(x.APIEquivUSD, 0.020) || !near(x.VendorCostEUR, 0.020/1.10) || x.VendorUnpricedRequests != 0 {
		t.Fatalf("x-model = %+v", x)
	}
	u := byKey["no-such-model-zz"]
	if u.VendorUnpricedRequests != 1 || u.APIEquivUSD != 0 {
		t.Fatalf("unpriced = %+v", u)
	}
}

// vendorAggregatesEstimated runs the stats and the by-model groups and
// returns the totals' estimate flag and the single group's.
func vendorAggregatesEstimated(t *testing.T, svc *Service) (totals, group bool) {
	t.Helper()
	stats, err := svc.UsageStats(vendorStatsPrincipal, usage.Query{})
	if err != nil {
		t.Fatal(err)
	}
	groups, err := svc.UsageGroups(vendorStatsPrincipal, usage.Query{}, "model")
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 {
		t.Fatalf("groups = %+v, want one", groups)
	}
	if stats.Totals.TotalVendorCostEUR == 0 && stats.Totals.TotalVendorCostUSD == 0 && (totals || group) {
		t.Fatalf("estimate flagged without a cost: %+v", stats.Totals)
	}
	return stats.Totals.TotalVendorCostEstimated, groups[0].VendorCostEstimated
}

// TestVendorAggregatesMarkSubscriptionShareAsEstimate: an aggregate is an
// estimate only when it holds a subscription share; api-key cost is exact.
func TestVendorAggregatesMarkSubscriptionShareAsEstimate(t *testing.T) {
	apiKey := vendorStatsService(t, routing.VendorAuthAPIKey, 1.10, vendorStatEvent("e1", "x-model"))
	if tot, grp := vendorAggregatesEstimated(t, apiKey); tot || grp {
		t.Fatalf("api-key sums estimated: totals %v group %v", tot, grp)
	}

	events := learnedWindow("a", at(2, 10, 0), resW1, weekMinutes, 2)
	learned := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)}, events...)
	if tot, grp := vendorAggregatesEstimated(t, learned); !tot || !grp {
		t.Fatalf("learned subscription sums not estimated: totals %v group %v", tot, grp)
	}

	unpricedPlan := vendorStatsService(t, routing.VendorAuthSubscription, 1.10, vendorStatEvent("e1", "x-model"))
	if tot, grp := vendorAggregatesEstimated(t, unpricedPlan); tot || grp {
		t.Fatalf("API-equivalent-only sums estimated: totals %v group %v", tot, grp)
	}
}

func TestVendorCostSumsPlusKeepsEstimate(t *testing.T) {
	if !(vendorCostSums{CostEUR: 1}).plus(vendorCostSums{CostEUR: 2, Estimated: true}).Estimated {
		t.Fatal("plus dropped the estimate flag")
	}
	if (vendorCostSums{CostEUR: 1}).plus(vendorCostSums{CostUSD: 2}).Estimated {
		t.Fatal("plus invented an estimate")
	}
}

func TestLongContextThresholdMatchesPricing(t *testing.T) {
	if pricing.LongContext(pricing.Tokens{Input: usage.LongContextPromptTokens}) ||
		!pricing.LongContext(pricing.Tokens{Input: usage.LongContextPromptTokens + 1}) {
		t.Fatal("usage.LongContextPromptTokens drifted from pricing.LongContext")
	}
}
