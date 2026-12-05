// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"log"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
	"sort"
	"time"
)

// The account cost report (spec §5.7 "Costs" panel): every request served by
// one vendor account, whoever sent it, totalled per local day / ISO week /
// calendar month, optionally broken down by model or by user, and for a
// subscription the month's value line, the per-window control figure (§5.5)
// and the credit period's exact total (§5.6). It is a new, narrow read: an
// aggregate over usage_events filtered by account_id behind the vendor
// operate gate -- not a widening of the Activity scope (applyUsageScope is
// not involved). Every figure is priced through priceVendorBuckets, the path
// the Activity stats and groups use, so the report agrees with them. Display
// only: nothing here feeds budgets, limits or cost_eur.

// ErrVendorCostQueryInvalid is a rejected cost report query: an unknown
// period or breakdown, an offset beyond ±14 h, from after to, or a range
// longer than vendorCostMaxRange (a 400, answered after the 404/403 gate).
var ErrVendorCostQueryInvalid = errors.New("vendor_cost.invalid_query")

const (
	vendorCostPeriodDay   = "day"
	vendorCostPeriodWeek  = "week"
	vendorCostPeriodMonth = "month"
	vendorCostByModel     = "model"
	vendorCostByUser      = "user"
	// vendorCostMaxRange bounds a report's range (a year and a bit).
	vendorCostMaxRange = 400 * 24 * time.Hour
	// vendorCostDefaultRange is the range when from is not given.
	vendorCostDefaultRange = 31 * 24 * time.Hour
	// vendorCostMaxTZOffset is the largest offset from UTC in minutes (UTC+14).
	vendorCostMaxTZOffset = 14 * 60
	// vendorWindowLookbehind widens the window control's row read below the
	// earliest window start, for rows that carry a window but were created
	// slightly before it began.
	vendorWindowLookbehind = time.Hour
)

// VendorCostQuery selects an account's cost report. From/To bound created_at
// (both inclusive; To zero = now, From zero = To minus 31 days);
// TZOffsetMinutes is the viewer's offset from UTC (east positive) that day,
// week and month boundaries follow.
type VendorCostQuery struct {
	Period          string // day | week | month
	From, To        time.Time
	By              string // "" | model | user
	TZOffsetMinutes int
}

// VendorCostFigures are the numbers of one report row or breakdown entry.
// Cost is the vendor cost in CostUnit ("EUR", "USD", or "" when no request in
// it has a cost: an unpriced model, or a subscription without a price);
// CostUSDExtra is a USD part that could not be converted next to a EUR Cost
// (never summed into it). Estimated marks a subscription share. Unpriced
// requests count in Requests and tokens but not in the USD or cost sums.
type VendorCostFigures struct {
	Requests         int     `json:"requests"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CachedTokens     int64   `json:"cached_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	APIEquivUSD      float64 `json:"api_equiv_usd"`
	Cost             float64 `json:"cost"`
	CostUnit         string  `json:"cost_unit"`
	CostUSDExtra     float64 `json:"cost_usd_extra,omitempty"`
	Estimated        bool    `json:"estimated"`
	UnpricedRequests int     `json:"unpriced_requests"`
}

// VendorCostRowDTO is one period of the report; PeriodStart is the local
// date ("2006-01-02") of its first day (a Monday for a week, the 1st for a
// month).
type VendorCostRowDTO struct {
	PeriodStart string `json:"period_start"`
	VendorCostFigures
}

// VendorCostBreakdownDTO is one model's, user's or service's totals over the
// whole range. Kind is "model", "user" or "service" (a service token's
// requests count under its service, not under a user); Key is the model, user
// id or service id; Label the model, the user's display name or the service's
// name. Deleted marks a user or service that no longer exists (Label empty;
// the frontend names it from Key). Totals only: no request, prompt or time.
type VendorCostBreakdownDTO struct {
	Key     string `json:"key"`
	Label   string `json:"label"`
	Kind    string `json:"kind"`
	Deleted bool   `json:"deleted,omitempty"`
	VendorCostFigures
}

// VendorSubscriptionValueDTO is the subscription value line of the month the
// report ends in ("2006-01"): the month's API-equivalent against the monthly
// price in force. Ratio is the API-equivalent in the price's currency divided
// by the price; 0 when it cannot be converted (a EUR price without
// currency_usd_per_eur).
type VendorSubscriptionValueDTO struct {
	Month        string  `json:"month"`
	APIEquivUSD  float64 `json:"api_equiv_usd"`
	MonthlyPrice float64 `json:"monthly_price"`
	Currency     string  `json:"currency"`
	Ratio        float64 `json:"ratio"`
}

