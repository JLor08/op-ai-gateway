// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"fmt"
	"log"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/ttlcache"
	"op-ai-gateway/internal/usage"
	"sort"
	"strings"
	"sync"
	"time"
)

// The subscription cost resolver turns a subscription account's learned factor
// (vendor_cost_calibration.go) and its owner-entered monthly price into the
// share of the plan fee one request used (spec §5.3–§5.6). Everything here is
// computed at read time for display; nothing feeds budgets, limits or
// cost_eur, and nothing is stored.
//
// An account is priced by one of two plans:
//   - window plan: the vendor's long usage window (keyed by its reset); the
//     factor k is window points per USD of API-equivalent, and a request
//     costs api_equiv * k/100 * window_price.
//   - credit plan (the usage snapshot carries a parseable spend limit): the
//     credit period (keyed by spend_reset_at); k is credits per USD, and a
//     request costs api_equiv * k * monthly_price / spend_limit.
//
// Both are carried in one windowCost so the per-row rule is always
// api_equiv * Factor/100 * WindowPrice: a credit period's WindowPrice is
// monthly_price * 100 / spend_limit.

const (
	// windowLookback is how many earlier windows (or credit periods) the
	// fallback factor and the outlier rule's kPrev look back.
	windowLookback = 8
	// assumedWindowMinutes is the window length a manual factor prices with
	// when a row carries no usable window (ruling R7).
	assumedWindowMinutes = 7 * 24 * 60
	// creditPeriodFallback is a credit period's length before its reset when
	// no reading of it marks its start.
	creditPeriodFallback = 31 * 24 * time.Hour
	// closedPeriodTTL and openPeriodTTL bound how long a calibration is
	// reused: a period whose reset has passed no longer changes.
	closedPeriodTTL = 24 * time.Hour
	openPeriodTTL   = 60 * time.Second
	// daysPerMonth is the mean month (365.25 / 12) the monthly price spreads over.
	daysPerMonth = 30.4375
	// calibrationCacheMax caps the cached entries; expired ones are dropped
	// past it, and the cache is cleared if that is not enough.
	calibrationCacheMax = 4096
)

// readingsHorizon is the open upper bound for reading every credit reading of
// an account (they are pruned after 90 days).
var readingsHorizon = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// windowKey identifies one subscription usage window of an account.
type windowKey struct {
	AccountID string
	ResetAt   time.Time
}

// windowCost is how one window's (or credit period's) requests are priced: a
// request costs api_equiv * Factor/100 * WindowPrice in Currency. Calibration
// is the evidence of the window the factor came from (zero for manual/none).
type windowCost struct {
	Method      vendorCostMethod // learned | fallback_learned | manual | none
	Factor      float64          // window points (credits for a credit plan) per USD
	WindowPrice float64          // in Currency
	Currency    string
	Calibration windowCalibration
}

// perUSD is the cost of one USD of API-equivalent, in Currency.
func (c windowCost) perUSD() float64 { return c.Factor / 100 * c.WindowPrice }

// calibrationTTL is how long a period's calibration is reused: a day once
// its reset (end) has passed, a minute while it is open.
func calibrationTTL(end, now time.Time) time.Duration {
	if end.Before(now) {
		return closedPeriodTTL
	}
	return openPeriodTTL
}

// windowPrice is what one window of minutes costs at monthly per month.
func windowPrice(monthly float64, minutes int) float64 {
	if minutes <= 0 {
		return 0
	}
	return monthly * float64(minutes) / (daysPerMonth * 1440)
}

// priceAt is the price in force at at: the latest ValidFrom <= at (a later
// entry wins a tie). Before every price it is the earliest one (ruling R9:
// the subscription existed before its first price was entered, so that price
// covers the earlier use; later changes apply from their ValidFrom only). ok
// is false only without prices.
func priceAt(prices []routing.VendorAccountPrice, at time.Time) (routing.VendorAccountPrice, bool) {
	var best, earliest routing.VendorAccountPrice
	found := false
	for i, p := range prices {
		if i == 0 || p.ValidFrom.Before(earliest.ValidFrom) {
			earliest = p
		}
		if p.ValidFrom.After(at) {
			continue
		}
		if !found || !p.ValidFrom.Before(best.ValidFrom) {
			best, found = p, true
		}
	}
	if !found && len(prices) > 0 {
		return earliest, true
	}
	return best, found
}

