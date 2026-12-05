// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"fmt"
	"op-ai-gateway/internal/pricing"
	"op-ai-gateway/internal/usage"
)

// ErrCompareModelUnknown is returned by Usage and UsageGroups when
// Query.CompareModel resolves to no usable price in the table in force (a
// stale preference, or an override removed since). The gateway handlers map
// it to HTTP 400.
var ErrCompareModelUnknown = errors.New("compare model unknown")

// CompareModelDTO is one model the Activity view can compare its cost with:
// its id, and whether the table prices cache reads and writes for it (without
// a price they are billed as input).
type CompareModelDTO struct {
	ID            string `json:"id"`
	HasCacheRead  bool   `json:"has_cache_read"`
	HasCacheWrite bool   `json:"has_cache_write"`
}

// CompareModels lists the models of the effective price table (snapshot plus
// overrides) that carry a usable price, sorted by id.
func (s *Service) CompareModels(ctx context.Context) ([]CompareModelDTO, error) {
	entries := s.priceTable(ctx).Models()
	out := make([]CompareModelDTO, 0, len(entries))
	for _, e := range entries {
		out = append(out, CompareModelDTO{
			ID:            e.ID,
			HasCacheRead:  e.Price.CacheReadPerToken > 0,
			HasCacheWrite: e.Price.CacheWritePerToken > 0,
		})
	}
	return out, nil
}

// compareModelPrice resolves the price of the compare model model.
func (s *Service) compareModelPrice(ctx context.Context, model string) (pricing.Price, error) {
	p, ok := s.priceTable(ctx).Lookup("", model, "")
	if !ok {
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
func (s *Service) attachCompareCost(ctx context.Context, q usage.Query, p pricing.Price, rows []usage.Row) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	q.IDs = ids
	buckets, err := s.usage.CompareTokenSums(ctx, q, usage.CompareGroupByEvent)
	if err != nil {
		return fmt.Errorf("usage compare: %w", err)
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
	return nil
}

// compareGroupSums prices the groups of q (grouped by groupBy) with p.
func (s *Service) compareGroupSums(ctx context.Context, q usage.Query, p pricing.Price, groupBy string) (map[string]compareSum, error) {
	buckets, err := s.usage.CompareTokenSums(ctx, q, groupBy)
	if err != nil {
		return nil, fmt.Errorf("usage compare: %w", err)
	}
	return priceCompareBuckets(p, buckets), nil
}
