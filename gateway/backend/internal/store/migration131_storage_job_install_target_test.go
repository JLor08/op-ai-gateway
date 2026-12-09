// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
	"time"
)

// TestMigration131StorageJobInstallTarget runs migration 131 over a genuine
// version-130 database: the three columns are added with their defaults, and
// a job written before reads back as a native install without a script log
// or snapshot digest.
func TestMigration131StorageJobInstallTarget(t *testing.T) {
	forEachDialectMigratedTo(t, 130, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
		if _, ok := tableColumnDecls(ctx, t, s, "storage_jobs")["install_target"]; ok {
			t.Fatal("storage_jobs already has install_target at v130")
		}
		if _, err := s.exec(ctx, `insert into storage_jobs (id, kind, state, initiated_by, source_server_id, target_server_id,
			package_id, package_snapshot, secret_sealed, error_code, error_message, result_json, bytes_total, created_at)
			values (?, ?, ?, '', 'srv_s', 'srv_t', 'pkg', '{}', '', '', '', '', 0, ?)`,
			"job_m131", routing.StorageJobCopy, routing.StorageJobRunning, now); err != nil {
			t.Fatal(err)
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		decls := tableColumnDecls(ctx, t, s, "storage_jobs")
		for col, want := range map[string]string{
			"install_target":  "text not null default 'native'",
			"script_log":      "text not null default ''",
			"snapshot_digest": "text not null default ''",
		} {
			got, ok := decls[col]
			if !ok || !strings.EqualFold(strings.ReplaceAll(got, "::text", ""), want) {
				t.Fatalf("storage_jobs.%s = %q (present %v), want %q", col, got, ok, want)
			}
		}
		j, err := s.StorageJob(ctx, "job_m131")
		if err != nil || j.InstallTarget != "native" || j.ScriptLog != "" || j.SnapshotDigest != "" {
			t.Fatalf("existing job = %+v, %v", j, err)
		}
	})
}
