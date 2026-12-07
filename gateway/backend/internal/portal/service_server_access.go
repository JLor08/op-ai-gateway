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

// ErrServerRoleRightMissing is returned when the caller can see a server (they
// manage at least one of its roles) but lacks the right of another role the
// server carries for an infrastructure action (HTTP 403). A caller who manages
// none of the server's roles gets ErrServerNotFound instead, so nothing leaks.
var ErrServerRoleRightMissing = errors.New("server.role_right_missing")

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
		manageGroups, err := s.serverManageGroupIDs(ctx, principal)
		if err != nil {
			return routing.AIServer{}, serverAccess{}, err
		}
		for _, gid := range groupIDs {
			if manageGroups[gid] {
				access.AI = true
				break
			}
		}
	}
	if server.HasRole(routing.ServerRoleStorage) {
		manageGroups, err := s.storageManageGroupIDs(ctx, principal)
		if err != nil {
			return routing.AIServer{}, serverAccess{}, err
		}
		for _, gid := range groupIDs {
			if manageGroups[gid] {
				access.Storage = true
				break
			}
		}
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

// ListStorageServers returns the storage-role servers the caller manages on the
// storage side (system: every server carrying the role).
func (s *Service) ListStorageServers(ctx context.Context, principal auth.Token) (ServerListResponse, error) {
	var servers []routing.AIServer
	if isSystem(principal) {
		all, err := s.routes.AIServers(ctx)
		if err != nil {
			return ServerListResponse{}, err
		}
		servers = all
	} else {
		manageGroups, err := s.storageManageGroupIDs(ctx, principal)
		if err != nil {
			return ServerListResponse{}, err
		}
		groupIDs := make([]string, 0, len(manageGroups))
		for gid := range manageGroups {
			groupIDs = append(groupIDs, gid)
		}
		var byGroup []routing.AIServer
		if len(groupIDs) > 0 {
			byGroup, err = s.routes.ServersByAdminGroups(ctx, groupIDs)
			if err != nil {
				return ServerListResponse{}, err
			}
		}
		byOwner, err := s.routes.ServersByOwner(ctx, principal.UserID)
		if err != nil {
			return ServerListResponse{}, err
		}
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
