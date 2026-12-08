// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
)

// storageManageGroupIDs returns the admin-tier groups the principal may manage
// STORAGE servers through (owner or co-manager with CanManageStorageServers).
// can_manage_servers never grants it and it never grants AI management.
func (s *Service) storageManageGroupIDs(ctx context.Context, principal auth.Token) (map[string]bool, error) {
	return s.manageGroupIDs(ctx, principal, func(p store.UserGroupManagerPerm) bool { return p.CanManageStorageServers })
}

// manageGroupsForRoles returns the intersection of the manage sets of roles: a
// group is in it only when the principal holds the right of every given role
// there. For [ai] it is exactly serverManageGroupIDs.
func (s *Service) manageGroupsForRoles(ctx context.Context, principal auth.Token, roles []string) (map[string]bool, error) {
	var out map[string]bool
	for _, role := range roles {
		var set map[string]bool
		var err error
		switch role {
		case routing.ServerRoleAI:
			set, err = s.serverManageGroupIDs(ctx, principal)
		case routing.ServerRoleStorage:
			set, err = s.storageManageGroupIDs(ctx, principal)
		default:
			set = map[string]bool{}
		}
		if err != nil {
			return nil, err
		}
		if out == nil {
			out = set
			continue
		}
		for gid := range out {
			if !set[gid] {
				delete(out, gid)
			}
		}
	}
	if out == nil {
		out = map[string]bool{}
	}
	return out, nil
}

// serverAccess says on which side of a server the caller holds the management
// right. A side is only meaningful when the server carries that role.
type serverAccess struct{ AI, Storage bool }

// linkedGroupManaged resolves the caller's manage set with load and reports
// whether one of the server's linked admin groups is in it.
func linkedGroupManaged(groupIDs []string, load func() (map[string]bool, error)) (bool, error) {
	manageGroups, err := load()
	if err != nil {
		return false, err
	}
	for _, gid := range groupIDs {
		if manageGroups[gid] {
			return true, nil
		}
	}
	return false, nil
}

// loadServerAccess loads the server and resolves the caller's access. An
// unknown id is ErrServerNotFound. System scope and owners hold both sides;
// everyone else holds a side when one of the server's linked admin groups is in
// the matching manage set. Only sides whose role the server carries are
// resolved, so an ai-only server costs exactly what it always did.
func (s *Service) loadServerAccess(ctx context.Context, principal auth.Token, id string) (routing.AIServer, serverAccess, error) {
	server, err := s.routes.AIServerByID(ctx, id)
	if err != nil {
		return routing.AIServer{}, serverAccess{}, ErrServerNotFound
	}
	if isSystem(principal) {
		return server, serverAccess{AI: true, Storage: true}, nil
	}
	owners, err := s.routes.ServerOwners(ctx, id)
	if err != nil {
		return routing.AIServer{}, serverAccess{}, err
	}
	for _, ownerID := range owners {
		if ownerID == principal.UserID {
			return server, serverAccess{AI: true, Storage: true}, nil
		}
	}
	groupIDs, err := s.routes.ServerAdminGroups(ctx, id)
	if err != nil {
		return routing.AIServer{}, serverAccess{}, err
	}
	var access serverAccess
	if len(groupIDs) == 0 {
		return server, access, nil
	}
	if server.HasRole(routing.ServerRoleAI) {
		held, err := linkedGroupManaged(groupIDs, func() (map[string]bool, error) {
			return s.serverManageGroupIDs(ctx, principal)
		})
		if err != nil {
			return routing.AIServer{}, serverAccess{}, err
		}
		access.AI = held
	}
	if server.HasRole(routing.ServerRoleStorage) {
		held, err := linkedGroupManaged(groupIDs, func() (map[string]bool, error) {
			return s.storageManageGroupIDs(ctx, principal)
		})
		if err != nil {
			return routing.AIServer{}, serverAccess{}, err
		}
		access.Storage = held
	}
	return server, access, nil
}

