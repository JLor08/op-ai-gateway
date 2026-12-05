// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"slices"
	"sort"
	"time"
)

// The configuration and display of the vendor cost limits: the admin budget
// on a user or service (LimitConfigDTO), and the owner's per-user and total
// caps on a vendor account (this file's account routes), plus the reading a
// member sees of the limits that apply to them. Every figure shown is the
// enforced one: it comes from the same spend helpers VendorLimitsFor uses
// (vendorSpendQuery, priceBuckets, spendIn), over the same UTC periods.

// ErrVendorLimitInvalid is a rejected vendor cost limit: an amount that is not
// a positive finite number, a currency other than EUR/USD, a period other than
// day, week or month, or a tolerance outside 0-100 (a 400; nothing is written).
var ErrVendorLimitInvalid = errors.New("vendor_limit.invalid")

const (
	// defaultVendorLimitTolerancePct is the tolerance of a limit that names none.
	defaultVendorLimitTolerancePct = 10.0
	maxVendorLimitTolerancePct     = 100.0
)

// VendorCostLimitDTO is one owner-set limit on a vendor account. A nil
// TolerancePct on write means the default (10); on read it is always set.
type VendorCostLimitDTO struct {
	Amount       float64  `json:"amount"`
	Currency     string   `json:"currency"`
	Period       string   `json:"period"`
	TolerancePct *float64 `json:"tolerance_pct"`
}

// VendorAccountLimitsInput replaces an account's limits: a nil (or absent)
// scope deletes that scope's limit.
type VendorAccountLimitsInput struct {
	PerUser *VendorCostLimitDTO `json:"per_user"`
	Total   *VendorCostLimitDTO `json:"total"`
}

// VendorLimitReadingDTO is one applicable limit with the spend of its current
// UTC period. Spend and Amount are omitted when the viewer may not see the
// figures (a member's view of an account total) or the spend could not be
// read; Status and Reset are always there. Reset is RFC 3339 (UTC). Failed
// marks a spend that could not be read: Spend is absent and Status is the
// fail-open "ok", which says nothing about the spend, so a client shows the
// status as unknown.
type VendorLimitReadingDTO struct {
	Kind              string   `json:"kind"`
	AccountID         string   `json:"account_id,omitempty"`
	Spend             *float64 `json:"spend,omitempty"`
	Amount            *float64 `json:"amount,omitempty"`
	Currency          string   `json:"currency"`
	Period            string   `json:"period"`
	Reset             string   `json:"reset"`
	TolerancePct      float64  `json:"tolerance_pct"`
	Status            string   `json:"status"`
	ConversionMissing bool     `json:"conversion_missing,omitempty"`
	Failed            bool     `json:"failed,omitempty"`
}

// VendorUserLimitRowDTO is one non-owner principal's spend on the account in
// the per-user limit's period. Kind is "user" or "service"; Label follows the
// cost report (display name or service name, never an e-mail; empty and
// Deleted for a principal that no longer exists). ConversionMissing marks a
// spend that left out cost in the other currency because currency_usd_per_eur
// is unset (as the enforcement counts it).
type VendorUserLimitRowDTO struct {
	Key               string  `json:"key"`
	Label             string  `json:"label"`
	Kind              string  `json:"kind"`
	Deleted           bool    `json:"deleted,omitempty"`
	Spend             float64 `json:"spend"`
	Currency          string  `json:"currency"`
	Status            string  `json:"status"`
	ConversionMissing bool    `json:"conversion_missing,omitempty"`
}

// VendorAccountLimitsDTO is the owner's (or co-manager's) view of an account's
// limits. Users is never nil; it is empty without a per-user limit.
// PerUserConversionMissing is set when any row's ConversionMissing is: the
// per-user cap's currency differs from cost on the account and no factor
// converts it, so that cost counts 0 against the cap.
type VendorAccountLimitsDTO struct {
	PerUser                  *VendorCostLimitDTO     `json:"per_user"`
	Total                    *VendorCostLimitDTO     `json:"total"`
	TotalReading             *VendorLimitReadingDTO  `json:"total_reading,omitempty"`
	Users                    []VendorUserLimitRowDTO `json:"users"`
	PerUserConversionMissing bool                    `json:"per_user_conversion_missing,omitempty"`
}

