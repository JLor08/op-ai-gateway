// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"testing"
)

func TestUsableVendorAccountsExcludeManagementOnly(t *testing.T) {
	e := newVendorListUnion(t)
	list, err := e.svc.ListUsableVendorAccounts(e.ctx, e.cm, "")
	if err != nil {
		t.Fatal(err)
	}
	got := listedIDs(list)
	if slices.Contains(got, e.managedOnly) {
		t.Fatalf("management alone offered an account: %v", got)
	}
	for _, id := range []string{e.ownAccount, e.memberAndCM, grantShared, grantDup} {
		if !slices.Contains(got, id) {
			t.Errorf("missing usable account %q: %v", id, got)
		}
	}
	if len(got) != 4 {
		t.Fatalf("options = %v, want exactly four usable accounts", got)
	}
	for _, dto := range list.Data {
		if dto.IsOwner != (dto.ID == e.ownAccount) {
			t.Errorf("wrong ownership: %+v", dto)
		}
		if dto.IsOwner && dto.SharedBy != "" {
			t.Errorf("owner has shared_by: %+v", dto)
		}
		if dto.ShareLevel != "" || len(dto.AdminGroups) != 0 || dto.SystemGroupID != "" || dto.BaseURL != "" {
			t.Errorf("selection exposed management fields: %+v", dto)
		}
	}
	wire, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), "enc:key-") || strings.Contains(string(wire), "enc:oauth-") {
		t.Fatalf("selection exposed credentials: %s", wire)
	}
}