// authorizeStorageServer is the storage-side gate: the server must carry the
// storage role and the caller must hold the storage side, else ErrServerNotFound.
func (s *Service) authorizeStorageServer(ctx context.Context, principal auth.Token, id string) (routing.AIServer, error) {
	server, access, err := s.loadServerAccess(ctx, principal, id)
	if err != nil {
		return routing.AIServer{}, err
	}
	if !server.HasRole(routing.ServerRoleStorage) || !access.Storage {
		return routing.AIServer{}, ErrServerNotFound
	}
	return server, nil
}

// authorizeServerView admits a caller who holds the side of at least one role
// the server carries (read-only server surfaces).
func (s *Service) authorizeServerView(ctx context.Context, principal auth.Token, id string) (routing.AIServer, error) {
	server, access, err := s.loadServerAccess(ctx, principal, id)
	if err != nil {
		return routing.AIServer{}, err
	}
	if (server.HasRole(routing.ServerRoleAI) && access.AI) || (server.HasRole(routing.ServerRoleStorage) && access.Storage) {
		return server, nil
	}
	return routing.AIServer{}, ErrServerNotFound
}

// authorizeServerInfra gates server infrastructure: the caller needs the right
// of every role the server carries. Covering none is ErrServerNotFound (no
// leak); covering some is ErrServerRoleRightMissing.
func (s *Service) authorizeServerInfra(ctx context.Context, principal auth.Token, id string) (routing.AIServer, error) {
	server, access, err := s.loadServerAccess(ctx, principal, id)
	if err != nil {
		return routing.AIServer{}, err
	}
	hasAI, hasStorage := server.HasRole(routing.ServerRoleAI), server.HasRole(routing.ServerRoleStorage)
	coveredAI, coveredStorage := hasAI && access.AI, hasStorage && access.Storage
	switch {
	case (!hasAI || coveredAI) && (!hasStorage || coveredStorage):
		return server, nil
	case coveredAI || coveredStorage:
		return routing.AIServer{}, ErrServerRoleRightMissing
	default:
		return routing.AIServer{}, ErrServerNotFound
	}
}

// storageManagedServers returns the servers the caller manages on the storage
// side (system: every server), role filtering is left to the caller.
func (s *Service) storageManagedServers(ctx context.Context, principal auth.Token) ([]routing.AIServer, error) {
	if isSystem(principal) {
		return s.routes.AIServers(ctx)
	}
	manageGroups, err := s.storageManageGroupIDs(ctx, principal)
	if err != nil {
		return nil, err
	}
	groupIDs := make([]string, 0, len(manageGroups))
	for gid := range manageGroups {
		groupIDs = append(groupIDs, gid)
	}
	var byGroup []routing.AIServer
	if len(groupIDs) > 0 {
		byGroup, err = s.routes.ServersByAdminGroups(ctx, groupIDs)
		if err != nil {
			return nil, err
		}
	}
	byOwner, err := s.routes.ServersByOwner(ctx, principal.UserID)
	if err != nil {
		return nil, err
	}
	var servers []routing.AIServer
	seen := make(map[string]bool, len(byGroup)+len(byOwner))
	for _, list := range [][]routing.AIServer{byGroup, byOwner} {
		for _, srv := range list {
			if seen[srv.ID] {
				continue
			}
			seen[srv.ID] = true
			servers = append(servers, srv)
		}
	}
	return servers, nil
}

// ListStorageServers returns the storage-role servers the caller manages on the
// storage side (system: every server carrying the role).
func (s *Service) ListStorageServers(ctx context.Context, principal auth.Token) (ServerListResponse, error) {
	servers, err := s.storageManagedServers(ctx, principal)
	if err != nil {
		return ServerListResponse{}, err
	}
	values, settingsOK := s.systemSettingsSnapshot(ctx)
	out := make([]ServerDTO, 0, len(servers))
	for _, srv := range servers {
		if !srv.HasRole(routing.ServerRoleStorage) {
			continue
		}
		dto, err := s.serverDTOWith(ctx, principal, srv, values, settingsOK)
		if err != nil {
			return ServerListResponse{}, err
		}
		out = append(out, dto)
	}
	return ServerListResponse{Data: out}, nil
}

// serverRolesOf returns the server's roles for the wire, [ai] for a server
// built before roles existed.
func serverRolesOf(server routing.AIServer) []string {
	if len(server.Roles) == 0 {
		return []string{routing.ServerRoleAI}
	}
	return append([]string(nil), server.Roles...)
}
