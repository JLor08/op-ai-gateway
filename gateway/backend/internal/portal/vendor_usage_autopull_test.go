// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"net/http"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/vendorauth"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// autoPullAccount is a connected OpenAI subscription whose auto switch is set to on.
func autoPullAccount(t *testing.T, svc *Service, routeStore *routing.MemoryStore, on bool) VendorAccountDTO {
	t.Helper()
	acc := connectedSubscription(t, svc, routeStore, routing.VendorOpenAI, "")
	if err := routeStore.SetVendorAccountAutoUsageRefresh(context.Background(), acc.ID, on); err != nil {
		t.Fatalf("SetVendorAccountAutoUsageRefresh: %v", err)
	}
	return acc
}

func creditReadings(t *testing.T, routeStore *routing.MemoryStore, id string) []routing.VendorCreditReading {
	t.Helper()
	rows, err := routeStore.VendorCreditReadings(context.Background(), id, time.Time{}, time.Now().AddDate(10, 0, 0))
	if err != nil {
		t.Fatalf("VendorCreditReadings: %v", err)
	}
	return rows
}

// gateUsageFetcher makes the OpenAI usage fetcher wait for the returned channel to
// be closed before it answers.
func gateUsageFetcher(svc *Service) chan struct{} {
	gate := make(chan struct{})
	d := svc.vendorDiscovery.discoverers
	inner := d.OpenAIUsage
	d.OpenAIUsage = func(ctx context.Context, c *http.Client, a, id string) (vendorauth.OpenAISubscriptionUsage, vendorauth.DiscoveryStatus) {
		<-gate
		return inner(ctx, c, a, id)
	}
	svc.vendorDiscovery.discoverers = d
	return gate
}

func TestAutoRefreshSwitchOffNeverPulls(t *testing.T) {
	svc, routeStore, fake := newDiscoveryTestService(t)
	fake.okUsage(usagePulled())
	acc := autoPullAccount(t, svc, routeStore, false)
	svc.AutoRefreshVendorAccountUsage(acc.ID)
	svc.waitVendorAutoPulls()
	fake.requireNoUsageCalls(t, "with the account's switch off")
}

func TestAutoRefreshSkipsUnknownAccountAndDisabledMasterFlag(t *testing.T) {
	svc, routeStore, fake := newDiscoveryTestService(t)
	fake.okUsage(usagePulled())
	acc := autoPullAccount(t, svc, routeStore, true)
	svc.AutoRefreshVendorAccountUsage("no-such-account")
	svc.waitVendorAutoPulls() // the goroutine reads the settings the next line replaces
	setVendorAccountsEnabled(t, svc, false)
	svc.AutoRefreshVendorAccountUsage(acc.ID)
	svc.waitVendorAutoPulls()
	fake.requireNoUsageCalls(t, "for an unknown account or with the master flag off")
}

func TestAutoRefreshPullsOnceWhenTheLastPullIsStale(t *testing.T) {
	svc, routeStore, fake := newDiscoveryTestService(t)
	fake.okUsage(usagePulled())
	acc := autoPullAccount(t, svc, routeStore, true)
	svc.vendorUsagePulls.record(acc.ID, discoveryTestNow.Add(-11*time.Minute))
	svc.AutoRefreshVendorAccountUsage(acc.ID)
	svc.waitVendorAutoPulls()
	fake.onlyUsageCall(t)
	// The pull restarted the interval: an immediate second request does not pull.
	svc.AutoRefreshVendorAccountUsage(acc.ID)
	svc.waitVendorAutoPulls()
	fake.onlyUsageCall(t)
}

func TestAutoRefreshSkipsAFreshPull(t *testing.T) {
	svc, routeStore, fake := newDiscoveryTestService(t)
	fake.okUsage(usagePulled())
	acc := autoPullAccount(t, svc, routeStore, true)
	svc.vendorUsagePulls.record(acc.ID, discoveryTestNow.Add(-3*time.Minute))
	svc.AutoRefreshVendorAccountUsage(acc.ID)
	svc.waitVendorAutoPulls()
	fake.requireNoUsageCalls(t, "3 minutes after the last pull")
}

func TestAutoRefreshSkipsAccountsWithoutAnActivePull(t *testing.T) {
	svc, routeStore, fake := newDiscoveryTestService(t)
	acc := apiKeyAccount(t, svc, routing.VendorOpenAI, "")
	if err := routeStore.SetVendorAccountAutoUsageRefresh(context.Background(), acc.ID, true); err != nil {
		t.Fatal(err)
	}
	svc.AutoRefreshVendorAccountUsage(acc.ID)
	svc.waitVendorAutoPulls()
	fake.requireNoUsageCalls(t, "for a native api-key account")
	fake.requireNoCompatUsageCalls(t, "for a native api-key account")
}

