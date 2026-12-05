// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"math"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"time"
)

// ErrVendorPriceInvalid is a rejected subscription price: a non-positive or
// non-finite price or factor, a currency other than EUR/USD, or a malformed or
// too distant valid_from (a 400, answered after the 404/403 gate; nothing is
// written).
var ErrVendorPriceInvalid = errors.New("vendor_price.invalid")

// VendorAccountPriceEntryDTO is one entry of an account's price history.
// ManualFactor is the owner's own conversion factor replacing the derived one:
// credits per USD for a credit-plan account, window-percent per USD for a
// window account. nil means none.
type VendorAccountPriceEntryDTO struct {
	ValidFrom    string   `json:"valid_from"`
	MonthlyPrice float64  `json:"monthly_price"`
	Currency     string   `json:"currency"`
	ManualFactor *float64 `json:"manual_factor"`
}

// VendorAccountPriceDTO is the price view of an account: the entry in force now
// (nil without prices), the whole history (ValidFrom ascending, never nil),
// whether the system has a EUR->USD factor, and the auto-pull switch.
type VendorAccountPriceDTO struct {
	Current          *VendorAccountPriceEntryDTO  `json:"current"`
	History          []VendorAccountPriceEntryDTO `json:"history"`
	USDConvertible   bool                         `json:"usd_convertible"`
	AutoUsageRefresh bool                         `json:"auto_usage_refresh"`
}

// VendorAccountPriceInput appends a price. ValidFrom nil means now;
// AutoUsageRefresh nil keeps the switch, except that the first price stored
// turns it on. An input with no price field at all (no price, currency, factor
// or valid_from) and only AutoUsageRefresh set is the switch-only form: it sets
// the switch and appends no price, also when none is stored yet. An input with
// neither, or with only some of the price fields, is invalid.
type VendorAccountPriceInput struct {
	MonthlyPrice     float64  `json:"monthly_price"`
	Currency         string   `json:"currency"`
	ManualFactor     *float64 `json:"manual_factor"`
	ValidFrom        *string  `json:"valid_from"`
	AutoUsageRefresh *bool    `json:"auto_usage_refresh"`
}

// VendorAccountPrice returns the account's price history. It needs the read gate
// and then the operate gate (owner, or a CM at shared/full); a member who can
// only use the account is told 403, a stranger 404.
func (s *Service) VendorAccountPrice(ctx context.Context, principal auth.Token, id string) (VendorAccountPriceDTO, error) {
	acc, err := s.authorizeVendorAccountPrice(ctx, principal, id)
	if err != nil {
		return VendorAccountPriceDTO{}, err
	}
	return s.vendorAccountPriceDTO(ctx, acc)
}

// SetVendorAccountPrice appends a price entry (the history is append-only) and,
// per the input, sets the auto-pull switch. Same gate as VendorAccountPrice.
func (s *Service) SetVendorAccountPrice(ctx context.Context, principal auth.Token, id string, in VendorAccountPriceInput) (VendorAccountPriceDTO, error) {
	acc, err := s.authorizeVendorAccountPrice(ctx, principal, id)
	if err != nil {
		return VendorAccountPriceDTO{}, err
	}
	if in.MonthlyPrice == 0 && in.Currency == "" && in.ManualFactor == nil && in.ValidFrom == nil && in.AutoUsageRefresh != nil {
		return s.setVendorAutoUsageRefreshOnly(ctx, acc, *in.AutoUsageRefresh)
	}
	now := s.clock().UTC()
	validFrom, err := validateVendorPrice(in, now)
	if err != nil {
		return VendorAccountPriceDTO{}, err
	}
	existing, err := s.routes.VendorAccountPrices(ctx, acc.ID)
	if err != nil {
		return VendorAccountPriceDTO{}, err
	}
	entry := routing.VendorAccountPrice{
		ID: "vap_" + compactRandomHex(16), AccountID: acc.ID, ValidFrom: validFrom,
		MonthlyPrice: in.MonthlyPrice, Currency: in.Currency, CreatedAt: now, CreatedBy: principal.UserID,
	}
	if in.ManualFactor != nil {
		f := *in.ManualFactor
		entry.ManualFactor = &f
	}
	if err := s.routes.AddVendorAccountPrice(ctx, entry); err != nil {
		return VendorAccountPriceDTO{}, err
	}
	auto := acc.AutoUsageRefresh
	switch {
	case in.AutoUsageRefresh != nil:
		auto = *in.AutoUsageRefresh
	case len(existing) == 0:
		auto = true
	}
	if auto != acc.AutoUsageRefresh {
		if err := s.routes.SetVendorAccountAutoUsageRefresh(ctx, acc.ID, auto); err != nil {
			return VendorAccountPriceDTO{}, err
		}
		// A switch turned on must not wait out the attempt slot of the last pull.
		s.vendorAutoPulls.forget(acc.ID)
		acc.AutoUsageRefresh = auto
	}
	return s.vendorAccountPriceDTO(ctx, acc)
}

