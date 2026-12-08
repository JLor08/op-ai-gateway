// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
	"slices"
	"testing"
)

func createRolesServer(f accessFixture, who string, roles []string) (ServerDTO, error) {
	p := f.principals()[who]
	return f.e.svc.CreateServer(f.e.ctx, p, CreateServerRequest{
		Name: "created-" + who, Domain: who + ".example.test",
		AdminGroupIDs: []string{f.ag.ID}, Roles: roles,
	})
}

func TestCreateServerWithRolesNeedsEveryRight(t *testing.T) {
	storage := []string{routing.ServerRoleStorage}
	ai := []string{routing.ServerRoleAI}
	both := []string{routing.ServerRoleAI, routing.ServerRoleStorage}
	cases := []struct {
		who   string
		roles []string
		want  error
		got   []string
	}{
		{"stCM", storage, nil, storage},
		{"stCM", ai, ErrServerForbidden, nil},
		{"stCM", both, ErrServerForbidden, nil},
		{"stCM", nil, ErrServerForbidden, nil},
		{"aiCM", ai, nil, ai},
		{"aiCM", nil, nil, ai},
		{"aiCM", storage, ErrServerForbidden, nil},
		{"aiCM", both, ErrServerForbidden, nil},
		{"bothCM", both, nil, both},
		{"bothCM", []string{" Storage ", "AI", "ai"}, nil, both},
		{"system", storage, nil, storage},
	}
	for _, c := range cases {
		f := newAccessFixture(t)
		dto, err := createRolesServer(f, c.who, c.roles)
		wantErr(t, c.who+" create", err, c.want)
		if c.want == nil && !slices.Equal(dto.Roles, c.got) {
			t.Fatalf("%s create roles %v = %v, want %v", c.who, c.roles, dto.Roles, c.got)
		}
	}
	f := newAccessFixture(t)
	_, err := createRolesServer(f, "system", []string{"bogus"})
	wantErr(t, "unknown role", err, routing.ErrServerRoleUnknown)
}

func TestCreateServerRolesLinkOnlyIntersectionGroups(t *testing.T) {
	f := newAccessFixture(t)
	// bothCM holds only the AI right in ag2: a dual-role server cannot be linked there.
	ag2 := f.e.mustCreateGroup(f.agOwner, CreateGroupInput{Tier: store.GroupTierAdmin, Name: "AG2", ParentGroupID: f.sg.ID})
	f.e.mustAddMembers(f.agOwner, ag2.ID, "usr_both")
	if err := f.e.svc.PromoteManager(f.e.ctx, f.agOwner, ag2.ID, "usr_both", ManagerPermissions{CanManageServers: true}); err != nil {
		t.Fatal(err)
	}
	_, err := f.e.svc.CreateServer(f.e.ctx, f.bothCM, CreateServerRequest{
		Name: "dual", Domain: "dual.example.test", AdminGroupIDs: []string{ag2.ID},
		Roles: []string{routing.ServerRoleAI, routing.ServerRoleStorage},
	})
	wantErr(t, "dual create into ai-only group", err, ErrServerAdminGroupInvalid)
	// The same group is fine for an ai-only server.
	if _, err := f.e.svc.CreateServer(f.e.ctx, f.bothCM, CreateServerRequest{
		Name: "aionly", Domain: "aionly.example.test", AdminGroupIDs: []string{ag2.ID},
	}); err != nil {
		t.Fatalf("ai-only create into ai-right group: %v", err)
	}
	// SetServerAdminGroups on an existing dual server applies the same intersection.
	_, err = f.e.svc.SetServerAdminGroups(f.e.ctx, f.bothCM, f.both.ID, []string{f.ag.ID, ag2.ID})
	wantErr(t, "relink dual server into ai-only group", err, ErrServerAdminGroupInvalid)
}

