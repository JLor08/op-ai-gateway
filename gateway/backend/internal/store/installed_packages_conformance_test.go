// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"reflect"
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
