// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"math"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"testing"
	"time"
)

func TestVendorAccountPriceRoundTripAndHistory(t *testing.T) {
	e := newVendorMemberEnv(t)
	acc := e.accounts[routing.VendorShareLevelShared]
	e.link(acc.ID)
	owner := token(vendorAuthzOwnerID)
	now := e.svc.clock().UTC()

	empty, err := e.svc.VendorAccountPrice(e.ctx, owner, acc.ID)
	if err != nil {
		t.Fatalf("empty GET: %v", err)
	}
	if empty.Current != nil || empty.History == nil || len(empty.History) != 0 || empty.AutoUsageRefresh {
		t.Fatalf("empty GET = %+v, want no current, a non-nil empty history, switch off", empty)
	}

	factor := 2.5
	first := now.AddDate(0, -2, 0).Format(time.RFC3339)
	dto, err := e.svc.SetVendorAccountPrice(e.ctx, owner, acc.ID, VendorAccountPriceInput{
		MonthlyPrice: 20, Currency: "EUR", ManualFactor: &factor, ValidFrom: &first,
	})
	if err != nil {
		t.Fatalf("first PUT: %v", err)
	}
	if dto.Current == nil || dto.Current.MonthlyPrice != 20 || dto.Current.Currency != "EUR" ||
		dto.Current.ManualFactor == nil || *dto.Current.ManualFactor != 2.5 || len(dto.History) != 1 {
		t.Fatalf("first PUT = %+v", dto)
	}
	if !dto.AutoUsageRefresh {
		t.Error("the first price stored must turn the auto pull on")
	}
	got, err := e.svc.VendorAccountPrice(e.ctx, owner, acc.ID)
	if err != nil || got.Current == nil || got.Current.MonthlyPrice != 20 || !got.AutoUsageRefresh {
		t.Fatalf("GET after PUT = %+v, %v", got, err)
	}

	// A second price valid from now becomes current; a future one does not.
	if _, err := e.svc.SetVendorAccountPrice(e.ctx, owner, acc.ID, VendorAccountPriceInput{MonthlyPrice: 25, Currency: "USD"}); err != nil {
		t.Fatalf("second PUT: %v", err)
	}
	future := now.AddDate(0, 1, 0).Format(time.RFC3339)
	dto, err = e.svc.SetVendorAccountPrice(e.ctx, owner, acc.ID, VendorAccountPriceInput{MonthlyPrice: 99, Currency: "USD", ValidFrom: &future})
	if err != nil {
		t.Fatalf("future PUT: %v", err)
	}
	if len(dto.History) != 3 {
		t.Fatalf("history length = %d, want 3 (append-only)", len(dto.History))
	}
	if dto.Current == nil || dto.Current.MonthlyPrice != 25 || dto.Current.Currency != "USD" || dto.Current.ManualFactor != nil {
		t.Errorf("current = %+v, want the 25 USD price valid now", dto.Current)
	}
	if dto.History[0].MonthlyPrice != 20 || dto.History[2].MonthlyPrice != 99 {
		t.Errorf("history not ValidFrom ascending: %+v", dto.History)
	}
}

func TestVendorAccountPriceAutoSwitch(t *testing.T) {
	e := newVendorMemberEnv(t)
	acc := e.accounts[routing.VendorShareLevelShared]
	owner := token(vendorAuthzOwnerID)
	put := func(auto *bool) VendorAccountPriceDTO {
		t.Helper()
		dto, err := e.svc.SetVendorAccountPrice(e.ctx, owner, acc.ID, VendorAccountPriceInput{MonthlyPrice: 10, Currency: "EUR", AutoUsageRefresh: auto})
		if err != nil {
			t.Fatalf("PUT: %v", err)
		}
		if stored := e.reload(acc.ID).AutoUsageRefresh; stored != dto.AutoUsageRefresh {
			t.Fatalf("stored switch %v != DTO %v", stored, dto.AutoUsageRefresh)
		}
		return dto
	}
	if !put(nil).AutoUsageRefresh {
		t.Error("first PUT without the field: switch should be on")
	}
	if put(boolPtr(false)).AutoUsageRefresh {
		t.Error("explicit false should turn it off")
	}
	if put(nil).AutoUsageRefresh {
		t.Error("a later PUT without the field must keep it off")
	}
	if !put(boolPtr(true)).AutoUsageRefresh {
		t.Error("explicit true should turn it on")
	}
}

