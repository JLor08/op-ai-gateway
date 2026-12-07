// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/portal"
	"testing"
)

func TestStorageProvisionsEndpointRoundTrip(t *testing.T) {
	srv, routes := newResourceGroupProvisionsTestServer(t)
	path := "/api/portal/resource-groups/" + rgProvGroupID + "/storage-provisions"

	rec := rgProvRequest(t, srv, http.MethodGet, path, rgProvSystemSecret, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var out provisionsListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Data == nil || len(out.Data) != 0 {
		t.Fatalf("GET empty = %+v, %v; want non-nil empty", out.Data, err)
	}

	rec = rgProvRequest(t, srv, http.MethodPut, path, rgProvSystemSecret, `{"provisions":[{"kind":"user","target_id":"usr_prov_stranger"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT status = %d, body = %s", rec.Code, rec.Body.String())
	}
	rec = rgProvRequest(t, srv, http.MethodGet, path, rgProvSystemSecret, "")
	out = provisionsListResponse{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Data) != 1 || out.Data[0].TargetID != "usr_prov_stranger" || out.Data[0].TargetName != "Stranger" {
		t.Fatalf("GET after PUT = %+v, %v (%s)", out.Data, err, rec.Body.String())
	}
	// The routing provisions are untouched.
	if got, _ := routes.ResourceGroupProvisions(t.Context(), rgProvGroupID); len(got) != 0 {
		t.Fatalf("routing provisions = %v, want none", got)
	}

	rec = rgProvRequest(t, srv, http.MethodPut, path, rgProvSystemSecret, `{"provisions":[{"kind":"user","target_id":"usr_nobody"}]}`)
	if rec.Code != http.StatusBadRequest || perfErrorCode(t, rec.Body.Bytes()) != "resource_group.provision_target_invalid" {
		t.Fatalf("invalid target = %d %s", rec.Code, rec.Body.String())
	}
	rec = rgProvRequest(t, srv, http.MethodGet, path, rgProvStrangerSecret, "")
	if rec.Code != http.StatusNotFound || perfErrorCode(t, rec.Body.Bytes()) != "resource_group.not_found" {
		t.Fatalf("stranger = %d %s", rec.Code, rec.Body.String())
	}
	rec = rgProvRequest(t, srv, http.MethodDelete, path, rgProvSystemSecret, "")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE status = %d, want 405", rec.Code)
	}
}

func TestStorageProvisionForbiddenMapsTo403(t *testing.T) {
	rec := httptest.NewRecorder()
	writePortalResourceGroupError(rec, portal.ErrStorageProvisionForbidden, codeResourceGroupUpdateFailed)
	if rec.Code != http.StatusForbidden || perfErrorCode(t, rec.Body.Bytes()) != "resource_group.storage_provision_forbidden" {
		t.Fatalf("mapping = %d %s", rec.Code, rec.Body.String())
	}
}

func TestServerAdminGroupCandidatesRolesQuery(t *testing.T) {
	srv := NewTestServerWithGroups([]string{"gateway:use", "admin", "system"})
	for _, q := range []string{"", "?roles=ai", "?roles=ai,storage", "?roles=storage"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, newJSONRequest(http.MethodGet, "/api/portal/server-admin-group-candidates"+q, ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("%q status = %d, body = %s", q, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, newJSONRequest(http.MethodGet, "/api/portal/server-admin-group-candidates?roles=bogus", ""))
	if rec.Code != http.StatusBadRequest || perfErrorCode(t, rec.Body.Bytes()) != "server.role_unknown" {
		t.Fatalf("bogus = %d %s", rec.Code, rec.Body.String())
	}
}
