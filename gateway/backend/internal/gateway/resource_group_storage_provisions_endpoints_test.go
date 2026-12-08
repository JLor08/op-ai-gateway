// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
	"testing"
	"time"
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

// TestServerAdminGroupCandidatesRolesQuery drives the roles query as a
// non-system co-manager who holds only the storage right on the group.
func TestServerAdminGroupCandidatesRolesQuery(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()
	tokens := auth.NewTokenStore()
	dir := portal.NewMemoryDirectory(tokens)
	for _, id := range []string{"usr_sys", "usr_owner", "usr_cm"} {
		role := "admin"
		if id == "usr_sys" {
			role = "system_admin"
		}
		dir.AddUser(store.User{ID: id, Email: id + "@example.test", DisplayName: id, Role: role, Status: store.UserStatusActive, PreferredLanguage: "de", CreatedAt: now, UpdatedAt: now})
	}
	if err := dir.CreatePlainToken(ctx, store.TokenRecord{ID: "tok_cm", UserID: "usr_cm", Name: "cm", Status: store.TokenStatusActive, Scopes: `["gateway:use","admin"]`, CreatedAt: now, UpdatedAt: now}, "cm-secret"); err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(dir.CreateUserGroup(ctx, store.UserGroup{ID: "ugrp_sys", Tier: store.GroupTierSystem, Name: "SG", CreatedAt: now, UpdatedAt: now}))
	must(dir.CreateUserGroup(ctx, store.UserGroup{ID: "ugrp_ag", Tier: store.GroupTierAdmin, Name: "AG", ParentGroupID: "ugrp_sys", OwnerUserID: "usr_owner", CreatedAt: now, UpdatedAt: now}))
	must(dir.SetUserGroupMember(ctx, "ugrp_sys", "usr_owner", store.GroupStateMember, ""))
	must(dir.SetUserGroupMember(ctx, "ugrp_sys", "usr_cm", store.GroupStateMember, ""))
	must(dir.SetUserGroupMember(ctx, "ugrp_ag", "usr_owner", store.GroupStateMember, ""))
	must(dir.SetUserGroupMember(ctx, "ugrp_ag", "usr_cm", store.GroupStateMember, ""))
	svc := portal.NewService(portal.ServiceDeps{Users: dir, Tokens: dir, Groups: dir, Usage: usage.NewRecorder(), Routes: routing.NewMemoryStore(), Clock: func() time.Time { return now }})
	must(svc.PromoteManager(ctx, auth.Token{UserID: "usr_owner", Scopes: []string{"gateway:use", "admin"}}, "ugrp_ag", "usr_cm", portal.ManagerPermissions{}))
	must(dir.SetUserGroupManagerPermissions(ctx, "ugrp_ag", store.UserGroupManagerPerm{UserID: "usr_cm", CanManageStorageServers: true}))
	srv := New(ServerDeps{Tokens: tokens, Usage: usage.NewRecorder(), Routes: routing.NewMemoryStore(), Portal: svc})

	ids := func(q string) []string {
		t.Helper()
		rec := rgProvRequest(t, srv, http.MethodGet, "/api/portal/server-admin-group-candidates"+q, "cm-secret", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%q status = %d, body = %s", q, rec.Code, rec.Body.String())
		}
		var body struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, g := range body.Data {
			out = append(out, g.ID)
		}
		return out
	}
	if got := ids("?roles=storage"); len(got) != 1 || got[0] != "ugrp_ag" {
		t.Fatalf("roles=storage = %v, want [ugrp_ag]", got)
	}
	if got := ids("?roles=ai"); len(got) != 0 {
		t.Fatalf("roles=ai = %v, want none", got)
	}
	if got := ids(""); len(got) != 0 {
		t.Fatalf("no roles = %v, want none (today's ai list)", got)
	}
	rec := rgProvRequest(t, srv, http.MethodGet, "/api/portal/server-admin-group-candidates?roles=bogus", "cm-secret", "")
	if rec.Code != http.StatusBadRequest || perfErrorCode(t, rec.Body.Bytes()) != "server.role_unknown" {
		t.Fatalf("bogus = %d %s", rec.Code, rec.Body.String())
	}
}