func TestVendorAccountPriceFirstPriceExplicitFalseStaysOff(t *testing.T) {
	e := newVendorMemberEnv(t)
	acc := e.accounts[routing.VendorShareLevelNone]
	dto, err := e.svc.SetVendorAccountPrice(e.ctx, token(vendorAuthzOwnerID), acc.ID, VendorAccountPriceInput{MonthlyPrice: 10, Currency: "EUR", AutoUsageRefresh: boolPtr(false)})
	if err != nil || dto.AutoUsageRefresh || e.reload(acc.ID).AutoUsageRefresh {
		t.Fatalf("first PUT with false = %+v, %v; want the switch off", dto, err)
	}
}

// Turning the switch on must clear the auto pull's attempt slot, or the first
// pull waits out the 10 minute interval.
func TestVendorAccountPriceSwitchForgetsTheAutoPullSlot(t *testing.T) {
	e := newVendorMemberEnv(t)
	acc := e.accounts[routing.VendorShareLevelNone]
	now := e.svc.clock()
	if !e.svc.vendorAutoPulls.claim(acc.ID, now) {
		t.Fatal("setup claim failed")
	}
	e.svc.vendorAutoPulls.release(acc.ID)
	if e.svc.vendorAutoPulls.claim(acc.ID, now) {
		t.Fatal("setup: the slot should still be booked")
	}
	e.svc.vendorAutoPulls.release(acc.ID)
	if _, err := e.svc.SetVendorAccountPrice(e.ctx, token(vendorAuthzOwnerID), acc.ID, VendorAccountPriceInput{MonthlyPrice: 10, Currency: "EUR"}); err != nil {
		t.Fatal(err)
	}
	if !e.svc.vendorAutoPulls.claim(acc.ID, now) {
		t.Error("the slot was not forgotten after the switch changed")
	}
}

func TestVendorAccountPriceAuthorization(t *testing.T) {
	e := newVendorMemberEnv(t)
	shared := e.accounts[routing.VendorShareLevelShared]
	none := e.accounts[routing.VendorShareLevelNone]
	e.link(shared.ID)
	in := VendorAccountPriceInput{MonthlyPrice: 10, Currency: "EUR"}

	// A co-manager of a shared account may read and write.
	cm := token("usr_cm", "admin")
	if _, err := e.svc.SetVendorAccountPrice(e.ctx, cm, shared.ID, in); err != nil {
		t.Errorf("cm PUT at shared: %v", err)
	}
	if _, err := e.svc.VendorAccountPrice(e.ctx, cm, shared.ID); err != nil {
		t.Errorf("cm GET at shared: %v", err)
	}

	// A user with only usage access (member) is told 403 on both verbs.
	if _, err := e.svc.VendorAccountPrice(e.ctx, e.member, shared.ID); !errors.Is(err, ErrVendorAccountForbidden) {
		t.Errorf("member GET err = %v, want forbidden", err)
	}
	if _, err := e.svc.SetVendorAccountPrice(e.ctx, e.member, shared.ID, in); !errors.Is(err, ErrVendorAccountForbidden) {
		t.Errorf("member PUT err = %v, want forbidden", err)
	}

	// Strangers and a CM of a private account get 404.
	for name, c := range map[string]struct {
		id  string
		tok auth.Token
	}{
		"stranger":   {shared.ID, token("usr_stranger")},
		"cm at none": {none.ID, cm},
	} {
		if _, err := e.svc.VendorAccountPrice(e.ctx, c.tok, c.id); !errors.Is(err, ErrVendorAccountNotFound) {
			t.Errorf("%s GET err = %v, want not found", name, err)
		}
		if _, err := e.svc.SetVendorAccountPrice(e.ctx, c.tok, c.id, in); !errors.Is(err, ErrVendorAccountNotFound) {
			t.Errorf("%s PUT err = %v, want not found", name, err)
		}
	}
	// System scope reads any account but never bypasses the write gate.
	if _, err := e.svc.SetVendorAccountPrice(e.ctx, token("usr_s", "system", "admin"), none.ID, in); !errors.Is(err, ErrVendorAccountNotFound) && !errors.Is(err, ErrVendorAccountForbidden) {
		t.Errorf("system PUT err = %v, want a refusal", err)
	}
	prices, _ := e.routes.VendorAccountPrices(e.ctx, none.ID)
	if len(prices) != 0 {
		t.Errorf("a refused PUT stored %d prices", len(prices))
	}
}

