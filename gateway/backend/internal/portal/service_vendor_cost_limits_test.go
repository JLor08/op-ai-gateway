// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"testing"
	"time"
)

func TestSetUserLimitsVendorBudget(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	svc, userID := newUserLimitsTestService(t, now)
	svc.usage = usage.NewRecorder()
	ctx := t.Context()
	tol := 20.0

	got, err := svc.SetUserLimits(ctx, adminToken(), userID, LimitConfigDTO{
		VendorCostBudget: 50, VendorCostBudgetCurrency: "EUR", VendorCostBudgetPeriod: "week", VendorCostTolerancePct: &tol,
	})
	if err != nil {
		t.Fatalf("SetUserLimits: %v", err)
	}
	l := got.Limits
	if l.VendorCostBudget != 50 || l.VendorCostBudgetCurrency != "EUR" || l.VendorCostBudgetPeriod != "week" ||
		l.VendorCostTolerancePct == nil || *l.VendorCostTolerancePct != 20 {
		t.Fatalf("limits = %+v", l)
	}
	vc := got.Usage.VendorCost
	if vc == nil || vc.Kind != "budget" || vc.Amount == nil || *vc.Amount != 50 || vc.Spend == nil || *vc.Spend != 0 ||
		vc.Period != "week" || vc.Status != "ok" || vc.TolerancePct != 20 {
		t.Fatalf("usage.vendor_cost = %+v", vc)
	}
	// 2026-12-15 is a Tuesday: the UTC week resets the next Monday.
	if vc.Reset != "2026-12-21T00:00:00Z" {
		t.Errorf("reset = %q, want the next UTC Monday", vc.Reset)
	}

	// The round trip through a read, with the defaults for what a client leaves out.
	read, err := svc.UserLimits(ctx, userID)
	if err != nil || read.Limits.VendorCostBudget != 50 || read.Usage.VendorCost == nil {
		t.Fatalf("UserLimits = %+v, %v", read, err)
	}
	def, err := svc.SetUserLimits(ctx, adminToken(), userID, LimitConfigDTO{VendorCostBudget: 5, VendorCostBudgetCurrency: "USD"})
	if err != nil {
		t.Fatalf("defaults: %v", err)
	}
	if def.Limits.VendorCostBudgetPeriod != "month" || def.Limits.VendorCostTolerancePct == nil || *def.Limits.VendorCostTolerancePct != 10 {
		t.Errorf("defaults = %+v, want month and 10", def.Limits)
	}
	zero := 0.0
	if got, err := svc.SetUserLimits(ctx, adminToken(), userID, LimitConfigDTO{VendorCostBudget: 5, VendorCostBudgetCurrency: "USD", VendorCostTolerancePct: &zero}); err != nil ||
		got.Limits.VendorCostTolerancePct == nil || *got.Limits.VendorCostTolerancePct != 0 {
		t.Errorf("a tolerance of 0 must be kept: %+v, %v", got.Limits, err)
	}

	over, neg := 101.0, -1.0
	for name, bad := range map[string]LimitConfigDTO{
		"lower-case currency": {VendorCostBudget: 5, VendorCostBudgetCurrency: "eur"},
		"no currency":         {VendorCostBudget: 5},
		"tolerance 101":       {VendorCostBudget: 5, VendorCostBudgetCurrency: "EUR", VendorCostTolerancePct: &over},
		"tolerance -1":        {VendorCostBudget: 5, VendorCostBudgetCurrency: "EUR", VendorCostTolerancePct: &neg},
		"period hour":         {VendorCostBudget: 5, VendorCostBudgetCurrency: "EUR", VendorCostBudgetPeriod: "hour"},
		"negative amount":     {VendorCostBudget: -5, VendorCostBudgetCurrency: "EUR"},
		"currency alone":      {VendorCostBudgetCurrency: "EUR"},
	} {
		if _, err := svc.SetUserLimits(ctx, adminToken(), userID, bad); !errors.Is(err, ErrVendorLimitInvalid) {
			t.Errorf("%s: err = %v, want ErrVendorLimitInvalid", name, err)
		}
	}
	// A refused write changed nothing.
	if read, _ := svc.UserLimits(ctx, userID); read.Limits.VendorCostBudget != 5 {
		t.Errorf("a refused write moved the budget: %+v", read.Limits)
	}

	// All off clears it, and the reading goes with it.
	cleared, err := svc.SetUserLimits(ctx, adminToken(), userID, LimitConfigDTO{})
	if err != nil || cleared.Limits.VendorCostBudget != 0 || cleared.Limits.VendorCostTolerancePct != nil || cleared.Usage.VendorCost != nil {
		t.Errorf("cleared = %+v, %v", cleared, err)
	}
}

