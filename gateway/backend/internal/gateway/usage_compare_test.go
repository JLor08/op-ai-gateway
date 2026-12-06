// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/pricing"
	"op-ai-gateway/internal/usage"
	"strings"
	"testing"
)

func compareGet(srv *Server, path string, auth bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if auth {
		req.Header.Set("Authorization", "Bearer dev-secret")
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func compareErrorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return body.Error.Code
}

// compareTestModel is a model of the embedded price table.
func compareTestModel(t *testing.T) string {
	t.Helper()
	models := pricing.Embedded().Models()
	if len(models) == 0 {
		t.Fatal("embedded price table lists no model")
	}
	return models[0].ID
}

func TestHandlePortalUsageCompareModel(t *testing.T) {
	srv := NewTestServerWithTokenScopes([]string{"gateway:use"})
	comp := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions",
		strings.NewReader(`{"model":"qwen-coder","messages":[{"role":"user","content":"hi"}]}`))
	comp.Header.Set("Authorization", "Bearer dev-secret")
	compRec := httptest.NewRecorder()
	srv.ServeHTTP(compRec, comp)
	if compRec.Code != http.StatusOK {
		t.Fatalf("completion status = %d", compRec.Code)
	}
	model := url.QueryEscape(compareTestModel(t))

	rec := compareGet(srv, "/api/portal/usage?compare_model="+model, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("usage status = %d; body = %s", rec.Code, rec.Body.String())
	}
	var page struct {
		Data []usage.Row `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(page.Data) == 0 {
		t.Fatal("no usage rows")
	}
	if page.Data[0].CompareCostUSD == nil {
		t.Fatalf("row has no compare_cost_usd: %s", rec.Body.String())
	}

	rec = compareGet(srv, "/api/portal/usage/groups?group_by=model&compare_model="+model, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("groups status = %d; body = %s", rec.Code, rec.Body.String())
	}
	var groups struct {
		Data []portal.UsageGroupDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &groups); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(groups.Data) == 0 || groups.Data[0].CompareCostUSD == nil {
		t.Fatalf("group has no compare_cost_usd: %s", rec.Body.String())
	}
}

func TestHandlePortalUsageCompareModelUnknown(t *testing.T) {
	srv := NewTestServerWithTokenScopes([]string{"gateway:use"})
	for _, path := range []string{
		"/api/portal/usage?compare_model=no-such-model",
		"/api/portal/usage/groups?group_by=model&compare_model=no-such-model",
	} {
		rec := compareGet(srv, path, true)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400; body = %s", path, rec.Code, rec.Body.String())
		}
		if code := compareErrorCode(t, rec); code != "usage.compare_model_unknown" {
			t.Fatalf("%s code = %q, want usage.compare_model_unknown", path, code)
		}
	}
}

func TestHandlePortalPricingModels(t *testing.T) {
	srv := NewTestServerWithTokenScopes([]string{"gateway:use"})
	rec := compareGet(srv, "/api/portal/pricing/models", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data []portal.CompareModelDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Data) == 0 || body.Data[0].ID == "" {
		t.Fatalf("data = %+v, want models", body.Data)
	}

	if rec := compareGet(srv, "/api/portal/pricing/models", false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no auth status = %d, want 401", rec.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/portal/pricing/models", nil)
	req.Header.Set("Authorization", "Bearer dev-secret")
	postRec := httptest.NewRecorder()
	srv.ServeHTTP(postRec, req)
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", postRec.Code)
	}
}