// keyedTTLCache holds one TTL entry per key on ttlcache.Cache.
type keyedTTLCache[T any] struct {
	mu      sync.Mutex
	entries map[string]*keyedTTLEntry[T]
}

// keyedTTLEntry is one key's cached value; flight serializes getOnce's loads
// of the key.
type keyedTTLEntry[T any] struct {
	flight sync.Mutex
	cache  ttlcache.Cache[T]
}

func (c *keyedTTLCache[T]) get(ctx context.Context, key string, now func() time.Time, load func(context.Context) (T, time.Duration)) T {
	return c.entry(key, now).cache.GetTTL(ctx, load)
}

// getOnce is get with concurrent misses of one key single-flighted: the key's
// loads run one at a time, so a caller that waited for a load is served the
// value it cached instead of loading again.
func (c *keyedTTLCache[T]) getOnce(ctx context.Context, key string, now func() time.Time, load func(context.Context) (T, time.Duration)) T {
	e := c.entry(key, now)
	e.flight.Lock()
	defer e.flight.Unlock()
	return e.cache.GetTTL(ctx, load)
}

// entry is key's entry, created on first use. At calibrationCacheMax entries
// the expired ones are dropped first, and all of them if none had expired.
func (c *keyedTTLCache[T]) entry(key string, now func() time.Time) *keyedTTLEntry[T] {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]*keyedTTLEntry[T]{}
	}
	e := c.entries[key]
	if e == nil {
		if len(c.entries) >= calibrationCacheMax {
			t := now()
			for k, old := range c.entries {
				if !old.cache.ExpiresAt().After(t) {
					delete(c.entries, k)
				}
			}
			if len(c.entries) >= calibrationCacheMax {
				clear(c.entries)
			}
		}
		e = &keyedTTLEntry[T]{}
		e.cache.Now = now
		c.entries[key] = e
	}
	return e
}

// vendorCostCaches are the Service's resolver caches: per-period calibrations
// (closed 24 h, open 60 s, keyed by the price-table version) and each
// account's window index (60 s).
type vendorCostCaches struct {
	calibrations keyedTTLCache[windowCalibration]
	windowIndex  keyedTTLCache[[]costPeriod]
}

func (s *Service) costNow() time.Time {
	if s.clock != nil {
		return s.clock().UTC()
	}
	return time.Now().UTC()
}

// costPeriod is one window or credit period of an account.
type costPeriod struct {
	Start, End time.Time // End is the reset; Start = End - Minutes (window) or the first reading
	Minutes    int       // window length (window plan)
	Lower      time.Time // credit plan: rows from Lower (inclusive) to End (exclusive) belong here
	Limit      float64   // credit plan: the spend limit
	Readings   []calibrationReading
}

// subscriptionPlan is what one call knows of a subscription account.
type subscriptionPlan struct {
	info    vendorAccountInfo
	prices  []routing.VendorAccountPrice
	credit  bool
	limit   float64      // credit plan: the snapshot's spend limit
	periods []costPeriod // End ascending
	indexed bool         // window plan: periods loaded
	calibs  map[windowKey]windowCalibration
	snap    *routing.VendorAccountUsage // the usage snapshot read with the plan; nil without one
}

// plan loads the account's subscription plan once per call; nil for an
// account without a price (its rows stay API-equivalent only).
func (vp *vendorPricer) plan(info vendorAccountInfo) *subscriptionPlan {
	if p, ok := vp.plans[info.acc.ID]; ok {
		return p
	}
	var p *subscriptionPlan
	defer func() { vp.plans[info.acc.ID] = p }()
	s := vp.s
	if s.routes == nil {
		return nil
	}
	prices, err := s.routes.VendorAccountPrices(vp.ctx, info.acc.ID)
	if err != nil {
		log.Printf("portal: vendor cost prices of %q failed: %v", info.acc.ID, err)
		return nil
	}
	if len(prices) == 0 {
		return nil
	}
	p = &subscriptionPlan{info: info, prices: prices, calibs: map[windowKey]windowCalibration{}}
	if snap, ok, err := s.routes.VendorAccountUsageByID(vp.ctx, info.acc.ID); err != nil {
		log.Printf("portal: vendor cost usage snapshot of %q failed: %v", info.acc.ID, err)
	} else if ok {
		p.snap = &snap
		if limit, ok := creditPlanLimit(snap); ok {
			p.credit, p.limit = true, limit
			p.periods = vp.creditPeriods(info.acc.ID, snap.SpendResetAt, limit)
		}
	}
	return p
}

