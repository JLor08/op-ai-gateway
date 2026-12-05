// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"fmt"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// vendorSpendEnv is a Service with a usage recorder, a settable clock, the
// x-model override (8 $/M output tokens, so 125 000 output tokens cost 1 $)
// and two api-key accounts of spendOwner: spendAccA and spendAccB.
type vendorSpendEnv struct {
	t   *testing.T
	ctx context.Context
	svc *Service
	rec *usage.Recorder
	now time.Time
	// logs captures the failed-read log lines, keeping test output clean.
	logMu sync.Mutex
	logs  []string
}

const (
	spendOwner = "u_owner"
	spendAccA  = "acc_a"
	spendAccB  = "acc_b"
	spendAccS  = "acc_s"
	// spendOneUSD is the output tokens of x-model that cost 1 $.
	spendOneUSD = 125000
)

func newVendorSpendEnv(t *testing.T, usdPerEUR float64) *vendorSpendEnv {
	t.Helper()
	e := &vendorSpendEnv{t: t, ctx: context.Background(), rec: usage.NewRecorder(), now: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)}
	routes := routing.NewMemoryStore()
	for _, acc := range []struct{ id, auth string }{
		{spendAccA, routing.VendorAuthAPIKey}, {spendAccB, routing.VendorAuthAPIKey}, {spendAccS, routing.VendorAuthSubscription},
	} {
		if err := routes.CreateVendorAccount(e.ctx, routing.VendorAccount{
			ID: acc.id, OwnerUserID: spendOwner, Vendor: routing.VendorOpenAI, AuthType: acc.auth,
			Name: acc.id, Status: routing.VendorAccountStatusActive, CreatedAt: e.now, UpdatedAt: e.now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	e.svc = NewService(ServiceDeps{Routes: routes, SystemSettings: NewMemorySystemSettings(), Clock: func() time.Time { return e.now }})
	e.svc.usage = e.rec
	e.svc.vendorLimits.logf = func(format string, args ...any) {
		e.logMu.Lock()
		defer e.logMu.Unlock()
		e.logs = append(e.logs, fmt.Sprintf(format, args...))
	}
	req := UpdateSystemSettingsRequest{VendorModelPriceOverrides: priceOverridePtr(`{"x-model":{"input":2,"output":8}}`)}
	if usdPerEUR > 0 {
		req.CurrencyUsdPerEur = floatPtr(usdPerEUR)
	}
	if _, err := e.svc.UpdateSystemSettings(e.ctx, systemToken(), req); err != nil {
		t.Fatal(err)
	}
	return e
}

// row records a request on account by user (or service svc) costing usd
// dollars at created.
func (e *vendorSpendEnv) row(id, account, user, svc string, usd float64, created time.Time) {
	e.t.Helper()
	ev := usage.Event{
		ID: id, UserID: user, ServiceID: svc, AccountID: account, Model: "x-model", ProviderModel: "x-model",
		OutputTokens: int(usd * spendOneUSD), CreatedAt: created, VendorWindowPct: -1,
	}
	if err := e.rec.Record(ev); err != nil {
		e.t.Fatal(err)
	}
}

func (e *vendorSpendEnv) accountLimit(account string, scope routing.VendorCostLimitScope, amount float64, currency string) {
	e.t.Helper()
	if err := e.svc.routes.SetVendorAccountCostLimit(e.ctx, routing.VendorAccountCostLimit{
		AccountID: account, Scope: scope, Amount: amount, Currency: currency, Period: routing.LimitPeriodMonth, TolerancePct: 10,
	}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *vendorSpendEnv) budget(principalType, id string, amount float64, currency string) {
	e.t.Helper()
	if err := e.svc.routes.SetPrincipalLimits(e.ctx, principalType, id, routing.LimitConfig{
		VendorCostBudget: amount, VendorCostBudgetCurrency: currency, VendorCostBudgetPeriod: routing.LimitPeriodMonth, VendorCostTolerancePct: 10,
	}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *vendorSpendEnv) limits(principal auth.Token, account string) []VendorLimitReading {
	e.t.Helper()
	got, err := e.svc.VendorLimitsFor(e.ctx, principal, account)
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

func readingKinds(list []VendorLimitReading) []VendorLimitKind {
	out := make([]VendorLimitKind, 0, len(list))
	for _, r := range list {
		out = append(out, r.Kind)
	}
	return out
}

func sameKinds(got []VendorLimitReading, want ...VendorLimitKind) bool {
	kinds := readingKinds(got)
	if len(kinds) != len(want) {
		return false
	}
	for i := range want {
		if kinds[i] != want[i] {
			return false
		}
	}
	return true
}

func TestVendorLimitStatus(t *testing.T) {
	for _, tc := range []struct {
		spend, amount, tol float64
		want               VendorLimitStatus
	}{
		{99.99, 100, 10, VendorLimitOK},
		{100, 100, 10, VendorLimitWarning},
		{109.99, 100, 10, VendorLimitWarning},
		{110, 100, 10, VendorLimitBlocked},
		{500, 100, 10, VendorLimitBlocked},
		{99.99, 100, 0, VendorLimitOK},
		{100, 100, 0, VendorLimitBlocked},
		{0, 100, 10, VendorLimitOK},
		{1.1, 1, 10, VendorLimitBlocked},
		{200, 100, 100, VendorLimitBlocked},
		{199.99, 100, 100, VendorLimitWarning},
	} {
		if got := vendorLimitStatus(tc.spend, tc.amount, tc.tol); got != tc.want {
			t.Errorf("vendorLimitStatus(%v, %v, %v) = %q, want %q", tc.spend, tc.amount, tc.tol, got, tc.want)
		}
	}
}

// TestVendorLimitsForScopes: on an api-key account (cost = list price) the
// per-user limit counts only the caller's rows on the account, the total all
// rows on it, and the budget the caller's rows on every account.
func TestVendorLimitsForScopes(t *testing.T) {
	e := newVendorSpendEnv(t, 1.25)
	at := e.now.Add(-time.Hour)
	e.row("e1", spendAccA, "u1", "", 1, at) // 0.8 €
	e.row("e2", spendAccA, "u2", "", 2, at) // 1.6 €
	e.row("e3", spendAccB, "u1", "", 3, at) // 2.4 €
	e.accountLimit(spendAccA, routing.VendorCostLimitPerUser, 1, "EUR")
	e.accountLimit(spendAccA, routing.VendorCostLimitTotal, 2, "EUR")
	e.budget(routing.PrincipalTypeUser, "u1", 3, "EUR")

	got := e.limits(userPrincipal("u1"), spendAccA)
	if !sameKinds(got, VendorLimitBudget, VendorLimitPerUser, VendorLimitTotal) {
		t.Fatalf("kinds = %v, want budget, per_user, total", readingKinds(got))
	}
	reset := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	budget, perUser, total := got[0], got[1], got[2]
	if !near(budget.Spend, 3.2) || budget.Status != VendorLimitWarning || budget.AccountID != "" || budget.Amount != 3 {
		t.Errorf("budget = %+v, want 3.2 € of 3 € (warning) on no account", budget)
	}
	if !near(perUser.Spend, 0.8) || perUser.Status != VendorLimitOK || perUser.AccountID != spendAccA {
		t.Errorf("per_user = %+v, want 0.8 € (ok) on %s", perUser, spendAccA)
	}
	if !near(total.Spend, 2.4) || total.Status != VendorLimitBlocked || total.AccountID != spendAccA {
		t.Errorf("total = %+v, want 2.4 € (blocked) on %s", total, spendAccA)
	}
	for _, r := range got {
		if r.Currency != "EUR" || r.Period != routing.LimitPeriodMonth || !r.Reset.Equal(reset) || r.TolerancePct != 10 || r.Failed || r.ConversionMissing {
			t.Errorf("reading %+v: want EUR, month, reset %v, tolerance 10, not failed, conversion known", r, reset)
		}
	}

	// The other account carries no account limits: only the budget applies.
	if got := e.limits(userPrincipal("u1"), spendAccB); !sameKinds(got, VendorLimitBudget) {
		t.Errorf("kinds on %s = %v, want budget only", spendAccB, readingKinds(got))
	}
}

// TestVendorLimitsForOwnerExemptFromPerUser: the account owner gets the
// budget and the total, never the per-user limit.
func TestVendorLimitsForOwnerExemptFromPerUser(t *testing.T) {
	e := newVendorSpendEnv(t, 1.25)
	e.row("e1", spendAccA, spendOwner, "", 5, e.now.Add(-time.Hour))
	e.accountLimit(spendAccA, routing.VendorCostLimitPerUser, 1, "EUR")
	e.accountLimit(spendAccA, routing.VendorCostLimitTotal, 10, "EUR")
	e.budget(routing.PrincipalTypeUser, spendOwner, 10, "EUR")

	got := e.limits(userPrincipal(spendOwner), spendAccA)
	if !sameKinds(got, VendorLimitBudget, VendorLimitTotal) {
		t.Fatalf("owner kinds = %v, want budget, total", readingKinds(got))
	}
	if !near(got[1].Spend, 4) || got[1].Status != VendorLimitOK {
		t.Errorf("owner total = %+v, want 4 € ok", got[1])
	}
}

// TestVendorLimitsForServicePrincipal: a service token's rows count for its
// service (budget and per-user share) and not for any user.
func TestVendorLimitsForServicePrincipal(t *testing.T) {
	e := newVendorSpendEnv(t, 1.25)
	at := e.now.Add(-time.Hour)
	e.row("e1", spendAccA, "", "svc_1", 1, at) // 0.8 €
	e.row("e2", spendAccB, "", "svc_1", 2, at) // 1.6 €
	e.row("e3", spendAccA, "u1", "", 4, at)    // 3.2 €
	e.accountLimit(spendAccA, routing.VendorCostLimitPerUser, 10, "EUR")
	e.budget(routing.PrincipalTypeService, "svc_1", 10, "EUR")
	e.budget(routing.PrincipalTypeUser, "u1", 10, "EUR")

	got := e.limits(servicePrincipal("svc_1"), spendAccA)
	if !sameKinds(got, VendorLimitBudget, VendorLimitPerUser) {
		t.Fatalf("service kinds = %v, want budget, per_user", readingKinds(got))
	}
	if !near(got[0].Spend, 2.4) || !near(got[1].Spend, 0.8) {
		t.Errorf("service budget/per_user spend = %v/%v, want 2.4/0.8", got[0].Spend, got[1].Spend)
	}

	got = e.limits(userPrincipal("u1"), spendAccA)
	if !sameKinds(got, VendorLimitBudget, VendorLimitPerUser) {
		t.Fatalf("user kinds = %v, want budget, per_user", readingKinds(got))
	}
	if !near(got[0].Spend, 3.2) || !near(got[1].Spend, 3.2) {
		t.Errorf("user budget/per_user spend = %v/%v, want 3.2/3.2 (no service rows)", got[0].Spend, got[1].Spend)
	}
}

// TestVendorLimitsForCurrencyNoFactor: USD cost against a EUR limit counts 0
// without currency_usd_per_eur and flags the missing factor; a USD limit
// still counts it; with a factor the cost is converted.
func TestVendorLimitsForCurrencyNoFactor(t *testing.T) {
	e := newVendorSpendEnv(t, 0)
	e.row("e1", spendAccA, "u1", "", 1, e.now.Add(-time.Hour))
	e.accountLimit(spendAccA, routing.VendorCostLimitTotal, 1, "EUR")
	e.budget(routing.PrincipalTypeUser, "u1", 2, "USD")

	got := e.limits(userPrincipal("u1"), spendAccA)
	if !sameKinds(got, VendorLimitBudget, VendorLimitTotal) {
		t.Fatalf("kinds = %v", readingKinds(got))
	}
	if b := got[0]; !near(b.Spend, 1) || b.ConversionMissing || b.Currency != "USD" {
		t.Errorf("USD budget = %+v, want 1 $ without a conversion hint", b)
	}
	if tot := got[1]; tot.Spend != 0 || !tot.ConversionMissing || tot.Status != VendorLimitOK || tot.Failed {
		t.Errorf("EUR total without factor = %+v, want spend 0, conversion missing, ok", tot)
	}

	f := newVendorSpendEnv(t, 1.25)
	f.row("e1", spendAccA, "u1", "", 1, f.now.Add(-time.Hour))
	f.accountLimit(spendAccA, routing.VendorCostLimitTotal, 1, "EUR")
	f.budget(routing.PrincipalTypeUser, "u1", 2, "USD")
	got = f.limits(userPrincipal("u1"), spendAccA)
	if tot := got[1]; !near(tot.Spend, 1/1.25) || tot.ConversionMissing {
		t.Errorf("EUR total with factor = %+v, want %v", tot, 1/1.25)
	}
	if b := got[0]; !near(b.Spend, 1) || b.ConversionMissing {
		t.Errorf("USD budget with factor = %+v, want 1 $ (converted back)", b)
	}
}

// TestVendorLimitsForUnpricedCountsZero: a subscription row without a price
// (method none) counts 0, not its API-equivalent.
func TestVendorLimitsForUnpricedCountsZero(t *testing.T) {
	e := newVendorSpendEnv(t, 1.25)
	e.row("e1", spendAccS, "u1", "", 5, e.now.Add(-time.Hour))
	e.accountLimit(spendAccS, routing.VendorCostLimitTotal, 1, "EUR")

	got := e.limits(userPrincipal("u1"), spendAccS)
	if !sameKinds(got, VendorLimitTotal) {
		t.Fatalf("kinds = %v, want total", readingKinds(got))
	}
	if r := got[0]; r.Spend != 0 || r.Status != VendorLimitOK || r.Failed || r.ConversionMissing {
		t.Errorf("unpriced total = %+v, want spend 0 ok", r)
	}
}

// TestVendorLimitsForPeriodUTC: the period is the UTC calendar month; a row a
// second before its start does not count, a row at its start does.
func TestVendorLimitsForPeriodUTC(t *testing.T) {
	e := newVendorSpendEnv(t, 1.25)
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	e.row("e1", spendAccA, "u1", "", 1, start.Add(-time.Second))
	e.row("e2", spendAccA, "u1", "", 2, start)
	e.accountLimit(spendAccA, routing.VendorCostLimitTotal, 10, "EUR")

	got := e.limits(userPrincipal("u1"), spendAccA)
	if len(got) != 1 || !near(got[0].Spend, 1.6) {
		t.Fatalf("readings = %+v, want one total of 1.6 €", got)
	}
}

// vendorSpendUsage wraps a usage store: VendorTokenSums counts its calls and
// fails while err is set.
type vendorSpendUsage struct {
	usage.Store
	reads atomic.Int32
	err   error
}

func (u *vendorSpendUsage) VendorTokenSums(ctx context.Context, q usage.Query, groupBy string) ([]usage.VendorTokenBucket, error) {
	u.reads.Add(1)
	if u.err != nil {
		return nil, u.err
	}
	return u.Store.VendorTokenSums(ctx, q, groupBy)
}

// TestVendorLimitsForReadErrorFailsOpen: a failed spend read yields a Failed
// reading with status ok, and no error.
func TestVendorLimitsForReadErrorFailsOpen(t *testing.T) {
	e := newVendorSpendEnv(t, 1.25)
	e.row("e1", spendAccA, "u1", "", 5, e.now.Add(-time.Hour))
	e.accountLimit(spendAccA, routing.VendorCostLimitTotal, 1, "EUR")
	e.svc.usage = &vendorSpendUsage{Store: e.rec, err: errors.New("db down")}

	got := e.limits(userPrincipal("u1"), spendAccA)
	if len(got) != 1 || !got[0].Failed || got[0].Status != VendorLimitOK || got[0].Spend != 0 {
		t.Fatalf("readings = %+v, want one failed ok reading", got)
	}
	if len(e.logs) != 1 || !strings.Contains(e.logs[0], "vendor spend read failed") {
		t.Errorf("logs = %q, want one failed-read line", e.logs)
	}
}

// TestVendorLimitsForCached: a second call within 30 s reads no usage, a call
// after the TTL reads again; a failed read is not cached.
func TestVendorLimitsForCached(t *testing.T) {
	e := newVendorSpendEnv(t, 1.25)
	e.row("e1", spendAccA, "u1", "", 1, e.now.Add(-time.Hour))
	e.accountLimit(spendAccA, routing.VendorCostLimitTotal, 10, "EUR")
	counter := &vendorSpendUsage{Store: e.rec}
	e.svc.usage = counter

	first := e.limits(userPrincipal("u1"), spendAccA)
	reads := counter.reads.Load()
	if reads == 0 {
		t.Fatal("first call read no usage")
	}
	e.row("e2", spendAccA, "u1", "", 1, e.now.Add(-time.Minute))
	e.now = e.now.Add(29 * time.Second)
	second := e.limits(userPrincipal("u1"), spendAccA)
	if counter.reads.Load() != reads || !near(second[0].Spend, first[0].Spend) {
		t.Errorf("second call within 30 s read usage (%d reads, spend %v), want the cached %v", counter.reads.Load(), second[0].Spend, first[0].Spend)
	}
	e.now = e.now.Add(time.Second)
	third := e.limits(userPrincipal("u1"), spendAccA)
	if counter.reads.Load() == reads || !near(third[0].Spend, 1.6) {
		t.Errorf("call after 30 s = %v after %d reads, want a fresh 1.6 €", third[0].Spend, counter.reads.Load())
	}

	// A failed read is served for 3 s, then read again.
	e.now = e.now.Add(time.Minute)
	counter.err = errors.New("db down")
	if got := e.limits(userPrincipal("u1"), spendAccA); !got[0].Failed {
		t.Fatalf("reading = %+v, want failed", got[0])
	}
	counter.err = nil
	reads = counter.reads.Load()
	e.now = e.now.Add(2 * time.Second)
	if got := e.limits(userPrincipal("u1"), spendAccA); !got[0].Failed || counter.reads.Load() != reads {
		t.Errorf("reading 2 s after a failed read = %+v after %d reads, want the cached failure without a read", got[0], counter.reads.Load()-reads)
	}
	e.now = e.now.Add(time.Second)
	if got := e.limits(userPrincipal("u1"), spendAccA); got[0].Failed || !near(got[0].Spend, 1.6) {
		t.Errorf("reading 3 s after a failed read = %+v, want a fresh 1.6 €", got[0])
	}
}

// vendorLimitRoutes wraps a routing store: it counts the three limit
// configuration reads, and VendorAccountByID reports not found while missing
// is set.
type vendorLimitRoutes struct {
	routing.Store
	principalReads, accountReads, ownerReads atomic.Int32
	missing                                  bool
}

func (r *vendorLimitRoutes) PrincipalLimits(ctx context.Context, principalType, principalID string) (routing.LimitConfig, bool, error) {
	r.principalReads.Add(1)
	return r.Store.PrincipalLimits(ctx, principalType, principalID)
}

func (r *vendorLimitRoutes) VendorAccountCostLimits(ctx context.Context, accountID string) ([]routing.VendorAccountCostLimit, error) {
	r.accountReads.Add(1)
	return r.Store.VendorAccountCostLimits(ctx, accountID)
}

func (r *vendorLimitRoutes) VendorAccountByID(ctx context.Context, id string) (routing.VendorAccount, error) {
	r.ownerReads.Add(1)
	if r.missing {
		return routing.VendorAccount{}, store.ErrNotFound
	}
	return r.Store.VendorAccountByID(ctx, id)
}

func (r *vendorLimitRoutes) counts() [3]int32 {
	return [3]int32{r.principalReads.Load(), r.accountReads.Load(), r.ownerReads.Load()}
}

// TestVendorLimitsForCachesConfig: the principal's limits, the account's
// limits and the owner are read once per 30 s, and invalidateVendorLimitConfig
// makes the next call read them again.
func TestVendorLimitsForCachesConfig(t *testing.T) {
	e := newVendorSpendEnv(t, 1.25)
	e.row("e1", spendAccA, "u1", "", 1, e.now.Add(-time.Hour))
	e.accountLimit(spendAccA, routing.VendorCostLimitPerUser, 10, "EUR")
	e.budget(routing.PrincipalTypeUser, "u1", 10, "EUR")
	routes := &vendorLimitRoutes{Store: e.svc.routes}
	e.svc.routes = routes

	if got := e.limits(userPrincipal("u1"), spendAccA); !sameKinds(got, VendorLimitBudget, VendorLimitPerUser) {
		t.Fatalf("kinds = %v", readingKinds(got))
	}
	first := routes.counts()
	if first[0] != 1 || first[1] != 1 || first[2] == 0 {
		t.Fatalf("first call reads (principal, account, owner+pricing) = %v, want 1, 1, >0", first)
	}
	e.now = e.now.Add(29 * time.Second)
	e.limits(userPrincipal("u1"), spendAccA)
	if got := routes.counts(); got != first {
		t.Errorf("reads after a second call within 30 s = %v, want unchanged %v", got, first)
	}

	// A write invalidates: a new limit is seen at once.
	e.accountLimit(spendAccA, routing.VendorCostLimitTotal, 10, "EUR")
	e.svc.invalidateVendorLimitConfig(spendAccA, routing.PrincipalTypeUser, "u1")
	if got := e.limits(userPrincipal("u1"), spendAccA); !sameKinds(got, VendorLimitBudget, VendorLimitPerUser, VendorLimitTotal) {
		t.Fatalf("kinds after invalidate = %v, want the new total too", readingKinds(got))
	}
	if got := routes.counts(); got[0] != first[0]+1 || got[1] != first[1]+1 || got[2] <= first[2] {
		t.Errorf("reads after invalidate = %v, want principal, account and owner read again (from %v)", got, first)
	}
}

// TestVendorLimitsForNoPrincipal: a token with neither user nor service is
// subject to the account's total only, even with a per-user limit set.
func TestVendorLimitsForNoPrincipal(t *testing.T) {
	e := newVendorSpendEnv(t, 1.25)
	e.row("e1", spendAccA, "u1", "", 1, e.now.Add(-time.Hour))
	e.accountLimit(spendAccA, routing.VendorCostLimitPerUser, 1, "EUR")
	e.accountLimit(spendAccA, routing.VendorCostLimitTotal, 10, "EUR")
	for _, tok := range []auth.Token{{}, {Kind: "service"}} {
		got := e.limits(tok, spendAccA)
		if !sameKinds(got, VendorLimitTotal) || !near(got[0].Spend, 0.8) {
			t.Errorf("token %+v: readings = %+v, want the total (0.8 €) only", tok, got)
		}
	}
}

// TestVendorLimitsForDeletedAccountOwner: when the owner lookup finds no
// account, nobody is exempt from the per-user limit.
func TestVendorLimitsForDeletedAccountOwner(t *testing.T) {
	e := newVendorSpendEnv(t, 1.25)
	e.accountLimit(spendAccA, routing.VendorCostLimitPerUser, 1, "EUR")
	e.svc.routes = &vendorLimitRoutes{Store: e.svc.routes, missing: true}
	got := e.limits(userPrincipal(spendOwner), spendAccA)
	if !sameKinds(got, VendorLimitPerUser) {
		t.Fatalf("kinds = %v, want per_user (no owner to exempt)", readingKinds(got))
	}
}

// TestVendorLimitsForPeriods: day and week are UTC calendar periods (the week
// starts Monday); an unknown or empty period reads as month.
func TestVendorLimitsForPeriods(t *testing.T) {
	// now is Tuesday 2026-12-15 12:00 UTC.
	sunday := time.Date(2026, 12, 13, 23, 59, 59, 0, time.UTC)
	monday := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	tuesday := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		period, wantPeriod string
		spend              float64
		reset              time.Time
	}{
		{routing.LimitPeriodDay, routing.LimitPeriodDay, 3.2, time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)},
		{routing.LimitPeriodWeek, routing.LimitPeriodWeek, 4.8, time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)},
		{"fortnight", routing.LimitPeriodMonth, 5.6, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
		{"", routing.LimitPeriodMonth, 5.6, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
	} {
		e := newVendorSpendEnv(t, 1.25)
		e.row("e1", spendAccA, "u1", "", 1, sunday)  // 0.8 €
		e.row("e2", spendAccA, "u1", "", 2, monday)  // 1.6 €
		e.row("e3", spendAccA, "u1", "", 4, tuesday) // 3.2 €
		if err := e.svc.routes.SetVendorAccountCostLimit(e.ctx, routing.VendorAccountCostLimit{
			AccountID: spendAccA, Scope: routing.VendorCostLimitTotal, Amount: 100, Currency: "EUR", Period: tc.period, TolerancePct: 10,
		}); err != nil {
			t.Fatal(err)
		}
		got := e.limits(userPrincipal("u1"), spendAccA)
		if len(got) != 1 || got[0].Period != tc.wantPeriod || !near(got[0].Spend, tc.spend) || !got[0].Reset.Equal(tc.reset) {
			t.Errorf("period %q: readings = %+v, want %s, %v €, reset %v", tc.period, got, tc.wantPeriod, tc.spend, tc.reset)
		}
	}
}

func TestSpendIn(t *testing.T) {
	for _, tc := range []struct {
		name        string
		eur, usd    float64
		currency    string
		factor      float64
		want        float64
		wantMissing bool
	}{
		{"EUR cost, USD limit, factor", 2, 0, "USD", 1.25, 2.5, false},
		{"EUR cost, USD limit, no factor", 2, 0, "USD", 0, 0, true},
		{"mixed, USD limit, no factor", 2, 3, "USD", 0, 3, true},
		{"mixed, EUR limit, factor", 2, 2.5, "EUR", 1.25, 4, false},
		{"USD cost, EUR limit, no factor", 0, 1, "EUR", 0, 0, true},
		{"own currency only", 0, 1, "USD", 0, 1, false},
		{"nothing", 0, 0, "EUR", 0, 0, false},
	} {
		got, missing := spendIn(vendorCostSums{CostEUR: tc.eur, CostUSD: tc.usd}, tc.currency, tc.factor)
		if !near(got, tc.want) || missing != tc.wantMissing {
			t.Errorf("%s: spendIn = %v, %v; want %v, %v", tc.name, got, missing, tc.want, tc.wantMissing)
		}
	}
}

// joinAll returns a cache hook that counts callers waiting on a load and a
// channel closed once n of them do.
func joinAll(n int32) (func(string), <-chan struct{}) {
	var joined atomic.Int32
	all := make(chan struct{})
	return func(string) {
		if joined.Add(1) == n {
			close(all)
		}
	}, all
}

// TestSharedTTLCacheSharesOneLoad: concurrent misses of one key share one
// load, a failed one included, and the result is cached for its TTL.
func TestSharedTTLCacheSharesOneLoad(t *testing.T) {
	const callers = 8
	clock := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return clock }
	var c sharedTTLCache[vendorSpend]
	hook, all := joinAll(callers)
	c.joined = hook
	var loads atomic.Int32
	load := func(context.Context) (vendorSpend, time.Duration) {
		loads.Add(1)
		<-all // every caller waits on this load before it ends
		return vendorSpend{failed: true}, vendorLimitFailedTTL
	}
	var wg sync.WaitGroup
	results := make(chan vendorSpend, callers)
	for range callers {
		wg.Go(func() {
			v, err := c.get(context.Background(), "k", now, load)
			if err != nil {
				t.Error(err)
			}
			results <- v
		})
	}
	wg.Wait()
	close(results)
	for v := range results {
		if !v.failed {
			t.Errorf("result = %+v, want the shared failed load", v)
		}
	}
	if n := loads.Load(); n != 1 {
		t.Fatalf("loads = %d, want 1", n)
	}
	c.joined = nil
	again := func(context.Context) (vendorSpend, time.Duration) {
		loads.Add(1)
		return vendorSpend{amount: 1}, vendorLimitTTL
	}
	if v, _ := c.get(context.Background(), "k", now, again); !v.failed || loads.Load() != 1 {
		t.Errorf("get within the failed TTL = %+v after %d loads, want the cached failure", v, loads.Load())
	}
	clock = clock.Add(vendorLimitFailedTTL)
	if v, _ := c.get(context.Background(), "k", now, again); v.amount != 1 || loads.Load() != 2 {
		t.Errorf("get after the failed TTL = %+v after %d loads, want a fresh load", v, loads.Load())
	}
}

// TestSharedTTLCacheWaiterHonoursContext: a caller whose ctx ends returns at
// once with its error; the load runs on, detached, and caches for the next
// caller.
func TestSharedTTLCacheWaiterHonoursContext(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC) }
	var c sharedTTLCache[vendorSpend]
	started, release := make(chan struct{}), make(chan struct{})
	load := func(ctx context.Context) (vendorSpend, time.Duration) {
		close(started)
		<-release
		if ctx.Err() != nil {
			return vendorSpend{failed: true}, 0
		}
		return vendorSpend{amount: 2}, vendorLimitTTL
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := c.get(ctx, "k", now, load)
		done <- err
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a cancelled waiter did not return while the load was blocked")
	}
	// The load is detached from the cancelled caller: a new caller joins it
	// and is served its value.
	hook, joined := joinAll(1)
	c.joined = hook
	got := make(chan vendorSpend, 1)
	go func() {
		v, _ := c.get(context.Background(), "k", now, load)
		got <- v
	}()
	<-joined
	close(release)
	if v := <-got; v.amount != 2 {
		t.Errorf("value after the detached load = %+v, want 2", v)
	}
}

// TestSharedTTLCacheInvalidateDuringLoad: a load in flight when the key is
// invalidated does not publish, and the next caller loads afresh.
func TestSharedTTLCacheInvalidateDuringLoad(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC) }
	var c sharedTTLCache[int]
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan int, 1)
	go func() {
		v, _ := c.get(context.Background(), "k", now, func(context.Context) (int, time.Duration) {
			close(started)
			<-release
			return 1, time.Hour
		})
		done <- v
	}()
	<-started
	c.invalidate("k")
	close(release)
	if v := <-done; v != 1 {
		t.Fatalf("in-flight get = %d, want its own load's 1", v)
	}
	if v, _ := c.get(context.Background(), "k", now, func(context.Context) (int, time.Duration) { return 2, time.Hour }); v != 2 {
		t.Errorf("get after invalidate = %d, want a fresh 2 (the stale load must not have published)", v)
	}
}
