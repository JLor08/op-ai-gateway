// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"testing"
)

// storageProvisionFixture extends the access fixture with a resource group
// (managed through ag) holding the AI server and the storage server, and a
// plain user who is provisioned into nothing.
type storageProvisionFixture struct {
	accessFixture
	rg       routing.ResourceGroup
	member   auth.Token
	resOnly  auth.Token
	outsider routing.AIServer // storage server in no resource group
}

func newStorageProvisionFixture(t *testing.T) storageProvisionFixture {
	t.Helper()
	f := newAccessFixture(t)
	e := f.e
	e.svc.settings = NewMemorySystemSettings()
	e.createUser("usr_member", "user")
	e.createUser("usr_resonly", "admin")
	e.mustAddMembers(f.system, f.sg.ID, "usr_member", "usr_resonly")
	e.mustAddMembers(f.agOwner, f.ag.ID, "usr_resonly")
	if err := e.svc.PromoteManager(e.ctx, f.agOwner, f.ag.ID, "usr_resonly", ManagerPermissions{CanManageResources: true}); err != nil {
		t.Fatal(err)
	}
	if err := e.dir.SetUserGroupManagerPermissions(e.ctx, f.ag.ID, store.UserGroupManagerPerm{
		UserID: "usr_resonly", CanManageResources: true,
	}); err != nil {
		t.Fatal(err)
	}
	rg := e.mustCreateResourceGroup(routing.ResourceGroup{
		ID: "rgrp_sp", Name: "RG_SP", Status: routing.ServerStatusActive,
		SystemGroupID: f.sg.ID, CreatedAt: e.now, UpdatedAt: e.now,
	})
	e.mustLinkResourceGroupAdminGroup(rg.ID, f.ag.ID)
	e.mustLinkResourceGroupServer(rg.ID, f.ai.ID)
	e.mustLinkResourceGroupServer(rg.ID, f.st.ID)
	outsider := mustCreateAIServer(t, e, routing.AIServer{ID: "srv_out", Name: "srv_out", Roles: []string{routing.ServerRoleStorage}})
	return storageProvisionFixture{
		accessFixture: f, rg: rg, member: token("usr_member"),
		resOnly: token("usr_resonly", "admin"), outsider: outsider,
	}
}

func (f storageProvisionFixture) storageProvision(kind, target string) {
	f.e.t.Helper()
	if err := f.e.routes.SetResourceGroupStorageProvisions(f.e.ctx, f.rg.ID, []routing.ResourceGroupProvision{{Kind: kind, TargetID: target}}); err != nil {
		f.e.t.Fatal(err)
	}
}

func TestStorageProvisionGrantsVisibilityNotRouting(t *testing.T) {
	f := newStorageProvisionFixture(t)
	mustSetProvisioningEnforce(f.e, true)
	f.storageProvision(routing.ProvisionKindUser, "usr_member")

	vis, err := f.e.svc.StorageVisibleServerIDs(f.e.ctx, f.member)
	if err != nil {
		t.Fatal(err)
	}
	if !vis[f.st.ID] || vis[f.ai.ID] || vis[f.outsider.ID] {
		t.Fatalf("visible = %v, want only %s", vis, f.st.ID)
	}
	allowed, err := f.e.svc.AllowedServerIDs(f.e.ctx, f.member, []string{f.ai.ID, f.st.ID})
	if err != nil {
		t.Fatal(err)
	}
	if allowed[f.ai.ID] {
		t.Fatalf("storage provision granted routing to the AI server: %v", allowed)
	}
}

func TestRoutingProvisionGrantsNoStorageVisibility(t *testing.T) {
	f := newStorageProvisionFixture(t)
	f.e.mustProvisionResourceGroup(f.rg.ID, routing.ProvisionKindUser, "usr_member")
	for _, enforce := range []bool{false, true} {
		mustSetProvisioningEnforce(f.e, enforce)
		vis, err := f.e.svc.StorageVisibleServerIDs(f.e.ctx, f.member)
		if err != nil {
			t.Fatal(err)
		}
		if len(vis) != 0 {
			t.Fatalf("enforce=%v: routing provision made storage servers visible: %v", enforce, vis)
		}
	}
}

