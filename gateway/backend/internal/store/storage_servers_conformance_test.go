// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"reflect"
	"testing"
	"time"
)

// TestConformanceServerRolesDefaultAndNarrowWriter pins the roles column: a
// server created without roles reads [ai], UpdateServerRoles is the only
// writer after create (a full-row UpdateAIServer leaves it), and an unknown id
// is ErrNotFound.
func TestConformanceServerRolesDefaultAndNarrowWriter(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		srv := seedNarrowWriterServer(ctx, t, s, now)
		got, err := s.AIServerByID(ctx, srv.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Roles, []string{routing.ServerRoleAI}) {
			t.Fatalf("default roles = %v, want [ai]", got.Roles)
		}
		if err := s.UpdateServerRoles(ctx, srv.ID, []string{routing.ServerRoleAI, routing.ServerRoleStorage}); err != nil {
			t.Fatalf("UpdateServerRoles: %v", err)
		}
		got, err = s.AIServerByID(ctx, srv.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Roles, []string{"ai", "storage"}) {
			t.Fatalf("roles = %v, want [ai storage]", got.Roles)
		}
		stale := srv
		stale.Roles = nil
		stale.Name = "srv-renamed"
		if err := s.UpdateAIServer(ctx, stale); err != nil {
			t.Fatalf("full update: %v", err)
		}
		got, err = s.AIServerByID(ctx, srv.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Name != "srv-renamed" || !reflect.DeepEqual(got.Roles, []string{"ai", "storage"}) {
			t.Fatalf("name/roles = %q/%v, want srv-renamed/[ai storage]", got.Name, got.Roles)
		}
		stale.Roles = []string{routing.ServerRoleStorage}
		if err := s.UpdateAIServer(ctx, stale); err != nil {
			t.Fatalf("full update with roles: %v", err)
		}
		got, _ = s.AIServerByID(ctx, srv.ID)
		if !reflect.DeepEqual(got.Roles, []string{"ai", "storage"}) {
			t.Fatalf("full update changed roles to %v", got.Roles)
		}
		if err := s.UpdateServerRoles(ctx, "srv_nope", []string{"ai"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown server = %v, want ErrNotFound", err)
		}
		// A server created with a storage-only role keeps it.
		st := srv
		st.ID, st.Name, st.Roles = "srv_storage", "srv-storage", []string{routing.ServerRoleStorage}
		if err := s.CreateAIServer(ctx, st); err != nil {
			t.Fatalf("create storage server: %v", err)
		}
		got, _ = s.AIServerByID(ctx, st.ID)
		if !reflect.DeepEqual(got.Roles, []string{"storage"}) {
			t.Fatalf("created roles = %v, want [storage]", got.Roles)
		}
		// Every list reader carries the roles.
		all, err := s.AIServers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range all {
			if a.ID == st.ID && !reflect.DeepEqual(a.Roles, []string{"storage"}) {
				t.Fatalf("AIServers roles = %v, want [storage]", a.Roles)
			}
		}
	})
}