// VendorWindowControlDTO is the control figure of one usage window that
// overlaps the range (spec §5.5): ObservedCost is what the window's observed
// rise (last minus first reading, never negative) is worth at the window
// price, GatewayCost the summed per-request cost of the window's requests,
// UnexplainedCost the part of the rise the gateway's requests do not explain
// (outside use or estimation error; never negative). Currency is EUR when the
// price converts, else the price's own.
type VendorWindowControlDTO struct {
	ResetAt           string  `json:"reset_at"`
	Minutes           int     `json:"minutes"`
	ObservedPctRise   float64 `json:"observed_pct_rise"`
	ObservedCost      float64 `json:"observed_cost"`
	GatewayCost       float64 `json:"gateway_cost"`
	UnexplainedCost   float64 `json:"unexplained_cost"`
	Currency          string  `json:"currency"`
	FactorEstablished bool    `json:"factor_established"`
}

// VendorCreditPeriodDTO is a credit plan's exact account total for the
// current credit period (spec §5.6): spend_used / spend_limit x the monthly
// price in force now. Used and Limit are the vendor's figures as reported.
type VendorCreditPeriodDTO struct {
	PeriodEnd string  `json:"period_end"`
	Used      string  `json:"used"`
	Limit     string  `json:"limit"`
	Cost      float64 `json:"cost"`
	Currency  string  `json:"currency"`
}

// VendorCostReportDTO is the account-wide cost report. Rows are ascending by
// period; Breakdown is set when the query asks for one; the last three are
// set only for a subscription account with a price.
type VendorCostReportDTO struct {
	Rows         []VendorCostRowDTO          `json:"rows"`
	Breakdown    []VendorCostBreakdownDTO    `json:"breakdown,omitempty"`
	Subscription *VendorSubscriptionValueDTO `json:"subscription,omitempty"`
	Windows      []VendorWindowControlDTO    `json:"windows,omitempty"`
	Credits      *VendorCreditPeriodDTO      `json:"credits,omitempty"`
}

// VendorAccountCosts returns the account's cost report over all requests it
// served. The gate is the price's (read, then operate: the owner or a CM at
// shared/full; a member who only uses the account is told 403, a stranger
// 404); the query is validated after it.
func (s *Service) VendorAccountCosts(ctx context.Context, principal auth.Token, id string, q VendorCostQuery) (VendorCostReportDTO, error) {
	acc, err := s.authorizeVendorAccountPrice(ctx, principal, id)
	if err != nil {
		return VendorCostReportDTO{}, err
	}
	q, err = normalizeVendorCostQuery(q, s.costNow())
	if err != nil {
		return VendorCostReportDTO{}, err
	}
	return s.vendorCostReport(ctx, acc, q)
}

// normalizeVendorCostQuery validates q and fills the default range.
func normalizeVendorCostQuery(q VendorCostQuery, now time.Time) (VendorCostQuery, error) {
	switch q.Period {
	case vendorCostPeriodDay, vendorCostPeriodWeek, vendorCostPeriodMonth:
	default:
		return q, ErrVendorCostQueryInvalid
	}
	switch q.By {
	case "", vendorCostByModel, vendorCostByUser:
	default:
		return q, ErrVendorCostQueryInvalid
	}
	if q.TZOffsetMinutes < -vendorCostMaxTZOffset || q.TZOffsetMinutes > vendorCostMaxTZOffset {
		return q, ErrVendorCostQueryInvalid
	}
	if q.To.IsZero() {
		q.To = now
	}
	if q.From.IsZero() {
		q.From = q.To.Add(-vendorCostDefaultRange)
	}
	if q.From.After(q.To) || q.To.Sub(q.From) > vendorCostMaxRange {
		return q, ErrVendorCostQueryInvalid
	}
	q.From, q.To = q.From.UTC(), q.To.UTC()
	return q, nil
}

