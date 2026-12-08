// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
)

// ErrStorageProvisionForbidden is returned when the caller manages the
// resource group but holds the storage right on none of its storage-role
// servers, so they may not decide who gets storage access through it.
var ErrStorageProvisionForbidden = errors.New("resource_group.storage_provision_forbidden")

// ResourceGroupStorageProvisionsView lists the group's storage-access targets;
// same gate and shape as ResourceGroupProvisionsView.
func (s *Service) ResourceGroupStorageProvisionsView(ctx context.Context, principal auth.Token, id string) ([]ResourceGroupProvisionDTO, error) {
	if _, err := s.authorizeResourceGroup(ctx, principal, id); err != nil {
		return nil, err
	}
	provisions, err := s.routes.ResourceGroupStorageProvisions(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.provisionDTOs(ctx, provisions), nil
}

// SetResourceGroupStorageProvisions atomically replaces the group's
// storage-access targets. Order: resource-group gate, then (non-system) the
// storage right on at least one storage-role server in the group, then every
// target against the caller's visible landscape, all before any write. The
// set lives in its own table and never grants routing.
func (s *Service) SetResourceGroupStorageProvisions(ctx context.Context, principal auth.Token, id string, provisions []routing.ResourceGroupProvision) error {
	if _, err := s.authorizeResourceGroup(ctx, principal, id); err != nil {
		return err
	}
	if !isSystem(principal) {
		ok, err := s.holdsStorageRightInGroup(ctx, principal, id)
		if err != nil {
			return err
		}
		if !ok {
			return ErrStorageProvisionForbidden
		}
	}
	normalized, err := s.validateResourceGroupProvisions(ctx, principal, provisions)
	if err != nil {
		return err
	}
	return s.routes.SetResourceGroupStorageProvisions(ctx, id, normalized)
}

// holdsStorageRightInGroup reports whether authorizeStorageServer passes on at
// least one storage-role server of resource group rgID.
func (s *Service) holdsStorageRightInGroup(ctx context.Context, principal auth.Token, rgID string) (bool, error) {
	serverIDs, err := s.routes.ResourceGroupServers(ctx, rgID)
	if err != nil {
		return false, err
	}
	for _, sid := range serverIDs {
		_, err := s.authorizeStorageServer(ctx, principal, sid)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, ErrServerNotFound) {
			return false, err
		}
	}
	return false, nil
}

// storageProvisionedGroupIDs is the set of resource groups where the principal
// holds a storage-access provision (by user id, group memberships or service
// id).
func (s *Service) storageProvisionedGroupIDs(ctx context.Context, principal auth.Token) (map[string]bool, error) {
	targets, err := s.principalProvisionTargets(ctx, principal)
	if err != nil {
		return nil, err
	}
	rgIDs := map[string]bool{}
	for _, t := range targets {
		rgs, err := s.routes.ResourceGroupIDsByStorageProvisionTargets(ctx, t.kind, t.ids)
		if err != nil {
			return nil, err
		}
		for _, rg := range rgs {
			rgIDs[rg] = true
		}
	}
	return rgIDs, nil
}

// addStorageServersOfGroup adds the storage-role servers of resource group
// rgID to out (a dangling membership row is skipped).
func (s *Service) addStorageServersOfGroup(ctx context.Context, rgID string, out map[string]bool) error {
	serverIDs, err := s.routes.ResourceGroupServers(ctx, rgID)
	if err != nil {
		return err
	}
	for _, sid := range serverIDs {
		if out[sid] {
			continue
		}
		srv, err := s.routes.AIServerByID(ctx, sid)
		if errors.Is(err, store.ErrNotFound) {
			continue // dangling membership row: nothing to expose
		}
		if err != nil {
			return err
		}
		if srv.HasRole(routing.ServerRoleStorage) {
			out[sid] = true
		}
	}
	return nil
}

// StorageVisibleServerIDs returns the storage-role servers the principal may
// see as storage: those it manages on the storage side, plus the storage-role
// servers of every resource group where it holds a storage-access provision
// (user id, its user-tier and admin-tier memberships, or service id). It is
// independent of resource_provisioning_enforce, never reads routing
// provisions, and fails closed: on any error the map is empty.
func (s *Service) StorageVisibleServerIDs(ctx context.Context, principal auth.Token) (map[string]bool, error) {
	out := map[string]bool{}
	managed, err := s.storageManagedServers(ctx, principal)
	if err != nil {
		return map[string]bool{}, err
	}
	for _, srv := range managed {
		if srv.HasRole(routing.ServerRoleStorage) {
			out[srv.ID] = true
		}
	}
	rgIDs, err := s.storageProvisionedGroupIDs(ctx, principal)
	if err != nil {
		return map[string]bool{}, err
	}
	for rgID := range rgIDs {
		if err := s.addStorageServersOfGroup(ctx, rgID, out); err != nil {
			return map[string]bool{}, err
		}
	}
	return out, nil
}
