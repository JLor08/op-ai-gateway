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

var mirrorTestNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func mirrorTestSource(id, name string) routing.MirrorSource {
	return routing.MirrorSource{
		ID: id, Name: name, Type: "pypi", ConfigJSON: `{"index_url":"https://pypi.org/simple"}`,
		RedirectHosts: []string{"files.pythonhosted.org"}, CreatedAt: mirrorTestNow, UpdatedAt: mirrorTestNow,
	}
}

func mirrorSourceIDs(list []routing.MirrorSource) []string {
	out := make([]string, 0, len(list))
	for _, s := range list {
		out = append(out, s.ID)
	}
	return out
}

func TestConformanceMirrorSourcesCRUD(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		if list, err := s.MirrorSources(ctx); err != nil || list == nil || len(list) != 0 {
			t.Fatalf("empty = %#v, %v (want a non-nil empty list)", list, err)
		}
		pypi := mirrorTestSource("msrc_b", "pypi")
		torch := mirrorTestSource("msrc_a", "pytorch-cu128")
		torch.ConfigJSON = `{"index_url":"https://download.pytorch.org/whl/cu128"}`
		torch.RedirectHosts = nil
		torch.VariantGroup = "pytorch"
		torch.Sync = true
		for _, src := range []routing.MirrorSource{torch, pypi} {
			if err := s.CreateMirrorSource(ctx, src); err != nil {
				t.Fatalf("create %s: %v", src.Name, err)
			}
		}
		if err := s.CreateMirrorSource(ctx, mirrorTestSource("msrc_c", "pypi")); !errors.Is(err, routing.ErrMirrorNameTaken) {
			t.Fatalf("duplicate name = %v, want ErrMirrorNameTaken", err)
		}
		list, err := s.MirrorSources(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// Listed by name; a nil redirect list reads back empty, not nil.
		torch.RedirectHosts = []string{}
		if !reflect.DeepEqual(list, []routing.MirrorSource{pypi, torch}) {
			t.Fatalf("list = %+v", list)
		}

		upd := pypi
		upd.Name, upd.Type, upd.ConfigJSON = "pypi-main", "files", `{"index_url":"https://mirror.example.test/simple"}`
		upd.RedirectHosts = []string{"a.example.test", "b.example.test"}
		upd.VariantGroup, upd.Sync = "grp", true
		upd.CreatedAt = mirrorTestNow.Add(time.Hour) // ignored: created_at is kept
		upd.UpdatedAt = mirrorTestNow.Add(time.Minute)
		if err := s.UpdateMirrorSource(ctx, upd); err != nil {
			t.Fatalf("update: %v", err)
		}
		upd.CreatedAt = mirrorTestNow
		list, _ = s.MirrorSources(ctx)
		if !reflect.DeepEqual(list, []routing.MirrorSource{upd, torch}) {
			t.Fatalf("after update = %+v", list)
		}
		taken := upd
		taken.Name = "pytorch-cu128"
		if err := s.UpdateMirrorSource(ctx, taken); !errors.Is(err, routing.ErrMirrorNameTaken) {
			t.Fatalf("rename onto a taken name = %v, want ErrMirrorNameTaken", err)
		}
		if err := s.UpdateMirrorSource(ctx, mirrorTestSource("msrc_nope", "other")); !errors.Is(err, routing.ErrMirrorNotFound) {
			t.Fatalf("update unknown = %v, want ErrMirrorNotFound", err)
		}
		if err := s.DeleteMirrorSource(ctx, "msrc_a"); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if err := s.DeleteMirrorSource(ctx, "msrc_a"); !errors.Is(err, routing.ErrMirrorNotFound) {
			t.Fatalf("delete twice = %v, want ErrMirrorNotFound", err)
		}
		if list, _ = s.MirrorSources(ctx); !reflect.DeepEqual(mirrorSourceIDs(list), []string{"msrc_b"}) {
			t.Fatalf("after delete = %v", mirrorSourceIDs(list))
		}
		// The freed name is reusable.
		if err := s.CreateMirrorSource(ctx, mirrorTestSource("msrc_d", "pytorch-cu128")); err != nil {
			t.Fatalf("reuse a freed name: %v", err)
		}
	})
}

func mirrorTestProfile(id, name string) routing.MirrorProfile {
	return routing.MirrorProfile{
		ID: id, Name: name,
		Target: map[string]string{"platform": "linux-x86_64", "python_version": "3.12", "manylinux": "2_28"},
		Sources: []routing.MirrorProfileSource{
			{SourceID: "msrc_z", Primary: true},
			{SourceID: "msrc_a"},
		},
		Prefill: []routing.MirrorPrefillEntry{
			{Type: "pypi", Spec: "torch==2.5.1"},
			{Type: "pypi", Spec: "vllm"},
		},
		CreatedAt: mirrorTestNow, UpdatedAt: mirrorTestNow,
	}
}