// vendorCostReport builds the report of acc for a validated query. The usage
// query is built here, ScopeAll and pinned to the account: the gate above is
// the account's, not the Activity scope's.
func (s *Service) vendorCostReport(ctx context.Context, acc routing.VendorAccount, q VendorCostQuery) (VendorCostReportDTO, error) {
	dto := VendorCostReportDTO{Rows: []VendorCostRowDTO{}}
	if s.usage == nil {
		return dto, nil
	}
	subscription := acc.AuthType == routing.VendorAuthSubscription
	base := usage.Query{ScopeAll: true, AccountID: acc.ID, From: q.From, To: q.To, TZOffsetMinutes: q.TZOffsetMinutes}
	days, err := s.vendorCostTotals(ctx, base, usage.VendorGroupDay)
	if err != nil {
		return dto, err
	}
	periods := map[string]vendorCostTotal{}
	for day, t := range days {
		key := vendorPeriodStart(day, q.Period)
		periods[key] = periods[key].add(t)
	}
	keys := make([]string, 0, len(periods))
	for k := range periods {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		dto.Rows = append(dto.Rows, VendorCostRowDTO{PeriodStart: k, VendorCostFigures: periods[k].figures(subscription)})
	}
	if q.By != "" {
		if dto.Breakdown, err = s.vendorCostBreakdown(ctx, base, q.By, subscription); err != nil {
			return dto, err
		}
	}
	if subscription {
		s.addSubscriptionFigures(ctx, acc, q, &dto)
	}
	return dto, nil
}

// vendorCostTotal is the token sums of a set of buckets with their price.
type vendorCostTotal struct {
	requests                      int
	input, output, cached, writes int64
	sums                          vendorCostSums
}

func (t vendorCostTotal) add(o vendorCostTotal) vendorCostTotal {
	t.requests += o.requests
	t.input += o.input
	t.output += o.output
	t.cached += o.cached
	t.writes += o.writes
	t.sums.APIEquivUSD += o.sums.APIEquivUSD
	t.sums.CostEUR += o.sums.CostEUR
	t.sums.CostUSD += o.sums.CostUSD
	t.sums.Unpriced += o.sums.Unpriced
	return t
}

// figures renders t; a subscription's cost is an estimate. Non-finite sums
// read as zero so the DTO always marshals.
func (t vendorCostTotal) figures(subscription bool) VendorCostFigures {
	f := VendorCostFigures{
		Requests: t.requests, InputTokens: t.input, OutputTokens: t.output, CachedTokens: t.cached, CacheWriteTokens: t.writes,
		APIEquivUSD: finiteOrZero(t.sums.APIEquivUSD), UnpricedRequests: t.sums.Unpriced,
	}
	eur, usd := finiteOrZero(t.sums.CostEUR), finiteOrZero(t.sums.CostUSD)
	switch {
	case eur != 0:
		f.Cost, f.CostUnit, f.CostUSDExtra = eur, vendorCostUnitEUR, usd
	case usd != 0:
		f.Cost, f.CostUnit = usd, vendorCostUnitUSD
	}
	f.Estimated = subscription && f.CostUnit != ""
	return f
}

func finiteOrZero(v float64) float64 {
	if finite(v) {
		return v
	}
	return 0
}

// vendorCostTotals reads q's vendor token buckets grouped by groupBy and
// prices them (priceVendorBuckets), totalled per group key.
func (s *Service) vendorCostTotals(ctx context.Context, q usage.Query, groupBy string) (map[string]vendorCostTotal, error) {
	buckets, err := s.usage.VendorTokenSums(ctx, q, groupBy)
	if err != nil {
		return nil, err
	}
	priced := s.priceVendorBuckets(ctx, q, groupBy, buckets)
	out := make(map[string]vendorCostTotal, len(priced))
	for _, b := range buckets {
		t := out[b.Key]
		t.requests += b.Requests
		t.input += b.InputTokens
		t.output += b.OutputTokens
		t.cached += b.CachedTokens
		t.writes += b.CacheWriteTokens
		out[b.Key] = t
	}
	for k, sums := range priced {
		t := out[k]
		t.sums = sums
		out[k] = t
	}
	return out, nil
}

// vendorPeriodStart folds a local day ("2006-01-02") to the first day of its
// ISO week (Monday) or calendar month.
func vendorPeriodStart(day, period string) string {
	t, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return day
	}
	switch period {
	case vendorCostPeriodWeek:
		t = t.AddDate(0, 0, -((int(t.Weekday()) + 6) % 7))
	case vendorCostPeriodMonth:
		t = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	}
	return t.Format(time.DateOnly)
}

