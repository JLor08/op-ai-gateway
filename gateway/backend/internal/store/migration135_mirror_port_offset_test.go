// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"testing"
	"time"
)

// TestMigration135AddsPortOffset runs migration 135 over a genuine
// version-134 database: a profile source written before it reads back with
// port offset -1 (none), and the column exists afterwards.
func TestMigration135AddsPortOffset(t *testing.T) {
	forEachDialectMigratedTo(t, 134, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
		if _, ok := tableColumnDecls(ctx, t, s, "mirror_profile_sources")["port_offset"]; ok {
			t.Fatal("mirror_profile_sources already has port_offset at v134")
		}
		if _, err := s.exec(ctx, `insert into mirror_profiles (id, name, target_json, created_at, updated_at)
			values ('mprof_m135', 'm135', '{}', ?, ?)`, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := s.exec(ctx, `insert into mirror_profile_sources (profile_id, source_id, position, primary_source)
			values ('mprof_m135', 'msrc_hub', 0, 0)`); err != nil {
			t.Fatal(err)
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		if _, ok := tableColumnDecls(ctx, t, s, "mirror_profile_sources")["port_offset"]; !ok {
			t.Fatal("mirror_profile_sources has no port_offset after the migration")
		}
		list, err := s.MirrorProfiles(ctx)
		if err != nil || len(list) != 1 || len(list[0].Sources) != 1 || list[0].Sources[0].PortOffset != -1 {
			t.Fatalf("profile after migration = %+v, %v", list, err)
		}
	})
}