func TestStorageServerOutsideGroupsVisibleToManagersOnly(t *testing.T) {
	for _, enforce := range []bool{false, true} {
		f := newStorageProvisionFixture(t)
		mustSetProvisioningEnforce(f.e, enforce)
		if err := f.e.routes.SetServerOwners(f.e.ctx, f.outsider.ID, []string{"usr_owner"}); err != nil {
			t.Fatal(err)
		}
		if err := f.e.routes.SetServerAdminGroup(f.e.ctx, f.outsider.ID, f.ag.ID); err != nil {
			t.Fatal(err)
		}
		want := map[string]bool{"system": true, "owner": true, "stCM": true, "bothCM": true}
		for name, p := range f.principals() {
			vis, err := f.e.svc.StorageVisibleServerIDs(f.e.ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			if vis[f.outsider.ID] != want[name] {
				t.Fatalf("enforce=%v %s sees outsider = %v, want %v", enforce, name, vis[f.outsider.ID], want[name])
			}
		}
		// The AI-only co-manager manages no storage side anywhere.
		vis, err := f.e.svc.StorageVisibleServerIDs(f.e.ctx, f.aiCM)
		if err != nil {
			t.Fatal(err)
		}
		if len(vis) != 0 {
			t.Fatalf("enforce=%v aiCM visible = %v, want none", enforce, vis)
		}
	}
}

func TestStorageProvisionViaUserGroupAndService(t *testing.T) {
	f := newStorageProvisionFixture(t)
	e := f.e
	e.mustAddMembers(f.agOwner, f.ag.ID, "usr_member")
	ug := e.mustCreateGroup(f.member, CreateGroupInput{Tier: store.GroupTierUser, Name: "UG", ParentGroupID: f.ag.ID})
	if err := e.routes.SetResourceGroupStorageProvisions(e.ctx, f.rg.ID, []routing.ResourceGroupProvision{
		{Kind: routing.ProvisionKindUserGroup, TargetID: ug.ID},
		{Kind: routing.ProvisionKindService, TargetID: "svc_x"},
	}); err != nil {
		t.Fatal(err)
	}
	vis, err := e.svc.StorageVisibleServerIDs(e.ctx, f.member)
	if err != nil {
		t.Fatal(err)
	}
	if !vis[f.st.ID] {
		t.Fatalf("user-group member does not see the storage server: %v", vis)
	}
	svcTok := auth.Token{Kind: "service", ServiceID: "svc_x"}
	vis, err = e.svc.StorageVisibleServerIDs(e.ctx, svcTok)
	if err != nil {
		t.Fatal(err)
	}
	if !vis[f.st.ID] || vis[f.ai.ID] {
		t.Fatalf("service visible = %v, want only %s", vis, f.st.ID)
	}
	other := auth.Token{Kind: "service", ServiceID: "svc_other"}
	vis, err = e.svc.StorageVisibleServerIDs(e.ctx, other)
	if err != nil || len(vis) != 0 {
		t.Fatalf("other service visible = %v, %v; want none", vis, err)
	}
	vis, err = e.svc.StorageVisibleServerIDs(e.ctx, f.stranger)
	if err != nil || len(vis) != 0 {
		t.Fatalf("stranger visible = %v, %v; want none", vis, err)
	}
}

func TestStorageProvisionViaAdminGroup(t *testing.T) {
	f := newStorageProvisionFixture(t)
	f.e.mustAddMembers(f.agOwner, f.ag.ID, "usr_member")
	f.storageProvision(routing.ProvisionKindAdminGroup, f.ag.ID)
	vis, err := f.e.svc.StorageVisibleServerIDs(f.e.ctx, f.member)
	if err != nil {
		t.Fatal(err)
	}
	if !vis[f.st.ID] || vis[f.ai.ID] {
		t.Fatalf("admin-group member visible = %v, want only %s", vis, f.st.ID)
	}
	vis, err = f.e.svc.StorageVisibleServerIDs(f.e.ctx, f.stranger)
	if err != nil || len(vis) != 0 {
		t.Fatalf("non-member visible = %v, %v; want none", vis, err)
	}
}

// ghostMemberStore reports a resource-group member that no longer exists, a
// dangling row the memory store would otherwise cascade away.
type ghostMemberStore struct{ routing.Store }

func (g ghostMemberStore) ResourceGroupServers(ctx context.Context, rgID string) ([]string, error) {
	ids, err := g.Store.ResourceGroupServers(ctx, rgID)
	return append(ids, "srv_ghost"), err
}

func TestStorageVisibilitySkipsDanglingMember(t *testing.T) {
	f := newStorageProvisionFixture(t)
	f.storageProvision(routing.ProvisionKindUser, "usr_member")
	f.e.svc.routes = ghostMemberStore{f.e.svc.routes}
	vis, err := f.e.svc.StorageVisibleServerIDs(f.e.ctx, f.member)
	if err != nil {
		t.Fatal(err)
	}
	if !vis[f.st.ID] || vis["srv_ghost"] {
		t.Fatalf("visible = %v, want the real storage server and no ghost", vis)
	}
}

func TestResourceGroupManagerWithoutStorageRightCannotSetStorageProvisions(t *testing.T) {
	f := newStorageProvisionFixture(t)
	prov := []routing.ResourceGroupProvision{{Kind: routing.ProvisionKindUser, TargetID: "usr_member"}}
	err := f.e.svc.SetResourceGroupStorageProvisions(f.e.ctx, f.resOnly, f.rg.ID, prov)
	wantErr(t, "resource-only manager", err, ErrStorageProvisionForbidden)
	got, err := f.e.routes.ResourceGroupStorageProvisions(f.e.ctx, f.rg.ID)
	if err != nil || len(got) != 0 {
		t.Fatalf("stored = %v, %v; want nothing written", got, err)
	}
	// A group without any storage server is forbidden too, even for the owner.
	e := f.e
	rg2 := e.mustCreateResourceGroup(routing.ResourceGroup{ID: "rgrp_ai", Name: "AI only", Status: routing.ServerStatusActive, SystemGroupID: f.sg.ID, CreatedAt: e.now, UpdatedAt: e.now})
	e.mustLinkResourceGroupAdminGroup(rg2.ID, f.ag.ID)
	e.mustLinkResourceGroupServer(rg2.ID, f.ai.ID)
	wantErr(t, "no storage server in group", e.svc.SetResourceGroupStorageProvisions(e.ctx, f.agOwner, rg2.ID, prov), ErrStorageProvisionForbidden)

	// The storage manager (owner of the AG) can; a target outside their
	// visible landscape is rejected before any write.
	wantErr(t, "owner ok", e.svc.SetResourceGroupStorageProvisions(e.ctx, f.agOwner, f.rg.ID, []routing.ResourceGroupProvision{{Kind: routing.ProvisionKindUser, TargetID: "usr_agowner"}}), nil)
	wantErr(t, "invalid target", e.svc.SetResourceGroupStorageProvisions(e.ctx, f.agOwner, f.rg.ID, []routing.ResourceGroupProvision{{Kind: routing.ProvisionKindUser, TargetID: "usr_nobody"}}), ErrResourceGroupProvisionTargetInvalid)
	view, err := e.svc.ResourceGroupStorageProvisionsView(e.ctx, f.agOwner, f.rg.ID)
	if err != nil || len(view) != 1 || view[0].TargetID != "usr_agowner" {
		t.Fatalf("view = %v, %v; want the one owner provision (invalid PUT must not write)", view, err)
	}
	// system bypasses the storage-right check.
	wantErr(t, "system", e.svc.SetResourceGroupStorageProvisions(e.ctx, f.system, rg2.ID, nil), nil)
}
