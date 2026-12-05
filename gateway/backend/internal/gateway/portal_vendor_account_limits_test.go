// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
)

// GET|PUT /api/portal/vendor-accounts/{id}/limits and GET
// /api/portal/me/vendor-limits: the vendor cost limits of an account and a
// principal's own reading. portal.Service decides who may and what is valid;
// these tests pin the routes, the bodies and the status of each refusal.

func vendorLimitsPath(id string) string { return "/api/portal/vendor-accounts/" + id + "/limits" }

const myVendorLimitsPath = "/api/portal/me/vendor-limits"

func TestVendorAccountLimitsOverHTTP(t *testing.T) {
	f, id := vaMemberFixture(t, routing.VendorShareLevelShared)
	path := vendorLimitsPath(id)
	decode := func(body []byte) portal.VendorAccountLimitsDTO {
		t.Helper()
		var dto portal.VendorAccountLimitsDTO
		if err := json.Unmarshal(body, &dto); err != nil {
			t.Fatalf("decode %s: %v", body, err)
		}
		return dto
	}

	rec := vaDo(t, f.srv, http.MethodPut, path, vaSystemSecret,
		`{"per_user":{"amount":5,"currency":"USD","period":"week","tolerance_pct":20},"total":{"amount":50,"currency":"EUR"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner PUT = %d %s", rec.Code, rec.Body.String())
	}
	dto := decode(rec.Body.Bytes())
	if dto.PerUser == nil || dto.PerUser.Amount != 5 || dto.PerUser.Period != "week" || *dto.PerUser.TolerancePct != 20 ||
		dto.Total == nil || dto.Total.Period != "month" || *dto.Total.TolerancePct != 10 || dto.TotalReading == nil || dto.Users == nil {
		t.Errorf("owner PUT body = %+v", dto)
	}
	rec = vaDo(t, f.srv, http.MethodGet, path, vaSystemSecret, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("owner GET = %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"users":[]`) {
		t.Errorf("owner GET body = %s, want users as []", rec.Body.String())
	}

	// The co-manager of a shared account may write; a null scope deletes it.
	rec = vaDo(t, f.srv, http.MethodPut, path, vaCMSecret, `{"total":{"amount":9,"currency":"USD"},"per_user":null}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("cm PUT = %d %s", rec.Code, rec.Body.String())
	}
	if dto := decode(rec.Body.Bytes()); dto.PerUser != nil || dto.Total == nil || dto.Total.Amount != 9 {
		t.Errorf("cm PUT body = %+v", dto)
	}

	// A user with only usage access: 403 on both verbs.
	requireStatusCode(t, "member GET", vaDo(t, f.srv, http.MethodGet, path, vaOtherSecret, ""), http.StatusForbidden, "vendor_account.forbidden")
	requireStatusCode(t, "member PUT", vaDo(t, f.srv, http.MethodPut, path, vaOtherSecret, `{}`), http.StatusForbidden, "vendor_account.forbidden")

	// Validation is a 400 vendor_limit.invalid, malformed JSON the usual 400.
	for name, body := range map[string]string{
		"lower-case currency": `{"total":{"amount":1,"currency":"eur"}}`,
		"zero amount":         `{"total":{"amount":0,"currency":"EUR"}}`,
		"period hour":         `{"per_user":{"amount":1,"currency":"EUR","period":"hour"}}`,
		"tolerance 101":       `{"total":{"amount":1,"currency":"EUR","tolerance_pct":101}}`,
	} {
		requireStatusCode(t, name, vaDo(t, f.srv, http.MethodPut, path, vaSystemSecret, body), http.StatusBadRequest, "vendor_limit.invalid")
	}
	requireStatusCode(t, "bad body", vaDo(t, f.srv, http.MethodPut, path, vaSystemSecret, `{"total":`), http.StatusBadRequest, codeRequestInvalidJSON)

	// An unknown account is a 404; other methods are a 405 naming GET and PUT.
	requireStatusCode(t, "unknown id", vaDo(t, f.srv, http.MethodGet, vendorLimitsPath("va_missing"), vaSystemSecret, ""), http.StatusNotFound, "vendor_account.not_found")
	rec = vaDo(t, f.srv, http.MethodDelete, path, vaSystemSecret, "")
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, PUT" {
		t.Errorf("DELETE = %d (Allow %q), want 405 with Allow: GET, PUT", rec.Code, rec.Header().Get("Allow"))
	}
}

func TestMyVendorLimitsOverHTTP(t *testing.T) {
	f, id := vaMemberFixture(t, routing.VendorShareLevelShared)
	if rec := vaDo(t, f.srv, http.MethodPut, vendorLimitsPath(id), vaSystemSecret,
		`{"total":{"amount":50,"currency":"EUR"},"per_user":{"amount":5,"currency":"EUR"}}`); rec.Code != http.StatusOK {
		t.Fatalf("owner PUT = %d %s", rec.Code, rec.Body.String())
	}

	// A member sees its own per_user figures and the total's reading (hiding the
	// total's figures is pinned in portal: the fixture's account shares its usage).
	rec := vaDo(t, f.srv, http.MethodGet, myVendorLimitsPath, vaOtherSecret, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("member GET = %d %s", rec.Code, rec.Body.String())
	}
	var list []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
	byKind := map[string]map[string]any{}
	for _, r := range list {
		byKind[r["kind"].(string)] = r
	}
	if _, ok := byKind["per_user"]["spend"]; !ok || byKind["total"] == nil {
		t.Fatalf("member readings = %s", rec.Body.String())
	}

	// A principal without limits gets [] (not null); other methods are a 405.
	rec = vaDo(t, f.srv, http.MethodGet, myVendorLimitsPath, vaCMSecret, "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) == "null" {
		t.Errorf("GET without limits = %d %s, want a list", rec.Code, rec.Body.String())
	}
	if rec := vaDo(t, f.srv, http.MethodPost, myVendorLimitsPath, vaOtherSecret, `{}`); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST = %d, want 405", rec.Code)
	}
	// Unauthenticated callers are refused.
	anon := httptest.NewRecorder()
	f.srv.ServeHTTP(anon, httptest.NewRequest(http.MethodGet, myVendorLimitsPath, nil))
	if anon.Code != http.StatusUnauthorized {
		t.Errorf("anonymous GET = %d, want 401", anon.Code)
	}
}

func TestAdminUserLimitsVendorBudgetOverHTTP(t *testing.T) {
	srv, dir := newAuthTestServer(t)
	seedLoginUser(t, dir, "usr_admin", "admin@example.test", "password-1", "admin")
	seedLoginUser(t, dir, "usr_1", "user@example.test", "password-1", "user")
	createSystemGroupForTest(t, dir, "ugrp_vb_sg", "VB SG")
	createAdminGroupForTest(t, dir, "ugrp_vb_ag", "VB AG", "ugrp_vb_sg", "usr_admin")
	addSystemGroupMember(t, dir, "ugrp_vb_ag", "usr_1")
	cookie := loginAs(t, srv, "admin@example.test", "password-1")
	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/api/portal/admin/users/usr_1/limits", strings.NewReader(body))
		req.Header.Set(csrfHeaderName, "1")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	rec := put(`{"vendor_cost_budget":25,"vendor_cost_budget_currency":"EUR","vendor_cost_budget_period":"day","vendor_cost_tolerance_pct":15}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT budget = %d %s", rec.Code, rec.Body.String())
	}
	for _, want := range []string{`"vendor_cost_budget":25`, `"vendor_cost_tolerance_pct":15`, `"vendor_cost":{"kind":"budget"`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("PUT response = %s, missing %s", rec.Body.String(), want)
		}
	}
	for name, body := range map[string]string{
		"currency eur": `{"vendor_cost_budget":5,"vendor_cost_budget_currency":"eur"}`,
		"tolerance":    `{"vendor_cost_budget":5,"vendor_cost_budget_currency":"EUR","vendor_cost_tolerance_pct":101}`,
		"period hour":  `{"vendor_cost_budget":5,"vendor_cost_budget_currency":"EUR","vendor_cost_budget_period":"hour"}`,
	} {
		requireStatusCode(t, name, put(body), http.StatusBadRequest, "vendor_limit.invalid")
	}
}
