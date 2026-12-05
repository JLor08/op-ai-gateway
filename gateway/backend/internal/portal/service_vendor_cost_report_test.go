// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"strings"
	"testing"
	"time"
)

// decemberQuery is a report over December 2026 (UTC) by period.
func decemberQuery(period, by string) VendorCostQuery {
	return VendorCostQuery{
		Period: period, By: by,
		From: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC),
	}
}

// costEnv is the vendor member fixture with a usage recorder, the x-model
// override (2 $/M input, 8 $/M output) and acc, an api-key account of the
// owner that the co-manager reaches and the member only uses.
type costEnv struct {
	*vendorMemberEnv
	acc routing.VendorAccount
	rec *usage.Recorder
}

func newCostEnv(t *testing.T) *costEnv {
	t.Helper()
	e := &costEnv{vendorMemberEnv: newVendorMemberEnv(t), rec: usage.NewRecorder()}
	e.acc = e.accounts[routing.VendorShareLevelShared]
	e.link(e.acc.ID)
	e.svc.usage = e.rec
	if _, err := e.svc.UpdateSystemSettings(e.ctx, systemToken(), UpdateSystemSettingsRequest{
		VendorModelPriceOverrides: priceOverridePtr(`{"x-model":{"input":2,"output":8}}`),
	}); err != nil {
		t.Fatal(err)
	}
	return e
}

// row records a request of acc by user (service svc when set) of out output
// tokens of x-model at created.
func (e *costEnv) row(id, user, svc string, out int, created time.Time) {
	e.t.Helper()
	ev := usage.Event{
		ID: id, UserID: user, ServiceID: svc, AccountID: e.acc.ID, Model: "x-model", ProviderModel: "x-model",
		OutputTokens: out, InputTokens: 10, CreatedAt: created, VendorWindowPct: -1,
	}
	if err := e.rec.Record(ev); err != nil {
		e.t.Fatal(err)
	}
}

func breakdownByKey(t *testing.T, list []VendorCostBreakdownDTO) map[string]VendorCostBreakdownDTO {
	t.Helper()
	out := map[string]VendorCostBreakdownDTO{}
	for _, b := range list {
		if _, dup := out[b.Kind+":"+b.Key]; dup {
			t.Fatalf("duplicate breakdown entry %s:%s", b.Kind, b.Key)
		}
		out[b.Kind+":"+b.Key] = b
	}
	return out
}

// TestVendorAccountCostsByUser: the owner's by-user breakdown carries one
// entry per user with that user's totals on the account, the rows cover every
// user's requests, and rows of other accounts never count.
func TestVendorAccountCostsByUser(t *testing.T) {
	e := newCostEnv(t)
	e.row("a1", vendorAuthzOwnerID, "", 1000, time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC))
	e.row("a2", vendorAuthzOwnerID, "", 2000, time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC))
	e.row("b1", vendorMemberID, "", 500, time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC))
	other := usage.Event{ID: "o1", UserID: vendorMemberID, AccountID: "acc_other", Model: "x-model", ProviderModel: "x-model", OutputTokens: 99999, CreatedAt: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	if err := e.rec.Record(other); err != nil {
		t.Fatal(err)
	}

	dto, err := e.svc.VendorAccountCosts(e.ctx, token(vendorAuthzOwnerID), e.acc.ID, decemberQuery("day", "user"))
	if err != nil {
		t.Fatalf("owner report: %v", err)
	}
	usd := func(out int) float64 { return float64(out)*8e-6 + 10*2e-6 }
	if len(dto.Breakdown) != 2 {
		t.Fatalf("breakdown = %+v, want two users", dto.Breakdown)
	}
	by := breakdownByKey(t, dto.Breakdown)
	owner, member := by["user:"+vendorAuthzOwnerID], by["user:"+vendorMemberID]
	if owner.Label != vendorAuthzOwnerID || owner.Requests != 2 || owner.OutputTokens != 3000 || owner.InputTokens != 20 ||
		!near(owner.APIEquivUSD, usd(1000)+usd(2000)) || !near(owner.Cost, usd(1000)+usd(2000)) || owner.CostUnit != "USD" || owner.Estimated {
		t.Errorf("owner entry = %+v", owner)
	}
	if member.Label != vendorMemberID || member.Requests != 1 || member.OutputTokens != 500 || !near(member.APIEquivUSD, usd(500)) {
		t.Errorf("member entry = %+v", member)
	}
	if len(dto.Rows) != 2 || dto.Rows[0].PeriodStart != "2026-12-02" || dto.Rows[1].PeriodStart != "2026-12-03" ||
		dto.Rows[0].Requests != 1 || dto.Rows[1].Requests != 2 || !near(dto.Rows[1].APIEquivUSD, usd(2000)+usd(500)) {
		t.Errorf("rows = %+v", dto.Rows)
	}
	if dto.Subscription != nil || dto.Windows != nil || dto.Credits != nil {
		t.Errorf("an api-key account got subscription figures: %+v", dto)
	}
	// Totals only: no request ids or timestamps of other users on the wire.
	raw, _ := json.Marshal(dto)
	for _, leak := range []string{`"b1"`, `"a1"`, "T10:00", "T11:00", "created_at"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("the report carries %s: %s", leak, raw)
		}
	}
}

