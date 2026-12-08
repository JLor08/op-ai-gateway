// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"slices"
	"testing"
	"time"
)

type rolesEndpointEnv struct {
	srv                                 *Server
	owner, aiMgr, stranger              *http.Cookie
	aiServer, storageServer, dualServer string
	dualWithApplications, adminGroupID  string
}

// newRolesEndpointEnv seeds a group owner (who manages every role), an AI-only
// co-manager and a stranger, plus an ai, a storage, a dual and a dual-with-
// application server all linked to the owner's admin group.
func newRolesEndpointEnv(t *testing.T) rolesEndpointEnv {
	t.Helper()
	srv, dir := newAuthTestServer(t)
	return newRolesEndpointEnvOn(t, srv, dir)
}

// newRolesEndpointEnvOn seeds newRolesEndpointEnv's users and servers on srv.
func newRolesEndpointEnvOn(t *testing.T, srv *Server, dir *portal.MemoryDirectory) rolesEndpointEnv {
	t.Helper()
	seedLoginUser(t, dir, "usr_sysadmin", "sysadmin@example.test", "password-1", "system_admin")
	seedLoginUser(t, dir, "usr_owner", "owner@example.test", "password-1", "admin")
	seedLoginUser(t, dir, "usr_aimgr", "aimgr@example.test", "password-1", "admin")
	seedLoginUser(t, dir, "usr_stranger", "stranger@example.test", "password-1", "user")
	sysadmin := loginSession(t, srv, "sysadmin@example.test", "password-1")
	elevateSystemAdmin(t, srv, sysadmin, "password-1")
	env := rolesEndpointEnv{
		srv:      srv,
		owner:    loginSession(t, srv, "owner@example.test", "password-1"),
		aiMgr:    loginSession(t, srv, "aimgr@example.test", "password-1"),
		stranger: loginSession(t, srv, "stranger@example.test", "password-1"),
	}
	var sysGroup, adminGroup portal.UserGroupDTO
	doGroupReq(t, srv, sysadmin, http.MethodPost, "/api/portal/groups",
		createGroupRequest{Tier: store.GroupTierSystem, Name: "RolesSys"}, http.StatusCreated, &sysGroup)
	doGroupReq(t, srv, sysadmin, http.MethodPost, "/api/portal/groups/"+sysGroup.ID+"/members",
		groupMembersRequest{UserIDs: []string{"usr_owner", "usr_aimgr"}}, http.StatusOK, nil)
	doGroupReq(t, srv, env.owner, http.MethodPost, "/api/portal/groups",
		createGroupRequest{Tier: store.GroupTierAdmin, Name: "RolesAdmin"}, http.StatusCreated, &adminGroup)
	doGroupReq(t, srv, env.owner, http.MethodPost, "/api/portal/groups/"+adminGroup.ID+"/members",
		groupMembersRequest{UserIDs: []string{"usr_aimgr"}}, http.StatusOK, nil)
	doGroupReq(t, srv, env.owner, http.MethodPost, "/api/portal/groups/"+adminGroup.ID+"/managers",
		groupManagerRequest{UserID: "usr_aimgr", CanManageServers: true}, http.StatusOK, nil)
	env.adminGroupID = adminGroup.ID

	ctx := context.Background()
	now := time.Now().UTC()
	seed := func(id string, roles []string) string {
		if err := srv.Routes.CreateAIServer(ctx, routing.AIServer{
			ID: id, Name: id, Domain: id + ".example.test", Status: routing.ServerStatusActive,
			Roles: roles, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
		if err := srv.Routes.SetServerAdminGroup(ctx, id, adminGroup.ID); err != nil {
			t.Fatalf("link %s: %v", id, err)
		}
		return id
	}
	both := []string{routing.ServerRoleAI, routing.ServerRoleStorage}
	env.aiServer = seed("srv_roles_ai", []string{routing.ServerRoleAI})
	env.storageServer = seed("srv_roles_st", []string{routing.ServerRoleStorage})
	env.dualServer = seed("srv_roles_dual", both)
	env.dualWithApplications = seed("srv_roles_dualapp", both)
	if err := srv.Routes.CreateApplication(ctx, routing.Application{
		ID: "app_roles_dual", ServerID: env.dualWithApplications, Type: routing.ProviderMock, Port: 8100, Scheme: "http",
		Priority: 10, Weight: 50, TimeoutMS: 30000, Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	return env
}

func TestStorageServersListEndpoint(t *testing.T) {
	env := newRolesEndpointEnv(t)
	var storage, ai portal.ServerListResponse
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/storage-servers", nil, http.StatusOK, &storage)
	var ids []string
	for _, s := range storage.Data {
		ids = append(ids, s.ID)
	}
	slices.Sort(ids)
	want := []string{env.dualServer, env.dualWithApplications, env.storageServer}
	slices.Sort(want)
	if !slices.Equal(ids, want) {
		t.Fatalf("storage servers = %v, want %v", ids, want)
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/servers", nil, http.StatusOK, &ai)
	for _, s := range ai.Data {
		if s.ID == env.storageServer {
			t.Fatalf("storage-only server %s listed on the AI side", s.ID)
		}
	}
	// An AI-only co-manager and a stranger see no storage server.
	for name, c := range map[string]*http.Cookie{"aiMgr": env.aiMgr, "stranger": env.stranger} {
		var none portal.ServerListResponse
		doGroupReq(t, env.srv, c, http.MethodGet, "/api/portal/storage-servers", nil, http.StatusOK, &none)
		if len(none.Data) != 0 {
			t.Fatalf("%s sees storage servers %v", name, none.Data)
		}
	}
	rec := doJSON(t, env.srv, env.owner, http.MethodPost, "/api/portal/storage-servers", `{}`)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST storage-servers = %d, want 405", rec.Code)
	}
}

func TestServerRolesEndpointPut(t *testing.T) {
	env := newRolesEndpointEnv(t)
	put := func(c *http.Cookie, id, body string) *httptest.ResponseRecorder {
		return doJSON(t, env.srv, c, http.MethodPut, "/api/portal/servers/"+id+"/roles", body)
	}
	rec := put(env.owner, env.aiServer, `{"roles":["storage","ai"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner PUT = %d, body=%s", rec.Code, rec.Body.String())
	}
	var dto portal.ServerDTO
	decodeRolesBody(t, rec, &dto)
	if !slices.Equal(dto.Roles, []string{routing.ServerRoleAI, routing.ServerRoleStorage}) {
		t.Fatalf("response roles = %v, want [ai storage]", dto.Roles)
	}
	rec = put(env.owner, env.dualWithApplications, `{"roles":["storage"]}`)
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "server.role_in_use" {
		t.Fatalf("remove ai with applications = %d %s, want 409 server.role_in_use", rec.Code, rec.Body.String())
	}
	rec = put(env.aiMgr, env.dualServer, `{"roles":["ai","storage"]}`)
	if rec.Code != http.StatusForbidden || errorCode(t, rec) != "server.role_right_missing" {
		t.Fatalf("ai co-manager on dual server = %d %s, want 403 server.role_right_missing", rec.Code, rec.Body.String())
	}
	rec = put(env.stranger, env.aiServer, `{"roles":["ai"]}`)
	if rec.Code != http.StatusNotFound || errorCode(t, rec) != "server.not_found" {
		t.Fatalf("stranger = %d %s, want 404 server.not_found", rec.Code, rec.Body.String())
	}
	rec = put(env.owner, env.storageServer, `{"roles":["nope"]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown role = %d %s, want 400", rec.Code, rec.Body.String())
	}
	rec = put(env.owner, env.storageServer, `{"roles":[]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty roles = %d %s, want 400", rec.Code, rec.Body.String())
	}
	rec = put(env.owner, env.storageServer, `[]`)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "request.invalid_json" {
		t.Fatalf("bad json = %d %s, want 400 request.invalid_json", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, env.srv, env.owner, http.MethodPost, "/api/portal/servers/"+env.storageServer+"/roles", `{}`)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST roles = %d, want 405", rec.Code)
	}
}

func TestCreateServerEndpointAcceptsRoles(t *testing.T) {
	env := newRolesEndpointEnv(t)
	rec := doJSON(t, env.srv, env.owner, http.MethodPost, "/api/portal/servers",
		`{"name":"made","domain":"made.example.test","admin_group_ids":["`+env.adminGroupID+`"],"roles":["storage"]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, body=%s", rec.Code, rec.Body.String())
	}
	var dto portal.ServerDTO
	decodeRolesBody(t, rec, &dto)
	if !slices.Equal(dto.Roles, []string{routing.ServerRoleStorage}) {
		t.Fatalf("created roles = %v, want [storage]", dto.Roles)
	}
	rec = doJSON(t, env.srv, env.aiMgr, http.MethodPost, "/api/portal/servers",
		`{"name":"made2","domain":"made2.example.test","admin_group_ids":["`+env.adminGroupID+`"],"roles":["storage"]}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("ai co-manager creating a storage server = %d, want 403, body=%s", rec.Code, rec.Body.String())
	}
}

func decodeRolesBody(t *testing.T, rec *httptest.ResponseRecorder, out any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
		t.Fatalf("unmarshal %s: %v", rec.Body.String(), err)
	}
}

// Generating or revoking the agent token of a dual-role server is server
// infrastructure: a co-manager holding only the AI right gets the documented
// 403 server.role_right_missing (not a 500), a stranger the 404, and the
// owner (both rights) succeeds. The status read stays on the view gate.
func TestAgentTokenEndpointRoleRightMissing(t *testing.T) {
	env := newRolesEndpointEnv(t)
	path := "/api/portal/servers/" + env.dualServer + "/agent-token"
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		rec := doJSON(t, env.srv, env.aiMgr, method, path, "")
		if rec.Code != http.StatusForbidden || errorCode(t, rec) != "server.role_right_missing" {
			t.Fatalf("ai co-manager %s agent-token on dual server = %d %s, want 403 server.role_right_missing", method, rec.Code, rec.Body.String())
		}
		rec = doJSON(t, env.srv, env.stranger, method, path, "")
		if rec.Code != http.StatusNotFound || errorCode(t, rec) != "server.not_found" {
			t.Fatalf("stranger %s agent-token = %d %s, want 404 server.not_found", method, rec.Code, rec.Body.String())
		}
	}
	if rec := doJSON(t, env.srv, env.aiMgr, http.MethodGet, path, ""); rec.Code != http.StatusOK {
		t.Fatalf("ai co-manager GET agent-token = %d %s, want 200 (view gate)", rec.Code, rec.Body.String())
	}
	if rec := doJSON(t, env.srv, env.owner, http.MethodPost, path, ""); rec.Code != http.StatusOK {
		t.Fatalf("owner POST agent-token = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if rec := doJSON(t, env.srv, env.owner, http.MethodDelete, path, ""); rec.Code != http.StatusOK {
		t.Fatalf("owner DELETE agent-token = %d %s, want 200", rec.Code, rec.Body.String())
	}
}
