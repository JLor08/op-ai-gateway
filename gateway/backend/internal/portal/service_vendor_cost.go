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
	var table *pricing.Table
	var usdPerEUR float64
	var factorRead bool
	accounts := map[string]vendorAccountInfo{}
	for i := range rows {
		row := &rows[i]
		if row.AccountID == "" || row.BillingUnit != usage.BillingUnitTokens {
			continue
		}
		if table == nil {
			table = s.priceTable(ctx)
		}
		if !factorRead {
			factorRead = true
			if s.settings != nil {
				if values, err := s.settings.SystemSettings(ctx); err == nil {
					usdPerEUR = CurrencyUsdPerEur(values)
				}
			}
		}
		info, cached := accounts[row.AccountID]
		if !cached {
			info = s.lookupVendorAccountForCost(ctx, row.AccountID)
			accounts[row.AccountID] = info
		}

		model := row.ProviderModel
		if model == "" {
			model = row.Model
		}
		row.VendorCostMethod = string(vendorCostNone)
		var price pricing.Price
		var ok bool
		if info.found {
			price, ok = table.Lookup(info.acc.Vendor, model, info.acc.ModelPrefix)
		} else {
			price, ok = table.Lookup("", model, "")
		}
		if !ok {
			continue
		}
		equiv := price.CostUSD(vendorTokens(row.Event))
		row.APIEquivUSD = &equiv
		if !info.found {
			continue
		}
		if info.acc.AuthType == routing.VendorAuthAPIKey {
			cost, unit := toEURIfPossible(equiv, vendorCostUnitUSD, usdPerEUR)
			row.VendorCost, row.VendorCostUnit = &cost, unit
			row.VendorCostMethod = string(vendorCostAPIPrice)
		}
		// Subscription accounts: their estimated share of the plan fee is
		// attached here by a later task; until then the method stays none.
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