func TestConformanceMirrorProfileReplace(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		if list, err := s.MirrorProfiles(ctx); err != nil || list == nil || len(list) != 0 {
			t.Fatalf("empty = %#v, %v", list, err)
		}
		gpu := mirrorTestProfile("mprof_2", "gpu")
		cpu := mirrorTestProfile("mprof_1", "cpu")
		cpu.Sources = nil
		cpu.Prefill = nil
		cpu.Target = nil
		for _, p := range []routing.MirrorProfile{gpu, cpu} {
			if err := s.CreateMirrorProfile(ctx, p); err != nil {
				t.Fatalf("create %s: %v", p.Name, err)
			}
		}
		if err := s.CreateMirrorProfile(ctx, mirrorTestProfile("mprof_3", "gpu")); !errors.Is(err, routing.ErrMirrorNameTaken) {
			t.Fatalf("duplicate name = %v, want ErrMirrorNameTaken", err)
		}
		list, err := s.MirrorProfiles(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// Listed by name; empty parts read back as empty, never nil.
		cpu.Sources, cpu.Prefill, cpu.Target = []routing.MirrorProfileSource{}, []routing.MirrorPrefillEntry{}, map[string]string{}
		if !reflect.DeepEqual(list, []routing.MirrorProfile{cpu, gpu}) {
			t.Fatalf("list = %+v", list)
		}

		// Update replaces the sources and entries wholesale and keeps the
		// given order (here the reverse of byte order, so a driver that
		// sorted by id instead of position would fail).
		upd := gpu
		upd.Name = "gpu-cu128"
		upd.Target = map[string]string{"platform": "linux-aarch64", "python_version": "3.11"}
		upd.Sources = []routing.MirrorProfileSource{
			{SourceID: "msrc_y"},
			{SourceID: "msrc_x", Primary: true},
			{SourceID: "msrc_b"},
		}
		upd.Prefill = []routing.MirrorPrefillEntry{{Type: "pypi", Spec: "transformers"}}
		upd.UpdatedAt = mirrorTestNow.Add(time.Minute)
		if err := s.UpdateMirrorProfile(ctx, upd); err != nil {
			t.Fatalf("update: %v", err)
		}
		list, _ = s.MirrorProfiles(ctx)
		if !reflect.DeepEqual(list, []routing.MirrorProfile{cpu, upd}) {
			t.Fatalf("after update = %+v", list)
		}
		taken := upd
		taken.Name = "cpu"
		if err := s.UpdateMirrorProfile(ctx, taken); !errors.Is(err, routing.ErrMirrorNameTaken) {
			t.Fatalf("rename onto a taken name = %v, want ErrMirrorNameTaken", err)
		}
		// A failed update leaves the profile as it was (one transaction).
		if list, _ = s.MirrorProfiles(ctx); !reflect.DeepEqual(list, []routing.MirrorProfile{cpu, upd}) {
			t.Fatalf("a failed update changed the profile: %+v", list)
		}
		dupSrc := upd
		dupSrc.Sources = []routing.MirrorProfileSource{{SourceID: "msrc_q"}, {SourceID: "msrc_q"}}
		if err := s.UpdateMirrorProfile(ctx, dupSrc); !errors.Is(err, ErrConflict) {
			t.Fatalf("a source listed twice = %v, want ErrConflict", err)
		}
		if list, _ = s.MirrorProfiles(ctx); !reflect.DeepEqual(list, []routing.MirrorProfile{cpu, upd}) {
			t.Fatalf("a failed update changed the profile: %+v", list)
		}
		if err := s.UpdateMirrorProfile(ctx, mirrorTestProfile("mprof_nope", "nope")); !errors.Is(err, routing.ErrMirrorNotFound) {
			t.Fatalf("update unknown = %v, want ErrMirrorNotFound", err)
		}
		if err := s.DeleteMirrorProfile(ctx, "mprof_2"); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if err := s.DeleteMirrorProfile(ctx, "mprof_2"); !errors.Is(err, routing.ErrMirrorNotFound) {
			t.Fatalf("delete twice = %v, want ErrMirrorNotFound", err)
		}
		// Recreating the same id and name proves the sources and entries
		// went with the profile (a leftover link would collide or show up).
		again := mirrorTestProfile("mprof_2", "gpu")
		again.Sources = []routing.MirrorProfileSource{{SourceID: "msrc_a"}}
		again.Prefill = []routing.MirrorPrefillEntry{{Type: "pypi", Spec: "numpy"}}
		if err := s.CreateMirrorProfile(ctx, again); err != nil {
			t.Fatalf("recreate: %v", err)
		}
		if list, _ = s.MirrorProfiles(ctx); !reflect.DeepEqual(list, []routing.MirrorProfile{cpu, again}) {
			t.Fatalf("after recreate = %+v", list)
		}
	})
}