func addTestApplication(t *testing.T, f accessFixture, serverID string) {
	t.Helper()
	err := f.e.routes.CreateApplication(f.e.ctx, routing.Application{
		ID: "app_" + serverID, ServerID: serverID, Type: routing.ProviderMock, Port: 8100, Scheme: "http",
		Priority: 10, Weight: 50, TimeoutMS: 30000, Status: routing.ServerStatusActive,
		CreatedAt: f.e.now, UpdatedAt: f.e.now,
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSetServerRolesRefusesRemovingAIWithApplications(t *testing.T) {
	f := newAccessFixture(t)
	addTestApplication(t, f, f.both.ID)
	_, err := f.e.svc.SetServerRoles(f.e.ctx, f.owner, f.both.ID, []string{routing.ServerRoleStorage})
	wantErr(t, "remove ai with apps", err, ErrServerRoleInUse)
	got, err := f.e.routes.AIServerByID(f.e.ctx, f.both.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Roles, []string{routing.ServerRoleAI, routing.ServerRoleStorage}) {
		t.Fatalf("roles after refused change = %v, want unchanged", got.Roles)
	}
	// Without applications the role can go; dropping storage never needs the check.
	dto, err := f.e.svc.SetServerRoles(f.e.ctx, f.owner, f.st.ID, []string{routing.ServerRoleAI, routing.ServerRoleStorage})
	if err != nil || !slices.Equal(dto.Roles, []string{routing.ServerRoleAI, routing.ServerRoleStorage}) {
		t.Fatalf("add ai = (%v, %v)", dto.Roles, err)
	}
	dto, err = f.e.svc.SetServerRoles(f.e.ctx, f.owner, f.st.ID, []string{routing.ServerRoleStorage})
	if err != nil || !slices.Equal(dto.Roles, []string{routing.ServerRoleStorage}) {
		t.Fatalf("remove ai without apps = (%v, %v)", dto.Roles, err)
	}
	_, err = f.e.svc.SetServerRoles(f.e.ctx, f.owner, f.st.ID, nil)
	wantErr(t, "empty roles", err, routing.ErrServerRolesEmpty)
	_, err = f.e.svc.SetServerRoles(f.e.ctx, f.owner, f.st.ID, []string{"x"})
	wantErr(t, "unknown role", err, routing.ErrServerRoleUnknown)
}

// Removing the storage role while the server is the source of a queued or
// running storage job (upload, import, delete, a copy it serves) is refused:
// the jobs would vanish from the agent's document at once and only time out
// minutes or hours later. A finished job, and a copy onto the server, do not
// block.
func TestSetServerRolesRefusesRemovingStorageWithActiveJobs(t *testing.T) {
	f := newAccessFixture(t)
	mk := func(id, kind, state, src, dst string) {
		t.Helper()
		if err := f.e.routes.CreateStorageJob(f.e.ctx, routing.StorageJob{
			ID: id, Kind: kind, State: state, InitiatedBy: "usr_owner", SourceServerID: src, TargetServerID: dst,
			PackageID: "spk_x", PackageSnapshot: "{}", CreatedAt: f.e.now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	aiOnly := []string{routing.ServerRoleAI}
	mk("sjb_in", routing.StorageJobCopy, routing.StorageJobQueued, f.st.ID, f.both.ID)
	mk("sjb_done", routing.StorageJobUpload, routing.StorageJobQueued, f.both.ID, "")
	if err := f.e.routes.FinishStorageJob(f.e.ctx, "sjb_done", routing.StorageJobDone, f.e.now, "", "", ""); err != nil {
		t.Fatal(err)
	}
	mk("sjb_up", routing.StorageJobUpload, routing.StorageJobRunning, f.both.ID, "")
	_, err := f.e.svc.SetServerRoles(f.e.ctx, f.owner, f.both.ID, aiOnly)
	wantErr(t, "remove storage with a running upload", err, ErrServerRoleInUse)
	got, err := f.e.routes.AIServerByID(f.e.ctx, f.both.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Roles, []string{routing.ServerRoleAI, routing.ServerRoleStorage}) {
		t.Fatalf("roles after refused change = %v, want unchanged", got.Roles)
	}
	if err := f.e.routes.FinishStorageJob(f.e.ctx, "sjb_up", routing.StorageJobCancelled, f.e.now, "", "", ""); err != nil {
		t.Fatal(err)
	}
	dto, err := f.e.svc.SetServerRoles(f.e.ctx, f.owner, f.both.ID, aiOnly)
	if err != nil || !slices.Equal(dto.Roles, aiOnly) {
		t.Fatalf("remove storage with only finished jobs and an incoming copy = (%v, %v)", dto.Roles, err)
	}
}

func TestSetServerRolesAddingStorageNeedsStorageRight(t *testing.T) {
	f := newAccessFixture(t)
	both := []string{routing.ServerRoleAI, routing.ServerRoleStorage}
	_, err := f.e.svc.SetServerRoles(f.e.ctx, f.aiCM, f.ai.ID, both)
	wantErr(t, "aiCM adds storage", err, ErrServerRoleRightMissing)
	_, err = f.e.svc.SetServerRoles(f.e.ctx, f.stranger, f.ai.ID, both)
	wantErr(t, "stranger", err, ErrServerNotFound)
	_, err = f.e.svc.SetServerRoles(f.e.ctx, f.stCM, f.ai.ID, both)
	wantErr(t, "stCM sees nothing of an ai server", err, ErrServerNotFound)
	dto, err := f.e.svc.SetServerRoles(f.e.ctx, f.owner, f.ai.ID, both)
	if err != nil || !slices.Equal(dto.Roles, both) {
		t.Fatalf("owner adds storage = (%v, %v)", dto.Roles, err)
	}
	// A both-rights co-manager may add the role too.
	dto, err = f.e.svc.SetServerRoles(f.e.ctx, f.bothCM, f.st.ID, both)
	if err != nil || !slices.Equal(dto.Roles, both) {
		t.Fatalf("bothCM adds ai = (%v, %v)", dto.Roles, err)
	}
	// A storage-only co-manager cannot add ai to a storage server.
	f2 := newAccessFixture(t)
	_, err = f2.e.svc.SetServerRoles(f2.e.ctx, f2.stCM, f2.st.ID, both)
	wantErr(t, "stCM adds ai", err, ErrServerRoleRightMissing)
}

func TestCreateApplicationOnStorageOnlyServerNotFound(t *testing.T) {
	f := newAccessFixture(t)
	for _, who := range []string{"system", "owner", "stCM", "bothCM"} {
		_, err := f.e.svc.CreateApplication(f.e.ctx, f.principals()[who], f.st.ID, CreateApplicationRequest{
			Type: routing.ProviderMock, Port: 8100,
		})
		wantErr(t, who+" CreateApplication", err, ErrServerNotFound)
	}
}

func TestManagerStorageFlagRoundTrip(t *testing.T) {
	f := newAccessFixture(t)
	e := f.e
	e.createUser("usr_new", "admin")
	e.mustAddMembers(f.system, f.sg.ID, "usr_new")
	e.mustAddMembers(f.agOwner, f.ag.ID, "usr_new")
	flagOf := func() (storage, servers, group bool) {
		t.Helper()
		members, err := e.svc.GroupMembers(e.ctx, f.agOwner, f.ag.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range members {
			if m.UserID == "usr_new" {
				return m.CanManageStorageServers, m.CanManageServers, m.CanManageGroup
			}
		}
		t.Fatal("member row missing")
		return
	}
	if err := e.svc.PromoteManager(e.ctx, f.agOwner, f.ag.ID, "usr_new", ManagerPermissions{CanManageStorageServers: true}); err != nil {
		t.Fatal(err)
	}
	if st, sv, gr := flagOf(); !st || sv || gr {
		t.Fatalf("after promote storage/servers/group = %v/%v/%v, want true/false/false", st, sv, gr)
	}
	// Toggling a different flag while passing the storage flag keeps it.
	if err := e.svc.SetManagerPermissions(e.ctx, f.agOwner, f.ag.ID, "usr_new", ManagerPermissions{CanManageStorageServers: true, CanManageServers: true}); err != nil {
		t.Fatal(err)
	}
	if st, sv, _ := flagOf(); !st || !sv {
		t.Fatalf("after toggling servers storage/servers = %v/%v, want true/true", st, sv)
	}
	// The group DTO reflects it for the manager themself.
	groups, err := e.svc.ListGroups(e.ctx, token("usr_new", "admin"))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, g := range groups.Admin {
		if g.ID == f.ag.ID {
			found = true
			if !g.CanManageStorageServers {
				t.Fatalf("manager group DTO CanManageStorageServers = false")
			}
		}
	}
	if !found {
		t.Fatal("manager does not see the group")
	}
	if err := e.svc.SetManagerPermissions(e.ctx, f.agOwner, f.ag.ID, "usr_new", ManagerPermissions{CanManageServers: true}); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := flagOf(); st {
		t.Fatal("storage flag still set after toggling it off")
	}
	// Owner and system see every facet, including the new one.
	for _, p := range []string{"owner-of-ag", "system"} {
		tok := f.system
		if p == "owner-of-ag" {
			tok = f.agOwner
		}
		gl, err := e.svc.ListGroups(e.ctx, tok)
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range gl.Admin {
			if g.ID == f.ag.ID && !g.CanManageStorageServers {
				t.Fatalf("%s group DTO CanManageStorageServers = false", p)
			}
		}
	}
}

func TestAISurfacesExcludeStorageOnlyServers(t *testing.T) {
	newEnv := func(t *testing.T) (*groupTestEnv, routing.AIServer, routing.AIServer) {
		e := newGroupTestEnv(t)
		ai := mustCreateAIServer(t, e, routing.AIServer{ID: "srv_ai", Name: "gpu-ai", HealthStatus: routing.HealthHealthy})
		st := mustCreateAIServer(t, e, routing.AIServer{ID: "srv_st", Name: "gpu-st", HealthStatus: routing.HealthHealthy, Roles: []string{routing.ServerRoleStorage}})
		return e, ai, st
	}
	addMapping := func(t *testing.T, e *groupTestEnv, srv routing.AIServer, model string) {
		t.Helper()
		appID := "app_" + srv.ID
		if err := e.routes.CreateApplication(e.ctx, routing.Application{
			ID: appID, ServerID: srv.ID, Type: routing.ProviderMock, Port: 8100, Scheme: "http",
			Priority: 10, Weight: 50, TimeoutMS: 30000, Status: routing.ServerStatusActive, CreatedAt: e.now, UpdatedAt: e.now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.routes.CreateMapping(e.ctx, routing.ModelMapping{
			ID: "map_" + srv.ID, ApplicationID: appID, GatewayModelName: model, AppModelName: model,
			Status: routing.ServerStatusActive, CreatedAt: e.now, UpdatedAt: e.now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("serverFilterHosts", func(t *testing.T) {
		e, ai, _ := newEnv(t)
		hosts := e.svc.serverFilterHosts(e.ctx, usage.Query{Server: "gpu"})
		if !slices.Equal(hosts, []string{ai.ID}) {
			t.Fatalf("hosts = %v, want only the ai server", hosts)
		}
		hosts = e.svc.serverFilterHosts(e.ctx, usage.Query{ServerExact: "gpu-st", HasServerExact: true})
		if len(hosts) != 0 {
			t.Fatalf("exact filter on the storage server = %v, want none", hosts)
		}
	})
	t.Run("dashboardRouteData", func(t *testing.T) {
		e, _, _ := newEnv(t)
		metric, _ := e.svc.dashboardRouteData(e.ctx, token("usr_x", "system", "admin"))
		if metric != "1/1" {
			t.Fatalf("healthy/total = %q, want 1/1 (storage-only server not counted)", metric)
		}
	})
	t.Run("activeMappingViews", func(t *testing.T) {
		e, _, st := newEnv(t)
		addMapping(t, e, st, "ghost-model")
		views, err := e.svc.activeMappingViews(e.ctx)
		if err != nil || len(views) != 0 {
			t.Fatalf("views = (%d, %v), want none for a storage-only server", len(views), err)
		}
	})
	t.Run("gatewayModelExists and name collision", func(t *testing.T) {
		e, _, st := newEnv(t)
		addMapping(t, e, st, "ghost-model")
		ok, err := e.svc.gatewayModelExists(e.ctx, "ghost-model")
		if err != nil || ok {
			t.Fatalf("gatewayModelExists = (%v, %v), want false", ok, err)
		}
		taken, err := e.svc.nameTakenGlobally(e.ctx, "ghost-model", "")
		if err != nil || taken {
			t.Fatalf("nameTakenGlobally = (%v, %v), want false", taken, err)
		}
	})
	t.Run("KeptUpClusterHeads", func(t *testing.T) {
		f := newClusterFixture(t)
		a := f.member("A")
		f.clusterAgents(a.ID)
		req := clusterHeadRequest(autoMember(a.ID))
		req.Pinned = true
		head := f.mustPut(req)
		heads, err := f.svc.KeptUpClusterHeads(f.ctx)
		if err != nil || !slices.Equal(heads, []string{head.ID}) {
			t.Fatalf("baseline heads = (%v, %v), want [%s]", heads, err, head.ID)
		}
		if err := f.routes.UpdateServerRoles(f.ctx, f.head.ID, []string{routing.ServerRoleStorage}); err != nil {
			t.Fatal(err)
		}
		heads, err = f.svc.KeptUpClusterHeads(f.ctx)
		if err != nil || len(heads) != 0 {
			t.Fatalf("heads of a storage-only server = (%v, %v), want none", heads, err)
		}
	})
}

func TestResourceGroupServersRoleGate(t *testing.T) {
	f := newAccessFixture(t)
	e := f.e
	// rgAI manages the resource group and holds the AI server right only;
	// usr_owner owns the servers and manages the resource group too.
	e.createUser("usr_rgai", "admin")
	e.mustAddMembers(f.system, f.sg.ID, "usr_rgai")
	e.mustAddMembers(f.agOwner, f.ag.ID, "usr_rgai")
	if err := e.svc.PromoteManager(e.ctx, f.agOwner, f.ag.ID, "usr_rgai", ManagerPermissions{CanManageServers: true, CanManageResources: true}); err != nil {
		t.Fatal(err)
	}
	e.mustAddMembers(f.agOwner, f.ag.ID, "usr_owner")
	if err := e.svc.PromoteManager(e.ctx, f.agOwner, f.ag.ID, "usr_owner", ManagerPermissions{CanManageResources: true}); err != nil {
		t.Fatal(err)
	}
	rg := e.mustCreateResourceGroup(routing.ResourceGroup{
		ID: "rgrp_roles", Name: "Roles", Status: routing.ServerStatusActive, SystemGroupID: f.sg.ID,
		CreatedAt: e.now, UpdatedAt: e.now,
	})
	e.mustLinkResourceGroupAdminGroup(rg.ID, f.ag.ID)
	for _, id := range []string{f.ai.ID, f.st.ID, f.both.ID} {
		if err := e.routes.UpdateServerSystemGroup(e.ctx, id, f.sg.ID); err != nil {
			t.Fatal(err)
		}
	}
	rgAI := token("usr_rgai", "admin")
	for _, id := range []string{f.both.ID, f.st.ID} {
		_, err := e.svc.SetResourceGroupServers(e.ctx, rgAI, rg.ID, []string{id})
		wantErr(t, "rgai add "+id, err, ErrResourceGroupServerForbidden)
	}
	if _, err := e.svc.SetResourceGroupServers(e.ctx, rgAI, rg.ID, []string{f.ai.ID}); err != nil {
		t.Fatalf("rgai adds the ai-only server: %v", err)
	}
	owner := token("usr_owner", "admin")
	dto, err := e.svc.SetResourceGroupServers(e.ctx, owner, rg.ID, []string{f.ai.ID, f.both.ID, f.st.ID})
	if err != nil || len(dto.Servers) != 3 {
		t.Fatalf("owner adds dual and storage-only servers = (%d, %v)", len(dto.Servers), err)
	}
}