func TestVendorAccountPriceValidation(t *testing.T) {
	e := newVendorMemberEnv(t)
	acc := e.accounts[routing.VendorShareLevelShared]
	owner := token(vendorAuthzOwnerID)
	now := e.svc.clock().UTC()
	far := now.AddDate(1, 0, 1).Format(time.RFC3339)
	ok := now.AddDate(0, 11, 0).Format(time.RFC3339)
	zero, neg, nan, inf := 0.0, -1.0, math.NaN(), math.Inf(1)
	bad := "yesterday"
	cases := map[string]VendorAccountPriceInput{
		"zero price":     {MonthlyPrice: 0, Currency: "EUR"},
		"negative price": {MonthlyPrice: -5, Currency: "EUR"},
		"nan price":      {MonthlyPrice: nan, Currency: "EUR"},
		"inf price":      {MonthlyPrice: inf, Currency: "EUR"},
		"-inf price":     {MonthlyPrice: -inf, Currency: "EUR"},
		"currency CHF":   {MonthlyPrice: 5, Currency: "CHF"},
		"lower currency": {MonthlyPrice: 5, Currency: "eur"},
		"empty currency": {MonthlyPrice: 5},
		"zero factor":    {MonthlyPrice: 5, Currency: "EUR", ManualFactor: &zero},
		"neg factor":     {MonthlyPrice: 5, Currency: "EUR", ManualFactor: &neg},
		"nan factor":     {MonthlyPrice: 5, Currency: "EUR", ManualFactor: &nan},
		"inf factor":     {MonthlyPrice: 5, Currency: "EUR", ManualFactor: &inf},
		"bad date":       {MonthlyPrice: 5, Currency: "EUR", ValidFrom: &bad},
		"too far ahead":  {MonthlyPrice: 5, Currency: "EUR", ValidFrom: &far},
	}
	for name, in := range cases {
		if _, err := e.svc.SetVendorAccountPrice(e.ctx, owner, acc.ID, in); !errors.Is(err, ErrVendorPriceInvalid) {
			t.Errorf("%s: err = %v, want ErrVendorPriceInvalid", name, err)
		}
	}
	if _, err := e.svc.SetVendorAccountPrice(e.ctx, owner, acc.ID, VendorAccountPriceInput{MonthlyPrice: 5, Currency: "USD", ValidFrom: &ok}); err != nil {
		t.Errorf("a date 11 months ahead was refused: %v", err)
	}
	prices, _ := e.routes.VendorAccountPrices(e.ctx, acc.ID)
	if len(prices) != 1 {
		t.Errorf("stored %d prices, want only the valid one", len(prices))
	}
}

func TestVendorAccountPriceUSDConvertible(t *testing.T) {
	e := newVendorMemberEnv(t)
	acc := e.accounts[routing.VendorShareLevelNone]
	owner := token(vendorAuthzOwnerID)
	dto, err := e.svc.VendorAccountPrice(e.ctx, owner, acc.ID)
	if err != nil || dto.USDConvertible {
		t.Fatalf("without a factor: %+v, %v", dto, err)
	}
	if _, err := e.svc.UpdateSystemSettings(e.ctx, systemToken(), UpdateSystemSettingsRequest{CurrencyUsdPerEur: floatPtr(1.1)}); err != nil {
		t.Fatal(err)
	}
	dto, err = e.svc.VendorAccountPrice(e.ctx, owner, acc.ID)
	if err != nil || !dto.USDConvertible {
		t.Fatalf("with a factor: %+v, %v", dto, err)
	}
}

