// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestConformanceInstalledPackagesReplaceAndCascade pins the installed-package
// inventory on every routing store: replace is wholesale per server, the
// listing is ordered and never nil, servers do not see each other's rows, an
// unknown server is ErrNotFound and deleting the server removes its rows.
func TestConformanceInstalledPackagesReplaceAndCascade(t *testing.T) {
	now := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		seedBinariesServer(ctx, t, s, "srv_ip1", now)
		seedBinariesServer(ctx, t, s, "srv_ip2", now)

		empty, err := s.InstalledPackages(ctx, "srv_ip1")
		if err != nil || empty == nil || len(empty) != 0 {
			t.Fatalf("empty listing must be non-nil and empty: %v %v", empty, err)
		}
		if err := s.ReplaceInstalledPackages(ctx, "srv_nope", nil); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown server: err=%v, want ErrNotFound", err)
		}

		pkg := func(job, kind, cat, name, ver string) routing.InstalledPackage {
			return routing.InstalledPackage{
				InstallJobID: job, PackageID: "pkg_" + job, Kind: kind, Category: cat, Name: name, Version: ver,
				Digest: "d196e6830ffe1ee3f345922f282311cd5e61819891f00f6be3cb250fd29feab4",
				Path:   "/opt/bin/" + name, Files: 3, Bytes: 5 << 40, InstalledAt: now,
			}
		}
		first := []routing.InstalledPackage{
			pkg("sjb_3", "model", "chat", "qwen", "q4"),
			pkg("sjb_1", "binary", "", "llama", "b1"),
			pkg("sjb_2", "binary", "", "llama", ""),
		}
		if err := s.ReplaceInstalledPackages(ctx, "srv_ip1", first); err != nil {
			t.Fatalf("replace: %v", err)
		}
		if err := s.ReplaceInstalledPackages(ctx, "srv_ip2", []routing.InstalledPackage{pkg("sjb_9", "binary", "", "other", "x")}); err != nil {
			t.Fatal(err)
		}
		got, err := s.InstalledPackages(ctx, "srv_ip1")
		if err != nil {
			t.Fatal(err)
		}
		var jobs []string
		for _, p := range got {
			jobs = append(jobs, p.InstallJobID)
		}
		if want := []string{"sjb_2", "sjb_1", "sjb_3"}; !reflect.DeepEqual(jobs, want) {
			t.Fatalf("order = %v, want %v (kind, category, name, version, job)", jobs, want)
		}
		want := pkg("sjb_1", "binary", "", "llama", "b1")
		want.ServerID = "srv_ip1"
		if g := got[1]; !g.InstalledAt.Equal(now) || g.Bytes != want.Bytes || g.Files != 3 || g.Path != want.Path ||
			g.PackageID != want.PackageID || g.Digest != want.Digest || g.ServerID != "srv_ip1" || g.Version != "b1" {
			t.Fatalf("row did not round-trip: %+v", g)
		}

		// A replace is wholesale; a repeated install job id keeps the last row.
		if err := s.ReplaceInstalledPackages(ctx, "srv_ip1", []routing.InstalledPackage{
			pkg("sjb_1", "binary", "", "llama", "b1"), pkg("sjb_1", "binary", "", "llama", "b2"),
		}); err != nil {
			t.Fatal(err)
		}
		got, _ = s.InstalledPackages(ctx, "srv_ip1")
		if len(got) != 1 || got[0].Version != "b2" {
			t.Fatalf("after second replace = %+v", got)
		}
		if other, _ := s.InstalledPackages(ctx, "srv_ip2"); len(other) != 1 {
			t.Fatalf("the other server was touched: %+v", other)
		}
		if err := s.ReplaceInstalledPackages(ctx, "srv_ip1", nil); err != nil {
			t.Fatal(err)
		}
		if got, _ = s.InstalledPackages(ctx, "srv_ip1"); got == nil || len(got) != 0 {
			t.Fatalf("replace with nothing must clear: %v", got)
		}

		if err := s.DeleteAIServer(ctx, "srv_ip2"); err != nil {
			t.Fatalf("delete server: %v", err)
		}
		if got, err := s.InstalledPackages(ctx, "srv_ip2"); err != nil || len(got) != 0 {
			t.Fatalf("server delete must cascade: %v %v", got, err)
		}
	})
}