// TestVendorAccountCostsGate: a co-manager reads the report, a user who only
// uses the account is told 403, a stranger 404; the gate runs before the
// query is validated.
func TestVendorAccountCostsGate(t *testing.T) {
	e := newCostEnv(t)
	e.row("a1", vendorAuthzOwnerID, "", 1000, time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC))
	if dto, err := e.svc.VendorAccountCosts(e.ctx, token("usr_cm", "admin"), e.acc.ID, decemberQuery("month", "user")); err != nil || len(dto.Rows) != 1 {
		t.Errorf("cm report = %+v, %v", dto, err)
	}
	if _, err := e.svc.VendorAccountCosts(e.ctx, e.member, e.acc.ID, decemberQuery("day", "")); !errors.Is(err, ErrVendorAccountForbidden) {
		t.Errorf("member err = %v, want forbidden", err)
	}
	if _, err := e.svc.VendorAccountCosts(e.ctx, e.member, e.acc.ID, VendorCostQuery{Period: "decade"}); !errors.Is(err, ErrVendorAccountForbidden) {
		t.Errorf("member with a bad query err = %v, want forbidden (gate first)", err)
	}
	if _, err := e.svc.VendorAccountCosts(e.ctx, token("usr_stranger"), e.acc.ID, decemberQuery("day", "")); !errors.Is(err, ErrVendorAccountNotFound) {
		t.Errorf("stranger err = %v, want not found", err)
	}
	owner := token(vendorAuthzOwnerID)
	for name, q := range map[string]VendorCostQuery{
		"period":     {Period: "decade"},
		"by":         {Period: "day", By: "server"},
		"tz":         {Period: "day", TZOffsetMinutes: 15 * 60},
		"from > to":  {Period: "day", From: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		"too long":   {Period: "day", From: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
		"empty kind": {},
	} {
		if _, err := e.svc.VendorAccountCosts(e.ctx, owner, e.acc.ID, q); !errors.Is(err, ErrVendorCostQueryInvalid) {
			t.Errorf("%s: err = %v, want ErrVendorCostQueryInvalid", name, err)
		}
	}
}

// TestVendorAccountCostsFoldsWeeksAndMonths: nine days fold into two ISO
// weeks (Monday) and one calendar month; the local day follows the offset.
func TestVendorAccountCostsFoldsWeeksAndMonths(t *testing.T) {
	e := newCostEnv(t)
	// Dec 7 2026 is a Monday: Dec 7..13 is one ISO week, Dec 14..15 the next.
	for i := range 9 {
		e.row(fmt.Sprintf("d%d", i), vendorAuthzOwnerID, "", 1000, time.Date(2026, 12, 7+i, 12, 0, 0, 0, time.UTC))
	}
	owner := token(vendorAuthzOwnerID)
	week, err := e.svc.VendorAccountCosts(e.ctx, owner, e.acc.ID, decemberQuery("week", ""))
	if err != nil {
		t.Fatal(err)
	}
	if len(week.Rows) != 2 || week.Rows[0].PeriodStart != "2026-12-07" || week.Rows[0].Requests != 7 ||
		week.Rows[1].PeriodStart != "2026-12-14" || week.Rows[1].Requests != 2 || week.Rows[1].OutputTokens != 2000 {
		t.Errorf("week rows = %+v", week.Rows)
	}
	if week.Breakdown != nil {
		t.Errorf("a report without by carries a breakdown: %+v", week.Breakdown)
	}
	month, err := e.svc.VendorAccountCosts(e.ctx, owner, e.acc.ID, decemberQuery("month", "model"))
	if err != nil {
		t.Fatal(err)
	}
	if len(month.Rows) != 1 || month.Rows[0].PeriodStart != "2026-12-01" || month.Rows[0].Requests != 9 {
		t.Errorf("month rows = %+v", month.Rows)
	}
	if len(month.Breakdown) != 1 || month.Breakdown[0].Kind != "model" || month.Breakdown[0].Key != "x-model" ||
		month.Breakdown[0].Label != "x-model" || month.Breakdown[0].Requests != 9 {
		t.Errorf("model breakdown = %+v", month.Breakdown)
	}

	// Sunday Dec 13 23:30 UTC is Monday Dec 14 at UTC+1.
	e.row("late", vendorAuthzOwnerID, "", 1000, time.Date(2026, 12, 13, 23, 30, 0, 0, time.UTC))
	q := decemberQuery("week", "")
	q.TZOffsetMinutes = 60
	local, err := e.svc.VendorAccountCosts(e.ctx, owner, e.acc.ID, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(local.Rows) != 2 || local.Rows[0].Requests != 7 || local.Rows[1].Requests != 3 {
		t.Errorf("week rows at UTC+1 = %+v", local.Rows)
	}
}

// TestVendorAccountCostsServiceAndDeletedUsers: service-token requests appear
// under the service's name, a deleted user's under a flagged entry with its id.
func TestVendorAccountCostsServiceAndDeletedUsers(t *testing.T) {
	e := newCostEnv(t)
	now := e.now
	if err := e.routes.CreateService(e.ctx, routing.Service{ID: "svc_report", Name: "Nightly batch", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	e.row("s1", vendorAuthzOwnerID, "svc_report", 1000, time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC))
	e.row("s2", "", "svc_report", 1000, time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC))
	e.row("g1", "usr_gone_12345678", "", 4000, time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC))
	e.row("o1", vendorAuthzOwnerID, "", 500, time.Date(2026, 12, 2, 13, 0, 0, 0, time.UTC))
	e.row("x1", vendorAuthzOwnerID, "svc_gone", 300, time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC))

	dto, err := e.svc.VendorAccountCosts(e.ctx, token(vendorAuthzOwnerID), e.acc.ID, decemberQuery("day", "user"))
	if err != nil {
		t.Fatal(err)
	}
	by := breakdownByKey(t, dto.Breakdown)
	if len(by) != 4 {
		t.Fatalf("breakdown = %+v, want both services, the deleted user and the owner", dto.Breakdown)
	}
	if s := by["service:svc_report"]; s.Label != "Nightly batch" || s.Requests != 2 || s.OutputTokens != 2000 || s.Deleted {
		t.Errorf("service entry = %+v", s)
	}
	if s := by["service:svc_gone"]; !s.Deleted || s.Label != "" || s.Requests != 1 {
		t.Errorf("deleted service entry = %+v", s)
	}
	if g := by["user:usr_gone_12345678"]; !g.Deleted || g.Label != "" || g.Requests != 1 || g.OutputTokens != 4000 {
		t.Errorf("deleted user entry = %+v", g)
	}
	if o := by["user:"+vendorAuthzOwnerID]; o.Requests != 1 || o.OutputTokens != 500 || o.Deleted {
		t.Errorf("owner entry = %+v (its service-token request belongs to the service)", o)
	}
	var sumUSD float64
	for _, b := range dto.Breakdown {
		sumUSD += b.APIEquivUSD
	}
	if len(dto.Rows) != 1 || dto.Rows[0].Requests != 5 || !near(dto.Rows[0].APIEquivUSD, sumUSD) {
		t.Errorf("rows = %+v; breakdown USD %v must add up to the rows", dto.Rows, sumUSD)
	}
}