func TestAutoRefreshIsSingleFlightUnderConcurrency(t *testing.T) {
	svc, routeStore, fake := newDiscoveryTestService(t)
	fake.okUsage(usagePulled())
	gate := gateUsageFetcher(svc)
	acc := autoPullAccount(t, svc, routeStore, true)

	var wg sync.WaitGroup
	for range 100 {
		wg.Add(1)
		go func() { defer wg.Done(); svc.AutoRefreshVendorAccountUsage(acc.ID) }()
	}
	wg.Wait()
	close(gate)
	svc.waitVendorAutoPulls()
	fake.onlyUsageCall(t)
}

func TestAutoRefreshDoesNotBlockTheCaller(t *testing.T) {
	svc, routeStore, fake := newDiscoveryTestService(t)
	fake.okUsage(usagePulled())
	gate := gateUsageFetcher(svc)
	acc := autoPullAccount(t, svc, routeStore, true)

	done := make(chan struct{})
	go func() { svc.AutoRefreshVendorAccountUsage(acc.ID); close(done) }()
	select {
	case <-done:
	case <-time.After(50 * time.Millisecond):
		t.Fatal("AutoRefreshVendorAccountUsage blocked on a slow vendor")
	}
	close(gate)
	svc.waitVendorAutoPulls()
}

func TestAutoRefreshFailedPullStillWaitsTheInterval(t *testing.T) {
	svc, routeStore, fake := newDiscoveryTestService(t)
	fake.failUsage(unknownUsage())
	acc := autoPullAccount(t, svc, routeStore, true)
	svc.AutoRefreshVendorAccountUsage(acc.ID)
	svc.waitVendorAutoPulls()
	svc.AutoRefreshVendorAccountUsage(acc.ID)
	svc.waitVendorAutoPulls()
	fake.onlyUsageCall(t)
	// After the interval the pull is retried.
	setUsageClock(svc, discoveryTestNow.Add(vendorUsageAutoPullInterval+time.Second))
	svc.AutoRefreshVendorAccountUsage(acc.ID)
	svc.waitVendorAutoPulls()
	if n := len(fake.usageRecorded()); n != 2 {
		t.Fatalf("usage calls = %d, want 2", n)
	}
}

func autoSpendUsage() vendorauth.OpenAISubscriptionUsage {
	u := usagePulled()
	u.SpendUnit, u.SpendUsed, u.SpendLimit = "credits", "42.5", "6000"
	u.SpendResetAt = usageAt(48)
	return u
}

func TestCreditReadingAppendedForASpendControlPull(t *testing.T) {
	svc, routeStore, fake := newDiscoveryTestService(t)
	u := autoSpendUsage()
	reset := time.Date(2026, 10, 31, 23, 59, 59, 999_000_000, time.FixedZone("x", 3600))
	u.SpendResetAt = &reset
	fake.okUsage(u)
	acc := autoPullAccount(t, svc, routeStore, true)
	svc.vendorUsagePulls.record(acc.ID, discoveryTestNow.Add(-time.Hour))
	svc.AutoRefreshVendorAccountUsage(acc.ID)
	svc.waitVendorAutoPulls()
	rows := creditReadings(t, routeStore, acc.ID)
	if len(rows) != 1 {
		t.Fatalf("readings = %+v, want 1", rows)
	}
	r := rows[0]
	if r.SpendUsed != 42.5 || r.SpendLimit != 6000 || !r.At.Equal(discoveryTestNow) {
		t.Fatalf("reading = %+v", r)
	}
	want := time.Date(2026, 10, 31, 22, 59, 59, 0, time.UTC)
	if r.SpendResetAt == nil || !r.SpendResetAt.Equal(want) || r.SpendResetAt.Location() != time.UTC {
		t.Fatalf("reset = %v, want %v normalised to whole seconds UTC", r.SpendResetAt, want)
	}
}

func TestCreditReadingNotAppendedWithoutSpendControl(t *testing.T) {
	svc, routeStore, fake := newDiscoveryTestService(t)
	fake.okUsage(usagePulled())
	acc := connectedSubscription(t, svc, routeStore, routing.VendorOpenAI, "")
	if _, res, err := svc.RefreshVendorAccountUsage(context.Background(), ownerToken(), acc.ID, 0); err != nil || res.Status != VendorUsageRefreshOK {
		t.Fatalf("refresh = %+v, %v", res, err)
	}
	if rows := creditReadings(t, routeStore, acc.ID); len(rows) != 0 {
		t.Fatalf("readings = %+v, want none", rows)
	}
}