// vendorCostBreakdown totals the range per model, or per user with service
// tokens' requests under their service, largest API-equivalent first.
func (s *Service) vendorCostBreakdown(ctx context.Context, base usage.Query, by string, subscription bool) ([]VendorCostBreakdownDTO, error) {
	out := []VendorCostBreakdownDTO{}
	addAll := func(kind string, totals map[string]vendorCostTotal, label func(string) (string, bool)) {
		for key, t := range totals {
			name, deleted := label(key)
			out = append(out, VendorCostBreakdownDTO{Key: key, Label: name, Kind: kind, Deleted: deleted, VendorCostFigures: t.figures(subscription)})
		}
	}
	switch by {
	case vendorCostByModel:
		totals, err := s.vendorCostTotals(ctx, base, "model")
		if err != nil {
			return nil, err
		}
		addAll("model", totals, func(k string) (string, bool) { return k, false })
	case vendorCostByUser:
		// A service token's requests carry the service; the user dimension
		// takes only the requests without one, so nothing counts twice.
		own := base
		own.HasServiceFilter, own.ServiceID = true, ""
		users, err := s.vendorCostTotals(ctx, own, "user")
		if err != nil {
			return nil, err
		}
		services, err := s.vendorCostTotals(ctx, base, "service")
		if err != nil {
			return nil, err
		}
		delete(services, "")
		addAll("user", users, func(k string) (string, bool) { return s.vendorCostUserLabel(ctx, k) })
		addAll("service", services, func(k string) (string, bool) { return s.vendorCostServiceLabel(ctx, k) })
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.APIEquivUSD != b.APIEquivUSD {
			return a.APIEquivUSD > b.APIEquivUSD
		}
		if a.Requests != b.Requests {
			return a.Requests > b.Requests
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Key < b.Key
	})
	return out, nil
}

// vendorCostUserLabel is a user's display name (else e-mail, else the id);
// deleted is true for a user that no longer exists.
func (s *Service) vendorCostUserLabel(ctx context.Context, id string) (string, bool) {
	if id == "" || s.users == nil {
		return id, false
	}
	u, err := s.users.UserByID(ctx, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return "", true
	case err != nil:
		log.Printf("portal: cost report user lookup failed for %q: %v", id, err)
		return id, false
	case u.DisplayName != "":
		return u.DisplayName, false
	case u.Email != "":
		return u.Email, false
	}
	return id, false
}

// vendorCostServiceLabel is a service's current name (else the id); deleted is
// true for a service that no longer exists.
func (s *Service) vendorCostServiceLabel(ctx context.Context, id string) (string, bool) {
	if s.routes == nil {
		return id, false
	}
	svc, err := s.routes.ServiceByID(ctx, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return "", true
	case err != nil:
		log.Printf("portal: cost report service lookup failed for %q: %v", id, err)
		return id, false
	case svc.Name != "":
		return svc.Name, false
	}
	return id, false
}

// addSubscriptionFigures adds a priced subscription's value line and either
// its credit period (a credit plan) or its window control figures. Best
// effort like every vendor total: a failed read leaves a block out.
func (s *Service) addSubscriptionFigures(ctx context.Context, acc routing.VendorAccount, q VendorCostQuery, dto *VendorCostReportDTO) {
	if s.routes == nil {
		return
	}
	prices, err := s.routes.VendorAccountPrices(ctx, acc.ID)
	if err != nil {
		log.Printf("portal: cost report prices of %q failed: %v", acc.ID, err)
		return
	}
	if len(prices) == 0 {
		return
	}
	vp := s.newVendorPricer(ctx)
	dto.Subscription = s.subscriptionValue(ctx, acc, q, prices, vp.usdPerEUR())
	snap, ok, err := s.routes.VendorAccountUsageByID(ctx, acc.ID)
	if err != nil {
		log.Printf("portal: cost report usage snapshot of %q failed: %v", acc.ID, err)
	}
	if ok {
		if limit, credit := creditPlanLimit(snap); credit {
			dto.Credits = s.creditPeriod(snap, limit, prices, vp.usdPerEUR())
			return
		}
	}
	dto.Windows = s.windowControls(ctx, vp, acc, q, prices)
}

// subscriptionValue is the value line of the local month the report ends in.
func (s *Service) subscriptionValue(ctx context.Context, acc routing.VendorAccount, q VendorCostQuery, prices []routing.VendorAccountPrice, usdPerEUR float64) *VendorSubscriptionValueDTO {
	loc := time.FixedZone("", q.TZOffsetMinutes*60)
	end := q.To.In(loc)
	start := time.Date(end.Year(), end.Month(), 1, 0, 0, 0, 0, loc)
	last := start.AddDate(0, 1, 0).Add(-time.Microsecond)
	totals, err := s.vendorCostTotals(ctx, usage.Query{ScopeAll: true, AccountID: acc.ID, From: start.UTC(), To: last.UTC()}, "")
	if err != nil {
		log.Printf("portal: cost report month total of %q failed: %v", acc.ID, err)
		return nil
	}
	at := last
	if now := s.costNow(); now.Before(at) {
		at = now
	}
	price, ok := priceAt(prices, at)
	if !ok || !finite(price.MonthlyPrice) || price.MonthlyPrice <= 0 {
		return nil
	}
	equiv := finiteOrZero(totals[""].sums.APIEquivUSD)
	out := &VendorSubscriptionValueDTO{
		Month: start.Format("2006-01"), APIEquivUSD: equiv, MonthlyPrice: price.MonthlyPrice, Currency: price.Currency,
	}
	inPriceCurrency, convertible := equiv, true
	if price.Currency != vendorCostUnitUSD {
		if usdPerEUR > 0 {
			inPriceCurrency = equiv / usdPerEUR
		} else {
			convertible = false
		}
	}
	if convertible {
		out.Ratio = finiteOrZero(inPriceCurrency / price.MonthlyPrice)
	}
	return out
}

