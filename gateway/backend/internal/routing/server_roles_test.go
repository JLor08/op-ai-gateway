// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"errors"
	"reflect"
	"testing"
)

func TestNormalizeServerRoles(t *testing.T) {
	got, err := NormalizeServerRoles([]string{" Storage ", "ai", "ai"})
	if err != nil || !reflect.DeepEqual(got, []string{ServerRoleAI, ServerRoleStorage}) {
		t.Fatalf("NormalizeServerRoles = %v, %v, want [ai storage]", got, err)
	}
	got, err = NormalizeServerRoles([]string{"storage"})
	if err != nil || !reflect.DeepEqual(got, []string{ServerRoleStorage}) {
		t.Fatalf("storage only = %v, %v", got, err)
	}
	if _, err := NormalizeServerRoles([]string{}); !errors.Is(err, ErrServerRolesEmpty) {
		t.Fatalf("empty = %v, want ErrServerRolesEmpty", err)
	}
	if _, err := NormalizeServerRoles(nil); !errors.Is(err, ErrServerRolesEmpty) {
		t.Fatalf("nil = %v, want ErrServerRolesEmpty", err)
	}
	if _, err := NormalizeServerRoles([]string{"  "}); !errors.Is(err, ErrServerRolesEmpty) {
		t.Fatalf("blank = %v, want ErrServerRolesEmpty", err)
	}
	if _, err := NormalizeServerRoles([]string{"gpu"}); !errors.Is(err, ErrServerRoleUnknown) {
		t.Fatalf("gpu = %v, want ErrServerRoleUnknown", err)
	}
	if _, err := NormalizeServerRoles([]string{"ai", "gpu"}); !errors.Is(err, ErrServerRoleUnknown) {
		t.Fatalf("ai+gpu = %v, want ErrServerRoleUnknown", err)
	}
}

func TestAIServerHasRoleDefaultsToAI(t *testing.T) {
	var s AIServer
	if !s.HasRole(ServerRoleAI) || s.HasRole(ServerRoleStorage) {
		t.Fatalf("empty roles must read as [ai]")
	}
	s.Roles = []string{ServerRoleStorage}
	if s.HasRole(ServerRoleAI) || !s.HasRole(ServerRoleStorage) {
		t.Fatalf("storage-only server: ai=%v storage=%v", s.HasRole(ServerRoleAI), s.HasRole(ServerRoleStorage))
	}
	s.Roles = []string{ServerRoleAI, ServerRoleStorage}
	if !s.HasRole(ServerRoleAI) || !s.HasRole(ServerRoleStorage) {
		t.Fatalf("dual-role server must have both")
	}
}
