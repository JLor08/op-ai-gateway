// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"testing"
)

type accessFixture struct {
	e                                 *groupTestEnv
	system, owner, aiCM, stCM, bothCM auth.Token
	stranger, agOwner                 auth.Token
	sg, ag                            UserGroupDTO
	ai, st, both                      routing.AIServer
}

func (f accessFixture) principals() map[string]auth.Token {
	return map[string]auth.Token{
		"system": f.system, "owner": f.owner, "aiCM": f.aiCM,
		"stCM": f.stCM, "bothCM": f.bothCM, "stranger": f.stranger,
	}
}

func newAccessFixture(t *testing.T) accessFixture {
	t.Helper()
	e := newGroupTestEnv(t)
	for _, id := range []string{"usr_s", "usr_owner", "usr_agowner", "usr_ai", "usr_st", "usr_both"} {
		role := "admin"
		if id == "usr_s" {
			role = "system_admin"
		}
		e.createUser(id, role)
	}
	e.createUser("usr_stranger", "user")
	sysAdmin := token("usr_s", "system", "admin")
	agOwner := token("usr_agowner", "admin")
	sg := e.mustCreateGroup(sysAdmin, CreateGroupInput{Tier: store.GroupTierSystem, Name: "SG"})
	e.mustAddMembers(sysAdmin, sg.ID, "usr_owner", "usr_agowner", "usr_ai", "usr_st", "usr_both")
	ag := e.mustCreateGroup(agOwner, CreateGroupInput{Tier: store.GroupTierAdmin, Name: "AG", ParentGroupID: sg.ID})
	e.mustAddMembers(agOwner, ag.ID, "usr_ai", "usr_st", "usr_both")
	promote := func(uid string, servers, storage bool) {
		if err := e.svc.PromoteManager(e.ctx, agOwner, ag.ID, uid, ManagerPermissions{CanManageServers: servers}); err != nil {
			t.Fatalf("promote %s: %v", uid, err)
		}
		if err := e.dir.SetUserGroupManagerPermissions(e.ctx, ag.ID, store.UserGroupManagerPerm{
			UserID: uid, CanManageServers: servers, CanManageStorageServers: storage,
		}); err != nil {
			t.Fatalf("perms %s: %v", uid, err)
		}
	}
	promote("usr_ai", true, false)
	promote("usr_st", false, true)
	promote("usr_both", true, true)

	mk := func(id string, roles []string) routing.AIServer {
		srv := mustCreateAIServer(t, e, routing.AIServer{ID: id, Name: id, Roles: roles})
		if err := e.routes.SetServerOwners(e.ctx, id, []string{"usr_owner"}); err != nil {
			t.Fatal(err)
		}
		if err := e.routes.SetServerAdminGroup(e.ctx, id, ag.ID); err != nil {
			t.Fatal(err)
		}
		return srv
	}
	return accessFixture{
		e: e, system: sysAdmin, owner: token("usr_owner", "admin"),
		aiCM: token("usr_ai", "admin"), stCM: token("usr_st", "admin"), bothCM: token("usr_both", "admin"),
		stranger: token("usr_stranger"), agOwner: agOwner, sg: sg, ag: ag,
		ai:   mk("srv_ai", []string{routing.ServerRoleAI}),
		st:   mk("srv_st", []string{routing.ServerRoleStorage}),
		both: mk("srv_both", []string{routing.ServerRoleAI, routing.ServerRoleStorage}),
	}
}

func listIDs(t *testing.T, resp ServerListResponse, err error) map[string]bool {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, d := range resp.Data {
		out[d.ID] = true
	}
	return out
}