// validateVendorCost checks one vendor cost limit and returns its period (the
// default is month) and tolerance (the default is 10). The currency is matched
// case-sensitively; NaN and Inf are refused although the JSON decoder cannot
// produce them, since internal callers can.
func validateVendorCost(amount float64, currency, period string, tolerance *float64) (string, float64, error) {
	if !finite(amount) || amount <= 0 {
		return "", 0, ErrVendorLimitInvalid
	}
	if currency != vendorCostUnitEUR && currency != vendorCostUnitUSD {
		return "", 0, ErrVendorLimitInvalid
	}
	switch period {
	case "":
		period = routing.LimitPeriodMonth
	case routing.LimitPeriodDay, routing.LimitPeriodWeek, routing.LimitPeriodMonth:
	default:
		return "", 0, ErrVendorLimitInvalid
	}
	tol := defaultVendorLimitTolerancePct
	if tolerance != nil {
		tol = *tolerance
	}
	if !finite(tol) || tol < 0 || tol > maxVendorLimitTolerancePct {
		return "", 0, ErrVendorLimitInvalid
	}
	return period, tol, nil
}

// validateVendorCostBudget validates the vendor budget of a LimitConfigDTO. All
// four fields unset is "off"; any of them set needs a valid amount and
// currency.
func validateVendorCostBudget(dto LimitConfigDTO) (amount float64, currency, period string, tol float64, err error) {
	if dto.VendorCostBudget == 0 && dto.VendorCostBudgetCurrency == "" && dto.VendorCostBudgetPeriod == "" && dto.VendorCostTolerancePct == nil {
		return 0, "", "", 0, nil
	}
	period, tol, err = validateVendorCost(dto.VendorCostBudget, dto.VendorCostBudgetCurrency, dto.VendorCostBudgetPeriod, dto.VendorCostTolerancePct)
	if err != nil {
		return 0, "", "", 0, err
	}
	return dto.VendorCostBudget, dto.VendorCostBudgetCurrency, period, tol, nil
}

// vendorReadingDTO renders r; figures false leaves Spend and Amount out. A
// failed read has no spend to show.
func vendorReadingDTO(r VendorLimitReading, figures bool) VendorLimitReadingDTO {
	dto := VendorLimitReadingDTO{
		Kind: string(r.Kind), AccountID: r.AccountID, Currency: r.Currency, Period: r.Period,
		Reset: r.Reset.UTC().Format(time.RFC3339), TolerancePct: r.TolerancePct, Status: string(r.Status),
		ConversionMissing: r.ConversionMissing, Failed: r.Failed,
	}
	if figures {
		amount := r.Amount
		dto.Amount = &amount
		if !r.Failed {
			spend := r.Spend
			dto.Spend = &spend
		}
	}
	return dto
}

// limitUsageFor is limitUsage plus the vendor budget's reading when cfg has one.
func (s *Service) limitUsageFor(ctx context.Context, principalType, principalID string, cfg routing.LimitConfig) LimitUsageDTO {
	now := s.clock().UTC()
	out := limitUsage(ctx, s.routes, principalType, principalID, cfg, now)
	if cfg.VendorCostBudget > 0 {
		l := vendorLimit{
			kind: VendorLimitBudget, amount: cfg.VendorCostBudget, currency: cfg.VendorCostBudgetCurrency,
			period: cfg.VendorCostBudgetPeriod, tolerancePct: cfg.VendorCostTolerancePct,
		}
		dto := vendorReadingDTO(s.vendorLimitReading(ctx, l, principalType, principalID, now), true)
		out.VendorCost = &dto
	}
	return out
}

func vendorCostLimitDTO(l routing.VendorAccountCostLimit) *VendorCostLimitDTO {
	tol := l.TolerancePct
	return &VendorCostLimitDTO{Amount: l.Amount, Currency: l.Currency, Period: l.Period, TolerancePct: &tol}
}

// VendorAccountLimits returns the account's per-user and total limits, the
// total's reading and each non-owner principal's spend against the per-user
// limit. Gate: authorizeVendorAccountPrice (read, then operate: a member is
// told 403, a stranger 404).
func (s *Service) VendorAccountLimits(ctx context.Context, principal auth.Token, id string) (VendorAccountLimitsDTO, error) {
	acc, err := s.authorizeVendorAccountPrice(ctx, principal, id)
	if err != nil {
		return VendorAccountLimitsDTO{}, err
	}
	return s.vendorAccountLimitsDTO(ctx, acc)
}

