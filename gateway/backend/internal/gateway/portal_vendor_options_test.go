// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"net/http"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
)

func TestPortalUsableVendorAccounts(t *testing.T) {
	srv, routes := newVendorAccountTestServer(t, true)
	own := vaCreate(t, srv, vaOwnerSecret, "Owned option")
	foreign := vaCreate(t, srv, vaOtherSecret, "Foreign account")
	for _, tc := range []struct {
		method, secret, suffix string
		want                   int
	}{
		{http.MethodGet, "", "", http.StatusUnauthorized},
		{http.MethodPost, vaOwnerSecret, "", http.StatusMethodNotAllowed},
		{http.MethodGet, vaOwnerSecret, "?service_id=unknown", http.StatusNotFound},
		{http.MethodGet, vaOwnerSecret, "?service_id=", http.StatusNotFound},
		{http.MethodGet, vaOwnerSecret, "?service_id=%20", http.StatusNotFound},
		{http.MethodGet, vaOwnerSecret, "", http.StatusOK},
	} {
		rec := vaDo(t, srv, tc.method, "/api/portal/vendor-accounts/usable"+tc.suffix, tc.secret, "")
		if rec.Code != tc.want {
			t.Fatalf("%s %s: %d %s, want %d", tc.method, tc.suffix, rec.Code, rec.Body.String(), tc.want)
		}
		if tc.want != http.StatusOK {
			continue
		}
		var list portal.VendorAccountListResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		if len(list.Data) != 1 || list.Data[0].ID != own.ID || !list.Data[0].IsOwner {
			t.Fatalf("options = %+v, want only own account", list)
		}
		for _, secret := range []string{vaTestAPIKey, "plain:", foreign.ID} {
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatalf("exposed %q: %s", secret, rec.Body.String())
			}
		}
	}
	// Inactive grants remain identifiable for saved policy preservation, but
	// cannot appear as new checkbox choices.
	acc, err := routes.VendorAccountByID(t.Context(), own.ID)
	if err != nil {
		t.Fatal(err)
	}
	acc.Status = routing.VendorAccountStatusDisabled
	if err := routes.UpdateVendorAccount(t.Context(), acc); err != nil {
		t.Fatal(err)
	}
	inactive := vaDo(t, srv, http.MethodGet, "/api/portal/vendor-accounts/usable", vaOwnerSecret, "")
	var options portal.VendorAccountListResponse
	if err := json.Unmarshal(inactive.Body.Bytes(), &options); err != nil {
		t.Fatal(err)
	}
	if inactive.Code != http.StatusOK || len(options.Data) != 0 || len(options.UnavailableAccountIDs) != 1 || options.UnavailableAccountIDs[0] != own.ID {
		t.Fatalf("inactive option response = %d %s", inactive.Code, inactive.Body.String())
	}
	// A service manager may fetch a provisioned service's options even when the
	// manager cannot personally read the account. No account management DTO leaks.
	ctx := t.Context()
	if err := routes.CreateService(ctx, routing.Service{ID: "svc_options", Name: "Options service", Status: routing.ServerStatusActive}); err != nil {
		t.Fatal(err)
	}
	if err := routes.CreateResourceGroup(ctx, routing.ResourceGroup{ID: "rg_options", Name: "Options group", Status: routing.ServerStatusActive}); err != nil {
		t.Fatal(err)
	}
	if err := routes.UpdateVendorAccountShareLevel(ctx, foreign.ID, routing.VendorShareLevelShared); err != nil {
		t.Fatal(err)
	}
	if err := routes.SetResourceGroupVendorAccount(ctx, "rg_options", foreign.ID); err != nil {
		t.Fatal(err)
	}
	if err := routes.SetResourceGroupProvisions(ctx, "rg_options", []routing.ResourceGroupProvision{{Kind: routing.ProvisionKindService, TargetID: "svc_options"}}); err != nil {
		t.Fatal(err)
	}
	rec := vaDo(t, srv, http.MethodPut, "/api/system/settings", vaSystemSecret, `{"vendor_account_sharing_enabled":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("enable sharing: %s", rec.Body.String())
	}
	for _, tc := range []struct {
		secret string
		want   int
	}{{vaOwnerSecret, http.StatusNotFound}, {vaSystemSecret, http.StatusOK}} {
		rec = vaDo(t, srv, http.MethodGet, "/api/portal/vendor-accounts/usable?service_id=svc_options", tc.secret, "")
		if rec.Code != tc.want {
			t.Fatalf("service options status = %d %s, want %d", rec.Code, rec.Body.String(), tc.want)
		}
		if tc.want == http.StatusOK {
			var list portal.VendorAccountListResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
				t.Fatal(err)
			}
			if len(list.Data) != 1 || list.Data[0].ID != foreign.ID || list.Data[0].IsOwner || list.Data[0].ShareLevel != "" {
				t.Fatalf("service options = %+v", list)
			}
		}
	}
	srvOff, _, _ := newVendorAccountSettingsTestServer(t, true)
	rec = vaDo(t, srvOff, http.MethodGet, "/api/portal/vendor-accounts/usable", vaOwnerSecret, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("module off = %d %s", rec.Code, rec.Body.String())
	}
}