// creditPeriod is a credit plan's exact total of its current period; nil when
// the used figure does not parse or the result is not finite.
func (s *Service) creditPeriod(snap routing.VendorAccountUsage, limit float64, prices []routing.VendorAccountPrice, usdPerEUR float64) *VendorCreditPeriodDTO {
	used, ok := parseCreditAmount(snap.SpendUsed)
	if !ok || used < 0 {
		return nil
	}
	price, ok := priceAt(prices, s.costNow())
	if !ok {
		return nil
	}
	cost, unit := toEURIfPossible(used/limit*price.MonthlyPrice, price.Currency, usdPerEUR)
	if !finite(cost) || cost < 0 {
		return nil
	}
	out := &VendorCreditPeriodDTO{Used: snap.SpendUsed, Limit: snap.SpendLimit, Cost: cost, Currency: unit}
	if snap.SpendResetAt != nil {
		out.PeriodEnd = snap.SpendResetAt.UTC().Format(time.RFC3339)
	}
	return out
}

// windowControls is the control figure of every window that overlaps the
// range, in reset order. A window's own requests (those carrying its reset)
// are priced through priceVendorBuckets like every other total.
func (s *Service) windowControls(ctx context.Context, vp *vendorPricer, acc routing.VendorAccount, q VendorCostQuery, prices []routing.VendorAccountPrice) []VendorWindowControlDTO {
	plan := vp.plan(vendorAccountInfo{acc: acc, found: true})
	if plan == nil || plan.credit {
		return nil
	}
	vp.windows(plan)
	var picked []int
	for i, per := range plan.periods {
		if per.End.After(q.From) && !per.Start.After(q.To) {
			picked = append(picked, i)
		}
	}
	if len(picked) == 0 {
		return nil
	}
	first, last := plan.periods[picked[0]], plan.periods[picked[len(picked)-1]]
	wq := usage.Query{ScopeAll: true, AccountID: acc.ID, From: first.Start.Add(-vendorWindowLookbehind), To: last.End}
	buckets, err := s.usage.VendorTokenSums(ctx, wq, "")
	if err != nil {
		log.Printf("portal: cost report window rows of %q failed: %v", acc.ID, err)
		return nil
	}
	byWindow := map[int64][]usage.VendorTokenBucket{}
	for _, b := range buckets {
		if b.WindowResetAt != nil {
			k := b.WindowResetAt.UTC().UnixNano()
			byWindow[k] = append(byWindow[k], b)
		}
	}
	out := make([]VendorWindowControlDTO, 0, len(picked))
	for _, i := range picked {
		per := plan.periods[i]
		price, ok := priceAt(prices, per.Start)
		if !ok || !finite(price.MonthlyPrice) || price.MonthlyPrice < 0 {
			continue
		}
		c := vp.calibration(plan, i)
		rise := finiteOrZero(max(0, c.LastPct-c.FirstPct))
		observed, unit := toEURIfPossible(rise/100*windowPrice(price.MonthlyPrice, per.Minutes), price.Currency, vp.usdPerEUR())
		var gateway float64
		if list := byWindow[per.End.UnixNano()]; len(list) > 0 {
			sums := s.priceVendorBuckets(ctx, wq, "", list)[""]
			gateway = sums.CostUSD
			if unit == vendorCostUnitEUR {
				gateway = sums.CostEUR
			}
		}
		observed, gateway = finiteOrZero(observed), finiteOrZero(gateway)
		out = append(out, VendorWindowControlDTO{
			ResetAt: per.End.UTC().Format(time.RFC3339), Minutes: per.Minutes, ObservedPctRise: rise,
			ObservedCost: observed, GatewayCost: gateway, UnexplainedCost: max(0, observed-gateway),
			Currency: unit, FactorEstablished: c.Established,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
