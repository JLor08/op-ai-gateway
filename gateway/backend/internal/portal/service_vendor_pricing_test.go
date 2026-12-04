// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/pricing"
	"testing"
)

func priceOverridePtr(s string) *string { return &s }

func TestUpdateSystemSettingsPriceOverrides(t *testing.T) {
	svc := NewService(ServiceDeps{SystemSettings: NewMemorySystemSettings(), Clock: fixedClock()})
	ctx := context.Background()

	for _, bad := range []string{
		`{"x-model":{"input":-1,"output":2}}`,
		`{"x-model":{"input":1}}`,
		`{not json`,
	} {
		_, err := svc.UpdateSystemSettings(ctx, systemToken(), UpdateSystemSettingsRequest{VendorModelPriceOverrides: priceOverridePtr(bad)})
		if !errors.Is(err, ErrPriceOverridesInvalid) {
			t.Fatalf("save %q err = %v, want ErrPriceOverridesInvalid", bad, err)
		}
	}
	if got := svc.SystemSettingsView(ctx).VendorModelPriceOverrides; got != "" {
		t.Fatalf("rejected write persisted %q", got)
	}

	dto, err := svc.UpdateSystemSettings(ctx, systemToken(), UpdateSystemSettingsRequest{
		VendorModelPriceOverrides: priceOverridePtr(`{"x-model":{"input":1.5,"output":2,"cache_read":0.5}}`),
	})
	if err != nil {
		t.Fatalf("valid save: %v", err)
	}
	back, err := pricing.ParseOverrides(dto.VendorModelPriceOverrides)
	if err != nil {
		t.Fatalf("saved value does not re-parse: %v", err)
	}
	p, ok := back["x-model"]
	if !ok || p.InputPerToken != 1.5e-6 || p.OutputPerToken != 2e-6 || p.CacheReadPerToken != 0.5e-6 {
		t.Fatalf("round-trip = %+v, %v", p, ok)
	}
	view := svc.SystemSettingsView(ctx)
	if view.VendorModelPriceOverrides != dto.VendorModelPriceOverrides {
		t.Fatalf("view overrides %q != saved %q", view.VendorModelPriceOverrides, dto.VendorModelPriceOverrides)
	}
	if view.PricingSnapshotCommit == "" || view.PricingSnapshotFetchedAt == "" {
		t.Fatalf("snapshot info missing: commit %q fetched %q", view.PricingSnapshotCommit, view.PricingSnapshotFetchedAt)
	}

	// nil keeps the stored value; "" clears it.
	if _, err := svc.UpdateSystemSettings(ctx, systemToken(), UpdateSystemSettingsRequest{}); err != nil {
		t.Fatal(err)
	}
	if svc.SystemSettingsView(ctx).VendorModelPriceOverrides == "" {
		t.Fatal("nil update cleared the overrides")
	}
	if _, err := svc.UpdateSystemSettings(ctx, systemToken(), UpdateSystemSettingsRequest{VendorModelPriceOverrides: priceOverridePtr("")}); err != nil {
		t.Fatal(err)
	}
	if got := svc.SystemSettingsView(ctx).VendorModelPriceOverrides; got != "" {
		t.Fatalf("clear left %q", got)
	}
}

func TestPriceTableAppliesPriceOverride(t *testing.T) {
	svc := NewService(ServiceDeps{SystemSettings: NewMemorySystemSettings(), Clock: fixedClock()})
	ctx := context.Background()

	if _, ok := svc.priceTable(ctx).Lookup("anthropic", "x-model", ""); ok {
		t.Fatal("x-model found without override")
	}
	if _, err := svc.UpdateSystemSettings(ctx, systemToken(), UpdateSystemSettingsRequest{
		VendorModelPriceOverrides: priceOverridePtr(`{"x-model":{"input":3,"output":15}}`),
	}); err != nil {
		t.Fatal(err)
	}
	p, ok := svc.priceTable(ctx).Lookup("anthropic", "x-model", "")
	if !ok || p.InputPerToken != 3e-6 || p.OutputPerToken != 15e-6 {
		t.Fatalf("Lookup = %+v, %v", p, ok)
	}
}

func TestPriceTableCorruptPriceOverrideFallsBackToEmbedded(t *testing.T) {
	settings := NewMemorySystemSettings()
	if err := settings.SetSystemSetting(context.Background(), vendorModelPriceOverridesKey, `{not json`, fixedClock()()); err != nil {
		t.Fatal(err)
	}
	svc := NewService(ServiceDeps{SystemSettings: settings, Clock: fixedClock()})
	ctx := context.Background()
	table := svc.priceTable(ctx)
	if _, ok := table.Lookup("anthropic", "x-model", ""); ok {
		t.Fatal("x-model found with corrupt override")
	}
	if _, ok := table.Lookup("anthropic", "claude-sonnet-4-5", ""); !ok {
		t.Fatal("embedded model missing after fallback")
	}
	svc.priceTable(ctx) // second call stays quiet and correct
}