func TestConformanceStorageMirrorSettings(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_b", mirrorTestNow)
		storageTestServer(ctx, t, s, "srv_a", mirrorTestNow)
		if all, err := s.StorageMirrorSettingsAll(ctx); err != nil || all == nil || len(all) != 0 {
			t.Fatalf("empty = %#v, %v", all, err)
		}
		b := routing.StorageMirrorSettings{
			ServerID: "srv_b", Internet: true, Retention: routing.MirrorRetentionLRU, MaxBytes: 300 << 30,
			Sources: []routing.StorageMirrorSource{
				{SourceID: "msrc_z", Priority: 20},
				{SourceID: "msrc_b", Priority: 10, CredentialEnv: "PYPI_TOKEN"},
				{SourceID: "msrc_a", Priority: 20},
			},
			UpdatedAt: mirrorTestNow,
		}
		a := routing.StorageMirrorSettings{ServerID: "srv_a", Retention: routing.MirrorRetentionKeep, UpdatedAt: mirrorTestNow}
		for _, st := range []routing.StorageMirrorSettings{b, a} {
			if err := s.PutStorageMirrorSettings(ctx, st); err != nil {
				t.Fatalf("put %s: %v", st.ServerID, err)
			}
		}
		if err := s.PutStorageMirrorSettings(ctx, routing.StorageMirrorSettings{ServerID: "srv_nope", Retention: routing.MirrorRetentionKeep, UpdatedAt: mirrorTestNow}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown server = %v, want ErrNotFound", err)
		}
		all, err := s.StorageMirrorSettingsAll(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// Servers by id; served sources by priority, then source id.
		wantB := b
		wantB.Sources = []routing.StorageMirrorSource{b.Sources[1], b.Sources[2], b.Sources[0]}
		wantA := a
		wantA.Sources = []routing.StorageMirrorSource{}
		if !reflect.DeepEqual(all, []routing.StorageMirrorSettings{wantA, wantB}) {
			t.Fatalf("all = %+v", all)
		}

		// A second put replaces the settings and the served-source set.
		b2 := routing.StorageMirrorSettings{
			ServerID: "srv_b", Retention: routing.MirrorRetentionKeep, MaxBytes: 0,
			Sources:   []routing.StorageMirrorSource{{SourceID: "msrc_c", Priority: 1}},
			UpdatedAt: mirrorTestNow.Add(time.Minute),
		}
		if err := s.PutStorageMirrorSettings(ctx, b2); err != nil {
			t.Fatal(err)
		}
		all, _ = s.StorageMirrorSettingsAll(ctx)
		if !reflect.DeepEqual(all, []routing.StorageMirrorSettings{wantA, b2}) {
			t.Fatalf("after replace = %+v", all)
		}
		// A source listed twice is refused, and nothing changes.
		dup := b2
		dup.Sources = []routing.StorageMirrorSource{{SourceID: "msrc_q", Priority: 1}, {SourceID: "msrc_q", Priority: 2}}
		if err := s.PutStorageMirrorSettings(ctx, dup); !errors.Is(err, ErrConflict) {
			t.Fatalf("a source listed twice = %v, want ErrConflict", err)
		}
		if all, _ = s.StorageMirrorSettingsAll(ctx); !reflect.DeepEqual(all, []routing.StorageMirrorSettings{wantA, b2}) {
			t.Fatalf("a failed put changed the settings: %+v", all)
		}
	})
}

func TestConformanceMirrorIdentity(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_st", mirrorTestNow)
		storageTestServer(ctx, t, s, "srv_ai", mirrorTestNow)
		if list, err := s.MirrorIdentities(ctx); err != nil || list == nil || len(list) != 0 {
			t.Fatalf("empty = %#v, %v", list, err)
		}
		ai := routing.MirrorIdentity{
			ServerID: "srv_ai", Kind: routing.MirrorIdentityAI, ProfileID: "mprof_1", ContainerAccess: true,
			KeySealed: "sealed:ai", KeyCreatedAt: mirrorTestNow, UpdatedAt: mirrorTestNow,
		}
		st := routing.MirrorIdentity{
			ServerID: "srv_st", Kind: routing.MirrorIdentityStorage,
			KeySealed: "sealed:st", KeyCreatedAt: mirrorTestNow, UpdatedAt: mirrorTestNow,
		}
		for _, id := range []routing.MirrorIdentity{st, ai} {
			if err := s.PutMirrorIdentity(ctx, id); err != nil {
				t.Fatalf("put %s: %v", id.ServerID, err)
			}
		}
		if err := s.PutMirrorIdentity(ctx, routing.MirrorIdentity{ServerID: "srv_nope", Kind: routing.MirrorIdentityAI, KeySealed: "x", KeyCreatedAt: mirrorTestNow, UpdatedAt: mirrorTestNow}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown server = %v, want ErrNotFound", err)
		}
		list, err := s.MirrorIdentities(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(list, []routing.MirrorIdentity{ai, st}) {
			t.Fatalf("list = %+v", list)
		}
		// A put overwrites every field (a rotation, a profile change).
		ai2 := ai
		ai2.ProfileID, ai2.ContainerAccess = "", false
		ai2.KeySealed, ai2.KeyCreatedAt, ai2.UpdatedAt = "sealed:ai2", mirrorTestNow.Add(time.Hour), mirrorTestNow.Add(time.Hour)
		if err := s.PutMirrorIdentity(ctx, ai2); err != nil {
			t.Fatal(err)
		}
		if list, _ = s.MirrorIdentities(ctx); !reflect.DeepEqual(list, []routing.MirrorIdentity{ai2, st}) {
			t.Fatalf("after overwrite = %+v", list)
		}
		if err := s.DeleteMirrorIdentity(ctx, "srv_ai", routing.MirrorIdentityStorage); !errors.Is(err, routing.ErrMirrorNotFound) {
			t.Fatalf("delete a kind the server does not hold = %v, want ErrMirrorNotFound", err)
		}
		if err := s.DeleteMirrorIdentity(ctx, "srv_ai", routing.MirrorIdentityAI); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteMirrorIdentity(ctx, "srv_ai", routing.MirrorIdentityAI); !errors.Is(err, routing.ErrMirrorNotFound) {
			t.Fatalf("delete twice = %v, want ErrMirrorNotFound", err)
		}
		if list, _ = s.MirrorIdentities(ctx); !reflect.DeepEqual(list, []routing.MirrorIdentity{st}) {
			t.Fatalf("after delete = %+v", list)
		}
	})
}