// TestConformanceInstalledPackagesWitness pins migration 132 on every routing
// store: the target (empty reads back as native), the reported snapshot digest
// and the verification result round-trip, verified_at in UTC and nil without
// a result.
func TestConformanceInstalledPackagesWitness(t *testing.T) {
	now := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	verifiedAt := time.Date(2026, 12, 9, 11, 30, 0, 0, time.FixedZone("CET", 3600))
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		seedBinariesServer(ctx, t, s, "srv_iw", now)
		base := routing.InstalledPackage{
			Kind: "binary", Name: "llama", Version: "b1", Digest: strings.Repeat("ab", 32),
			Path: "/opt/bin/llama", Files: 1, Bytes: 2, InstalledAt: now,
		}
		legacy, wsl, failed := base, base, base
		legacy.InstallJobID = "sjb_w1"
		wsl.InstallJobID, wsl.Target, wsl.Path = "sjb_w2", "wsl:Ubuntu-24.04", "/opt/op/llama"
		wsl.SnapshotDigest, wsl.VerificationState, wsl.VerifiedAt = strings.Repeat("cd", 32), routing.InstalledVerificationOK, &verifiedAt
		failed.InstallJobID, failed.Target = "sjb_w3", routing.StorageInstallTargetNative
		failed.VerificationState, failed.VerificationClass, failed.VerifiedAt = routing.InstalledVerificationFailed, "file missing", &verifiedAt
		if err := s.ReplaceInstalledPackages(ctx, "srv_iw", []routing.InstalledPackage{legacy, wsl, failed}); err != nil {
			t.Fatalf("replace: %v", err)
		}
		got, err := s.InstalledPackages(ctx, "srv_iw")
		if err != nil || len(got) != 3 {
			t.Fatalf("list = %+v, %v", got, err)
		}
		byID := map[string]routing.InstalledPackage{}
		for _, r := range got {
			byID[r.InstallJobID] = r
		}
		if r := byID["sjb_w1"]; r.Target != routing.StorageInstallTargetNative || r.SnapshotDigest != "" ||
			r.VerificationState != "" || r.VerificationClass != "" || r.VerifiedAt != nil {
			t.Fatalf("legacy row = %+v", r)
		}
		r := byID["sjb_w2"]
		if r.Target != "wsl:Ubuntu-24.04" || r.Path != "/opt/op/llama" || r.SnapshotDigest != wsl.SnapshotDigest ||
			r.VerificationState != "ok" || r.VerificationClass != "" || r.VerifiedAt == nil ||
			!r.VerifiedAt.Equal(verifiedAt) || r.VerifiedAt.Location() != time.UTC {
			t.Fatalf("wsl row = %+v", r)
		}
		if r := byID["sjb_w3"]; r.Target != "native" || r.VerificationState != "failed" || r.VerificationClass != "file missing" ||
			r.VerifiedAt == nil || !r.VerifiedAt.Equal(verifiedAt) {
			t.Fatalf("failed row = %+v", r)
		}
	})
}