// SetVendorAccountLimits replaces the account's limits with in (a nil scope
// deletes it) and returns the new view. Both scopes are validated before
// either is written. Same gate as VendorAccountLimits.
func (s *Service) SetVendorAccountLimits(ctx context.Context, principal auth.Token, id string, in VendorAccountLimitsInput) (VendorAccountLimitsDTO, error) {
	acc, err := s.authorizeVendorAccountPrice(ctx, principal, id)
	if err != nil {
		return VendorAccountLimitsDTO{}, err
	}
	scopes := []struct {
		scope routing.VendorCostLimitScope
		dto   *VendorCostLimitDTO
	}{{routing.VendorCostLimitPerUser, in.PerUser}, {routing.VendorCostLimitTotal, in.Total}}
	rows := make([]*routing.VendorAccountCostLimit, len(scopes))
	for i, sc := range scopes {
		if sc.dto == nil {
			continue
		}
		period, tol, err := validateVendorCost(sc.dto.Amount, sc.dto.Currency, sc.dto.Period, sc.dto.TolerancePct)
		if err != nil {
			return VendorAccountLimitsDTO{}, err
		}
		rows[i] = &routing.VendorAccountCostLimit{
			AccountID: acc.ID, Scope: sc.scope, Amount: sc.dto.Amount, Currency: sc.dto.Currency, Period: period, TolerancePct: tol,
		}
	}
	// The gateway reads the configuration through a cache: drop it whatever
	// the writes end in.
	defer s.invalidateVendorLimitConfig(acc.ID, "", "")
	for i, sc := range scopes {
		var err error
		if rows[i] != nil {
			err = s.routes.SetVendorAccountCostLimit(ctx, *rows[i])
		} else {
			err = s.routes.DeleteVendorAccountCostLimit(ctx, acc.ID, sc.scope)
		}
		if err != nil {
			return VendorAccountLimitsDTO{}, err
		}
	}
	// Dropped again before the read below: it goes through the same cache.
	s.invalidateVendorLimitConfig(acc.ID, "", "")
	return s.vendorAccountLimitsDTO(ctx, acc)
}

func (s *Service) vendorAccountLimitsDTO(ctx context.Context, acc routing.VendorAccount) (VendorAccountLimitsDTO, error) {
	out := VendorAccountLimitsDTO{Users: []VendorUserLimitRowDTO{}}
	rows, err := s.routes.VendorAccountCostLimits(ctx, acc.ID)
	if err != nil {
		return VendorAccountLimitsDTO{}, err
	}
	now := s.costNow()
	var perUser *routing.VendorAccountCostLimit
	for i, r := range rows {
		switch r.Scope {
		case routing.VendorCostLimitPerUser:
			out.PerUser = vendorCostLimitDTO(r)
			perUser = &rows[i]
		case routing.VendorCostLimitTotal:
			out.Total = vendorCostLimitDTO(r)
			l := vendorLimit{
				kind: VendorLimitTotal, accountID: acc.ID, amount: r.Amount, currency: r.Currency,
				period: r.Period, tolerancePct: r.TolerancePct,
			}
			reading := vendorReadingDTO(s.vendorLimitReading(ctx, l, "", "", now), true)
			out.TotalReading = &reading
		}
	}
	if perUser != nil {
		out.Users = s.vendorUserLimitRows(ctx, acc, *perUser, now)
		out.PerUserConversionMissing = slices.ContainsFunc(out.Users, func(r VendorUserLimitRowDTO) bool { return r.ConversionMissing })
	}
	return out, nil
}

// vendorUserLimitRows is every non-owner principal's spend on acc over the
// per-user limit's current period, largest first. One read per principal kind
// (grouped by user, grouped by service), priced as the enforcement prices
// them: a user's row is what vendorSpendQuery's UserID query counts, a
// service's what its service query counts. The owner is exempt from the limit
// and not listed. A failed read leaves the list empty (best effort, like the
// cost report).
func (s *Service) vendorUserLimitRows(ctx context.Context, acc routing.VendorAccount, lim routing.VendorAccountCostLimit, now time.Time) []VendorUserLimitRowDTO {
	out := []VendorUserLimitRowDTO{}
	if s.usage == nil {
		return out
	}
	period := lim.Period
	if routing.PeriodStart(period, now).IsZero() {
		period = routing.LimitPeriodMonth
	}
	q := usage.Query{ScopeAll: true, AccountID: acc.ID, TimeFrom: routing.PeriodStart(period, now), TimeTo: now}
	vp := s.newVendorPricer(ctx)
	for _, kind := range []string{"user", "service"} {
		rows, ok := s.vendorUserLimitRowsOfKind(ctx, acc, lim, q, vp, kind)
		if !ok {
			return []VendorUserLimitRowDTO{}
		}
		out = append(out, rows...)
	}
	sortVendorUserLimitRows(out)
	return out
}

