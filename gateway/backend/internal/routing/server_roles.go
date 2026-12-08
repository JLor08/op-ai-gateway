// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"slices"
	"strings"
)

// The roles a server can carry. A server has at least one; canonical order is
// ServerRoleAI, ServerRoleStorage.
const (
	ServerRoleAI      = "ai"
	ServerRoleStorage = "storage"
)

// ServerRoleError is a role validation failure carrying a German, user-facing
// message (a typed error because staticcheck ST1005 forbids capitalised error
// strings).
type ServerRoleError struct{ Message string }

func (e *ServerRoleError) Error() string { return e.Message }

var (
	// ErrServerRolesEmpty rejects a role set with no role at all.
	ErrServerRolesEmpty = &ServerRoleError{"Ein Server braucht mindestens eine Rolle."}
	// ErrServerRoleUnknown rejects a role name other than ai and storage.
	ErrServerRoleUnknown = &ServerRoleError{"Unbekannte Server-Rolle."}
)

// NormalizeServerRoles trims, lowercases and dedupes in, returning the roles in
// canonical order. No role is ErrServerRolesEmpty, any name other than ai and
// storage is ErrServerRoleUnknown.
func NormalizeServerRoles(in []string) ([]string, error) {
	var hasAI, hasStorage bool
	for _, raw := range in {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "":
			continue
		case ServerRoleAI:
			hasAI = true
		case ServerRoleStorage:
			hasStorage = true
		default:
			return nil, ErrServerRoleUnknown
		}
	}
	out := make([]string, 0, 2)
	if hasAI {
		out = append(out, ServerRoleAI)
	}
	if hasStorage {
		out = append(out, ServerRoleStorage)
	}
	if len(out) == 0 {
		return nil, ErrServerRolesEmpty
	}
	return out, nil
}

// HasRole reports whether the server carries role. A server with no Roles set
// (a value built before roles existed) reads as [ai].
func (s AIServer) HasRole(role string) bool {
	if len(s.Roles) == 0 {
		return role == ServerRoleAI
	}
	return slices.Contains(s.Roles, role)
}

// ServerRolesStore is the narrow writer of a server's roles: CreateAIServer
// sets them once, UpdateAIServer never writes them.
type ServerRolesStore interface {
	// UpdateServerRoles writes only roles (already normalised by the caller;
	// the store normalises again and rejects an invalid set) with a targeted
	// UPDATE. An unknown id is ErrNotFound.
	UpdateServerRoles(ctx context.Context, id string, roles []string) error
}
