// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"op-ai-gateway/internal/routing"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestMigration126StorageServersFoundation runs migration 126 over a genuine
// version-125 database: the new columns and the table are absent before and
// present after with the declared defaults, and an existing server reads back
// as an AI server only.
func TestMigration126StorageServersFoundation(t *testing.T) {
	forEachDialectMigratedTo(t, 125, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
		if _, ok := tableColumnDecls(ctx, t, s, "ai_servers")["roles"]; ok {
			t.Fatal("ai_servers already has roles at v125")
		}
		seedBaselineServer(ctx, t, s, routing.AIServer{
			ID: "srv_m126", Name: "m126", Provider: routing.ProviderVLLM, Endpoint: "http://srv_m126:8000",
			Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
		})
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		for table, col := range map[string]struct{ name, decl string }{
			"ai_servers":          {"roles", "text not null default 'ai'"},
			"user_group_managers": {"can_manage_storage_servers", "integer not null default 0"},
		} {
			got, ok := tableColumnDecls(ctx, t, s, table)[col.name]
			if !ok || !strings.EqualFold(strings.ReplaceAll(got, "::text", ""), col.decl) {
				t.Fatalf("%s.%s = %q (present %v), want %q", table, col.name, got, ok, col.decl)
			}
		}
		got, err := s.AIServerByID(ctx, "srv_m126")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Roles, []string{routing.ServerRoleAI}) {
			t.Fatalf("existing server roles = %v, want [ai]", got.Roles)
		}
		if err := s.CreateResourceGroup(ctx, routing.ResourceGroup{ID: "rgrp_m126", Name: "m126", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := s.SetResourceGroupStorageProvisions(ctx, "rgrp_m126", []routing.ResourceGroupProvision{{Kind: routing.ProvisionKindUser, TargetID: "u"}}); err != nil {
			t.Fatalf("storage provisions table unusable: %v", err)
		}
	})
}