// vendorUserLimitRowsOfKind is the unsorted rows of one principal kind ("user"
// or "service") for vendorUserLimitRows; ok is false when the read failed.
func (s *Service) vendorUserLimitRowsOfKind(ctx context.Context, acc routing.VendorAccount, lim routing.VendorAccountCostLimit, q usage.Query, vp *vendorPricer, kind string) ([]VendorUserLimitRowDTO, bool) {
	buckets, err := s.usage.VendorTokenSums(ctx, q, kind)
	if err != nil {
		s.vendorLimits.logFailure("portal: vendor limit rows read failed (account %q): %v", acc.ID, err)
		return nil, false
	}
	var out []VendorUserLimitRowDTO
	for key, sum := range vp.priceBuckets(q, kind, buckets) {
		if key == "" || (kind == "user" && key == acc.OwnerUserID) {
			continue
		}
		spend, missing := spendIn(sum, lim.Currency, vp.usdPerEUR())
		label, deleted := s.vendorCostUserLabel(ctx, key)
		if kind == "service" {
			label, deleted = s.vendorCostServiceLabel(ctx, key)
		}
		out = append(out, VendorUserLimitRowDTO{
			Key: key, Label: label, Kind: kind, Deleted: deleted, Spend: spend, Currency: lim.Currency,
			Status: string(vendorLimitStatus(spend, lim.Amount, lim.TolerancePct)), ConversionMissing: missing,
		})
	}
	return out, true
}

// sortVendorUserLimitRows orders rows by spend (largest first), then kind, then key.
func sortVendorUserLimitRows(rows []VendorUserLimitRowDTO) {
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.Spend != b.Spend {
			return a.Spend > b.Spend
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Key < b.Key
	})
}

// MyVendorLimits returns the principal's own vendor cost limits with their
// current spend: the admin budget, and for each vendor account the principal
// can route to (the grant enumerator) its per-user and total limits. Only
// limits that are set are returned. An account total's Spend and Amount are
// left out for a non-operator unless the account's owner shares usage with
// members; the per-user and budget figures are always the viewer's own.
func (s *Service) MyVendorLimits(ctx context.Context, principal auth.Token) ([]VendorLimitReadingDTO, error) {
	out := []VendorLimitReadingDTO{}
	principalType, principalID := vendorLimitPrincipal(principal)
	if principalType == "" || s.routes == nil {
		return out, nil
	}
	now := s.costNow()
	cfg, err := s.cachedPrincipalLimits(ctx, principalType, principalID)
	if err != nil {
		return nil, err
	}
	if cfg.VendorCostBudget > 0 {
		l := vendorLimit{
			kind: VendorLimitBudget, amount: cfg.VendorCostBudget, currency: cfg.VendorCostBudgetCurrency,
			period: cfg.VendorCostBudgetPeriod, tolerancePct: cfg.VendorCostTolerancePct,
		}
		out = append(out, vendorReadingDTO(s.vendorLimitReading(ctx, l, principalType, principalID, now), true))
	}
	if !s.VendorAccountsEnabled(ctx) {
		return out, nil
	}
	accounts, err := s.VendorAccountsForRouting(ctx, principal)
	if err != nil {
		return nil, err
	}
	for _, acc := range accounts {
		limits, err := s.applicableVendorLimits(ctx, principalType, principalID, acc.ID)
		if err != nil {
			return nil, err
		}
		for _, l := range limits {
			if l.kind == VendorLimitBudget {
				continue
			}
			figures := l.kind != VendorLimitTotal || acc.ShareUsageWithMembers || s.authorizeVendorAccountOperate(ctx, principal, acc) == nil
			out = append(out, vendorReadingDTO(s.vendorLimitReading(ctx, l, principalType, principalID, now), figures))
		}
	}
	return out, nil
}