// controlWindowEvents is window W1 (Dec 1..8, 7 days) of acc_1: seven $1
// requests one minute apart reading 61..67 % (six segments of 1 point and
// $1: factor 1, established), then a $1 request two hours later reading 75 %
// (a gap the calibration skips). The window rose 14 points while the gateway
// accounts for $8 at 1 point per USD.
func controlWindowEvents() []usage.Event {
	var out []usage.Event
	for i := range 7 {
		r := resW1
		out = append(out, subRow(fmt.Sprintf("w%d", i), at(2, 10, i), 1, float64(61+i), &r, weekMinutes))
	}
	r := resW1
	return append(out, subRow("w7", at(2, 12, 6), 1, 75, &r, weekMinutes))
}

// TestVendorCostReportWindowControlAndSubscriptionValue: a window account with
// a 100 EUR price gets the control figure (observed rise 61 -> 75 % = 0.14 x
// the window price) next to the summed per-request cost, and the month's
// subscription value line; the rows add up to the Activity totals.
func TestVendorCostReportWindowControlAndSubscriptionValue(t *testing.T) {
	svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)}, controlWindowEvents()...)
	dto, err := svc.vendorCostReport(context.Background(), subAccount(t, svc), decemberQuery("month", ""))
	if err != nil {
		t.Fatal(err)
	}
	wp := wantWindowPrice(100, weekMinutes) // 22.9979...
	gateway := 8 * 1.0 / 100 * wp
	if len(dto.Rows) != 1 || dto.Rows[0].Requests != 8 || !near(dto.Rows[0].APIEquivUSD, 8) ||
		!near(dto.Rows[0].Cost, gateway) || dto.Rows[0].CostUnit != "EUR" || !dto.Rows[0].Estimated {
		t.Fatalf("rows = %+v", dto.Rows)
	}
	if len(dto.Windows) != 1 {
		t.Fatalf("windows = %+v, want W1", dto.Windows)
	}
	w := dto.Windows[0]
	observed := 0.14 * wp
	if w.ResetAt != "2026-12-08T00:00:00Z" || w.Minutes != weekMinutes || !near(w.ObservedPctRise, 14) ||
		!near(w.ObservedCost, observed) || math.Abs(w.ObservedCost-3.2197) > 1e-4 ||
		!near(w.GatewayCost, gateway) || !near(w.UnexplainedCost, observed-gateway) || w.Currency != "EUR" || !w.FactorEstablished {
		t.Errorf("window control = %+v, want observed %v gateway %v", w, observed, gateway)
	}
	s := dto.Subscription
	if s == nil || s.Month != "2026-12" || !near(s.APIEquivUSD, 8) || s.MonthlyPrice != 100 || s.Currency != "EUR" ||
		!near(s.Ratio, 8/1.10/100) {
		t.Errorf("subscription value = %+v, want 8 USD at 100 EUR -> %v", s, 8/1.10/100)
	}
	if dto.Credits != nil {
		t.Errorf("a window account got a credits block: %+v", dto.Credits)
	}
	stats, err := svc.UsageStats(vendorStatsPrincipal, usage.Query{From: decemberQuery("", "").From, To: decemberQuery("", "").To})
	if err != nil {
		t.Fatal(err)
	}
	if !near(stats.Totals.TotalVendorCostEUR, dto.Rows[0].Cost) {
		t.Errorf("report cost %v != Activity total %v", dto.Rows[0].Cost, stats.Totals.TotalVendorCostEUR)
	}
}