// TestConformanceMirrorIdentityBothKinds pins the (server_id, kind) key: an
// AI server that also serves sources holds its ai read key and its storage
// peer key side by side, each upserted and deleted on its own, and a server
// delete removes both.
func TestConformanceMirrorIdentityBothKinds(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_both", mirrorTestNow)
		storageTestServer(ctx, t, s, "srv_other", mirrorTestNow)
		ai := routing.MirrorIdentity{
			ServerID: "srv_both", Kind: routing.MirrorIdentityAI, ProfileID: "mprof_1", ContainerAccess: true,
			KeySealed: "sealed:both-ai", KeyCreatedAt: mirrorTestNow, UpdatedAt: mirrorTestNow,
		}
		st := routing.MirrorIdentity{
			ServerID: "srv_both", Kind: routing.MirrorIdentityStorage,
			KeySealed: "sealed:both-st", KeyCreatedAt: mirrorTestNow.Add(time.Minute), UpdatedAt: mirrorTestNow.Add(time.Minute),
		}
		other := routing.MirrorIdentity{
			ServerID: "srv_other", Kind: routing.MirrorIdentityStorage,
			KeySealed: "sealed:other", KeyCreatedAt: mirrorTestNow, UpdatedAt: mirrorTestNow,
		}
		for _, id := range []routing.MirrorIdentity{st, other, ai} {
			if err := s.PutMirrorIdentity(ctx, id); err != nil {
				t.Fatalf("put %s/%s: %v", id.ServerID, id.Kind, err)
			}
		}
		// Listed by server id, then kind.
		if list, _ := s.MirrorIdentities(ctx); !reflect.DeepEqual(list, []routing.MirrorIdentity{ai, st, other}) {
			t.Fatalf("both kinds = %+v", list)
		}
		// A put of one kind (a rotation) leaves the other kind untouched.
		st2 := st
		st2.KeySealed, st2.UpdatedAt = "sealed:both-st2", mirrorTestNow.Add(time.Hour)
		if err := s.PutMirrorIdentity(ctx, st2); err != nil {
			t.Fatal(err)
		}
		if list, _ := s.MirrorIdentities(ctx); !reflect.DeepEqual(list, []routing.MirrorIdentity{ai, st2, other}) {
			t.Fatalf("after rotating the storage key = %+v", list)
		}
		// Deleting one kind leaves the other in place.
		if err := s.DeleteMirrorIdentity(ctx, "srv_both", routing.MirrorIdentityAI); err != nil {
			t.Fatal(err)
		}
		if list, _ := s.MirrorIdentities(ctx); !reflect.DeepEqual(list, []routing.MirrorIdentity{st2, other}) {
			t.Fatalf("after deleting the ai key = %+v", list)
		}
		// Deleting the server removes every kind it holds.
		if err := s.PutMirrorIdentity(ctx, ai); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteAIServer(ctx, "srv_both"); err != nil {
			t.Fatal(err)
		}
		if list, _ := s.MirrorIdentities(ctx); !reflect.DeepEqual(list, []routing.MirrorIdentity{other}) {
			t.Fatalf("after the server delete = %+v", list)
		}
	})
}