func TestCreditReadingRepeatedTimestampIsHarmless(t *testing.T) {
	svc, routeStore, fake := newDiscoveryTestService(t)
	fake.okUsage(autoSpendUsage())
	acc := connectedSubscription(t, svc, routeStore, routing.VendorOpenAI, "")
	for range 2 { // same clock reading twice -> the second append is ErrConflict
		if _, res, err := svc.RefreshVendorAccountUsage(context.Background(), ownerToken(), acc.ID, 0); err != nil || res.Status != VendorUsageRefreshOK {
			t.Fatalf("refresh = %+v, %v (a repeated reading must not fail a pull)", res, err)
		}
	}
	if rows := creditReadings(t, routeStore, acc.ID); len(rows) != 1 {
		t.Fatalf("readings = %d, want 1", len(rows))
	}
}

func TestCreditReadingPrunesOldReadingsAtMostOncePerHour(t *testing.T) {
	svc, routeStore, _ := newDiscoveryTestService(t)
	acc := connectedSubscription(t, svc, routeStore, routing.VendorOpenAI, "")
	ctx := context.Background()
	old := discoveryTestNow.Add(-vendorCreditReadingRetention - time.Hour)
	if err := routeStore.AppendVendorCreditReading(ctx, routing.VendorCreditReading{AccountID: acc.ID, At: old, SpendUsed: 1, SpendLimit: 2}); err != nil {
		t.Fatal(err)
	}
	snap := routing.VendorAccountUsage{AccountID: acc.ID, SpendUsed: "1", SpendLimit: "2"}
	svc.recordCreditReading(ctx, snap)
	if rows := creditReadings(t, routeStore, acc.ID); len(rows) != 1 || !rows[0].At.Equal(discoveryTestNow) {
		t.Fatalf("readings = %+v, want only the fresh one", rows)
	}
	// A second old reading within the hour is not pruned (throttled).
	if err := routeStore.AppendVendorCreditReading(ctx, routing.VendorCreditReading{AccountID: acc.ID, At: old, SpendUsed: 1, SpendLimit: 2}); err != nil {
		t.Fatal(err)
	}
	setUsageClock(svc, discoveryTestNow.Add(30*time.Minute))
	svc.recordCreditReading(ctx, snap)
	if rows := creditReadings(t, routeStore, acc.ID); len(rows) != 3 {
		t.Fatalf("readings = %d, want 3 (no prune inside the hour)", len(rows))
	}
	setUsageClock(svc, discoveryTestNow.Add(61*time.Minute))
	svc.recordCreditReading(ctx, snap)
	if rows := creditReadings(t, routeStore, acc.ID); len(rows) != 3 {
		t.Fatalf("readings = %d, want 3 (old one pruned, new one added)", len(rows))
	}
}

func TestCreditReadingUnparsableAmountsAppendNothing(t *testing.T) {
	svc, routeStore, _ := newDiscoveryTestService(t)
	acc := connectedSubscription(t, svc, routeStore, routing.VendorOpenAI, "")
	svc.recordCreditReading(context.Background(), routing.VendorAccountUsage{AccountID: acc.ID, SpendUsed: "abc", SpendLimit: "6000"})
	if rows := creditReadings(t, routeStore, acc.ID); len(rows) != 0 {
		t.Fatalf("readings = %+v", rows)
	}
}

// autoPullRoutes counts account reads and fails the usage write on a dead context.
type autoPullRoutes struct {
	routing.Store
	accountReads atomic.Int32
}

func (c *autoPullRoutes) VendorAccountByID(ctx context.Context, id string) (routing.VendorAccount, error) {
	c.accountReads.Add(1)
	return c.Store.VendorAccountByID(ctx, id)
}

func (c *autoPullRoutes) UpsertVendorAccountUsage(ctx context.Context, u routing.VendorAccountUsage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.Store.UpsertVendorAccountUsage(ctx, u)
}

// blockingSettings holds every settings read until gate is closed.
type blockingSettings struct {
	SystemSettingsStore
	gate chan struct{}
}

func (b *blockingSettings) SystemSettings(ctx context.Context) (map[string]string, error) {
	<-b.gate
	return b.SystemSettingsStore.SystemSettings(ctx)
}

func TestAutoRefreshCallerDoesNoStoreReads(t *testing.T) {
	svc, routeStore, _ := newDiscoveryTestService(t)
	acc := autoPullAccount(t, svc, routeStore, false)
	counting := &autoPullRoutes{Store: svc.routes}
	svc.routes = counting
	gate := make(chan struct{})
	svc.settings = &blockingSettings{SystemSettingsStore: svc.settings, gate: gate}

	done := make(chan struct{})
	go func() { svc.AutoRefreshVendorAccountUsage(acc.ID); close(done) }()
	select {
	case <-done:
	case <-time.After(50 * time.Millisecond):
		close(gate)
		t.Fatal("the caller waited on a settings read")
	}
	if n := counting.accountReads.Load(); n != 0 {
		t.Fatalf("caller made %d account reads, want 0", n)
	}
	close(gate)
	svc.waitVendorAutoPulls()
}

