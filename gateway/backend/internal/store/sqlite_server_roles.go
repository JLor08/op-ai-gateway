// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"fmt"
	"op-ai-gateway/internal/routing"
	"strings"
)

// encodeServerRoles stores roles comma-joined in canonical order. No roles at
// all is the default [ai]; an unknown role is routing.ErrServerRoleUnknown.
func encodeServerRoles(roles []string) (string, error) {
	if len(roles) == 0 {
		return routing.ServerRoleAI, nil
	}
	normalized, err := routing.NormalizeServerRoles(roles)
	if err != nil {
		return "", err
	}
	return strings.Join(normalized, ","), nil
}

// decodeServerRoles reads the stored list back; an empty or unreadable value
// is [ai].
func decodeServerRoles(stored string) []string {
	normalized, err := routing.NormalizeServerRoles(strings.Split(stored, ","))
	if err != nil {
		return []string{routing.ServerRoleAI}
	}
	return normalized
}

// UpdateServerRoles writes only roles, with a targeted UPDATE. An invalid set
// is rejected before any write; an unknown id is ErrNotFound.
func (s *SQLiteStore) UpdateServerRoles(ctx context.Context, id string, roles []string) error {
	normalized, err := routing.NormalizeServerRoles(roles)
	if err != nil {
		return err
	}
	result, err := s.exec(ctx, `update ai_servers set roles = ? where id = ?`, strings.Join(normalized, ","), id)
	if err != nil {
		return fmt.Errorf("update server roles: %w", err)
	}
	return requireAffected(result)
}