// creditPlanLimit is the spend limit of a credit plan (spec §5.6: spend limit
// known, unit credits). The Codex usage pull stores the vendor's unit as sent
// ("credit"); a capped USD spend (OpenRouter/Kilo) is no credit plan. The
// amount is parsed like the credit readings (parseCreditAmount) so plan
// detection and readings cannot drift.
func creditPlanLimit(snap routing.VendorAccountUsage) (float64, bool) {
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(snap.SpendUnit)), "credit") {
		return 0, false
	}
	v, ok := parseCreditAmount(snap.SpendLimit)
	if !ok || v <= 0 {
		return 0, false
	}
	return v, true
}

// creditPeriods groups the account's credit readings by spend_reset_at.
func (vp *vendorPricer) creditPeriods(accountID string, snapReset *time.Time, snapLimit float64) []costPeriod {
	readings, err := vp.s.routes.VendorCreditReadings(vp.ctx, accountID, time.Time{}, readingsHorizon)
	if err != nil {
		log.Printf("portal: vendor credit readings of %q failed: %v", accountID, err)
	}
	byEnd := groupCreditReadings(readings)
	if snapReset != nil {
		end := snapReset.UTC()
		if _, ok := byEnd[end.UnixNano()]; !ok {
			byEnd[end.UnixNano()] = &costPeriod{Start: end.Add(-creditPeriodFallback), End: end}
		}
	}
	out := make([]costPeriod, 0, len(byEnd))
	for _, p := range byEnd {
		if p.Limit <= 0 {
			p.Limit = snapLimit
		}
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].End.Before(out[j].End) })
	setCreditLowerBounds(out)
	return out
}

// groupCreditReadings makes one period per spend reset from the readings
// that carry one and a finite spend: its earliest reading as Start, a
// positive finite limit when one was read, and the readings themselves.
func groupCreditReadings(readings []routing.VendorCreditReading) map[int64]*costPeriod {
	byEnd := map[int64]*costPeriod{}
	for _, r := range readings {
		if r.SpendResetAt == nil || !finite(r.SpendUsed) {
			continue
		}
		end := r.SpendResetAt.UTC()
		p := byEnd[end.UnixNano()]
		if p == nil {
			p = &costPeriod{Start: r.At, End: end}
			byEnd[end.UnixNano()] = p
		}
		if r.At.Before(p.Start) {
			p.Start = r.At
		}
		if r.SpendLimit > 0 && finite(r.SpendLimit) {
			p.Limit = r.SpendLimit
		}
		p.Readings = append(p.Readings, calibrationReading{At: r.At, Value: r.SpendUsed})
	}
	return byEnd
}

// setCreditLowerBounds sets each period's Lower (periods sorted by End): the
// previous period's end, and for the first one creditPeriodFallback before
// its end, or its first reading if earlier.
func setCreditLowerBounds(periods []costPeriod) {
	for i := range periods {
		if i > 0 {
			periods[i].Lower = periods[i-1].End
			continue
		}
		periods[i].Lower = periods[i].End.Add(-creditPeriodFallback)
		if periods[i].Start.Before(periods[i].Lower) {
			periods[i].Lower = periods[i].Start
		}
	}
}