// TestConformanceManagerStorageFlagDefaultsOff pins the opt-in manager flag.
func TestConformanceManagerStorageFlagDefaultsOff(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		if err := s.CreateUser(ctx, User{ID: "usr_sf1", Email: "sf1@x", DisplayName: "sf1", Role: "user", Status: UserStatusActive, PreferredLanguage: "de", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateUserGroup(ctx, UserGroup{ID: "ugrp_sf_sys", Tier: GroupTierSystem, Name: "Sys", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateUserGroup(ctx, UserGroup{ID: "ugrp_sf_adm", Tier: GroupTierAdmin, Name: "Adm", ParentGroupID: "ugrp_sf_sys", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := s.SetUserGroupManager(ctx, "ugrp_sf_adm", "usr_sf1"); err != nil {
			t.Fatal(err)
		}
		perms, err := s.UserGroupManagerPerms(ctx, "ugrp_sf_adm")
		if err != nil || len(perms) != 1 {
			t.Fatalf("perms = %+v err=%v", perms, err)
		}
		if perms[0].CanManageStorageServers || !perms[0].CanManageServers {
			t.Fatalf("defaults: storage=%v servers=%v, want false/true", perms[0].CanManageStorageServers, perms[0].CanManageServers)
		}
		p := perms[0]
		p.CanManageStorageServers = true
		if err := s.SetUserGroupManagerPermissions(ctx, "ugrp_sf_adm", p); err != nil {
			t.Fatal(err)
		}
		perms, _ = s.UserGroupManagerPerms(ctx, "ugrp_sf_adm")
		if !perms[0].CanManageStorageServers {
			t.Fatalf("flag did not round-trip: %+v", perms[0])
		}
		p.CanManageStorageServers = false
		if err := s.SetUserGroupManagerPermissions(ctx, "ugrp_sf_adm", p); err != nil {
			t.Fatal(err)
		}
		perms, _ = s.UserGroupManagerPerms(ctx, "ugrp_sf_adm")
		if perms[0].CanManageStorageServers {
			t.Fatalf("flag did not clear: %+v", perms[0])
		}
	})
}

// TestConformanceStorageProvisionsSeparateFromRouting pins that storage-access
// provisions live apart from routing provisions, replace as a set and cascade
// with the resource group.
func TestConformanceStorageProvisionsSeparateFromRouting(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		for _, id := range []string{"rgrp_sp1", "rgrp_sp2"} {
			if err := s.CreateResourceGroup(ctx, routing.ResourceGroup{ID: id, Name: id, Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.SetResourceGroupProvisions(ctx, "rgrp_sp1", []routing.ResourceGroupProvision{{Kind: routing.ProvisionKindUser, TargetID: "usr_r"}}); err != nil {
			t.Fatal(err)
		}
		storage := []routing.ResourceGroupProvision{
			{Kind: routing.ProvisionKindUserGroup, TargetID: "grp_s"},
			{Kind: routing.ProvisionKindUser, TargetID: "usr_s"},
			{Kind: routing.ProvisionKindUser, TargetID: "usr_s"},
		}
		if err := s.SetResourceGroupStorageProvisions(ctx, "rgrp_sp1", storage); err != nil {
			t.Fatalf("set storage provisions: %v", err)
		}
		got, err := s.ResourceGroupStorageProvisions(ctx, "rgrp_sp1")
		if err != nil {
			t.Fatal(err)
		}
		want := []routing.ResourceGroupProvision{
			{Kind: routing.ProvisionKindUser, TargetID: "usr_s"},
			{Kind: routing.ProvisionKindUserGroup, TargetID: "grp_s"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("storage provisions = %+v, want %+v", got, want)
		}
		routingProv, _ := s.ResourceGroupProvisions(ctx, "rgrp_sp1")
		if len(routingProv) != 1 || routingProv[0].TargetID != "usr_r" {
			t.Fatalf("routing provisions disturbed: %+v", routingProv)
		}
		ids, err := s.ResourceGroupIDsByStorageProvisionTargets(ctx, routing.ProvisionKindUser, []string{"usr_s", "usr_r"})
		if err != nil || !reflect.DeepEqual(ids, []string{"rgrp_sp1"}) {
			t.Fatalf("storage ids = %v err=%v, want [rgrp_sp1]", ids, err)
		}
		ids, err = s.ResourceGroupIDsByProvisionTargets(ctx, routing.ProvisionKindUser, []string{"usr_s"})
		if err != nil || len(ids) != 0 {
			t.Fatalf("routing ids for a storage target = %v err=%v, want none", ids, err)
		}
		ids, err = s.ResourceGroupIDsByStorageProvisionTargets(ctx, routing.ProvisionKindUser, nil)
		if err != nil || len(ids) != 0 {
			t.Fatalf("empty targets = %v err=%v", ids, err)
		}
		// Replace semantics.
		if err := s.SetResourceGroupStorageProvisions(ctx, "rgrp_sp1", []routing.ResourceGroupProvision{{Kind: routing.ProvisionKindService, TargetID: "svc_s"}}); err != nil {
			t.Fatal(err)
		}
		got, _ = s.ResourceGroupStorageProvisions(ctx, "rgrp_sp1")
		if len(got) != 1 || got[0].TargetID != "svc_s" {
			t.Fatalf("after replace = %+v", got)
		}
		if err := s.SetResourceGroupStorageProvisions(ctx, "rgrp_missing", nil); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing group = %v, want ErrNotFound", err)
		}
		// Cascade on resource group delete.
		if err := s.DeleteResourceGroup(ctx, "rgrp_sp1"); err != nil {
			t.Fatal(err)
		}
		got, err = s.ResourceGroupStorageProvisions(ctx, "rgrp_sp1")
		if err != nil || len(got) != 0 {
			t.Fatalf("after delete = %+v err=%v", got, err)
		}
		ids, _ = s.ResourceGroupIDsByStorageProvisionTargets(ctx, routing.ProvisionKindService, []string{"svc_s"})
		if len(ids) != 0 {
			t.Fatalf("storage ids after delete = %v", ids)
		}
	})
}
