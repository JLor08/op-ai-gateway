// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"math"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"testing"
	"time"
)

// vendorCostService builds a Service with one OpenAI account of authType and
// an override pricing "x-model" at input 2e-6 / output 8e-6 per token.
func vendorCostService(t *testing.T, authType string, usdPerEUR float64) *Service {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	routes := routing.NewMemoryStore()
	if err := routes.CreateVendorAccount(ctx, routing.VendorAccount{
		ID: "acc_1", OwnerUserID: "u1", Vendor: routing.VendorOpenAI, AuthType: authType,
		Name: "acc", Status: routing.VendorAccountStatusActive, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	svc := NewService(ServiceDeps{Routes: routes, SystemSettings: NewMemorySystemSettings(), Clock: fixedClock()})
	req := UpdateSystemSettingsRequest{VendorModelPriceOverrides: priceOverridePtr(`{"x-model":{"input":2,"output":8}}`)}
	if usdPerEUR > 0 {
		req.CurrencyUsdPerEur = floatPtr(usdPerEUR)
	}
	if _, err := svc.UpdateSystemSettings(ctx, systemToken(), req); err != nil {
		t.Fatal(err)
	}
	return svc
}

func vendorCostRow(account, model string) usage.Row {
	return usage.Row{Event: usage.Event{ID: "e1", AccountID: account, ProviderModel: model, InputTokens: 1000, OutputTokens: 1000}}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestAttachVendorCostAPIKey(t *testing.T) {
	svc := vendorCostService(t, routing.VendorAuthAPIKey, 1.10)
	rows := []usage.Row{vendorCostRow("acc_1", "x-model")}
	svc.attachVendorCost(context.Background(), vendorStatsPrincipal, rows)
	r := rows[0]
	if r.APIEquivUSD == nil || !near(*r.APIEquivUSD, 0.010) {
		t.Fatalf("APIEquivUSD = %v, want 0.010", r.APIEquivUSD)
	}
	if r.VendorCost == nil || !near(*r.VendorCost, 0.010/1.10) || r.VendorCostUnit != "EUR" || r.VendorCostMethod != "api_price" {
		t.Fatalf("cost = %v %q %q", r.VendorCost, r.VendorCostUnit, r.VendorCostMethod)
	}
	if r.CostEUR != 0 {
		t.Fatalf("CostEUR touched: %v", r.CostEUR)
	}
}

func TestAttachVendorCostNoFactor(t *testing.T) {
	svc := vendorCostService(t, routing.VendorAuthAPIKey, 0)
	rows := []usage.Row{vendorCostRow("acc_1", "x-model")}
	svc.attachVendorCost(context.Background(), vendorStatsPrincipal, rows)
	r := rows[0]
	if r.VendorCost == nil || !near(*r.VendorCost, 0.010) || r.VendorCostUnit != "USD" || r.VendorCostMethod != "api_price" {
		t.Fatalf("cost = %v %q %q", r.VendorCost, r.VendorCostUnit, r.VendorCostMethod)
	}
}

func TestAttachVendorCostUnknownModel(t *testing.T) {
	svc := vendorCostService(t, routing.VendorAuthAPIKey, 1.10)
	rows := []usage.Row{vendorCostRow("acc_1", "no-such-model-xyz")}
	svc.attachVendorCost(context.Background(), vendorStatsPrincipal, rows)
	r := rows[0]
	if r.APIEquivUSD != nil || r.VendorCost != nil || r.VendorCostMethod != "none" {
		t.Fatalf("got %v %v %q", r.APIEquivUSD, r.VendorCost, r.VendorCostMethod)
	}
}

// TestAttachVendorCostSubscriptionShare: a subscription row is priced as its
// share of the plan fee (here through the manual factor, the row carrying no
// window: 7-day window assumed); without a price it stays API-equivalent only.
func TestAttachVendorCostSubscriptionShare(t *testing.T) {
	svc := vendorCostService(t, routing.VendorAuthSubscription, 1.10)
	row := vendorCostRow("acc_1", "x-model")
	row.CreatedAt = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	rows := []usage.Row{row}
	svc.attachVendorCost(context.Background(), vendorStatsPrincipal, rows)
	r := rows[0]
	if r.APIEquivUSD == nil || !near(*r.APIEquivUSD, 0.010) || r.VendorCost != nil || r.VendorCostMethod != "none" {
		t.Fatalf("without price: got %v %v %q", r.APIEquivUSD, r.VendorCost, r.VendorCostMethod)
	}

	if err := svc.routes.AddVendorAccountPrice(context.Background(), routing.VendorAccountPrice{
		ID: "p1", AccountID: "acc_1", ValidFrom: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		MonthlyPrice: 100, Currency: "EUR", ManualFactor: floatPtr(1.5),
	}); err != nil {
		t.Fatal(err)
	}
	rows = []usage.Row{row}
	svc.attachVendorCost(context.Background(), vendorStatsPrincipal, rows)
	r = rows[0]
	want := 0.010 * 1.5 / 100 * (100 * 7 / 30.4375)
	if r.APIEquivUSD == nil || !near(*r.APIEquivUSD, 0.010) || r.VendorCost == nil || !near(*r.VendorCost, want) ||
		r.VendorCostUnit != "EUR" || r.VendorCostMethod != "manual" {
		t.Fatalf("with price: got %v %v %q %q, want %v EUR manual", r.APIEquivUSD, r.VendorCost, r.VendorCostUnit, r.VendorCostMethod, want)
	}
	if r.CostEUR != 0 {
		t.Fatalf("CostEUR touched: %v", r.CostEUR)
	}
}

func TestAttachVendorCostSkipsNonVendorAndNonTokenRows(t *testing.T) {
	svc := vendorCostService(t, routing.VendorAuthAPIKey, 1.10)
	nonVendor := vendorCostRow("", "x-model")
	image := vendorCostRow("acc_1", "x-model")
	image.BillingUnit = usage.BillingUnitImage
	rows := []usage.Row{nonVendor, image}
	svc.attachVendorCost(context.Background(), vendorStatsPrincipal, rows)
	for i, r := range rows {
		if r.APIEquivUSD != nil || r.VendorCost != nil || r.VendorCostUnit != "" || r.VendorCostMethod != "" {
			t.Fatalf("row %d not skipped: %+v", i, r)
		}
	}
}

func TestAttachVendorCostDeletedAccount(t *testing.T) {
	svc := vendorCostService(t, routing.VendorAuthAPIKey, 1.10)
	rows := []usage.Row{vendorCostRow("acc_gone", "x-model")}
	svc.attachVendorCost(context.Background(), vendorStatsPrincipal, rows)
	r := rows[0]
	if r.APIEquivUSD == nil || !near(*r.APIEquivUSD, 0.010) || r.VendorCost != nil || r.VendorCostMethod != "none" {
		t.Fatalf("got %v %v %q", r.APIEquivUSD, r.VendorCost, r.VendorCostMethod)
	}
}