// A write must reach the enforcement cache at once, not after its 30 s.
func TestSetUserLimitsVendorBudgetInvalidatesTheConfigCache(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	svc, userID := newUserLimitsTestService(t, now)
	svc.usage = usage.NewRecorder()
	ctx := t.Context()
	tok := auth.Token{UserID: userID, Scopes: []string{"gateway:use"}}

	if got, err := svc.VendorLimitsFor(ctx, tok, ""); err != nil || len(got) != 0 {
		t.Fatalf("before: %v, %v", got, err)
	}
	if _, err := svc.SetUserLimits(ctx, adminToken(), userID, LimitConfigDTO{VendorCostBudget: 5, VendorCostBudgetCurrency: "EUR"}); err != nil {
		t.Fatal(err)
	}
	if got, err := svc.VendorLimitsFor(ctx, tok, ""); err != nil || len(got) != 1 || got[0].Kind != VendorLimitBudget {
		t.Fatalf("after set: %v, %v (a stale cache?)", got, err)
	}
	if _, err := svc.SetUserLimits(ctx, adminToken(), userID, LimitConfigDTO{}); err != nil {
		t.Fatal(err)
	}
	if got, err := svc.VendorLimitsFor(ctx, tok, ""); err != nil || len(got) != 0 {
		t.Fatalf("after clear: %v, %v (a stale cache?)", got, err)
	}
}

func TestServiceVendorBudgetRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	svc, _, _, _ := newServiceAccountsTestService(t, now)
	svc.usage = usage.NewRecorder()
	ctx := t.Context()
	dto, err := svc.CreateService(ctx, svcAdminToken(), CreateServiceRequest{
		AdminGroupIDs: []string{testServiceAdminGroupID}, Name: "vendor-budget-svc", Limits: &LimitConfigDTO{VendorCostBudget: 7, VendorCostBudgetCurrency: "USD"},
	})
	if err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	if dto.Limits.VendorCostBudget != 7 || dto.LimitsUsage.VendorCost == nil || dto.LimitsUsage.VendorCost.Currency != "USD" {
		t.Fatalf("service = limits %+v usage %+v", dto.Limits, dto.LimitsUsage)
	}
	if _, err := svc.CreateService(ctx, svcAdminToken(), CreateServiceRequest{
		AdminGroupIDs: []string{testServiceAdminGroupID}, Name: "bad-vendor-budget-svc", Limits: &LimitConfigDTO{VendorCostBudget: 7, VendorCostBudgetCurrency: "EUR", VendorCostBudgetPeriod: "hour"},
	}); !errors.Is(err, ErrVendorLimitInvalid) {
		t.Errorf("hour period err = %v, want ErrVendorLimitInvalid", err)
	}
}

// vendorLimitsEnv is the spend fixture over the share-gate fixture: the
// account `shared` (owner usr_va_owner, usage rows by owner, member and a
// service), the CM usr_cm and the stranger.
type vendorLimitsEnv struct {
	*vendorMemberEnv
	rec  *usage.Recorder
	acc  routing.VendorAccount
	cm   auth.Token
	user auth.Token
}

func newVendorLimitsEnv(t *testing.T) *vendorLimitsEnv {
	t.Helper()
	e := &vendorLimitsEnv{vendorMemberEnv: newVendorMemberEnv(t), rec: usage.NewRecorder()}
	e.svc.usage = e.rec
	e.acc = e.accounts[routing.VendorShareLevelShared]
	e.link(e.acc.ID)
	e.cm = token("usr_cm", "admin")
	e.user = e.member
	req := UpdateSystemSettingsRequest{VendorModelPriceOverrides: priceOverridePtr(`{"x-model":{"input":2,"output":8}}`)}
	if _, err := e.svc.UpdateSystemSettings(e.ctx, systemToken(), req); err != nil {
		t.Fatal(err)
	}
	return e
}

// row records a request costing usd dollars (output tokens of x-model at 8 $/M).
func (e *vendorLimitsEnv) row(id, user, svc string, usd float64, at time.Time) {
	e.t.Helper()
	ev := usage.Event{
		ID: id, UserID: user, ServiceID: svc, AccountID: e.acc.ID, Model: "x-model", ProviderModel: "x-model",
		OutputTokens: int(usd * spendOneUSD), CreatedAt: at, VendorWindowPct: -1,
	}
	if err := e.rec.Record(ev); err != nil {
		e.t.Fatal(err)
	}
}

