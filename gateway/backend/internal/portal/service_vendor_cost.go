// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"log"
	"op-ai-gateway/internal/pricing"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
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
// set; otherwise it stays USD). Subscription accounts get only the
// API-equivalent here. Accounts are resolved once per distinct id and the
// factor is read once per call. CostEUR is never touched, and nothing here
// feeds budgets, limits or aggregates.
func (s *Service) attachVendorCost(ctx context.Context, rows []usage.Row) {
	vp := s.newVendorPricer(ctx)
	for i := range rows {
		row := &rows[i]
		if row.AccountID == "" || row.BillingUnit != usage.BillingUnitTokens {
			continue
		}
		info := vp.account(row.AccountID)
		row.VendorCostMethod = string(vendorCostNone)
		price, ok := vp.price(info, vendorModel(row.Event))
		if !ok {
			continue
		}
		equiv := price.CostUSD(vendorTokens(row.Event))
		row.APIEquivUSD = &equiv
		if !info.found {
			continue
		}
		if info.acc.AuthType == routing.VendorAuthAPIKey {
			cost, unit := toEURIfPossible(equiv, vendorCostUnitUSD, vp.usdPerEUR())
			row.VendorCost, row.VendorCostUnit = &cost, unit
			row.VendorCostMethod = string(vendorCostAPIPrice)
		}
		// Subscription accounts: their estimated share of the plan fee is
		// attached here by a later task; until then the method stays none.
	}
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
}

func (s *Service) newVendorPricer(ctx context.Context) *vendorPricer {
	return &vendorPricer{s: s, ctx: ctx, accounts: map[string]vendorAccountInfo{}}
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
	if vp.table == nil {
		vp.table = vp.s.priceTable(vp.ctx)
	}
	if info.found {
		return vp.table.Lookup(info.acc.Vendor, model, info.acc.ModelPrefix)
	}
	return vp.table.Lookup("", model, "")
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
type vendorCostSums struct {
	APIEquivUSD, CostEUR, CostUSD float64
	Unpriced                      int
}

// priceVendorBuckets prices token buckets (usage.Store.VendorTokenSums) and
// totals them per bucket Key. The tier of a bucket comes from its LongContext
// flag, not from its summed tokens. A bucket whose model has no price counts
// its requests as Unpriced; subscription accounts and deleted accounts get the
// API-equivalent only, an api-key account also its cost (EUR when a factor is
// set, else USD).
func (s *Service) priceVendorBuckets(ctx context.Context, buckets []usage.VendorTokenBucket) map[string]vendorCostSums {
	vp := s.newVendorPricer(ctx)
	out := map[string]vendorCostSums{}
	for _, b := range buckets {
		sums := out[b.Key]
		info := vp.account(b.AccountID)
		price, ok := vp.price(info, b.ProviderModel)
		if !ok {
			sums.Unpriced += b.Requests
			out[b.Key] = sums
			continue
		}
		equiv := price.CostUSDTier(pricing.Tokens{
			Input: b.InputTokens, Output: b.OutputTokens, CacheRead: b.CachedTokens, CacheWrite: b.CacheWriteTokens,
		}, b.LongContext)
		sums.APIEquivUSD += equiv
		if info.found && info.acc.AuthType == routing.VendorAuthAPIKey {
			cost, unit := toEURIfPossible(equiv, vendorCostUnitUSD, vp.usdPerEUR())
			if unit == vendorCostUnitEUR {
				sums.CostEUR += cost
			} else {
				sums.CostUSD += cost
			}
		}
		out[b.Key] = sums
	}
	return out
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
