// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"fmt"
	"log"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/pricing"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
	"time"
)

// vendorCostMethod says how a row's vendor cost was derived.
type vendorCostMethod string

const (
	vendorCostAPIPrice      vendorCostMethod = "api_price"
	vendorCostLearned       vendorCostMethod = "learned"
	vendorCostFallbackLearn vendorCostMethod = "fallback_learned"
	vendorCostManual        vendorCostMethod = "manual"
	vendorCostNone          vendorCostMethod = "none"
	vendorCostUnitEUR                        = "EUR"
	vendorCostUnitUSD                        = "USD"
)

// vendorTokens is the token vector a vendor row is priced on.
func vendorTokens(e usage.Event) pricing.Tokens {
	return pricing.Tokens{
		Input:      int64(e.InputTokens),
		Output:     int64(e.OutputTokens),
		CacheRead:  int64(e.CachedTokens),
		CacheWrite: int64(e.CacheWriteTokens),
	}
}

// toEURIfPossible converts amount to EUR when it is in USD and a positive
// factor (USD per EUR) is known; otherwise the amount stays as it is.
func toEURIfPossible(amount float64, currency string, usdPerEUR float64) (float64, string) {
	if currency == vendorCostUnitUSD && usdPerEUR > 0 {
		return amount / usdPerEUR, vendorCostUnitEUR
	}
	return amount, currency
}

// vendorAccountInfo is what pricing needs of an account; found is false for a
// deleted (or unreadable) one.
type vendorAccountInfo struct {
	acc   routing.VendorAccount
	found bool
}

// attachVendorCost prices each token-metered vendor row (non-empty AccountID)
// at read time, right after attachUsageCost: APIEquivUSD is the row's tokens
// at the list price of its model, and an api-key account's request costs
// exactly that (VendorCost, converted to EUR when currency_usd_per_eur is
// set; otherwise it stays USD). A subscription account's request costs its
// share of the plan fee (vendor_cost_resolver.go), resolved once per distinct
// (account, window) rather than per row. Accounts are resolved once per
// distinct id and the factor is read once per call. CostEUR is never touched,
// and nothing here feeds budgets or limits. viewer decides, per account,
// whether a learned factor's evidence is shown (vendorEvidenceVisible).
func (s *Service) attachVendorCost(ctx context.Context, viewer auth.Token, rows []usage.Row) {
	vp := s.newVendorPricer(ctx)
	vp.viewer = viewer
	for i := range rows {
		row := &rows[i]
		if row.AccountID == "" || row.BillingUnit != usage.BillingUnitTokens {
			continue
		}
		vp.priceRow(row)
	}
}

// rowCost is what one vendor row costs before the currency conversion: the
// amount in its currency, the method, and for a subscription share the window
// cost it came from (the tooltip's evidence).
type rowCost struct {
	amount   float64
	currency string
	method   vendorCostMethod
	share    windowCost
}

// priceRow sets row's API-equivalent and, when the account prices it, its
// vendor cost and tooltip evidence. Method is none until a cost is set.
func (vp *vendorPricer) priceRow(row *usage.Row) {
	info := vp.account(row.AccountID)
	row.VendorCostMethod = string(vendorCostNone)
	price, ok := vp.price(info, vendorModel(row.Event))
	if !ok {
		return
	}
	equiv := price.CostUSD(vendorTokens(row.Event))
	row.APIEquivUSD = &equiv
	if !info.found {
		return
	}
	rc, ok := vp.rowCost(info, row, equiv)
	if !ok {
		return
	}
	cost, unit := toEURIfPossible(rc.amount, rc.currency, vp.usdPerEUR())
	if !finite(cost) {
		// a bad price never yields an unmarshalable figure
		return
	}
	row.VendorCost, row.VendorCostUnit = &cost, unit
	row.VendorCostMethod = string(rc.method)
	attachCostEvidence(row, rc.share, vp.evidenceVisible(info.acc))
}

// rowCost prices a row of a found account: an api-key request at its
// API-equivalent, a subscription request at its share of the plan fee. ok is
// false when the account prices nothing (no price, no factor, another type).
func (vp *vendorPricer) rowCost(info vendorAccountInfo, row *usage.Row, equiv float64) (rowCost, bool) {
	switch info.acc.AuthType {
	case routing.VendorAuthAPIKey:
		return rowCost{amount: equiv, currency: vendorCostUnitUSD, method: vendorCostAPIPrice}, true
	case routing.VendorAuthSubscription:
		wc, ok := vp.rowShare(info, row)
		if !ok {
			return rowCost{}, false
		}
		return rowCost{amount: equiv * wc.perUSD(), currency: wc.Currency, method: wc.Method, share: wc}, true
	default:
		return rowCost{}, false
	}
}