func f64(v float64) *float64 { return &v }

func TestVendorAccountLimitsOwnerSetAndRead(t *testing.T) {
	e := newVendorLimitsEnv(t)
	owner := token(vendorAuthzOwnerID)

	empty, err := e.svc.VendorAccountLimits(e.ctx, owner, e.acc.ID)
	if err != nil || empty.PerUser != nil || empty.Total != nil || empty.TotalReading != nil || empty.Users == nil || len(empty.Users) != 0 {
		t.Fatalf("empty = %+v, %v", empty, err)
	}

	e.row("r1", vendorAuthzOwnerID, "", 3, e.now.Add(-time.Hour))
	e.row("r2", vendorMemberID, "", 2, e.now.Add(-time.Hour))
	got, err := e.svc.SetVendorAccountLimits(e.ctx, owner, e.acc.ID, VendorAccountLimitsInput{
		PerUser: &VendorCostLimitDTO{Amount: 2, Currency: "USD", Period: "month"},
		Total:   &VendorCostLimitDTO{Amount: 10, Currency: "USD", TolerancePct: f64(0)},
	})
	if err != nil {
		t.Fatalf("PUT: %v", err)
	}
	if got.PerUser == nil || got.PerUser.TolerancePct == nil || *got.PerUser.TolerancePct != 10 || got.PerUser.Period != "month" {
		t.Errorf("per_user = %+v, want defaults filled", got.PerUser)
	}
	if got.Total == nil || got.Total.Period != "month" || *got.Total.TolerancePct != 0 {
		t.Errorf("total = %+v", got.Total)
	}
	tr := got.TotalReading
	if tr == nil || tr.Kind != "total" || tr.Spend == nil || *tr.Spend != 5 || tr.Amount == nil || *tr.Amount != 10 || tr.AccountID != e.acc.ID {
		t.Errorf("total_reading = %+v, want 5 of 10", tr)
	}
	// The owner is exempt and not listed; the member at 2 of 2 is in the band.
	if len(got.Users) != 1 || got.Users[0].Key != vendorMemberID || got.Users[0].Kind != "user" ||
		got.Users[0].Spend != 2 || got.Users[0].Status != "warning" || got.Users[0].Currency != "USD" {
		t.Fatalf("users = %+v", got.Users)
	}

	// The write reached the enforcement read at once.
	read, err := e.svc.VendorLimitsFor(e.ctx, e.member, e.acc.ID)
	if err != nil || len(read) != 2 || read[0].Kind != VendorLimitPerUser || read[1].Kind != VendorLimitTotal {
		t.Fatalf("VendorLimitsFor = %+v, %v", read, err)
	}

	// A null scope deletes it, and so does an absent one.
	got, err = e.svc.SetVendorAccountLimits(e.ctx, owner, e.acc.ID, VendorAccountLimitsInput{Total: &VendorCostLimitDTO{Amount: 10, Currency: "EUR"}})
	if err != nil || got.PerUser != nil || got.Total == nil || got.Total.Currency != "EUR" || len(got.Users) != 0 {
		t.Fatalf("after dropping per_user = %+v, %v", got, err)
	}
	read, err = e.svc.VendorLimitsFor(e.ctx, e.member, e.acc.ID)
	if err != nil || len(read) != 1 || read[0].Kind != VendorLimitTotal {
		t.Fatalf("VendorLimitsFor after delete = %+v, %v (a stale cache?)", read, err)
	}
	if got, err = e.svc.SetVendorAccountLimits(e.ctx, owner, e.acc.ID, VendorAccountLimitsInput{}); err != nil || got.Total != nil {
		t.Fatalf("clear = %+v, %v", got, err)
	}

	// An invalid scope refuses the whole write, the valid one included.
	_, err = e.svc.SetVendorAccountLimits(e.ctx, owner, e.acc.ID, VendorAccountLimitsInput{
		PerUser: &VendorCostLimitDTO{Amount: 1, Currency: "USD"}, Total: &VendorCostLimitDTO{Amount: 1, Currency: "usd"},
	})
	if !errors.Is(err, ErrVendorLimitInvalid) {
		t.Fatalf("err = %v, want ErrVendorLimitInvalid", err)
	}
	if rows, _ := e.routes.VendorAccountCostLimits(e.ctx, e.acc.ID); len(rows) != 0 {
		t.Errorf("a refused PUT stored %+v", rows)
	}
	for name, bad := range map[string]VendorCostLimitDTO{
		"zero amount": {Amount: 0, Currency: "EUR"},
		"hour":        {Amount: 1, Currency: "EUR", Period: "hour"},
		"tolerance":   {Amount: 1, Currency: "EUR", TolerancePct: f64(101)},
	} {
		if _, err := e.svc.SetVendorAccountLimits(e.ctx, owner, e.acc.ID, VendorAccountLimitsInput{Total: &bad}); !errors.Is(err, ErrVendorLimitInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestVendorAccountLimitsCoManagerShared(t *testing.T) {
	e := newVendorLimitsEnv(t)
	in := VendorAccountLimitsInput{Total: &VendorCostLimitDTO{Amount: 10, Currency: "EUR"}}

	if _, err := e.svc.SetVendorAccountLimits(e.ctx, e.cm, e.acc.ID, in); err != nil {
		t.Errorf("cm PUT: %v", err)
	}
	if _, err := e.svc.VendorAccountLimits(e.ctx, e.cm, e.acc.ID); err != nil {
		t.Errorf("cm GET: %v", err)
	}
	for name, c := range map[string]struct {
		tok  auth.Token
		want authzOutcome
	}{
		"member":   {e.member, authzForbidden},
		"stranger": {token("usr_stranger"), authzNotFound},
	} {
		_, err := e.svc.VendorAccountLimits(e.ctx, c.tok, e.acc.ID)
		requireAuthzOutcome(t, name+" GET", err, c.want)
		_, err = e.svc.SetVendorAccountLimits(e.ctx, c.tok, e.acc.ID, in)
		requireAuthzOutcome(t, name+" PUT", err, c.want)
	}
	// An unknown account is a 404 too.
	_, err := e.svc.VendorAccountLimits(e.ctx, e.cm, "no-such-account")
	requireAuthzOutcome(t, "unknown account", err, authzNotFound)
	// The refused writes left only the CM's limit behind.
	if rows, _ := e.routes.VendorAccountCostLimits(e.ctx, e.acc.ID); len(rows) != 1 {
		t.Errorf("limits = %+v, want the CM's one", rows)
	}
}

// A user row is exactly what the enforcement reads for that user: the same
// UTC period, not the cost report's local days.
func TestVendorAccountLimitsUserRowsUTC(t *testing.T) {
	e := newVendorLimitsEnv(t)
	owner := token(vendorAuthzOwnerID)
	// Mid-month "now" is 2026-08-08 12:00 UTC. The second row is 23:30 UTC on
	// July 31 (already August 1 at UTC+1), the third on August 1 00:30 UTC.
	e.row("old", vendorMemberID, "", 9, time.Date(2026, 7, 31, 23, 30, 0, 0, time.UTC))
	e.row("new1", vendorMemberID, "", 1.5, time.Date(2026, 8, 1, 0, 30, 0, 0, time.UTC))
	e.row("new2", vendorMemberID, "", 0.5, e.now.Add(-time.Hour))
	e.row("svc", "", "svc_x", 4, e.now.Add(-time.Hour))
	e.row("own", vendorAuthzOwnerID, "", 20, e.now.Add(-time.Hour))

	got, err := e.svc.SetVendorAccountLimits(e.ctx, owner, e.acc.ID, VendorAccountLimitsInput{
		PerUser: &VendorCostLimitDTO{Amount: 100, Currency: "USD", Period: "month"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]VendorUserLimitRowDTO{}
	for _, r := range got.Users {
		rows[r.Key] = r
	}
	if len(rows) != 2 {
		t.Fatalf("users = %+v, want the member and the service, not the owner", got.Users)
	}
	if rows["svc_x"].Kind != "service" || rows["svc_x"].Spend != 4 {
		t.Errorf("service row = %+v", rows["svc_x"])
	}
	if got.Users[0].Key != "svc_x" {
		t.Errorf("rows must be largest first: %+v", got.Users)
	}
	enforced, err := e.svc.VendorLimitsFor(e.ctx, e.member, e.acc.ID)
	if err != nil || len(enforced) != 1 {
		t.Fatalf("VendorLimitsFor = %+v, %v", enforced, err)
	}
	if m := rows[vendorMemberID]; m.Spend != enforced[0].Spend || m.Spend != 2 {
		t.Errorf("member row = %+v, enforced spend %v, want both 2 (the July row is outside the UTC month)", m, enforced[0].Spend)
	}
	if m := rows[vendorMemberID]; m.Label == "" || m.Deleted {
		t.Errorf("member label = %+v", m)
	}
}

func TestMyVendorLimitsHidesTotalFiguresWithoutShareUsage(t *testing.T) {
	e := newVendorLimitsEnv(t)
	e.row("m1", vendorMemberID, "", 1, e.now.Add(-time.Hour))
	e.row("o1", vendorAuthzOwnerID, "", 6, e.now.Add(-time.Hour))
	e.accountLimit(e.acc.ID, routing.VendorCostLimitPerUser, 4, "USD")
	e.accountLimit(e.acc.ID, routing.VendorCostLimitTotal, 10, "USD")
	// A new account shares its usage by default: the owner turns that off.
	if _, err := e.svc.SetVendorAccountShareUsage(e.ctx, token(vendorAuthzOwnerID), e.acc.ID, SetVendorAccountShareUsageRequest{Enabled: boolPtr(false)}); err != nil {
		t.Fatalf("share usage off: %v", err)
	}

	byKind := func(list []VendorLimitReadingDTO) map[string]VendorLimitReadingDTO {
		out := map[string]VendorLimitReadingDTO{}
		for _, r := range list {
			out[r.Kind] = r
		}
		return out
	}
	got, err := e.svc.MyVendorLimits(e.ctx, e.member)
	if err != nil {
		t.Fatal(err)
	}
	m := byKind(got)
	if len(got) != 2 {
		t.Fatalf("readings = %+v, want per_user and total", got)
	}
	pu := m["per_user"]
	if pu.Spend == nil || *pu.Spend != 1 || pu.Amount == nil || *pu.Amount != 4 || pu.AccountID != e.acc.ID || pu.Status != "ok" {
		t.Errorf("per_user = %+v, want the member's own 1 of 4", pu)
	}
	tot := m["total"]
	if tot.Spend != nil || tot.Amount != nil || tot.Status != "ok" || tot.Reset == "" || tot.AccountID != e.acc.ID {
		t.Errorf("total = %+v, want status and reset only", tot)
	}

	// The owner's opt-in shows the figures to members.
	if _, err := e.svc.SetVendorAccountShareUsage(e.ctx, token(vendorAuthzOwnerID), e.acc.ID, SetVendorAccountShareUsageRequest{Enabled: boolPtr(true)}); err != nil {
		t.Fatalf("share usage: %v", err)
	}
	got, err = e.svc.MyVendorLimits(e.ctx, e.member)
	if err != nil {
		t.Fatal(err)
	}
	tot = byKind(got)["total"]
	if tot.Spend == nil || *tot.Spend != 7 || tot.Amount == nil || *tot.Amount != 10 {
		t.Errorf("total with share_usage = %+v, want 7 of 10", tot)
	}
}

func TestMyVendorLimitsOwnerSeesTotalFigures(t *testing.T) {
	e := newVendorLimitsEnv(t)
	e.row("m1", vendorMemberID, "", 1, e.now.Add(-time.Hour))
	e.row("o1", vendorAuthzOwnerID, "", 6, e.now.Add(-time.Hour))
	e.accountLimit(e.acc.ID, routing.VendorCostLimitPerUser, 4, "USD")
	e.accountLimit(e.acc.ID, routing.VendorCostLimitTotal, 10, "USD")
	if err := e.routes.SetPrincipalLimits(e.ctx, routing.PrincipalTypeUser, vendorAuthzOwnerID, routing.LimitConfig{
		VendorCostBudget: 100, VendorCostBudgetCurrency: "EUR", VendorCostBudgetPeriod: "day", VendorCostTolerancePct: 5,
	}); err != nil {
		t.Fatal(err)
	}

	got, err := e.svc.MyVendorLimits(e.ctx, token(vendorAuthzOwnerID))
	if err != nil {
		t.Fatal(err)
	}
	// The budget first, then the account's total; the owner is exempt from per_user.
	if len(got) != 2 || got[0].Kind != "budget" || got[1].Kind != "total" {
		t.Fatalf("readings = %+v", got)
	}
	if b := got[0]; b.Spend == nil || b.Amount == nil || *b.Amount != 100 || b.Period != "day" || b.TolerancePct != 5 {
		t.Errorf("budget = %+v", b)
	}
	if tot := got[1]; tot.Spend == nil || *tot.Spend != 7 || tot.Amount == nil || *tot.Amount != 10 {
		t.Errorf("total = %+v, want the owner to see 7 of 10", tot)
	}

	// A co-manager reaches the figures through the operate gate.
	got, err = e.svc.MyVendorLimits(e.ctx, e.cm)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range got {
		if r.Kind == "total" && (r.Spend == nil || r.Amount == nil) {
			t.Errorf("co-manager total = %+v, want figures", r)
		}
	}

	// Nothing set: an empty, non-nil list.
	none, err := e.svc.MyVendorLimits(e.ctx, token("usr_stranger"))
	if err != nil || none == nil || len(none) != 0 {
		t.Errorf("stranger = %v, %v, want an empty list", none, err)
	}
}

func (e *vendorLimitsEnv) accountLimit(account string, scope routing.VendorCostLimitScope, amount float64, currency string) {
	e.t.Helper()
	if err := e.routes.SetVendorAccountCostLimit(e.ctx, routing.VendorAccountCostLimit{
		AccountID: account, Scope: scope, Amount: amount, Currency: currency, Period: routing.LimitPeriodMonth, TolerancePct: 10,
	}); err != nil {
		e.t.Fatal(err)
	}
}

// A per-user cap in EUR over USD cost with no currency factor counts that cost
// 0, as the enforcement does, and says so: each affected row and the per-user
// scope carry conversion_missing, so the owner sees why the cap never fires.
func TestVendorAccountLimitsUserRowsConversionMissing(t *testing.T) {
	e := newVendorLimitsEnv(t)
	owner := token(vendorAuthzOwnerID)
	e.row("m1", vendorMemberID, "", 3, e.now.Add(-time.Hour))

	got, err := e.svc.SetVendorAccountLimits(e.ctx, owner, e.acc.ID, VendorAccountLimitsInput{
		PerUser: &VendorCostLimitDTO{Amount: 1, Currency: "EUR"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Users) != 1 || got.Users[0].Spend != 0 || got.Users[0].Status != "ok" || !got.Users[0].ConversionMissing {
		t.Fatalf("users = %+v, want the member at 0 with conversion_missing", got.Users)
	}
	if !got.PerUserConversionMissing {
		t.Errorf("per_user_conversion_missing = false, want true")
	}
	enforced, err := e.svc.VendorLimitsFor(e.ctx, e.member, e.acc.ID)
	if err != nil || len(enforced) != 1 || !enforced[0].ConversionMissing || enforced[0].Spend != 0 {
		t.Fatalf("VendorLimitsFor = %+v, %v, want the same 0 with ConversionMissing", enforced, err)
	}

	// The cap in the cost's own currency needs no factor: no flag anywhere.
	got, err = e.svc.SetVendorAccountLimits(e.ctx, owner, e.acc.ID, VendorAccountLimitsInput{
		PerUser: &VendorCostLimitDTO{Amount: 1, Currency: "USD"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Users) != 1 || got.Users[0].Spend != 3 || got.Users[0].ConversionMissing || got.PerUserConversionMissing {
		t.Fatalf("USD cap = %+v, want 3 $ and no conversion flag", got)
	}
}

// A spend that could not be read reaches the DTO as failed, without a spend:
// the fail-open "ok" status must not be shown as a statement about the spend.
func TestVendorLimitReadingsCarryFailed(t *testing.T) {
	e := newVendorLimitsEnv(t)
	e.svc.vendorLimits.logf = func(string, ...any) {}
	e.row("m1", vendorMemberID, "", 30, e.now.Add(-time.Hour))
	e.accountLimit(e.acc.ID, routing.VendorCostLimitTotal, 10, "USD")
	e.svc.usage = &vendorSpendUsage{Store: e.rec, err: errors.New("db down")}

	view, err := e.svc.VendorAccountLimits(e.ctx, token(vendorAuthzOwnerID), e.acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if tr := view.TotalReading; tr == nil || !tr.Failed || tr.Spend != nil || tr.Amount == nil || *tr.Amount != 10 {
		t.Fatalf("total_reading = %+v, want failed with the amount and no spend", tr)
	}
	mine, err := e.svc.MyVendorLimits(e.ctx, e.member)
	if err != nil || len(mine) != 1 || !mine[0].Failed || mine[0].Spend != nil {
		t.Fatalf("MyVendorLimits = %+v, %v, want one failed reading", mine, err)
	}

	// A reading that was read carries no failed flag.
	read := vendorReadingDTO(VendorLimitReading{Kind: VendorLimitTotal, Spend: 3, Amount: 10, Status: VendorLimitOK}, true)
	if read.Failed || read.Spend == nil {
		t.Errorf("read reading = %+v", read)
	}
}