// windows loads the account's window index (each distinct reset with its
// length, windows of unknown length left out), cached for a minute.
func (vp *vendorPricer) windows(p *subscriptionPlan) {
	if p.indexed {
		return
	}
	p.indexed = true
	s := vp.s
	if s.usage == nil {
		return
	}
	id := p.info.acc.ID
	p.periods = s.vendorCostCaches.windowIndex.get(vp.ctx, id, s.costNow, func(ctx context.Context) ([]costPeriod, time.Duration) {
		buckets, err := s.usage.VendorTokenSums(ctx, usage.Query{ScopeAll: true, AccountID: id}, "")
		if err != nil {
			log.Printf("portal: vendor window index of %q failed: %v", id, err)
			return nil, 0
		}
		minutes := map[int64]int{}
		for _, b := range buckets {
			if b.WindowResetAt == nil {
				continue
			}
			k := b.WindowResetAt.UTC().UnixNano()
			minutes[k] = max(minutes[k], b.WindowMinutes)
		}
		out := make([]costPeriod, 0, len(minutes))
		for k, m := range minutes {
			if m > 0 {
				end := time.Unix(0, k).UTC()
				out = append(out, costPeriod{Start: end.Add(-time.Duration(m) * time.Minute), End: end, Minutes: m})
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].End.Before(out[j].End) })
		return out, openPeriodTTL
	})
	// The cached slice is shared; this call may insert windows into its own copy.
	p.periods = append([]costPeriod(nil), p.periods...)
}

// periodIndex finds the period ending at end; -1 when there is none.
func (p *subscriptionPlan) periodIndex(end time.Time) int {
	i := sort.Search(len(p.periods), func(i int) bool { return !p.periods[i].End.Before(end) })
	if i < len(p.periods) && p.periods[i].End.Equal(end) {
		return i
	}
	return -1
}

// windowFor resolves a row's window reading to the index's window, adding a
// window the (cached) index does not know yet. ok is false when the length is
// unknown both on the row and in the index.
//
// Transient: the index is cached for openPeriodTTL, and a window it does not
// know is added from the reading at hand. Until the index reloads, a window
// whose rows disagree on its length (some 0) can resolve differently in the
// row list (a row with minutes 0 falls back per R7) than in the totals (a
// bucket with the length adds the window), so the two may differ for up to a
// minute after such a window first appears.
func (vp *vendorPricer) windowFor(p *subscriptionPlan, reset time.Time, minutes int) (costPeriod, bool) {
	vp.windows(p)
	reset = reset.UTC()
	if i := p.periodIndex(reset); i >= 0 {
		return p.periods[i], true
	}
	if minutes <= 0 {
		return costPeriod{}, false
	}
	w := costPeriod{Start: reset.Add(-time.Duration(minutes) * time.Minute), End: reset, Minutes: minutes}
	i := sort.Search(len(p.periods), func(i int) bool { return p.periods[i].End.After(reset) })
	p.periods = append(p.periods, costPeriod{})
	copy(p.periods[i+1:], p.periods[i:])
	p.periods[i] = w
	return w, true
}

// calibration is the period's learned evidence: memoized per call, cached on
// the Service by (plan kind, account, reset, length, price-table version).
// kPrev is the factor of the most recent established period among the
// windowLookback before it.
func (vp *vendorPricer) calibration(p *subscriptionPlan, i int) windowCalibration {
	per := p.periods[i]
	wk := windowKey{AccountID: p.info.acc.ID, ResetAt: per.End}
	if c, ok := p.calibs[wk]; ok {
		return c
	}
	kind := "w"
	if p.credit {
		kind = "c"
	}
	// Vendor and model prefix decide each row's price lookup, so they key the
	// calibration with the price-table version.
	acc := p.info.acc
	key := fmt.Sprintf("%s|%s|%d|%d|%s|%s|%s", kind, wk.AccountID, wk.ResetAt.UnixNano(), per.Minutes,
		acc.Vendor, acc.ModelPrefix, vp.priceTable().Version())
	s := vp.s
	c := s.vendorCostCaches.calibrations.get(vp.ctx, key, s.costNow, func(ctx context.Context) (windowCalibration, time.Duration) {
		var kPrev float64
		if j := vp.establishedBefore(p, i); j >= 0 {
			kPrev = vp.calibration(p, j).Factor()
		}
		rows, ok := vp.calibrationRows(ctx, p, per)
		if !ok {
			return windowCalibration{}, 0
		}
		var out windowCalibration
		if p.credit {
			out = calibrateReadings(per.Readings, rows, kPrev, creditCalibrationGap, false)
		} else {
			out = calibrateWindow(rows, kPrev)
		}
		return out, calibrationTTL(per.End, s.costNow())
	})
	p.calibs[wk] = c
	return c
}

