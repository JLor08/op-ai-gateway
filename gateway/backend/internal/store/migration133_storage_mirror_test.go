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

// mirrorMigration133Columns is the column set of every table migration 133
// creates. primary_source lives on mirror_profile_sources, not on
// mirror_sources: the default pypi index is a per-profile choice.
var mirrorMigration133Columns = map[string][]string{
	"mirror_sources":  {"config_json", "created_at", "id", "name", "redirect_hosts_json", "sync", "type", "updated_at", "variant_group"},
	"mirror_profiles": {"created_at", "id", "name", "target_json", "updated_at"},
	// port_offset arrives with migration 135 (the test migrates to head).
	"mirror_profile_sources":  {"port_offset", "position", "primary_source", "profile_id", "source_id"},
	"mirror_prefill_entries":  {"position", "profile_id", "spec", "type"},
	"storage_mirror_settings": {"internet", "max_bytes", "retention", "server_id", "updated_at"},
	"storage_mirror_sources":  {"credential_env", "priority", "server_id", "source_id"},
	"mirror_identities":       {"container_access", "key_created_at", "key_sealed", "kind", "profile_id", "server_id", "updated_at"},
	"mirror_prefill_runs":     {"code", "created_at", "entries_json", "finished_at", "id", "profile_id", "progress_at", "resolver_server_id", "started_at", "state", "trigger_kind"},
	"mirror_prefill_results":  {"code", "message", "position", "run_id", "spec", "state", "type"},
	"mirror_prefill_fills":    {"code", "done", "failed", "holder_server_id", "paths_json", "progress_at", "run_id", "server_id", "source_name", "state"},
	// exact arrives with migration 134 (the test migrates to head).
	"mirror_cache_deletes": {"bytes", "code", "created_at", "entries", "exact", "finished_at", "id", "prefix", "progress_at", "server_id", "source_name", "state"},
}