// TestMigration132InstalledPackageWitness runs migration 132 over a genuine
// version-131 database: the five columns are added with their defaults, and a
// row written before reads back as a native package without a witness.
func TestMigration132InstalledPackageWitness(t *testing.T) {
	forEachDialectMigratedTo(t, 131, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
		if _, ok := tableColumnDecls(ctx, t, s, "server_installed_packages")["target"]; ok {
			t.Fatal("server_installed_packages already has target at v131")
		}
		seedBinariesServer(ctx, t, s, "srv_m132", now)
		if _, err := s.exec(ctx, `insert into server_installed_packages
			(server_id, install_job_id, kind, name, digest, path, files, bytes, installed_at)
			values ('srv_m132', 'sjb_m132', 'binary', 'llama', ?, '/opt/bin/llama', 1, 2, ?)`, strings.Repeat("ab", 32), now); err != nil {
			t.Fatal(err)
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		decls := tableColumnDecls(ctx, t, s, "server_installed_packages")
		for col, want := range map[string]string{
			"target":             "text not null default 'native'",
			"snapshot_digest":    "text not null default ''",
			"verification_state": "text not null default ''",
			"verification_class": "text not null default ''",
		} {
			got, ok := decls[col]
			if !ok || !strings.EqualFold(strings.ReplaceAll(got, "::text", ""), want) {
				t.Fatalf("server_installed_packages.%s = %q (present %v), want %q", col, got, ok, want)
			}
		}
		if _, ok := decls["verified_at"]; !ok {
			t.Fatal("server_installed_packages.verified_at missing")
		}
		rows, err := s.InstalledPackages(ctx, "srv_m132")
		if err != nil || len(rows) != 1 {
			t.Fatalf("rows = %+v, %v", rows, err)
		}
		if r := rows[0]; r.Target != "native" || r.SnapshotDigest != "" || r.VerificationState != "" || r.VerificationClass != "" || r.VerifiedAt != nil {
			t.Fatalf("existing row = %+v", r)
		}
	})
}

// TestConformanceStorageJobsByTargetKind pins the kind-filtered target listing
// the installed-package delete history reads: only that kind, only that
// target, newest first, active filter and limit honoured.
func TestConformanceStorageJobsByTargetKind(t *testing.T) {
	now := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		mk := func(id, kind, target string, at time.Time) {
			t.Helper()
			if err := s.CreateStorageJob(ctx, routing.StorageJob{
				ID: id, Kind: kind, State: routing.StorageJobRunning, TargetServerID: target,
				PackageSnapshot: "{}", CreatedAt: at,
			}); err != nil {
				t.Fatal(err)
			}
		}
		mk("d1", routing.StorageJobInstalledDelete, "srv_x", now)
		mk("d2", routing.StorageJobInstalledDelete, "srv_x", now.Add(time.Minute))
		mk("d3", routing.StorageJobInstalledDelete, "srv_y", now.Add(2*time.Minute))
		mk("c1", routing.StorageJobCopy, "srv_x", now.Add(3*time.Minute))
		if err := s.FinishStorageJob(ctx, "d1", routing.StorageJobFailed, now.Add(4*time.Minute), "x", "", ""); err != nil {
			t.Fatal(err)
		}
		ids := func(jobs []routing.StorageJob, err error) []string {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			out := []string{}
			for _, j := range jobs {
				out = append(out, j.ID)
			}
			return out
		}
		if got := ids(s.StorageJobsByTargetKind(ctx, "srv_x", routing.StorageJobInstalledDelete, false, 0)); !reflect.DeepEqual(got, []string{"d2", "d1"}) {
			t.Fatalf("all = %v", got)
		}
		if got := ids(s.StorageJobsByTargetKind(ctx, "srv_x", routing.StorageJobInstalledDelete, true, 0)); !reflect.DeepEqual(got, []string{"d2"}) {
			t.Fatalf("active = %v", got)
		}
		if got := ids(s.StorageJobsByTargetKind(ctx, "srv_x", routing.StorageJobInstalledDelete, false, 1)); !reflect.DeepEqual(got, []string{"d2"}) {
			t.Fatalf("limit = %v", got)
		}
		if got := ids(s.StorageJobsByTargetKind(ctx, "srv_x", routing.StorageJobCopy, false, 0)); !reflect.DeepEqual(got, []string{"c1"}) {
			t.Fatalf("copy kind = %v", got)
		}
	})
}