// A window whose observed rise is below the gateway's estimate explains
// nothing: the unexplained part never goes negative, nor does a falling
// percentage give a negative observed cost.
func TestVendorCostReportUnexplainedNeverNegative(t *testing.T) {
	var events []usage.Event
	for i := range 7 {
		r := resW1
		events = append(events, subRow(fmt.Sprintf("w%d", i), at(2, 10, i), 1, float64(61+i), &r, weekMinutes))
	}
	r := resW1
	events = append(events, subRow("fall", at(2, 10, 7), 1, 40, &r, weekMinutes))
	svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)}, events...)
	dto, err := svc.vendorCostReport(context.Background(), subAccount(t, svc), decemberQuery("day", ""))
	if err != nil {
		t.Fatal(err)
	}
	if len(dto.Windows) != 1 || dto.Windows[0].ObservedPctRise != 0 || dto.Windows[0].ObservedCost != 0 || dto.Windows[0].UnexplainedCost != 0 {
		t.Errorf("windows = %+v, want no rise, no observed and no unexplained cost", dto.Windows)
	}
}

// TestVendorCostReportCreditPeriod: a credit plan's account total is
// spend_used / spend_limit x the monthly price; a USD-capped spend (OpenRouter)
// is no credit plan and gets no block.
func TestVendorCostReportCreditPeriod(t *testing.T) {
	reset := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		unit, used, limit string
		want              *float64
	}{
		{"credit", "42.5", "6000", floatPtr(42.5 / 6000 * 100)},
		{"Credits", "42.5", "6000", floatPtr(42.5 / 6000 * 100)},
		{"usd", "42.5", "6000", nil},
		{"credit", "n/a", "6000", nil},
		{"credit", "42.5", "0", nil},
	} {
		svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)}, subRow("r", at(2, 10, 0), 1, -1, nil, 0))
		if err := svc.routes.UpsertVendorAccountUsage(context.Background(), routing.VendorAccountUsage{
			AccountID: "acc_1", FiveHourPct: -1, WeeklyPct: -1, SpendUsedPct: -1,
			SpendUnit: c.unit, SpendLimit: c.limit, SpendUsed: c.used, SpendResetAt: &reset,
		}); err != nil {
			t.Fatal(err)
		}
		dto, err := svc.vendorCostReport(context.Background(), subAccount(t, svc), decemberQuery("month", ""))
		if err != nil {
			t.Fatal(err)
		}
		label := c.unit + " " + c.used + "/" + c.limit
		if c.want == nil {
			if dto.Credits != nil {
				t.Errorf("%s: credits = %+v, want none", label, dto.Credits)
			}
			continue
		}
		cr := dto.Credits
		if cr == nil || !near(cr.Cost, *c.want) || math.Abs(cr.Cost-0.7083) > 1e-4 || cr.Currency != "EUR" ||
			cr.Used != "42.5" || cr.Limit != "6000" || cr.PeriodEnd != "2027-01-01T00:00:00Z" {
			t.Errorf("%s: credits = %+v, want %v EUR", label, cr, *c.want)
		}
		if dto.Windows != nil {
			t.Errorf("%s: a credit plan got window control figures: %+v", label, dto.Windows)
		}
	}
}