func TestConformanceMirrorPrefillRunLifecycle(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		if runs, err := s.ActiveMirrorPrefillRuns(ctx); err != nil || runs == nil || len(runs) != 0 {
			t.Fatalf("empty active = %#v, %v", runs, err)
		}
		if runs, err := s.MirrorPrefillRuns(ctx, "mprof_1", 10); err != nil || runs == nil || len(runs) != 0 {
			t.Fatalf("empty list = %#v, %v", runs, err)
		}
		run := func(id, profile string, created time.Time) routing.MirrorPrefillRun {
			return routing.MirrorPrefillRun{
				ID: id, ProfileID: profile, ResolverServerID: "srv_r", State: routing.MirrorPrefillQueued,
				TriggerKind: routing.MirrorPrefillTriggerManual, CreatedAt: created,
				Entries: []routing.MirrorPrefillEntry{},
				Results: []routing.MirrorPrefillResult{}, Fills: []routing.MirrorPrefillFill{},
			}
		}
		r1 := run("mrun_1", "mprof_1", mirrorTestNow)
		// The run's snapshot of the prefill list, in order.
		r1.Entries = []routing.MirrorPrefillEntry{{Type: "pypi", Spec: "torch==2.5.1"}, {Type: "pypi", Spec: "numpy"}}
		r2 := run("mrun_2", "mprof_1", mirrorTestNow.Add(time.Minute))
		r2.TriggerKind = routing.MirrorPrefillTriggerListChanged
		r3 := run("mrun_3", "mprof_2", mirrorTestNow.Add(2*time.Minute))
		created := mirrorTestNow.Add(2 * time.Minute)
		r3.ProgressAt = &created // carried by the insert
		for _, r := range []routing.MirrorPrefillRun{r1, r2, r3} {
			if err := s.CreateMirrorPrefillRun(ctx, r); err != nil {
				t.Fatalf("create %s: %v", r.ID, err)
			}
		}
		if err := s.CreateMirrorPrefillRun(ctx, r1); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate id = %v, want ErrConflict", err)
		}
		if runs, _ := s.ActiveMirrorPrefillRuns(ctx); !reflect.DeepEqual(runs, []routing.MirrorPrefillRun{r1, r2, r3}) {
			t.Fatalf("active (oldest first) = %+v", runs)
		}

		// resolving: the resolver's first report.
		started := mirrorTestNow.Add(3 * time.Minute)
		r1.State, r1.StartedAt, r1.ProgressAt = routing.MirrorPrefillResolving, &started, &started
		// An update never touches the snapshot.
		upd := r1
		upd.Entries = []routing.MirrorPrefillEntry{{Type: "pypi", Spec: "changed"}}
		if err := s.UpdateMirrorPrefillRun(ctx, upd); err != nil {
			t.Fatal(err)
		}
		results := []routing.MirrorPrefillResult{
			{Position: 1, Type: "pypi", Spec: "legacy-pkg", State: "failed", Code: "mirror.prefill_no_wheel", Message: "no wheel for the target"},
			{Position: 0, State: "done"},
		}
		if err := s.PutMirrorPrefillResults(ctx, "mrun_1", results); err != nil {
			t.Fatal(err)
		}
		// A second put replaces the whole result set.
		results = []routing.MirrorPrefillResult{
			{Position: 0, Type: "pypi", Spec: "torch==2.5.1", State: "done"},
			{Position: 1, Type: "pypi", Spec: "numpy", State: "done"},
		}
		if err := s.PutMirrorPrefillResults(ctx, "mrun_1", results); err != nil {
			t.Fatal(err)
		}
		if err := s.PutMirrorPrefillResults(ctx, "mrun_nope", results); !errors.Is(err, routing.ErrMirrorNotFound) {
			t.Fatalf("results for an unknown run = %v, want ErrMirrorNotFound", err)
		}
		r1.Results = results

		// filling: one fill per (server, source), upserted by key.
		fillB := routing.MirrorPrefillFill{
			ServerID: "srv_b", SourceName: "pypi", HolderServerID: "srv_r",
			Paths: []string{"files/torch/h/a.whl", "files/numpy/h/b.whl"}, State: "queued",
		}
		fillA := routing.MirrorPrefillFill{ServerID: "srv_a", SourceName: "pytorch-cu128", HolderServerID: "srv_r", Paths: []string{}, State: "queued"}
		for _, f := range []routing.MirrorPrefillFill{fillB, fillA} {
			if err := s.PutMirrorPrefillFill(ctx, "mrun_1", f); err != nil {
				t.Fatal(err)
			}
		}
		progressed := mirrorTestNow.Add(5 * time.Minute)
		fillB.State, fillB.Done, fillB.Failed, fillB.Code, fillB.ProgressAt = "failed", 1, 2, "mirror.upstream_failed", &progressed
		if err := s.PutMirrorPrefillFill(ctx, "mrun_1", fillB); err != nil {
			t.Fatal(err)
		}
		if err := s.PutMirrorPrefillFill(ctx, "mrun_nope", fillA); !errors.Is(err, routing.ErrMirrorNotFound) {
			t.Fatalf("fill for an unknown run = %v, want ErrMirrorNotFound", err)
		}
		// Fills listed by server id, then source name.
		r1.Fills = []routing.MirrorPrefillFill{fillA, fillB}
		r1.State = routing.MirrorPrefillFilling
		if err := s.UpdateMirrorPrefillRun(ctx, r1); err != nil {
			t.Fatal(err)
		}
		finished := mirrorTestNow.Add(4 * time.Minute)
		r2.State, r2.Code, r2.StartedAt, r2.FinishedAt = routing.MirrorPrefillFailed, "mirror.resolver_lost", &started, &finished
		r2.ResolverServerID = "srv_r2"
		if err := s.UpdateMirrorPrefillRun(ctx, r2); err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateMirrorPrefillRun(ctx, run("mrun_nope", "mprof_1", mirrorTestNow)); !errors.Is(err, routing.ErrMirrorNotFound) {
			t.Fatalf("update unknown = %v, want ErrMirrorNotFound", err)
		}

		if runs, _ := s.ActiveMirrorPrefillRuns(ctx); !reflect.DeepEqual(runs, []routing.MirrorPrefillRun{r1, r3}) {
			t.Fatalf("active after updates = %+v", runs)
		}
		// Newest first, limited, per profile.
		if runs, _ := s.MirrorPrefillRuns(ctx, "mprof_1", 10); !reflect.DeepEqual(runs, []routing.MirrorPrefillRun{r2, r1}) {
			t.Fatalf("profile runs = %+v", runs)
		}
		if runs, _ := s.MirrorPrefillRuns(ctx, "mprof_1", 1); !reflect.DeepEqual(runs, []routing.MirrorPrefillRun{r2}) {
			t.Fatalf("limited profile runs = %+v", runs)
		}
		if runs, _ := s.MirrorPrefillRuns(ctx, "mprof_1", 0); len(runs) != 2 {
			t.Fatalf("a non-positive limit lists all: %+v", runs)
		}

		r1.State, r1.FinishedAt = routing.MirrorPrefillDone, &finished
		if err := s.UpdateMirrorPrefillRun(ctx, r1); err != nil {
			t.Fatal(err)
		}
		if runs, _ := s.ActiveMirrorPrefillRuns(ctx); !reflect.DeepEqual(runs, []routing.MirrorPrefillRun{r3}) {
			t.Fatalf("active after done = %+v", runs)
		}
		if runs, _ := s.MirrorPrefillRuns(ctx, "mprof_1", 10); !reflect.DeepEqual(runs, []routing.MirrorPrefillRun{r2, r1}) {
			t.Fatalf("done run keeps results and fills: %+v", runs)
		}
	})
}