// calibrationRows reads the account's rows of the period (a window from its
// start minus the segment gap) and maps them for the engine: USD at today's
// price table; a window reading only on a row of this very window (R4).
func (vp *vendorPricer) calibrationRows(ctx context.Context, p *subscriptionPlan, per costPeriod) ([]calibrationRow, bool) {
	if vp.s.usage == nil {
		return nil, false
	}
	from := per.Start
	if !p.credit {
		from = from.Add(-calibrationGap)
	}
	events, err := vp.s.usage.VendorAccountEvents(ctx, p.info.acc.ID, from, per.End)
	if err != nil {
		log.Printf("portal: vendor cost calibration rows of %q failed: %v", p.info.acc.ID, err)
		return nil, false
	}
	rows := make([]calibrationRow, 0, len(events))
	for _, e := range events {
		row := calibrationRow{
			Start:       e.CreatedAt.Add(-time.Duration(e.LatencyMS) * time.Millisecond),
			End:         e.CreatedAt,
			FamilyOther: e.VendorWindowFamilyOther,
		}
		if price, ok := vp.price(p.info, vendorModel(e)); ok {
			row.USD, row.Priced = price.CostUSD(vendorTokens(e)), true
		}
		if !p.credit && e.AccountID != "" && e.VendorWindowPct >= 0 && e.VendorWindowResetAt != nil && e.VendorWindowResetAt.Equal(per.End) {
			row.HasReading, row.Pct = true, e.VendorWindowPct
		}
		rows = append(rows, row)
	}
	return rows, true
}

// establishedBefore is the most recent period among the windowLookback before
// period i whose factor is established; -1 when none.
func (vp *vendorPricer) establishedBefore(p *subscriptionPlan, i int) int {
	for j := i - 1; j >= 0 && j >= i-windowLookback; j-- {
		if vp.calibration(p, j).Established {
			return j
		}
	}
	return -1
}

// establishedAtOrBefore is the most recent established period ending at or
// before t; -1 when none (ruling R7).
func (vp *vendorPricer) establishedAtOrBefore(p *subscriptionPlan, t time.Time) int {
	i := sort.Search(len(p.periods), func(i int) bool { return p.periods[i].End.After(t) })
	for j := i - 1; j >= 0; j-- {
		if vp.calibration(p, j).Established {
			return j
		}
	}
	return -1
}

// slotKind says where a row's factor comes from.
type slotKind int

const (
	slotPeriod   slotKind = iota // the row's own window / credit period
	slotFallback                 // a row outside any usable period: the latest established one before it
	slotDefault                  // no period: manual factor or none
)

// shareSlot identifies how a row is priced; rows with equal slots cost the
// same per USD. end is the period's reset (UnixNano; 0 for slotDefault), price
// the price row in force.
type shareSlot struct {
	kind  slotKind
	end   int64
	price string
}

// slotFor places a row of the plan's account created at t with the given
// window reading.
func (vp *vendorPricer) slotFor(p *subscriptionPlan, t time.Time, reset *time.Time, minutes int) shareSlot {
	priceID := func(at time.Time) string {
		if pr, ok := priceAt(p.prices, at); ok {
			return pr.ID
		}
		return ""
	}
	switch {
	case p.credit:
		i := sort.Search(len(p.periods), func(i int) bool { return p.periods[i].End.After(t) })
		if i < len(p.periods) && !t.Before(p.periods[i].Lower) {
			return shareSlot{kind: slotPeriod, end: p.periods[i].End.UnixNano(), price: priceID(p.periods[i].Start)}
		}
	case reset != nil:
		if w, ok := vp.windowFor(p, *reset, minutes); ok {
			return shareSlot{kind: slotPeriod, end: w.End.UnixNano(), price: priceID(w.Start)}
		}
	default:
		vp.windows(p)
	}
	if j := vp.establishedAtOrBefore(p, t); j >= 0 {
		return shareSlot{kind: slotFallback, end: p.periods[j].End.UnixNano(), price: priceID(t)}
	}
	return shareSlot{kind: slotDefault, price: priceID(t)}
}

