// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"net/http"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"testing"
	"time"
)

// GET /api/portal/vendor-accounts/{id}/costs: the account-wide cost report.
// portal.Service decides who may and what it holds; these tests pin the
// route, the query parameters and the status of each refusal.

func vendorCostsPath(id, query string) string {
	return "/api/portal/vendor-accounts/" + id + "/costs" + query
}

func TestVendorAccountCostsOverHTTP(t *testing.T) {
	f, id := vaMemberFixture(t, routing.VendorShareLevelShared)
	for i, at := range []time.Time{
		time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 13, 23, 30, 0, 0, time.UTC), // Monday Dec 14 at UTC+1
		time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC),
	} {
		if err := f.srv.Usage.Record(usage.Event{
			ID: "c" + string(rune('0'+i)), UserID: "usr_va_b", AccountID: id, Model: "gpt-4o", ProviderModel: "gpt-4o",
			InputTokens: 100, OutputTokens: 100, CreatedAt: at, VendorWindowPct: -1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	query := "?period=week&from=2026-12-01T00:00:00Z&to=2026-12-31T23:59:59Z&by=user&tz_offset=60"

	rec := vaDo(t, f.srv, http.MethodGet, vendorCostsPath(id, query), vaSystemSecret, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("owner GET = %d %s", rec.Code, rec.Body.String())
	}
	var dto portal.VendorCostReportDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
	if len(dto.Rows) != 2 || dto.Rows[0].PeriodStart != "2026-12-07" || dto.Rows[0].Requests != 1 ||
		dto.Rows[1].PeriodStart != "2026-12-14" || dto.Rows[1].Requests != 2 {
		t.Errorf("rows = %+v, want weeks of Dec 7 (1) and Dec 14 (2) at UTC+1", dto.Rows)
	}
	if len(dto.Breakdown) != 1 || dto.Breakdown[0].Kind != "user" || dto.Breakdown[0].Key != "usr_va_b" || dto.Breakdown[0].Requests != 3 {
		t.Errorf("breakdown = %+v", dto.Breakdown)
	}

	// The co-manager reads it; a user who only uses the account is told 403.
	if rec := vaDo(t, f.srv, http.MethodGet, vendorCostsPath(id, "?period=day"), vaCMSecret, ""); rec.Code != http.StatusOK {
		t.Errorf("cm GET = %d %s", rec.Code, rec.Body.String())
	}
	requireStatusCode(t, "member GET", vaDo(t, f.srv, http.MethodGet, vendorCostsPath(id, "?period=day"), vaOtherSecret, ""), http.StatusForbidden, "vendor_account.forbidden")
	// A malformed query is answered after the gate: the member still gets 403.
	requireStatusCode(t, "member bad query", vaDo(t, f.srv, http.MethodGet, vendorCostsPath(id, "?from=yesterday"), vaOtherSecret, ""), http.StatusForbidden, "vendor_account.forbidden")

	// A missing period is a day report; bad parameters are a 400.
	if rec := vaDo(t, f.srv, http.MethodGet, vendorCostsPath(id, ""), vaSystemSecret, ""); rec.Code != http.StatusOK {
		t.Errorf("GET without parameters = %d %s", rec.Code, rec.Body.String())
	}
	for name, q := range map[string]string{
		"period":    "?period=decade",
		"by":        "?by=server",
		"from":      "?from=yesterday",
		"to":        "?to=2026-12-01",
		"tz_offset": "?tz_offset=east",
		"tz range":  "?tz_offset=900",
	} {
		requireStatusCode(t, name, vaDo(t, f.srv, http.MethodGet, vendorCostsPath(id, q), vaSystemSecret, ""), http.StatusBadRequest, "vendor_cost.invalid_query")
	}

	// An unknown account is a 404; other methods are a 405 naming GET.
	requireStatusCode(t, "unknown id", vaDo(t, f.srv, http.MethodGet, vendorCostsPath("va_missing", ""), vaSystemSecret, ""), http.StatusNotFound, "vendor_account.not_found")
	rec = vaDo(t, f.srv, http.MethodPost, vendorCostsPath(id, ""), vaSystemSecret, "")
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET" {
		t.Errorf("POST = %d (Allow %q), want 405 with Allow: GET", rec.Code, rec.Header().Get("Allow"))
	}
}
