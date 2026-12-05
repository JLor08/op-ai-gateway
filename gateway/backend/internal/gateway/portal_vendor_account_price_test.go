// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"net/http"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"testing"
)

// GET|PUT /api/portal/vendor-accounts/{id}/price: the subscription price history
// and the auto-pull switch. portal.Service decides who may; these tests pin the
// route, the body and the status of each refusal.

func vendorPricePath(id string) string { return "/api/portal/vendor-accounts/" + id + "/price" }

func TestVendorAccountPriceOverHTTP(t *testing.T) {
	f, id := vaMemberFixture(t, routing.VendorShareLevelShared)
	path := vendorPricePath(id)
	decode := func(body []byte) portal.VendorAccountPriceDTO {
		t.Helper()
		var dto portal.VendorAccountPriceDTO
		if err := json.Unmarshal(body, &dto); err != nil {
			t.Fatalf("decode %s: %v", body, err)
		}
		return dto
	}

	// The owner (system admin here) round-trips a price.
	rec := vaDo(t, f.srv, http.MethodPut, path, vaSystemSecret, `{"monthly_price":20,"currency":"EUR","manual_factor":1.5}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner PUT = %d %s", rec.Code, rec.Body.String())
	}
	if dto := decode(rec.Body.Bytes()); dto.Current == nil || dto.Current.MonthlyPrice != 20 || !dto.AutoUsageRefresh {
		t.Errorf("owner PUT body = %+v", dto)
	}
	rec = vaDo(t, f.srv, http.MethodGet, path, vaSystemSecret, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("owner GET = %d %s", rec.Code, rec.Body.String())
	}
	if dto := decode(rec.Body.Bytes()); dto.Current == nil || dto.Current.Currency != "EUR" || len(dto.History) != 1 {
		t.Errorf("owner GET body = %+v", dto)
	}

	// The co-manager of a shared account may write.
	if rec := vaDo(t, f.srv, http.MethodPut, path, vaCMSecret, `{"monthly_price":25,"currency":"USD","auto_usage_refresh":false}`); rec.Code != http.StatusOK {
		t.Errorf("cm PUT = %d %s", rec.Code, rec.Body.String())
	} else if dto := decode(rec.Body.Bytes()); len(dto.History) != 2 || dto.AutoUsageRefresh {
		t.Errorf("cm PUT body = %+v", dto)
	}

	// The switch-only form flips the switch and appends no price; an empty body is invalid.
	if rec := vaDo(t, f.srv, http.MethodPut, path, vaSystemSecret, `{"auto_usage_refresh":true}`); rec.Code != http.StatusOK {
		t.Errorf("switch-only PUT = %d %s", rec.Code, rec.Body.String())
	} else if dto := decode(rec.Body.Bytes()); len(dto.History) != 2 || !dto.AutoUsageRefresh {
		t.Errorf("switch-only PUT body = %+v", dto)
	}
	requireStatusCode(t, "empty body", vaDo(t, f.srv, http.MethodPut, path, vaSystemSecret, `{}`), http.StatusBadRequest, "vendor_price.invalid")

	// A user with only usage access: 403 on both verbs.
	requireStatusCode(t, "member GET", vaDo(t, f.srv, http.MethodGet, path, vaOtherSecret, ""), http.StatusForbidden, "vendor_account.forbidden")
	requireStatusCode(t, "member PUT", vaDo(t, f.srv, http.MethodPut, path, vaOtherSecret, `{"monthly_price":1,"currency":"EUR"}`), http.StatusForbidden, "vendor_account.forbidden")

	// Validation is a 400 with vendor_price.invalid, and malformed JSON the usual 400.
	requireStatusCode(t, "currency CHF", vaDo(t, f.srv, http.MethodPut, path, vaSystemSecret, `{"monthly_price":1,"currency":"CHF"}`), http.StatusBadRequest, "vendor_price.invalid")
	requireStatusCode(t, "zero price", vaDo(t, f.srv, http.MethodPut, path, vaSystemSecret, `{"monthly_price":0,"currency":"EUR"}`), http.StatusBadRequest, "vendor_price.invalid")
	requireStatusCode(t, "bad body", vaDo(t, f.srv, http.MethodPut, path, vaSystemSecret, `{"monthly_price":`), http.StatusBadRequest, codeRequestInvalidJSON)

	// An unknown account is a 404; other methods are a 405 naming GET and PUT.
	requireStatusCode(t, "unknown id", vaDo(t, f.srv, http.MethodGet, vendorPricePath("va_missing"), vaSystemSecret, ""), http.StatusNotFound, "vendor_account.not_found")
	rec = vaDo(t, f.srv, http.MethodDelete, path, vaSystemSecret, "")
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, PUT" {
		t.Errorf("DELETE = %d (Allow %q), want 405 with Allow: GET, PUT", rec.Code, rec.Header().Get("Allow"))
	}
}