// TestVendorCostReportWithoutPrice: a subscription without a price shows the
// API-equivalent only -- no cost figure, no subscription, window or credit block.
func TestVendorCostReportWithoutPrice(t *testing.T) {
	svc := subscriptionService(t, 1.10, nil, controlWindowEvents()...)
	dto, err := svc.vendorCostReport(context.Background(), subAccount(t, svc), decemberQuery("month", ""))
	if err != nil {
		t.Fatal(err)
	}
	if len(dto.Rows) != 1 || !near(dto.Rows[0].APIEquivUSD, 8) || dto.Rows[0].Cost != 0 || dto.Rows[0].CostUnit != "" || dto.Rows[0].Estimated {
		t.Errorf("rows = %+v, want the API-equivalent only", dto.Rows)
	}
	if dto.Subscription != nil || dto.Windows != nil || dto.Credits != nil {
		t.Errorf("report = %+v, want no subscription figures without a price", dto)
	}
}

// TestVendorCostReportUSDPriceWithoutFactor: a USD price without a currency
// factor stays USD (never summed into EUR); the value ratio needs no factor.
func TestVendorCostReportUSDPriceWithoutFactor(t *testing.T) {
	price := routing.VendorAccountPrice{ID: "p1", ValidFrom: priceFrom, MonthlyPrice: 100, Currency: "USD"}
	svc := subscriptionService(t, 0, []routing.VendorAccountPrice{price}, controlWindowEvents()...)
	dto, err := svc.vendorCostReport(context.Background(), subAccount(t, svc), decemberQuery("month", ""))
	if err != nil {
		t.Fatal(err)
	}
	wp := wantWindowPrice(100, weekMinutes)
	if len(dto.Rows) != 1 || dto.Rows[0].CostUnit != "USD" || !near(dto.Rows[0].Cost, 8.0/100*wp) {
		t.Errorf("rows = %+v", dto.Rows)
	}
	if s := dto.Subscription; s == nil || s.Currency != "USD" || !near(s.Ratio, 8.0/100) {
		t.Errorf("subscription = %+v", s)
	}
	if len(dto.Windows) != 1 || dto.Windows[0].Currency != "USD" {
		t.Errorf("windows = %+v", dto.Windows)
	}
	// A EUR price without a factor has no convertible ratio.
	svc = subscriptionService(t, 0, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)}, controlWindowEvents()...)
	dto, err = svc.vendorCostReport(context.Background(), subAccount(t, svc), decemberQuery("month", ""))
	if err != nil {
		t.Fatal(err)
	}
	if s := dto.Subscription; s == nil || s.Ratio != 0 || !near(s.APIEquivUSD, 8) {
		t.Errorf("subscription without a factor = %+v, want ratio 0", s)
	}
}

