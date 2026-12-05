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
// (To zero = now, From zero = To minus 31 days) and are snapped to whole local
// days: From to the start of its local day, To to the end of its.
// TZOffsetMinutes is the viewer's offset from UTC (east positive) that day,
// week and month boundaries follow. It is one fixed offset -- the client's
// offset at To -- applied to the whole range, so across a DST change the days
// on the other side are shifted by the DST difference (an accepted
// approximation for a display figure).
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
// price; GatewayCost is the summed per-request cost (the Activity rule) of the
// requests that carry this window's reset plus the window-less requests
// created in its span -- from its start, or the previous window's reset if
// that is later, up to its reset -- whatever factor priced them (a fallback,
// manual, or none); UnexplainedCost is the part of the rise the gateway's
// requests do not explain (outside use or estimation error; never negative).
// Each figure covers the whole window, whatever the report's range. Currency
// is EUR when the price converts, else the price's own.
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

// normalizeVendorCostQuery validates q, fills the default range and snaps it
// to whole local days: From down to local midnight, To up to the end of its
// local day. The report then never resolves anything finer than a day, so an
// operator cannot narrow the range to time other users' requests (spec §5.7:
// totals only).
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
	loc := time.FixedZone("", q.TZOffsetMinutes*60)
	from, to := q.From.In(loc), q.To.In(loc)
	q.From = time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, loc).UTC()
	// To is inclusive: the last nanosecond of the local day (Postgres truncates
	// it to the last microsecond, its own precision).
	q.To = time.Date(to.Year(), to.Month(), to.Day()+1, 0, 0, 0, 0, loc).Add(-time.Nanosecond).UTC()
	return q, nil
}

// vendorCostReport builds the report of acc for a validated query. The usage
// query is built here, ScopeAll and pinned to the account: the gate above is
// the account's, not the Activity scope's. One pricer serves the whole report,
// so the account, its prices and its usage snapshot are read once.
func (s *Service) vendorCostReport(ctx context.Context, acc routing.VendorAccount, q VendorCostQuery) (VendorCostReportDTO, error) {
	dto := VendorCostReportDTO{Rows: []VendorCostRowDTO{}}
	if s.usage == nil {
		return dto, nil
	}
	vp := s.newVendorPricer(ctx)
	vp.accounts[acc.ID] = vendorAccountInfo{acc: acc, found: true}
	subscription := acc.AuthType == routing.VendorAuthSubscription
	base := usage.Query{ScopeAll: true, AccountID: acc.ID, From: q.From, To: q.To, TZOffsetMinutes: q.TZOffsetMinutes}
	days, err := s.vendorCostTotals(vp, base, usage.VendorGroupDay)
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
		dto.Rows = append(dto.Rows, VendorCostRowDTO{PeriodStart: k, VendorCostFigures: periods[k].figures()})
	}
	if q.By != "" {
		if dto.Breakdown, err = s.vendorCostBreakdown(vp, base, q.By); err != nil {
			return dto, err
		}
	}
	if subscription {
		s.addSubscriptionFigures(vp, acc, q, &dto)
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
	t.sums = t.sums.plus(o.sums)
	return t
}

func (a vendorCostSums) plus(b vendorCostSums) vendorCostSums {
	return vendorCostSums{
		APIEquivUSD: a.APIEquivUSD + b.APIEquivUSD, CostEUR: a.CostEUR + b.CostEUR,
		CostUSD: a.CostUSD + b.CostUSD, Unpriced: a.Unpriced + b.Unpriced,
		Estimated: a.Estimated || b.Estimated,
	}
}

// figures renders t; a cost holding a subscription share is an estimate
// (vendorCostSums.Estimated, the same flag Activity's stats and groups
// carry). Non-finite sums read as zero so the DTO always marshals.
func (t vendorCostTotal) figures() VendorCostFigures {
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
	f.Estimated = t.sums.Estimated && f.CostUnit != ""
	return f
}

func finiteOrZero(v float64) float64 {
	if finite(v) {
		return v
	}
	return 0
}

