// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/portal"
	"strings"
	"testing"
)

const endpointPriceList = `{"endpoint-model":{"mode":"chat","litellm_provider":"openai","input_cost_per_token":1e-6,"output_cost_per_token":2e-6}}`

func priceListMultipart(t *testing.T, field, filename, content string) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile(field, filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf, mw.FormDataContentType()
}

func TestPriceListModelsEndpoint(t *testing.T) {
	srv, dir := newAuthTestServer(t)
	seedLoginUser(t, dir, "usr_admin", "admin@example.test", "password-1", "admin")
	seedLoginUser(t, dir, "usr_sysadmin", "sysadmin@example.test", "password-1", "system_admin")
	const path = "/api/system/price-list/models"

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no auth = %d, want 401 (%s)", rec.Code, rec.Body.String())
	}

	adminCookie := loginAs(t, srv, "admin@example.test", "password-1")
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set(csrfHeaderName, "1")
	req.AddCookie(adminCookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("admin = %d, want 403 (%s)", rec.Code, rec.Body.String())
	}

	cookie := loginAs(t, srv, "sysadmin@example.test", "password-1")
	elevateSystemAdmin(t, srv, cookie, "password-1")
	do := func(method string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set(csrfHeaderName, "1")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	rec = do(http.MethodGet)
	var body struct {
		Data []portal.PriceListModelDTO `json:"data"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil || len(body.Data) == 0 {
		t.Fatalf("GET = %d %.200s", rec.Code, rec.Body.String())
	}
	if rec = do(http.MethodPost); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d, want 405", rec.Code)
	}
}

func TestPriceListEndpoints(t *testing.T) {
	srv, dir := newAuthTestServer(t)
	seedLoginUser(t, dir, "usr_admin", "admin@example.test", "password-1", "admin")
	seedLoginUser(t, dir, "usr_sysadmin", "sysadmin@example.test", "password-1", "system_admin")

	adminCookie := loginAs(t, srv, "admin@example.test", "password-1")
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/system/price-list"},
		{http.MethodPost, "/api/system/price-list/load"},
		{http.MethodPost, "/api/system/price-list/upload"},
		{http.MethodDelete, "/api/system/price-list"},
	} {
		req := httptest.NewRequest(c.method, c.path, nil)
		req.Header.Set(csrfHeaderName, "1")
		req.AddCookie(adminCookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("admin %s %s = %d, want 403 (body=%s)", c.method, c.path, rec.Code, rec.Body.String())
		}
	}

	cookie := loginAs(t, srv, "sysadmin@example.test", "password-1")
	elevateSystemAdmin(t, srv, cookie, "password-1")
	do := func(method, path string, body *bytes.Buffer, contentType string) *httptest.ResponseRecorder {
		var req *http.Request
		if body != nil {
			req = httptest.NewRequest(method, path, body)
		} else {
			req = httptest.NewRequest(method, path, nil)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		req.Header.Set(csrfHeaderName, "1")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	rec := do(http.MethodGet, "/api/system/price-list", nil, "")
	var st portal.PriceListStatusDTO
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &st) != nil || st.Source != "builtin" {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body.String())
	}

	body, ct := priceListMultipart(t, "file", "mine.json", endpointPriceList)
	rec = do(http.MethodPost, "/api/system/price-list/upload", body, ct)
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &st) != nil || st.Source != "upload" || st.SourceRef != "mine.json" || st.ModelCount != 1 {
		t.Fatalf("upload = %d %s", rec.Code, rec.Body.String())
	}

	body, ct = priceListMultipart(t, "other", "mine.json", endpointPriceList)
	rec = do(http.MethodPost, "/api/system/price-list/upload", body, ct)
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec.Body.Bytes()) != "price_list.invalid" {
		t.Fatalf("upload without file field = %d %s", rec.Code, rec.Body.String())
	}
	body, ct = priceListMultipart(t, "file", "big.json", strings.Repeat(" ", 20<<20+1))
	rec = do(http.MethodPost, "/api/system/price-list/upload", body, ct)
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec.Body.Bytes()) != "price_list.too_large" {
		t.Fatalf("oversized upload = %d %s", rec.Code, rec.Body.String())
	}

	upstream := httptest.NewServer(http.NotFoundHandler())
	defer upstream.Close()
	put := httptest.NewRequest(http.MethodPut, "/api/system/settings", strings.NewReader(`{"pricing_source_url":"`+upstream.URL+`"}`))
	put.Header.Set(csrfHeaderName, "1")
	put.AddCookie(cookie)
	putRec := httptest.NewRecorder()
	srv.ServeHTTP(putRec, put)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT source url = %d %s", putRec.Code, putRec.Body.String())
	}
	rec = do(http.MethodPost, "/api/system/price-list/load", nil, "")
	if rec.Code != http.StatusBadGateway || decodeErrorCode(t, rec.Body.Bytes()) != "price_list.fetch_failed" {
		t.Fatalf("load of 404 = %d %s", rec.Code, rec.Body.String())
	}

	rec = do(http.MethodDelete, "/api/system/price-list", nil, "")
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &st) != nil || st.Source != "builtin" {
		t.Fatalf("DELETE = %d %s", rec.Code, rec.Body.String())
	}
}

// Stored overrides that no longer parse get their own code, so the portal can
// offer to clear them; the status is 409 (a known, deterministic state, as for
// vendor_account.credential_unreadable), not a 400 or 500.
func TestWritePriceListErrorOverridesUnreadable(t *testing.T) {
	rec := httptest.NewRecorder()
	writePriceListError(rec, fmt.Errorf("%w: bad", portal.ErrPriceListOverridesUnreadable))
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec.Body.Bytes()) != "price_list.overrides_unreadable" {
		t.Fatalf("unreadable overrides = %d %s", rec.Code, rec.Body.String())
	}
}
