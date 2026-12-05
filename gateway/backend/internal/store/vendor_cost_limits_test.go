// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"op-ai-gateway/internal/routing"
	"testing"
	"time"
)

// TestConformancePrincipalLimitsVendorBudget proves the four admin vendor
// budget fields (migration 123) round-trip through principal_limits and that a
// config carrying only vendor fields is distinguishable from the zero config.
func TestConformancePrincipalLimitsVendorBudget(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		cfg := routing.LimitConfig{
			VendorCostBudget: 12.5, VendorCostBudgetCurrency: "EUR",
			VendorCostBudgetPeriod: routing.LimitPeriodMonth, VendorCostTolerancePct: 15,
		}
		if cfg == (routing.LimitConfig{}) {
			t.Fatal("a config with only vendor fields must not equal the zero config")
		}
		if err := s.SetPrincipalLimits(ctx, routing.PrincipalTypeUser, "u_vb", cfg); err != nil {
			t.Fatalf("SetPrincipalLimits: %v", err)
		}
		got, ok, err := s.PrincipalLimits(ctx, routing.PrincipalTypeUser, "u_vb")
		if err != nil || !ok || got != cfg {
			t.Fatalf("round-trip = (%+v, %v, %v), want (%+v, true, nil)", got, ok, err, cfg)
		}
		if err := s.SetPrincipalLimits(ctx, routing.PrincipalTypeUser, "u_vb", routing.LimitConfig{}); err != nil {
			t.Fatalf("SetPrincipalLimits(zero): %v", err)
		}
		got, ok, err = s.PrincipalLimits(ctx, routing.PrincipalTypeUser, "u_vb")
		if err != nil || !ok || got != (routing.LimitConfig{}) {
			t.Fatalf("all-zero overwrite = (%+v, %v, %v), want zero config", got, ok, err)
		}
	})
}

func TestConformanceVendorAccountCostLimits(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		if err := s.CreateUser(ctx, newTestUser("usr_vcl", "vcl@example.test", now)); err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		if err := s.CreateVendorAccount(ctx, routing.VendorAccount{
			ID: "va_vcl", OwnerUserID: "usr_vcl", Vendor: routing.VendorOpenAI, AuthType: routing.VendorAuthSubscription,
			Name: "va_vcl", Status: routing.VendorAccountStatusActive, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("CreateVendorAccount: %v", err)
		}
		if got, err := s.VendorAccountCostLimits(ctx, "va_vcl"); err != nil || len(got) != 0 {
			t.Fatalf("empty read = (%v, %v), want none", got, err)
		}
		// Insert total first so the ordering is the store's, not insertion.
		total := routing.VendorAccountCostLimit{AccountID: "va_vcl", Scope: routing.VendorCostLimitTotal, Amount: 100, Currency: "USD", Period: routing.LimitPeriodWeek, TolerancePct: 5}
		perUser := routing.VendorAccountCostLimit{AccountID: "va_vcl", Scope: routing.VendorCostLimitPerUser, Amount: 20, Currency: "EUR", Period: routing.LimitPeriodMonth, TolerancePct: 10}
		for _, l := range []routing.VendorAccountCostLimit{total, perUser} {
			if err := s.SetVendorAccountCostLimit(ctx, l); err != nil {
				t.Fatalf("Set(%s): %v", l.Scope, err)
			}
		}
		got, err := s.VendorAccountCostLimits(ctx, "va_vcl")
		if err != nil || len(got) != 2 {
			t.Fatalf("read = (%v, %v), want 2 rows", got, err)
		}
		if got[0].Scope != routing.VendorCostLimitPerUser || got[1].Scope != routing.VendorCostLimitTotal {
			t.Fatalf("order = %s,%s, want per_user,total", got[0].Scope, got[1].Scope)
		}
		if got[0].UpdatedAt.IsZero() {
			t.Fatal("UpdatedAt not stamped")
		}
		got[0].UpdatedAt, got[1].UpdatedAt = time.Time{}, time.Time{}
		if got[0] != perUser || got[1] != total {
			t.Fatalf("round-trip = %+v, want %+v / %+v", got, perUser, total)
		}

		replaced := total
		replaced.Amount, replaced.Currency = 250, "EUR"
		if err := s.SetVendorAccountCostLimit(ctx, replaced); err != nil {
			t.Fatalf("Set(replace): %v", err)
		}
		got, _ = s.VendorAccountCostLimits(ctx, "va_vcl")
		if len(got) != 2 || got[1].Amount != 250 || got[1].Currency != "EUR" {
			t.Fatalf("replace = %+v", got)
		}

		if err := s.DeleteVendorAccountCostLimit(ctx, "va_vcl", routing.VendorCostLimitPerUser); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		got, _ = s.VendorAccountCostLimits(ctx, "va_vcl")
		if len(got) != 1 || got[0].Scope != routing.VendorCostLimitTotal {
			t.Fatalf("after delete = %+v, want only total", got)
		}
		if err := s.DeleteVendorAccountCostLimit(ctx, "va_vcl", routing.VendorCostLimitPerUser); err != nil {
			t.Fatalf("Delete(missing) = %v, want nil", err)
		}

		if err := s.DeleteVendorAccount(ctx, "va_vcl"); err != nil {
			t.Fatalf("DeleteVendorAccount: %v", err)
		}
		if got, err := s.VendorAccountCostLimits(ctx, "va_vcl"); err != nil || len(got) != 0 {
			t.Fatalf("after account delete = (%v, %v), want none", got, err)
		}
	})
}
