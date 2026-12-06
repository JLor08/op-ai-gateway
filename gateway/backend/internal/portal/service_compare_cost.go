// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"log"
	"op-ai-gateway/internal/pricing"
	"op-ai-gateway/internal/usage"
)

// ErrCompareModelUnknown is returned by Usage and UsageGroups when
// Query.CompareModel resolves to no usable price in the table in force (a
// stale preference, or an override removed since). The gateway handlers map
// it to HTTP 400.
var ErrCompareModelUnknown = errors.New("compare model unknown")

// CompareModelDTO is one model the Activity view can compare its cost with:
// its id, whether the table prices cache reads and writes for it (without a
// price they are billed as input), and the effective per-token prices in USD
// per 1M tokens that the cost is computed with. A cache price the table lacks
// is reported as the input price, because that is what the cost uses.
type CompareModelDTO struct {
	ID                string  `json:"id"`
	HasCacheRead      bool    `json:"has_cache_read"`
	HasCacheWrite     bool    `json:"has_cache_write"`
	InputPerMTok      float64 `json:"input_per_mtok"`
	OutputPerMTok     float64 `json:"output_per_mtok"`
	CacheReadPerMTok  float64 `json:"cache_read_per_mtok"`
	CacheWritePerMTok float64 `json:"cache_write_per_mtok"`
}

// perMTok converts a per-token USD price to USD per 1M tokens.
func perMTok(perToken float64) float64 { return perToken * 1e6 }

// orInput is a cache price, or the input price when the table has none.
func orInput(price, input float64) float64 {
	if price == 0 {
		return input
	}
	return price
}

// CompareModels lists the models of the effective price table (snapshot plus
// overrides) that carry a usable price, sorted by id.
func (s *Service) CompareModels(ctx context.Context) ([]CompareModelDTO, error) {
	entries := s.priceTable(ctx).Models()
	out := make([]CompareModelDTO, 0, len(entries))
	for _, e := range entries {
		out = append(out, CompareModelDTO{
			ID:                e.ID,
			HasCacheRead:      e.Price.CacheReadPerToken > 0,
			HasCacheWrite:     e.Price.CacheWritePerToken > 0,
			InputPerMTok:      perMTok(e.Price.InputPerToken),
			OutputPerMTok:     perMTok(e.Price.OutputPerToken),
			CacheReadPerMTok:  perMTok(orInput(e.Price.CacheReadPerToken, e.Price.InputPerToken)),
			CacheWritePerMTok: perMTok(orInput(e.Price.CacheWritePerToken, e.Price.InputPerToken)),
		})
	}
	return out, nil
}

// compareModelPrice resolves the price of the compare model model. A model
// the table does not price, or an override priced at zero both ways (which
// Lookup returns but CompareModels leaves out), is ErrCompareModelUnknown: a
// choice the picker hides answers 400, not a cost of 0.
func (s *Service) compareModelPrice(ctx context.Context, model string) (pricing.Price, error) {
	p, ok := s.priceTable(ctx).Lookup("", model, "")
	if !ok || !p.Priced() {
		return pricing.Price{}, ErrCompareModelUnknown
	}
	return p, nil
}

// compareSum is the compare cost of one key: usd, whether any of its rows was
// estimated, and whether it holds any token-metered row at all (a key without
// one keeps a nil cost rather than 0).
type compareSum struct {
	usd       float64
	estimated bool
	metered   bool
}

// priceCompareBuckets prices the store's compare buckets with p, per key. Each
// bucket carries its own long-context tier decision, so summing never moves a
// request across the tier boundary.
func priceCompareBuckets(p pricing.Price, buckets []usage.CompareBucket) map[string]compareSum {
	out := make(map[string]compareSum)
	for _, b := range buckets {
		sum := out[b.Key]
		sum.usd += p.CostUSDTier(pricing.Tokens{
			Input:      b.InputTokens,
			Output:     b.OutputTokens,
			CacheRead:  b.CacheReadTokens,
			CacheWrite: b.CacheWriteTokens,
		}, b.LongContext)
		sum.estimated = sum.estimated || b.Estimated > 0
		sum.metered = sum.metered || b.Requests > 0
		out[b.Key] = sum
	}
	return out
}

// cost is sum as a row or group value: nil without a token-metered
// request or when the figure is not finite.
func (cs compareSum) cost() *float64 {
	if !cs.metered || !finite(cs.usd) {
		return nil
	}
	usd := cs.usd
	return &usd
}

// attachCompareCost prices the rows of one page with p. q is the scoped query
// the page was read with; the compare read is restricted to the page's ids (an
// empty page reads nothing), while the store still sees each row's whole chain.
// It is best-effort like the vendor sums: a failed read is logged and leaves
// every compare value nil.
//
// The page's owner filter is dropped: the list matches it against the user id
// or, in the all-users scope, the display name, the compare read only against
// the user id, so keeping it would blank rows an owner-name filter selected.
// The ids already pin the rows, and every scope field stays.
func (s *Service) attachCompareCost(ctx context.Context, q usage.Query, p pricing.Price, rows []usage.Row) {
	if len(rows) == 0 {
		return
	}
	ids := make([]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	q.IDs = ids
	q.Owner = ""
	buckets, err := s.usage.CompareTokenSums(ctx, q, usage.CompareGroupByEvent)
	if err != nil {
		log.Printf("portal: compare token sums failed: %v", err)
		return
	}
	sums := priceCompareBuckets(p, buckets)
	for i := range rows {
		sum, ok := sums[rows[i].ID]
		if !ok {
			continue
		}
		if cost := sum.cost(); cost != nil {
			rows[i].CompareCostUSD = cost
			rows[i].CompareCostEstimated = sum.estimated
		}
	}
}

// compareGroupSums prices the groups of q (grouped by groupBy) with p. Like the
// vendor sums it is best-effort: a failed read is logged and yields no sums.
// The groups' own aggregate matches the owner filter against the user id only,
// as the compare read does, so q is passed as it is.
func (s *Service) compareGroupSums(ctx context.Context, q usage.Query, p pricing.Price, groupBy string) map[string]compareSum {
	buckets, err := s.usage.CompareTokenSums(ctx, q, groupBy)
	if err != nil {
		log.Printf("portal: compare token sums failed: %v", err)
		return nil
	}
	return priceCompareBuckets(p, buckets)
}
