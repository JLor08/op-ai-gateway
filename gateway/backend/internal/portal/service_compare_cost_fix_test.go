// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/usage"
	"testing"
	"time"
)

// failingCompareUsage is a usage store whose compare read always fails.
type failingCompareUsage struct{ *usage.Recorder }

func (failingCompareUsage) CompareTokenSums(context.Context, usage.Query, string) ([]usage.CompareBucket, error) {
	return nil, errors.New("compare read failed")
}

// TestUsageCompareReadFailureIsBestEffort proves a failed compare read leaves
// the rows and groups intact with nil compare values (like the vendor sums),
// while an unknown model is still an error.
func TestUsageCompareReadFailureIsBestEffort(t *testing.T) {
	rec := usage.NewRecorder()
	for _, e := range compareTestEvents() {
		if err := rec.Record(e); err != nil {
			t.Fatal(err)
		}
	}
	settings := NewMemorySystemSettings()
	if err := settings.SetSystemSetting(context.Background(), vendorModelPriceOverridesKey, compareTestOverrides, fixedClock()()); err != nil {
		t.Fatal(err)
	}
	svc := NewService(ServiceDeps{Usage: failingCompareUsage{rec}, SystemSettings: settings, Clock: fixedClock()})

	page, err := svc.Usage(compareTestToken(), usage.Query{CompareModel: "cmp", Page: 1, Limit: 100})
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	if len(page.Data) == 0 {
		t.Fatal("no rows")
	}
	for _, r := range page.Data {
		if r.CompareCostUSD != nil || r.CompareCostEstimated {
			t.Fatalf("row %s has a compare value after a failed read", r.ID)
		}
	}
	groups, err := svc.UsageGroups(compareTestToken(), usage.Query{CompareModel: "cmp"}, "session")
	if err != nil {
		t.Fatalf("UsageGroups: %v", err)
	}
	if len(groups) == 0 {
		t.Fatal("no groups")
	}
	for _, g := range groups {
		if g.CompareCostUSD != nil || g.CompareCostEstimated {
			t.Fatalf("group %q has a compare value after a failed read", g.Key)
		}
	}
	if _, err := svc.Usage(compareTestToken(), usage.Query{CompareModel: "nope"}); !errors.Is(err, ErrCompareModelUnknown) {
		t.Fatalf("unknown model err = %v, want ErrCompareModelUnknown", err)
	}
}

// TestUsageCompareOwnerNameFilter proves an admin in the all-users scope who
// filters by a user's display name still gets compare values: the list matches
// the owner filter against the display name, the compare read only knows user
// ids, so the filter must not reach it.
func TestUsageCompareOwnerNameFilter(t *testing.T) {
	rec := usage.NewRecorder()
	rec.ResolveUserName = func(id string) string {
		if id == "usr_1" {
			return "Alice Example"
		}
		return ""
	}
	at := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	for _, e := range []usage.Event{
		{ID: "a1", UserID: "usr_1", Model: "m", InputTokens: 800, OutputTokens: 10, CreatedAt: at},
		{ID: "b1", UserID: "usr_2", Model: "m", InputTokens: 800, OutputTokens: 10, CreatedAt: at},
	} {
		if err := rec.Record(e); err != nil {
			t.Fatal(err)
		}
	}
	settings := NewMemorySystemSettings()
	if err := settings.SetSystemSetting(context.Background(), vendorModelPriceOverridesKey, compareTestOverrides, fixedClock()()); err != nil {
		t.Fatal(err)
	}
	svc := NewService(ServiceDeps{Usage: rec, SystemSettings: settings, Clock: fixedClock()})
	admin := auth.Token{UserID: "usr_admin", Scopes: []string{"gateway:use", "admin"}}

	page, err := svc.Usage(admin, usage.Query{ScopeAll: true, Owner: "alice", CompareModel: "cmp", Page: 1, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Data) != 1 || page.Data[0].ID != "a1" {
		t.Fatalf("rows = %+v, want a1 alone (owner matched by display name)", page.Data)
	}
	approx12(t, "a1", page.Data[0].CompareCostUSD, 800*1e-6+10*2e-6)
}