func wantErr(t *testing.T, what string, got, want error) {
	t.Helper()
	if !errors.Is(got, want) && got != want {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

func TestAIOnlyServerAuthorizationUnchanged(t *testing.T) {
	f := newAccessFixture(t)
	pass := map[string]bool{"system": true, "owner": true, "aiCM": true, "bothCM": true}
	for name, p := range f.principals() {
		var want error
		if !pass[name] {
			want = ErrServerNotFound
		}
		_, err := f.e.svc.authorizeServer(f.e.ctx, p, f.ai.ID)
		wantErr(t, name+" authorizeServer", err, want)
		_, err = f.e.svc.authorizeServerInfra(f.e.ctx, p, f.ai.ID)
		wantErr(t, name+" infra", err, want)
		_, err = f.e.svc.authorizeServerView(f.e.ctx, p, f.ai.ID)
		wantErr(t, name+" view", err, want)
		_, err = f.e.svc.authorizeStorageServer(f.e.ctx, p, f.ai.ID)
		wantErr(t, name+" storage", err, ErrServerNotFound)
		ids := listOf(t)(mustList(f, p))
		if ids[f.ai.ID] != pass[name] {
			t.Fatalf("%s ListServers contains ai server = %v, want %v", name, ids[f.ai.ID], pass[name])
		}
	}
}

func listOf(t *testing.T) func(ServerListResponse, error) map[string]bool {
	return func(r ServerListResponse, err error) map[string]bool { return listIDs(t, r, err) }
}

func mustList(f accessFixture, p auth.Token) (ServerListResponse, error) {
	return f.e.svc.ListServers(f.e.ctx, p)
}

func TestDualRoleServerInfraNeedsBothRights(t *testing.T) {
	f := newAccessFixture(t)
	s, ctx := f.e.svc, f.e.ctx
	id := f.both.ID
	_, err := s.authorizeServer(ctx, f.aiCM, id)
	wantErr(t, "aiCM authorizeServer", err, nil)
	_, err = s.authorizeServerView(ctx, f.aiCM, id)
	wantErr(t, "aiCM view", err, nil)
	_, err = s.authorizeServerInfra(ctx, f.aiCM, id)
	wantErr(t, "aiCM infra", err, ErrServerRoleRightMissing)
	_, err = s.authorizeStorageServer(ctx, f.aiCM, id)
	wantErr(t, "aiCM storage", err, ErrServerNotFound)
	_, err = s.authorizeServerInfra(ctx, f.stCM, id)
	wantErr(t, "stCM infra", err, ErrServerRoleRightMissing)
	for _, p := range []auth.Token{f.bothCM, f.owner, f.system} {
		for _, gate := range []func() error{
			func() error { _, err := s.authorizeServer(ctx, p, id); return err },
			func() error { _, err := s.authorizeStorageServer(ctx, p, id); return err },
			func() error { _, err := s.authorizeServerView(ctx, p, id); return err },
			func() error { _, err := s.authorizeServerInfra(ctx, p, id); return err },
		} {
			wantErr(t, "privileged gate", gate(), nil)
		}
	}
	_, err = s.authorizeServerInfra(ctx, f.stranger, id)
	wantErr(t, "stranger infra", err, ErrServerNotFound)
}

func TestStorageOnlyServerHiddenFromAISide(t *testing.T) {
	f := newAccessFixture(t)
	s, ctx := f.e.svc, f.e.ctx
	storageSide := map[string]bool{"system": true, "owner": true, "stCM": true, "bothCM": true}
	for name, p := range f.principals() {
		_, err := s.authorizeServer(ctx, p, f.st.ID)
		wantErr(t, name+" authorizeServer", err, ErrServerNotFound)
		if listOf(t)(mustList(f, p))[f.st.ID] {
			t.Fatalf("%s sees the storage-only server in ListServers", name)
		}
		got := listOf(t)(s.ListStorageServers(ctx, p))
		if got[f.st.ID] != storageSide[name] {
			t.Fatalf("%s ListStorageServers storage-only = %v, want %v", name, got[f.st.ID], storageSide[name])
		}
		if got[f.ai.ID] {
			t.Fatalf("%s sees the ai-only server in ListStorageServers", name)
		}
	}
}

func TestStorageRightNeverGrantsAISide(t *testing.T) {
	f := newAccessFixture(t)
	for _, id := range []string{f.ai.ID, f.both.ID} {
		_, err := f.e.svc.authorizeServer(f.e.ctx, f.stCM, id)
		wantErr(t, "stCM authorizeServer "+id, err, ErrServerNotFound)
	}
	if listOf(t)(mustList(f, f.stCM))[f.both.ID] {
		t.Fatal("storage-only co-manager lists the dual server on the AI side")
	}
}

func TestServerRightNeverGrantsStorageSide(t *testing.T) {
	f := newAccessFixture(t)
	for _, id := range []string{f.st.ID, f.both.ID} {
		_, err := f.e.svc.authorizeStorageServer(f.e.ctx, f.aiCM, id)
		wantErr(t, "aiCM authorizeStorageServer "+id, err, ErrServerNotFound)
	}
	if listOf(t)(f.e.svc.ListStorageServers(f.e.ctx, f.aiCM))[f.both.ID] {
		t.Fatal("AI co-manager lists the dual server on the storage side")
	}
}

func TestInfraCallersUseInfraGate(t *testing.T) {
	f := newAccessFixture(t)
	s, ctx := f.e.svc, f.e.ctx
	id := f.both.ID
	_, err := s.GenerateAgentToken(ctx, f.aiCM, id)
	wantErr(t, "GenerateAgentToken", err, ErrServerRoleRightMissing)
	err = s.RevokeAgentToken(ctx, f.aiCM, id)
	wantErr(t, "RevokeAgentToken", err, ErrServerRoleRightMissing)
	_, err = s.DeleteServer(ctx, f.aiCM, id, false)
	wantErr(t, "DeleteServer", err, ErrServerRoleRightMissing)
	_, err = s.SetServerAdminGroups(ctx, f.aiCM, id, nil)
	wantErr(t, "SetServerAdminGroups", err, ErrServerRoleRightMissing)
	_, err = s.GetServer(ctx, f.aiCM, id)
	wantErr(t, "GetServer", err, nil)
	_, _, err = s.ServerHardware(ctx, f.aiCM, id)
	wantErr(t, "ServerHardware", err, nil)
	_, err = s.AgentTokenStatus(ctx, f.aiCM, id)
	wantErr(t, "AgentTokenStatus", err, nil)
}