func TestAutoRefreshSwitchOffCostsOneCheckPerInterval(t *testing.T) {
	svc, routeStore, fake := newDiscoveryTestService(t)
	acc := autoPullAccount(t, svc, routeStore, false)
	counting := &autoPullRoutes{Store: svc.routes}
	svc.routes = counting
	for range 3 {
		svc.AutoRefreshVendorAccountUsage(acc.ID)
		svc.waitVendorAutoPulls()
	}
	if n := counting.accountReads.Load(); n != 1 {
		t.Fatalf("account reads = %d, want 1 within the interval", n)
	}
	setUsageClock(svc, discoveryTestNow.Add(vendorUsageAutoPullInterval+time.Second))
	svc.AutoRefreshVendorAccountUsage(acc.ID)
	svc.waitVendorAutoPulls()
	if n := counting.accountReads.Load(); n != 2 {
		t.Fatalf("account reads = %d, want 2 after the interval", n)
	}
	fake.requireNoUsageCalls(t, "with the switch off")
}

func TestAutoRefreshForgetLetsTheNextRequestPull(t *testing.T) {
	svc, routeStore, fake := newDiscoveryTestService(t)
	fake.okUsage(usagePulled())
	acc := autoPullAccount(t, svc, routeStore, false)
	svc.AutoRefreshVendorAccountUsage(acc.ID)
	svc.waitVendorAutoPulls()
	if err := routeStore.SetVendorAccountAutoUsageRefresh(context.Background(), acc.ID, true); err != nil {
		t.Fatal(err)
	}
	svc.vendorAutoPulls.forget(acc.ID)
	svc.AutoRefreshVendorAccountUsage(acc.ID)
	svc.waitVendorAutoPulls()
	fake.onlyUsageCall(t)
}

func TestCreditReadingNotAppendedByAPullWithoutSpendAfterOneWith(t *testing.T) {
	svc, routeStore, fake := newDiscoveryTestService(t)
	fake.okUsage(autoSpendUsage())
	acc := connectedSubscription(t, svc, routeStore, routing.VendorOpenAI, "")
	ctx := context.Background()
	if _, res, err := svc.RefreshVendorAccountUsage(ctx, ownerToken(), acc.ID, 0); err != nil || res.Status != VendorUsageRefreshOK {
		t.Fatalf("refresh = %+v, %v", res, err)
	}
	fake.okUsage(usagePulled()) // no spend fields; the merge keeps the stored ones
	setUsageClock(svc, discoveryTestNow.Add(time.Minute))
	if _, res, err := svc.RefreshVendorAccountUsage(ctx, ownerToken(), acc.ID, 0); err != nil || res.Status != VendorUsageRefreshOK {
		t.Fatalf("refresh = %+v, %v", res, err)
	}
	if rows := creditReadings(t, routeStore, acc.ID); len(rows) != 1 {
		t.Fatalf("readings = %d, want 1 (the second pull carried no spend control)", len(rows))
	}
}

func TestPullStoresTheSnapshotAfterTheFetchContextEnded(t *testing.T) {
	svc, routeStore, fake := newDiscoveryTestService(t)
	fake.okUsage(usagePulled())
	acc := connectedSubscription(t, svc, routeStore, routing.VendorOpenAI, "")
	svc.routes = &autoPullRoutes{Store: svc.routes}
	ctx, cancel := context.WithCancel(context.Background())
	d := svc.vendorDiscovery.discoverers
	inner := d.OpenAIUsage
	d.OpenAIUsage = func(c context.Context, cl *http.Client, a, id string) (vendorauth.OpenAISubscriptionUsage, vendorauth.DiscoveryStatus) {
		u, st := inner(c, cl, a, id)
		cancel() // the fetch deadline expires right after the vendor answered
		return u, st
	}
	svc.vendorDiscovery.discoverers = d
	row, err := routeStore.VendorAccountByID(context.Background(), acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	status, _, err := svc.pullVendorAccountUsage(ctx, row)
	if err != nil || status != VendorUsageRefreshOK {
		t.Fatalf("pull = %q, %v, want ok", status, err)
	}
	if _, found := storedUsage(t, routeStore, acc.ID); !found {
		t.Fatal("the snapshot was lost to the expired fetch context")
	}
}