// assertMirrorPrefillRunsTieByteOrder writes two runs of one profile that
// share created_at, with ids whose byte order ("mrun_B" < "mrun_a") differs
// from a linguistic order, and pins that a limit of one keeps the byte-wise
// newest ("mrun_a"), as routing.SortMirrorPrefillRunsNewestFirst orders.
func assertMirrorPrefillRunsTieByteOrder(ctx context.Context, t *testing.T, s routing.Store) {
	t.Helper()
	for _, id := range []string{"mrun_B", "mrun_a"} {
		if err := s.CreateMirrorPrefillRun(ctx, routing.MirrorPrefillRun{
			ID: id, ProfileID: "mprof_tie", ResolverServerID: "srv_r", State: routing.MirrorPrefillDone,
			TriggerKind: routing.MirrorPrefillTriggerManual, CreatedAt: mirrorTestNow,
		}); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	runs, err := s.MirrorPrefillRuns(ctx, "mprof_tie", 1)
	if err != nil || len(runs) != 1 || runs[0].ID != "mrun_a" {
		t.Fatalf("limit 1 over a created_at tie = %+v, %v, want only mrun_a", runs, err)
	}
	runs, _ = s.MirrorPrefillRuns(ctx, "mprof_tie", 0)
	if len(runs) != 2 || runs[0].ID != "mrun_a" || runs[1].ID != "mrun_B" {
		t.Fatalf("tie order = %+v, want mrun_a, mrun_B", runs)
	}
}

func TestConformanceMirrorPrefillRunsLimitTieByteOrder(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		assertMirrorPrefillRunsTieByteOrder(context.Background(), t, s)
	})
}

// TestMirrorPrefillRunsLimitTieUnderLinguisticCollation repeats the tie case
// on a postgres id column with a linguistic (ICU) collation, where "mrun_B"
// sorts after "mrun_a": the local and CI images (alpine, musl) sort the
// default collation like C, so only an explicit collation proves the query
// breaks the tie in byte order and not by the column's collation.
func TestMirrorPrefillRunsLimitTieUnderLinguisticCollation(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		if s.dl.name() == "postgres" {
			var icu int
			if err := s.queryRow(ctx, `select count(*) from pg_collation where collname = 'en-x-icu'`).Scan(&icu); err != nil {
				t.Fatal(err)
			}
			if icu == 0 {
				t.Skip("postgres has no en-x-icu collation")
			}
			if _, err := s.exec(ctx, `alter table mirror_prefill_runs alter column id type text collate "en-x-icu"`); err != nil {
				t.Fatal(err)
			}
			var linguistic bool
			if err := s.queryRow(ctx, `select 'mrun_B' collate "en-x-icu" > 'mrun_a'`).Scan(&linguistic); err != nil || !linguistic {
				t.Fatalf("en-x-icu must sort mrun_B after mrun_a for this test to discriminate: %v, %v", linguistic, err)
			}
		}
		assertMirrorPrefillRunsTieByteOrder(ctx, t, s)
	})
}

