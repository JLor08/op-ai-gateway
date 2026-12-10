// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
)

// SetServerRoles replaces a server's roles. The caller needs the right of
// every role the server carries now (authorizeServerInfra) and, for every role
// the change adds, that role's right on one of the server's linked admin groups
// (owners and system scope pass), else ErrServerRoleRightMissing. Removing ai
// while the server still has applications, or storage while the server is the
// source of a queued or running storage job (an upload, import or delete, or
// a copy it serves), is ErrServerRoleInUse: the jobs would drop out of the
// agent's transfer document at once and fail only on their timeouts. So is
// removing ai while a mirror profile is assigned, or storage while the server
// serves mirror sources. An empty
// or unknown role set is rejected by routing.NormalizeServerRoles.
func (s *Service) SetServerRoles(ctx context.Context, principal auth.Token, id string, roles []string) (ServerDTO, error) {
	server, err := s.authorizeServerInfra(ctx, principal, id)
	if err != nil {
		return ServerDTO{}, err
	}
	desired, err := routing.NormalizeServerRoles(roles)
	if err != nil {
		return ServerDTO{}, err
	}
	if err := s.checkAddedRoleRights(ctx, principal, server, desired); err != nil {
		return ServerDTO{}, err
	}
	if err := s.updateServerRolesChecked(ctx, server, desired); err != nil {
		return ServerDTO{}, err
	}
	if server.HasRole(routing.ServerRoleStorage) != slices.Contains(desired, routing.ServerRoleStorage) {
		// The document's storage section appears or disappears with the role.
		s.transferDocumentChanged(id)
	}
	server.Roles = desired
	return s.serverDTO(ctx, principal, server)
}

// checkAddedRoleRights requires the caller's right for every role the change
// adds, else ErrServerRoleRightMissing.
func (s *Service) checkAddedRoleRights(ctx context.Context, principal auth.Token, server routing.AIServer, desired []string) error {
	for _, role := range desired {
		if server.HasRole(role) {
			continue
		}
		ok, err := s.holdsRoleRight(ctx, principal, server.ID, role)
		if err != nil {
			return err
		}
		if !ok {
			return ErrServerRoleRightMissing
		}
	}
	return nil
}

// updateServerRolesChecked writes the roles after checkRemovedRolesUnused,
// under the mirror's write lock: a mirror write cannot add a served source or
// assign a profile between the check and the role change.
func (s *Service) updateServerRolesChecked(ctx context.Context, server routing.AIServer, desired []string) error {
	s.mirror.writeMu.Lock()
	defer s.mirror.writeMu.Unlock()
	if err := s.checkRemovedRolesUnused(ctx, server, desired); err != nil {
		return err
	}
	return s.routes.UpdateServerRoles(ctx, server.ID, desired)
}

// checkRemovedRolesUnused refuses to drop ai while the server has
// applications or a mirror profile assigned, or storage while it is the
// source of a queued or running storage job or serves mirror sources
// (ErrServerRoleInUse).
func (s *Service) checkRemovedRolesUnused(ctx context.Context, server routing.AIServer, desired []string) error {
	if server.HasRole(routing.ServerRoleAI) && !slices.Contains(desired, routing.ServerRoleAI) {
		apps, err := s.routes.ApplicationsByServer(ctx, server.ID)
		if err != nil {
			return err
		}
		if len(apps) > 0 {
			return ErrServerRoleInUse
		}
		assigned, err := s.mirrorProfileAssigned(ctx, server.ID)
		if err != nil {
			return err
		}
		if assigned {
			return ErrServerRoleInUse
		}
	}
	if server.HasRole(routing.ServerRoleStorage) && !slices.Contains(desired, routing.ServerRoleStorage) {
		active, err := s.routes.StorageJobsBySource(ctx, server.ID, true, 1)
		if err != nil {
			return err
		}
		if len(active) > 0 {
			return ErrServerRoleInUse
		}
		serving, err := s.mirrorServesSources(ctx, server.ID)
		if err != nil {
			return err
		}
		if serving {
			return ErrServerRoleInUse
		}
	}
	return nil
}

// holdsRoleRight reports whether principal holds the manage right of role on
// the server: system scope and the server's owners always do, everyone else
// through a linked admin group they manage for that role.
func (s *Service) holdsRoleRight(ctx context.Context, principal auth.Token, serverID, role string) (bool, error) {
	if isSystem(principal) {
		return true, nil
	}
	owners, err := s.routes.ServerOwners(ctx, serverID)
	if err != nil {
		return false, err
	}
	if slices.Contains(owners, principal.UserID) {
		return true, nil
	}
	manageGroups, err := s.manageGroupsForRoles(ctx, principal, []string{role})
	if err != nil {
		return false, err
	}
	groupIDs, err := s.routes.ServerAdminGroups(ctx, serverID)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(groupIDs, func(gid string) bool { return manageGroups[gid] }), nil
}

// aiRoleServers keeps the servers that carry the ai role. AI-side
// enumerations (routing views, model-name namespaces, cluster heads, usage
// server filters, the dashboard tally) go through it so a storage-only server
// never shows up there; certificate and NetBird sweeps apply to every server
// and do not.
func aiRoleServers(servers []routing.AIServer) []routing.AIServer {
	out := make([]routing.AIServer, 0, len(servers))
	for _, srv := range servers {
		if srv.HasRole(routing.ServerRoleAI) {
			out = append(out, srv)
		}
	}
	return out
}