// TestMigration133StorageMirror runs migration 133 over a genuine version-132
// database: the eleven mirror tables appear with exactly their columns,
// mirror_identities is keyed by (server_id, kind), the two nullable capability
// columns are added to server_transfer_capabilities, and a capability row
// written before reads back with empty mirror blocks.
func TestMigration133StorageMirror(t *testing.T) {
	forEachDialectMigratedTo(t, 132, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		if _, ok := tableColumnDecls(ctx, t, s, "server_transfer_capabilities")["mirror_json"]; ok {
			t.Fatal("server_transfer_capabilities already has mirror_json at v132")
		}
		if _, err := s.exec(ctx, `insert into ai_servers (id, name, domain, provider, endpoint, status, health_status, created_at, updated_at)
			values ('srv_m133', 'm133', 'm133.example.test', 'mock', 'mock://m133', 'active', 'healthy', ?, ?)`, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := s.exec(ctx, `insert into server_transfer_capabilities (server_id, storage_json, install_json, updated_at)
			values ('srv_m133', '{"s":1}', '{"i":1}', ?)`, now); err != nil {
			t.Fatal(err)
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		for table, want := range mirrorMigration133Columns {
			if got := tableColumns(ctx, t, s, table); !reflect.DeepEqual(got, want) {
				t.Errorf("%s columns = %v, want %v", table, got, want)
			}
		}
		decls := tableColumnDecls(ctx, t, s, "server_transfer_capabilities")
		for _, col := range []string{"mirror_json", "mirror_client_json"} {
			if got := decls[col]; !strings.EqualFold(got, "text null (no default)") {
				t.Errorf("server_transfer_capabilities.%s = %q, want a nullable text column without a default", col, got)
			}
		}
		// mirror_identities is keyed by (server_id, kind): one server holds
		// an ai and a storage key side by side, never two of one kind.
		for _, kind := range []string{"ai", "storage"} {
			if _, err := s.exec(ctx, `insert into mirror_identities (server_id, kind, key_sealed, key_created_at, updated_at)
				values ('srv_m133', ?, 'k', ?, ?)`, kind, now, now); err != nil {
				t.Fatalf("insert %s identity: %v", kind, err)
			}
		}
		if _, err := s.exec(ctx, `insert into mirror_identities (server_id, kind, key_sealed, key_created_at, updated_at)
			values ('srv_m133', 'ai', 'k2', ?, ?)`, now, now); err == nil || !s.dl.isUniqueViolation(err) {
			t.Fatalf("a second ai identity for one server = %v, want a unique violation", err)
		}
		c, ok, err := s.TransferCapabilities(ctx, "srv_m133")
		if err != nil || !ok || c.StorageJSON != `{"s":1}` || c.InstallJSON != `{"i":1}` || c.MirrorJSON != "" || c.MirrorClientJSON != "" {
			t.Fatalf("existing capabilities = %+v, %v, %v", c, ok, err)
		}
	})
}

// TestMigration133CascadeClauses pins the cascade clauses no store reader can
// observe, by counting the child rows directly on both dialects:
//
//   - storage_mirror_sources with its server (the reader sees served sources
//     only through the settings row, which cascades too);
//   - mirror_profile_sources and mirror_prefill_entries with their profile;
//   - mirror_prefill_results and mirror_prefill_fills with their run (no
//     store method deletes a run, so the clause is exercised by a raw delete).
func TestMigration133CascadeClauses(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		count := func(table, col, val string) int {
			t.Helper()
			var n int
			if err := s.queryRow(ctx, `select count(*) from `+table+` where `+col+` = ?`, val).Scan(&n); err != nil {
				t.Fatalf("count %s: %v", table, err)
			}
			return n
		}
		storageTestServer(ctx, t, s, "srv_cc", now)
		if err := s.PutStorageMirrorSettings(ctx, routing.StorageMirrorSettings{
			ServerID: "srv_cc", Retention: routing.MirrorRetentionKeep, UpdatedAt: now,
			Sources: []routing.StorageMirrorSource{{SourceID: "msrc_a", Priority: 1}, {SourceID: "msrc_b", Priority: 2}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateMirrorProfile(ctx, routing.MirrorProfile{
			ID: "mprof_cc", Name: "cc", CreatedAt: now, UpdatedAt: now,
			Sources: []routing.MirrorProfileSource{{SourceID: "msrc_a", Primary: true}},
			Prefill: []routing.MirrorPrefillEntry{{Type: "pypi", Spec: "torch"}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateMirrorPrefillRun(ctx, routing.MirrorPrefillRun{
			ID: "mrun_cc", ProfileID: "mprof_cc", ResolverServerID: "srv_cc", State: routing.MirrorPrefillFilling,
			TriggerKind: routing.MirrorPrefillTriggerManual, CreatedAt: now,
			Results: []routing.MirrorPrefillResult{{Position: 0, State: "done"}},
			Fills:   []routing.MirrorPrefillFill{{ServerID: "srv_x", SourceName: "pypi", State: "queued"}},
		}); err != nil {
			t.Fatal(err)
		}
		before := map[string]int{
			"storage_mirror_sources": count("storage_mirror_sources", "server_id", "srv_cc"),
			"mirror_profile_sources": count("mirror_profile_sources", "profile_id", "mprof_cc"),
			"mirror_prefill_entries": count("mirror_prefill_entries", "profile_id", "mprof_cc"),
			"mirror_prefill_results": count("mirror_prefill_results", "run_id", "mrun_cc"),
			"mirror_prefill_fills":   count("mirror_prefill_fills", "run_id", "mrun_cc"),
		}
		if !reflect.DeepEqual(before, map[string]int{
			"storage_mirror_sources": 2, "mirror_profile_sources": 1, "mirror_prefill_entries": 1,
			"mirror_prefill_results": 1, "mirror_prefill_fills": 1,
		}) {
			t.Fatalf("child rows before the deletes = %v", before)
		}

		if err := s.DeleteAIServer(ctx, "srv_cc"); err != nil {
			t.Fatal(err)
		}
		if n := count("storage_mirror_sources", "server_id", "srv_cc"); n != 0 {
			t.Errorf("storage_mirror_sources kept %d rows of the deleted server", n)
		}
		if err := s.DeleteMirrorProfile(ctx, "mprof_cc"); err != nil {
			t.Fatal(err)
		}
		for _, table := range []string{"mirror_profile_sources", "mirror_prefill_entries"} {
			if n := count(table, "profile_id", "mprof_cc"); n != 0 {
				t.Errorf("%s kept %d rows of the deleted profile", table, n)
			}
		}
		if _, err := s.exec(ctx, `delete from mirror_prefill_runs where id = ?`, "mrun_cc"); err != nil {
			t.Fatal(err)
		}
		for _, table := range []string{"mirror_prefill_results", "mirror_prefill_fills"} {
			if n := count(table, "run_id", "mrun_cc"); n != 0 {
				t.Errorf("%s kept %d rows of the deleted run", table, n)
			}
		}
	})
}