// vendorCostTotals reads q's vendor token buckets grouped by groupBy and
// prices them with vp (the priceVendorBuckets rule), totalled per group key.
func (s *Service) vendorCostTotals(vp *vendorPricer, q usage.Query, groupBy string) (map[string]vendorCostTotal, error) {
	buckets, err := s.usage.VendorTokenSums(vp.ctx, q, groupBy)
	if err != nil {
		return nil, err
	}
	priced := vp.priceBuckets(q, groupBy, buckets)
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
func (s *Service) vendorCostBreakdown(vp *vendorPricer, base usage.Query, by string) ([]VendorCostBreakdownDTO, error) {
	ctx := vp.ctx
	out := []VendorCostBreakdownDTO{}
	addAll := func(kind string, totals map[string]vendorCostTotal, label func(string) (string, bool)) {
		for key, t := range totals {
			name, deleted := label(key)
			out = append(out, VendorCostBreakdownDTO{Key: key, Label: name, Kind: kind, Deleted: deleted, VendorCostFigures: t.figures()})
		}
	}
	switch by {
	case vendorCostByModel:
		totals, err := s.vendorCostTotals(vp, base, "model")
		if err != nil {
			return nil, err
		}
		addAll("model", totals, func(k string) (string, bool) { return k, false })
	case vendorCostByUser:
		// A service token's requests carry the service; the user dimension
		// takes only the requests without one, so nothing counts twice.
		own := base
		own.HasServiceFilter, own.ServiceID = true, ""
		users, err := s.vendorCostTotals(vp, own, "user")
		if err != nil {
			return nil, err
		}
		services, err := s.vendorCostTotals(vp, base, "service")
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

// vendorCostUserLabel is a user's display name, else the first 8 characters
// of the id; never the e-mail address (the viewer is the account's owner or a
// co-manager, not necessarily an admin). deleted is true for a user that no
// longer exists.
func (s *Service) vendorCostUserLabel(ctx context.Context, id string) (string, bool) {
	if id == "" {
		return "", false
	}
	if s.users != nil {
		u, err := s.users.UserByID(ctx, id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return "", true
		case err != nil:
			log.Printf("portal: cost report user lookup failed for %q: %v", id, err)
		default:
			if label := userLabel(u, false); label != "" {
				return label, false
			}
		}
	}
	return shortUserID(id), false
}

// shortUserID is the neutral label of a user without a display name.
func shortUserID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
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
// its credit period (a credit plan) or its window control figures, from the
// plan vp already read (prices and usage snapshot). Best effort like every
// vendor total: a failed read leaves a block out. None of the three can be
// narrowed below a day: the value line covers a whole local month, each
// window figure a whole window, the credit block the snapshot's period.
func (s *Service) addSubscriptionFigures(vp *vendorPricer, acc routing.VendorAccount, q VendorCostQuery, dto *VendorCostReportDTO) {
	plan := vp.plan(vp.account(acc.ID))
	if plan == nil {
		return
	}
	dto.Subscription = s.subscriptionValue(vp, acc, q, plan.prices)
	if plan.credit {
		if plan.snap != nil {
			dto.Credits = s.creditPeriod(*plan.snap, plan.limit, plan.prices, vp.usdPerEUR())
		}
		return
	}
	dto.Windows = s.windowControls(vp, plan, q)
}

// subscriptionValue is the value line of the local month the report ends in.
func (s *Service) subscriptionValue(vp *vendorPricer, acc routing.VendorAccount, q VendorCostQuery, prices []routing.VendorAccountPrice) *VendorSubscriptionValueDTO {
	loc := time.FixedZone("", q.TZOffsetMinutes*60)
	end := q.To.In(loc)
	start := time.Date(end.Year(), end.Month(), 1, 0, 0, 0, 0, loc)
	last := start.AddDate(0, 1, 0).Add(-time.Nanosecond)
	totals, err := s.vendorCostTotals(vp, usage.Query{ScopeAll: true, AccountID: acc.ID, From: start.UTC(), To: last.UTC()}, "")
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
		if usdPerEUR := vp.usdPerEUR(); usdPerEUR > 0 {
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
// range, in reset order, priced with vp like every other total. A window's
// gateway cost covers its whole span (see VendorWindowControlDTO), so a range
// narrower than a window still reports the whole window.
func (s *Service) windowControls(vp *vendorPricer, plan *subscriptionPlan, q VendorCostQuery) []VendorWindowControlDTO {
	vp.windows(plan)
	// Copies: pricing may insert windows into plan.periods, so indices are
	// looked up again per window.
	picked := overlappingPeriods(plan.periods, q.From, q.To)
	if len(picked) == 0 {
		return nil
	}
	rows, ok := s.readWindowRows(vp, plan.info.acc.ID, picked)
	if !ok {
		return nil
	}
	out := make([]VendorWindowControlDTO, 0, len(picked))
	for _, per := range picked {
		if ctl, ok := s.windowControl(vp, plan, rows, per); ok {
			out = append(out, ctl)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// overlappingPeriods copies the periods that overlap [from, to].
func overlappingPeriods(periods []costPeriod, from, to time.Time) []costPeriod {
	var picked []costPeriod
	for _, per := range periods {
		if per.End.After(from) && !per.Start.After(to) {
			picked = append(picked, per)
		}
	}
	return picked
}

// windowRows are the account's token buckets over the picked windows (and the
// lookbehind before the first): those carrying a window reset, by reset, and
// the window-less ones.
type windowRows struct {
	query    usage.Query
	byWindow map[int64][]usage.VendorTokenBucket
	bare     []usage.VendorTokenBucket
}

// readWindowRows reads the account's buckets once for every picked window;
// ok is false when the read failed (logged).
func (s *Service) readWindowRows(vp *vendorPricer, id string, picked []costPeriod) (windowRows, bool) {
	rows := windowRows{
		query:    usage.Query{ScopeAll: true, AccountID: id, From: picked[0].Start.Add(-vendorWindowLookbehind), To: picked[len(picked)-1].End},
		byWindow: map[int64][]usage.VendorTokenBucket{},
	}
	buckets, err := s.usage.VendorTokenSums(vp.ctx, rows.query, "")
	if err != nil {
		log.Printf("portal: cost report window rows of %q failed: %v", id, err)
		return rows, false
	}
	for _, b := range buckets {
		if b.WindowResetAt == nil {
			rows.bare = append(rows.bare, b)
			continue
		}
		k := b.WindowResetAt.UTC().UnixNano()
		rows.byWindow[k] = append(rows.byWindow[k], b)
	}
	return rows, true
}

// windowControl is one window's control figure; ok is false for a window
// the plan no longer knows or without a usable price at its start.
func (s *Service) windowControl(vp *vendorPricer, plan *subscriptionPlan, rows windowRows, per costPeriod) (VendorWindowControlDTO, bool) {
	i := plan.periodIndex(per.End)
	price, ok := priceAt(plan.prices, per.Start)
	if i < 0 || !ok || !finite(price.MonthlyPrice) || price.MonthlyPrice < 0 {
		return VendorWindowControlDTO{}, false
	}
	c := vp.calibration(plan, i)
	rise := finiteOrZero(max(0, c.LastPct-c.FirstPct))
	observed, unit := toEURIfPossible(rise/100*windowPrice(price.MonthlyPrice, per.Minutes), price.Currency, vp.usdPerEUR())
	sums := s.windowGatewaySums(vp, plan, rows, i, per)
	gateway := sums.CostUSD
	if unit == vendorCostUnitEUR {
		gateway = sums.CostEUR
	}
	observed, gateway = finiteOrZero(observed), finiteOrZero(gateway)
	return VendorWindowControlDTO{
		ResetAt: per.End.UTC().Format(time.RFC3339), Minutes: per.Minutes, ObservedPctRise: rise,
		ObservedCost: observed, GatewayCost: gateway, UnexplainedCost: max(0, observed-gateway),
		Currency: unit, FactorEstablished: c.Established,
	}, true
}

// windowGatewaySums is the gateway's own cost in window per (period i): the
// rows carrying its reset, plus the window-less rows created in its span (from
// its start, or the previous window's reset if later, to its reset), priced by
// the same per-row rule.
func (s *Service) windowGatewaySums(vp *vendorPricer, plan *subscriptionPlan, rows windowRows, i int, per costPeriod) vendorCostSums {
	var sums vendorCostSums
	if list := rows.byWindow[per.End.UnixNano()]; len(list) > 0 {
		sums = sums.plus(vp.priceBuckets(rows.query, "", list)[""])
	}
	lower := per.Start
	if i > 0 && plan.periods[i-1].End.After(lower) {
		lower = plan.periods[i-1].End
	}
	if bucketsOverlap(rows.bare, lower, per.End) {
		sums = sums.plus(s.windowlessCost(vp, rows.query, lower, per.End))
	}
	return sums
}

// bucketsOverlap reports whether any bucket has rows that may lie in [lo, hi).
func bucketsOverlap(list []usage.VendorTokenBucket, lo, hi time.Time) bool {
	for _, b := range list {
		if b.FirstAt.Before(hi) && !b.LastAt.Before(lo) {
			return true
		}
	}
	return false
}

// windowlessCost prices the window-less rows of wq created in [lo, hi).
func (s *Service) windowlessCost(vp *vendorPricer, wq usage.Query, lo, hi time.Time) vendorCostSums {
	sq := wq
	sq.TimeFrom, sq.TimeTo = lo, hi.Add(-time.Nanosecond)
	got, err := s.usage.VendorTokenSums(vp.ctx, sq, "")
	if err != nil {
		log.Printf("portal: cost report window-less rows of %q failed: %v", wq.AccountID, err)
		return vendorCostSums{}
	}
	bare := got[:0]
	for _, b := range got {
		if b.WindowResetAt == nil {
			bare = append(bare, b)
		}
	}
	if len(bare) == 0 {
		return vendorCostSums{}
	}
	return vp.priceBuckets(sq, "", bare)[""]
}