// A day whose requests straddle a price change is split exactly, like the
// Activity totals: the report's rows add up to the stats and to the rows'
// own costs.
func TestVendorCostReportSplitsAtPriceChange(t *testing.T) {
	manual := 2.0
	prices := []routing.VendorAccountPrice{
		eurPrice("p1", priceFrom, 100, &manual),
		eurPrice("p2", at(3, 12, 0), 200, &manual),
	}
	svc := subscriptionService(t, 1.10, prices,
		subRow("before", at(3, 10, 0), 1, -1, nil, 0),
		subRow("after", at(3, 14, 0), 3, -1, nil, 0),
		subRow("next", at(4, 9, 0), 2, -1, nil, 0),
	)
	dto, err := svc.vendorCostReport(context.Background(), subAccount(t, svc), decemberQuery("day", ""))
	if err != nil {
		t.Fatal(err)
	}
	wp := func(monthly float64) float64 { return wantWindowPrice(monthly, weekMinutes) }
	day3 := 1*manual/100*wp(100) + 3*manual/100*wp(200)
	if len(dto.Rows) != 2 || dto.Rows[0].PeriodStart != "2026-12-03" || !near(dto.Rows[0].Cost, day3) ||
		!near(dto.Rows[1].Cost, 2*manual/100*wp(200)) {
		t.Fatalf("rows = %+v, want Dec 3 at %v", dto.Rows, day3)
	}
	stats, err := svc.UsageStats(vendorStatsPrincipal, usage.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if total := dto.Rows[0].Cost + dto.Rows[1].Cost; !near(total, stats.Totals.TotalVendorCostEUR) || !near(total, sumRowCosts(t, svc)) {
		t.Errorf("report total %v, stats %v, rows %v", total, stats.Totals.TotalVendorCostEUR, sumRowCosts(t, svc))
	}
}

// TestAttachVendorCostEvidence: a subscription row carries the factor it was
// priced with and, when learned, the spend that factor was learned from; a
// manual factor carries no evidence, an api-key row neither.
func TestAttachVendorCostEvidence(t *testing.T) {
	svc := subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, nil)}, controlWindowEvents()...)
	r := usageRowsByID(t, svc)["w7"]
	if r.VendorCostMethod != string(vendorCostLearned) || r.VendorCostFactor == nil || !near(*r.VendorCostFactor, 1) ||
		r.VendorCostEvidenceUSD == nil || !near(*r.VendorCostEvidenceUSD, 6) {
		t.Errorf("learned row = %+v, want factor 1, evidence $6", r)
	}

	manual := 2.5
	svc = subscriptionService(t, 1.10, []routing.VendorAccountPrice{eurPrice("p1", priceFrom, 100, &manual)}, subRow("m", at(2, 10, 0), 1, -1, nil, 0))
	r = usageRowsByID(t, svc)["m"]
	if r.VendorCostMethod != string(vendorCostManual) || r.VendorCostFactor == nil || !near(*r.VendorCostFactor, 2.5) || r.VendorCostEvidenceUSD != nil {
		t.Errorf("manual row = %+v, want factor 2.5 and no evidence", r)
	}

	svc = vendorStatsService(t, routing.VendorAuthAPIKey, 1.10, vendorStatEvent("k", "x-model"))
	r = usageRowsByID(t, svc)["k"]
	if r.VendorCostMethod != string(vendorCostAPIPrice) || r.VendorCostFactor != nil || r.VendorCostEvidenceUSD != nil {
		t.Errorf("api-key row = %+v, want no evidence", r)
	}
}