// share prices a slot: the period's own established factor (learned), else
// the latest established one among the windowLookback before it
// (fallback_learned), else the price's manual factor, else none.
func (vp *vendorPricer) share(p *subscriptionPlan, slot shareSlot) windowCost {
	price, ok := slotPrice(p.prices, slot.price)
	if !ok {
		return windowCost{Method: vendorCostNone}
	}
	switch slot.kind {
	case slotPeriod:
		return vp.periodShare(p, price, p.periodIndex(time.Unix(0, slot.end)))
	case slotFallback:
		j := p.periodIndex(time.Unix(0, slot.end))
		c := vp.calibration(p, j)
		return learnedShare(vendorCostFallbackLearn, c, p.unitPrice(price, p.periods[j]), price.Currency)
	default:
		if p.credit {
			return manualShare(price, p.unitPrice(price, costPeriod{Limit: p.limit}))
		}
		return manualShare(price, windowPrice(price.MonthlyPrice, assumedWindowMinutes))
	}
}

// slotPrice is the price entry a slot names; ok is false for none, an
// unknown id, or a monthly price no share can be computed from.
func slotPrice(prices []routing.VendorAccountPrice, id string) (routing.VendorAccountPrice, bool) {
	if id == "" {
		return routing.VendorAccountPrice{}, false
	}
	var price routing.VendorAccountPrice
	found := false
	for _, pr := range prices {
		if pr.ID == id {
			price, found = pr, true
		}
	}
	return price, found && finite(price.MonthlyPrice) && price.MonthlyPrice >= 0
}

// periodShare prices a row of period i: the period's own established factor,
// else the latest established one before it, else the manual factor.
func (vp *vendorPricer) periodShare(p *subscriptionPlan, price routing.VendorAccountPrice, i int) windowCost {
	unit := p.unitPrice(price, p.periods[i])
	if c := vp.calibration(p, i); c.Established {
		return learnedShare(vendorCostLearned, c, unit, price.Currency)
	}
	if j := vp.establishedBefore(p, i); j >= 0 {
		return learnedShare(vendorCostFallbackLearn, vp.calibration(p, j), unit, price.Currency)
	}
	return manualShare(price, unit)
}

// unitPrice is the price a factor of period per applies with: the window
// price, or for a credit plan the monthly price per percent of the limit.
func (p *subscriptionPlan) unitPrice(price routing.VendorAccountPrice, per costPeriod) float64 {
	if p.credit {
		return price.MonthlyPrice * 100 / per.Limit
	}
	return windowPrice(price.MonthlyPrice, per.Minutes)
}

// learnedShare is a share priced with calibration c's factor.
func learnedShare(method vendorCostMethod, c windowCalibration, unit float64, currency string) windowCost {
	return windowCost{Currency: currency, Method: method, Factor: c.Factor(), WindowPrice: unit, Calibration: c}
}

// manualShare is a share priced with the price's manual factor; none without
// a usable one.
func manualShare(price routing.VendorAccountPrice, unit float64) windowCost {
	if price.ManualFactor == nil || !finite(*price.ManualFactor) || *price.ManualFactor < 0 {
		return windowCost{Method: vendorCostNone}
	}
	return windowCost{Currency: price.Currency, Method: vendorCostManual, Factor: *price.ManualFactor, WindowPrice: unit}
}

// boundaries are the instants at which a row's slot can change with its
// creation time alone: price changes, credit period bounds, and the ends of
// established windows (where window-less rows switch to that window).
func (vp *vendorPricer) boundaries(p *subscriptionPlan) []time.Time {
	var out []time.Time
	for _, pr := range p.prices {
		out = append(out, pr.ValidFrom)
	}
	if !p.credit {
		vp.windows(p)
	}
	for i, per := range p.periods {
		if p.credit {
			out = append(out, per.Lower, per.End)
		} else if vp.calibration(p, i).Established {
			out = append(out, per.End)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Before(out[j]) })
	return out
}

// addCost adds amount in currency to sums, in EUR when it converts; estimated
// marks a subscription share, which makes the whole sum an estimate.
func (vp *vendorPricer) addCost(sums *vendorCostSums, amount float64, currency string, estimated bool) {
	if amount == 0 || !finite(amount) {
		return
	}
	sums.Estimated = sums.Estimated || estimated
	cost, unit := toEURIfPossible(amount, currency, vp.usdPerEUR())
	if unit == vendorCostUnitEUR {
		sums.CostEUR += cost
	} else {
		sums.CostUSD += cost
	}
}