// rowShare is the window cost a subscription row is priced with, memoized per
// (account, slot); ok is false without a plan or when the method is none.
func (vp *vendorPricer) rowShare(info vendorAccountInfo, row *usage.Row) (windowCost, bool) {
	plan := vp.plan(info)
	if plan == nil {
		return windowCost{}, false
	}
	slot := vp.slotFor(plan, row.CreatedAt, row.VendorWindowResetAt, row.VendorWindowMinutes)
	key := shareKey{account: info.acc.ID, slot: slot}
	wc, seen := vp.shares[key]
	if !seen {
		wc = vp.share(plan, slot)
		vp.shares[key] = wc
	}
	return wc, wc.Method != vendorCostNone
}

// evidenceVisible memoizes vendorEvidenceVisible for the pricer's viewer per
// account.
func (vp *vendorPricer) evidenceVisible(acc routing.VendorAccount) bool {
	visible, ok := vp.evidence[acc.ID]
	if !ok {
		visible = vp.s.vendorEvidenceVisible(vp.ctx, vp.viewer, acc)
		vp.evidence[acc.ID] = visible
	}
	return visible
}

// vendorEvidenceVisible reports whether principal may see the evidence of a
// learned factor on acc's rows: the API-equivalent spend it was learned from
// is the whole account's, every user's requests included. A system admin may;
// otherwise the vendor operate gate decides (the owner, or a co-manager at
// share level shared or full). A mere user of a shared account may not, and
// a store error reads as no.
func (s *Service) vendorEvidenceVisible(ctx context.Context, principal auth.Token, acc routing.VendorAccount) bool {
	if isSystem(principal) {
		return true
	}
	return s.authorizeVendorAccountOperate(ctx, principal, acc) == nil
}

// attachCostEvidence sets a subscription row's tooltip evidence: the factor it
// was priced with, and for a learned one the spend it was learned from when
// withSpend allows it. Nothing is set for a method without a factor or a
// non-finite figure.
func attachCostEvidence(row *usage.Row, wc windowCost, withSpend bool) {
	switch wc.Method {
	case vendorCostLearned, vendorCostFallbackLearn:
		if usd := wc.Calibration.SumUSD; withSpend && finite(usd) {
			row.VendorCostEvidenceUSD = &usd
		}
	case vendorCostManual:
	default:
		return
	}
	if f := wc.Factor; finite(f) {
		row.VendorCostFactor = &f
	}
}

// shareKey memoizes a priced slot per account within one call.
type shareKey struct {
	account string
	slot    shareSlot
}

// vendorModel is the model a vendor row is priced on.
func vendorModel(e usage.Event) string {
	if e.ProviderModel != "" {
		return e.ProviderModel
	}
	return e.Model
}

// vendorPricer resolves what pricing needs once per call: the price table, the
// currency factor and each distinct account, all read lazily so a call without
// vendor rows reads nothing.
type vendorPricer struct {
	s         *Service
	ctx       context.Context
	table     *pricing.Table
	factor    float64
	factorSet bool
	accounts  map[string]vendorAccountInfo
	plans     map[string]*subscriptionPlan
	// shares memoizes a row's window cost per (account, slot).
	shares map[shareKey]windowCost
	// viewer is whom rows are priced for (attachVendorCost only); evidence
	// memoizes, per account id, whether the viewer may see a factor's evidence.
	viewer   auth.Token
	evidence map[string]bool
}

func (s *Service) newVendorPricer(ctx context.Context) *vendorPricer {
	return &vendorPricer{
		s: s, ctx: ctx, accounts: map[string]vendorAccountInfo{}, plans: map[string]*subscriptionPlan{},
		shares: map[shareKey]windowCost{}, evidence: map[string]bool{},
	}
}

// priceTable is the call's price table, read once.
func (vp *vendorPricer) priceTable() *pricing.Table {
	if vp.table == nil {
		vp.table = vp.s.priceTable(vp.ctx)
	}
	return vp.table
}

// account resolves id, memoized.
func (vp *vendorPricer) account(id string) vendorAccountInfo {
	info, ok := vp.accounts[id]
	if !ok {
		info = vp.s.lookupVendorAccountForCost(vp.ctx, id)
		vp.accounts[id] = info
	}
	return info
}