func TestConformanceMirrorCacheDeletes(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_a", mirrorTestNow)
		if list, err := s.ActiveMirrorCacheDeletes(ctx); err != nil || list == nil || len(list) != 0 {
			t.Fatalf("empty = %#v, %v", list, err)
		}
		d2 := routing.MirrorCacheDelete{ID: "mdel_2", ServerID: "srv_a", SourceName: "pypi", Prefix: "", State: routing.MirrorCacheDeleteQueued, CreatedAt: mirrorTestNow.Add(time.Minute)}
		delivered := mirrorTestNow.Add(30 * time.Second)
		d1 := routing.MirrorCacheDelete{ID: "mdel_1", ServerID: "srv_a", SourceName: "pypi", Prefix: "simple/torch/", Exact: true, State: routing.MirrorCacheDeleteQueued, CreatedAt: mirrorTestNow, ProgressAt: &delivered}
		for _, d := range []routing.MirrorCacheDelete{d2, d1} {
			if err := s.CreateMirrorCacheDelete(ctx, d); err != nil {
				t.Fatalf("create %s: %v", d.ID, err)
			}
		}
		if err := s.CreateMirrorCacheDelete(ctx, d1); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate id = %v, want ErrConflict", err)
		}
		bad := d1
		bad.ID, bad.ServerID = "mdel_3", "srv_nope"
		if err := s.CreateMirrorCacheDelete(ctx, bad); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown server = %v, want ErrNotFound", err)
		}
		// A taken id on an unknown server: the server check wins in every
		// driver.
		bad.ID = d1.ID
		if err := s.CreateMirrorCacheDelete(ctx, bad); !errors.Is(err, ErrNotFound) {
			t.Fatalf("taken id on an unknown server = %v, want ErrNotFound", err)
		}
		if list, _ := s.ActiveMirrorCacheDeletes(ctx); !reflect.DeepEqual(list, []routing.MirrorCacheDelete{d1, d2}) {
			t.Fatalf("active (oldest first) = %+v", list)
		}
		// The progress time moves on an unfinished delete only.
		progressed := mirrorTestNow.Add(90 * time.Second)
		if err := s.MarkMirrorCacheDeleteProgress(ctx, "mdel_2", progressed); err != nil {
			t.Fatal(err)
		}
		d2.ProgressAt = &progressed
		if list, _ := s.ActiveMirrorCacheDeletes(ctx); !reflect.DeepEqual(list, []routing.MirrorCacheDelete{d1, d2}) {
			t.Fatalf("active after a progress mark = %+v", list)
		}
		if err := s.MarkMirrorCacheDeleteProgress(ctx, "mdel_nope", progressed); !errors.Is(err, routing.ErrMirrorNotFound) {
			t.Fatalf("mark unknown = %v, want ErrMirrorNotFound", err)
		}
		at := mirrorTestNow.Add(2 * time.Minute)
		if err := s.FinishMirrorCacheDelete(ctx, "mdel_1", "running", "", 1, 2, at); err == nil {
			t.Fatal("finishing with a non-terminal state must fail")
		}
		if err := s.FinishMirrorCacheDelete(ctx, "mdel_1", routing.MirrorCacheDeleteDone, "", 12, 5<<30, at); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishMirrorCacheDelete(ctx, "mdel_nope", routing.MirrorCacheDeleteDone, "", 0, 0, at); !errors.Is(err, routing.ErrMirrorNotFound) {
			t.Fatalf("finish unknown = %v, want ErrMirrorNotFound", err)
		}
		if err := s.MarkMirrorCacheDeleteProgress(ctx, "mdel_1", progressed); !errors.Is(err, routing.ErrMirrorNotFound) {
			t.Fatalf("mark finished = %v, want ErrMirrorNotFound", err)
		}
		if list, _ := s.ActiveMirrorCacheDeletes(ctx); !reflect.DeepEqual(list, []routing.MirrorCacheDelete{d2}) {
			t.Fatalf("active after finish = %+v", list)
		}
		if err := s.FinishMirrorCacheDelete(ctx, "mdel_2", routing.MirrorCacheDeleteFailed, "mirror.delete_stalled", 0, 0, at); err != nil {
			t.Fatal(err)
		}
		if list, _ := s.ActiveMirrorCacheDeletes(ctx); len(list) != 0 {
			t.Fatalf("active after both finished = %+v", list)
		}
	})
}