// setVendorAutoUsageRefreshOnly is the switch-only PUT: no price row is written.
func (s *Service) setVendorAutoUsageRefreshOnly(ctx context.Context, acc routing.VendorAccount, auto bool) (VendorAccountPriceDTO, error) {
	if auto != acc.AutoUsageRefresh {
		if err := s.routes.SetVendorAccountAutoUsageRefresh(ctx, acc.ID, auto); err != nil {
			return VendorAccountPriceDTO{}, err
		}
		s.vendorAutoPulls.forget(acc.ID)
		acc.AutoUsageRefresh = auto
	}
	return s.vendorAccountPriceDTO(ctx, acc)
}

// authorizeVendorAccountPrice is the gate of both verbs: the module flag, the
// read gate, then the operate gate.
func (s *Service) authorizeVendorAccountPrice(ctx context.Context, principal auth.Token, id string) (routing.VendorAccount, error) {
	if err := s.requireVendorAccountsEnabled(ctx); err != nil {
		return routing.VendorAccount{}, err
	}
	acc, _, err := s.authorizeVendorAccountRead(ctx, principal, id)
	if err != nil {
		return routing.VendorAccount{}, err
	}
	if err := s.authorizeVendorAccountOperate(ctx, principal, acc); err != nil {
		return routing.VendorAccount{}, err
	}
	return acc, nil
}

// validateVendorPrice checks in and returns its valid-from instant (UTC). The
// currency is matched case-sensitively; NaN and Inf are refused although the
// JSON decoder cannot produce them, since internal callers can.
func validateVendorPrice(in VendorAccountPriceInput, now time.Time) (time.Time, error) {
	if !(in.MonthlyPrice > 0) || math.IsInf(in.MonthlyPrice, 0) {
		return time.Time{}, ErrVendorPriceInvalid
	}
	if in.Currency != "EUR" && in.Currency != "USD" {
		return time.Time{}, ErrVendorPriceInvalid
	}
	if f := in.ManualFactor; f != nil && (!(*f > 0) || math.IsInf(*f, 0)) {
		return time.Time{}, ErrVendorPriceInvalid
	}
	if in.ValidFrom == nil {
		return now, nil
	}
	t, err := time.Parse(time.RFC3339, *in.ValidFrom)
	if err != nil || t.After(now.AddDate(1, 0, 0)) {
		return time.Time{}, ErrVendorPriceInvalid
	}
	return t.UTC(), nil
}

func (s *Service) vendorAccountPriceDTO(ctx context.Context, acc routing.VendorAccount) (VendorAccountPriceDTO, error) {
	prices, err := s.routes.VendorAccountPrices(ctx, acc.ID)
	if err != nil {
		return VendorAccountPriceDTO{}, err
	}
	dto := VendorAccountPriceDTO{
		History:          make([]VendorAccountPriceEntryDTO, 0, len(prices)),
		USDConvertible:   s.CurrencyUsdPerEur(ctx) > 0,
		AutoUsageRefresh: acc.AutoUsageRefresh,
	}
	for _, p := range prices {
		dto.History = append(dto.History, vendorPriceEntryDTO(p))
	}
	if cur, ok := priceAt(prices, s.clock()); ok {
		e := vendorPriceEntryDTO(cur)
		dto.Current = &e
	}
	return dto, nil
}

func vendorPriceEntryDTO(p routing.VendorAccountPrice) VendorAccountPriceEntryDTO {
	e := VendorAccountPriceEntryDTO{
		ValidFrom: p.ValidFrom.UTC().Format(time.RFC3339), MonthlyPrice: p.MonthlyPrice, Currency: p.Currency,
	}
	if p.ManualFactor != nil {
		f := *p.ManualFactor
		e.ManualFactor = &f
	}
	return e
}
