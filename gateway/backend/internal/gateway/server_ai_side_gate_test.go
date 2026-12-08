// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/portal"
	"testing"
	"time"
)

// aiSideGateEnv is the roles environment plus a storage-only co-manager
// (can_manage_storage_servers on the admin group, nothing else).
type aiSideGateEnv struct {
	rolesEndpointEnv
	storageMgr *http.Cookie
}

func newAISideGateEnv(t *testing.T) aiSideGateEnv {
	t.Helper()
	srv, dir := newAuthTestServer(t)
	roles := newRolesEndpointEnvOn(t, srv, dir)
	seedLoginUser(t, dir, "usr_stmgr", "stmgr@example.test", "password-1", "admin")
	sysadmin := loginSession(t, srv, "sysadmin@example.test", "password-1")
	elevateSystemAdmin(t, srv, sysadmin, "password-1")
	var groups portal.GroupLandscapeDTO
	doGroupReq(t, srv, sysadmin, http.MethodGet, "/api/portal/groups", nil, http.StatusOK, &groups)
	sysGroupID := ""
	for _, g := range groups.System {
		if g.Name == "RolesSys" {
			sysGroupID = g.ID
		}
	}
	if sysGroupID == "" {
		t.Fatalf("system group not found in %+v", groups.System)
	}
	doGroupReq(t, srv, sysadmin, http.MethodPost, "/api/portal/groups/"+sysGroupID+"/members",
		groupMembersRequest{UserIDs: []string{"usr_stmgr"}}, http.StatusOK, nil)
	doGroupReq(t, srv, roles.owner, http.MethodPost, "/api/portal/groups/"+roles.adminGroupID+"/members",
		groupMembersRequest{UserIDs: []string{"usr_stmgr"}}, http.StatusOK, nil)
	doGroupReq(t, srv, roles.owner, http.MethodPost, "/api/portal/groups/"+roles.adminGroupID+"/managers",
		groupManagerRequest{UserID: "usr_stmgr", CanManageStorageServers: true}, http.StatusOK, nil)
	return aiSideGateEnv{rolesEndpointEnv: roles, storageMgr: loginSession(t, srv, "stmgr@example.test", "password-1")}
}

// serveBriefly serves one GET with a context that ends after a short moment,
// so a long-lived SSE response returns; the recorder holds the status.
func serveBriefly(t *testing.T, srv *Server, cookie *http.Cookie, path string) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

// A storage-only co-manager of a dual-role server sees the server (view gate)
// but none of its AI-side streams and benchmark state: they answer exactly as
// the AI-side runtime endpoints do (404 server.not_found). The AI co-manager
// keeps them.
func TestAISideStreamsRefuseStorageOnlyManagerOnDualServer(t *testing.T) {
	env := newAISideGateEnv(t)
	dual := env.dualServer
	if _, ok := env.srv.Benchmarks.TryStart(dual, "server", "speed", 1, time.Now(), func() {}); !ok {
		t.Fatal("TryStart dual")
	}
	// The storage-only manager does see the server through the view gate.
	doGroupReq(t, env.srv, env.storageMgr, http.MethodGet, "/api/portal/servers/"+dual, nil, http.StatusOK, nil)

	paths := []string{
		"/api/portal/servers/" + dual + "/runtime/events",
		"/api/portal/servers/" + dual + "/runtime/logs?spec_id=spec-1",
		"/api/portal/servers/" + dual + "/benchmark/events",
		"/api/portal/servers/" + dual + "/benchmark/status",
	}
	for _, p := range paths {
		rec := serveBriefly(t, env.srv, env.storageMgr, p)
		if rec.Code != http.StatusNotFound || errorCode(t, rec) != portal.CodeServerNotFound {
			t.Errorf("storage-only manager GET %s = %d %s, want 404 server.not_found", p, rec.Code, rec.Body.String())
		}
		rec = serveBriefly(t, env.srv, env.aiMgr, p)
		if rec.Code != http.StatusOK {
			t.Errorf("AI manager GET %s = %d %s, want 200", p, rec.Code, rec.Body.String())
		}
	}

	active := func(c *http.Cookie) []BenchmarkStatus {
		t.Helper()
		var out struct {
			Data []BenchmarkStatus `json:"data"`
		}
		rec := serveBriefly(t, env.srv, c, "/api/portal/benchmarks/active")
		if rec.Code != http.StatusOK {
			t.Fatalf("benchmarks/active = %d %s", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Data
	}
	if got := active(env.storageMgr); len(got) != 0 {
		t.Errorf("storage-only manager sees active benchmarks %+v, want none", got)
	}
	if got := active(env.aiMgr); len(got) != 1 || got[0].ServerID != dual {
		t.Errorf("AI manager active benchmarks = %+v, want the dual server's run", got)
	}
}