// TestConformanceMirrorServerDeleteCascade pins the server-delete cascade of
// the mirror tables: the server's settings, served sources, identity and
// cache deletes go with it (foreign keys in SQL, the memory store's mirror),
// a bystander server's rows stay, and the gateway-wide objects (sources,
// profiles, prefill runs) are untouched.
func TestConformanceMirrorServerDeleteCascade(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		for _, id := range []string{"srv_gone", "srv_stay"} {
			storageTestServer(ctx, t, s, id, mirrorTestNow)
			if err := s.PutStorageMirrorSettings(ctx, routing.StorageMirrorSettings{
				ServerID: id, Retention: routing.MirrorRetentionKeep, UpdatedAt: mirrorTestNow,
				Sources: []routing.StorageMirrorSource{{SourceID: "msrc_a", Priority: 1}},
			}); err != nil {
				t.Fatal(err)
			}
			for _, kind := range []string{routing.MirrorIdentityAI, routing.MirrorIdentityStorage} {
				if err := s.PutMirrorIdentity(ctx, routing.MirrorIdentity{
					ServerID: id, Kind: kind, KeySealed: "k", KeyCreatedAt: mirrorTestNow, UpdatedAt: mirrorTestNow,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.CreateMirrorCacheDelete(ctx, routing.MirrorCacheDelete{
				ID: "mdel_" + id, ServerID: id, SourceName: "pypi", State: routing.MirrorCacheDeleteQueued, CreatedAt: mirrorTestNow,
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.CreateMirrorSource(ctx, mirrorTestSource("msrc_a", "pypi")); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateMirrorProfile(ctx, mirrorTestProfile("mprof_1", "gpu")); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateMirrorPrefillRun(ctx, routing.MirrorPrefillRun{
			ID: "mrun_1", ProfileID: "mprof_1", ResolverServerID: "srv_gone", State: routing.MirrorPrefillQueued,
			TriggerKind: routing.MirrorPrefillTriggerManual, CreatedAt: mirrorTestNow,
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.PutMirrorPrefillFill(ctx, "mrun_1", routing.MirrorPrefillFill{ServerID: "srv_gone", SourceName: "pypi", State: "queued"}); err != nil {
			t.Fatal(err)
		}

		if err := s.DeleteAIServer(ctx, "srv_gone"); err != nil {
			t.Fatal(err)
		}

		settings, err := s.StorageMirrorSettingsAll(ctx)
		if err != nil || len(settings) != 1 || settings[0].ServerID != "srv_stay" || len(settings[0].Sources) != 1 {
			t.Fatalf("settings after delete = %+v, %v", settings, err)
		}
		ids, err := s.MirrorIdentities(ctx)
		if err != nil || len(ids) != 2 || ids[0].ServerID != "srv_stay" || ids[1].ServerID != "srv_stay" {
			t.Fatalf("identities after delete = %+v, %v", ids, err)
		}
		dels, err := s.ActiveMirrorCacheDeletes(ctx)
		if err != nil || len(dels) != 1 || dels[0].ServerID != "srv_stay" {
			t.Fatalf("cache deletes after delete = %+v, %v", dels, err)
		}
		// Recreating the server under the same id inherits nothing.
		storageTestServer(ctx, t, s, "srv_gone", mirrorTestNow)
		if settings, _ = s.StorageMirrorSettingsAll(ctx); len(settings) != 1 {
			t.Fatalf("a recreated server inherited settings: %+v", settings)
		}
		if srcs, _ := s.MirrorSources(ctx); len(srcs) != 1 {
			t.Fatalf("sources must survive a server delete: %+v", srcs)
		}
		if profs, _ := s.MirrorProfiles(ctx); len(profs) != 1 || len(profs[0].Sources) != 2 {
			t.Fatalf("profiles must survive a server delete: %+v", profs)
		}
		// Runs and fills are history without a server foreign key.
		runs, _ := s.MirrorPrefillRuns(ctx, "mprof_1", 10)
		if len(runs) != 1 || runs[0].ResolverServerID != "srv_gone" || len(runs[0].Fills) != 1 {
			t.Fatalf("prefill history must survive a server delete: %+v", runs)
		}
	})
}

func TestConformanceTransferCapabilitiesMirrorColumns(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_a", mirrorTestNow)
		st, mi, mc := `{"s":1}`, `{"types":[]}`, `{"port":7480}`
		// The storage block alone: both mirror columns read back empty
		// (NULL in SQL).
		if err := s.UpsertTransferCapabilities(ctx, "srv_a", &st, nil, nil, nil, mirrorTestNow); err != nil {
			t.Fatal(err)
		}
		got, ok, err := s.TransferCapabilities(ctx, "srv_a")
		if err != nil || !ok || got.StorageJSON != st || got.MirrorJSON != "" || got.MirrorClientJSON != "" {
			t.Fatalf("storage only = %+v, %v, %v", got, ok, err)
		}
		if err := s.UpsertTransferCapabilities(ctx, "srv_a", nil, nil, &mi, nil, mirrorTestNow); err != nil {
			t.Fatal(err)
		}
		got, _, _ = s.TransferCapabilities(ctx, "srv_a")
		if got.StorageJSON != st || got.MirrorJSON != mi || got.MirrorClientJSON != "" {
			t.Fatalf("after mirror = %+v", got)
		}
		if err := s.UpsertTransferCapabilities(ctx, "srv_a", nil, nil, nil, &mc, mirrorTestNow.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		got, _, _ = s.TransferCapabilities(ctx, "srv_a")
		if got.StorageJSON != st || got.MirrorJSON != mi || got.MirrorClientJSON != mc || !got.UpdatedAt.Equal(mirrorTestNow.Add(time.Minute)) {
			t.Fatalf("after mirror client = %+v", got)
		}
		// A new server's first report can carry only the mirror blocks.
		storageTestServer(ctx, t, s, "srv_b", mirrorTestNow)
		empty := ""
		if err := s.UpsertTransferCapabilities(ctx, "srv_b", nil, nil, &mi, &empty, mirrorTestNow); err != nil {
			t.Fatal(err)
		}
		got, _, _ = s.TransferCapabilities(ctx, "srv_b")
		if got.StorageJSON != "" || got.InstallJSON != "" || got.MirrorJSON != mi || got.MirrorClientJSON != "" {
			t.Fatalf("mirror-only first report = %+v", got)
		}
		if err := s.UpsertTransferCapabilities(ctx, "srv_nope", nil, nil, &mi, &mc, mirrorTestNow); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown server = %v, want ErrNotFound", err)
		}
	})
}

// TestMirrorProfileSourcePortOffsetRoundTrip pins that a profile source's
// port offset (an oci source's forwarder port, -1 for none) survives create,
// update and a fresh listing on every driver.
func TestMirrorProfileSourcePortOffsetRoundTrip(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		p := mirrorTestProfile("mprof_po", "ports")
		p.Sources = []routing.MirrorProfileSource{
			{SourceID: "msrc_hub", PortOffset: 0},
			{SourceID: "msrc_pypi", Primary: true, PortOffset: -1},
			{SourceID: "msrc_ghcr", PortOffset: 3},
		}
		if err := s.CreateMirrorProfile(ctx, p); err != nil {
			t.Fatalf("create: %v", err)
		}
		list, err := s.MirrorProfiles(ctx)
		if err != nil || len(list) != 1 || !reflect.DeepEqual(list[0].Sources, p.Sources) {
			t.Fatalf("after create = %+v, %v", list, err)
		}
		upd := p
		upd.Sources = []routing.MirrorProfileSource{
			{SourceID: "msrc_ghcr", PortOffset: 3},
			{SourceID: "msrc_quay", PortOffset: 1},
			{SourceID: "msrc_pypi", Primary: true, PortOffset: -1},
		}
		upd.UpdatedAt = mirrorTestNow.Add(time.Minute)
		if err := s.UpdateMirrorProfile(ctx, upd); err != nil {
			t.Fatalf("update: %v", err)
		}
		list, err = s.MirrorProfiles(ctx)
		if err != nil || len(list) != 1 || !reflect.DeepEqual(list[0].Sources, upd.Sources) {
			t.Fatalf("after update = %+v, %v", list, err)
		}
	})
}
