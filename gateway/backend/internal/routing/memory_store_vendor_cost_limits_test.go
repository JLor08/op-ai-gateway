// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"testing"
	"time"
)

// TestMemoryStoreVendorAccountCostLimits mirrors the SQL conformance test for
// vendor_account_cost_limits (package store) against the in-memory driver.
func TestMemoryStoreVendorAccountCostLimits(t *testing.T) {
	ctx := context.Background()
	m := NewMemoryStore()
	now := time.Now().UTC()
	if err := m.CreateVendorAccount(ctx, VendorAccount{ID: "va1", OwnerUserID: "u1", Vendor: VendorOpenAI, AuthType: VendorAuthSubscription, Name: "va1", Status: VendorAccountStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateVendorAccount: %v", err)
	}
	total := VendorAccountCostLimit{AccountID: "va1", Scope: VendorCostLimitTotal, Amount: 100, Currency: "USD", Period: LimitPeriodWeek, TolerancePct: 5}
	perUser := VendorAccountCostLimit{AccountID: "va1", Scope: VendorCostLimitPerUser, Amount: 20, Currency: "EUR", Period: LimitPeriodMonth, TolerancePct: 10}
	for _, l := range []VendorAccountCostLimit{total, perUser} {
		if err := m.SetVendorAccountCostLimit(ctx, l); err != nil {
			t.Fatal(err)
		}
	}
	got, err := m.VendorAccountCostLimits(ctx, "va1")
	if err != nil || len(got) != 2 || got[0].Scope != VendorCostLimitPerUser || got[1].Scope != VendorCostLimitTotal {
		t.Fatalf("read = (%+v, %v), want per_user,total", got, err)
	}
	if got[0].UpdatedAt.IsZero() {
		t.Fatal("UpdatedAt not stamped")
	}
	total.Amount = 250
	if err := m.SetVendorAccountCostLimit(ctx, total); err != nil {
		t.Fatal(err)
	}
	got, _ = m.VendorAccountCostLimits(ctx, "va1")
	if len(got) != 2 || got[1].Amount != 250 {
		t.Fatalf("replace = %+v", got)
	}
	if err := m.DeleteVendorAccountCostLimit(ctx, "va1", VendorCostLimitPerUser); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteVendorAccountCostLimit(ctx, "va1", VendorCostLimitPerUser); err != nil {
		t.Fatalf("delete missing = %v, want nil", err)
	}
	got, _ = m.VendorAccountCostLimits(ctx, "va1")
	if len(got) != 1 || got[0].Scope != VendorCostLimitTotal {
		t.Fatalf("after delete = %+v", got)
	}
	if err := m.DeleteVendorAccount(ctx, "va1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.VendorAccountCostLimits(ctx, "va1"); len(got) != 0 {
		t.Fatalf("after account delete = %+v", got)
	}

	// Vendor-only LimitConfig round-trips and is non-zero.
	cfg := LimitConfig{VendorCostBudget: 5, VendorCostBudgetCurrency: "USD", VendorCostBudgetPeriod: LimitPeriodDay, VendorCostTolerancePct: 10}
	if cfg == (LimitConfig{}) {
		t.Fatal("vendor-only config equals zero")
	}
	_ = m.SetPrincipalLimits(ctx, PrincipalTypeUser, "u1", cfg)
	if g, ok, _ := m.PrincipalLimits(ctx, PrincipalTypeUser, "u1"); !ok || g != cfg {
		t.Fatalf("memory round-trip = %+v", g)
	}
}