func TestUsableVendorAccountsFollowProvisioningAndFlags(t *testing.T) {
	e := newVendorListingEnv(t)
	for _, uid := range []string{grantDirect, grantAdminMember, grantUserGroupMember} {
		list, err := e.svc.ListUsableVendorAccounts(e.ctx, auth.Token{UserID: uid}, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range grantedShared {
			if !slices.Contains(listedIDs(list), id) {
				t.Errorf("%s missing %s: %v", uid, id, listedIDs(list))
			}
		}
	}
	principal := auth.Token{UserID: grantDirect}
	requireIDs := func(want ...string) {
		t.Helper()
		list, err := e.svc.ListUsableVendorAccounts(e.ctx, principal, "")
		if err != nil {
			t.Fatal(err)
		}
		if got := listedIDs(list); !slices.Equal(got, want) {
			t.Fatalf("options = %v, want %v", got, want)
		}
	}
	e.flags(false, false)
	requireIDs(grantOwnAccount)
	e.flags(true, true)
	setVendorSetting(t, e.svc, "vendor_subscriptions_enabled", false)
	requireIDs(grantOwnAccount, grantShared, grantFull, grantDup)
	setVendorSetting(t, e.svc, "vendor_subscriptions_enabled", true)
	requireIDs(grantOwnAccount, grantShared, grantFull, grantSub, grantDup)
	for _, status := range []string{routing.VendorAccountStatusDisabled, routing.VendorAccountStatusNeedsReconnect} {
		acc, err := e.routes.VendorAccountByID(e.ctx, grantShared)
		if err != nil {
			t.Fatal(err)
		}
		acc.Status = status
		if err := e.routes.UpdateVendorAccount(e.ctx, acc); err != nil {
			t.Fatal(err)
		}
		requireIDs(grantOwnAccount, grantFull, grantSub, grantDup)
	}
	setVendorSetting(t, e.svc, vendorAccountsEnabledKey, false)
	if _, err := e.svc.ListUsableVendorAccounts(e.ctx, principal, ""); !errors.Is(err, ErrVendorAccountsDisabled) {
		t.Fatalf("module off: %v", err)
	}
}

func TestUsableVendorAccountsUseTheServiceIdentity(t *testing.T) {
	e := newServiceTokenEnv(t)
	for _, caller := range []auth.Token{e.plainAdmin, e.reachingAdmin} {
		list, err := e.tokens.ListUsableVendorAccounts(e.ctx, caller, grantServiceOK)
		if err != nil {
			t.Fatal(err)
		}
		if got := listedIDs(list); !slices.Equal(got, grantedShared) {
			t.Fatalf("service options = %v, want %v", got, grantedShared)
		}
		for _, dto := range list.Data {
			if dto.IsOwner {
				t.Errorf("service owns an account: %+v", dto)
			}
		}
		list, err = e.tokens.ListUsableVendorAccounts(e.ctx, caller, grantServiceOther)
		if err != nil || len(list.Data) != 0 {
			t.Fatalf("unprovisioned service inherited caller reach: %+v, %v", list, err)
		}
	}
	for _, id := range []string{grantServiceOK, "missing-service"} {
		if _, err := e.tokens.ListUsableVendorAccounts(e.ctx, auth.Token{UserID: grantStranger}, id); !errors.Is(err, ErrServiceNotFound) {
			t.Fatalf("unauthorized service %s: %v", id, err)
		}
	}
}

func TestUsableVendorAccountsPermitTokenDelegates(t *testing.T) {
	e := newServiceTokenEnv(t)
	if err := e.routes.SetServiceDelegates(e.ctx, grantServiceOK, []routing.ServiceDelegate{{UserID: grantStranger}}); err != nil {
		t.Fatal(err)
	}
	list, err := e.tokens.ListUsableVendorAccounts(e.ctx, auth.Token{UserID: grantStranger}, grantServiceOK)
	if err != nil {
		t.Fatal(err)
	}
	if got := listedIDs(list); !slices.Equal(got, grantedShared) {
		t.Fatalf("token delegate options = %v, want %v", got, grantedShared)
	}
}

func TestUsableVendorAccountsReadFailures(t *testing.T) {
	e := newVendorListingEnv(t)
	caller := auth.Token{UserID: grantDirect}
	t.Run("own read error propagates", func(t *testing.T) {
		e.svc.routes = &failingVendorReadsStore{MemoryStore: e.routes, ownerErr: errGrantStore}
		if _, err := e.svc.ListUsableVendorAccounts(e.ctx, caller, ""); !errors.Is(err, errGrantStore) {
			t.Fatalf("own read: %v", err)
		}
	})
	t.Run("model read error propagates", func(t *testing.T) {
		e.svc.routes = &failingVendorReadsStore{MemoryStore: e.routes, modelsErr: errGrantStore}
		if _, err := e.svc.ListUsableVendorAccounts(e.ctx, caller, ""); !errors.Is(err, errGrantStore) {
			t.Fatalf("model read: %v", err)
		}
	})
	t.Run("shared failure retains own without granting shared", func(t *testing.T) {
		e.svc.routes = &failingGrantStore{Store: e.routes, provisionTargets: true}
		list, err := e.svc.ListUsableVendorAccounts(e.ctx, caller, "")
		if err != nil {
			t.Fatal(err)
		}
		if got := listedIDs(list); !slices.Equal(got, []string{grantOwnAccount}) {
			t.Fatalf("shared failure: %v", got)
		}
	})
}

func TestUsableVendorAccountsIdentifyTemporarilyUnavailableGrants(t *testing.T) {
	e := newVendorListUnion(t)
	acc, err := e.routes.VendorAccountByID(e.ctx, e.ownAccount)
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{routing.VendorAccountStatusDisabled, routing.VendorAccountStatusNeedsReconnect} {
		acc.Status = status
		if err := e.routes.UpdateVendorAccount(e.ctx, acc); err != nil {
			t.Fatal(err)
		}
		list, err := e.svc.ListUsableVendorAccounts(e.ctx, e.cm, "")
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(listedIDs(list), e.ownAccount) {
			t.Fatalf("unavailable account offered: %v", listedIDs(list))
		}
		if !slices.Equal(list.UnavailableAccountIDs, []string{e.ownAccount}) {
			t.Fatalf("unavailable IDs = %v, want only own unavailable grant", list.UnavailableAccountIDs)
		}
	}
	e.flags(true, true)
	setVendorSetting(t, e.svc, "vendor_subscriptions_enabled", false)
	list, err := e.svc.ListUsableVendorAccounts(e.ctx, e.cm, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(list.UnavailableAccountIDs, []string{e.ownAccount, grantSub}) {
		t.Fatalf("unavailable IDs = %v", list.UnavailableAccountIDs)
	}
	// Revoked sharing is not a temporary account state: never retain these IDs.
	e.flags(false, false)
	list, err = e.svc.ListUsableVendorAccounts(e.ctx, e.cm, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(list.UnavailableAccountIDs, []string{e.ownAccount}) {
		t.Fatalf("revoked accounts leaked into unavailable IDs: %v", list.UnavailableAccountIDs)
	}
	management, err := e.svc.ListVendorAccounts(e.ctx, e.cm)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(management)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), "unavailable_account_ids") {
		t.Fatalf("management contract changed: %s", wire)
	}
}