// price looks model up for the account (a deleted account uses the
// vendor-agnostic lookup).
func (vp *vendorPricer) price(info vendorAccountInfo, model string) (pricing.Price, bool) {
	table := vp.priceTable()
	if info.found {
		return table.Lookup(info.acc.Vendor, model, info.acc.ModelPrefix)
	}
	return table.Lookup("", model, "")
}

// usdPerEUR is the configured currency factor (0 = unset), read once.
func (vp *vendorPricer) usdPerEUR() float64 {
	if !vp.factorSet {
		vp.factorSet = true
		if vp.s.settings != nil {
			if values, err := vp.s.settings.SystemSettings(vp.ctx); err == nil {
				vp.factor = CurrencyUsdPerEur(values)
			}
		}
	}
	return vp.factor
}

// vendorCostSums is the priced total of a set of vendor token buckets.
// Estimated is set once a subscription share (method learned,
// fallback_learned or manual) entered CostEUR or CostUSD; api-key cost is
// exact and leaves it unset.
type vendorCostSums struct {
	APIEquivUSD, CostEUR, CostUSD float64
	Unpriced                      int
	Estimated                     bool
}

// priceVendorBuckets prices token buckets (usage.Store.VendorTokenSums of q
// grouped by groupBy) and totals them per bucket Key. The tier of a bucket
// comes from its LongContext flag, not from its summed tokens. A bucket whose
// model has no price counts its requests as Unpriced; deleted accounts get the
// API-equivalent only, an api-key account also its cost, a subscription
// account its share of the plan fee by the same per-row rule as
// attachVendorCost, per (account, window) (EUR when a factor is set, else
// USD). A subscription bucket whose rows the rule prices differently by
// creation time (a credit plan, or rows without a window) is split at the
// instants where the price can change (splitSubscriptionBuckets).
func (s *Service) priceVendorBuckets(ctx context.Context, q usage.Query, groupBy string, buckets []usage.VendorTokenBucket) map[string]vendorCostSums {
	return s.newVendorPricer(ctx).priceBuckets(q, groupBy, buckets)
}

// priceBuckets is priceVendorBuckets on an existing pricer, so a caller that
// prices several sets of buckets reads each account, its prices and its
// usage snapshot once.
func (vp *vendorPricer) priceBuckets(q usage.Query, groupBy string, buckets []usage.VendorTokenBucket) map[string]vendorCostSums {
	out := map[string]vendorCostSums{}
	ambiguous := map[string][]pricedBucket{}
	var ambiguousOrder []string
	for _, b := range buckets {
		sums := out[b.Key]
		info := vp.account(b.AccountID)
		price, ok := vp.price(info, b.ProviderModel)
		if !ok {
			sums.Unpriced += b.Requests
			out[b.Key] = sums
			continue
		}
		equiv := price.CostUSDTier(bucketTokens(b), b.LongContext)
		sums.APIEquivUSD += equiv
		switch {
		case !info.found:
		case info.acc.AuthType == routing.VendorAuthAPIKey:
			vp.addCost(&sums, equiv, vendorCostUnitUSD, false)
		case info.acc.AuthType == routing.VendorAuthSubscription:
			plan := vp.plan(info)
			if plan == nil {
				break
			}
			first := vp.slotFor(plan, b.FirstAt, b.WindowResetAt, b.WindowMinutes)
			if first != vp.slotFor(plan, b.LastAt, b.WindowResetAt, b.WindowMinutes) {
				if _, seen := ambiguous[b.AccountID]; !seen {
					ambiguousOrder = append(ambiguousOrder, b.AccountID)
				}
				ambiguous[b.AccountID] = append(ambiguous[b.AccountID], pricedBucket{bucket: b, price: price})
				break
			}
			if wc := vp.share(plan, first); wc.Method != vendorCostNone {
				vp.addCost(&sums, equiv*wc.perUSD(), wc.Currency, true)
			}
		}
		out[b.Key] = sums
	}
	for _, id := range ambiguousOrder {
		vp.splitSubscriptionBuckets(q, groupBy, vp.plan(vp.account(id)), ambiguous[id], out)
	}
	return out
}

// pricedBucket is a token bucket with its model price.
type pricedBucket struct {
	bucket usage.VendorTokenBucket
	price  pricing.Price
}

func bucketTokens(b usage.VendorTokenBucket) pricing.Tokens {
	return pricing.Tokens{Input: b.InputTokens, Output: b.OutputTokens, CacheRead: b.CachedTokens, CacheWrite: b.CacheWriteTokens}
}