// A PUT carrying only auto_usage_refresh flips the switch and appends no price,
// also when no price is stored yet; a member is still refused.
func TestVendorAccountPriceSwitchOnlyUpdate(t *testing.T) {
	e := newVendorMemberEnv(t)
	acc := e.accounts[routing.VendorShareLevelShared]
	e.link(acc.ID)
	owner := token(vendorAuthzOwnerID)

	dto, err := e.svc.SetVendorAccountPrice(e.ctx, owner, acc.ID, VendorAccountPriceInput{AutoUsageRefresh: boolPtr(true)})
	if err != nil {
		t.Fatalf("switch-only PUT without a price: %v", err)
	}
	if !dto.AutoUsageRefresh || len(dto.History) != 0 || dto.Current != nil || !e.reload(acc.ID).AutoUsageRefresh {
		t.Fatalf("switch-only PUT = %+v, want switch on and no history", dto)
	}

	if _, err := e.svc.SetVendorAccountPrice(e.ctx, owner, acc.ID, VendorAccountPriceInput{MonthlyPrice: 10, Currency: "EUR"}); err != nil {
		t.Fatal(err)
	}
	dto, err = e.svc.SetVendorAccountPrice(e.ctx, owner, acc.ID, VendorAccountPriceInput{AutoUsageRefresh: boolPtr(false)})
	if err != nil {
		t.Fatalf("switch-only off: %v", err)
	}
	if dto.AutoUsageRefresh || len(dto.History) != 1 || dto.Current == nil || dto.Current.MonthlyPrice != 10 {
		t.Fatalf("switch-only off = %+v, want switch off, history still 1", dto)
	}

	if _, err := e.svc.SetVendorAccountPrice(e.ctx, e.member, acc.ID, VendorAccountPriceInput{AutoUsageRefresh: boolPtr(true)}); !errors.Is(err, ErrVendorAccountForbidden) {
		t.Errorf("member switch-only err = %v, want forbidden", err)
	}
}

func TestVendorAccountPriceSwitchOnlyForgetsTheAutoPullSlot(t *testing.T) {
	e := newVendorMemberEnv(t)
	acc := e.accounts[routing.VendorShareLevelNone]
	now := e.svc.clock()
	if !e.svc.vendorAutoPulls.claim(acc.ID, now) {
		t.Fatal("setup claim failed")
	}
	e.svc.vendorAutoPulls.release(acc.ID)
	if _, err := e.svc.SetVendorAccountPrice(e.ctx, token(vendorAuthzOwnerID), acc.ID, VendorAccountPriceInput{AutoUsageRefresh: boolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	if !e.svc.vendorAutoPulls.claim(acc.ID, now) {
		t.Error("the slot was not forgotten after the switch-only change")
	}
}

func TestVendorAccountPriceEmptyAndPartialInputsAreInvalid(t *testing.T) {
	e := newVendorMemberEnv(t)
	acc := e.accounts[routing.VendorShareLevelNone]
	owner := token(vendorAuthzOwnerID)
	factor := 2.0
	from := e.svc.clock().UTC().Format(time.RFC3339)
	cases := map[string]VendorAccountPriceInput{
		"nothing":                {},
		"currency only":          {Currency: "EUR", AutoUsageRefresh: boolPtr(true)},
		"factor only":            {ManualFactor: &factor, AutoUsageRefresh: boolPtr(true)},
		"valid_from only":        {ValidFrom: &from, AutoUsageRefresh: boolPtr(true)},
		"price without currency": {MonthlyPrice: 5, AutoUsageRefresh: boolPtr(true)},
	}
	for name, in := range cases {
		if _, err := e.svc.SetVendorAccountPrice(e.ctx, owner, acc.ID, in); !errors.Is(err, ErrVendorPriceInvalid) {
			t.Errorf("%s: err = %v, want ErrVendorPriceInvalid", name, err)
		}
	}
	prices, _ := e.routes.VendorAccountPrices(e.ctx, acc.ID)
	if len(prices) != 0 || e.reload(acc.ID).AutoUsageRefresh {
		t.Errorf("an invalid input changed state: %d prices", len(prices))
	}
}
