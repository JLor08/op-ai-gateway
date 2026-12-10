// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"testing"
	"time"
)

// TestMigration134CacheDeleteExact runs migration 134 over a genuine
// version-133 database: a cache delete written before it reads back as a
// prefix delete (Exact false), and the column exists afterwards.
func TestMigration134CacheDeleteExact(t *testing.T) {
	forEachDialectMigratedTo(t, 133, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		if _, ok := tableColumnDecls(ctx, t, s, "mirror_cache_deletes")["exact"]; ok {
			t.Fatal("mirror_cache_deletes already has exact at v133")
		}
		if _, err := s.exec(ctx, `insert into ai_servers (id, name, domain, provider, endpoint, status, health_status, created_at, updated_at)
			values ('srv_m134', 'm134', 'm134.example.test', 'mock', 'mock://m134', 'active', 'healthy', ?, ?)`, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := s.exec(ctx, `insert into mirror_cache_deletes (id, server_id, source_name, prefix, state, created_at)
			values ('mcdl_old', 'srv_m134', 'pypi', 'files/', 'queued', ?)`, now); err != nil {
			t.Fatal(err)
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		list, err := s.ActiveMirrorCacheDeletes(ctx)
		if err != nil || len(list) != 1 || list[0].ID != "mcdl_old" || list[0].Exact || list[0].Prefix != "files/" {
			t.Fatalf("delete after migration = %+v, %v", list, err)
		}
	})
}