// bucketIdentity is what VendorTokenSums groups a bucket by.
func bucketIdentity(b usage.VendorTokenBucket) string {
	reset := int64(-1)
	if b.WindowResetAt != nil {
		reset = b.WindowResetAt.UnixNano()
	}
	return fmt.Sprintf("%s\x00%s\x00%s\x00%t\x00%d\x00%d", b.Key, b.AccountID, b.ProviderModel, b.LongContext, reset, b.WindowMinutes)
}

// splitSubscriptionBuckets prices buckets of one subscription account whose
// rows span instants at which the per-row rule changes: for each boundary b
// at which some bucket's slot actually changes, it reads the same aggregate
// restricted to the account and to rows created in [b, latest row the
// aggregate saw], so the rows between two boundaries are the difference of
// two reads (exact, no time-precision edge) and each piece is priced at its
// own slot. These reads are not cached: one per such boundary per call. A
// failed read leaves these buckets at their API-equivalent (best effort, like
// every vendor total).
func (vp *vendorPricer) splitSubscriptionBuckets(q usage.Query, groupBy string, plan *subscriptionPlan, list []pricedBucket, out map[string]vendorCostSums) {
	hi := list[0].bucket.LastAt
	for _, pb := range list[1:] {
		if pb.bucket.LastAt.After(hi) {
			hi = pb.bucket.LastAt
		}
	}
	// changes reports whether bucket b's rows are priced differently on the two
	// sides of bound; only such bounds cost a read.
	changes := func(b usage.VendorTokenBucket, bound time.Time) bool {
		return bound.After(b.FirstAt) && !bound.After(b.LastAt) &&
			vp.slotFor(plan, bound.Add(-time.Nanosecond), b.WindowResetAt, b.WindowMinutes) !=
				vp.slotFor(plan, bound, b.WindowResetAt, b.WindowMinutes)
	}
	var bounds []time.Time
	for _, bound := range vp.boundaries(plan) {
		if len(bounds) > 0 && bound.Equal(bounds[len(bounds)-1]) {
			continue
		}
		for _, pb := range list {
			if changes(pb.bucket, bound) {
				bounds = append(bounds, bound)
				break
			}
		}
	}
	from := make([]map[string]usage.VendorTokenBucket, len(bounds))
	for k, b := range bounds {
		sq := q
		sq.AccountID = plan.info.acc.ID
		if sq.TimeFrom.Before(b) {
			sq.TimeFrom = b
		}
		// Rows recorded after the aggregate must not enter a split read: cap
		// it at the latest row the aggregate saw.
		if sq.TimeTo.IsZero() || sq.TimeTo.After(hi) {
			sq.TimeTo = hi
		}
		got, err := vp.s.usage.VendorTokenSums(vp.ctx, sq, groupBy)
		if err != nil {
			log.Printf("portal: vendor token sums split for %q failed: %v", plan.info.acc.ID, err)
			return
		}
		from[k] = make(map[string]usage.VendorTokenBucket, len(got))
		for _, g := range got {
			from[k][bucketIdentity(g)] = g
		}
	}
	for _, pb := range list {
		b := pb.bucket
		id := bucketIdentity(b)
		sums := out[b.Key]
		// remaining holds the tokens of b's rows created at or after at.
		remaining, at := bucketTokens(b), b.FirstAt
		priceUntil := func(rest pricing.Tokens) {
			piece := pricing.Tokens{
				Input: remaining.Input - rest.Input, Output: remaining.Output - rest.Output,
				CacheRead: remaining.CacheRead - rest.CacheRead, CacheWrite: remaining.CacheWrite - rest.CacheWrite,
			}
			wc := vp.share(plan, vp.slotFor(plan, at, b.WindowResetAt, b.WindowMinutes))
			if wc.Method != vendorCostNone {
				vp.addCost(&sums, pb.price.CostUSDTier(piece, b.LongContext)*wc.perUSD(), wc.Currency, true)
			}
			remaining = rest
		}
		for k, bound := range bounds {
			if !changes(b, bound) {
				continue
			}
			priceUntil(bucketTokens(from[k][id]))
			at = bound
		}
		priceUntil(pricing.Tokens{})
		out[b.Key] = sums
	}
}

// lookupVendorAccountForCost resolves one account, fail-soft: a missing
// routing store, a deleted account or a lookup error all read as not found.
func (s *Service) lookupVendorAccountForCost(ctx context.Context, id string) vendorAccountInfo {
	if s.routes == nil {
		return vendorAccountInfo{}
	}
	acc, err := s.routes.VendorAccountByID(ctx, id)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Printf("portal: vendor cost account lookup failed for %q: %v", id, err)
		}
		return vendorAccountInfo{}
	}
	return vendorAccountInfo{acc: acc, found: true}
}
